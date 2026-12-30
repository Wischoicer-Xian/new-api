package model

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/alicebob/miniredis/v2/server"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// wischoicerTestMain 在 task_cas_test.go 中已 setup in-memory SQLite DB。
// 这里补建 WischoicerRechargeCredit 表 + 设置容量上限。

func seedWischoicerUser(t *testing.T, id int, quota int) *User {
	t.Helper()
	u := &User{
		Id:       id,
		Username: fmt.Sprintf("wis_user_%d", id),
		Role:     common.RoleCommonUser,
		Status:   common.UserStatusEnabled,
		Quota:    quota,
		AffCode:  fmt.Sprintf("AFF%d", id),
	}
	require.NoError(t, DB.Create(u).Error)
	return u
}

func seedWischoicerReservedCredit(t *testing.T, c *WischoicerRechargeCredit) {
	t.Helper()
	require.NoError(t, DB.Create(c).Error)
}

func reloadCredit(t *testing.T, orderNo string) WischoicerRechargeCredit {
	t.Helper()
	var c WischoicerRechargeCredit
	require.NoError(t, DB.Where("order_no = ?", orderNo).First(&c).Error)
	return c
}

func reloadUserQuota(t *testing.T, id int) int {
	t.Helper()
	var u User
	require.NoError(t, DB.Select("quota").Where("id = ?", id).First(&u).Error)
	return u.Quota
}

func setWischoicerCapacity(t *testing.T, limit int64) {
	t.Helper()
	original := common.WischoicerMaxUserQuota
	common.WischoicerMaxUserQuota = limit
	t.Cleanup(func() {
		common.WischoicerMaxUserQuota = original
	})
}

// ---------------------------------------------------------------------------
// ReserveExternalRecharge
// ---------------------------------------------------------------------------

func TestReserveExternalRecharge_FirstReservationSucceeds(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 1000000)
	seedWischoicerUser(t, 50001, 0)

	result, err := ReserveExternalRecharge(nil, ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_FIRST_001",
		NewApiUserId:    50001,
		Quota:           500000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	})
	require.NoError(t, err)
	assert.True(t, result.Reserved)
	assert.False(t, result.Duplicate)

	c := reloadCredit(t, "ORDER_FIRST_001")
	assert.Equal(t, WischoicerCreditStatusReserved, c.Status)
}

func TestExternalRecharge_SupportsOneHundredThousandYuanQuota(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 500_000_000_000)
	seedWischoicerUser(t, 50100, 0)
	const quota = 50_000_000_000

	_, err := ReserveExternalRecharge(nil, ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_100K_CNY",
		NewApiUserId:    50100,
		Quota:           quota,
		AmountCents:     10_000_000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	})
	require.NoError(t, err)

	result, err := CreditExternalRecharge(nil, CreditExternalRechargeRequest{
		OrderNo:         "ORDER_100K_CNY",
		NewApiUserId:    50100,
		Quota:           quota,
		AmountCents:     10_000_000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
		TransactionId:   "WX_100K_CNY",
		PaidAt:          1_785_456_000,
	})
	require.NoError(t, err)
	assert.True(t, result.Credited)
	assert.Equal(t, quota, reloadUserQuota(t, 50100))
	assert.Equal(t, quota, reloadCredit(t, "ORDER_100K_CNY").Quota)
}

func TestReserveExternalRecharge_DuplicateSameFieldsReturnsDuplicate(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 1000000)
	seedWischoicerUser(t, 50002, 0)

	req := ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_DUP_002",
		NewApiUserId:    50002,
		Quota:           500000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	}
	_, err := ReserveExternalRecharge(nil, req)
	require.NoError(t, err)

	result, err := ReserveExternalRecharge(nil, req)
	require.NoError(t, err)
	assert.True(t, result.Reserved)
	assert.True(t, result.Duplicate)

	// 容量只占用一次：无新行。
	var count int64
	require.NoError(t, DB.Model(&WischoicerRechargeCredit{}).Where("order_no = ?", req.OrderNo).Count(&count).Error)
	assert.EqualValues(t, 1, count)
}

func TestReserveExternalRecharge_DifferentFieldsReturnsConflict(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 1000000)
	seedWischoicerUser(t, 50003, 0)

	req := ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_CONFLICT_003",
		NewApiUserId:    50003,
		Quota:           500000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	}
	_, err := ReserveExternalRecharge(nil, req)
	require.NoError(t, err)

	// 不同 quota → conflict。
	req.Quota = 999999
	_, err = ReserveExternalRecharge(nil, req)
	assert.ErrorIs(t, err, ErrWischoicerReservationConflict)
}

func TestReserveExternalRecharge_CapacityExceededRejected(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 800000)
	seedWischoicerUser(t, 50004, 400000)

	// current(400000) + delta(500000) = 900000 > 800000。
	_, err := ReserveExternalRecharge(nil, ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_CAP_004",
		NewApiUserId:    50004,
		Quota:           500000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	})
	assert.ErrorIs(t, err, ErrWischoicerQuotaCapacityExceeded)

	// 没有创建凭据。
	var count int64
	require.NoError(t, DB.Model(&WischoicerRechargeCredit{}).Where("order_no = ?", "ORDER_CAP_004").Count(&count).Error)
	assert.EqualValues(t, 0, count)
}

func TestReserveExternalRecharge_BoundaryEqualsLimitSucceeds(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 1000000)
	seedWischoicerUser(t, 50005, 300000)

	// current(300000) + delta(700000) = 1000000 == limit → OK。
	result, err := ReserveExternalRecharge(nil, ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_BOUNDARY_005",
		NewApiUserId:    50005,
		Quota:           700000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	})
	require.NoError(t, err)
	assert.True(t, result.Reserved)
}

func TestReserveExternalRecharge_ConcurrentSameOrderOnlyOneReservation(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 5000000)
	seedWischoicerUser(t, 50006, 0)

	req := ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_CONCURRENT_006",
		NewApiUserId:    50006,
		Quota:           500000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	}

	const goroutines = 8
	var wg sync.WaitGroup
	wg.Add(goroutines)
	successCount := 0
	dupCount := 0
	errCount := 0
	var mu sync.Mutex

	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			r, err := ReserveExternalRecharge(nil, req)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errCount++
				return
			}
			if r.Duplicate {
				dupCount++
			} else {
				successCount++
			}
		}()
	}
	wg.Wait()

	assert.Equal(t, 1, successCount, "exactly one goroutine should create the reservation")
	assert.Equal(t, goroutines-1, dupCount+errCount, "others should see duplicate or error")
	assert.Equal(t, 0, errCount, "no unexpected errors")

	// 容量只占用一次：只有一行。
	var count int64
	require.NoError(t, DB.Model(&WischoicerRechargeCredit{}).Where("order_no = ?", req.OrderNo).Count(&count).Error)
	assert.EqualValues(t, 1, count)

	// 汇总占用 = quota * 1。
	sum, err := sumActiveReservedQuotaTx(DB.Session(&gorm.Session{}), 50006)
	require.NoError(t, err)
	assert.Equal(t, 500000, sum)
}

// ---------------------------------------------------------------------------
// CreditUserQuotaTx / CreditUserQuota — 容量守卫
// ---------------------------------------------------------------------------

func TestCreditUserQuotaTx_RespectsCapacityLimit(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 1000000)
	seedWischoicerUser(t, 50010, 600000)

	// 预留一条占用 300000。
	_, err := ReserveExternalRecharge(nil, ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_GUARD_010",
		NewApiUserId:    50010,
		Quota:           300000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	})
	require.NoError(t, err)

	// current(600000) + reserved(300000) + delta(200000) = 1100000 > 1000000。
	err = DB.Transaction(func(tx *gorm.DB) error {
		return CreditUserQuotaTx(nil, tx, 50010, 200000)
	})
	assert.ErrorIs(t, err, ErrWischoicerQuotaCapacityExceeded)

	// current(600000) + reserved(300000) + delta(100000) = 1000000 == limit → OK。
	err = DB.Transaction(func(tx *gorm.DB) error {
		return CreditUserQuotaTx(nil, tx, 50010, 100000)
	})
	require.NoError(t, err)
	assert.Equal(t, 700000, reloadUserQuota(t, 50010))
}

func TestCreditUserQuota_NonTxWrapperRejectsNonPositive(t *testing.T) {
	truncateWischoicerTables(t)
	assert.ErrorIs(t, CreditUserQuota(1, 0), ErrWischoicerInvalidArgument)
	assert.ErrorIs(t, CreditUserQuota(1, -5), ErrWischoicerInvalidArgument)
}

// ---------------------------------------------------------------------------
// ConsumeReservedQuotaTx / CreditExternalRecharge
// ---------------------------------------------------------------------------

func TestCreditExternalRecharge_FirstCreditConsumesReservation(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 5000000)
	seedWischoicerUser(t, 50020, 100000)

	_, err := ReserveExternalRecharge(nil, ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_CREDIT_020",
		NewApiUserId:    50020,
		Quota:           500000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	})
	require.NoError(t, err)

	result, err := CreditExternalRecharge(nil, CreditExternalRechargeRequest{
		OrderNo:         "ORDER_CREDIT_020",
		NewApiUserId:    50020,
		Quota:           500000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
		TransactionId:   "TX_4200000020260710000000000020",
		PaidAt:          1720000000,
	})
	require.NoError(t, err)
	assert.True(t, result.Credited)
	assert.False(t, result.Duplicate)

	// quota 增加 + 凭据 SUCCESS。
	assert.Equal(t, 600000, reloadUserQuota(t, 50020))
	c := reloadCredit(t, "ORDER_CREDIT_020")
	assert.Equal(t, WischoicerCreditStatusSuccess, c.Status)
	require.NotNil(t, c.ExternalTransactionId)
	assert.Equal(t, "TX_4200000020260710000000000020", *c.ExternalTransactionId)
	assert.EqualValues(t, 1720000000, c.PaidTime)
}

func TestCreditExternalRecharge_DuplicateSameFieldsNoDoubleCredit(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 5000000)
	seedWischoicerUser(t, 50021, 0)

	_, err := ReserveExternalRecharge(nil, ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_CREDIT_021",
		NewApiUserId:    50021,
		Quota:           500000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	})
	require.NoError(t, err)

	req := CreditExternalRechargeRequest{
		OrderNo:         "ORDER_CREDIT_021",
		NewApiUserId:    50021,
		Quota:           500000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
		TransactionId:   "TX_021",
		PaidAt:          1720000001,
	}
	r1, err := CreditExternalRecharge(nil, req)
	require.NoError(t, err)
	assert.True(t, r1.Credited)
	assert.Equal(t, 500000, reloadUserQuota(t, 50021))

	// 重试（响应丢失场景）→ duplicate，quota 不变。
	r2, err := CreditExternalRecharge(nil, req)
	require.NoError(t, err)
	assert.False(t, r2.Credited)
	assert.True(t, r2.Duplicate)
	assert.Equal(t, 500000, reloadUserQuota(t, 50021))
}

func TestCreditExternalRecharge_FieldConflictReturnsCreditConflict(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 5000000)
	seedWischoicerUser(t, 50022, 0)

	_, err := ReserveExternalRecharge(nil, ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_CREDIT_022",
		NewApiUserId:    50022,
		Quota:           500000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	})
	require.NoError(t, err)

	req := CreditExternalRechargeRequest{
		OrderNo:         "ORDER_CREDIT_022",
		NewApiUserId:    50022,
		Quota:           500000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
		TransactionId:   "TX_022",
		PaidAt:          1720000002,
	}
	_, err = CreditExternalRecharge(nil, req)
	require.NoError(t, err)

	// 相同 orderNo 不同 transactionId → CREDIT_CONFLICT，quota 不变。
	req.TransactionId = "TX_022_DIFFERENT"
	_, err = CreditExternalRecharge(nil, req)
	assert.ErrorIs(t, err, ErrWischoicerCreditConflict)
	assert.Equal(t, 500000, reloadUserQuota(t, 50022))
}

func TestCreditExternalRecharge_DuplicateTransactionIdRejected(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 5000000)
	seedWischoicerUser(t, 50023, 0)
	seedWischoicerUser(t, 50024, 0)

	// 订单 A 入账，transactionId = SHARED_TX。
	for _, uid := range []int{50023} {
		_, err := ReserveExternalRecharge(nil, ReserveExternalRechargeRequest{
			OrderNo:         fmt.Sprintf("ORDER_TX_A_%d", uid),
			NewApiUserId:    uid,
			Quota:           500000,
			AmountCents:     1000,
			Currency:        "CNY",
			PaymentProvider: "wischoicer_wechat",
		})
		require.NoError(t, err)
	}
	_, err := CreditExternalRecharge(nil, CreditExternalRechargeRequest{
		OrderNo:         "ORDER_TX_A_50023",
		NewApiUserId:    50023,
		Quota:           500000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
		TransactionId:   "SHARED_TX",
		PaidAt:          1720000003,
	})
	require.NoError(t, err)

	// 订单 B 用相同 transactionId 不同 orderNo → 拒绝。
	_, err = ReserveExternalRecharge(nil, ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_TX_B_50024",
		NewApiUserId:    50024,
		Quota:           500000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	})
	require.NoError(t, err)

	_, err = CreditExternalRecharge(nil, CreditExternalRechargeRequest{
		OrderNo:         "ORDER_TX_B_50024",
		NewApiUserId:    50024,
		Quota:           500000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
		TransactionId:   "SHARED_TX",
		PaidAt:          1720000003,
	})
	assert.ErrorIs(t, err, ErrWischoicerCreditConflict)
	assert.Equal(t, 0, reloadUserQuota(t, 50024))
}

func TestCreditExternalRecharge_ReleasedReservationRejected(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 5000000)
	seedWischoicerUser(t, 50025, 0)

	_, err := ReserveExternalRecharge(nil, ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_CREDIT_025",
		NewApiUserId:    50025,
		Quota:           500000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	})
	require.NoError(t, err)

	require.NoError(t, ReleaseExternalRecharge(nil, "ORDER_CREDIT_025", "order_closed"))

	_, err = CreditExternalRecharge(nil, CreditExternalRechargeRequest{
		OrderNo:         "ORDER_CREDIT_025",
		NewApiUserId:    50025,
		Quota:           500000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
		TransactionId:   "TX_025",
		PaidAt:          1720000004,
	})
	assert.ErrorIs(t, err, ErrWischoicerReservationReleased)
	assert.Equal(t, 0, reloadUserQuota(t, 50025))
}

func TestCreditExternalRecharge_UserNotFoundRejected(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 5000000)

	// 无该用户的预留凭据：先找不到用户 → CREDIT_USER_UNAVAILABLE。
	_, err := CreditExternalRecharge(nil, CreditExternalRechargeRequest{
		OrderNo:         "ORDER_CREDIT_NOUSER",
		NewApiUserId:    99999,
		Quota:           500000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
		TransactionId:   "TX_NOUSER",
		PaidAt:          1720000005,
	})
	assert.ErrorIs(t, err, ErrWischoicerCreditUserUnavailable)
}

// ---------------------------------------------------------------------------
// ReleaseExternalRecharge
// ---------------------------------------------------------------------------

func TestReleaseExternalRecharge_IdempotentAfterReleased(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 5000000)
	seedWischoicerUser(t, 50030, 0)

	_, err := ReserveExternalRecharge(nil, ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_RELEASE_030",
		NewApiUserId:    50030,
		Quota:           500000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	})
	require.NoError(t, err)

	require.NoError(t, ReleaseExternalRecharge(nil, "ORDER_RELEASE_030", "closed"))
	// 再次 release 幂等。
	require.NoError(t, ReleaseExternalRecharge(nil, "ORDER_RELEASE_030", "closed"))

	c := reloadCredit(t, "ORDER_RELEASE_030")
	assert.Equal(t, WischoicerCreditStatusReleased, c.Status)
	assert.Equal(t, "closed", c.ReleaseReason)
}

func TestReleaseExternalRecharge_NotFoundIsIdempotent(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 5000000)
	seedWischoicerUser(t, 50031, 0)

	// release 一个 new-api 侧从未创建预约的 orderNo：语义是「确保无占用」，
	// 记录不存在即已达成，幂等返回 nil（覆盖 billing reserve 响应丢失后兜底
	// release 的场景，避免 release worker 因 NotFound 永久重试）。
	err := ReleaseExternalRecharge(nil, "ORDER_NEVER_EXISTED", "closed")
	require.NoError(t, err)
}

func TestReleaseExternalRecharge_SuccessCreditCannotRelease(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 5000000)
	seedWischoicerUser(t, 50031, 0)

	_, err := ReserveExternalRecharge(nil, ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_RELEASE_031",
		NewApiUserId:    50031,
		Quota:           500000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	})
	require.NoError(t, err)

	_, err = CreditExternalRecharge(nil, CreditExternalRechargeRequest{
		OrderNo:         "ORDER_RELEASE_031",
		NewApiUserId:    50031,
		Quota:           500000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
		TransactionId:   "TX_031",
		PaidAt:          1720000006,
	})
	require.NoError(t, err)

	err = ReleaseExternalRecharge(nil, "ORDER_RELEASE_031", "should_fail")
	assert.ErrorIs(t, err, ErrWischoicerReservationConflict)
	c := reloadCredit(t, "ORDER_RELEASE_031")
	assert.Equal(t, WischoicerCreditStatusSuccess, c.Status)
}

// ---------------------------------------------------------------------------
// 用户删除保护
// ---------------------------------------------------------------------------

func TestDeleteUserBlockedWhenReservationExists(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 5000000)
	seedWischoicerUser(t, 50040, 0)

	_, err := ReserveExternalRecharge(nil, ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_DEL_040",
		NewApiUserId:    50040,
		Quota:           500000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	})
	require.NoError(t, err)

	_, err = DeleteUserById(50040)
	assert.Error(t, err)

	_, err = HardDeleteUserById(50040)
	assert.Error(t, err)

	// release 后可软删除。
	require.NoError(t, ReleaseExternalRecharge(nil, "ORDER_DEL_040", "closed"))
	_, err = DeleteUserById(50040)
	require.NoError(t, err)
}

// ---------------------------------------------------------------------------
// 迁移后的正向额度路径不能侵占预留容量
// ---------------------------------------------------------------------------

func TestCreditUserQuotaTx_RedeemStylePathBlockedByReservation(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 1000000)
	seedWischoicerUser(t, 50050, 600000)

	// 预留 300000 容量。
	_, err := ReserveExternalRecharge(nil, ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_MIGRATE_050",
		NewApiUserId:    50050,
		Quota:           300000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	})
	require.NoError(t, err)

	// 模拟 topup/redemption/checkin 迁移后的路径：current(600000)+reserved(300000)+delta(200000)=1100000>limit。
	err = CreditUserQuota(50050, 200000)
	assert.ErrorIs(t, err, ErrWischoicerQuotaCapacityExceeded)
	assert.Equal(t, 600000, reloadUserQuota(t, 50050))

	// delta=100000 时 == limit → OK。
	require.NoError(t, CreditUserQuota(50050, 100000))
	assert.Equal(t, 700000, reloadUserQuota(t, 50050))
}

// 消费 RESERVED 凭据时不检查容量：该凭据的 quota 已在 Reserve 阶段计入
// activeReservedQuota，消费只是把 reserved 转为 actual、净额不变。即使
// user.quota + delta > limit（例如退款降级直写把 current 推过 limit），已付款的
// RESERVED 消费仍必须成功，否则用户付了钱到不了账。
func TestConsumeReservedQuotaTx_SucceedsWhenCurrentExceedsLimit(t *testing.T) {
	truncateWischoicerTables(t)
	// 故意把 limit 设到 < 用户 quota + reserved quota，模拟 current 已被退款突破。
	// user.quota=900000, reserved quota=500000 → consume 后 1400000 > limit 1000000。
	setWischoicerCapacity(t, 1000000)
	seedWischoicerUser(t, 50060, 900000)

	// 直接插入 RESERVED 凭据（绕过 reserve 的容量校验，模拟退款把 current 推过 limit
	// 后仍残留的已付款预留）。
	seedWischoicerReservedCredit(t, &WischoicerRechargeCredit{
		OrderNo:         "ORDER_ROLLBACK_060",
		NewAPIUserId:    50060,
		Quota:           500000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
		Status:          WischoicerCreditStatusReserved,
		CacheStatus:     WischoicerCacheStatusPending,
	})

	_, err := CreditExternalRecharge(nil, CreditExternalRechargeRequest{
		OrderNo:         "ORDER_ROLLBACK_060",
		NewApiUserId:    50060,
		Quota:           500000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
		TransactionId:   "TX_060",
		PaidAt:          1720000007,
	})
	require.NoError(t, err)

	// 消费成功：quota 增加（即便已超 limit），凭据转 SUCCESS。
	assert.Equal(t, 1400000, reloadUserQuota(t, 50060))
	c := reloadCredit(t, "ORDER_ROLLBACK_060")
	assert.Equal(t, WischoicerCreditStatusSuccess, c.Status)
	require.NotNil(t, c.ExternalTransactionId)
	assert.Equal(t, "TX_060", *c.ExternalTransactionId)
}

// 软上限可以被退款路径突破，但存储硬界（bigint 后 int64）不能依赖数据库方言兜底。
// 即使 SQLite/迁移后的 PostgreSQL 列允许更宽的中间表达式，应用层也必须在
// users 行锁内拒绝越界，并把此前的 RESERVED→SUCCESS CAS 一并回滚。
func TestConsumeReservedQuotaTx_StorageOverflowRollsBack(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, math.MaxInt32)
	seedWischoicerUser(t, 50062, math.MaxInt64-5)
	seedWischoicerReservedCredit(t, &WischoicerRechargeCredit{
		OrderNo:         "ORDER_CONSUME_OVERFLOW_062",
		NewAPIUserId:    50062,
		Quota:           100,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
		Status:          WischoicerCreditStatusReserved,
		CacheStatus:     WischoicerCacheStatusPending,
	})

	_, err := CreditExternalRecharge(nil, CreditExternalRechargeRequest{
		OrderNo:         "ORDER_CONSUME_OVERFLOW_062",
		NewApiUserId:    50062,
		Quota:           100,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
		TransactionId:   "TX_CONSUME_OVERFLOW_062",
		PaidAt:          1720000011,
	})
	require.ErrorIs(t, err, ErrWischoicerQuotaCapacityExceeded)
	assert.Equal(t, math.MaxInt64-5, reloadUserQuota(t, 50062))
	credit := reloadCredit(t, "ORDER_CONSUME_OVERFLOW_062")
	assert.Equal(t, WischoicerCreditStatusReserved, credit.Status)
	assert.Nil(t, credit.ExternalTransactionId)
}

// 关键回归：RefundUserQuota 降级直写把 user.quota 推过软上限后，已付款 RESERVED 凭据
// 的消费仍能成功。软上限（WISCHOICER_MAX_USER_QUOTA）只是「新预约门槛」，不是物理硬界；
// consumeQuotaForCreditTx 不再检查它，避免退款 fallback 永久阻断已付款 reservation 消费。
// 同时验证：退款降级产生 SysError 审计；新 reservation 仍被软上限守卫正确拒绝。
func TestConsumeReservedQuota_SucceedsAfterRefundBreakthrough(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 1000000)
	// 初始 current=400000，预留 500000（current+reserved=900000 <= limit）。
	seedWischoicerUser(t, 50061, 400000)
	_, err := ReserveExternalRecharge(nil, ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_REFUND_THEN_CONSUME",
		NewApiUserId:    50061,
		Quota:           500000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	})
	require.NoError(t, err)

	// 退款 700000：软上限守卫拒绝（400000 + 500000 + 700000 = 1600000 > limit），降级直写，
	// quota → 1100000 > 软上限。退款必须到账（软上限不是硬界），但降级必须产生 SysError 审计。
	logBuf := captureSysError(t)
	require.NoError(t, RefundUserQuota(50061, 700000))
	require.Equal(t, 1100000, reloadUserQuota(t, 50061))
	assert.Contains(t, logBuf.String(), "falling back to direct increase")

	// 已付款的 RESERVED 凭据仍能成功消费（不被 consumeQuotaForCreditTx 拒绝）。
	result, err := CreditExternalRecharge(nil, CreditExternalRechargeRequest{
		OrderNo:         "ORDER_REFUND_THEN_CONSUME",
		NewApiUserId:    50061,
		Quota:           500000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
		TransactionId:   "TX_REFUND_THEN_CONSUME",
		PaidAt:          1720000009,
	})
	require.NoError(t, err)
	require.True(t, result.Credited)
	// quota = 1100000 + 500000 = 1600000。
	assert.Equal(t, 1600000, reloadUserQuota(t, 50061))
	c := reloadCredit(t, "ORDER_REFUND_THEN_CONSUME")
	assert.Equal(t, WischoicerCreditStatusSuccess, c.Status)

	// 新 reservation 被正确拒绝：current(1600000) + reserved(0) + new(1) > limit。
	_, err = ReserveExternalRecharge(nil, ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_REFUND_THEN_BLOCK",
		NewApiUserId:    50061,
		Quota:           1,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	})
	assert.ErrorIs(t, err, ErrWischoicerQuotaCapacityExceeded)
}

func TestConsumeReservedQuotaTx_ConcurrentOnlyOneCredit(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 50000000)
	seedWischoicerUser(t, 50070, 0)

	_, err := ReserveExternalRecharge(nil, ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_CONCURRENT_070",
		NewApiUserId:    50070,
		Quota:           500000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	})
	require.NoError(t, err)

	req := CreditExternalRechargeRequest{
		OrderNo:         "ORDER_CONCURRENT_070",
		NewApiUserId:    50070,
		Quota:           500000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
		TransactionId:   "TX_070",
		PaidAt:          1720000008,
	}

	const goroutines = 8
	var wg sync.WaitGroup
	wg.Add(goroutines)
	credited := 0
	duplicated := 0
	failed := 0
	var mu sync.Mutex

	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			r, err := CreditExternalRecharge(nil, req)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failed++
				return
			}
			if r.Credited {
				credited++
			} else if r.Duplicate {
				duplicated++
			}
		}()
	}
	wg.Wait()

	assert.Equal(t, 1, credited, "exactly one credit")
	assert.Equal(t, goroutines-1, duplicated, "rest are duplicates")
	assert.Equal(t, 0, failed, "no unexpected failures")
	assert.Equal(t, 500000, reloadUserQuota(t, 50070))
}

// ---------------------------------------------------------------------------
// nullable unique transaction id：多条 NULL 允许
// ---------------------------------------------------------------------------

func TestWischoicerRechargeCredit_MultipleNullTransactionIdAllowed(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 5000000)

	// 两条 RESERVED 凭据都没有 transaction_id（NULL），应同时存在。
	seedWischoicerReservedCredit(t, &WischoicerRechargeCredit{
		OrderNo:         "ORDER_NULL_A",
		NewAPIUserId:    1,
		Quota:           100,
		AmountCents:     1,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
		Status:          WischoicerCreditStatusReserved,
	})
	seedWischoicerReservedCredit(t, &WischoicerRechargeCredit{
		OrderNo:         "ORDER_NULL_B",
		NewAPIUserId:    1,
		Quota:           100,
		AmountCents:     1,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
		Status:          WischoicerCreditStatusReserved,
	})

	var count int64
	require.NoError(t, DB.Model(&WischoicerRechargeCredit{}).Where("external_transaction_id IS NULL").Count(&count).Error)
	assert.EqualValues(t, 2, count)
}

// ---------------------------------------------------------------------------
// 辅助
// ---------------------------------------------------------------------------

func truncateWischoicerTables(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		DB.Exec("DELETE FROM wischoicer_recharge_credits")
		DB.Exec("DELETE FROM users")
	})
}

// captureSysError 捕获 common.SysError 写入 gin.DefaultErrorWriter 的输出，供测试断言
// 降级路径/溢出告警被正确审计。SysError 读取 writer 时持 LogWriterMu.RLock，替换/恢复
// 用 Lock 同步。测试串行运行，不存在并发干扰。
// captureSysLog 同 captureSysError，捕获 common.SysLog 写入 gin.DefaultWriter 的输出。
func captureSysLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	common.LogWriterMu.Lock()
	orig := gin.DefaultWriter
	gin.DefaultWriter = buf
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		common.LogWriterMu.Lock()
		gin.DefaultWriter = orig
		common.LogWriterMu.Unlock()
	})
	return buf
}

func captureSysError(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	common.LogWriterMu.Lock()
	orig := gin.DefaultErrorWriter
	gin.DefaultErrorWriter = buf
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		common.LogWriterMu.Lock()
		gin.DefaultErrorWriter = orig
		common.LogWriterMu.Unlock()
	})
	return buf
}

// ---------------------------------------------------------------------------
// P1-3：IncreaseUserQuota 正向增加路径必须经过容量守卫
// ---------------------------------------------------------------------------

// db=true 路径在 IncreaseUserQuota 内部委托 CreditUserQuota 守卫；
// current + reserved + delta > limit 时拒绝且不改变 quota，delta 使总和恰好等于 limit 时放行。
func TestIncreaseUserQuota_DbTrueBlockedByCapacityGuard(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 1000000)
	seedWischoicerUser(t, 50080, 600000)

	// 预留 300000：current(600000)+reserved(300000)=900000，剩余 100000。
	_, err := ReserveExternalRecharge(nil, ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_GUARD_080",
		NewApiUserId:    50080,
		Quota:           300000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	})
	require.NoError(t, err)

	// delta=200000 使总和 1100000 > limit → 守卫拒绝。
	err = IncreaseUserQuota(50080, 200000, true)
	assert.ErrorIs(t, err, ErrWischoicerQuotaCapacityExceeded)
	assert.Equal(t, 600000, reloadUserQuota(t, 50080))

	// delta=100000 使总和 == limit → 成功。
	require.NoError(t, IncreaseUserQuota(50080, 100000, true))
	assert.Equal(t, 700000, reloadUserQuota(t, 50080))
}

// 管理员显式加额不应被面向支付预约的软上限阻塞。账户余额可以超过单次计费的
// MaxQuota；否则管理员无法给高用量演示或企业账号配置足额余额。
func TestIncreaseUserQuotaByAdmin_AllowsBalanceAboveMaxQuota(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, math.MaxInt32)
	seedWischoicerUser(t, 50113, 31_000_000)

	require.NoError(t, IncreaseUserQuotaByAdmin(50113, 2_450_000_000))
	assert.Equal(t, 2_481_000_000, reloadUserQuota(t, 50113))
}

// ---------------------------------------------------------------------------
// P1-2：RefundUserQuota 退还先前扣除，走守卫并在容量瞬时打满时降级直写
// ---------------------------------------------------------------------------

// 守卫通过时 RefundUserQuota 等价于 CreditUserQuota：current + reserved + delta <= limit 放行。
func TestRefundUserQuota_GuardAdmitsWhenCapacityAvailable(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 1000000)
	seedWischoicerUser(t, 50081, 600000)

	// 预留 300000：current(600000)+reserved(300000)=900000，剩余 100000。
	_, err := ReserveExternalRecharge(nil, ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_REFUND_081",
		NewApiUserId:    50081,
		Quota:           300000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	})
	require.NoError(t, err)

	// 退还 100000 使总和恰好 == limit → 守卫放行，quota 到账。
	require.NoError(t, RefundUserQuota(50081, 100000))
	assert.Equal(t, 700000, reloadUserQuota(t, 50081))
}

// 守卫拒绝时（current + reserved + delta > limit）RefundUserQuota 必须降级直写，
// 保证退款不丢失额度；quota 实际到账，不变量瞬时被突破但无资金损失。
func TestRefundUserQuota_FallbackOnCapacityGuardReject(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 1000000)
	// current(850000) + reserved(100000) = 950000；退款 100000 → 1050000 > limit。
	seedWischoicerUser(t, 50082, 850000)
	_, err := ReserveExternalRecharge(nil, ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_REFUND_082",
		NewApiUserId:    50082,
		Quota:           100000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	})
	require.NoError(t, err)

	// 退还 100000：软上限守卫拒绝但降级直写，quota 必须到账，并产生 SysError 审计。
	logBuf := captureSysError(t)
	require.NoError(t, RefundUserQuota(50082, 100000))
	assert.Equal(t, 950000, reloadUserQuota(t, 50082))
	assert.Contains(t, logBuf.String(), "falling back to direct increase")

	// 后续 Reserve 在容量检查时安全失败：current(950000)+reserved(100000)+new(1) > limit。
	_, err = ReserveExternalRecharge(nil, ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_REFUND_082_BLOCK",
		NewApiUserId:    50082,
		Quota:           1,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	})
	require.ErrorIs(t, err, ErrWischoicerQuotaCapacityExceeded)
}

// 无 RESERVED 时 RefundUserQuota 不会触发降级：守卫必定放行（current + 0 + delta <= limit）。
func TestRefundUserQuota_NoReservationAlwaysAdmitted(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 1000000)
	seedWischoicerUser(t, 50083, 400000)

	require.NoError(t, RefundUserQuota(50083, 500000))
	assert.Equal(t, 900000, reloadUserQuota(t, 50083))
}

// 非正 delta 是 no-op，不会触碰守卫或写库。
func TestRefundUserQuota_NonPositiveDeltaIsNoOp(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 1000000)
	seedWischoicerUser(t, 50084, 300000)

	require.NoError(t, RefundUserQuota(50084, 0))
	require.NoError(t, RefundUserQuota(50084, -5))
	assert.Equal(t, 300000, reloadUserQuota(t, 50084))
}

// 退款叠加会溢出存储硬界（bigint 后 int64）时，RefundUserQuota 拒绝直写、不改变 quota、
// SysError 告警。这是「退款必须到账」的唯一例外——存储溢出无业务解（int64 极难触达，
// 触达通常意味异常积压），需运维人工介入核账。软上限（WISCHOICER_MAX_USER_QUOTA）放到
// MaxInt32（远低于 seed），确保退款先被软上限守卫拒绝再走降级，由降级路径的 storage CAS 兜住。
func TestRefundUserQuota_RejectedWhenStorageOverflow(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, math.MaxInt32)
	// current 接近存储硬界 MaxInt64；叠加 delta 后溢出。
	seedWischoicerUser(t, 50085, math.MaxInt64-100)

	logBuf := captureSysError(t)
	err := RefundUserQuota(50085, 200)
	require.ErrorIs(t, err, ErrWischoicerQuotaOverflow)
	// CAS 拒绝写入，quota 保持不变。
	assert.Equal(t, math.MaxInt64-100, reloadUserQuota(t, 50085))
	// 告警包含溢出关键字，供运维检索。
	assert.Contains(t, logBuf.String(), "overflow storage hard cap")
}

// R5 P1 回归：refundUserQuotaDirectWithStorageCap 的硬界检查必须覆盖
// activeReservedQuota，不能只看 current。反例：current=MaxInt64-150，
// activeReserved=100（Reserve 阶段合法：current+reserved+new<=软上限=MaxInt64），
// refund=100。修复前的 CAS 只查 current+delta<=存储上限
// （MaxInt64-150+100=MaxInt64-50，合法通过），退款成功后 current=MaxInt64-50；
// 后续消费该 100 的 RESERVED 凭据时 consumeQuotaForCreditTx 直接
// current+reservedDelta=MaxInt64-50+100=MaxInt64+50，物理溢出，
// 已付款订单永久死信。修复后退款阶段必须正确拒绝（覆盖 reserved）。
func TestRefundUserQuota_RejectedWhenReservedPlusCurrentWouldOverflow(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, math.MaxInt64)
	seedWischoicerUser(t, 50086, math.MaxInt64-150)

	// Reserve 阶段合法：current(MaxInt64-150) + reserved(0) + new(100) <= 软上限(MaxInt64)。
	_, err := ReserveExternalRecharge(nil, ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_OVERFLOW_086",
		NewApiUserId:    50086,
		Quota:           100,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	})
	require.NoError(t, err)

	// 退款 100：current+delta=MaxInt64-50 本身不溢出，但 current+reserved+delta
	// =MaxInt64-150+100+100=MaxInt64+50 会溢出，必须被拒绝。
	logBuf := captureSysError(t)
	err = RefundUserQuota(50086, 100)
	require.ErrorIs(t, err, ErrWischoicerQuotaOverflow)
	assert.Equal(t, math.MaxInt64-150, reloadUserQuota(t, 50086))
	assert.Contains(t, logBuf.String(), "overflow storage hard cap (int64) including active reservations")

	// 已付款的 RESERVED 凭据仍能安全消费（未被退款推向溢出）。
	result, err := CreditExternalRecharge(nil, CreditExternalRechargeRequest{
		OrderNo:         "ORDER_OVERFLOW_086",
		NewApiUserId:    50086,
		Quota:           100,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
		TransactionId:   "TX_OVERFLOW_086",
		PaidAt:          1720000010,
	})
	require.NoError(t, err)
	require.True(t, result.Credited)
	assert.Equal(t, math.MaxInt64-50, reloadUserQuota(t, 50086))
}

// R5 P1 回归：软上限拒绝触发降级，但覆盖 reserved 后仍在存储硬界（bigint int64）内时正常降级到账。
func TestRefundUserQuota_FallbackSucceedsWhenReservedWithinStorageCap(t *testing.T) {
	truncateWischoicerTables(t)
	// 软上限设较低，确保退款先被软上限拒绝再走降级；降级路径的存储硬界检查
	// （current+reserved+delta<=MaxInt64）仍应放行（值远低于存储上限）。
	setWischoicerCapacity(t, math.MaxInt32-800)
	seedWischoicerUser(t, 50087, math.MaxInt32-1000)

	_, err := ReserveExternalRecharge(nil, ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_OVERFLOW_087",
		NewApiUserId:    50087,
		Quota:           100,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	})
	require.NoError(t, err)

	// 软上限：current+reserved+delta = (MaxInt32-1000)+100+200 = MaxInt32-700 > limit(MaxInt32-800) → 拒绝，降级。
	// 存储硬界：MaxInt32-700 <= MaxInt64 → 放行。
	logBuf := captureSysError(t)
	require.NoError(t, RefundUserQuota(50087, 200))
	assert.Equal(t, math.MaxInt32-800, reloadUserQuota(t, 50087))
	assert.Contains(t, logBuf.String(), "falling back to direct increase")
}

// R5 P1 回归：并发退款时，若两者叠加会推过硬界（覆盖 reserved），只有一个能成功，
// 验证锁 user 行 + 事务重试下 CAS/锁生效，不会出现双写导致的物理溢出。
func TestRefundUserQuota_ConcurrentOnlyOneSucceedsWhenWouldOverflow(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, math.MaxInt64)
	seedWischoicerUser(t, 50088, math.MaxInt64-150)

	_, err := ReserveExternalRecharge(nil, ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_OVERFLOW_088",
		NewApiUserId:    50088,
		Quota:           100,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	})
	require.NoError(t, err)

	// 每次退款 60：current(MaxInt64-150)+reserved(100)+60 = MaxInt64+10，单次已溢出，
	// 两次并发都应被拒绝（每次都会溢出，不存在"仅一次安全"的情形，用于验证串行化下
	// 两次都被正确拒绝、quota 保持不变、无并发数据竞争造成的意外通过）。
	const attempts = 2
	var wg sync.WaitGroup
	wg.Add(attempts)
	errCount := 0
	var mu sync.Mutex
	for i := 0; i < attempts; i++ {
		go func() {
			defer wg.Done()
			err := RefundUserQuota(50088, 60)
			mu.Lock()
			defer mu.Unlock()
			if errors.Is(err, ErrWischoicerQuotaOverflow) {
				errCount++
			}
		}()
	}
	wg.Wait()

	assert.Equal(t, attempts, errCount, "both refunds should be rejected, neither may overflow the storage cap")
	assert.Equal(t, math.MaxInt64-150, reloadUserQuota(t, 50088))
}

// ---------------------------------------------------------------------------
// P1-5：删除用户与创建预留的 TOCTOU
// ---------------------------------------------------------------------------

// DeleteUserById/HardDeleteUserById 被拦时用户不能被删除：事务内重查发现预留即回滚，
// 软删除的 deleted_at 保持 NULL，硬删除不发生物理删除。
func TestDeleteUserById_NoDeleteWhenReservationBlocks(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 5000000)
	seedWischoicerUser(t, 50090, 0)

	_, err := ReserveExternalRecharge(nil, ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_TOCTOU_090",
		NewApiUserId:    50090,
		Quota:           500000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	})
	require.NoError(t, err)

	// 软删除被拦，deleted_at 保持 NULL。
	_, err = DeleteUserById(50090)
	require.Error(t, err)
	var user User
	require.NoError(t, DB.Unscoped().Where("id = ?", 50090).First(&user).Error)
	assert.False(t, user.DeletedAt.Valid)

	// 硬删除同样被拦，行仍在。
	_, err = HardDeleteUserById(50090)
	require.Error(t, err)
	var count int64
	DB.Unscoped().Model(&User{}).Where("id = ?", 50090).Count(&count)
	assert.Equal(t, int64(1), count)
}

// TestDeleteVsReserve_NoLostReservation 并发跑删除与预留，断言不会出现
// 「用户已删除 且 存在活跃 RESERVED 预留」的丢失状态。
//
// SQLite 单写连接下退化为串行；MySQL/PostgreSQL 的 lockForUpdate(FOR UPDATE)
// 才让删除事务与 reserve 事务在 user 行上真正串行化，覆盖 TOCTOU 竞态。
// 本测试在 MySQL/PG CI 下回归保护该不变量。
func TestDeleteVsReserve_NoLostReservation(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 5000000)
	seedWischoicerUser(t, 50091, 0)

	const deleters = 2
	const reservers = 3
	var wg sync.WaitGroup
	wg.Add(deleters + reservers)

	for i := 0; i < deleters; i++ {
		go func() {
			defer wg.Done()
			_, _ = DeleteUserById(50091)
		}()
	}
	for i := 0; i < reservers; i++ {
		go func(idx int) {
			defer wg.Done()
			_, _ = ReserveExternalRecharge(nil, ReserveExternalRechargeRequest{
				OrderNo:         fmt.Sprintf("ORDER_RACE_%d", idx),
				NewApiUserId:    50091,
				Quota:           100000,
				AmountCents:     1000,
				Currency:        "CNY",
				PaymentProvider: "wischoicer_wechat",
			})
		}(i)
	}
	wg.Wait()

	// 不变量：用户被（软）删除时不能残留活跃 RESERVED 预留。
	var user User
	err := DB.Where("id = ?", 50091).First(&user).Error
	userGone := errors.Is(err, gorm.ErrRecordNotFound)
	hasReserved, _ := HasActiveWischoicerReservation(50091)
	if userGone && hasReserved {
		t.Fatalf("TOCTOU: user deleted but active reservation remains")
	}
}

// ---------------------------------------------------------------------------
// R6 P1-4：CreditPaidTopUp / CreditPaidTopUpTx — 已收款到账不可被软上限拒绝
// ---------------------------------------------------------------------------

// 容量充足时 CreditPaidTopUp 等价于 CreditUserQuota：正常走软上限守卫放行。
func TestCreditPaidTopUp_GuardAdmitsWhenCapacityAvailable(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 1000000)
	seedWischoicerUser(t, 50100, 600000)

	require.NoError(t, CreditPaidTopUp(50100, 100000))
	assert.Equal(t, 700000, reloadUserQuota(t, 50100))
}

// 软上限拒绝时 CreditPaidTopUp 必须降级直写，保证已收款的充值不丢失额度。
func TestCreditPaidTopUp_FallbackOnCapacityGuardReject(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 1000000)
	// current(850000) + reserved(100000) = 950000；到账 100000 → 1050000 > limit。
	seedWischoicerUser(t, 50101, 850000)
	_, err := ReserveExternalRecharge(nil, ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_PAIDTOPUP_101",
		NewApiUserId:    50101,
		Quota:           100000,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	})
	require.NoError(t, err)

	logBuf := captureSysError(t)
	require.NoError(t, CreditPaidTopUp(50101, 100000))
	assert.Equal(t, 950000, reloadUserQuota(t, 50101))
	assert.Contains(t, logBuf.String(), "paid topup credit rejected by soft cap, falling back to direct increase")
}

// 降级直写叠加会溢出存储硬界（bigint int64）时拒绝，不改变 quota，SysError 告警——
// 已收款到账也不能突破存储硬界，这是唯一例外（需运维人工介入核账）。
func TestCreditPaidTopUp_RejectedWhenStorageOverflow(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, math.MaxInt32)
	seedWischoicerUser(t, 50102, math.MaxInt64-100)

	logBuf := captureSysError(t)
	err := CreditPaidTopUp(50102, 200)
	require.ErrorIs(t, err, ErrWischoicerQuotaOverflow)
	assert.Equal(t, math.MaxInt64-100, reloadUserQuota(t, 50102))
	assert.Contains(t, logBuf.String(), "paid topup credit rejected: would overflow storage hard cap")
}

// CreditUserQuotaTx 的 checked 相加（R2 补充直测）：current+reserved+delta 接近 MaxInt64
// 时直接相加会 wrap 绕过软上限，分步 checked 必须拒绝（容量超限，ErrWischoicerQuotaCapacityExceeded）。
func TestCreditUserQuotaTx_RejectedWhenStorageOverflow(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, math.MaxInt64)
	seedWischoicerUser(t, 50091, math.MaxInt64-100)
	seedWischoicerReservedCredit(t, &WischoicerRechargeCredit{
		OrderNo:         "ORDER_CREDIT_OVF_091",
		NewAPIUserId:    50091,
		Quota:           100,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
		Status:          WischoicerCreditStatusReserved,
	})

	err := runWischoicerTx(func(tx *gorm.DB) error {
		return CreditUserQuotaTx(nil, tx, 50091, 200)
	})
	require.ErrorIs(t, err, ErrWischoicerQuotaCapacityExceeded)
	assert.Equal(t, math.MaxInt64-100, reloadUserQuota(t, 50091))
}

// ReserveExternalRecharge 的 checked 相加（R2 补充直测）：current+reserved+new 接近
// MaxInt64 时 wrap 必须被准入守卫拒绝（容量超限），不能绕过软上限。
func TestReserveExternalRecharge_RejectedWhenStorageOverflow(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, math.MaxInt64)
	seedWischoicerUser(t, 50092, math.MaxInt64-100)

	_, err := ReserveExternalRecharge(nil, ReserveExternalRechargeRequest{
		OrderNo:         "ORDER_RESERVE_OVF_092",
		NewApiUserId:    50092,
		Quota:           200,
		AmountCents:     1000,
		Currency:        "CNY",
		PaymentProvider: "wischoicer_wechat",
	})
	require.ErrorIs(t, err, ErrWischoicerQuotaCapacityExceeded)
	assert.Equal(t, math.MaxInt64-100, reloadUserQuota(t, 50092))
}

// 非正 delta 是 no-op。
func TestCreditPaidTopUp_NonPositiveDeltaIsNoOp(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 1000000)
	seedWischoicerUser(t, 50103, 300000)

	require.NoError(t, CreditPaidTopUp(50103, 0))
	require.NoError(t, CreditPaidTopUp(50103, -5))
	assert.Equal(t, 300000, reloadUserQuota(t, 50103))
}

// ---------------------------------------------------------------------------
// R6 P1-6：SetUserQuota — 管理员 override 允许账户余额超过单次计费 MaxQuota
// ---------------------------------------------------------------------------

// 正常范围内 override 成功，不受软上限限制（管理员显式管理行为）。
func TestSetUserQuota_SucceedsWithinHardCap(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 1000) // 软上限很小，override 不应受它限制。
	seedWischoicerUser(t, 50110, 500000)

	require.NoError(t, SetUserQuota(50110, 900000))
	assert.Equal(t, 900000, reloadUserQuota(t, 50110))
}

// 账户余额不是单次计费值，允许超过 MaxQuota。
func TestSetUserQuota_AllowsBalanceAboveMaxQuota(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, math.MaxInt32)
	seedWischoicerUser(t, 50111, 100)

	require.NoError(t, SetUserQuota(50111, 2_481_000_000))
	assert.Equal(t, 2_481_000_000, reloadUserQuota(t, 50111))
}

// 负数仍属于非法参数。
func TestSetUserQuota_RejectsInvalidArgument(t *testing.T) {
	truncateWischoicerTables(t)
	setWischoicerCapacity(t, 1000000)
	seedWischoicerUser(t, 50112, 0)

	require.ErrorIs(t, SetUserQuota(50112, -1), ErrWischoicerInvalidArgument)
	assert.Equal(t, 0, reloadUserQuota(t, 50112))
}

// ---------------------------------------------------------------------------
// 令牌通用原语：EnsureToken / AdjustTokenQuota / 兑付视图 / 汇率复核
// ---------------------------------------------------------------------------

func prepareTokenQuotaTables(t *testing.T) {
	t.Helper()
	require.NoError(t, DB.AutoMigrate(&TokenQuotaAdjustment{}, &WischoicerRechargeCredit{}))
	t.Cleanup(func() {
		DB.Exec("DELETE FROM token_quota_adjustments")
		DB.Exec("DELETE FROM tokens")
		DB.Exec("DELETE FROM wischoicer_recharge_credits")
		DB.Exec("DELETE FROM users")
	})
}

func seedManagedToken(t *testing.T, userID int, name, key string, status, remain int, mutate ...func(*Token)) *Token {
	t.Helper()
	token := &Token{
		UserId: userID, Name: name, Key: key, Status: status, RemainQuota: remain,
		CreatedTime: 1700000000, AccessedTime: 1700000000, ExpiredTime: -1,
	}
	for _, apply := range mutate {
		apply(token)
	}
	require.NoError(t, DB.Create(token).Error)
	return token
}

func reloadToken(t *testing.T, id int) Token {
	t.Helper()
	var token Token
	require.NoError(t, DB.Where("id = ?", id).First(&token).Error)
	return token
}

func countTokenQuotaAdjustments(t *testing.T, userID int, key string) int64 {
	t.Helper()
	var count int64
	require.NoError(t, DB.Model(&TokenQuotaAdjustment{}).
		Where("user_id = ? AND idempotency_key = ?", userID, key).Count(&count).Error)
	return count
}

// testMaxTokenQuota 是测试里给调额用的余额上限，远大于任何用例的额度。
const testMaxTokenQuota = 1 << 40

var managedTokenEnsure = EnsureTokenRequest{
	UserID: 70001, Name: "studio-a1b2c3d4-u-1", ModelLimitsEnabled: true, ModelLimits: "deepseek-v4-flash-0731",
}

// 首次创建一把 0 额度、永不过期、锁定模型、不可查账号额度的令牌；再次调用返回同一把。
func TestEnsureToken_CreatesThenReturnsSameToken(t *testing.T) {
	prepareTokenQuotaTables(t)
	seedWischoicerUser(t, 70001, 0)

	first, err := EnsureToken(managedTokenEnsure)
	require.NoError(t, err)
	require.True(t, first.Created)
	assert.Equal(t, 48, len(first.Token.Key))
	assert.Equal(t, common.TokenStatusEnabled, first.Token.Status)
	assert.Equal(t, int64(-1), first.Token.ExpiredTime)
	assert.Equal(t, 0, first.Token.RemainQuota)
	assert.False(t, first.Token.UnlimitedQuota)
	assert.False(t, first.Token.AllowUserQuotaQuery)
	assert.True(t, first.Token.ModelLimitsEnabled)
	assert.Equal(t, "deepseek-v4-flash-0731", first.Token.ModelLimits)

	second, err := EnsureToken(managedTokenEnsure)
	require.NoError(t, err)
	assert.False(t, second.Created)
	assert.Equal(t, first.Token.Id, second.Token.Id)
	assert.Equal(t, first.Token.Key, second.Token.Key)
	var count int64
	require.NoError(t, DB.Model(&Token{}).Where("user_id = ?", 70001).Count(&count).Error)
	assert.Equal(t, int64(1), count)

	// 同名令牌按用户隔离：另一个用户拿到的是自己的另一把。
	seedWischoicerUser(t, 70002, 0)
	other, err := EnsureToken(EnsureTokenRequest{UserID: 70002, Name: managedTokenEnsure.Name, ModelLimitsEnabled: true, ModelLimits: "m"})
	require.NoError(t, err)
	assert.True(t, other.Created)
	assert.NotEqual(t, first.Token.Id, other.Token.Id)
}

// 同名令牌的关键属性与要求不一致时拒绝，绝不把一把被人工改过的令牌交出去。
func TestEnsureToken_RejectsConflictingAttributes(t *testing.T) {
	prepareTokenQuotaTables(t)
	seedWischoicerUser(t, 70001, 0)

	// 每个属性单独冲突，其余属性与要求保持一致，确保拒绝来自被改的那一项。
	conflicts := []struct {
		name   string
		mutate func(*Token)
	}{
		{"unlimited quota", func(token *Token) { token.UnlimitedQuota = true }},
		{"can query account quota", func(token *Token) { token.AllowUserQuotaQuery = true }},
		{"other model limit", func(token *Token) { token.ModelLimits = "gpt-5" }},
		{"model limit disabled", func(token *Token) { token.ModelLimitsEnabled = false }},
		{"expired", func(token *Token) { token.ExpiredTime = 1699999999 }},
		{"expiring in the future", func(token *Token) { token.ExpiredTime = 4102444800 }},
		{"hidden by an admin", func(token *Token) { token.Hidden = true }},
	}
	for i, tc := range conflicts {
		require.NoError(t, DB.Where("user_id = ?", 70001).Delete(&Token{}).Error)
		seedManagedToken(t, 70001, managedTokenEnsure.Name, fmt.Sprintf("conflict-key-%02d-0000000000000000000000000", i),
			common.TokenStatusEnabled, 0, func(token *Token) {
				token.ModelLimitsEnabled, token.ModelLimits = true, managedTokenEnsure.ModelLimits
				tc.mutate(token)
			})
		_, err := EnsureToken(managedTokenEnsure)
		require.ErrorIs(t, err, ErrTokenEnsureConflict, tc.name)
	}

	// 已软删除的同名令牌不算存在。
	require.NoError(t, DB.Where("user_id = ?", 70001).Delete(&Token{}).Error)
	created, err := EnsureToken(managedTokenEnsure)
	require.NoError(t, err)
	assert.True(t, created.Created)
}

// 令牌数量上限、非法名称与不存在的用户都要被拒。
func TestEnsureToken_RespectsLimitsAndValidation(t *testing.T) {
	prepareTokenQuotaTables(t)
	seedWischoicerUser(t, 70001, 0)
	tokenSetting := operation_setting.GetTokenSetting()
	originalMax := tokenSetting.MaxUserTokens
	t.Cleanup(func() { tokenSetting.MaxUserTokens = originalMax })
	tokenSetting.MaxUserTokens = 1

	first, err := EnsureToken(managedTokenEnsure)
	require.NoError(t, err)
	_, err = EnsureToken(EnsureTokenRequest{UserID: 70001, Name: "studio-a1b2c3d4-u-1-second", ModelLimitsEnabled: true, ModelLimits: "m"})
	require.ErrorIs(t, err, ErrTokenEnsureLimitReached)

	// 已存在的同名令牌不受数量上限影响，仍可取回。
	again, err := EnsureToken(managedTokenEnsure)
	require.NoError(t, err)
	assert.Equal(t, first.Token.Id, again.Token.Id)

	_, err = EnsureToken(EnsureTokenRequest{UserID: 70001, Name: "", ModelLimitsEnabled: true, ModelLimits: "m"})
	require.ErrorIs(t, err, ErrTokenQuotaAdjustmentInvalid)
	_, err = EnsureToken(EnsureTokenRequest{UserID: 70001, Name: strings.Repeat("n", 51), ModelLimitsEnabled: true, ModelLimits: "m"})
	require.ErrorIs(t, err, ErrTokenQuotaAdjustmentInvalid)
	_, err = EnsureToken(EnsureTokenRequest{UserID: 79999, Name: "studio-a1b2c3d4-u-9", ModelLimitsEnabled: true, ModelLimits: "m"})
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
}

// 同一幂等键只加一次额度；已耗尽的令牌随之恢复可用；流水记录调整前后余额。
func TestAdjustTokenQuota_AddsOnceAndRestoresExhausted(t *testing.T) {
	prepareTokenQuotaTables(t)
	seedWischoicerUser(t, 70001, 0)
	token := seedManagedToken(t, 70001, managedTokenEnsure.Name, "quota-key-00000000000000000000000001",
		common.TokenStatusExhausted, 0)
	req := AdjustTokenQuotaRequest{UserID: 70001, TokenID: token.Id, Delta: 5_000_000, IdempotencyKey: "recharge:ORD-1", MaxRemainQuota: testMaxTokenQuota}

	result, err := AdjustTokenQuota(req)
	require.NoError(t, err)
	assert.False(t, result.Duplicate)
	assert.Equal(t, 5_000_000, result.RemainQuota)
	assert.Equal(t, common.TokenStatusEnabled, result.Status)
	reloaded := reloadToken(t, token.Id)
	assert.Equal(t, 5_000_000, reloaded.RemainQuota)
	assert.Equal(t, common.TokenStatusEnabled, reloaded.Status)
	var adjustment TokenQuotaAdjustment
	require.NoError(t, DB.Where("user_id = ? AND idempotency_key = ?", 70001, req.IdempotencyKey).First(&adjustment).Error)
	assert.Equal(t, 0, adjustment.RemainBefore)
	assert.Equal(t, 5_000_000, adjustment.RemainAfter)
	assert.Equal(t, token.Id, adjustment.TokenId)

	replay, err := AdjustTokenQuota(req)
	require.NoError(t, err)
	assert.True(t, replay.Duplicate)
	assert.Equal(t, 5_000_000, reloadToken(t, token.Id).RemainQuota, "replay must not add quota again")

	_, err = AdjustTokenQuota(AdjustTokenQuotaRequest{
		UserID: 70001, TokenID: token.Id, Delta: 1, IdempotencyKey: req.IdempotencyKey, MaxRemainQuota: testMaxTokenQuota})
	require.ErrorIs(t, err, ErrTokenQuotaAdjustmentConflict)
	other := seedManagedToken(t, 70001, "studio-a1b2c3d4-u-1-b", "quota-key-00000000000000000000000002", common.TokenStatusEnabled, 0)
	_, err = AdjustTokenQuota(AdjustTokenQuotaRequest{
		UserID: 70001, TokenID: other.Id, Delta: 5_000_000, IdempotencyKey: req.IdempotencyKey, MaxRemainQuota: testMaxTokenQuota})
	require.ErrorIs(t, err, ErrTokenQuotaAdjustmentConflict)
	assert.Equal(t, 0, reloadToken(t, other.Id).RemainQuota)
	assert.Equal(t, int64(1), countTokenQuotaAdjustments(t, 70001, req.IdempotencyKey))

	// 不同的幂等键继续累加。
	second, err := AdjustTokenQuota(AdjustTokenQuotaRequest{
		UserID: 70001, TokenID: token.Id, Delta: 2_000_000, IdempotencyKey: "recharge:ORD-2", MaxRemainQuota: testMaxTokenQuota})
	require.NoError(t, err)
	assert.Equal(t, 7_000_000, second.RemainQuota)
}

// 他人的、已删除的、无限额的令牌与非法参数都调不了额，也不留下流水。
func TestAdjustTokenQuota_RejectsForeignDeletedUnlimitedAndInvalid(t *testing.T) {
	prepareTokenQuotaTables(t)
	seedWischoicerUser(t, 70001, 0)
	seedWischoicerUser(t, 70002, 0)
	own := seedManagedToken(t, 70001, "studio-a1b2c3d4-u-1", "quota-key-00000000000000000000000011", common.TokenStatusEnabled, 0)
	foreign := seedManagedToken(t, 70002, "studio-a1b2c3d4-u-2", "quota-key-00000000000000000000000012", common.TokenStatusEnabled, 0)
	unlimited := seedManagedToken(t, 70001, "studio-a1b2c3d4-u-1-x", "quota-key-00000000000000000000000013", common.TokenStatusEnabled, 0,
		func(token *Token) { token.UnlimitedQuota = true })
	deleted := seedManagedToken(t, 70001, "studio-a1b2c3d4-u-1-y", "quota-key-00000000000000000000000014", common.TokenStatusEnabled, 0)
	require.NoError(t, DB.Delete(deleted).Error)

	base := AdjustTokenQuotaRequest{UserID: 70001, TokenID: own.Id, Delta: 100, IdempotencyKey: "recharge:ORD-X", MaxRemainQuota: testMaxTokenQuota}
	cases := map[string]struct {
		mutate func(*AdjustTokenQuotaRequest)
		want   error
	}{
		"foreign token":       {func(r *AdjustTokenQuotaRequest) { r.TokenID = foreign.Id }, ErrTokenQuotaAdjustmentNotFound},
		"deleted token":       {func(r *AdjustTokenQuotaRequest) { r.TokenID = deleted.Id }, ErrTokenQuotaAdjustmentNotFound},
		"unknown token":       {func(r *AdjustTokenQuotaRequest) { r.TokenID = 999999 }, ErrTokenQuotaAdjustmentNotFound},
		"unlimited token":     {func(r *AdjustTokenQuotaRequest) { r.TokenID = unlimited.Id }, ErrTokenQuotaAdjustmentInvalid},
		"zero delta":          {func(r *AdjustTokenQuotaRequest) { r.Delta = 0 }, ErrTokenQuotaAdjustmentInvalid},
		"decrease above max":  {func(r *AdjustTokenQuotaRequest) { r.Delta = -5; r.MaxRemainQuota = 4 }, ErrTokenQuotaAdjustmentInvalid},
		"reject flag on add":  {func(r *AdjustTokenQuotaRequest) { r.RejectIfInsufficient = true }, ErrTokenQuotaAdjustmentInvalid},
		"foreign decrease":    {func(r *AdjustTokenQuotaRequest) { r.TokenID = foreign.Id; r.Delta = -100 }, ErrTokenQuotaAdjustmentNotFound},
		"deleted decrease":    {func(r *AdjustTokenQuotaRequest) { r.TokenID = deleted.Id; r.Delta = -100 }, ErrTokenQuotaAdjustmentNotFound},
		"empty key":           {func(r *AdjustTokenQuotaRequest) { r.IdempotencyKey = "" }, ErrTokenQuotaAdjustmentInvalid},
		"key with whitespace": {func(r *AdjustTokenQuotaRequest) { r.IdempotencyKey = "recharge ORD" }, ErrTokenQuotaAdjustmentInvalid},
		"key too long":        {func(r *AdjustTokenQuotaRequest) { r.IdempotencyKey = strings.Repeat("k", 129) }, ErrTokenQuotaAdjustmentInvalid},
		"delta above max":     {func(r *AdjustTokenQuotaRequest) { r.MaxRemainQuota = 50 }, ErrTokenQuotaAdjustmentInvalid},
	}
	for name, tc := range cases {
		req := base
		tc.mutate(&req)
		_, err := AdjustTokenQuota(req)
		assert.ErrorIs(t, err, tc.want, name)
	}
	assert.Equal(t, int64(0), countTokenQuotaAdjustments(t, 70001, base.IdempotencyKey))
	for _, id := range []int{own.Id, foreign.Id, unlimited.Id} {
		assert.Equal(t, 0, reloadToken(t, id).RemainQuota)
	}

	// 调整后余额不得超过上限；恰好到上限可以。
	limited := AdjustTokenQuotaRequest{UserID: 70001, TokenID: own.Id, Delta: 100, IdempotencyKey: "recharge:ORD-L", MaxRemainQuota: 50}
	_, err := AdjustTokenQuota(limited)
	require.ErrorIs(t, err, ErrTokenQuotaAdjustmentInvalid, "balance above the cap must be rejected")
	limited.MaxRemainQuota = 100
	result, err := AdjustTokenQuota(limited)
	require.NoError(t, err)
	assert.Equal(t, 100, result.RemainQuota)

	// 单次增量在上限内，但加上现有余额会超上限：同样拒绝，余额不变。
	_, err = AdjustTokenQuota(AdjustTokenQuotaRequest{
		UserID: 70001, TokenID: own.Id, Delta: 50, IdempotencyKey: "recharge:ORD-L2", MaxRemainQuota: 120,
	})
	require.ErrorIs(t, err, ErrTokenQuotaAdjustmentInvalid, "balance above the cap must be rejected")
	assert.Equal(t, 100, reloadToken(t, own.Id).RemainQuota)
	assert.Equal(t, int64(0), countTokenQuotaAdjustments(t, 70001, "recharge:ORD-L2"))
}

// 同一幂等键并发调用只加一次额度、只落一条流水。
func TestAdjustTokenQuota_ConcurrentSameKeyAddsOnce(t *testing.T) {
	prepareTokenQuotaTables(t)
	seedWischoicerUser(t, 70001, 0)
	token := seedManagedToken(t, 70001, managedTokenEnsure.Name, "quota-key-00000000000000000000000021", common.TokenStatusEnabled, 0)

	const callers = 8
	outcomes := make([]bool, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, err := AdjustTokenQuota(AdjustTokenQuotaRequest{
				UserID: 70001, TokenID: token.Id, Delta: 1_000_000, IdempotencyKey: "recharge:ORD-C", MaxRemainQuota: testMaxTokenQuota})
			outcomes[i] = err == nil && !result.Duplicate
		}()
	}
	wg.Wait()

	applied := 0
	for _, appliedOnce := range outcomes {
		if appliedOnce {
			applied++
		}
	}
	assert.Equal(t, 1, applied, "exactly one caller applies the adjustment")
	assert.Equal(t, 1_000_000, reloadToken(t, token.Id).RemainQuota)
	assert.Equal(t, int64(1), countTokenQuotaAdjustments(t, 70001, "recharge:ORD-C"))
}

// 兑付视图：账号余额、有限额令牌的正余额合计与负余额数量；无限额与他人令牌不计入。
func TestGetTokenQuotaSolvency_SumsOwnLimitedTokens(t *testing.T) {
	prepareTokenQuotaTables(t)
	seedWischoicerUser(t, 70001, 100)
	seedWischoicerUser(t, 70002, 0)
	seedManagedToken(t, 70001, "a", "solvency-key-0000000000000000000000031", common.TokenStatusEnabled, 30)
	seedManagedToken(t, 70001, "b", "solvency-key-0000000000000000000000032", common.TokenStatusEnabled, -5)
	seedManagedToken(t, 70001, "c", "solvency-key-0000000000000000000000033", common.TokenStatusEnabled, 0)
	seedManagedToken(t, 70001, "d", "solvency-key-0000000000000000000000034", common.TokenStatusEnabled, 999,
		func(token *Token) { token.UnlimitedQuota = true })
	seedManagedToken(t, 70001, "e", "solvency-key-0000000000000000000000035", common.TokenStatusEnabled, 777)
	require.NoError(t, DB.Where("name = ?", "e").Delete(&Token{}).Error)
	seedManagedToken(t, 70002, "f", "solvency-key-0000000000000000000000036", common.TokenStatusEnabled, 700)

	solvency, err := GetTokenQuotaSolvency(70001)
	require.NoError(t, err)
	assert.Equal(t, 100, solvency.UserQuota)
	assert.Equal(t, 30, solvency.PositiveTokenQuotaSum)
	assert.Equal(t, int64(1), solvency.NegativeTokenCount)

	_, err = GetTokenQuotaSolvency(0)
	require.ErrorIs(t, err, ErrTokenQuotaAdjustmentInvalid)
}

// 汇率复核用最近一笔已入账凭据按 billing 公式核对；没有凭据时视为一致。
func TestWischoicerRechargePricingConsistent_MatchesBillingFormula(t *testing.T) {
	prepareTokenQuotaTables(t)
	seedWischoicerUser(t, 70001, 0)

	consistent, err := WischoicerRechargePricingConsistent(500000)
	require.NoError(t, err)
	assert.True(t, consistent, "nothing to compare against yet")

	seedWischoicerReservedCredit(t, &WischoicerRechargeCredit{
		OrderNo: "PRICING_RELEASED", NewAPIUserId: 70001, Quota: 999, AmountCents: 1000, Currency: "CNY",
		PaymentProvider: "wischoicer_wechat", Status: WischoicerCreditStatusReleased,
	})
	seedWischoicerReservedCredit(t, &WischoicerRechargeCredit{
		OrderNo: "PRICING_OLD", NewAPIUserId: 70001, Quota: 123, AmountCents: 1000, Currency: "CNY",
		PaymentProvider: "wischoicer_wechat", Status: WischoicerCreditStatusSuccess,
	})
	seedWischoicerReservedCredit(t, &WischoicerRechargeCredit{
		OrderNo: "PRICING_LATEST", NewAPIUserId: 70001, Quota: 5_000_000, AmountCents: 1000, Currency: "CNY",
		PaymentProvider: "wischoicer_wechat", Status: WischoicerCreditStatusSuccess,
	})

	consistent, err = WischoicerRechargePricingConsistent(500000)
	require.NoError(t, err)
	assert.True(t, consistent, "latest credited order matches (1000 × 500000 + 50) / 100")
	consistent, err = WischoicerRechargePricingConsistent(400000)
	require.NoError(t, err)
	assert.False(t, consistent, "a stale rate must be reported as out of sync")
	consistent, err = WischoicerRechargePricingConsistent(0)
	require.NoError(t, err)
	assert.False(t, consistent)
}

// 从上一版结构升级：已有令牌与流水数据在重复迁移后保持不变。
func TestTokenQuotaAdjustment_MigrateIsIdempotentAndKeepsData(t *testing.T) {
	prepareTokenQuotaTables(t)
	seedWischoicerUser(t, 70001, 0)
	token := seedManagedToken(t, 70001, managedTokenEnsure.Name, "quota-key-00000000000000000000000041", common.TokenStatusEnabled, 10)
	_, err := AdjustTokenQuota(AdjustTokenQuotaRequest{
		UserID: 70001, TokenID: token.Id, Delta: 90, IdempotencyKey: "recharge:ORD-M", MaxRemainQuota: testMaxTokenQuota})
	require.NoError(t, err)

	for range 2 {
		require.NoError(t, DB.AutoMigrate(&Token{}, &TokenQuotaAdjustment{}))
	}
	assert.Equal(t, 100, reloadToken(t, token.Id).RemainQuota)
	assert.Equal(t, int64(1), countTokenQuotaAdjustments(t, 70001, "recharge:ORD-M"))
	assert.True(t, DB.Migrator().HasIndex(&TokenQuotaAdjustment{}, "uk_token_adj_user_idem"))
	assert.True(t, DB.Migrator().HasIndex(&TokenQuotaAdjustment{}, "idx_token_adj_token_created"))
}

// 管理员隐藏的令牌按不存在处理；被禁用或已过期的令牌不收额度：钱不能进一把用不了的令牌。
func TestAdjustTokenQuota_SkipsHiddenDisabledAndExpiredTokens(t *testing.T) {
	prepareTokenQuotaTables(t)
	seedWischoicerUser(t, 70001, 0)
	hidden := seedManagedToken(t, 70001, "hidden", "state-key-00000000000000000000000051", common.TokenStatusEnabled, 0,
		func(token *Token) { token.Hidden = true })
	disabled := seedManagedToken(t, 70001, "disabled", "state-key-00000000000000000000000052", common.TokenStatusDisabled, 0)
	expired := seedManagedToken(t, 70001, "expired", "state-key-00000000000000000000000053", common.TokenStatusExpired, 0,
		func(token *Token) { token.ExpiredTime = 1699999999 })
	enabledButPastExpiry := seedManagedToken(t, 70001, "past-expiry", "state-key-00000000000000000000000054", common.TokenStatusEnabled, 0,
		func(token *Token) { token.ExpiredTime = 1699999999 })

	for i, tc := range []struct {
		token *Token
		want  error
	}{
		{hidden, ErrTokenQuotaAdjustmentNotFound},
		{disabled, ErrTokenQuotaAdjustmentUnavailable},
		{expired, ErrTokenQuotaAdjustmentUnavailable},
		{enabledButPastExpiry, ErrTokenQuotaAdjustmentUnavailable},
	} {
		key := fmt.Sprintf("recharge:STATE-%d", i)
		_, err := AdjustTokenQuota(AdjustTokenQuotaRequest{
			UserID: 70001, TokenID: tc.token.Id, Delta: 100, IdempotencyKey: key, MaxRemainQuota: testMaxTokenQuota,
		})
		require.ErrorIs(t, err, tc.want)
		assert.Equal(t, 0, reloadToken(t, tc.token.Id).RemainQuota)
		assert.Equal(t, int64(0), countTokenQuotaAdjustments(t, 70001, key))
	}

	// 状态是「额度耗尽」的令牌仍然可以收额度，这正是充值的用途。
	exhausted := seedManagedToken(t, 70001, "exhausted", "state-key-00000000000000000000000055", common.TokenStatusExhausted, 0)
	result, err := AdjustTokenQuota(AdjustTokenQuotaRequest{
		UserID: 70001, TokenID: exhausted.Id, Delta: 100, IdempotencyKey: "recharge:STATE-ok", MaxRemainQuota: testMaxTokenQuota,
	})
	require.NoError(t, err)
	assert.Equal(t, common.TokenStatusEnabled, result.Status)
}

// 流水写入后令牌更新失败：整笔事务回滚，不留下流水，同一个键重试可以成功。
func TestAdjustTokenQuota_RollsBackWhenTokenUpdateFails(t *testing.T) {
	prepareTokenQuotaTables(t)
	seedWischoicerUser(t, 70001, 0)
	token := seedManagedToken(t, 70001, "rollback", "state-key-00000000000000000000000061", common.TokenStatusEnabled, 10)
	injected := errors.New("injected: token update failure")
	const callback = "test:token_quota_update_failure"
	require.NoError(t, DB.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Table == "tokens" {
			_ = tx.AddError(injected)
		}
	}))
	t.Cleanup(func() { _ = DB.Callback().Update().Remove(callback) })

	req := AdjustTokenQuotaRequest{UserID: 70001, TokenID: token.Id, Delta: 500, IdempotencyKey: "recharge:ROLLBACK", MaxRemainQuota: testMaxTokenQuota}
	_, err := AdjustTokenQuota(req)
	require.ErrorIs(t, err, injected)
	assert.Equal(t, 10, reloadToken(t, token.Id).RemainQuota, "quota must stay at its pre-adjustment value")
	assert.Equal(t, int64(0), countTokenQuotaAdjustments(t, 70001, req.IdempotencyKey), "the ledger row must roll back with the quota update")

	require.NoError(t, DB.Callback().Update().Remove(callback))
	result, err := AdjustTokenQuota(req)
	require.NoError(t, err)
	assert.False(t, result.Duplicate)
	assert.Equal(t, 510, reloadToken(t, token.Id).RemainQuota)
}

// 上限必须为正：没有上限的调用直接拒绝，极大增量不会绕过保护造成回绕。
func TestAdjustTokenQuota_RequiresPositiveCap(t *testing.T) {
	prepareTokenQuotaTables(t)
	seedWischoicerUser(t, 70001, 0)
	token := seedManagedToken(t, 70001, "cap", "state-key-00000000000000000000000071", common.TokenStatusEnabled, 100)

	for i, cap := range []int{0, -1} {
		_, err := AdjustTokenQuota(AdjustTokenQuotaRequest{
			UserID: 70001, TokenID: token.Id, Delta: math.MaxInt, IdempotencyKey: fmt.Sprintf("recharge:CAP-%d", i), MaxRemainQuota: cap,
		})
		require.ErrorIs(t, err, ErrTokenQuotaAdjustmentInvalid, "cap %d", cap)
	}
	_, err := AdjustTokenQuota(AdjustTokenQuotaRequest{
		UserID: 70001, TokenID: token.Id, Delta: math.MaxInt, IdempotencyKey: "recharge:CAP-max", MaxRemainQuota: math.MaxInt,
	})
	require.ErrorIs(t, err, ErrTokenQuotaAdjustmentInvalid, "100 + MaxInt must not wrap")
	assert.Equal(t, 100, reloadToken(t, token.Id).RemainQuota)
	assert.Equal(t, int64(0), countTokenQuotaAdjustments(t, 70001, "recharge:CAP-max"))

	// 恰好到上限可以。
	result, err := AdjustTokenQuota(AdjustTokenQuotaRequest{
		UserID: 70001, TokenID: token.Id, Delta: 900, IdempotencyKey: "recharge:CAP-edge", MaxRemainQuota: 1000,
	})
	require.NoError(t, err)
	assert.Equal(t, 1000, result.RemainQuota)
}

// ---------------------------------------------------------------------------
// 令牌安全减额：与加额共用幂等流水，余额不足时按实际可扣减额结算或整笔拒绝
// ---------------------------------------------------------------------------

func decreaseRequest(userID, tokenID, amount int, key string) AdjustTokenQuotaRequest {
	return AdjustTokenQuotaRequest{UserID: userID, TokenID: tokenID, Delta: -amount, IdempotencyKey: key, MaxRemainQuota: testMaxTokenQuota}
}

// 减额只扣余额、不动状态、不动已用额度；扣到 0 后由 ValidateUserToken 按耗尽语义拒绝，
// 之后加额恢复可用。余额不足时按实际可扣减额结算并如实返回。
func TestAdjustTokenQuota_DecreaseClampsToBalanceAndExhaustsToken(t *testing.T) {
	prepareTokenQuotaTables(t)
	seedWischoicerUser(t, 70001, 0)
	token := seedManagedToken(t, 70001, "decrease", "decrease-key-0000000000000000000000001", common.TokenStatusEnabled, 100,
		func(token *Token) { token.UsedQuota = 40 })

	result, err := AdjustTokenQuota(decreaseRequest(70001, token.Id, 30, "quota:DEC-1"))
	require.NoError(t, err)
	assert.False(t, result.Duplicate)
	assert.Equal(t, -30, result.Delta)
	assert.Equal(t, -30, result.AppliedDelta)
	assert.Equal(t, 70, result.RemainQuota)
	assert.Equal(t, common.TokenStatusEnabled, result.Status)

	// 请求 100，余额只有 70：按 70 结算，扣到 0。
	result, err = AdjustTokenQuota(decreaseRequest(70001, token.Id, 100, "quota:DEC-2"))
	require.NoError(t, err)
	assert.Equal(t, -100, result.Delta)
	assert.Equal(t, -70, result.AppliedDelta, "the caller learns how much was really taken")
	assert.Equal(t, 0, result.RemainQuota)
	assert.Equal(t, common.TokenStatusEnabled, result.Status)
	stored := reloadToken(t, token.Id)
	assert.Equal(t, 0, stored.RemainQuota)
	assert.Equal(t, 40, stored.UsedQuota, "an admin decrease is not consumption")
	assert.Equal(t, common.TokenStatusEnabled, stored.Status)
	_, err = ValidateUserToken(token.Key)
	assert.ErrorIs(t, err, ErrTokenInvalid)
	var ledger TokenQuotaAdjustment
	require.NoError(t, DB.Where("idempotency_key = ?", "quota:DEC-2").First(&ledger).Error)
	assert.Equal(t, -100, ledger.Delta, "the ledger keeps the requested amount so a replay is recognised")
	assert.Equal(t, 70, ledger.RemainBefore)
	assert.Equal(t, 0, ledger.RemainAfter)

	// 余额已是 0：仍作为一次已结算的请求落账，实际扣 0。
	result, err = AdjustTokenQuota(decreaseRequest(70001, token.Id, 50, "quota:DEC-3"))
	require.NoError(t, err)
	assert.Equal(t, 0, result.AppliedDelta)
	assert.Equal(t, common.TokenStatusExhausted, result.Status)

	// 加额照旧补回额度；减额没有改过 status，这里仍是 Enabled。
	result, err = AdjustTokenQuota(AdjustTokenQuotaRequest{
		UserID: 70001, TokenID: token.Id, Delta: 50, IdempotencyKey: "quota:DEC-4", MaxRemainQuota: testMaxTokenQuota})
	require.NoError(t, err)
	assert.Equal(t, 50, result.AppliedDelta)
	assert.Equal(t, common.TokenStatusEnabled, result.Status)
	_, err = ValidateUserToken(token.Key)
	require.NoError(t, err)
}

// 「不足即拒」：余额不够扣满就整笔拒绝，不落流水、不动余额；余额为负同样拒绝。
func TestAdjustTokenQuota_DecreaseRejectsWhenBalanceInsufficient(t *testing.T) {
	prepareTokenQuotaTables(t)
	seedWischoicerUser(t, 70001, 0)
	token := seedManagedToken(t, 70001, "reject", "reject-key-00000000000000000000000001", common.TokenStatusEnabled, 70)
	req := decreaseRequest(70001, token.Id, 100, "quota:REJ-1")
	req.RejectIfInsufficient = true

	_, err := AdjustTokenQuota(req)
	require.ErrorIs(t, err, ErrTokenQuotaInsufficient)
	assert.Equal(t, 70, reloadToken(t, token.Id).RemainQuota)
	assert.Equal(t, int64(0), countTokenQuotaAdjustments(t, 70001, req.IdempotencyKey))

	// 被拒的请求没有落账：同一把键在余额够用时可以成功，恰好扣满也可以。
	req.Delta = -70
	result, err := AdjustTokenQuota(req)
	require.NoError(t, err)
	assert.Equal(t, -70, result.AppliedDelta)
	assert.Equal(t, common.TokenStatusEnabled, result.Status)

	req = decreaseRequest(70001, token.Id, 1, "quota:REJ-2")
	req.RejectIfInsufficient = true
	_, err = AdjustTokenQuota(req)
	require.ErrorIs(t, err, ErrTokenQuotaInsufficient)

	// 结算追扣留下的负余额：可扣减额是 0。按实际结算时扣 0，不足即拒时拒绝。
	negative := seedManagedToken(t, 70001, "negative", "reject-key-00000000000000000000000002", common.TokenStatusEnabled, -5)
	req = decreaseRequest(70001, negative.Id, 1, "quota:REJ-3")
	req.RejectIfInsufficient = true
	_, err = AdjustTokenQuota(req)
	require.ErrorIs(t, err, ErrTokenQuotaInsufficient)
	req.RejectIfInsufficient = false
	result, err = AdjustTokenQuota(req)
	require.NoError(t, err)
	assert.Equal(t, 0, result.AppliedDelta, "a negative balance has nothing left to take")
	assert.Equal(t, -5, result.RemainQuota)
	assert.Equal(t, common.TokenStatusEnabled, result.Status)
}

// 减额重放返回已落账的实际扣减量与当前余额，不再扣；同键换金额或换令牌返回冲突。
func TestAdjustTokenQuota_DecreaseReplayReturnsAppliedAmountWithoutDecreasingAgain(t *testing.T) {
	prepareTokenQuotaTables(t)
	seedWischoicerUser(t, 70001, 0)
	token := seedManagedToken(t, 70001, "replay", "replay-key-00000000000000000000000001", common.TokenStatusEnabled, 40)
	other := seedManagedToken(t, 70001, "replay-b", "replay-key-00000000000000000000000002", common.TokenStatusEnabled, 40)
	req := decreaseRequest(70001, token.Id, 100, "quota:REPLAY")

	first, err := AdjustTokenQuota(req)
	require.NoError(t, err)
	assert.Equal(t, -40, first.AppliedDelta)

	// 之后的加额改变了余额：重放报告当前余额，扣减量仍是首次落账的那笔。
	_, err = AdjustTokenQuota(AdjustTokenQuotaRequest{
		UserID: 70001, TokenID: token.Id, Delta: 90, IdempotencyKey: "quota:REPLAY-topup", MaxRemainQuota: testMaxTokenQuota})
	require.NoError(t, err)
	replay, err := AdjustTokenQuota(req)
	require.NoError(t, err)
	assert.True(t, replay.Duplicate)
	assert.Equal(t, -100, replay.Delta)
	assert.Equal(t, -40, replay.AppliedDelta)
	assert.Equal(t, 90, replay.RemainQuota)
	assert.Equal(t, 90, reloadToken(t, token.Id).RemainQuota)

	changed := req
	changed.Delta = -40
	_, err = AdjustTokenQuota(changed)
	require.ErrorIs(t, err, ErrTokenQuotaAdjustmentConflict, "a clamped decrease still replays as its requested amount")
	changed = req
	changed.TokenID = other.Id
	_, err = AdjustTokenQuota(changed)
	require.ErrorIs(t, err, ErrTokenQuotaAdjustmentConflict)
	assert.Equal(t, 40, reloadToken(t, other.Id).RemainQuota)
	assert.Equal(t, int64(1), countTokenQuotaAdjustments(t, 70001, req.IdempotencyKey))
}

// 减额是收紧，对已停用、已过期的令牌照常生效，且不改写它们的原状态；
// 被管理员隐藏或不限额的令牌仍然拒绝。
//
// 这个与加额不对称是有意的（#26 PR-A 裁决 3）：成员停用、移除后仍要能把子 Key 余额
// 追平到目标值，A2 也要求停用或软删的 Key 仍可查询实际净消费；加额反而不能进一把
// 用不了的令牌。测试同时在两类令牌上钉住「减额放行、加额拒绝」这两个方向。
func TestAdjustTokenQuota_DecreaseAppliesToDisabledAndExpiredTokens(t *testing.T) {
	prepareTokenQuotaTables(t)
	seedWischoicerUser(t, 70001, 0)
	disabled := seedManagedToken(t, 70001, "disabled", "decrease-state-00000000000000000000001", common.TokenStatusDisabled, 30)
	expired := seedManagedToken(t, 70001, "expired", "decrease-state-00000000000000000000002", common.TokenStatusExpired, 30)
	hidden := seedManagedToken(t, 70001, "hidden", "decrease-state-00000000000000000000003", common.TokenStatusEnabled, 30,
		func(token *Token) { token.Hidden = true })
	unlimited := seedManagedToken(t, 70001, "unlimited", "decrease-state-00000000000000000000004", common.TokenStatusEnabled, 30,
		func(token *Token) { token.UnlimitedQuota = true })

	for i, token := range []*Token{disabled, expired} {
		result, err := AdjustTokenQuota(decreaseRequest(70001, token.Id, 30, fmt.Sprintf("quota:STATE-%d", i)))
		require.NoError(t, err)
		assert.Equal(t, -30, result.AppliedDelta)
		assert.Equal(t, token.Status, result.Status, "exhaustion must not overwrite the token's own status")
		assert.Equal(t, token.Status, reloadToken(t, token.Id).Status)
		assert.Equal(t, 0, reloadToken(t, token.Id).RemainQuota)

		// 同一把令牌换方向加额：409 TOKEN_UNAVAILABLE，余额仍是减额后的 0。
		_, err = AdjustTokenQuota(AdjustTokenQuotaRequest{
			UserID: 70001, TokenID: token.Id, Delta: 30,
			IdempotencyKey: fmt.Sprintf("quota:STATE-ADD-%d", i), MaxRemainQuota: testMaxTokenQuota,
		})
		require.ErrorIs(t, err, ErrTokenQuotaAdjustmentUnavailable, "adds still reject %d", token.Status)
		assert.Equal(t, 0, reloadToken(t, token.Id).RemainQuota)
		assert.Equal(t, int64(0), countTokenQuotaAdjustments(t, 70001, fmt.Sprintf("quota:STATE-ADD-%d", i)))
	}
	var err error
	_, err = AdjustTokenQuota(decreaseRequest(70001, hidden.Id, 30, "quota:STATE-hidden"))
	require.ErrorIs(t, err, ErrTokenQuotaAdjustmentNotFound)
	_, err = AdjustTokenQuota(decreaseRequest(70001, unlimited.Id, 30, "quota:STATE-unlimited"))
	require.ErrorIs(t, err, ErrTokenQuotaAdjustmentInvalid)
	assert.Equal(t, 30, reloadToken(t, unlimited.Id).RemainQuota)
}

// 减额的流水写入后令牌更新失败：整笔回滚，不留流水，同一个键重试可以成功。
func TestAdjustTokenQuota_DecreaseRollsBackWithLedger(t *testing.T) {
	prepareTokenQuotaTables(t)
	seedWischoicerUser(t, 70001, 0)
	token := seedManagedToken(t, 70001, "decrease-rollback", "decrease-state-00000000000000000000005", common.TokenStatusEnabled, 10)
	injected := errors.New("injected: token update failure")
	const callback = "test:token_quota_decrease_failure"
	require.NoError(t, DB.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Table == "tokens" {
			_ = tx.AddError(injected)
		}
	}))
	t.Cleanup(func() { _ = DB.Callback().Update().Remove(callback) })

	req := decreaseRequest(70001, token.Id, 500, "quota:DEC-ROLLBACK")
	_, err := AdjustTokenQuota(req)
	require.ErrorIs(t, err, injected)
	assert.Equal(t, 10, reloadToken(t, token.Id).RemainQuota)
	assert.Equal(t, int64(0), countTokenQuotaAdjustments(t, 70001, req.IdempotencyKey))

	require.NoError(t, DB.Callback().Update().Remove(callback))
	result, err := AdjustTokenQuota(req)
	require.NoError(t, err)
	assert.False(t, result.Duplicate)
	assert.Equal(t, -10, result.AppliedDelta)
	assert.Equal(t, 0, reloadToken(t, token.Id).RemainQuota)
}

// sqliteQuotaDSNs 覆盖部署里见过的两种 SQLite 连接串：代码默认的 WAL + BEGIN IMMEDIATE，
// 以及只带 busy_timeout 的回滚日志 + 延迟事务（靠 runWischoicerTx 的 BUSY 重试兜底）。
var sqliteQuotaDSNs = map[string]string{
	"wal-immediate":     "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_txlock=immediate",
	"rollback-deferred": "_pragma=busy_timeout(5000)",
}

// useFileSQLiteDB 建一个多连接的临时文件 SQLite，让事务真的并发，而不是排队等同一个连接。
func useFileSQLiteDB(t *testing.T, dsnParams string, models ...any) {
	t.Helper()
	originalDB, originalLogDB := DB, LOG_DB
	db, err := gorm.Open(sqlite.Open("file:"+filepath.Join(t.TempDir(), "quota.db")+"?"+dsnParams), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(8)
	require.NoError(t, db.AutoMigrate(models...))
	DB, LOG_DB = db, db
	t.Cleanup(func() {
		// 先等在途的两阶段缓存删除结束，避免它的延迟 goroutine 读到换掉的全局连接。
		WaitForWischoicerCacheInflight(3 * time.Second)
		DB, LOG_DB = originalDB, originalLogDB
		require.NoError(t, sqlDB.Close())
	})
}

// 并发减额：每笔只扣到自己看到的那部分，扣减总额不超过余额，余额不会变负，
// 落账的扣减量与余额对得上；同键并发只扣一次。
func TestAdjustTokenQuota_ConcurrentDecreasesNeverOverdraw(t *testing.T) {
	for flavor, dsn := range sqliteQuotaDSNs {
		t.Run(flavor, func(t *testing.T) {
			useFileSQLiteDB(t, dsn, &User{}, &Token{}, &TokenQuotaAdjustment{}, &WischoicerIdentity{}, &DirectQuotaAccount{}, &DirectOperation{}, &ASRGroup{})
			seedWischoicerUser(t, 70001, 0)
			const callers = 12
			results := make([]*AdjustTokenQuotaResult, callers)
			errs := make([]error, callers)
			var wg sync.WaitGroup

			token := seedManagedToken(t, 70001, "distinct-keys", "concurrent-decrease-00000000000000000001", common.TokenStatusEnabled, 100)
			for i := range callers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					results[i], errs[i] = AdjustTokenQuota(decreaseRequest(70001, token.Id, 30, fmt.Sprintf("quota:CONC-%d", i)))
				}()
			}
			wg.Wait()

			taken := 0
			for i := range callers {
				require.NoError(t, errs[i])
				assert.LessOrEqual(t, results[i].AppliedDelta, 0)
				assert.GreaterOrEqual(t, results[i].RemainQuota, 0, "no caller may observe a negative balance")
				taken -= results[i].AppliedDelta
			}
			assert.Equal(t, 100, taken, "the callers together take exactly the balance")
			stored := reloadToken(t, token.Id)
			assert.Equal(t, 0, stored.RemainQuota)
			assert.Equal(t, common.TokenStatusEnabled, stored.Status)

			replay := seedManagedToken(t, 70001, "same-key", "concurrent-decrease-00000000000000000002", common.TokenStatusEnabled, 100)
			for i := range callers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					results[i], errs[i] = AdjustTokenQuota(decreaseRequest(70001, replay.Id, 40, "quota:CONC-same"))
				}()
			}
			wg.Wait()
			applied := 0
			for i := range callers {
				require.NoError(t, errs[i])
				assert.Equal(t, -40, results[i].AppliedDelta)
				if !results[i].Duplicate {
					applied++
				}
			}
			assert.Equal(t, 1, applied, "exactly one caller applies the decrease")
			assert.Equal(t, 60, reloadToken(t, replay.Id).RemainQuota)
			assert.Equal(t, int64(1), countTokenQuotaAdjustments(t, 70001, "quota:CONC-same"))
		})
	}
}

// 减额撞上并发预扣：两者只能分掉同一份余额——预扣成功则减额只扣到剩下的 30（余额归 0），
// 减额先扣满 70 则预扣被拒（余额 30）。两种串行顺序各自给出一种结果，并发时的结果必须是其中之一；
// 余额不为负，已用额度只记预扣成功的那笔。
func TestAdjustTokenQuota_DecreaseRacesWithReserve(t *testing.T) {
	for flavor, dsn := range sqliteQuotaDSNs {
		t.Run(flavor, func(t *testing.T) {
			useFileSQLiteDB(t, dsn, &User{}, &Token{}, &TokenQuotaAdjustment{}, &WischoicerIdentity{}, &DirectQuotaAccount{}, &DirectOperation{}, &ASRGroup{})
			seedWischoicerUser(t, 70001, 0)

			for i := range 12 {
				token := seedManagedToken(t, 70001, fmt.Sprintf("reserve-%d", i), fmt.Sprintf("reserve-race-%032d", i), common.TokenStatusEnabled, 100)
				reserve := func() (bool, error) { return TryReserveTokenQuota(token.Id, token.Key, 70, false) }
				decrease := func() (*AdjustTokenQuotaResult, error) {
					return AdjustTokenQuota(decreaseRequest(70001, token.Id, 70, fmt.Sprintf("quota:RACE-%d", i)))
				}

				var reserved bool
				var result *AdjustTokenQuotaResult
				var reserveErr, decreaseErr error
				switch i % 3 {
				case 0: // 先预扣后减额
					reserved, reserveErr = reserve()
					result, decreaseErr = decrease()
				case 1: // 先减额后预扣
					result, decreaseErr = decrease()
					reserved, reserveErr = reserve()
				default: // 并发
					var wg sync.WaitGroup
					wg.Add(2)
					go func() { defer wg.Done(); reserved, reserveErr = reserve() }()
					go func() { defer wg.Done(); result, decreaseErr = decrease() }()
					wg.Wait()
				}
				require.NoError(t, reserveErr)
				require.NoError(t, decreaseErr)
				wantTaken, wantUsed, wantRemain := 70, 0, 30
				if reserved {
					wantTaken, wantUsed, wantRemain = 30, 70, 0
				}
				stored := reloadToken(t, token.Id)
				assert.Equal(t, -wantTaken, result.AppliedDelta, "round %d", i)
				assert.Equal(t, wantUsed, stored.UsedQuota, "round %d", i)
				assert.Equal(t, wantRemain, stored.RemainQuota, "round %d: reserve and decrease split the same balance", i)
				if i%3 == 1 {
					assert.False(t, reserved, "a reservation larger than the decreased balance is refused")
				}
			}
		})
	}
}

// 减额撞上结算追扣与退款：增量串行之后账目恒等——减额只扣一次，已用额度只随消费侧变化。
func TestAdjustTokenQuota_DecreaseRacesWithSettleAndRefund(t *testing.T) {
	cases := []struct {
		name       string
		apply      func(token *Token) error
		wantRemain int
		wantUsed   int
	}{
		{"settle-extra", func(token *Token) error { return DecreaseTokenQuota(token.Id, token.Key, 5) }, 5, 85},
		{"refund", func(token *Token) error { return IncreaseTokenQuota(token.Id, token.Key, 80) }, 90, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			useFileSQLiteDB(t, sqliteQuotaDSNs["wal-immediate"], &User{}, &Token{}, &TokenQuotaAdjustment{}, &WischoicerIdentity{}, &DirectQuotaAccount{}, &DirectOperation{}, &ASRGroup{})
			seedWischoicerUser(t, 70001, 0)
			for i := range 8 {
				token := seedManagedToken(t, 70001, fmt.Sprintf("%s-%d", tc.name, i), fmt.Sprintf("%s-race-%024d", tc.name, i),
					common.TokenStatusEnabled, 100)
				reserved, err := TryReserveTokenQuota(token.Id, token.Key, 80, false)
				require.NoError(t, err)
				require.True(t, reserved)

				var result *AdjustTokenQuotaResult
				var decreaseErr, consumptionErr error
				var wg sync.WaitGroup
				wg.Add(2)
				go func() { defer wg.Done(); consumptionErr = tc.apply(token) }()
				go func() {
					defer wg.Done()
					result, decreaseErr = AdjustTokenQuota(decreaseRequest(70001, token.Id, 10, fmt.Sprintf("quota:SETTLE-%s-%d", tc.name, i)))
				}()
				wg.Wait()
				require.NoError(t, consumptionErr)
				require.NoError(t, decreaseErr)
				assert.Equal(t, -10, result.AppliedDelta)
				stored := reloadToken(t, token.Id)
				assert.Equal(t, tc.wantRemain, stored.RemainQuota)
				assert.Equal(t, tc.wantUsed, stored.UsedQuota)
			}
		})
	}
}

// 开了 Redis 且批量落库时，预扣以缓存余额为准、数据库落后；减额同样先在缓存里扣，
// 已经预扣、数据库还没跟上的额度不会被减额再算一遍。只动余额计数，已用额度不变。
func TestAdjustTokenQuota_DecreaseFollowsCachedBalanceWhenRedisEnabled(t *testing.T) {
	prepareTokenQuotaTables(t)
	useUserCacheMiniRedis(t)
	batch := common.BatchUpdateEnabled
	common.BatchUpdateEnabled = true
	t.Cleanup(func() { common.BatchUpdateEnabled = batch })
	seedWischoicerUser(t, 70001, 0)
	token := seedManagedToken(t, 70001, "redis", "redis-decrease-key-00000000000000000000001", common.TokenStatusEnabled, 100)
	_, err := GetTokenByKey(token.Key, false)
	require.NoError(t, err)

	result, err := AdjustTokenQuota(decreaseRequest(70001, token.Id, 30, "quota:REDIS-1"))
	require.NoError(t, err)
	assert.Equal(t, 70, result.RemainQuota)
	cached, err := cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	assert.Equal(t, 70, cached.RemainQuota)
	assert.Equal(t, 0, cached.UsedQuota)
	assert.Equal(t, 70, reloadToken(t, token.Id).RemainQuota, "the decrease itself reaches the database without waiting for the batch")

	// 预扣 60 只进队列：缓存剩 10，数据库仍是 70。减 50 只扣得到剩下的 10。
	reserved, err := TryReserveTokenQuota(token.Id, token.Key, 60, false)
	require.NoError(t, err)
	require.True(t, reserved)
	assert.Equal(t, 70, reloadToken(t, token.Id).RemainQuota, "a queued reservation has not reached the database yet")

	result, err = AdjustTokenQuota(decreaseRequest(70001, token.Id, 50, "quota:REDIS-2"))
	require.NoError(t, err)
	assert.Equal(t, -10, result.AppliedDelta, "the decrease is bounded by the cached balance, not the lagging database row")
	assert.Equal(t, 0, result.RemainQuota)
	assert.Equal(t, common.TokenStatusEnabled, result.Status)
	cached, err = cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	assert.Equal(t, 0, cached.RemainQuota)
	assert.Equal(t, 60, cached.UsedQuota)
	stored := reloadToken(t, token.Id)
	assert.Equal(t, 60, stored.RemainQuota, "the database keeps its own delta and catches up when the batch flushes")
	assert.Equal(t, common.TokenStatusEnabled, stored.Status)
	_, err = ValidateUserToken(token.Key)
	assert.ErrorIs(t, err, ErrTokenInvalid)
}

// 开了 Redis 且批量落库时，减额与预扣并发：两者在缓存里串行，只能分掉同一份余额。
// 预扣成功则缓存归 0，减额先扣满则缓存剩 30 且预扣被拒；缓存与数据库都不为负，
// 数据库的变化恰好等于减额量（预扣还在队列里）。
func TestAdjustTokenQuota_DecreaseRacesWithCachedReserve(t *testing.T) {
	useFileSQLiteDB(t, sqliteQuotaDSNs["wal-immediate"], &User{}, &Token{}, &TokenQuotaAdjustment{}, &WischoicerIdentity{}, &DirectQuotaAccount{}, &DirectOperation{}, &ASRGroup{})
	useUserCacheMiniRedis(t)
	batch := common.BatchUpdateEnabled
	common.BatchUpdateEnabled = true
	t.Cleanup(func() { common.BatchUpdateEnabled = batch })
	seedWischoicerUser(t, 70001, 0)

	for i := range 12 {
		token := seedManagedToken(t, 70001, fmt.Sprintf("redis-reserve-%d", i), fmt.Sprintf("redis-reserve-%032d", i), common.TokenStatusEnabled, 100)
		var reserved bool
		var result *AdjustTokenQuotaResult
		var reserveErr, decreaseErr error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); reserved, reserveErr = TryReserveTokenQuota(token.Id, token.Key, 70, false) }()
		go func() {
			defer wg.Done()
			result, decreaseErr = AdjustTokenQuota(decreaseRequest(70001, token.Id, 70, fmt.Sprintf("quota:REDIS-RACE-%d", i)))
		}()
		wg.Wait()
		require.NoError(t, reserveErr)
		require.NoError(t, decreaseErr)
		cached, err := cacheGetTokenByKey(token.Key)
		require.NoError(t, err)
		wantCache, wantTaken, wantUsed := 30, -70, 0
		if reserved {
			wantCache, wantTaken, wantUsed = 0, -30, 70
		}
		assert.Equal(t, wantCache, cached.RemainQuota, "round %d: the cache never goes negative", i)
		assert.Equal(t, wantTaken, result.AppliedDelta, "round %d", i)
		assert.Equal(t, wantUsed, cached.UsedQuota, "round %d", i)
		assert.GreaterOrEqual(t, reloadToken(t, token.Id).RemainQuota, 0, "round %d", i)
		assert.Equal(t, 100+result.AppliedDelta, reloadToken(t, token.Id).RemainQuota, "round %d", i)
	}
}

// 缓存里已经扣掉、数据库事务却失败：缓存被作废，读者重新从数据库取，拿到的仍是减额前的余额。
func TestAdjustTokenQuota_DecreaseDropsCacheWhenTransactionFails(t *testing.T) {
	prepareTokenQuotaTables(t)
	useUserCacheMiniRedis(t)
	seedWischoicerUser(t, 70001, 0)
	token := seedManagedToken(t, 70001, "redis-rollback", "redis-decrease-key-00000000000000000000002", common.TokenStatusEnabled, 100)
	_, err := GetTokenByKey(token.Key, false)
	require.NoError(t, err)
	injected := errors.New("injected: token update failure")
	const callback = "test:token_quota_decrease_cache_failure"
	require.NoError(t, DB.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Table == "tokens" {
			_ = tx.AddError(injected)
		}
	}))
	t.Cleanup(func() { _ = DB.Callback().Update().Remove(callback) })

	_, err = AdjustTokenQuota(decreaseRequest(70001, token.Id, 30, "quota:REDIS-ROLLBACK"))
	require.ErrorIs(t, err, injected)
	assert.Equal(t, 100, reloadToken(t, token.Id).RemainQuota)
	// 回滚只是把缓存里的扣减退回，提交后还会作废缓存；两者都不留明文 Key。
	// 回滚把缓存里的扣减退回；提交后的作废只是另一层保险。
	cached, err := cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	assert.Equal(t, 100, cached.RemainQuota, "a rolled-back decrease must not stay in the cache")
	reloaded, err := GetTokenByKey(token.Key, false)
	require.NoError(t, err)
	assert.Equal(t, 100, reloaded.RemainQuota)
	assert.Equal(t, int64(0), countTokenQuotaAdjustments(t, 70001, "quota:REDIS-ROLLBACK"))
}

// 不走批量落库时数据库就是真相：减额提交后缓存被作废，之后的读者从数据库重新取，
// 看到的是与数据库一致的状态（减额不改 status，仍是 Enabled）。
func TestAdjustTokenQuota_DecreaseDropsCacheAfterCommitOutsideBatchMode(t *testing.T) {
	prepareTokenQuotaTables(t)
	useUserCacheMiniRedis(t)
	seedWischoicerUser(t, 70001, 0)
	token := seedManagedToken(t, 70001, "redis-drop", "redis-decrease-key-00000000000000000000003", common.TokenStatusEnabled, 100)
	_, err := GetTokenByKey(token.Key, false)
	require.NoError(t, err)

	result, err := AdjustTokenQuota(decreaseRequest(70001, token.Id, 100, "quota:REDIS-DROP"))
	require.NoError(t, err)
	assert.Equal(t, common.TokenStatusEnabled, result.Status)
	_, err = cacheGetTokenByKey(token.Key)
	require.Error(t, err, "the pre-decrease cache entry must not survive the commit")
	// 让围栏提前到期，观察读者重新水合之后看到的状态。
	require.NoError(t, common.RDB.Del(context.Background(), getTokenCacheFenceKey(token.Key)).Err())
	reloaded, err := GetTokenByKey(token.Key, false)
	require.NoError(t, err)
	assert.Equal(t, 0, reloaded.RemainQuota)
	assert.Equal(t, common.TokenStatusEnabled, reloaded.Status)
}

// 缓存里没有这把令牌时先用锁定的行水合再扣，之后的预扣继续与减额在缓存里串行。
func TestAdjustTokenQuota_DecreaseHydratesColdCache(t *testing.T) {
	prepareTokenQuotaTables(t)
	useUserCacheMiniRedis(t)
	batch := common.BatchUpdateEnabled
	common.BatchUpdateEnabled = true
	t.Cleanup(func() { common.BatchUpdateEnabled = batch })
	seedWischoicerUser(t, 70001, 0)
	token := seedManagedToken(t, 70001, "redis-cold", "redis-decrease-key-00000000000000000000004", common.TokenStatusEnabled, 100)

	result, err := AdjustTokenQuota(decreaseRequest(70001, token.Id, 40, "quota:REDIS-COLD"))
	require.NoError(t, err)
	assert.Equal(t, 60, result.RemainQuota)
	cached, err := cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	assert.Equal(t, 60, cached.RemainQuota)
	assert.Equal(t, 60, reloadToken(t, token.Id).RemainQuota)

	reserved, err := TryReserveTokenQuota(token.Id, token.Key, 50, false)
	require.NoError(t, err)
	require.True(t, reserved)
	cached, err = cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	assert.Equal(t, 10, cached.RemainQuota, "later reservations keep using the cache the decrease went through")
}

// 缓存里没有这把令牌、又有别的变更立着围栏时退回数据库：结果以数据库为准，
// 围栏期内预扣同样走数据库的条件更新，不会被旧快照放行。
func TestAdjustTokenQuota_DecreaseFallsBackToDatabaseBehindFence(t *testing.T) {
	prepareTokenQuotaTables(t)
	useUserCacheMiniRedis(t)
	seedWischoicerUser(t, 70001, 0)
	token := seedManagedToken(t, 70001, "redis-fenced", "redis-decrease-key-00000000000000000000005", common.TokenStatusEnabled, 100)
	require.NoError(t, invalidateTokenCacheForMutation(token.Key))

	result, err := AdjustTokenQuota(decreaseRequest(70001, token.Id, 40, "quota:REDIS-FENCE"))
	require.NoError(t, err)
	assert.Equal(t, 60, result.RemainQuota)
	assert.Equal(t, 60, reloadToken(t, token.Id).RemainQuota)
	_, err = cacheGetTokenByKey(token.Key)
	require.Error(t, err, "the fence keeps the cold cache cold")

	reserved, err := TryReserveTokenQuota(token.Id, token.Key, 70, false)
	require.NoError(t, err)
	assert.False(t, reserved, "a reservation larger than the decreased balance is refused")
	reserved, err = TryReserveTokenQuota(token.Id, token.Key, 50, false)
	require.NoError(t, err)
	assert.True(t, reserved)
	assert.Equal(t, 10, reloadToken(t, token.Id).RemainQuota)
}

// Redis 配置开启但不可用：减额失败且不动数据库，不带着可能过期的缓存继续扣。
func TestAdjustTokenQuota_DecreaseFailsClosedWhenRedisIsUnavailable(t *testing.T) {
	prepareTokenQuotaTables(t)
	server := useUserCacheMiniRedis(t)
	seedWischoicerUser(t, 70001, 0)
	token := seedManagedToken(t, 70001, "redis-down", "redis-decrease-key-00000000000000000000006", common.TokenStatusEnabled, 100)
	server.Close()

	_, err := AdjustTokenQuota(decreaseRequest(70001, token.Id, 30, "quota:REDIS-DOWN"))
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrTokenQuotaInsufficient)
	assert.Equal(t, 100, reloadToken(t, token.Id).RemainQuota)
	assert.Equal(t, int64(0), countTokenQuotaAdjustments(t, 70001, "quota:REDIS-DOWN"))
}

// ---------------------------------------------------------------------------
// 按 token 查区间实际净消费
// ---------------------------------------------------------------------------

func seedTokenLog(t *testing.T, userID, tokenID, logType, quota int, createdAt int64) {
	t.Helper()
	require.NoError(t, LOG_DB.Create(&Log{
		UserId: userID, TokenId: tokenID, Type: logType, Quota: quota, CreatedAt: createdAt,
	}).Error)
}

// 消费计正、退款计负，区间是闭区间、按日志记录时间归属；区间外、别的令牌、别的日志类型都不算。
// 令牌停用或软删后仍可查；他人的令牌和被管理员隐藏的令牌按不存在处理。
func TestGetTokenUsageSummary_NetsConsumptionForTokenInWindow(t *testing.T) {
	prepareTokenQuotaTables(t)
	t.Cleanup(func() { DB.Exec("DELETE FROM logs") })
	seedWischoicerUser(t, 70001, 0)
	seedWischoicerUser(t, 70002, 0)
	token := seedManagedToken(t, 70001, "usage", "usage-key-000000000000000000000000001", common.TokenStatusEnabled, 0)
	other := seedManagedToken(t, 70001, "usage-b", "usage-key-000000000000000000000000002", common.TokenStatusEnabled, 0)
	hidden := seedManagedToken(t, 70001, "usage-hidden", "usage-key-000000000000000000000000003", common.TokenStatusEnabled, 0,
		func(token *Token) { token.Hidden = true })
	foreign := seedManagedToken(t, 70002, "usage-foreign", "usage-key-000000000000000000000000004", common.TokenStatusEnabled, 0)

	start := int64(1_750_000_000)
	end := start + 7*24*60*60
	seedTokenLog(t, 70001, token.Id, LogTypeConsume, 100, start)
	seedTokenLog(t, 70001, token.Id, LogTypeConsume, 50, start+100)
	seedTokenLog(t, 70001, token.Id, LogTypeRefund, 30, start+200)
	seedTokenLog(t, 70001, token.Id, LogTypeConsume, 70, end)
	seedTokenLog(t, 70001, token.Id, LogTypeConsume, 999, start-1)
	seedTokenLog(t, 70001, token.Id, LogTypeConsume, 999, end+1)
	seedTokenLog(t, 70001, token.Id, LogTypeError, 500, start+300)
	seedTokenLog(t, 70001, token.Id, LogTypeManage, 500, start+300)
	seedTokenLog(t, 70001, other.Id, LogTypeConsume, 700, start+400)
	seedTokenLog(t, 70002, token.Id, LogTypeConsume, 800, start+500)

	summary, err := GetTokenUsageSummary(70001, token.Id, start, end)
	require.NoError(t, err)
	assert.Equal(t, &TokenUsageSummary{
		TokenId: token.Id, StartTimestamp: start, EndTimestamp: end,
		GrossConsumedQuota: 220, RefundedQuota: 30, NetConsumedQuota: 190, RequestCount: 3, RefundCount: 1,
	}, summary)

	// 没有日志的区间是 0。
	summary, err = GetTokenUsageSummary(70001, token.Id, end+10, end+20)
	require.NoError(t, err)
	assert.Equal(t, 0, summary.NetConsumedQuota)
	assert.Equal(t, int64(0), summary.RequestCount)

	// 令牌停用、软删之后仍然可查，数字不变。
	require.NoError(t, DB.Model(&Token{}).Where("id = ?", token.Id).Update("status", common.TokenStatusDisabled).Error)
	require.NoError(t, DB.Delete(token).Error)
	summary, err = GetTokenUsageSummary(70001, token.Id, start, end)
	require.NoError(t, err)
	assert.Equal(t, 190, summary.NetConsumedQuota)

	for name, query := range map[string][4]int64{
		"foreign token":     {70001, int64(foreign.Id), start, end},
		"other user's view": {70002, int64(token.Id), start, end},
		"hidden token":      {70001, int64(hidden.Id), start, end},
		"unknown token":     {70001, 999999, start, end},
	} {
		_, err := GetTokenUsageSummary(int(query[0]), int(query[1]), query[2], query[3])
		assert.ErrorIs(t, err, ErrTokenQuotaAdjustmentNotFound, name)
	}
	for name, query := range map[string][4]int64{
		"missing start":       {70001, int64(token.Id), 0, end},
		"missing end":         {70001, int64(token.Id), start, 0},
		"start after end":     {70001, int64(token.Id), end, start},
		"window over 92 days": {70001, int64(token.Id), start, start + FeatureUsageMaxWindowSeconds + 1},
	} {
		_, err := GetTokenUsageSummary(int(query[0]), int(query[1]), query[2], query[3])
		assert.ErrorIs(t, err, ErrTokenQuotaAdjustmentInvalid, name)
	}
	_, err = GetTokenUsageSummary(0, token.Id, start, end)
	assert.ErrorIs(t, err, ErrTokenQuotaAdjustmentInvalid)
}

// 消费日志被关掉时净消费无从算起：明确拒绝，不拿 0 冒充「没有消费」。
func TestGetTokenUsageSummary_RefusesWhenConsumeLoggingDisabled(t *testing.T) {
	prepareTokenQuotaTables(t)
	seedWischoicerUser(t, 70001, 0)
	token := seedManagedToken(t, 70001, "usage-off", "usage-key-000000000000000000000000005", common.TokenStatusEnabled, 0)
	enabled := common.LogConsumeEnabled
	common.LogConsumeEnabled = false
	t.Cleanup(func() { common.LogConsumeEnabled = enabled })

	_, err := GetTokenUsageSummary(70001, token.Id, 1_750_000_000, 1_750_000_100)
	require.ErrorIs(t, err, ErrTokenUsageLogDisabled)
}

// 区间查询走 logs (token_id, created_at) 复合索引；索引由启动迁移补上，重复迁移幂等、既有日志不丢。
func TestTokenUsageSummary_UsesTokenCreatedIndexAndMigratesIdempotently(t *testing.T) {
	prepareTokenQuotaTables(t)
	t.Cleanup(func() { DB.Exec("DELETE FROM logs") })
	seedWischoicerUser(t, 70001, 0)
	token := seedManagedToken(t, 70001, "usage-index", "usage-key-000000000000000000000000006", common.TokenStatusEnabled, 0)
	for i := range 200 {
		seedTokenLog(t, 70001, token.Id+i%4, LogTypeConsume, 1, int64(1_750_000_000+i*60))
	}

	var sqliteVersion string
	require.NoError(t, LOG_DB.Raw("SELECT sqlite_version()").Scan(&sqliteVersion).Error)
	t.Logf("sqlite %s", sqliteVersion)

	const index = "idx_logs_token_id_created_at"
	require.NoError(t, DB.Migrator().DropIndex(&Log{}, index), "start from the schema the released version creates")
	require.False(t, DB.Migrator().HasIndex(&Log{}, index))
	for range 2 {
		require.NoError(t, DB.AutoMigrate(&Log{}))
		assert.True(t, DB.Migrator().HasIndex(&Log{}, index))
	}

	query := tokenUsageSummaryQuery(LOG_DB.Session(&gorm.Session{DryRun: true}), 70001, token.Id, 1_750_000_000, 1_750_010_000).
		Scan(&tokenUsageSummaryRow{})
	var plan []struct{ Detail string }
	require.NoError(t, LOG_DB.Raw("EXPLAIN QUERY PLAN "+query.Statement.SQL.String(), query.Statement.Vars...).Scan(&plan).Error)
	require.NotEmpty(t, plan)
	t.Logf("usage summary plan: %s", plan[len(plan)-1].Detail)
	assert.Contains(t, plan[len(plan)-1].Detail, "idx_logs_token_id_created_at", plan[len(plan)-1].Detail)

	var count int64
	require.NoError(t, LOG_DB.Model(&Log{}).Where("token_id = ?", token.Id).Count(&count).Error)
	assert.Equal(t, int64(50), count, "existing log rows survive the migration")
}

// 批量落库模式下数据库落后于缓存，围栏又挡住缓存：拿不到权威余额就失败关闭，不动任何一边。
func TestAdjustTokenQuota_DecreaseFailsClosedWhenFencedInBatchMode(t *testing.T) {
	prepareTokenQuotaTables(t)
	useUserCacheMiniRedis(t)
	batch := common.BatchUpdateEnabled
	common.BatchUpdateEnabled = true
	t.Cleanup(func() { common.BatchUpdateEnabled = batch })
	seedWischoicerUser(t, 70001, 0)
	token := seedManagedToken(t, 70001, "redis-fenced-batch", "redis-decrease-key-00000000000000000000007", common.TokenStatusEnabled, 100)
	require.NoError(t, invalidateTokenCacheForMutation(token.Key))

	_, err := AdjustTokenQuota(decreaseRequest(70001, token.Id, 30, "quota:REDIS-FENCE-BATCH"))
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrTokenQuotaInsufficient)
	assert.Equal(t, 100, reloadToken(t, token.Id).RemainQuota)
	assert.Equal(t, int64(0), countTokenQuotaAdjustments(t, 70001, "quota:REDIS-FENCE-BATCH"))
}

// 审计之外另有一条结构化日志：带 token_id、user_id、delta、周期与幂等键，绝不含明文 Key。
func TestAdjustTokenQuota_LogsAdjustmentWithoutKey(t *testing.T) {
	prepareTokenQuotaTables(t)
	logs := captureSysLog(t)
	seedWischoicerUser(t, 70001, 0)
	token := seedManagedToken(t, 70001, "logged", "log-key-000000000000000000000000000001", common.TokenStatusEnabled, 100)
	req := decreaseRequest(70001, token.Id, 100, "quota:LOG")
	req.Period = "2026-W51"

	_, err := AdjustTokenQuota(req)
	require.NoError(t, err)
	line := logs.String()
	assert.Contains(t, line, "token_id="+strconv.Itoa(token.Id))
	assert.Contains(t, line, "user_id=70001")
	assert.Contains(t, line, "delta=-100")
	assert.Contains(t, line, "applied_delta=-100")
	assert.Contains(t, line, "period=2026-W51")
	assert.Contains(t, line, "idempotency_key=quota:LOG")
	assert.NotContains(t, line, token.Key)
}

// 缓存扣减不走字符串拼数：额度到 1e15 量级（Lua 的 tostring 会写成科学计数法）也按整数原样结算。
func TestAdjustTokenQuota_DecreaseKeepsLargeQuotaExactThroughCache(t *testing.T) {
	prepareTokenQuotaTables(t)
	useUserCacheMiniRedis(t)
	// 批量模式下缓存提交后保留，才看得到缓存里的余额。
	batch := common.BatchUpdateEnabled
	common.BatchUpdateEnabled = true
	t.Cleanup(func() { common.BatchUpdateEnabled = batch })
	seedWischoicerUser(t, 70001, 0)
	const balance = 1 << 51
	token := seedManagedToken(t, 70001, "redis-large", "redis-decrease-key-00000000000000000000008", common.TokenStatusEnabled, balance)
	_, err := GetTokenByKey(token.Key, false)
	require.NoError(t, err)

	result, err := AdjustTokenQuota(AdjustTokenQuotaRequest{
		UserID: 70001, TokenID: token.Id, Delta: -(1 << 50), IdempotencyKey: "quota:REDIS-LARGE", MaxRemainQuota: 1 << 52})
	require.NoError(t, err)
	assert.Equal(t, -(1 << 50), result.AppliedDelta)
	assert.Equal(t, 1<<50, result.RemainQuota)
	cached, err := cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	assert.Equal(t, 1<<50, cached.RemainQuota)
	assert.Equal(t, 1<<50, reloadToken(t, token.Id).RemainQuota)
}

// 缓存里的余额被结算追扣打成负数时：按实际结算扣 0、余额保持负数，不足即拒照常拒绝，缓存不会被加回去。
func TestAdjustTokenQuota_DecreaseTreatsNegativeCachedBalanceAsEmpty(t *testing.T) {
	prepareTokenQuotaTables(t)
	useUserCacheMiniRedis(t)
	batch := common.BatchUpdateEnabled
	common.BatchUpdateEnabled = true
	t.Cleanup(func() { common.BatchUpdateEnabled = batch })
	seedWischoicerUser(t, 70001, 0)
	token := seedManagedToken(t, 70001, "redis-negative", "redis-decrease-key-00000000000000000000009", common.TokenStatusEnabled, 100)
	_, err := GetTokenByKey(token.Key, false)
	require.NoError(t, err)
	require.NoError(t, common.RDB.HIncrBy(context.Background(), getTokenCacheKey(token.Key), "RemainQuota", -105).Err())

	result, err := AdjustTokenQuota(decreaseRequest(70001, token.Id, 10, "quota:REDIS-NEGATIVE"))
	require.NoError(t, err)
	assert.Equal(t, 0, result.AppliedDelta)
	assert.Equal(t, -5, result.RemainQuota)
	assert.Equal(t, common.TokenStatusEnabled, result.Status)
	cached, err := cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	assert.Equal(t, -5, cached.RemainQuota, "a decrease must never add quota back, not even to a negative balance")

	req := decreaseRequest(70001, token.Id, 10, "quota:REDIS-NEGATIVE-REJECT")
	req.RejectIfInsufficient = true
	_, err = AdjustTokenQuota(req)
	require.ErrorIs(t, err, ErrTokenQuotaInsufficient)
	cached, err = cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	assert.Equal(t, -5, cached.RemainQuota)
}

// 作废缓存的 DEL 失败时会留下「围栏立着、旧快照还在」：这份旧余额不能用，减额退回数据库的真实余额。
func TestAdjustTokenQuota_DecreaseIgnoresStaleCacheBehindFence(t *testing.T) {
	prepareTokenQuotaTables(t)
	useUserCacheMiniRedis(t)
	seedWischoicerUser(t, 70001, 0)
	token := seedManagedToken(t, 70001, "redis-stale", "redis-decrease-key-00000000000000000000010", common.TokenStatusEnabled, 100)
	_, err := GetTokenByKey(token.Key, false)
	require.NoError(t, err)
	// 数据库已经被别的事务改成 30，缓存里的 100 是旧快照；围栏立着，但哈希没被删掉。
	require.NoError(t, DB.Model(&Token{}).Where("id = ?", token.Id).Update("remain_quota", 30).Error)
	require.NoError(t, common.RDB.Set(context.Background(), getTokenCacheFenceKey(token.Key), 1, 10*time.Second).Err())

	result, err := AdjustTokenQuota(decreaseRequest(70001, token.Id, 50, "quota:REDIS-STALE"))
	require.NoError(t, err)
	assert.Equal(t, -30, result.AppliedDelta, "the stale cached balance must not be spent")
	assert.Equal(t, 0, reloadToken(t, token.Id).RemainQuota)
	_, err = cacheGetTokenByKey(token.Key)
	require.Error(t, err, "the stale cache entry is dropped after the commit")
}

// 缓存扣减之后事务因 SQLite BUSY 整笔重试：重试前缓存已退回，只扣一次。
func TestAdjustTokenQuota_DecreaseRetriesFromCleanCacheAfterBusy(t *testing.T) {
	prepareTokenQuotaTables(t)
	useUserCacheMiniRedis(t)
	batch := common.BatchUpdateEnabled
	common.BatchUpdateEnabled = true
	t.Cleanup(func() { common.BatchUpdateEnabled = batch })
	seedWischoicerUser(t, 70001, 0)
	token := seedManagedToken(t, 70001, "redis-busy", "redis-decrease-key-00000000000000000000011", common.TokenStatusEnabled, 100)
	_, err := GetTokenByKey(token.Key, false)
	require.NoError(t, err)
	busy := errors.New("database is locked (5) (SQLITE_BUSY)")
	const callback = "test:token_quota_decrease_busy_once"
	attempts := 0
	require.NoError(t, DB.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Table == "tokens" && attempts == 0 {
			attempts++
			_ = tx.AddError(busy)
		}
	}))
	t.Cleanup(func() { _ = DB.Callback().Update().Remove(callback) })

	result, err := AdjustTokenQuota(decreaseRequest(70001, token.Id, 30, "quota:REDIS-BUSY"))
	require.NoError(t, err)
	assert.Equal(t, 1, attempts)
	assert.Equal(t, -30, result.AppliedDelta)
	cached, err := cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	assert.Equal(t, 70, cached.RemainQuota)
	assert.Equal(t, 70, reloadToken(t, token.Id).RemainQuota)
	assert.Equal(t, int64(1), countTokenQuotaAdjustments(t, 70001, "quota:REDIS-BUSY"))
}

// 批量模式下缓存过期、数据库还欠着已入队的预扣：冷缓存要按「数据库 + 待落库增量」水合，
// 否则会把已经预占出去的额度再减一遍。
func TestAdjustTokenQuota_DecreaseHydratesColdCacheWithPendingBatchDeltas(t *testing.T) {
	prepareTokenQuotaTables(t)
	useUserCacheMiniRedis(t)
	batch := common.BatchUpdateEnabled
	common.BatchUpdateEnabled = true
	t.Cleanup(func() { common.BatchUpdateEnabled = batch })
	seedWischoicerUser(t, 70001, 0)
	token := seedManagedToken(t, 70001, "redis-pending", "redis-decrease-key-00000000000000000000012", common.TokenStatusEnabled, 100)

	// 预扣 60：缓存变 40，数据库的 -60 还在批量队列里；随后缓存过期被清掉。
	reserved, err := TryReserveTokenQuota(token.Id, token.Key, 60, false)
	require.NoError(t, err)
	require.True(t, reserved)
	assert.Equal(t, 100, reloadToken(t, token.Id).RemainQuota)
	require.NoError(t, common.RDB.Del(context.Background(), getTokenCacheKey(token.Key)).Err())

	result, err := AdjustTokenQuota(decreaseRequest(70001, token.Id, 50, "quota:REDIS-PENDING"))
	require.NoError(t, err)
	assert.Equal(t, -40, result.AppliedDelta, "the pending reservation is not available to take")
	assert.Equal(t, 0, result.RemainQuota)
	assert.Equal(t, 60, reloadToken(t, token.Id).RemainQuota, "the decrease itself still reaches the database")
}

// 停用阶段先把余额追平，再软删：软删后 A2 仍可用同一个 token_id 查到净消费，
// 而减额按不存在处理（软删是终态，不需要再往已删除的 Key 里写）。
// 这是 #26 PR-A 裁决 3 的完整链条「停用 / 软删后仍要能追平余额，且 A2 仍可查询」。
func TestAdjustTokenQuota_DecreaseBeforeSoftDeleteAndUsageStaysQueryable(t *testing.T) {
	prepareTokenQuotaTables(t)
	t.Cleanup(func() { DB.Exec("DELETE FROM logs") })
	seedWischoicerUser(t, 70001, 0)
	token := seedManagedToken(t, 70001, "soft-deleted", "decrease-state-00000000000000000000006", common.TokenStatusDisabled, 70)
	const start = int64(1_750_000_000)
	seedTokenLog(t, 70001, token.Id, LogTypeConsume, 40, start)

	result, err := AdjustTokenQuota(decreaseRequest(70001, token.Id, 50, "quota:STATE-SOFT-DELETE"))
	require.NoError(t, err)
	assert.Equal(t, -50, result.AppliedDelta)
	assert.Equal(t, common.TokenStatusDisabled, result.Status, "a decrease must not look like re-enabling")
	assert.Equal(t, 20, result.RemainQuota)
	require.NoError(t, DB.Delete(token).Error)

	_, err = AdjustTokenQuota(decreaseRequest(70001, token.Id, 10, "quota:STATE-AFTER-SOFT-DELETE"))
	require.ErrorIs(t, err, ErrTokenQuotaAdjustmentNotFound)
	var stored Token
	require.NoError(t, DB.Unscoped().Where("id = ?", token.Id).First(&stored).Error)
	assert.Equal(t, 20, stored.RemainQuota, "the balance was already reconciled before the soft delete")
	assert.Equal(t, common.TokenStatusDisabled, stored.Status)

	summary, err := GetTokenUsageSummary(70001, token.Id, start, start+3600)
	require.NoError(t, err)
	assert.Equal(t, 40, summary.NetConsumedQuota)
}

// Bot #74 中 · math.MinInt 绕过范围校验：两种 clamp 语义都必须先拒绝，不写任何一边。
func TestAdjustTokenQuota_DecreaseRejectsOverflowingDelta(t *testing.T) {
	prepareTokenQuotaTables(t)
	seedWischoicerUser(t, 70001, 0)
	token := seedManagedToken(t, 70001, "minint", "decrease-state-00000000000000000000007", common.TokenStatusEnabled, 100)
	for i, rejectIfInsufficient := range []bool{false, true} {
		req := AdjustTokenQuotaRequest{
			UserID: 70001, TokenID: token.Id, Delta: math.MinInt,
			IdempotencyKey: fmt.Sprintf("quota:MININT-%d", i), MaxRemainQuota: testMaxTokenQuota,
			RejectIfInsufficient: rejectIfInsufficient,
		}
		_, err := AdjustTokenQuota(req)
		require.ErrorIs(t, err, ErrTokenQuotaAdjustmentInvalid, "clamp=%t", !rejectIfInsufficient)
		assert.Equal(t, 100, reloadToken(t, token.Id).RemainQuota)
		assert.Equal(t, common.TokenStatusEnabled, reloadToken(t, token.Id).Status)
		assert.Equal(t, int64(0), countTokenQuotaAdjustments(t, 70001, req.IdempotencyKey))
	}
	// 恰好等于上限的减额仍合法；比上限多 1 就被拒，不取负、不溢出。
	result, err := AdjustTokenQuota(AdjustTokenQuotaRequest{
		UserID: 70001, TokenID: token.Id, Delta: -testMaxTokenQuota,
		IdempotencyKey: "quota:CAP-EXACT", MaxRemainQuota: testMaxTokenQuota})
	require.NoError(t, err)
	assert.Equal(t, -100, result.AppliedDelta)
	_, err = AdjustTokenQuota(AdjustTokenQuotaRequest{
		UserID: 70001, TokenID: token.Id, Delta: -testMaxTokenQuota - 1,
		IdempotencyKey: "quota:CAP-OVER", MaxRemainQuota: testMaxTokenQuota})
	require.ErrorIs(t, err, ErrTokenQuotaAdjustmentInvalid)
}

// Bot #74 低 · 按 ExpiredTime 已过期但 status 列仍是 Enabled：减额不得改写原状态。
func TestAdjustTokenQuota_DecreaseKeepsEnabledStatusOnTimeExpiredToken(t *testing.T) {
	prepareTokenQuotaTables(t)
	seedWischoicerUser(t, 70001, 0)
	expired := seedManagedToken(t, 70001, "time-expired", "decrease-state-00000000000000000000008", common.TokenStatusEnabled, 40,
		func(token *Token) { token.ExpiredTime = common.GetTimestamp() - 3600 })

	result, err := AdjustTokenQuota(decreaseRequest(70001, expired.Id, 40, "quota:TIME-EXPIRED"))
	require.NoError(t, err)
	assert.Equal(t, -40, result.AppliedDelta)
	assert.Equal(t, common.TokenStatusEnabled, result.Status)
	stored := reloadToken(t, expired.Id)
	assert.Equal(t, common.TokenStatusEnabled, stored.Status, "a decrease never rewrites the token's own status")
	assert.Equal(t, 0, stored.RemainQuota)
	_, err = ValidateUserToken(expired.Key)
	assert.ErrorIs(t, err, ErrTokenInvalid, "the token is still expired by time even while status=Enabled")
}

// Bot #74 中 · Redis + BATCH_UPDATE_ENABLED：减额扣到 0 不能让缓存与数据库状态分叉。
// 之后一笔退款进来时，缓存期内与缓存过期后都同样可用。
func TestAdjustTokenQuota_BatchModeDecreaseKeepsCacheAndDatabaseStatusAligned(t *testing.T) {
	prepareTokenQuotaTables(t)
	mini := useUserCacheMiniRedis(t)
	batch := common.BatchUpdateEnabled
	common.BatchUpdateEnabled = true
	t.Cleanup(func() { common.BatchUpdateEnabled = batch })
	seedWischoicerUser(t, 70001, 0)
	token := seedManagedToken(t, 70001, "batch-status", "redis-decrease-key-00000000000000000000013", common.TokenStatusEnabled, 100)
	_, err := GetTokenByKey(token.Key, false)
	require.NoError(t, err)

	result, err := AdjustTokenQuota(decreaseRequest(70001, token.Id, 100, "quota:BATCH-STATUS"))
	require.NoError(t, err)
	assert.Equal(t, common.TokenStatusEnabled, result.Status)
	cached, err := cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	assert.Equal(t, common.TokenStatusEnabled, cached.Status)
	stored := reloadToken(t, token.Id)
	assert.Equal(t, common.TokenStatusEnabled, stored.Status, "the database must match the authoritative cache")
	assert.Equal(t, 0, cached.RemainQuota)
	assert.Equal(t, 0, stored.RemainQuota)

	// 退款（在途预占结算）走缓存增量，随后批量落库、缓存过期：两边都是 Enabled + 正余额。
	require.NoError(t, IncreaseTokenQuota(token.Id, token.Key, 40))
	batchUpdate()
	mini.FastForward(time.Duration(tokenCacheTTLSeconds()+tokenCacheFenceSeconds+1) * time.Second)
	stored = reloadToken(t, token.Id)
	assert.Equal(t, 40, stored.RemainQuota)
	assert.Equal(t, common.TokenStatusEnabled, stored.Status)
	_, err = ValidateUserToken(token.Key)
	require.NoError(t, err, "a refunded token must work again after the cache expires")
}

// Bot #74 推断项：clampToZero=false 的拒绝必须与缓存扣减原子，不能先扣后拒再等事务回滚。
// 用 miniredis 的 preHook 在「配额扣减脚本返回后、下一个 Redis 命令前」拉长窗口，
// 观察该窗口内的缓存余额与并发预扣：旧实现此时缓存已被扣掉，修正后脚本直接拒绝。
func TestAdjustTokenQuota_RejectedDecreaseDoesNotHoldCachedBalance(t *testing.T) {
	prepareTokenQuotaTables(t)
	mini := useUserCacheMiniRedis(t)
	batch := common.BatchUpdateEnabled
	common.BatchUpdateEnabled = true
	t.Cleanup(func() { common.BatchUpdateEnabled = batch })
	seedWischoicerUser(t, 70001, 0)
	token := seedManagedToken(t, 70001, "probe", "probe-key-000000000000000000000000000001", common.TokenStatusEnabled, 100)
	_, err := GetTokenByKey(token.Key, false)
	require.NoError(t, err)

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	decreaseScriptSeen := false
	mini.Server().SetPreHook(func(peer *server.Peer, cmd string, args ...string) bool {
		if strings.Contains(strings.Join(args, " "), "math.min(tonumber(ARGV[1])") {
			decreaseScriptSeen = true
			return false
		}
		if decreaseScriptSeen && cmd == "EVAL" && strings.Contains(strings.Join(args, " "), "HINCRBY', KEYS[1], 'RemainQuota', tonumber(ARGV[1])") {
			// 旧实现的缓存回滚脚本：扣后余额已经对外可见，卡在这里让主测试观测。
			once.Do(func() {
				close(entered)
				<-release
			})
		}
		return false
	})
	t.Cleanup(func() { mini.Server().SetPreHook(nil) })

	var wg sync.WaitGroup
	wg.Add(1)
	var adjustErr error
	go func() {
		defer wg.Done()
		req := decreaseRequest(70001, token.Id, 200, "quota:PROBE")
		req.RejectIfInsufficient = true
		_, adjustErr = AdjustTokenQuota(req)
	}()
	// 修正后的脚本在 EVAL 里直接拒绝，不会出现「扣了再回滚」这条命令；
	// 若窗口出现，就在窗口内观察缓存余额与并发预扣。
	windowSeen := false
	select {
	case <-entered:
		windowSeen = true
	case <-time.After(300 * time.Millisecond):
	}
	if windowSeen {
		cached, err := cacheGetTokenByKey(token.Key)
		require.NoError(t, err)
		t.Logf("cached balance during rejected decrease: %d", cached.RemainQuota)
		assert.Equal(t, 100, cached.RemainQuota, "a rejected decrease must not take cached quota at all")
		reserved, reserveErr := TryReserveTokenQuota(token.Id, token.Key, 70, false)
		require.NoError(t, reserveErr)
		assert.True(t, reserved, "the rejected decrease must not make concurrent reservations look insufficient")
	}
	close(release)
	wg.Wait()

	require.ErrorIs(t, adjustErr, ErrTokenQuotaInsufficient)
	assert.False(t, windowSeen, "the cached decrease must never be rolled back after the fact")
	cached, err := cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	assert.Equal(t, 100, cached.RemainQuota)
	assert.Equal(t, 100, reloadToken(t, token.Id).RemainQuota)
	assert.Equal(t, int64(0), countTokenQuotaAdjustments(t, 70001, "quota:PROBE"))
	reserved, err := TryReserveTokenQuota(token.Id, token.Key, 70, false)
	require.NoError(t, err)
	assert.True(t, reserved, "the rejected decrease must not make later reservations look insufficient")
}
