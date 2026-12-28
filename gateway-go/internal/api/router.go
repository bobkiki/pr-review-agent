package api

import (
	"log/slog"
	"net/http"
	"os"
	"path/filepath"

	"github.com/gin-gonic/gin"

	"github.com/bobkiki/pr-review-agent/gateway-go/internal/byok"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/config"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/events"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/github"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/service"
)

// NewRouter 注册网关 HTTP 路由。
func NewRouter(cfg config.Config, svc *service.TaskService, stream *events.Stream, byokStore *byok.Store, gh *github.Client) *gin.Engine {
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(gin.Recovery(), RequestLogger())

	r.GET("/healthz", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})

	api := r.Group("/api/v1")
	{
		webhook := NewWebhookHandler(svc)
		api.POST("/webhooks/github", SignatureMiddleware(cfg.GitHubWebhookSecret), webhook.Handle)

		sse := NewSSEHandler(svc, stream)
		api.GET("/tasks/:id/events", sse.Events)

		console := NewConsoleHandler(svc, byokStore, gh, cfg.AdminToken)
		api.GET("/tasks", console.ListTasks)
		api.GET("/tasks/:id", console.GetTask)
		api.GET("/stats", console.Stats)
		api.POST("/review", console.TriggerReview)
	}

	if webDir := resolveWebDir(cfg.WebDir); webDir != "" {
		r.StaticFile("/", filepath.Join(webDir, "index.html"))
		r.Static("/static", webDir)
	} else {
		slog.Warn("未找到 Web 控制台静态文件，仅提供 API", "web_dir", cfg.WebDir)
	}

	return r
}

// resolveWebDir 按配置与常见运行目录查找包含 index.html 的 Web 目录。
func resolveWebDir(dir string) string {
	candidates := make([]string, 0, 4)
	if dir != "" {
		candidates = append(candidates, dir)
	}
	candidates = append(candidates, "web", "../web", "../../web")
	for _, cand := range candidates {
		abs, err := filepath.Abs(cand)
		if err != nil {
			continue
		}
		if st, err := os.Stat(filepath.Join(abs, "index.html")); err == nil && !st.IsDir() {
			return abs
		}
	}
	return ""
}
