package api

import (
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/bobkiki/pr-review-agent/gateway-go/internal/github"
)

// RequestLogger 统一 HTTP 访问日志（不记录查询串与请求头，避免泄露敏感信息）。
func RequestLogger() gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		slog.Info("http_request",
			"method", c.Request.Method,
			"path", c.Request.URL.Path,
			"status", c.Writer.Status(),
			"latency_ms", time.Since(start).Milliseconds(),
			"client_ip", c.ClientIP(),
		)
	}
}

const maxWebhookBodyBytes = 5 << 20 // 5MB

// SignatureMiddleware 读取原始请求体并校验 GitHub HMAC-SHA256 签名。
func SignatureMiddleware(secret string) gin.HandlerFunc {
	return func(c *gin.Context) {
		body, err := io.ReadAll(io.LimitReader(c.Request.Body, maxWebhookBodyBytes+1))
		if err != nil {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "读取请求体失败"})
			return
		}
		if len(body) > maxWebhookBodyBytes {
			c.AbortWithStatusJSON(http.StatusRequestEntityTooLarge, gin.H{"error": "请求体过大"})
			return
		}

		sig := c.GetHeader("X-Hub-Signature-256")
		if !github.VerifySignature(secret, body, sig) {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid signature"})
			return
		}

		c.Set("rawBody", body)
		c.Next()
	}
}
