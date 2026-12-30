package service

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
)

// A handler that outlives the drain deadline can still submit a refund.
// Each non-empty period has its own completion signal, so a late submission
// can never race a WaitGroup being reused by a previous waiter.
var billingRefunds struct {
	mu     sync.Mutex
	active int
	idle   chan struct{}
}

// WaitBillingRefunds joins accepted refunds after their producers stop.
func WaitBillingRefunds(ctx context.Context) error {
	for {
		billingRefunds.mu.Lock()
		idle := billingRefunds.idle
		billingRefunds.mu.Unlock()
		if idle == nil {
			return nil
		}
		if err := common.WaitForShutdown(ctx, idle); err != nil {
			return err
		}
	}
}

// ---------------------------------------------------------------------------
// BillingSession — 统一计费会话
// ---------------------------------------------------------------------------

// BillingSession 封装单次请求的预扣费/结算/退款生命周期。
// 实现 relaycommon.BillingSettler 接口。
type BillingSession struct {
	operation         *model.DirectOperation
	sendAttempted     bool
	operationBillable bool
	confirmedFailure  string
	relayInfo         *relaycommon.RelayInfo
	funding           FundingSource
	preConsumedQuota  int    // 实际预扣额度（信任用户可能为 0）
	tokenConsumed     int    // 令牌额度实际扣减量
	extraReserved     int    // 发送前补充预扣的额度（订阅退款时需要单独回滚）
	trusted           bool   // 是否命中信任额度旁路
	direct            bool   // 按账户核实的写账模式，不参与信任额度资格判断
	fundingSettled    bool   // 受限子 Key hold 路径资金来源已提交结算（子 Key 由 hold CAS 结算）
	settlementDelta   int    // 开始结算后固定差额，不能再追加预扣或退回预扣
	commitErr         error  // 提交结果不明时禁止重放非幂等增量
	settled           bool   // Settle 全部完成（资金 + 令牌）
	refunded          bool   // Refund 已调用
	lang              string // 请求声明的语言，为空表示未声明
	mu                sync.Mutex
}

func logBillingCommitUnknown(requestID, funding, phase string) {
	logger.LogWarn(nil, common.LogText("billing pending review: request_hash=%x funding=%s phase=%s result=commit_unknown",
		common.Sha256Raw([]byte(requestID))[:12], funding, phase))
}

func (s *BillingSession) noteCommitUnknown(phase string, err error) bool {
	if !errors.Is(err, model.ErrSettlementCommitUnknown) {
		return false
	}
	s.commitErr = err
	logBillingCommitUnknown(s.relayInfo.RequestId, s.funding.Source(), phase)
	return true
}

// Settle 根据实际消耗额度进行结算。
// 非 hold 路径在同一事务内提交资金来源与令牌差额；事务回滚后可重试相同差额，提交结果不明时禁止重放。
// 受限子 Key（有在途 hold）只退不追：实际消费超过预扣时按预扣封顶，子 Key 侧由 hold CAS 释放并留下实际消费，
// 资金来源照常结算（传 token=nil 避免与 hold 净回补叠加），用 fundingSettled 防止已提交资金被重扣或误退。
func (s *BillingSession) Settle(actualQuota int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.settled || s.refunded {
		return nil
	}
	if s.relayInfo.RealtimeCommitUnknown {
		return model.ErrSettlementCommitUnknown
	}
	if s.commitErr != nil {
		return s.commitErr
	}
	if actualQuota < 0 {
		return errors.New("actual quota cannot be negative")
	}

	if s.operation != nil {
		return s.finishOperation(actualQuota)
	}
	holdID := ""
	if s.relayInfo.TokenStrictQuotaCap && s.relayInfo.StrictQuotaHoldID != "" && !s.relayInfo.IsPlayground {
		holdID = s.relayInfo.StrictQuotaHoldID
	}
	if s.relayInfo.TokenStrictQuotaCap && actualQuota > s.GetPreConsumedQuota() {
		logger.LogWarn(nil, fmt.Sprintf("strict token quota cap: settle %d exceeds reserve %d, tokenId=%d userId=%d",
			actualQuota, s.GetPreConsumedQuota(), s.relayInfo.TokenId, s.relayInfo.UserId))
		actualQuota = s.GetPreConsumedQuota()
	}

	if holdID != "" {
		// 子 Key 令牌额度由 hold CAS 净回补（原预扣 hold.Quota - 本次保留 actualQuota），
		// 资金来源结算必须传 token=nil，否则会在同一笔预扣上重复调整令牌。
		delta := actualQuota - s.preConsumedQuota
		if s.settlementDelta != 0 && delta != s.settlementDelta {
			return errors.New("cannot change quota during settlement retry")
		}
		if !s.fundingSettled {
			s.settlementDelta = delta
			if err := s.funding.Settle(delta, nil); err != nil {
				s.noteCommitUnknown("settle", err)
				return err
			}
			s.fundingSettled = true
			if sub, ok := s.funding.(*SubscriptionFunding); ok {
				s.relayInfo.SubscriptionPostDelta += sub.settledDelta
			}
		}
		if s.relayInfo.RetainStrictQuotaHold {
			// 异步任务提交阶段：hold 留到任务终态，只把在途额度收敛到本次提交额。
			if delta < 0 {
				if _, _, err := model.ShrinkTokenQuotaHold(holdID, actualQuota); err != nil {
					s.noteCommitUnknown("shrink_token_hold", err)
					common.SysError(fmt.Sprintf("failed to shrink token quota hold at task submit: tokenId=%d userId=%d holdId=%s actual=%d preConsumed=%d",
						s.relayInfo.TokenId, s.relayInfo.UserId, holdID, actualQuota, s.preConsumedQuota))
					return err
				}
			}
			s.preConsumedQuota = actualQuota
			s.tokenConsumed = actualQuota
			s.relayInfo.FinalPreConsumedQuota = actualQuota
			s.settled = true
			return nil
		}
		_, _, released, err := model.SettleTokenQuotaHold(holdID, actualQuota, model.TokenQuotaHoldReleasedBySettle)
		if err != nil {
			s.noteCommitUnknown("settle_token_hold", err)
			// 资金已按 actual 结算而 hold 仍在途：扫表会把它全额退回，子 Key 少记这笔实际消费，带上金额便于对账。
			common.SysError(fmt.Sprintf("failed to settle token quota hold: tokenId=%d userId=%d holdId=%s actual=%d preConsumed=%d",
				s.relayInfo.TokenId, s.relayInfo.UserId, holdID, actualQuota, s.preConsumedQuota))
			return err
		}
		if !released {
			logger.LogWarn(nil, fmt.Sprintf("strict token quota cap: hold already released before settle, tokenId=%d userId=%d holdId=%s",
				s.relayInfo.TokenId, s.relayInfo.UserId, holdID))
		}
		s.settled = true
		return nil
	}

	delta := actualQuota - s.GetPreConsumedQuota()
	if s.settlementDelta != 0 && delta != s.settlementDelta {
		return errors.New("cannot change quota during settlement retry")
	}
	if delta == 0 {
		s.settled = true
		return nil
	}
	s.settlementDelta = delta
	if err := s.funding.Settle(delta, settlementToken(s.relayInfo)); err != nil {
		s.noteCommitUnknown("settle", err)
		return err
	}
	if sub, ok := s.funding.(*SubscriptionFunding); ok {
		s.relayInfo.SubscriptionPostDelta += sub.settledDelta
	}
	if s.direct && s.trusted && delta > 0 {
		// 高余额钱包免预扣，本次实际用量只记一次，和其他请求的预留分开。
		logger.LogInfo(nil, common.LogText("trusted wallet settlement: request_hash=%x user_id=%d unreserved_quota=%d",
			common.Sha256Raw([]byte(s.relayInfo.RequestId))[:12], s.relayInfo.UserId, delta))
	}
	s.settled = true
	return nil
}

// Refund 退还所有预扣费，幂等安全，异步执行。
func (s *BillingSession) Refund(c *gin.Context) {
	s.mu.Lock()
	if s.settled || s.refunded || !s.needsRefundLocked() {
		s.mu.Unlock()
		return
	}
	s.refunded = true
	if s.operation != nil {
		defer s.mu.Unlock()
		if err := model.AbortDirectOperation(s.operation); err != nil {
			s.noteCommitUnknown("direct_abort", err)
			logger.LogWarn(c, common.LogText("direct operation recovery pending: operation_id=%d", s.operation.ID))
		} else if s.operation.State == model.DirectReview {
			logger.LogWarn(c, common.LogText("direct operation held for review: operation_id=%d", s.operation.ID))
		}
		return
	}
	s.mu.Unlock()

	// 受限子 Key：令牌额度由 hold 的 CAS 释放全额退回，资金来源仍照常退，二者不能只退一边。
	holdID := ""
	if s.relayInfo.TokenStrictQuotaCap && s.relayInfo.StrictQuotaHoldID != "" && !s.relayInfo.IsPlayground {
		holdID = s.relayInfo.StrictQuotaHoldID
		if _, released, err := model.ReleaseTokenQuotaHold(holdID, model.TokenQuotaHoldReleasedByRefund); err != nil {
			if errors.Is(err, model.ErrSettlementCommitUnknown) {
				logBillingCommitUnknown(s.relayInfo.RequestId, s.funding.Source(), "refund_token_hold")
			}
			common.SysError("failed to refund token quota hold: " + err.Error())
		} else if !released {
			logger.LogWarn(nil, fmt.Sprintf("strict token quota cap: hold already released before refund, tokenId=%d userId=%d holdId=%s",
				s.relayInfo.TokenId, s.relayInfo.UserId, holdID))
		}
	}

	logger.LogInfo(c, fmt.Sprintf("用户 %d 请求失败, 返还预扣费（token_quota=%s, funding=%s）",
		s.relayInfo.UserId,
		logger.FormatQuota(s.tokenConsumed),
		s.funding.Source(),
	))

	// 复制需要的值到闭包中
	requestID := s.relayInfo.RequestId
	tokenId := s.relayInfo.TokenId
	tokenKey := s.relayInfo.TokenKey
	isPlayground := s.relayInfo.IsPlayground
	// 受限子 Key 的令牌额度已经随 hold 释放退回，不再走 IncreaseTokenQuota，否则双退。
	tokenConsumed := s.tokenConsumed
	if holdID != "" {
		tokenConsumed = 0
	}
	extraReserved := s.extraReserved
	funding := s.funding
	subscriptionID := 0
	if sub, ok := funding.(*SubscriptionFunding); ok {
		subscriptionID = sub.subscriptionId
	}

	billingRefunds.mu.Lock()
	if billingRefunds.active == 0 {
		billingRefunds.idle = make(chan struct{})
	}
	billingRefunds.active++
	billingRefunds.mu.Unlock()
	gopool.Go(func() {
		defer func() {
			billingRefunds.mu.Lock()
			billingRefunds.active--
			if billingRefunds.active == 0 {
				close(billingRefunds.idle)
				billingRefunds.idle = nil
			}
			billingRefunds.mu.Unlock()
		}()
		// 1) 退还资金来源
		if err := funding.Refund(); err != nil {
			if errors.Is(err, model.ErrSettlementCommitUnknown) {
				logBillingCommitUnknown(requestID, funding.Source(), "refund")
				return
			}
			common.SysLog("error refunding billing source: " + err.Error())
		}
		if extraReserved > 0 && subscriptionID > 0 {
			if err := model.PostConsumeUserSubscriptionDelta(subscriptionID, -int64(extraReserved)); err != nil {
				if errors.Is(err, model.ErrSettlementCommitUnknown) {
					logBillingCommitUnknown(requestID, funding.Source(), "refund_extra_reservation")
					return
				}
				common.SysLog("error refunding subscription extra reserved quota: " + err.Error())
			}
		}
		// 2) 退还令牌额度
		if tokenConsumed > 0 && !isPlayground {
			if err := model.IncreaseTokenQuota(tokenId, tokenKey, tokenConsumed); err != nil {
				if errors.Is(err, model.ErrSettlementCommitUnknown) {
					logBillingCommitUnknown(requestID, funding.Source(), "refund_token")
					return
				}
				common.SysLog("error refunding token quota: " + err.Error())
			}
		}
	})
}

// NeedsRefund 返回是否存在需要退还的预扣状态。
func (s *BillingSession) NeedsRefund() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.needsRefundLocked()
}

func (s *BillingSession) needsRefundLocked() bool {
	if s.settled || s.refunded || s.fundingSettled || s.settlementDelta != 0 || s.commitErr != nil || s.relayInfo.RealtimeCommitUnknown {
		return false
	}
	if s.operation != nil || s.tokenConsumed > 0 {
		return true
	}
	// 订阅可能在 tokenConsumed=0 时仍预扣了额度
	if sub, ok := s.funding.(*SubscriptionFunding); ok && sub.preConsumed > 0 {
		return true
	}
	return false
}

// GetPreConsumedQuota 返回实际预扣的额度。
func (s *BillingSession) GetPreConsumedQuota() int {
	return s.preConsumedQuota + s.relayInfo.RealtimeChargedQuota
}

func (s *BillingSession) Reserve(targetQuota int) error {
	return s.reserve(targetQuota, false)
}

// ReserveBeforeSubmit 在发起上游请求前补扣，钱包余额必须覆盖差额。
func (s *BillingSession) ReserveBeforeSubmit(targetQuota int) error {
	return s.reserve(targetQuota, true)
}

func (s *BillingSession) reserve(targetQuota int, requireAvailableQuota bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.commitErr != nil {
		return types.NewError(s.commitErr, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
	}
	if s.relayInfo != nil {
		if s.relayInfo.RealtimeCommitUnknown {
			return types.NewError(model.ErrSettlementCommitUnknown, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
		}
		_, imageRequest := s.relayInfo.Request.(*dto.ImageRequest)
		requireAvailableQuota = requireAvailableQuota || imageRequest || s.relayInfo.ImageRequestCount > 0
	}
	if s.settled || s.refunded || s.fundingSettled || s.settlementDelta != 0 || s.trusted && !requireAvailableQuota || targetQuota <= s.preConsumedQuota {
		return nil
	}

	delta := targetQuota - s.preConsumedQuota
	if delta <= 0 {
		return nil
	}

	if s.operation != nil {
		return s.increaseOperation(targetQuota)
	}
	if err := s.reserveFunding(delta, requireAvailableQuota); err != nil {
		s.noteCommitUnknown("reserve_funding", err)
		return err
	}
	if err := s.reserveToken(delta); err != nil {
		s.noteCommitUnknown("reserve_token", err)
		if rollbackErr := s.rollbackFundingReserve(delta); rollbackErr != nil {
			if s.noteCommitUnknown("release_funding_reserve", rollbackErr) {
				return types.NewError(rollbackErr, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
			}
			common.SysLog("error rolling back funding reserve: " + rollbackErr.Error())
		}
		return err
	}

	s.preConsumedQuota += delta
	s.tokenConsumed += delta
	s.extraReserved += delta
	if requireAvailableQuota {
		s.trusted = false
	}
	s.syncRelayInfo()
	return nil
}

// ---------------------------------------------------------------------------
// PreConsume — 统一预扣费入口（含信任额度旁路）
// ---------------------------------------------------------------------------

// preConsume 执行预扣费：信任检查 -> 令牌预扣 -> 资金来源预扣。
// 只补偿已经确认的预扣，提交结果不明的步骤单独核对。
func (s *BillingSession) preConsume(c *gin.Context, quota int) *types.NewAPIError {
	effectiveQuota := quota

	// ---- 信任额度旁路 ----
	if s.shouldTrust(c) {
		s.trusted = true
		effectiveQuota = 0
		logger.LogInfo(c, fmt.Sprintf("用户 %d 额度充足, 信任且不需要预扣费 (funding=%s)", s.relayInfo.UserId, s.funding.Source()))
	} else if effectiveQuota > 0 {
		logger.LogInfo(c, fmt.Sprintf("用户 %d 需要预扣费 %s (funding=%s)", s.relayInfo.UserId, logger.FormatQuota(effectiveQuota), s.funding.Source()))
	}

	// ---- 1) 预扣令牌额度 ----
	if effectiveQuota > 0 {
		if err := PreConsumeTokenQuota(s.relayInfo, effectiveQuota); err != nil {
			if s.noteCommitUnknown("pre_consume_token", err) {
				s.relayInfo.RealtimeCommitUnknown = true
			}
			return s.tokenReservationError(err)
		}
		s.tokenConsumed = effectiveQuota
	}

	// ---- 2) 预扣资金来源 ----
	if err := s.funding.PreConsume(effectiveQuota); err != nil {
		s.noteCommitUnknown("pre_consume_funding", err)
		var rollbackErr error
		// 预扣费失败，回滚令牌额度
		if s.tokenConsumed > 0 && !s.relayInfo.IsPlayground {
			// 受限子 Key 的预扣与 hold 同事务落库：回滚必须走 hold 的 CAS 释放，
			// 只把余额加回去会留下幽灵在途，两小时后被孤儿回收再退一次。
			if s.relayInfo.TokenStrictQuotaCap && s.relayInfo.StrictQuotaHoldID != "" {
				var released bool
				_, released, rollbackErr = model.ReleaseTokenQuotaHold(s.relayInfo.StrictQuotaHoldID, model.TokenQuotaHoldReleasedByRefund)
				if rollbackErr != nil {
					s.noteCommitUnknown("release_token_hold", rollbackErr)
					common.SysLog(fmt.Sprintf("error releasing token quota hold (userId=%d, tokenId=%d, amount=%d, fundingErr=%s): %s",
						s.relayInfo.UserId, s.relayInfo.TokenId, s.tokenConsumed, err.Error(), rollbackErr.Error()))
				} else if !released {
					common.SysLog(fmt.Sprintf("token quota hold already released before rollback (userId=%d, tokenId=%d, holdId=%s)",
						s.relayInfo.UserId, s.relayInfo.TokenId, s.relayInfo.StrictQuotaHoldID))
				}
			} else if rollbackErr = model.IncreaseTokenQuota(s.relayInfo.TokenId, s.relayInfo.TokenKey, s.tokenConsumed); rollbackErr != nil {
				s.noteCommitUnknown("release_token_reserve", rollbackErr)
				common.SysLog(fmt.Sprintf("error rolling back token quota (userId=%d, tokenId=%d, amount=%d, fundingErr=%s): %s",
					s.relayInfo.UserId, s.relayInfo.TokenId, s.tokenConsumed, err.Error(), rollbackErr.Error()))
			}
			s.tokenConsumed = 0
		}
		if s.commitErr != nil {
			s.relayInfo.RealtimeCommitUnknown = true
			return types.NewError(s.commitErr, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
		}
		if rollbackErr != nil {
			return types.NewError(rollbackErr, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
		}
		if errors.Is(err, ErrInsufficientWalletQuota) {
			message := "用户额度不足"
			userQuota, quotaErr := model.GetUserQuota(s.relayInfo.UserId, false)
			if quotaErr == nil {
				message = fmt.Sprintf("用户额度不足, 剩余额度: %s", logger.FormatQuota(userQuota))
			}
			return types.NewErrorWithStatusCode(
				errors.New(message), types.ErrorCodeInsufficientUserQuota, http.StatusForbidden,
				types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
		}
		if errors.Is(err, model.ErrNoActiveSubscription) || errors.Is(err, model.ErrSubscriptionQuotaInsufficient) {
			return types.NewErrorWithStatusCode(fmt.Errorf("订阅额度不足或未配置订阅: %w", err), types.ErrorCodeInsufficientUserQuota, http.StatusForbidden, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
		}
		return types.NewError(err, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
	}

	s.preConsumedQuota = effectiveQuota

	// ---- 同步 RelayInfo 兼容字段 ----
	s.syncRelayInfo()

	return nil
}

func (s *BillingSession) reserveFunding(delta int, requireAvailableQuota bool) error {
	switch funding := s.funding.(type) {
	case *WalletFunding:
		if requireAvailableQuota {
			// Image quantities and task retry prices are known before
			// submission. Reserve atomically instead of admitting wallet debt.
			if err := funding.PreConsume(delta); err != nil {
				if errors.Is(err, ErrInsufficientWalletQuota) {
					return types.NewErrorWithStatusCode(err, types.ErrorCodeInsufficientUserQuota, http.StatusForbidden, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
				}
				return types.NewError(err, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
			}
			return nil
		}
		// 与结算补扣（SettleBilling 正差额 → WalletFunding.Settle）语义一致：
		// 全额无条件扣减，余额不足的部分记为欠费（余额可为负），不中断请求，
		// 保证日志记录的预扣额度与用户余额的实际变动始终对账一致。
		// DecreaseUserQuota 仅在数据库错误时失败。
		if err := model.DecreaseUserQuota(funding.userId, delta, false); err != nil {
			return types.NewError(err, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
		}
		funding.consumed += delta
		return nil
	case *SubscriptionFunding:
		if err := model.PostConsumeUserSubscriptionDelta(funding.subscriptionId, int64(delta)); err != nil {
			if !errors.Is(err, model.ErrSubscriptionAllowanceExceeded) && !errors.Is(err, model.ErrNoActiveSubscription) {
				return types.NewError(err, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
			}
			return types.NewErrorWithStatusCode(
				fmt.Errorf("订阅额度不足或未配置订阅: %w", err),
				types.ErrorCodeInsufficientUserQuota,
				http.StatusForbidden,
				types.ErrOptionWithSkipRetry(),
				types.ErrOptionWithNoRecordErrorLog(),
			)
		}
		return nil
	default:
		return types.NewError(fmt.Errorf("unsupported funding source: %s", s.funding.Source()), types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
	}
}

func (s *BillingSession) rollbackFundingReserve(delta int) error {
	switch funding := s.funding.(type) {
	case *WalletFunding:
		// 这是返还先前预扣的额度，必须到账：走 RefundUserQuota（容量守卫通过或
		// 在软上限瞬时打满时降级直写，仍守 int32 物理硬界），不能用 IncreaseUserQuota
		// db=true——那是新预约的软上限守卫，会在容量打满时让回滚丢失额度。
		if err := model.RefundUserQuota(funding.userId, delta); err != nil {
			return err
		}
		funding.consumed -= delta
	case *SubscriptionFunding:
		return model.PostConsumeUserSubscriptionDelta(funding.subscriptionId, -int64(delta))
	}
	return nil
}

func (s *BillingSession) reserveToken(delta int) error {
	if delta <= 0 || s.relayInfo.IsPlayground {
		return nil
	}
	if err := PreConsumeTokenQuota(s.relayInfo, delta); err != nil {
		return s.tokenReservationError(err)
	}
	return nil
}

func (s *BillingSession) tokenReservationError(err error) *types.NewAPIError {
	if errors.Is(err, model.ErrSettlementCommitUnknown) || (s.direct && !errors.Is(err, errTokenQuotaInsufficient)) {
		return types.NewError(err, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
	}
	return types.NewErrorWithStatusCode(err, types.ErrorCodePreConsumeTokenQuotaFailed, http.StatusForbidden, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
}

// shouldTrust 统一信任额度检查，适用于钱包和订阅。
func (s *BillingSession) shouldTrust(c *gin.Context) bool {
	// 异步任务（ForcePreConsume=true）必须预扣全额，不允许信任旁路
	if s.relayInfo.ForcePreConsume || s.relayInfo.TokenStrictQuotaCap {
		return false
	}

	trustQuota := operation_setting.GetQuotaSetting().TrustQuotaUSD * common.QuotaPerUnit
	if trustQuota <= 0 || math.IsNaN(trustQuota) || math.IsInf(trustQuota, 0) {
		return false
	}

	// 检查令牌是否充足
	tokenTrusted := s.relayInfo.TokenUnlimited
	if !tokenTrusted {
		tokenQuota := c.GetInt("token_quota")
		tokenTrusted = float64(tokenQuota) > trustQuota
	}
	if !tokenTrusted {
		return false
	}

	switch s.funding.Source() {
	case BillingSourceWallet:
		return float64(s.relayInfo.UserQuota) > trustQuota
	case BillingSourceSubscription:
		// 订阅不能启用信任旁路。原因：
		// 1. PreConsumeUserSubscription 要求 amount>0 来创建预扣记录并锁定订阅
		// 2. SubscriptionFunding.PreConsume 忽略参数，始终用 s.amount 预扣
		// 3. 若信任旁路将 effectiveQuota 设为 0，会导致 preConsumedQuota 与实际订阅预扣不一致
		return false
	default:
		return false
	}
}

// syncRelayInfo 将 BillingSession 的状态同步到 RelayInfo 的兼容字段上。
func (s *BillingSession) syncRelayInfo() {
	info := s.relayInfo
	info.FinalPreConsumedQuota = s.preConsumedQuota
	info.BillingSource = s.funding.Source()

	if sub, ok := s.funding.(*SubscriptionFunding); ok {
		info.SubscriptionId = sub.subscriptionId
		info.SubscriptionPreConsumed = sub.preConsumed + int64(s.extraReserved)
		info.SubscriptionPostDelta = 0
		info.SubscriptionAmountTotal = sub.AmountTotal
		info.SubscriptionAmountUsedAfterPreConsume = sub.AmountUsedAfter + int64(s.extraReserved)
		info.SubscriptionPlanId = sub.PlanId
		info.SubscriptionPlanTitle = sub.PlanTitle
	} else {
		info.SubscriptionId = 0
		info.SubscriptionPreConsumed = 0
	}
}

// ---------------------------------------------------------------------------
// NewBillingSession 工厂 — 根据计费偏好创建会话并处理回退
// ---------------------------------------------------------------------------

// NewBillingSession 根据用户计费偏好创建 BillingSession，处理 subscription_first / wallet_first 的回退。
func NewBillingSession(c *gin.Context, relayInfo *relaycommon.RelayInfo, preConsumedQuota int) (*BillingSession, *types.NewAPIError) {
	if relayInfo == nil {
		return nil, types.NewError(fmt.Errorf("relayInfo is nil"), types.ErrorCodeInvalidRequest, types.ErrOptionWithSkipRetry())
	}
	if relayInfo.RealtimeCommitUnknown {
		return nil, types.NewError(model.ErrSettlementCommitUnknown, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
	}
	tokenID := relayInfo.TokenId
	if relayInfo.IsPlayground {
		tokenID = 0
	}
	direct, err := model.DirectQuotaForBilling(relayInfo.UserId, tokenID)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeQueryDataError, types.ErrOptionWithSkipRetry())
	}

	// 即时账户的新调用不得回退到任务、调试或严格子令牌专用流程。已经发出的任务仍走原收尾路径。
	if direct {
		// 预扣拒绝时尚无原单。只标识本次日志范围，不参与鉴权、投递或结算。
		if c != nil {
			c.Set(directBillingLogKey, true)
		}
		if !SupportsDirectGeneration(c, relayInfo) {
			return nil, types.NewErrorWithStatusCode(ErrDirectRouteUnsupported, types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
		}
		return newDirectOperationSession(c, relayInfo, preConsumedQuota)
	}
	pref := common.NormalizeBillingPreference(relayInfo.UserSetting.BillingPreference)

	// 钱包路径需要先检查用户额度
	tryWallet := func() (*BillingSession, *types.NewAPIError) {
		userQuota, err := model.GetUserQuota(relayInfo.UserId, false)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeQueryDataError, types.ErrOptionWithSkipRetry())
		}
		if userQuota <= 0 {
			return nil, types.NewErrorWithStatusCode(
				fmt.Errorf("用户额度不足, 剩余额度: %s", logger.FormatQuota(userQuota)),
				types.ErrorCodeInsufficientUserQuota, http.StatusForbidden,
				types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
		}
		if userQuota-preConsumedQuota < 0 {
			return nil, types.NewErrorWithStatusCode(
				fmt.Errorf("预扣费额度失败, 用户剩余额度: %s, 需要预扣费额度: %s", logger.FormatQuota(userQuota), logger.FormatQuota(preConsumedQuota)),
				types.ErrorCodeInsufficientUserQuota, http.StatusForbidden,
				types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
		}
		relayInfo.UserQuota = userQuota

		session := &BillingSession{
			relayInfo: relayInfo,
			direct:    direct,
			funding:   &WalletFunding{userId: relayInfo.UserId},
		}
		if apiErr := session.preConsume(c, preConsumedQuota); apiErr != nil {
			return nil, apiErr
		}
		return session, nil
	}

	trySubscription := func() (*BillingSession, *types.NewAPIError) {
		subConsume := int64(preConsumedQuota)
		if subConsume <= 0 {
			subConsume = 1
		}
		session := &BillingSession{
			relayInfo: relayInfo,
			direct:    direct,
			funding: &SubscriptionFunding{
				requestId: relayInfo.RequestId,
				userId:    relayInfo.UserId,
				modelName: relayInfo.GetBillingModelName(),
				amount:    subConsume,
			},
		}
		// 必须传 subConsume 而非 preConsumedQuota，保证 SubscriptionFunding.amount、
		// preConsume 参数和 FinalPreConsumedQuota 三者一致，避免订阅多扣费。
		if apiErr := session.preConsume(c, int(subConsume)); apiErr != nil {
			return nil, apiErr
		}
		return session, nil
	}

	switch pref {
	case "subscription_only":
		return trySubscription()
	case "wallet_only":
		return tryWallet()
	case "wallet_first":
		session, err := tryWallet()
		if err != nil {
			if err.GetErrorCode() == types.ErrorCodeInsufficientUserQuota {
				return trySubscription()
			}
			return nil, err
		}
		return session, nil
	case "subscription_first":
		fallthrough
	default:
		hasSub, subCheckErr := model.HasActiveUserSubscription(relayInfo.UserId)
		if subCheckErr != nil {
			return nil, types.NewError(subCheckErr, types.ErrorCodeQueryDataError, types.ErrOptionWithSkipRetry())
		}
		if !hasSub {
			return tryWallet()
		}
		session, apiErr := trySubscription()
		if apiErr != nil {
			if apiErr.GetErrorCode() == types.ErrorCodeInsufficientUserQuota {
				// 仅当用户的活跃订阅允许钱包回退时才回退到钱包，否则返回订阅额度不足错误
				allowOverflow, overflowErr := model.UserActiveSubscriptionsAllowWalletOverflow(relayInfo.UserId)
				if overflowErr != nil {
					return nil, types.NewError(overflowErr, types.ErrorCodeQueryDataError, types.ErrOptionWithSkipRetry())
				}
				if allowOverflow {
					return tryWallet()
				}
				return nil, apiErr
			}
			return nil, apiErr
		}
		return session, nil
	}
}
