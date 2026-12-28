package queue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	StreamKey  = "review:tasks"
	GroupName  = "review-workers"
	blockWait  = 2 * time.Second
	claimIdle  = 60 * time.Second
)

// Enqueue 将任务 ID 追加到 Redis Stream。
func Enqueue(ctx context.Context, rdb *redis.Client, taskID uint64) error {
	err := rdb.XAdd(ctx, &redis.XAddArgs{
		Stream: StreamKey,
		MaxLen: 10000,
		Approx: true,
		Values: map[string]any{"task_id": strconv.FormatUint(taskID, 10)},
	}).Err()
	if err != nil {
		return fmt.Errorf("任务入队失败: %w", err)
	}
	return nil
}

// EnsureGroup 创建消费者组（已存在则忽略）。
func EnsureGroup(ctx context.Context, rdb *redis.Client) error {
	err := rdb.XGroupCreateMkStream(ctx, StreamKey, GroupName, "0").Err()
	if err != nil && !isBusyGroup(err) {
		return fmt.Errorf("创建消费者组失败: %w", err)
	}
	return nil
}

func isBusyGroup(err error) bool {
	return err != nil && len(err.Error()) >= 9 && err.Error()[:9] == "BUSYGROUP"
}

// JobHandler 处理单个任务；返回 nil 表示处理完成并 ACK。
type JobHandler func(ctx context.Context, taskID uint64) error

// Consumer 基于 Redis Stream Consumer Group 的固定大小 Worker 池。
type Consumer struct {
	rdb      *redis.Client
	consumer string
	workers  int
	handler  JobHandler
}

func NewConsumer(rdb *redis.Client, consumerName string, workers int, handler JobHandler) *Consumer {
	if workers <= 0 {
		workers = 1
	}
	return &Consumer{
		rdb:      rdb,
		consumer: consumerName,
		workers:  workers,
		handler:  handler,
	}
}

// Run 启动读取循环与 Worker 池，ctx 取消后停止接收新任务并等待在途任务完成。
func (c *Consumer) Run(ctx context.Context) error {
	if err := EnsureGroup(ctx, c.rdb); err != nil {
		return err
	}

	jobs := make(chan redis.XMessage, c.workers*2)
	workerDone := make(chan struct{})

	// 固定大小 Worker 池
	for i := 0; i < c.workers; i++ {
		go func(id int) {
			defer func() { workerDone <- struct{}{} }()
			for msg := range jobs {
				c.processMessage(msg)
			}
		}(i)
	}

	// 定期回收本消费者组中长时间未 ACK 的 Pending 消息（进程崩溃兜底）
	go c.autoClaimLoop(ctx)

	c.readLoop(ctx, jobs)

	close(jobs)
	for i := 0; i < c.workers; i++ {
		<-workerDone
	}
	return nil
}

func (c *Consumer) readLoop(ctx context.Context, jobs chan<- redis.XMessage) {
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		streams, err := c.rdb.XReadGroup(ctx, &redis.XReadGroupArgs{
			Group:    GroupName,
			Consumer: c.consumer,
			Streams:  []string{StreamKey, ">"},
			Count:    int64(c.workers),
			Block:    blockWait,
		}).Result()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) {
				return
			}
			if errors.Is(err, redis.Nil) {
				// Block 超时无新消息，继续下一轮读取
				continue
			}
			// Redis 短暂异常时退避重试，避免空转
			slog.Warn("读取 Stream 失败", "consumer", c.consumer, "error", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
			continue
		}

		for _, stream := range streams {
			for _, msg := range stream.Messages {
				select {
				case jobs <- msg:
				case <-ctx.Done():
					// 未投递的消息保留在 Pending，后续 autoClaim 或重启可回收
					return
				}
			}
		}
	}
}

func (c *Consumer) processMessage(msg redis.XMessage) {
	taskID, err := parseTaskID(msg)
	if err != nil {
		// 非法消息直接 ACK，避免阻塞队列
		_ = c.rdb.XAck(context.Background(), StreamKey, GroupName, msg.ID).Err()
		return
	}

	// 在途任务使用独立超时上下文，避免进程收到退出信号时被立即打断
	jobCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	if err := c.handler(jobCtx, taskID); err != nil {
		// Handler 内部负责把任务标记为 FAILED，这里记录后 ACK，避免毒消息反复消费
		slog.Warn("任务处理失败", "consumer", c.consumer, "task_id", taskID, "error", err)
	}
	_ = c.rdb.XAck(context.Background(), StreamKey, GroupName, msg.ID).Err()
}

// autoClaimLoop 定期把空闲超过 claimIdle 的 Pending 消息认领回当前消费者。
func (c *Consumer) autoClaimLoop(ctx context.Context) {
	ticker := time.NewTicker(claimIdle)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.autoClaim(ctx)
		}
	}
}

func (c *Consumer) autoClaim(ctx context.Context) {
	start := "0-0"
	for {
		msgs, next, err := c.rdb.XAutoClaim(ctx, &redis.XAutoClaimArgs{
			Stream:   StreamKey,
			Group:    GroupName,
			Consumer: c.consumer,
			MinIdle:  claimIdle,
			Start:    start,
			Count:    10,
		}).Result()
		if err != nil {
			return
		}
		for _, msg := range msgs {
			taskID, err := parseTaskID(msg)
			if err != nil {
				_ = c.rdb.XAck(context.Background(), StreamKey, GroupName, msg.ID).Err()
				continue
			}
			jobCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			_ = c.handler(jobCtx, taskID)
			cancel()
			_ = c.rdb.XAck(context.Background(), StreamKey, GroupName, msg.ID).Err()
		}
		if next == "0-0" || next == "" {
			return
		}
		start = next
	}
}

func parseTaskID(msg redis.XMessage) (uint64, error) {
	v, ok := msg.Values["task_id"]
	if !ok {
		return 0, fmt.Errorf("消息缺少 task_id")
	}
	s, ok := v.(string)
	if !ok {
		s = fmt.Sprint(v)
	}
	return strconv.ParseUint(s, 10, 64)
}
