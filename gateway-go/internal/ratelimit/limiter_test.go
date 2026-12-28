package ratelimit

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func openTestRedis(t *testing.T) *redis.Client {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: "localhost:6379"})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		t.Skipf("Redis 不可用，跳过测试: %v", err)
	}
	return rdb
}

func cleanupPrefix(t *testing.T, rdb *redis.Client, prefix string) {
	t.Helper()
	ctx := context.Background()
	keys, _ := rdb.Keys(ctx, "*"+prefix+"*").Result()
	if len(keys) > 0 {
		rdb.Del(ctx, keys...)
	}
}

func TestTokenBucketAllowAndReject(t *testing.T) {
	rdb := openTestRedis(t)
	defer rdb.Close()
	ctx := context.Background()
	prefix := fmt.Sprintf("test-%d:", time.Now().UnixNano())
	defer cleanupPrefix(t, rdb, prefix)

	l := New(rdb, Config{
		BucketCapacity: 1000,
		RefillPerSec:   10,
		TaskTokenCost:  600,
		Prefix:         prefix,
	})
	st, err := l.Allow(ctx, "repo", "owner/repo", 600)
	if err != nil || !st.Allowed {
		t.Fatalf("首次应放行: %+v err=%v", st, err)
	}
	if st.Remaining < 390 || st.Remaining > 400 {
		t.Fatalf("剩余 tokens 异常: %v", st.Remaining)
	}

	st2, err := l.Allow(ctx, "repo", "owner/repo", 600)
	if err != nil {
		t.Fatalf("Allow 出错: %v", err)
	}
	if st2.Allowed {
		t.Fatalf("tokens 不足时应拒绝: %+v", st2)
	}
	if st2.RetryAfter <= 0 {
		t.Fatalf("应返回 RetryAfter: %+v", st2)
	}

	// 不同 key 互不影响
	st3, err := l.Allow(ctx, "user", "alice", 600)
	if err != nil || !st3.Allowed {
		t.Fatalf("不同 scope/id 应放行: %+v err=%v", st3, err)
	}
}

func TestTokenBucketRefill(t *testing.T) {
	rdb := openTestRedis(t)
	defer rdb.Close()
	ctx := context.Background()
	prefix := fmt.Sprintf("test-refill-%d:", time.Now().UnixNano())
	defer cleanupPrefix(t, rdb, prefix)

	l := New(rdb, Config{
		BucketCapacity: 100,
		RefillPerSec:   1000,
		TaskTokenCost:  90,
		Prefix:         prefix,
	})
	st, err := l.Allow(ctx, "repo", "o/r", 90)
	if err != nil || !st.Allowed {
		t.Fatalf("首次应放行: %+v err=%v", st, err)
	}
	time.Sleep(120 * time.Millisecond)
	st2, err := l.Allow(ctx, "repo", "o/r", 90)
	if err != nil || !st2.Allowed {
		t.Fatalf("补充 tokens 后应放行: %+v err=%v", st2, err)
	}
}

func TestDailyBudgetAccumulateAndBreaker(t *testing.T) {
	rdb := openTestRedis(t)
	defer rdb.Close()
	ctx := context.Background()
	prefix := fmt.Sprintf("test-budget-%d:", time.Now().UnixNano())
	defer cleanupPrefix(t, rdb, prefix)

	l := New(rdb, Config{
		DailyBudgetCNY:   1.0,
		InputPricePerMil: 2.0,
		OutputPricePerMil: 8.0,
		Prefix:           prefix,
	})

	if got := l.EstimateCostCNY(1_000_000, 500_000); got != 6.0 {
		t.Fatalf("成本估算异常: %v", got)
	}

	st, err := l.CheckBudget(ctx)
	if err != nil || !st.Allowed || st.SpentCNY != 0 {
		t.Fatalf("初始预算应可用: %+v err=%v", st, err)
	}
	st, err = l.AddCost(ctx, 0.4)
	if err != nil || !st.Allowed || st.SpentCNY < 0.399 || st.SpentCNY > 0.401 {
		t.Fatalf("累加 0.4 后异常: %+v err=%v", st, err)
	}
	st, err = l.AddCost(ctx, 0.7)
	if err != nil {
		t.Fatalf("AddCost 出错: %v", err)
	}
	if st.Allowed {
		t.Fatalf("超过硬顶后应触发熔断: %+v", st)
	}
	if st.SpentCNY < 1.09 || st.SpentCNY > 1.11 {
		t.Fatalf("累计金额异常: %v", st.SpentCNY)
	}
	st, err = l.CheckBudget(ctx)
	if err != nil || st.Allowed {
		t.Fatalf("熔断后 CheckBudget 应拒绝: %+v err=%v", st, err)
	}
	budgetKey, breakerKey, _ := l.dayKeys(time.Now())
	ttl, _ := rdb.TTL(ctx, budgetKey).Result()
	if ttl <= 0 {
		t.Fatalf("预算 key 应带 TTL: %v", ttl)
	}
	if n, _ := rdb.Exists(ctx, breakerKey).Result(); n != 1 {
		t.Fatalf("熔断标记未写入")
	}
}
