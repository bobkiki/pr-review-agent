package events

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	streamKeyPrefix = "task:events:"
	defaultBlock    = time.Second
	maxHistoryPage  = 200
)

// Event 是一条可写入 SSE 的推理事件。
type Event struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Data string `json:"data"`
}

// Stream 基于 Redis Stream 存储每个任务的推理事件，支持回放与实时订阅。
type Stream struct {
	rdb *redis.Client
	ttl time.Duration
}

func NewStream(rdb *redis.Client, ttl time.Duration) *Stream {
	if ttl <= 0 {
		ttl = 2 * time.Hour
	}
	return &Stream{rdb: rdb, ttl: ttl}
}

func key(taskID uint64) string {
	return streamKeyPrefix + strconv.FormatUint(taskID, 10)
}

// Publish 追加一条事件并刷新 Stream 的 TTL，返回递增的 Stream Event ID。
func (s *Stream) Publish(ctx context.Context, taskID uint64, eventType string, payload any) (string, error) {
	var data string
	switch v := payload.(type) {
	case string:
		data = v
	case []byte:
		data = string(v)
	default:
		b, err := json.Marshal(payload)
		if err != nil {
			return "", fmt.Errorf("序列化事件失败: %w", err)
		}
		data = string(b)
	}

	k := key(taskID)
	pipe := s.rdb.Pipeline()
	add := pipe.XAdd(ctx, &redis.XAddArgs{
		Stream: k,
		MaxLen: 5000,
		Approx: true,
		Values: map[string]any{"type": eventType, "data": data},
	})
	pipe.Expire(ctx, k, s.ttl)
	if _, err := pipe.Exec(ctx); err != nil {
		return "", fmt.Errorf("写入事件 Stream 失败: %w", err)
	}
	return add.Val(), nil
}

func parseMessages(msgs []redis.XMessage) []Event {
	out := make([]Event, 0, len(msgs))
	for _, m := range msgs {
		typ, _ := m.Values["type"].(string)
		data, _ := m.Values["data"].(string)
		out = append(out, Event{ID: m.ID, Type: typ, Data: data})
	}
	return out
}

// History 返回 afterID 之后的历史事件（afterID 为空表示从头开始）。
func (s *Stream) History(ctx context.Context, taskID uint64, afterID string, limit int) ([]Event, error) {
	if limit <= 0 || limit > maxHistoryPage {
		limit = maxHistoryPage
	}
	k := key(taskID)
	var msgs []redis.XMessage
	var err error
	if afterID == "" {
		msgs, err = s.rdb.XRangeN(ctx, k, "-", "+", int64(limit)).Result()
	} else {
		msgs, err = s.rdb.XRangeN(ctx, k, "("+afterID, "+", int64(limit)).Result()
	}
	if err != nil && err != redis.Nil {
		return nil, err
	}
	return parseMessages(msgs), nil
}

// Wait 阻塞等待 afterID 之后的新事件（最多 block 时长）；超时返回空切片。
func (s *Stream) Wait(ctx context.Context, taskID uint64, afterID string, block time.Duration) ([]Event, error) {
	if block <= 0 {
		block = defaultBlock
	}
	if afterID == "" {
		afterID = "0-0"
	}
	res, err := s.rdb.XRead(ctx, &redis.XReadArgs{
		Streams: []string{key(taskID), afterID},
		Count:   maxHistoryPage,
		Block:   block,
	}).Result()
	if err != nil {
		if err == redis.Nil || ctx.Err() != nil {
			return nil, nil
		}
		return nil, err
	}
	var out []Event
	for _, st := range res {
		out = append(out, parseMessages(st.Messages)...)
	}
	return out, nil
}
