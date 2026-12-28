package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

var (
	ErrRateLimited   = errors.New("rate limit exceeded")
	ErrBudgetExceeded = errors.New("daily budget exceeded")
)

const (
	bucketKeyPrefix  = "ratelimit:"
	budgetKeyPrefix  = "budget:daily:"
	breakerKeyPrefix = "budget:breaker:"
	bucketTTLSeconds = 3600
)

// Config 限流与预算配置。
type Config struct {
	BucketCapacity     float64 // 令牌桶容量（tokens）
	RefillPerSec       float64 // 每秒补充 tokens
	TaskTokenCost      float64 // 单次任务预估消耗 tokens
	DailyBudgetCNY     float64 // 单日全局金额硬顶
	InputPricePerMil   float64 // 输入单价（元 / 百万 tokens）
	OutputPricePerMil  float64 // 输出单价（元 / 百万 tokens）
	Prefix             string  // 可选 key 前缀（测试隔离用）
}

// Status 表示一次限流/预算检查的结果。
type Status struct {
	Allowed    bool
	Remaining  float64
	RetryAfter time.Duration
	SpentCNY   float64
	CapCNY     float64
}

type Limiter struct {
	rdb *redis.Client
	cfg Config
}

func New(rdb *redis.Client, cfg Config) *Limiter {
	if cfg.BucketCapacity <= 0 {
		cfg.BucketCapacity = 200000
	}
	if cfg.RefillPerSec <= 0 {
		cfg.RefillPerSec = 1000
	}
	if cfg.TaskTokenCost <= 0 {
		cfg.TaskTokenCost = 20000
	}
	if cfg.DailyBudgetCNY <= 0 {
		cfg.DailyBudgetCNY = 3
	}
	return &Limiter{rdb: rdb, cfg: cfg}
}

func (l *Limiter) TaskTokenCost() float64 {
	return l.cfg.TaskTokenCost
}

func (l *Limiter) DailyBudgetCNY() float64 {
	return l.cfg.DailyBudgetCNY
}

// EstimateCostCNY 按 Token 用量估算单次调用成本（元）。
func (l *Limiter) EstimateCostCNY(inputTokens, outputTokens int64) float64 {
	return (float64(inputTokens)*l.cfg.InputPricePerMil + float64(outputTokens)*l.cfg.OutputPricePerMil) / 1_000_000.0
}

// 原子令牌桶脚本：返回 {allowed, remaining, retry_after_ms}
var tokenBucketScript = redis.NewScript(`
local key = KEYS[1]
local capacity = tonumber(ARGV[1])
local refill = tonumber(ARGV[2])
local cost = tonumber(ARGV[3])
local now = tonumber(ARGV[4])
local ttl = tonumber(ARGV[5])

local data = redis.call('HMGET', key, 'tokens', 'ts')
local tokens = tonumber(data[1])
local ts = tonumber(data[2])
if tokens == nil or ts == nil then
  tokens = capacity
  ts = now
end

local elapsed = now - ts
if elapsed < 0 then elapsed = 0 end
tokens = math.min(capacity, tokens + elapsed * refill / 1000.0)

local allowed = 0
local retry_ms = 0
if tokens >= cost then
  tokens = tokens - cost
  allowed = 1
else
  local need = cost - tokens
  if refill > 0 then
    retry_ms = math.ceil(need / refill * 1000)
  else
    retry_ms = -1
  end
end

redis.call('HSET', key, 'tokens', tostring(tokens), 'ts', tostring(now))
redis.call('EXPIRE', key, ttl)
return {allowed, tostring(tokens), retry_ms}
`)

// Allow 按 scope + id 扣减令牌桶（例如 scope=repo/user）。
func (l *Limiter) Allow(ctx context.Context, scope, id string, cost float64) (Status, error) {
	if cost <= 0 {
		cost = l.cfg.TaskTokenCost
	}
	nowMs := time.Now().UnixMilli()
	key := bucketKeyPrefix + l.cfg.Prefix + scope + ":" + id
	raw, err := tokenBucketScript.Run(ctx, l.rdb, []string{key},
		l.cfg.BucketCapacity, l.cfg.RefillPerSec, cost, nowMs, bucketTTLSeconds,
	).Result()
	if err != nil {
		return Status{}, fmt.Errorf("令牌桶脚本执行失败: %w", err)
	}
	arr, ok := raw.([]any)
	if !ok || len(arr) < 3 {
		return Status{}, fmt.Errorf("令牌桶脚本返回格式异常: %v", raw)
	}
	allowed := toInt64(arr[0]) == 1
	remaining := toFloat64(arr[1])
	retryMs := toInt64(arr[2])
	return Status{
		Allowed:    allowed,
		Remaining:  remaining,
		RetryAfter: time.Duration(retryMs) * time.Millisecond,
	}, nil
}

var checkBudgetScript = redis.NewScript(`
local total = tonumber(redis.call('GET', KEYS[1]) or '0')
local cap = tonumber(ARGV[1])
local tripped = redis.call('EXISTS', KEYS[2])
local allowed = 1
if tripped == 1 or total >= cap then
  allowed = 0
end
return {allowed, tostring(total)}
`)

var addCostScript = redis.NewScript(`
local key = KEYS[1]
local breaker = KEYS[2]
local add = tonumber(ARGV[1])
local cap = tonumber(ARGV[2])
local ttl = tonumber(ARGV[3])

local total = tonumber(redis.call('GET', key) or '0') + add
redis.call('SET', key, tostring(total), 'EX', ttl)
local tripped = 0
if total >= cap then
  redis.call('SET', breaker, '1', 'EX', ttl)
  tripped = 1
end
return {tostring(total), tripped}
`)

func (l *Limiter) dayKeys(now time.Time) (budgetKey, breakerKey string, ttlSeconds int) {
	date := now.Format("2006-01-02")
	y, m, d := now.Date()
	next := time.Date(y, m, d+1, 0, 0, 0, 0, now.Location())
	ttl := int(time.Until(next).Seconds()) + 60
	if ttl < 60 {
		ttl = 60
	}
	return budgetKeyPrefix + l.cfg.Prefix + date, breakerKeyPrefix + l.cfg.Prefix + date, ttl
}

// CheckBudget 检查当日全局预算是否仍可用（熔断后拒绝）。
func (l *Limiter) CheckBudget(ctx context.Context) (Status, error) {
	budgetKey, breakerKey, _ := l.dayKeys(time.Now())
	raw, err := checkBudgetScript.Run(ctx, l.rdb, []string{budgetKey, breakerKey}, l.cfg.DailyBudgetCNY).Result()
	if err != nil {
		return Status{}, fmt.Errorf("预算检查脚本执行失败: %w", err)
	}
	arr, ok := raw.([]any)
	if !ok || len(arr) < 2 {
		return Status{}, fmt.Errorf("预算检查脚本返回格式异常: %v", raw)
	}
	return Status{
		Allowed:  toInt64(arr[0]) == 1,
		SpentCNY: toFloat64(arr[1]),
		CapCNY:   l.cfg.DailyBudgetCNY,
	}, nil
}

// AddCost 累加当日全局成本；达到硬顶时自动置熔断标记。
func (l *Limiter) AddCost(ctx context.Context, cny float64) (Status, error) {
	if cny < 0 {
		cny = 0
	}
	budgetKey, breakerKey, ttl := l.dayKeys(time.Now())
	raw, err := addCostScript.Run(ctx, l.rdb, []string{budgetKey, breakerKey},
		strconv.FormatFloat(cny, 'f', 6, 64), l.cfg.DailyBudgetCNY, ttl,
	).Result()
	if err != nil {
		return Status{}, fmt.Errorf("预算累加脚本执行失败: %w", err)
	}
	arr, ok := raw.([]any)
	if !ok || len(arr) < 2 {
		return Status{}, fmt.Errorf("预算累加脚本返回格式异常: %v", raw)
	}
	return Status{
		Allowed:  toInt64(arr[1]) == 0,
		SpentCNY: toFloat64(arr[0]),
		CapCNY:   l.cfg.DailyBudgetCNY,
	}, nil
}

func toInt64(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case string:
		n, _ := strconv.ParseInt(x, 10, 64)
		return n
	case float64:
		return int64(x)
	default:
		return 0
	}
}

func toFloat64(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int64:
		return float64(x)
	case int:
		return float64(x)
	case string:
		f, _ := strconv.ParseFloat(x, 64)
		return f
	default:
		return 0
	}
}
