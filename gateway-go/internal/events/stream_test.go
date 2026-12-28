package events

import (
	"context"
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

func TestStreamPublishHistoryWaitAndTTL(t *testing.T) {
	rdb := openTestRedis(t)
	defer rdb.Close()
	ctx := context.Background()
	taskID := uint64(time.Now().UnixNano())
	defer rdb.Del(ctx, key(taskID))

	s := NewStream(rdb, 30*time.Second)
	id1, err := s.Publish(ctx, taskID, "thinking", map[string]any{"stage": "preprocess"})
	if err != nil {
		t.Fatalf("Publish 失败: %v", err)
	}
	id2, err := s.Publish(ctx, taskID, "tool_call", `{"tool_name":"read_file_range"}`)
	if err != nil {
		t.Fatalf("Publish 失败: %v", err)
	}
	if id1 == "" || id2 <= id1 {
		t.Fatalf("Event ID 应递增: id1=%s id2=%s", id1, id2)
	}
	ttl, err := rdb.TTL(ctx, key(taskID)).Result()
	if err != nil || ttl <= 0 || ttl > 30*time.Second {
		t.Fatalf("Stream TTL 异常: ttl=%v err=%v", ttl, err)
	}

	all, err := s.History(ctx, taskID, "", 10)
	if err != nil || len(all) != 2 {
		t.Fatalf("History 全部失败: len=%d err=%v", len(all), err)
	}
	if all[0].Type != "thinking" || all[0].ID != id1 {
		t.Fatalf("事件 1 异常: %+v", all[0])
	}
	after, err := s.History(ctx, taskID, id1, 10)
	if err != nil || len(after) != 1 || after[0].ID != id2 {
		t.Fatalf("History after 失败: %+v err=%v", after, err)
	}

	// 实时等待：先启动 Wait，再异步发布
	waitCh := make(chan []Event, 1)
	go func() {
		evs, _ := s.Wait(ctx, taskID, id2, 2*time.Second)
		waitCh <- evs
	}()
	time.Sleep(100 * time.Millisecond)
	id3, err := s.Publish(ctx, taskID, "final_review", map[string]any{"lgtm": true})
	if err != nil {
		t.Fatalf("Publish 失败: %v", err)
	}
	select {
	case evs := <-waitCh:
		if len(evs) != 1 || evs[0].ID != id3 || evs[0].Type != "final_review" {
			t.Fatalf("Wait 返回异常: %+v", evs)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Wait 超时")
	}
}
