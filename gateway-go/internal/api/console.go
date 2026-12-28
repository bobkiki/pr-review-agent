package api

import (
	"crypto/subtle"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/bobkiki/pr-review-agent/gateway-go/internal/byok"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/github"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/model"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/service"
)

// ConsoleHandler 提供 Web 观测台所需的只读查询与手动触发接口。
type ConsoleHandler struct {
	svc        *service.TaskService
	byok       *byok.Store
	gh         *github.Client
	adminToken string
}

func NewConsoleHandler(svc *service.TaskService, byokStore *byok.Store, gh *github.Client, adminToken string) *ConsoleHandler {
	return &ConsoleHandler{svc: svc, byok: byokStore, gh: gh, adminToken: adminToken}
}

type findingDTO struct {
	ID           uint64  `json:"id"`
	FilePath     string  `json:"file_path"`
	Line         int     `json:"line"`
	Side         string  `json:"side"`
	Severity     string  `json:"severity"`
	Category     string  `json:"category"`
	Title        string  `json:"title"`
	Message      string  `json:"message"`
	Suggestion   string  `json:"suggestion"`
	Confidence   float64 `json:"confidence"`
	PostedInline bool    `json:"posted_inline"`
}

type taskDTO struct {
	ID           uint64       `json:"id"`
	TaskNo       string       `json:"task_no"`
	RepoFullName string       `json:"repo_full_name"`
	PRNumber     int          `json:"pr_number"`
	HeadSHA      string       `json:"head_sha"`
	EventType    string       `json:"event_type"`
	Status       string       `json:"status"`
	Model        string       `json:"model"`
	DurationMS   int64        `json:"duration_ms"`
	InputTokens  int64        `json:"input_tokens"`
	OutputTokens int64        `json:"output_tokens"`
	CostCNY      float64      `json:"cost_cny"`
	Summary      string       `json:"summary"`
	LGTM         bool         `json:"lgtm"`
	ErrorMessage string       `json:"error_message"`
	CreatedAt    time.Time    `json:"created_at"`
	StartedAt    *time.Time   `json:"started_at,omitempty"`
	FinishedAt   *time.Time   `json:"finished_at,omitempty"`
	Findings     []findingDTO `json:"findings,omitempty"`
}

func toTaskDTO(t *model.ReviewTask, withFindings bool) taskDTO {
	dto := taskDTO{
		ID: t.ID, TaskNo: t.TaskNo, RepoFullName: t.RepoFullName, PRNumber: t.PRNumber,
		HeadSHA: t.HeadSHA, EventType: t.EventType, Status: string(t.Status), Model: t.Model,
		DurationMS: t.DurationMS, InputTokens: t.InputTokens, OutputTokens: t.OutputTokens,
		CostCNY: t.CostCNY, Summary: t.Summary, LGTM: t.LGTM, ErrorMessage: t.ErrorMessage,
		CreatedAt: t.CreatedAt, StartedAt: t.StartedAt, FinishedAt: t.FinishedAt,
	}
	if withFindings {
		dto.Findings = make([]findingDTO, 0, len(t.Findings))
		for _, f := range t.Findings {
			dto.Findings = append(dto.Findings, findingDTO{
				ID: f.ID, FilePath: f.FilePath, Line: f.Line, Side: f.Side,
				Severity: f.Severity, Category: f.Category, Title: f.Title,
				Message: f.Message, Suggestion: f.Suggestion, Confidence: f.Confidence,
				PostedInline: f.PostedInline,
			})
		}
	}
	return dto
}

func (h *ConsoleHandler) ListTasks(c *gin.Context) {
	limit, _ := strconv.Atoi(c.Query("limit"))
	tasks, err := h.svc.ListTasks(c.Request.Context(), limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	items := make([]taskDTO, 0, len(tasks))
	for i := range tasks {
		items = append(items, toTaskDTO(&tasks[i], false))
	}
	c.JSON(http.StatusOK, gin.H{"tasks": items})
}

func (h *ConsoleHandler) GetTask(c *gin.Context) {
	task, err := h.svc.GetTaskDetail(c.Request.Context(), c.Param("id"))
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "task not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"task": toTaskDTO(task, true)})
}

func (h *ConsoleHandler) Stats(c *gin.Context) {
	stats, err := h.svc.GetStats(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, stats)
}

type triggerReviewRequest struct {
	RepoFullName string `json:"repo_full_name"`
	PRNumber     int    `json:"pr_number"`
	HeadSHA      string `json:"head_sha"`
	BaseSHA      string `json:"base_sha"`
	Model        string `json:"model"`
	AdminToken   string `json:"admin_token"`
	BYOKAPIKey   string `json:"byok_api_key"`
	BYOKBaseURL  string `json:"byok_base_url"`
}

// TriggerReview 手动触发新审查任务：需要管理员凭证或前端临时 BYOK。
// BYOK 凭证只保存在进程内存中，Worker 取出即删除，绝不写入数据库/Redis/日志。
func (h *ConsoleHandler) TriggerReview(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10)
	var req triggerReviewRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求体格式错误: " + err.Error()})
		return
	}

	headerToken := c.GetHeader("X-Admin-Token")
	adminOK := h.constantTimeMatch(headerToken) || h.constantTimeMatch(req.AdminToken)
	byokKey := strings.TrimSpace(req.BYOKAPIKey)
	if !adminOK && byokKey == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "游客仅可只读查看；触发新任务需要管理员凭证或 BYOK API Key"})
		return
	}
	byokBase := strings.TrimSpace(req.BYOKBaseURL)
	if byokKey != "" {
		if h.byok == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "BYOK 通道未初始化"})
			return
		}
		if err := byok.ValidateBaseURL(byokBase); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	}

	headSHA := strings.TrimSpace(req.HeadSHA)
	if headSHA == "" {
		if h.gh == nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "未配置 GitHub Token，无法自动获取 PR head SHA，请填写 head_sha"})
			return
		}
		sha, err := h.gh.GetPRHeadSHA(c.Request.Context(), strings.TrimSpace(req.RepoFullName), req.PRNumber)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "获取 PR head SHA 失败: " + err.Error()})
			return
		}
		headSHA = sha
	}

	eventType := "manual"
	if !adminOK && byokKey != "" {
		eventType = "manual_byok"
	}
	params := service.ManualTaskParams{
		RepoFullName:   req.RepoFullName,
		PRNumber:       req.PRNumber,
		HeadSHA:        headSHA,
		BaseSHA:        strings.TrimSpace(req.BaseSHA),
		Model:          strings.TrimSpace(req.Model),
		EventType:      eventType,
		SkipBudget:     byokKey != "",
		AllowSupersede: adminOK,
	}
	if byokKey != "" {
		cred := byok.Credential{APIKey: byokKey, BaseURL: byokBase}
		params.BeforeEnqueue = func(taskID uint64) {
			h.byok.Put(taskID, cred)
		}
		params.OnRollback = func(taskID uint64) {
			h.byok.Delete(taskID)
		}
	}

	task, err := h.svc.CreateManualTask(c.Request.Context(), params)
	if err != nil {
		switch {
		case errors.Is(err, service.ErrInvalidInput):
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		default:
			writeLimitError(c, err)
		}
		return
	}

	c.JSON(http.StatusAccepted, gin.H{
		"task_id":    task.ID,
		"task_no":    task.TaskNo,
		"status":     task.Status,
		"byok_used":  byokKey != "",
		"admin_used": adminOK && byokKey == "",
	})
}

func (h *ConsoleHandler) constantTimeMatch(candidate string) bool {
	if h.adminToken == "" || candidate == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(h.adminToken)) == 1
}
