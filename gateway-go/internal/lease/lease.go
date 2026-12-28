package lease

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	// TTL 任务心跳租约过期时间。
	TTL = 30 * time.Second
	// renewInterval 心跳续约间隔。
	renewInterval = 10 * time.Second
)

// TaskKey 任务心跳租约键。
func TaskKey(taskID uint64) string {
	return fmt.Sprintf("task:lease:%d", taskID)
}

// ActivePRKey 同一 PR 当前活跃任务的 Redis 标记键。
func ActivePRKey(repoFullName string, prNumber int) string {
	return fmt.Sprintf("pr:active:%s:%d", repoFullName, prNumber)
}

// Lease 表示一次任务执行期的心跳租约。
type Lease struct {
	rdb       *redis.Client
	taskID    uint64
	owner     string
	activeKey string
	stop      chan struct{}
	done      chan struct{}
	once      sync.Once
}

// Start 设置租约并启动后台续约协程。
func Start(rdb *redis.Client, taskID uint64, owner, activeKey string) *Lease {
	l := &Lease{
		rdb:       rdb,
		taskID:    taskID,
		owner:     owner,
		activeKey: activeKey,
		stop:      make(chan struct{}),
		done:      make(chan struct{}),
	}
	l.renew()
	go l.loop()
	return l
}

func (l *Lease) renew() {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	pipe := l.rdb.Pipeline()
	pipe.Set(ctx, TaskKey(l.taskID), l.owner, TTL)
	if l.activeKey != "" {
		pipe.Set(ctx, l.activeKey, strconv.FormatUint(l.taskID, 10), TTL)
	}
	_, _ = pipe.Exec(ctx)
}

func (l *Lease) loop() {
	defer close(l.done)
	ticker := time.NewTicker(renewInterval)
	defer ticker.Stop()
	for {
		select {
		case <-l.stop:
			return
		case <-ticker.C:
			l.renew()
		}
	}
}

// Release 停止续约并释放租约键（仅当键仍属于当前持有者时删除）。
func (l *Lease) Release() {
	l.once.Do(func() {
		close(l.stop)
		<-l.done
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	l.delIfOwned(ctx, TaskKey(l.taskID), l.owner)
	if l.activeKey != "" {
		l.delIfOwned(ctx, l.activeKey, strconv.FormatUint(l.taskID, 10))
	}
}

const compareAndDeleteScript = `if redis.call("GET", KEYS[1]) == ARGV[1] then return redis.call("DEL", KEYS[1]) else return 0 end`

func (l *Lease) delIfOwned(ctx context.Context, key, value string) {
	_ = l.rdb.Eval(ctx, compareAndDeleteScript, []string{key}, value).Err()
}

// IsAlive 判断任务租约是否仍然存在。
func IsAlive(ctx context.Context, rdb *redis.Client, taskID uint64) bool {
	n, err := rdb.Exists(ctx, TaskKey(taskID)).Result()
	return err == nil && n > 0
}
