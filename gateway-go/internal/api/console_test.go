package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/bobkiki/pr-review-agent/gateway-go/internal/byok"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/config"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/events"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/model"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/preempt"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/ratelimit"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/service"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/store"
)

func setupConsoleTest(t *testing.T) (*gin.Engine, *gorm.DB, *byok.Store, string) {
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
	prefix := fmt.Sprintf("test-console-%d:", time.Now().UnixNano())
	limiter := ratelimit.New(rdb, ratelimit.Config{Prefix: prefix})
	svc := service.NewTaskService(db, rdb, preempt.NewRegistry(), limiter)
	stream := events.NewStream(rdb, 5*time.Minute)
	byokStore := byok.NewStore(time.Minute)

	webDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(webDir, "index.html"), []byte("<html><body>hello-web-console</body></html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		GitHubWebhookSecret: "test-secret",
		AdminToken:          "admin-secret-token",
		WebDir:              webDir,
	}
	router := NewRouter(cfg, svc, stream, byokStore, nil)
	return router, db, byokStore, prefix
}

func doJSON(t *testing.T, router *gin.Engine, method, path string, body any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func TestConsoleReadOnlyAndAuthTrigger(t *testing.T) {
	router, db, byokStore, _ := setupConsoleTest(t)
	run := time.Now().UnixNano()
	task := &model.ReviewTask{
		TaskNo:       fmt.Sprintf("console-task-%d", run),
		RepoFullName: "owner/console-demo",
		PRNumber:     7,
		HeadSHA:      "sha-console",
		EventType:    "opened",
		Status:       model.TaskCompleted,
		InputTokens:  1000,
		OutputTokens: 200,
		CostCNY:      0.123,
		Summary:      "发现 1 个问题",
	}
	if err := db.Create(task).Error; err != nil {
		t.Fatalf("创建任务失败: %v", err)
	}
	defer db.Unscoped().Delete(task)
	finding := &model.ReviewFinding{
		TaskID: task.ID, FilePath: "app/main.go", Line: 10, Side: "RIGHT",
		Severity: "HIGH", Category: "bug", Title: "空指针风险", Message: "未判空", Suggestion: "if err != nil { return }",
	}
	if err := db.Create(finding).Error; err != nil {
		t.Fatalf("创建缺陷失败: %v", err)
	}

	// 1. 游客只读接口无需鉴权
	w := doJSON(t, router, http.MethodGet, "/api/v1/tasks?limit=5", nil, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), task.TaskNo) {
		t.Fatalf("任务列表异常: code=%d body=%s", w.Code, w.Body.String())
	}
	w = doJSON(t, router, http.MethodGet, fmt.Sprintf("/api/v1/tasks/%d", task.ID), nil, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "空指针风险") || !strings.Contains(w.Body.String(), "app/main.go") {
		t.Fatalf("任务详情异常: code=%d body=%s", w.Code, w.Body.String())
	}
	w = doJSON(t, router, http.MethodGet, "/api/v1/stats", nil, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"total_tasks"`) {
		t.Fatalf("统计接口异常: code=%d body=%s", w.Code, w.Body.String())
	}
	w = doJSON(t, router, http.MethodGet, "/", nil, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "hello-web-console") {
		t.Fatalf("静态页异常: code=%d body=%s", w.Code, w.Body.String())
	}

	trigger := map[string]any{
		"repo_full_name": "owner/console-trigger",
		"pr_number":      9,
		"head_sha":       "sha-trigger-1",
	}

	// 2. 无凭证 -> 401
	w = doJSON(t, router, http.MethodPost, "/api/v1/review", trigger, nil)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("无凭证应 401，实际 %d: %s", w.Code, w.Body.String())
	}
	// 3. 错误管理员凭证 -> 401
	w = doJSON(t, router, http.MethodPost, "/api/v1/review", trigger, map[string]string{"X-Admin-Token": "wrong"})
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("错误管理员凭证应 401，实际 %d", w.Code)
	}
	// 4. 正确管理员凭证 -> 202
	w = doJSON(t, router, http.MethodPost, "/api/v1/review", trigger, map[string]string{"X-Admin-Token": "admin-secret-token"})
	if w.Code != http.StatusAccepted {
		t.Fatalf("管理员触发应 202，实际 %d: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["byok_used"] != false || resp["admin_used"] != true {
		t.Fatalf("响应异常: %v", resp)
	}
	taskID := uint64(resp["task_id"].(float64))
	var created model.ReviewTask
	if err := db.First(&created, taskID).Error; err != nil {
		t.Fatalf("未创建任务: %v", err)
	}
	defer db.Unscoped().Delete(&created)
	if created.EventType != "manual" || created.HeadSHA != "sha-trigger-1" {
		t.Fatalf("手动任务字段异常: %+v", created)
	}

	// 5. BYOK 触发：凭证仅在内存 store，响应与 DB 不落密钥
	byokKey := "sk-" + "byok-test-key-123"
	triggerBYOK := map[string]any{
		"repo_full_name": "owner/console-trigger",
		"pr_number":      10,
		"head_sha":       "sha-trigger-2",
		"byok_api_key":   byokKey,
		"byok_base_url":  "https://example.com/v1",
	}
	w = doJSON(t, router, http.MethodPost, "/api/v1/review", triggerBYOK, nil)
	if w.Code != http.StatusAccepted {
		t.Fatalf("BYOK 触发应 202，实际 %d: %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), byokKey) {
		t.Fatalf("响应不应回显 BYOK Key: %s", w.Body.String())
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	byokTaskID := uint64(resp["task_id"].(float64))
	var byokTask model.ReviewTask
	if err := db.First(&byokTask, byokTaskID).Error; err != nil {
		t.Fatalf("BYOK 任务未创建: %v", err)
	}
	defer db.Unscoped().Delete(&byokTask)
	if strings.Contains(fmt.Sprintf("%+v", byokTask), byokKey) {
		t.Fatal("BYOK Key 不应落库")
	}
	cred, ok := byokStore.Pop(byokTaskID)
	if !ok || cred.APIKey != byokKey || cred.BaseURL != "https://example.com/v1" {
		t.Fatalf("BYOK 凭证未按预期进入内存 store: %+v ok=%v", cred, ok)
	}
	if _, ok := byokStore.Pop(byokTaskID); ok {
		t.Fatal("BYOK 凭证应一次性取出")
	}

	// 6. 参数校验 -> 400
	w = doJSON(t, router, http.MethodPost, "/api/v1/review", map[string]any{"repo_full_name": "bad", "pr_number": 1, "head_sha": "x"}, map[string]string{"X-Admin-Token": "admin-secret-token"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("非法仓库格式应 400，实际 %d", w.Code)
	}
}

func TestManualTaskBYOKSkipsBudgetButNotRateLimit(t *testing.T) {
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
	rdb, err := store.OpenRedis("localhost:6379")
	if err != nil {
		t.Skipf("Redis 不可用: %v", err)
	}
	ctx := context.Background()
	prefix := fmt.Sprintf("test-manual-%d:", time.Now().UnixNano())
	limiter := ratelimit.New(rdb, ratelimit.Config{
		BucketCapacity: 100000, RefillPerSec: 100000, TaskTokenCost: 100,
		DailyBudgetCNY: 0.01, Prefix: prefix,
	})
	if st, err := limiter.AddCost(ctx, 1.0); err != nil || st.Allowed {
		t.Fatalf("应触发预算熔断: %+v err=%v", st, err)
	}
	svc := service.NewTaskService(db, rdb, preempt.NewRegistry(), limiter)
	run := time.Now().UnixNano()
	repo := fmt.Sprintf("owner/manual-%d", run)

	_, err = svc.CreateManualTask(ctx, service.ManualTaskParams{
		RepoFullName: repo, PRNumber: 1, HeadSHA: "sha1",
	})
	if err == nil || !strings.Contains(err.Error(), "当日预算已达上限") {
		t.Fatalf("非 BYOK 任务应被预算熔断拒绝，实际: %v", err)
	}

	task, err := svc.CreateManualTask(ctx, service.ManualTaskParams{
		RepoFullName: repo, PRNumber: 2, HeadSHA: "sha2", SkipBudget: true,
	})
	if err != nil {
		t.Fatalf("BYOK 任务应跳过预算检查: %v", err)
	}
	defer db.Unscoped().Delete(task)
}
