package middleware

import (
	"context"
	"crypto/sha256"
	"fmt"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
)

// RealtimeASRPreAuthLimit 在查主库前限制来自已允许 TCP 对端的总尝试数。
// 建流和查单共用专用桶，复用通用 API 的数值设置，始终启用。
func RealtimeASRPreAuthLimit(p ASRPolicy) gin.HandlerFunc {
	limit, window := common.GlobalApiRateLimitNum, common.GlobalApiRateLimitDuration
	if limit == 0 {
		limit = 360
	}
	if window == 0 {
		window = 180
	}
	var memory common.InMemoryRateLimiter
	memory.Init(0) // 生产监听器只允许配置中的单个对端。

	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		peer, allowed := p.requestPeer(c.Request)
		if !allowed {
			rejectASR(c, errASRForbidden)
			return
		}
		enforceASRLimit(c, &memory, redisIPRateLimitKey("ASR:entry", peer.String()), limit, window)
	}
}

var asrReceiptMemory common.InMemoryRateLimiter

// RealtimeASRReceiptLimit 按已鉴权账户及原号独立限频。缓存不暴露原号。
func RealtimeASRReceiptLimit() gin.HandlerFunc {
	limit, window := common.SearchRateLimitNum, common.SearchRateLimitDuration
	asrReceiptMemory.Init(common.RateLimitKeyExpirationDuration)
	return func(c *gin.Context) {
		owner := CurrentASR(c).OwnerID
		if owner <= 0 {
			rejectASR(c, errASRUnauthorized)
			return
		}
		digest := sha256.Sum256([]byte(c.Param("requestId")))
		key := redisUserRateLimitKey(fmt.Sprintf("ASR:receipt:%x", digest), owner)
		enforceASRLimit(c, &asrReceiptMemory, key, limit, window)
	}
}

func enforceASRLimit(c *gin.Context, memory *common.InMemoryRateLimiter, key string, limit int, window int64) {
	if limit <= 0 || window <= 0 {
		rejectASR(c, model.ErrASRUnavailable)
		return
	}
	retryAfter := window
	var allowed bool
	if common.RedisEnabled {
		var err error
		allowed, _, retryAfter, err = redisFixedWindowTake(c.Request.Context(), key, limit, window)
		if err != nil {
			rejectASR(c, model.ErrASRUnavailable)
			return
		}
	} else {
		allowed = memory.Request(key, limit, window)
	}
	if !allowed {
		c.Header("Retry-After", strconv.FormatInt(max(1, retryAfter), 10))
		rejectASR(c, errASRRateLimited)
		return
	}
	c.Next()
}

type asrLimits struct {
	total, success int
	window         int64
}

type asrMemoryBucket struct {
	total, success []int64
	pending        int
}

type asrMemoryLimit struct {
	mu      sync.Mutex
	started time.Time
	buckets map[string]*asrMemoryBucket
}

type asrGrantPublishedKey struct{}

// MarkASRGrantPublished 记录会话至少成功写出过一份发送许可。
func MarkASRGrantPublished(c *gin.Context) {
	c.Set(asrGrantPublishedKey{}, true)
}

// RealtimeASRSessionLimit 按已鉴权账户和分组一次准入整组，计数按实际路数。
// 同一专用监听器复用内存桶。启用 Redis 时由共享缓存负责跨实例准入。
func RealtimeASRSessionLimit() gin.HandlerFunc {
	memory := asrMemoryLimit{started: time.Now(), buckets: make(map[string]*asrMemoryBucket)}
	return func(c *gin.Context) {
		if !setting.ModelRequestRateLimitEnabled {
			c.Next()
			return
		}
		access := CurrentASR(c)
		if access.OwnerID <= 0 || access.Group == "" {
			rejectASR(c, errASRForbidden)
			return
		}
		var lanes int
		switch c.GetHeader(asrLanesHeader) {
		case "1":
			lanes = 1
		case "2":
			lanes = 2
		default:
			rejectASR(c, model.ErrASRInvalid)
			return
		}
		limits := asrLimits{
			total: setting.ModelRequestRateLimitCount, success: setting.ModelRequestRateLimitSuccessCount,
			window: rateLimitDurationSeconds(setting.ModelRequestRateLimitDurationMinutes),
		}
		subject := strconv.Itoa(access.OwnerID)
		if total, success, found := setting.GetGroupRateLimit(access.Group); found {
			limits.total, limits.success = total, success
			subject += ":" + access.Group
		}
		if limits.total == 0 && limits.success == 0 {
			c.Next()
			return
		}
		if limits.total < 0 || limits.success < 0 || limits.window <= 0 {
			rejectASR(c, model.ErrASRUnavailable)
			return
		}

		var complete func(bool)
		var allowed bool
		if common.RedisEnabled {
			var err error
			complete, allowed, err = admitASRRedis(c, subject, limits, lanes)
			if err != nil {
				rejectASR(c, err)
				return
			}
		} else {
			complete, allowed = memory.admit(subject, limits, lanes)
		}
		if !allowed {
			c.Header("Retry-After", strconv.FormatInt(limits.window, 10))
			rejectASR(c, errASRRateLimited)
			return
		}
		if complete == nil {
			c.Next()
			return
		}
		// 请求结束前保留在途名额。只有成功写出许可的会话才转入成功计数。
		defer func() { complete(c.GetBool(asrGrantPublishedKey{})) }()
		c.Next()
	}
}

func (m *asrMemoryLimit) admit(subject string, limits asrLimits, lanes int) (func(bool), bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	b := m.buckets[subject]
	if b == nil {
		b = &asrMemoryBucket{}
		m.buckets[subject] = b
	}
	now := int64(time.Since(m.started) / time.Second)
	b.total = trimASRWindow(b.total, now-limits.window)
	b.success = trimASRWindow(b.success, now-limits.window)
	if (limits.total > 0 && len(b.total) > limits.total-lanes) ||
		(limits.success > 0 && len(b.success)+b.pending > limits.success-lanes) {
		return nil, false
	}
	if limits.total > 0 {
		for range lanes {
			b.total = append(b.total, now)
		}
	}
	if limits.success == 0 {
		return nil, true
	}
	b.pending += lanes
	return func(success bool) {
		m.mu.Lock()
		defer m.mu.Unlock()
		b.pending -= lanes
		if success {
			now := int64(time.Since(m.started) / time.Second)
			for range lanes {
				b.success = append(b.success, now)
			}
		}
	}, true
}

func trimASRWindow(times []int64, cutoff int64) []int64 {
	return times[sort.Search(len(times), func(i int) bool { return times[i] > cutoff }):]
}

// Redis 时间作为跨实例唯一时钟。在途名额的分数为租期截止时刻，成功后改为
// 完成时刻。若进程退出或收尾无法确认，最迟在租期加一个成功窗口后自动回收。
const asrReservationLease = time.Minute

// 总次数沿用 Redis 模型限流的令牌桶口径。检查总次数与成功次数都通过才整组写入。
// 重试使用同一个服务端随机号，避免脚本已提交但响应丢失时重复消耗名额。
var asrRedisAdmit = redis.NewScript(`
local lanes, window, total, success = tonumber(ARGV[1]), tonumber(ARGV[2]), tonumber(ARGV[3]), tonumber(ARGV[4])
local first, second = ARGV[5] .. ':1', ARGV[5] .. ':2'
local lease = tonumber(ARGV[6])
if (success > 0 and redis.call('ZSCORE', KEYS[2], first)) or
   (success == 0 and redis.call('EXISTS', KEYS[3]) == 1) then
    return 1
end

local clock = redis.call('TIME')
local seconds = tonumber(clock[1])
local now = seconds * 1000 + math.floor(tonumber(clock[2])/1000)
local cutoff = now - window * 1000
local remaining = 0
if total > 0 then
    local bucket = redis.call('HMGET', KEYS[1], 'tokens', 'last_time')
    local capacity = total * window
    local tokens = tonumber(bucket[1]) or capacity
    local elapsed = math.min(window, seconds - (tonumber(bucket[2]) or seconds))
    remaining = math.min(capacity, tokens + elapsed * total) - lanes * window
    if remaining < 0 then
        return 0
    end
end
if success > 0 and redis.call('ZCOUNT', KEYS[2], '(' .. cutoff, '+inf') > success - lanes then
    return 0
end

if total > 0 then
    redis.call('HSET', KEYS[1], 'tokens', string.format('%.0f', remaining), 'last_time', seconds)
    redis.call('EXPIRE', KEYS[1], window)
end
if success > 0 then
    redis.call('ZREMRANGEBYSCORE', KEYS[2], '-inf', cutoff)
    local untilTime = now + lease * 1000
    if lanes == 2 then
        redis.call('ZADD', KEYS[2], untilTime, first, untilTime, second)
    else
        redis.call('ZADD', KEYS[2], untilTime, first)
    end
    redis.call('EXPIRE', KEYS[2], window + lease)
else
    redis.call('SET', KEYS[3], 1, 'EX', window)
end
return 1
`)

// 续租、成功与失败都只更新自己的预留号。过期后不能靠迟到的心跳复活。
var asrRedisUpdate = redis.NewScript(`
local first, second = ARGV[1] .. ':1', ARGV[1] .. ':2'
if ARGV[2] == 'release' then
    return redis.call('ZREM', KEYS[1], first, second)
end
local clock = redis.call('TIME')
local now = tonumber(clock[1]) * 1000 + math.floor(tonumber(clock[2])/1000)
local score = tonumber(redis.call('ZSCORE', KEYS[1], first))
if not score or score <= now then
    return 0
end
local nextScore = now
if ARGV[2] == 'renew' then
    nextScore = now + tonumber(ARGV[4]) * 1000
    redis.call('EXPIRE', KEYS[1], tonumber(ARGV[3]) + tonumber(ARGV[4]))
end
redis.call('ZADD', KEYS[1], 'XX', nextScore, first, nextScore, second)
return 1
`)

func admitASRRedis(c *gin.Context, subject string, limits asrLimits, lanes int) (func(bool), bool, error) {
	const maxExactInteger = 1<<53 - 1
	rdb := common.RDB
	// Lua 双精度整数运算必须能精确表示桶容量及窗口毫秒数。
	if rdb == nil || limits.window > maxExactInteger/int64(max(limits.total, 1000)) || int64(limits.success) > maxExactInteger {
		return nil, false, model.ErrASRUnavailable
	}
	key := "rateLimit:asr:session:{" + subject + "}"
	reservation := common.GetUUID()
	keys := []string{key + ":total", key + ":success", key + ":attempt:" + reservation}
	lease := int64(asrReservationLease / time.Second)
	parent := c.Request.Context()
	allowed, err := asrRedisAdmit.Run(parent, rdb, keys, lanes, limits.window,
		limits.total, limits.success, reservation, lease).Int()
	if err != nil || (allowed != 0 && allowed != 1) {
		return nil, false, model.ErrASRUnavailable
	}
	if allowed == 0 || limits.success == 0 {
		return nil, allowed == 1, nil
	}

	update := func(action string) bool {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), time.Second)
		defer cancel()
		n, err := asrRedisUpdate.Run(ctx, rdb, keys[1:2], reservation, action, limits.window, lease).Int()
		return err == nil && n > 0
	}
	// 长连接不因一个计数窗口过去而失去在途保护。续租失败即撤去本次请求上下文。
	ctx, cancel := context.WithCancel(parent)
	c.Request = c.Request.WithContext(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(asrReservationLease / 3)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !update("renew") {
					logger.LogWarn(parent, common.LogText("ASR rate limit reservation renewal failed"))
					cancel()
					return
				}
			}
		}
	}()
	return func(success bool) {
		cancel()
		<-stopped
		action := "release"
		if success {
			action = "complete"
		}
		if !update(action) {
			logger.LogWarn(parent, common.LogText("ASR rate limit reservation could not be finalized"))
		}
	}, true, nil
}
