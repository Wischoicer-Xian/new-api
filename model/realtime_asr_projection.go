package model

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// ProjectASRLogs 限批投递已结分路的消费日志与小时统计，不改动资金或用量累计。
// 同库原子提交。独立日志库（含 ClickHouse）只有认领 pending 的实例能发送，
// sending 表示可能已发出，恢复时只按原号核对，不会再次写入日志。
func ProjectASRLogs(ctx context.Context, limit int) error {
	if limit <= 0 || limit > 200 {
		return ErrASRInvalid
	}
	switch {
	case !common.LogConsumeEnabled:
		return errors.New("ASR projection paused: consume logs are disabled")
	case DB == nil || LOG_DB == nil:
		return errors.New("ASR projection paused: main or log database is unavailable")
	}

	db, logDB := DB.WithContext(ctx), LOG_DB.WithContext(ctx)
	separate := DB != LOG_DB || common.UsingLogDatabase(common.DatabaseTypeClickHouse)
	due, err := asrNow(db)
	if err != nil {
		logger.LogError(ctx, common.LogText("ASR log projection clock read failed: error=%v", err))
		return fmt.Errorf("read ASR projection clock: %w", err)
	}
	var streams []ASRStream
	if err := db.Where("state = ? AND projection_state IN ? AND next_retry_at <= ?", "closed", []string{"pending", "sending"}, due).
		Order("next_retry_at, id").Limit(limit).Find(&streams).Error; err != nil {
		logger.LogError(ctx, common.LogText("ASR log projection queue read failed: error=%v", err))
		return fmt.Errorf("list pending ASR projections: %w", err)
	}
	var failures []error
	for _, stream := range streams {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(failures, err)...)
		}
		// 查询或写入日志库超时前先持久化退避，避免同一批原单反复占满队列。
		attempts := max(stream.RetryCount, 0)
		retryAt := due + asrRetryDelay(attempts).Milliseconds()
		claim := db.Session(&gorm.Session{SkipDefaultTransaction: true}).Model(&stream).
			Where("state = ? AND projection_state = ? AND revision = ? AND next_retry_at <= ?", "closed", stream.ProjectionState, stream.Revision, due).
			UpdateColumns(map[string]any{
				"retry_count": min(attempts, math.MaxInt-1) + 1, "next_retry_at": retryAt,
			})
		if claim.Error != nil {
			logger.LogWarn(ctx, common.LogText("ASR log projection claim failed: stream_id=%d group_id=%d request_id=%q error=%v",
				stream.ID, stream.GroupID, stream.RequestID, claim.Error))
			failures = append(failures, fmt.Errorf("claim ASR log projection request_id=%q: %w", stream.RequestID, claim.Error))
			continue
		}
		if claim.RowsAffected != 1 {
			continue
		}
		stream.NextRetryAt = retryAt
		if err := projectASRStream(db, logDB, separate, stream); err != nil {
			logger.LogWarn(ctx, common.LogText("ASR log publication pending: stream_id=%d group_id=%d request_id=%q next_retry_at=%d error=%v",
				stream.ID, stream.GroupID, stream.RequestID, retryAt, err))
			failures = append(failures, fmt.Errorf("project ASR log request_id=%q: %w", stream.RequestID, err))
		}
	}
	return errors.Join(failures...)
}

func projectASRStream(db, logDB *gorm.DB, separate bool, stream ASRStream) error {
	var group ASRGroup
	if err := db.Select("owner_id", "token_id", "group_request_id", "quota_saturation").Take(&group, stream.GroupID).Error; err != nil {
		return fmt.Errorf("read ASR group: %w", err)
	}
	// 原单实扣已定，日志无法精确表达时保留原单供核查，不写饱和后的金额。
	quota, clamp := common.QuotaFromDecimalChecked(decimal.NewFromInt(stream.Charged))
	if clamp != nil {
		return fmt.Errorf("invalid ASR settlement for log projection: charged_quota=%d quota_saturation=%w", stream.Charged, clamp)
	}
	if quota < 0 {
		return fmt.Errorf("invalid ASR settlement for log projection: negative charged_quota=%d", stream.Charged)
	}
	suffix, isStream := strings.CutPrefix(stream.RequestID, "asr-")
	if !isStream || suffix == "" || len(stream.RequestID) > 64 || !asrID.MatchString(stream.RequestID) ||
		strings.EqualFold(stream.RequestID, group.GroupRequestID) {
		return errors.New("invalid original request id for ASR log projection")
	}
	key := stream.RequestID + "#request"
	if stream.ProjectionKey != "" && stream.ProjectionKey != key {
		return errors.New("ASR projection key conflicts with original request")
	}
	stream.ProjectionKey = key
	if stream.ClosedAt <= 0 || stream.DurableEnd < 0 ||
		(stream.DurableEnd == 0 && stream.Charged != 0) || stream.Reserved < stream.Charged ||
		stream.Reserved-stream.Charged != stream.Released || stream.Uncovered != 0 {
		return errors.New("invalid ASR settlement for log projection")
	}
	existing, err := findASRProjectionLog(logDB, group, stream)
	if err != nil {
		return err
	}
	if separate && stream.ProjectionState == "pending" && existing == nil && stream.DurableEnd > 0 {
		var outbound *Log
		err = updateASRProjection(db, group, stream, "sending", func(tx *gorm.DB, username string) error {
			var buildErr error
			outbound, buildErr = buildASRProjectionLog(tx, group, stream, username, quota)
			return buildErr
		})
		if err != nil || outbound == nil {
			return err
		}
		// 在主库事务外调用独立日志库。提交结果未知时保留 sending，不补发。
		if err = logDB.Create(outbound).Error; err != nil {
			return fmt.Errorf("write separate ASR consume log, delivery unconfirmed: %w", err)
		}
		stream.ProjectionState = "sending"
		existing, err = findASRProjectionLog(logDB, group, stream)
		if err != nil {
			return err
		}
	}
	if stream.ProjectionState == "sending" && existing == nil {
		return errors.New("ASR log delivery unconfirmed: original request not found")
	}

	state := "projected"
	if stream.DurableEnd == 0 {
		state = "skipped"
	}
	return updateASRProjection(db, group, stream, state, func(tx *gorm.DB, username string) error {
		// 无音频不计调用。pending 已有匹配摘要时，不能假定统计缺失而再加一次。
		if stream.DurableEnd == 0 || (existing != nil && stream.ProjectionState == "pending") {
			return nil
		}
		if existing == nil {
			log, err := buildASRProjectionLog(tx, group, stream, username, quota)
			if err != nil {
				return err
			}
			if err = tx.Create(log).Error; err != nil {
				return fmt.Errorf("write ASR consume log: %w", err)
			}
			existing = log
		}
		if common.DataExportEnabled {
			if err := addASRQuotaData(tx, stream, existing); err != nil {
				return fmt.Errorf("write ASR export statistics: %w", err)
			}
		}
		return nil
	})
}

// 状态条件更新和对应的主库写入同成同败。旧批次失去认领权时直接跳过。
func updateASRProjection(db *gorm.DB, group ASRGroup, stream ASRStream, state string, apply func(*gorm.DB, string) error) error {
	return db.Transaction(func(tx *gorm.DB) error {
		// 与结算保持相同锁顺序。先锁原属主，同属主的 ASR 投递不会并发创建同一统计行。
		var owner User
		if err := lockForUpdate(tx.Unscoped()).Select("username").Take(&owner, "id = ?", group.OwnerID).Error; err != nil {
			return fmt.Errorf("read ASR log owner: %w", err)
		}
		updates := map[string]any{"projection_state": state, "projection_key": stream.ProjectionKey}
		if state != "sending" {
			updates["retry_count"], updates["next_retry_at"] = 0, 0
		}
		result := tx.Model(&stream).
			Where("state = ? AND projection_state = ? AND revision = ? AND next_retry_at = ?",
				"closed", stream.ProjectionState, stream.Revision, stream.NextRetryAt).
			Updates(updates)
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		return apply(tx, owner.Username)
	})
}

// 原号不是日志表唯一键。已见多条、退款或其他属主的记录均须待核。
func findASRProjectionLog(logDB *gorm.DB, group ASRGroup, stream ASRStream) (*Log, error) {
	var logs []Log
	if err := logDB.Where("request_id = ? AND type IN ?", stream.RequestID, []int{LogTypeConsume, LogTypeRefund}).
		Limit(2).Find(&logs).Error; err != nil {
		return nil, fmt.Errorf("check original ASR request log: %w", err)
	}
	if len(logs) == 0 {
		return nil, nil
	}
	var other struct {
		AdminInfo struct {
			ProjectionKey string `json:"asr_projection_key"`
			GroupID       string `json:"asr_group_request_id"`
			Source        string `json:"asr_source"`
			Samples       int64  `json:"asr_confirmed_samples"`
		} `json:"admin_info"`
	}
	log := &logs[0]
	if len(logs) != 1 || log.RequestId != stream.RequestID || log.Type != LogTypeConsume ||
		log.UserId != group.OwnerID || log.TokenId != group.TokenID || int64(log.Quota) != stream.Charged ||
		log.CreatedAt != stream.ClosedAt/1000 || log.ChannelId != stream.ChannelID || log.Group != stream.GroupName ||
		log.UpstreamRequestId != stream.UpstreamID || (log.ModelName != stream.Model && log.ModelName != common.MaskedSystemModelAlias) ||
		common.UnmarshalJsonStr(log.Other, &other) != nil || other.AdminInfo.ProjectionKey != stream.ProjectionKey ||
		other.AdminInfo.GroupID != group.GroupRequestID || other.AdminInfo.Source != stream.Source ||
		stream.DurableEnd == 0 || other.AdminInfo.Samples != stream.DurableEnd {
		return nil, errors.New("ASR consume log conflict for original request")
	}
	return log, nil
}

func buildASRProjectionLog(tx *gorm.DB, group ASRGroup, stream ASRStream, username string, quota int) (*Log, error) {
	var token Token
	err := tx.Unscoped().Select("name", "hidden").Where("id = ? AND user_id = ?", group.TokenID, group.OwnerID).Take(&token).Error
	tokenMissing := errors.Is(err, gorm.ErrRecordNotFound)
	if err != nil && !tokenMissing {
		return nil, fmt.Errorf("read ASR log token metadata: %w", err)
	}
	other := NewLogOther()
	other.MergeAdmin(map[string]any{
		"asr_projection_key":    stream.ProjectionKey,
		"asr_group_request_id":  group.GroupRequestID,
		"asr_source":            stream.Source,
		"asr_confirmed_samples": stream.DurableEnd,
		"asr_billing_basis":     stream.BillingBasis,
		"asr_billed_seconds":    stream.BilledSeconds,
		"asr_quota_per_second":  stream.QuotaPerSecond,
		"asr_needs_review":      stream.NeedsReview,
		"asr_price_version":     stream.PriceVersion,
	})
	if group.QuotaSaturation != "" {
		var clamp common.QuotaClamp
		if err := common.UnmarshalJsonStr(group.QuotaSaturation, &clamp); err != nil {
			return nil, fmt.Errorf("decode ASR quota saturation: %w", err)
		}
		other.SetAdmin("quota_saturation", clamp.AuditMap())
	}
	if stream.UpstreamModel != "" && stream.UpstreamModel != stream.Model {
		setLogOtherMappingIfAbsent(other, "is_model_mapped", true)
		setLogOtherMappingIfAbsent(other, "upstream_model_name", stream.UpstreamModel)
	}
	modelName := stream.Model
	if token.Hidden || tokenMissing {
		setLogOtherMappingIfAbsent(other, "upstream_model_name", modelName)
		modelName = common.MaskedSystemModelAlias
	}
	// 只复用开流时经 ResolveWischoicerAttribution 核验的快照。
	var attr common.WischoicerAttribution
	if stream.Attribution != "" && common.UnmarshalJsonStr(stream.Attribution, &attr) == nil &&
		attr.IsAttributed() && attr.BizTaskID != "" && attr.AppUserID != "" {
		other.SetPublic("wischoicer", attr.ToOtherMap(common.WischoicerStageRequest))
	}
	stampWischoicerBillingStage(other, common.WischoicerStageRequest)
	data, err := common.Marshal(other)
	if err != nil {
		return nil, fmt.Errorf("encode ASR log metadata: %w", err)
	}
	var useTime int
	if stream.CreatedAt > 0 && stream.CreatedAt <= stream.ClosedAt {
		useTime = int(min((stream.ClosedAt-stream.CreatedAt)/1000, math.MaxInt32))
	}
	return &Log{
		UserId: group.OwnerID, Username: username, TokenId: group.TokenID, TokenName: token.Name,
		ChannelId: stream.ChannelID, Group: stream.GroupName, ModelName: modelName,
		CreatedAt: stream.ClosedAt / 1000, UseTime: useTime, IsStream: true, Type: LogTypeConsume,
		RequestId: stream.RequestID, UpstreamRequestId: stream.UpstreamID, Quota: quota, Other: string(data),
	}, nil
}

// 跨小时按已结分段归属用量，调用数只在原单结清的小时增加一次。
func addASRQuotaData(tx *gorm.DB, stream ASRStream, log *Log) error {
	data := QuotaData{
		UserID: log.UserId, Username: log.Username, ModelName: log.ModelName,
		UseGroup: log.Group, TokenID: log.TokenId, ChannelID: log.ChannelId, NodeName: common.NodeName,
		CreatedAt: log.CreatedAt - log.CreatedAt%3600, Count: 1, Quota: log.Quota,
	}
	if stream.CreatedAt > 0 && stream.CreatedAt/asrHour != stream.ClosedAt/asrHour {
		var hours []struct {
			HourStart int64
			Charged   int64
		}
		if err := tx.Model(&ASRSegment{}).Select("hour_start, SUM(charged) AS charged").
			Where("stream_id = ? AND state = ?", stream.ID, "closed").
			Group("hour_start").Order("hour_start").Find(&hours).Error; err != nil {
			return err
		}
		remaining := stream.Charged
		data.Quota = 0
		for _, hour := range hours {
			if hour.HourStart <= 0 || hour.HourStart%asrHour != 0 || hour.Charged < 0 || hour.Charged > remaining {
				return errors.New("invalid ASR hourly settlement")
			}
			remaining -= hour.Charged
			quota, err := common.QuotaFromDecimalStrict(decimal.NewFromInt(hour.Charged))
			if err != nil {
				return err
			}
			if hour.HourStart/1000 == data.CreatedAt {
				data.Quota = quota
			} else if hour.Charged > 0 {
				part := data
				part.CreatedAt, part.Quota, part.Count = hour.HourStart/1000, quota, 0
				if err := addASRQuotaHour(tx, part); err != nil {
					return err
				}
			}
		}
		if remaining != 0 {
			return errors.New("ASR segment charges do not match original request")
		}
	}
	return addASRQuotaHour(tx, data)
}

// 复用看板的统计维度，直写主库以便与投递标记一起提交。
func addASRQuotaHour(tx *gorm.DB, data QuotaData) error {
	var bucket QuotaData
	err := tx.Select("id").
		Where("user_id = ? AND username = ? AND model_name = ? AND created_at = ? AND use_group = ? AND token_id = ? AND channel_id = ? AND node_name = ?",
			data.UserID, data.Username, data.ModelName, data.CreatedAt, data.UseGroup, data.TokenID, data.ChannelID, data.NodeName).
		Order("id").Take(&bucket).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return tx.Create(&data).Error
	}
	if err != nil {
		return err
	}
	result := tx.Model(&bucket).Where("count <= ? AND quota <= ?", math.MaxInt-data.Count, math.MaxInt-data.Quota).Updates(map[string]any{
		"count": gorm.Expr("count + ?", data.Count),
		"quota": gorm.Expr("quota + ?", data.Quota),
	})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errors.New("ASR export statistics row unavailable or out of range")
	}
	return nil
}
