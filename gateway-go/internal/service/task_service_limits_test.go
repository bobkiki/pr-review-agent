package service

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/bobkiki/pr-review-agent/gateway-go/internal/github"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/model"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/preempt"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/ratelimit"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/store"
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

func testPayload(repo, sender, sha string) *github.PullRequestPayload {
	p := &github.PullRequestPayload{Action: "opened", Number: 1}
	p.PullRequest.Number = 1
	p.PullRequest.Head.SHA = sha
	p.PullRequest.Head.Repo.FullName = repo
	p.PullRequest.Base.Repo.FullName = repo
	p.Repository.FullName = repo
	p.Repository.Private = true
	p.Sender.Login = sender
	return p
}

func TestTaskServiceRateLimitedAndBudgetExceeded(t *testing.T) {
	db, err := store.Open("postgres://pr_review:pr_review@localhost:5432/pr_review?sslmode=disable")
	if err != nil {
		t.Skipf("PostgreSQL 不可用: %v", err)
	}
	sqlDB, _ := db.DB()
	if err := sqlDB.Ping(); err != nil {
		t.Skipf("PostgreSQL 不可用: %v", err)
	}
	if err := store.AutoMigrate(db); err != nil {
		t.Fatalf("迁移失败: %v", err)
	}
	rdb := openTestRedis(t)
	defer rdb.Close()
	ctx := context.Background()
	prefix := fmt.Sprintf("test-svc-%d:", time.Now().UnixNano())
	defer cleanupPrefix(t, rdb, prefix)

	run := time.Now().UnixNano()
	repo := fmt.Sprintf("testowner/rl-%d", run)
	sender := fmt.Sprintf("u%d", run)

	l := ratelimit.New(rdb, ratelimit.Config{
		BucketCapacity: 100,
		RefillPerSec:   1,
		TaskTokenCost:  100,
		DailyBudgetCNY: 100,
		Prefix:         prefix,
	})
	svc := NewTaskService(db, rdb, preempt.NewRegistry(), l)

	d1 := fmt.Sprintf("deliv-1-%d", run)
	task, dup, err := svc.HandlePullRequest(ctx, d1, testPayload(repo, sender, "sha1"))
	if err != nil || dup || task == nil {
		t.Fatalf("首次任务应创建成功: task=%v dup=%v err=%v", task, dup, err)
	}
	defer db.Unscoped().Delete(task)
	defer rdb.Del(ctx, fmt.Sprintf("webhook:delivery:%s", d1))

	d2 := fmt.Sprintf("deliv-2-%d", run)
	_, _, err = svc.HandlePullRequest(ctx, d2, testPayload(repo, sender, "sha2"))
	if !errors.Is(err, ratelimit.ErrRateLimited) {
		t.Fatalf("期望 ErrRateLimited，实际: %v", err)
	}
	if n, _ := rdb.Exists(ctx, fmt.Sprintf("webhook:delivery:%s", d2)).Result(); n != 0 {
		t.Fatalf("限流拒绝后应释放 delivery 幂等键")
	}

	budgetPrefix := fmt.Sprintf("test-svc-budget-%d:", time.Now().UnixNano())
	defer cleanupPrefix(t, rdb, budgetPrefix)
	l2 := ratelimit.New(rdb, ratelimit.Config{
		BucketCapacity: 100000,
		RefillPerSec:   100000,
		TaskTokenCost:  100,
		DailyBudgetCNY: 0.01,
		Prefix:         budgetPrefix,
	})
	if st, err := l2.AddCost(ctx, 0.02); err != nil || st.Allowed {
		t.Fatalf("应触发预算熔断: %+v err=%v", st, err)
	}
	svc2 := NewTaskService(db, rdb, preempt.NewRegistry(), l2)
	d3 := fmt.Sprintf("deliv-3-%d", run)
	_, _, err = svc2.HandlePullRequest(ctx, d3, testPayload(repo+"-budget", sender, "sha3"))
	if !errors.Is(err, ratelimit.ErrBudgetExceeded) {
		t.Fatalf("期望 ErrBudgetExceeded，实际: %v", err)
	}
	var count int64
	db.Model(&model.ReviewTask{}).Where("repo_full_name = ?", repo+"-budget").Count(&count)
	if count != 0 {
		t.Fatalf("预算熔断后不应创建任务，实际 count=%d", count)
	}
}
