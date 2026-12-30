package model

import (
	"bufio"
	"context"
	"math"
	"net"
	"testing"
	"testing/synctest"

	"github.com/QuantumNous/new-api/common"
	"github.com/alicebob/miniredis/v2/proto"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestDirectQuotaRefundOverCapacity(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	common.BatchUpdateEnabled = true
	setWischoicerCapacity(t, 100)
	user, _ := quotaModeFixture(t, QuotaWriteDirect, 100)
	// 预扣后另一笔入账占满软上限，原预扣仍须完整退回一次。
	held, err := TryReserveUserQuota(user.Id, 22)
	require.NoError(t, err)
	require.True(t, held)
	require.NoError(t, IncreaseUserQuota(user.Id, 22, true))
	original := DB
	defer func() { DB = original }()
	var lost error
	DB, lost = loseASRTestCommitReply(t, original)
	err = RefundUserQuota(user.Id, 22)
	DB = original
	require.ErrorIs(t, err, ErrSettlementCommitUnknown)
	require.ErrorIs(t, err, lost)
	assert.Equal(t, 122, getUserQuotaFromDB(t, user.Id))
	pending, err := pendingBatchUpdateDelta(BatchUpdateTypeUserQuota, user.Id)
	require.NoError(t, err)
	assert.Zero(t, pending)

	// 存储硬界拒绝发生于提交前，不得误报提交结果不明。
	require.NoError(t, DB.Model(&user).UpdateColumn("quota", math.MaxInt64-1).Error)
	err = RefundUserQuota(user.Id, 22)
	require.ErrorIs(t, err, ErrWischoicerQuotaOverflow)
	assert.NotErrorIs(t, err, ErrSettlementCommitUnknown)
	assert.EqualValues(t, math.MaxInt64-1, getUserQuotaFromDB(t, user.Id))
}

func TestDirectQuotaRefundAfterTokenDeletion(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	common.BatchUpdateEnabled = true
	_, token := quotaModeFixture(t, QuotaWriteDirect, 22)
	held, err := TryReserveTokenQuota(token.Id, token.Key, 22, false)
	require.NoError(t, err)
	require.True(t, held)
	require.NoError(t, DB.Model(&token).UpdateColumn("status", common.TokenStatusDisabled).Error)
	require.NoError(t, DB.Delete(&token).Error)

	require.NoError(t, IncreaseTokenQuota(token.Id, token.Key, 22))
	require.ErrorIs(t, DecreaseTokenQuota(token.Id, token.Key, 1), gorm.ErrRecordNotFound)
	var stored Token
	require.NoError(t, DB.Unscoped().First(&stored, token.Id).Error)
	assert.True(t, stored.DeletedAt.Valid)
	assert.Equal(t, common.TokenStatusDisabled, stored.Status)
	assert.Equal(t, 22, stored.RemainQuota)
	assert.Zero(t, stored.UsedQuota)
	pending, err := pendingBatchUpdateDelta(BatchUpdateTypeTokenQuota, token.Id)
	require.NoError(t, err)
	assert.Zero(t, pending)
}

func TestDirectQuotaCacheWalletTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// 首次命令耗尽自己的期限，后续命令仅使用内存管道，不监听端口。
		client, server := net.Pipe()
		defer server.Close()
		defer client.Close()
		first := true
		rdb := redis.NewClient(&redis.Options{
			MaxRetries: -1, IdleCheckFrequency: -1,
			Dialer: func(ctx context.Context, _, _ string) (net.Conn, error) {
				if first {
					first = false
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return client, nil
			},
		})
		defer rdb.Close()
		previous := common.RDB
		common.RDB = rdb
		defer func() { common.RDB = previous }()
		commands := make(chan []string, 2)
		go func() {
			defer close(commands)
			reader := bufio.NewReader(server)
			for range 2 {
				raw, err := proto.Read(reader)
				if err != nil {
					return
				}
				cmd, err := proto.ReadStrings(raw)
				if err != nil {
					return
				}
				commands <- cmd
				if _, err := server.Write([]byte(":1\r\n")); err != nil {
					return
				}
			}
		}()
		generation := "wallet-old"
		token := &SettlementToken{ID: 22, Key: "synthetic-refund"}
		counter := directQuotaCache{userID: 11, wallet: &generation, token: token, tokenGeneration: "token-old"}
		counter.finish(7, nil)
		require.Len(t, commands, 2)
		invalidate, syncToken := <-commands, <-commands
		assert.Equal(t, []string{"eval", invalidateQuotaGeneration, "1", getUserCacheKey(11), generation}, invalidate)
		require.Len(t, syncToken, 8)
		assert.Equal(t, []string{"eval", matchQuotaGeneration + tokenQuotaDeltaScript, "1", getTokenCacheKey(token.Key), "7", "22"}, syncToken[:6])
		assert.Equal(t, "token-old", syncToken[7])
	})
}
