package api

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/bobkiki/pr-review-agent/gateway-go/internal/config"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/events"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/model"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/preempt"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/service"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/store"
)

func setupSSETest(t *testing.T) (*gin.Engine, *gorm.DB, *events.Stream) {
	t.Helper()
	dsn := "postgres://pr_review:pr_review@localhost:5432/pr_review?sslmode=disable"
	db, err := store.Open(dsn)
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
	rdb, err := store.OpenRedis("localhost:6379")
	if err != nil {
		t.Skipf("Redis 不可用: %v", err)
	}
	stream := events.NewStream(rdb, 5*time.Minute)
	svc := service.NewTaskService(db, rdb, preempt.NewRegistry(), nil)
	router := NewRouter(config.Config{GitHubWebhookSecret: "test"}, svc, stream, nil, nil)
	return router, db, stream
}

func TestSSEEventsReplayWithLastEventID(t *testing.T) {
	router, db, stream := setupSSETest(t)
	task := &model.ReviewTask{
		TaskNo:       fmt.Sprintf("sse-test-%d", time.Now().UnixNano()),
		RepoFullName: "testowner/sse",
		PRNumber:     1,
		HeadSHA:      "sha-sse",
		Status:       model.TaskCompleted,
	}
	if err := db.Create(task).Error; err != nil {
		t.Fatalf("创建任务失败: %v", err)
	}
	defer db.Unscoped().Delete(task)

	ctx := context.Background()
	id1, _ := stream.Publish(ctx, task.ID, "thinking", map[string]any{"content": "step1"})
	id2, _ := stream.Publish(ctx, task.ID, "thinking", map[string]any{"content": "step2"})
	id3, _ := stream.Publish(ctx, task.ID, "final_review", map[string]any{"lgtm": true})

	srv := httptest.NewServer(router)
	defer srv.Close()

	// 1. 初始连接：补发全部历史事件 + done
	resp, err := http.Get(fmt.Sprintf("%s/api/v1/tasks/%d/events", srv.URL, task.ID))
	if err != nil {
		t.Fatalf("GET SSE 失败: %v", err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type=%s", ct)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	body := string(bodyBytes)
	for _, want := range []string{"id: " + id1, "id: " + id2, "id: " + id3, "event: final_review", "event: done"} {
		if !strings.Contains(body, want) {
			t.Fatalf("响应缺少 %q:\n%s", want, body)
		}
	}
	if !strings.Contains(body, `"status":"COMPLETED"`) {
		t.Fatalf("done 事件缺少状态: %s", body)
	}

	// 2. 断线重连：携带 Last-Event-ID=id1，只补发 id2/id3
	req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/api/v1/tasks/%d/events", srv.URL, task.ID), nil)
	req.Header.Set("Last-Event-ID", id1)
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("重连失败: %v", err)
	}
	defer resp2.Body.Close()
	b2, _ := io.ReadAll(resp2.Body)
	body2 := string(b2)
	if strings.Contains(body2, "id: "+id1) {
		t.Fatalf("不应重发 Last-Event-ID 之前的事件:\n%s", body2)
	}
	if !strings.Contains(body2, "id: "+id2) || !strings.Contains(body2, "id: "+id3) {
		t.Fatalf("缺失后续事件:\n%s", body2)
	}
}

func TestSSELiveStreamUntilDone(t *testing.T) {
	router, db, stream := setupSSETest(t)
	task := &model.ReviewTask{
		TaskNo:       fmt.Sprintf("sse-live-%d", time.Now().UnixNano()),
		RepoFullName: "testowner/sse",
		PRNumber:     2,
		HeadSHA:      "sha-live",
		Status:       model.TaskRunning,
	}
	if err := db.Create(task).Error; err != nil {
		t.Fatalf("创建任务失败: %v", err)
	}
	defer db.Unscoped().Delete(task)

	srv := httptest.NewServer(router)
	defer srv.Close()

	resp, err := http.Get(fmt.Sprintf("%s/api/v1/tasks/%d/events", srv.URL, task.ID))
	if err != nil {
		t.Fatalf("GET SSE 失败: %v", err)
	}
	defer resp.Body.Close()

	// 异步：发布实时事件 -> 标记任务完成
	go func() {
		time.Sleep(200 * time.Millisecond)
		_, _ = stream.Publish(context.Background(), task.ID, "thinking", map[string]any{"content": "live-step"})
		time.Sleep(200 * time.Millisecond)
		db.Model(&model.ReviewTask{}).Where("id = ?", task.ID).Update("status", model.TaskCompleted)
	}()

	scanner := bufio.NewScanner(resp.Body)
	done := make(chan string, 1)
	go func() {
		var sb strings.Builder
		for scanner.Scan() {
			sb.WriteString(scanner.Text())
			sb.WriteString("\n")
		}
		done <- sb.String()
	}()

	select {
	case body := <-done:
		if !strings.Contains(body, "live-step") {
			t.Fatalf("未收到实时事件:\n%s", body)
		}
		if !strings.Contains(body, "event: done") {
			t.Fatalf("未收到 done 事件:\n%s", body)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("SSE 实时流未在预期时间内结束")
	}
}
