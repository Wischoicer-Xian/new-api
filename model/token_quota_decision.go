package model

import (
	"errors"

	"github.com/QuantumNous/new-api/common"
)

// ErrTokenQuotaCacheUnavailable 表示 Redis 开着却读不到这把令牌的权威余额：Redis 出错，或者元数据变更的
// 围栏期内缓存不写入。批量更新模式下数据库余额可能落后于缓存，这时调用方不应拿数据库余额去猜。
var ErrTokenQuotaCacheUnavailable = errors.New("token quota cache is unavailable")

// GetTokenForQuotaDecision 按鉴权与预占实际使用的来源返回令牌及其余额，供只读判定使用：不预占、不扣费。
//
// 直接账户和 Redis 关闭时均以主库为准。其他账户开启 Redis 时以缓存余额为准（批量更新模式下数据库会落后）：
// 缓存命中直接用；未命中时照真实读取路径用数据库快照初始化缓存后再读一次，批量模式下先把已入队、
// 还没落库的增量补进快照，免得初始化出一个过期的余额。初始化失败或仍读不到时返回
// ErrTokenQuotaCacheUnavailable，不回退到数据库去猜。
//
// 缓存未命中时初始化缓存是读路径的既有行为（GetTokenByKey 同样如此），不是额度变更。
func GetTokenForQuotaDecision(id int, userId int) (*Token, error) {
	token, err := GetTokenByIds(id, userId)
	if err != nil {
		return nil, err
	}
	// GetTokenByIds 已按两个编号验证归属，子令牌继承该用户的写账方式。
	direct, err := directQuotaForAccount(DB, token.UserId, 0)
	if err != nil {
		return nil, err
	}
	if direct || !common.RedisEnabled {
		return token, nil
	}
	if common.RDB == nil {
		return nil, ErrTokenQuotaCacheUnavailable
	}
	if cached, cacheErr := cacheGetTokenByKey(token.Key); cacheErr == nil {
		if cached.Id != token.Id {
			return nil, ErrTokenQuotaCacheUnavailable
		}
		return cached, nil
	}
	snapshot := *token
	if common.BatchUpdateEnabled {
		pending, err := pendingBatchUpdateDelta(BatchUpdateTypeTokenQuota, token.Id)
		if err != nil {
			return nil, ErrTokenQuotaCacheUnavailable
		}
		snapshot.RemainQuota += pending
		snapshot.UsedQuota -= pending
	}
	if _, cacheErr := cacheInitToken(snapshot); cacheErr != nil {
		return nil, ErrTokenQuotaCacheUnavailable
	}
	cached, cacheErr := cacheGetTokenByKey(token.Key)
	if cacheErr != nil || cached.Id != token.Id {
		return nil, ErrTokenQuotaCacheUnavailable
	}
	return cached, nil
}
