package api

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/bobkiki/pr-review-agent/gateway-go/internal/config"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/events"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/service"
)

// NewRouter 注册网关 HTTP 路由。
func NewRouter(cfg config.Config, svc *service.TaskService, stream *events.Stream) *gin.Engine {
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
	}

	return r
}
