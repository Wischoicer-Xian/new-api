package model

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestQuotaWriteModeProvision(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	t.Setenv(directQuotaProductsEnv, "lcqa")
	t.Setenv("WISCHOICER_REALTIME_ASR_CONFIG", "")
	const owner = "9770222211110001"
	const name = "qa-provision-1"
	const product = "p:lcqa:" + owner
	const group = "same"
	t.Cleanup(func() { DB.Where("cloud_id LIKE ?", "%:"+owner).Delete(&WischoicerIdentity{}) })
	open := func(key, login string) (*Token, error) {
		return ProvisionWischoicer(key, login, "quota-mode-test", group, false)
	}
	var wg sync.WaitGroup
	var results [3]*Token
	var errs [3]error
	start := make(chan struct{})
	for i := range results {
		wg.Go(func() { <-start; results[i], errs[i] = open(product, name) })
	}
	close(start)
	wg.Wait()
	for i := range results {
		require.NoError(t, errs[i])
		require.Equal(t, results[0].Id, results[i].Id)
	}
	first := results[0]
	t.Cleanup(func() { assert.NoError(t, DB.Delete(&DirectQuotaAccount{UserID: first.UserId}).Error) })
	other, err := open("p:other:"+owner, "qa-provision-2")
	require.NoError(t, err)
	require.NotEqual(t, first.UserId, other.UserId)
	for _, tc := range []struct {
		token  *Token
		direct bool
	}{{first, true}, {other, false}} {
		var row WischoicerIdentity
		require.NoError(t, DB.Take(&row, "user_id = ?", tc.token.UserId).Error)
		require.Equal(t, tc.direct, row.UsesDirectQuota())
		var count int64
		require.NoError(t, DB.Model(&DirectQuotaAccount{}).Where("user_id = ?", tc.token.UserId).Count(&count).Error)
		if tc.direct {
			assert.EqualValues(t, 1, count)
		} else {
			assert.Zero(t, count)
		}
		body, err := common.Marshal(row)
		require.NoError(t, err)
		require.NotContains(t, strings.ToLower(string(body)), "write")
	}
	// 换进程或空名单不得使已有账户退回批量，也不改写另一产品的模式。
	t.Setenv(directQuotaProductsEnv, "other")
	_, err = open(product, name)
	require.ErrorIs(t, err, ErrIdentityConflict)
	_, err = open("p:other:"+owner, "qa-provision-2")
	require.ErrorIs(t, err, ErrIdentityConflict)
	direct, err := directQuotaForAccount(DB.Session(&gorm.Session{}), first.UserId, first.Id)
	require.NoError(t, err)
	require.True(t, direct)
}

func TestQuotaModeMarkerWriteIsAtomic(t *testing.T) {
	useConcurrentSQLiteDB(t, "quota_marker_atomic", &User{}, &Token{}, &WischoicerIdentity{})
	t.Setenv(directQuotaProductsEnv, "lcqa")
	// 先保留一条其他产品的映射，实际启动迁移重复执行也不能给它补即时标记。
	other, err := ProvisionWischoicer("p:other:1234500000000008", "qa-other", "qa-marker-test", ManagedGroup, false)
	require.NoError(t, err)
	for range 2 {
		require.NoError(t, migrateDB())
		require.True(t, DB.Migrator().HasTable(&DirectQuotaAccount{}))
		require.True(t, DB.Migrator().HasIndex(&DirectOperation{}, "uq_direct_op"))
	}
	var count int64
	require.NoError(t, DB.Model(&DirectQuotaAccount{}).Count(&count).Error)
	assert.Zero(t, count)

	// 模拟数据库接受语句却未写入标记，不能留下可用的用户、令牌或映射。
	require.NoError(t, DB.Exec("CREATE TRIGGER skip_marker BEFORE INSERT ON direct_quota_accounts BEGIN SELECT RAISE(IGNORE); END").Error)
	token, err := ProvisionWischoicer("p:lcqa:1234500000000008", "qa-marker", "qa-marker-test", ManagedGroup, false)
	require.ErrorIs(t, err, errQuotaWriteMode)
	assert.Nil(t, token)
	for _, row := range []any{&User{}, &Token{}, &WischoicerIdentity{}} {
		require.NoError(t, DB.Unscoped().Model(row).Count(&count).Error)
		assert.EqualValues(t, 1, count)
	}
	var identity WischoicerIdentity
	require.NoError(t, DB.Take(&identity, "user_id = ?", other.UserId).Error)
	assert.Equal(t, QuotaWriteInherit, identity.QuotaWriteMode)
}

func TestQuotaModeOrdinaryHiddenToken(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	common.BatchUpdateEnabled = true
	// 普通账户可以存在同名、同分组的隐藏令牌，不因此改变资金路径。
	user := createReserveTestUser(t, 100)
	require.NoError(t, DB.Model(&user).Update("group", ManagedGroup).Error)
	token := Token{UserId: user.Id, Key: "qa-hidden-ordinary", Name: "知言云策系统账号", Hidden: true,
		RemainQuota: 100, Status: common.TokenStatusEnabled, ExpiredTime: -1}
	require.NoError(t, DB.Create(&token).Error)
	direct, err := DirectQuotaForBilling(user.Id, token.Id)
	require.NoError(t, err)
	assert.False(t, direct)
	require.NoError(t, SettleWalletQuota(user.Id, 9, &SettlementToken{ID: token.Id, Key: token.Key}))
	assert.Equal(t, 100, getUserQuotaFromDB(t, user.Id))
	assert.Equal(t, 100, getTokenFromDB(t, token.Id).RemainQuota)
	balance, err := GetSettledUserQuota(user.Id)
	require.NoError(t, err)
	assert.Equal(t, 91, balance)
	require.NoError(t, batchUpdate())
	assert.Equal(t, 91, getUserQuotaFromDB(t, user.Id))
	assert.Equal(t, 91, getTokenFromDB(t, token.Id).RemainQuota)
}

func TestQuotaModeProvisionedAccountColdLookup(t *testing.T) {
	for _, tc := range []struct {
		name               string
		orderOnly, inherit bool
		revokedAt          int64
	}{
		{name: "首笔前丢失映射"},
		{name: "首笔前被换成继承", inherit: true},
		{name: "首笔前被撤销", revokedAt: 1},
		{name: "首笔后仅留即时原单", orderOnly: true},
		{name: "首笔后仅留原单且映射变成已撤销的继承", orderOnly: true, inherit: true, revokedAt: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useConcurrentSQLiteDB(t, "quota_marker_lookup", &User{}, &Token{}, &WischoicerIdentity{},
				&DirectQuotaAccount{}, &DirectOperation{}, &ASRGroup{})
			resetBatchUpdateTestState(t)
			common.BatchUpdateEnabled = true
			t.Setenv(directQuotaProductsEnv, "lcqa")
			token, err := ProvisionWischoicer("p:lcqa:1234500000000008", "qa-owner", "qa-marker-test", ManagedGroup, false)
			require.NoError(t, err)
			t.Setenv(directQuotaProductsEnv, "")
			userID := token.UserId
			require.NoError(t, DB.Model(&User{}).Where("id = ?", userID).Update("quota", 100).Error)
			direct, err := DirectQuotaForBilling(userID, token.Id)
			require.NoError(t, err)
			require.True(t, direct)
			balance := 100
			if tc.orderOnly {
				op := DirectOperation{UserID: userID, TokenID: token.Id, OperationID: strings.Repeat("a", 64), RequestID: "qa-order", Model: "qa"}
				require.NoError(t, CreateDirectOperation(&op, 13, "wallet_only", 0))
				balance -= 13
				require.NoError(t, DB.Delete(&DirectQuotaAccount{UserID: userID}).Error)
			}
			mapping := DB.Model(&WischoicerIdentity{}).Where("user_id = ?", userID)
			switch {
			case tc.inherit:
				require.NoError(t, mapping.Updates(map[string]any{"quota_write_mode": QuotaWriteInherit, "revoked_at": tc.revokedAt}).Error)
			case tc.revokedAt != 0:
				require.NoError(t, mapping.Update("revoked_at", tc.revokedAt).Error)
			default:
				require.NoError(t, mapping.Delete(&WischoicerIdentity{}).Error)
			}

			// 换一个主库会话绕过旧进程的归属缓存，分别验证令牌和钱包入口。
			DB = DB.Session(&gorm.Session{})
			allowed, err := DirectQuotaForBilling(userID, token.Id)
			if tc.revokedAt != 0 && !tc.inherit {
				// 撤销只禁新支出，原单收尾仍归即时账户。
				require.Error(t, err)
				direct, modeErr := directQuotaForAccount(DB, userID, token.Id)
				require.NoError(t, modeErr)
				assert.True(t, direct)
			} else {
				require.ErrorIs(t, err, errQuotaWriteMode)
				require.ErrorIs(t, SettleWalletQuota(userID, 7, &SettlementToken{ID: token.Id, Key: token.Key}), errQuotaWriteMode)
			}
			assert.False(t, allowed)
			ok, err := TryReserveUserQuota(userID, 7)
			require.Error(t, err)
			assert.False(t, ok)
			ok, err = TryReserveTokenQuota(token.Id, token.Key, 7, true)
			require.Error(t, err)
			assert.False(t, ok)
			require.NoError(t, batchUpdate())
			assert.Equal(t, balance, getUserQuotaFromDB(t, userID))
			assert.Equal(t, 100-balance, getTokenFromDB(t, token.Id).UsedQuota)
		})
	}
}

func TestQuotaModeProductScope(t *testing.T) {
	for _, raw := range []string{"*", "ws", "entws", "A", "test-aa", "1234567", "lcqa,lcqa", "lcqa,", " a", "1,,abc"} {
		_, err := parseDirectQuotaProducts(raw)
		require.Error(t, err, raw)
	}
	t.Setenv(directQuotaProductsEnv, "lcqa,vt001,1")
	for _, key := range []string{"u:1111111111111111", "e:1111111111111111", "1111111111111111", "p:ws:1111111111111111", "p:lcq:1111111111111111", "p:lcqa2:1111111111111111"} {
		mode, err := newQuotaWriteMode(key)
		require.NoError(t, err)
		require.Equal(t, QuotaWriteInherit, mode)
	}
	for _, code := range []string{"lcqa", "vt001", "1"} {
		mode, err := newQuotaWriteMode("p:" + code + ":1111111111111111")
		require.NoError(t, err)
		require.Equal(t, QuotaWriteDirect, mode)
	}
	t.Setenv(directQuotaProductsEnv, "lcqa,*")
	_, err := newQuotaWriteMode("p:lcqa:1111111111111111")
	require.Error(t, err)
	mode, err := newQuotaWriteMode("p:other:1111111111111111")
	require.NoError(t, err)
	require.Equal(t, QuotaWriteInherit, mode)
}

func quotaModeFixture(t *testing.T, mode string, amount int) (User, Token) {
	t.Helper()
	user := createReserveTestUser(t, amount)
	token := Token{UserId: user.Id, Key: "qa-" + common.GetRandomString(12), Name: "qa", RemainQuota: amount, Status: common.TokenStatusEnabled, ExpiredTime: -1, Hidden: true}
	require.NoError(t, DB.Create(&token).Error)
	identity := WischoicerIdentity{CloudID: fmt.Sprintf("p:lcqa:%016x", user.Id), UserID: user.Id, TokenID: token.Id, QuotaWriteMode: mode}
	require.NoError(t, DB.Create(&identity).Error)
	t.Cleanup(func() { require.NoError(t, DB.Delete(&identity).Error) })
	if mode == QuotaWriteDirect {
		marker := DirectQuotaAccount{UserID: user.Id}
		require.NoError(t, DB.Create(&marker).Error)
		t.Cleanup(func() { assert.NoError(t, DB.Delete(&marker).Error) })
	}
	return user, token
}

func TestQuotaModeMixedWrites(t *testing.T) {
	for _, redis := range []bool{false, true} {
		for _, batch := range []bool{false, true} {
			t.Run(fmt.Sprintf("redis=%t/batch=%t", redis, batch), func(t *testing.T) {
				truncateTables(t)
				resetBatchUpdateTestState(t)
				common.BatchUpdateEnabled = batch
				if redis {
					useUserCacheMiniRedis(t)
				}
				user, token := quotaModeFixture(t, QuotaWriteDirect, 100)
				other, otherToken := quotaModeFixture(t, QuotaWriteInherit, 100)
				child := Token{UserId: user.Id, Key: "child-" + common.GetRandomString(8), Name: "child", RemainQuota: 22}
				require.NoError(t, DB.Create(&child).Error)
				if redis {
					stale := user
					stale.Quota = 1
					require.NoError(t, populateUserCache(stale))
					staleToken := child
					staleToken.RemainQuota = 0
					_, err := cacheInitToken(staleToken)
					require.NoError(t, err)
					read, err := GetTokenByKey(child.Key, false)
					require.NoError(t, err)
					require.Equal(t, 22, read.RemainQuota)
				}
				q, err := GetUserQuota(user.Id, false)
				require.NoError(t, err)
				require.Equal(t, 100, q)
				ok, err := TryReserveUserQuota(user.Id, 60)
				require.NoError(t, err)
				require.True(t, ok)
				ok, err = TryReserveTokenQuota(child.Id, child.Key, 22, false)
				require.NoError(t, err)
				require.True(t, ok)
				ok, err = TryReserveTokenQuota(child.Id, child.Key, 1, false)
				require.NoError(t, err)
				require.False(t, ok)
				require.NoError(t, IncreaseTokenQuota(child.Id, child.Key, 2))
				require.NoError(t, RefundUserQuota(user.Id, 20))
				require.NoError(t, DecreaseUserQuota(user.Id, 4, false))
				require.NoError(t, IncreaseUserQuota(user.Id, 3, false))
				require.NoError(t, SettleWalletQuota(user.Id, 7, &SettlementToken{ID: token.Id, Key: token.Key}))
				UpdateUserUsedQuotaAndRequestCount(user.Id, 48)
				require.NoError(t, DecreaseUserQuota(other.Id, 13, false))
				require.NoError(t, DecreaseTokenQuota(otherToken.Id, otherToken.Key, 13))
				require.Equal(t, 52, getUserQuotaFromDB(t, user.Id))
				require.Equal(t, 2, getTokenFromDB(t, child.Id).RemainQuota)
				require.Equal(t, 93, getTokenFromDB(t, token.Id).RemainQuota)
				for _, tc := range []batchRow{{BatchUpdateTypeUserQuota, user.Id}, {BatchUpdateTypeTokenQuota, child.Id}, {BatchUpdateTypeTokenQuota, token.Id}} {
					n, err := pendingBatchUpdateDelta(tc.kind, tc.id)
					require.NoError(t, err)
					require.Zero(t, n)
				}
				if batch {
					require.Equal(t, 100, getUserQuotaFromDB(t, other.Id))
					require.Equal(t, 100, getTokenFromDB(t, otherToken.Id).RemainQuota)
				}
				require.NoError(t, batchUpdate())
				require.Equal(t, 87, getUserQuotaFromDB(t, other.Id))
				require.Equal(t, 87, getTokenFromDB(t, otherToken.Id).RemainQuota)
				require.Equal(t, 52, getUserQuotaFromDB(t, user.Id))
			})
		}
	}
}

func TestQuotaModeMismatchFailsClosed(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	common.BatchUpdateEnabled = true
	user, token := quotaModeFixture(t, QuotaWriteDirect, 100)
	other, otherToken := quotaModeFixture(t, QuotaWriteInherit, 200)
	invalid, badToken := quotaModeFixture(t, "other", 200)
	for _, tc := range []struct {
		wallet User
		token  Token
	}{{user, otherToken}, {other, token}, {invalid, badToken}} {
		err := SettleWalletQuota(tc.wallet.Id, 20, &SettlementToken{ID: tc.token.Id, Key: tc.token.Key})
		require.Error(t, err)
	}
	require.Error(t, DecreaseUserQuota(invalid.Id, 20, false))
	require.NoError(t, batchUpdate())
	require.Equal(t, 100, getUserQuotaFromDB(t, user.Id))
	require.Equal(t, 200, getUserQuotaFromDB(t, other.Id))
	require.Equal(t, 200, getUserQuotaFromDB(t, invalid.Id))
	require.Equal(t, 100, getTokenFromDB(t, token.Id).RemainQuota)
	require.Equal(t, 200, getTokenFromDB(t, otherToken.Id).RemainQuota)
}

func TestQuotaModeLostReservationCommit(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	useUserCacheMiniRedis(t)
	common.BatchUpdateEnabled = true
	user, _ := quotaModeFixture(t, QuotaWriteDirect, 22)
	require.NoError(t, populateUserCache(user))
	other, _ := quotaModeFixture(t, QuotaWriteInherit, 80)
	require.NoError(t, populateUserCache(other))
	require.NoError(t, DecreaseUserQuota(other.Id, 13, false))
	sqlDB, err := DB.DB()
	require.NoError(t, err)
	originalPool, originalStatement := DB.ConnPool, DB.Statement.ConnPool
	pool := &batchCommitPool{ConnPool: sqlDB, nextCommit: func(tx *sql.Tx) error {
		if err := tx.Commit(); err != nil {
			return err
		}
		return errors.New("lost commit response")
	}}
	DB.ConnPool, DB.Statement.ConnPool = pool, pool
	defer func() { DB.ConnPool, DB.Statement.ConnPool = originalPool, originalStatement }()
	ok, err := TryReserveUserQuota(user.Id, 22)
	require.ErrorIs(t, err, ErrSettlementCommitUnknown)
	require.False(t, ok)
	require.Zero(t, getUserQuotaFromDB(t, user.Id))
	cached, err := getUserQuotaCache(user.Id)
	require.NoError(t, err)
	require.Zero(t, cached)
	cached, err = getUserQuotaCache(other.Id)
	require.NoError(t, err)
	require.Equal(t, 67, cached)
	require.NoError(t, batchUpdate())
	require.Equal(t, 67, getUserQuotaFromDB(t, other.Id))
}

func TestQuotaModeCacheMetadataRepair(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	useUserCacheMiniRedis(t)
	common.BatchUpdateEnabled = true
	for _, hidden := range []bool{true, false} {
		token := createReserveTestToken(t, 100)
		token.Hidden = hidden
		key := getTokenCacheKey(token.Key)
		_, err := cacheInitToken(token)
		require.NoError(t, err)
		loaded, err := cacheGetTokenByKey(token.Key)
		require.NoError(t, err)
		require.Equal(t, hidden, loaded.Hidden)
		result, err := cacheTryReserveTokenQuota(token.Id, token.Key, 30)
		require.NoError(t, err)
		require.Equal(t, cacheQuotaOK, result)
		// 丢失管理字段时，系统令牌不得降格为普通令牌，修复元数据不能重置余额。
		require.NoError(t, common.RDB.HDel(t.Context(), key, "Hidden").Err())
		_, err = cacheGetTokenByKey(token.Key)
		if hidden {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
		_, err = cacheInitToken(token)
		require.NoError(t, err)
		loaded, err = cacheGetTokenByKey(token.Key)
		require.NoError(t, err)
		require.Equal(t, hidden, loaded.Hidden)
		require.Equal(t, 70, loaded.RemainQuota)
		require.Equal(t, 30, loaded.UsedQuota)
	}
}

func TestQuotaModeBatchGuard(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	common.BatchUpdateEnabled = true
	user, token := quotaModeFixture(t, QuotaWriteDirect, 100)
	owner, err := resolveQuotaOwner(DB, user.Id, token.Id)
	require.NoError(t, err)
	require.ErrorIs(t, owner.enqueueQuota(-3, -3), errQuotaWriteMode)
	require.ErrorIs(t, (quotaOwner{}).enqueueQuota(-3, 0), errQuotaWriteMode)
	require.NoError(t, batchUpdate())
	require.Equal(t, 100, getUserQuotaFromDB(t, user.Id))
	require.Equal(t, 100, getTokenFromDB(t, token.Id).RemainQuota)
}

func TestQuotaModeWarmRouteStillVerifiesScope(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	useUserCacheMiniRedis(t)
	common.BatchUpdateEnabled = true
	user, token := quotaModeFixture(t, QuotaWriteDirect, 22)
	wallet, err := GetUserQuota(user.Id, false)
	require.NoError(t, err)
	require.Equal(t, 22, wallet)
	ok, err := TryReserveTokenQuota(token.Id, token.Key, 1, false)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = TryReserveTokenQuota(token.Id, token.Key, 50, true)
	require.Error(t, err)
	require.False(t, ok)
	for _, change := range []map[string]any{{"revoked_at": 1}, {"revoked_at": 0, "quota_write_mode": "unknown"}, {"quota_write_mode": "direct", "cloud_id": "p:other:123456789abcdef0"}} {
		require.NoError(t, DB.Model(&WischoicerIdentity{}).Where("user_id=?", user.Id).Updates(change).Error)
		ok, err = TryReserveUserQuota(user.Id, 10)
		require.Error(t, err)
		require.False(t, ok)
		ok, err = TryReserveTokenQuota(token.Id, token.Key, 10, false)
		require.Error(t, err)
		require.False(t, ok)
		_, err = GetUserQuota(user.Id, false)
		require.Error(t, err)
	}
	require.NoError(t, DB.Where("user_id=?", user.Id).Delete(&WischoicerIdentity{}).Error)
	require.NoError(t, batchUpdate())
	require.Equal(t, 22, getUserQuotaFromDB(t, user.Id))
	require.Equal(t, 21, getTokenFromDB(t, token.Id).RemainQuota)
}

func TestQuotaModePostCreditAfterRefill(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	useUserCacheMiniRedis(t)
	common.BatchUpdateEnabled = true
	user, _ := quotaModeFixture(t, QuotaWriteDirect, 20)
	require.NoError(t, CreditUserQuota(user.Id, 10))
	require.Equal(t, 30, getUserQuotaFromDB(t, user.Id))
	user.Quota = 30
	require.NoError(t, populateUserCache(user))
	require.NoError(t, syncCommittedWalletChange(user.Id, 10))
	q, err := getUserQuotaCache(user.Id)
	require.NoError(t, err)
	require.Equal(t, 30, q)
}

func TestQuotaModeLostMappingColdLookup(t *testing.T) {
	for _, evidence := range []string{"hidden", "deleted-system-token", "group-only"} {
		t.Run(evidence, func(t *testing.T) {
			truncateTables(t)
			resetBatchUpdateTestState(t)
			common.BatchUpdateEnabled = true
			user, token := quotaModeFixture(t, QuotaWriteDirect, 100)
			var owner WischoicerIdentity
			require.NoError(t, DB.Take(&owner, "user_id=?", user.Id).Error)
			require.NoError(t, DB.Delete(&owner).Error)
			if evidence == "deleted-system-token" {
				require.NoError(t, DB.Delete(&token).Error)
			}
			if evidence == "group-only" {
				require.NoError(t, DB.Delete(&DirectQuotaAccount{UserID: user.Id}).Error)
				require.NoError(t, DB.Unscoped().Delete(&token).Error)
				g := ASRGroup{GroupRequestID: common.NewRequestId(), OwnerID: user.Id, TokenID: token.Id, ProductCode: "lcqa", OperationID: "a", RunID: "b", Epoch: 1, State: "closed"}
				require.NoError(t, DB.Create(&g).Error)
				t.Cleanup(func() { require.NoError(t, DB.Delete(&g).Error) })
			}
			ordinary := createReserveTestUser(t, 100)
			require.NoError(t, DecreaseUserQuota(ordinary.Id, 9, false))
			_, err := resolveQuotaOwner(DB.Session(&gorm.Session{}), user.Id, 0)
			require.ErrorIs(t, err, errQuotaWriteMode)
			ok, err := TryReserveUserQuota(user.Id, 40)
			require.Error(t, err)
			require.False(t, ok)
			require.Error(t, SettleWalletQuota(user.Id, 7, nil))
			require.NoError(t, batchUpdate())
			require.Equal(t, 100, getUserQuotaFromDB(t, user.Id))
			require.Equal(t, 91, getUserQuotaFromDB(t, ordinary.Id))
			if evidence == "hidden" {
				require.NoError(t, DB.Create(&owner).Error)
				ok, err = TryReserveUserQuota(user.Id, 5)
				require.NoError(t, err)
				require.True(t, ok)
				require.Equal(t, 95, getUserQuotaFromDB(t, user.Id))
			}
		})
	}
}

func TestQuotaModeStaleUnlimitedToken(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	useUserCacheMiniRedis(t)
	common.BatchUpdateEnabled = true
	user, token := quotaModeFixture(t, QuotaWriteDirect, 100000000)
	require.NoError(t, DB.Model(&Token{}).Where("id=?", token.Id).Update("unlimited_quota", true).Error)
	loaded, err := GetTokenByKey(token.Key, true)
	require.NoError(t, err)
	require.True(t, loaded.UnlimitedQuota)
	require.NoError(t, DB.Model(&Token{}).Where("id=?", token.Id).Updates(map[string]any{"unlimited_quota": false, "remain_quota": 0}).Error)
	stale, err := cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	require.True(t, stale.UnlimitedQuota)
	fresh, err := GetTokenByKey(token.Key, false)
	require.NoError(t, err)
	require.False(t, fresh.UnlimitedQuota)
	require.Zero(t, fresh.RemainQuota)
	_, err = ValidateUserToken(token.Key)
	require.ErrorIs(t, err, ErrTokenInvalid)
	ok, err := TryReserveTokenQuota(token.Id, token.Key, 10, true)
	require.Error(t, err)
	require.False(t, ok)
	require.NoError(t, DB.Model(&WischoicerIdentity{}).Where("user_id=?", user.Id).Update("revoked_at", common.GetTimestamp()).Error)
	_, err = DirectQuotaForBilling(user.Id, token.Id)
	require.Error(t, err)
	require.NoError(t, batchUpdate())
	require.Zero(t, getTokenFromDB(t, token.Id).RemainQuota)
}
