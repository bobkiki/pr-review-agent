package api

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/bobkiki/pr-review-agent/gateway-go/internal/github"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/ratelimit"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/service"
)

type WebhookHandler struct {
	svc *service.TaskService
}

func NewWebhookHandler(svc *service.TaskService) *WebhookHandler {
	return &WebhookHandler{svc: svc}
}

// Handle 处理 GitHub Webhook：验签已在中间件完成。
func (h *WebhookHandler) Handle(c *gin.Context) {
	body, _ := c.Get("rawBody")
	raw, ok := body.([]byte)
	if !ok {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "missing raw body"})
		return
	}

	event := c.GetHeader("X-GitHub-Event")
	delivery := c.GetHeader("X-GitHub-Delivery")
	if delivery == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "missing X-GitHub-Delivery"})
		return
	}

	switch event {
	case "ping":
		c.JSON(http.StatusOK, gin.H{"status": "pong"})

	case "pull_request":
		h.handlePullRequest(c, raw, delivery)

	case "issue_comment":
		h.handleIssueComment(c, raw)

	default:
		c.JSON(http.StatusOK, gin.H{"status": "ignored", "reason": "unsupported event"})
	}
}

func (h *WebhookHandler) handlePullRequest(c *gin.Context, raw []byte, delivery string) {
	p, err := github.ParsePullRequestPayload(raw)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if !github.IsTargetPRAction(p.Action) {
		c.JSON(http.StatusOK, gin.H{"status": "ignored", "reason": "unsupported action: " + p.Action})
		return
	}

	task, duplicate, err := h.svc.HandlePullRequest(c.Request.Context(), delivery, p)
	if err != nil {
		writeLimitError(c, err)
		return
	}
	if duplicate {
		c.JSON(http.StatusOK, gin.H{"status": "duplicate"})
		return
	}

	c.JSON(http.StatusAccepted, gin.H{
		"status":  task.Status,
		"task_no": task.TaskNo,
	})
}

func (h *WebhookHandler) handleIssueComment(c *gin.Context, raw []byte) {
	p, err := github.ParseIssueCommentPayload(raw)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if p.Action != "created" {
		c.JSON(http.StatusOK, gin.H{"status": "ignored", "reason": "unsupported action"})
		return
	}
	if p.Issue.PullRequest == nil {
		c.JSON(http.StatusOK, gin.H{"status": "ignored", "reason": "not a pull request comment"})
		return
	}
	if !github.IsApprovalCommand(p.Comment.Body) {
		c.JSON(http.StatusOK, gin.H{"status": "ignored", "reason": "not an approval command"})
		return
	}
	if !github.CanApprove(p.Comment.AuthorAssociation) {
		c.JSON(http.StatusForbidden, gin.H{"error": "insufficient permission to approve"})
		return
	}

	approved, err := h.svc.ApprovePending(c.Request.Context(), p.Repository.FullName, p.Issue.Number)
	if err != nil {
		writeLimitError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "approved", "approved": approved})
}

func writeLimitError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, ratelimit.ErrRateLimited):
		c.Header("Retry-After", "5")
		c.JSON(http.StatusTooManyRequests, gin.H{"error": err.Error()})
	case errors.Is(err, ratelimit.ErrBudgetExceeded):
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
	default:
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
	}
}
