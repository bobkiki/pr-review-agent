package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/bobkiki/pr-review-agent/gateway-go/internal/model"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/queue"
)

// ErrInvalidInput 表示调用方参数不合法（映射为 HTTP 400）。
var ErrInvalidInput = errors.New("invalid input")

// TaskStats 控制台顶部统计信息。
type TaskStats struct {
	TotalTasks        int64   `json:"total_tasks"`
	Completed         int64   `json:"completed"`
	Failed            int64   `json:"failed"`
	Running           int64   `json:"running"`
	Pending           int64   `json:"pending"`
	Superseded        int64   `json:"superseded"`
	PendingApproval   int64   `json:"pending_approval"`
	TotalInputTokens  int64   `json:"total_input_tokens"`
	TotalOutputTokens int64   `json:"total_output_tokens"`
	TotalCostCNY      float64 `json:"total_cost_cny"`
	TodayInputTokens  int64   `json:"today_input_tokens"`
	TodayOutputTokens int64   `json:"today_output_tokens"`
	TodayCostCNY      float64 `json:"today_cost_cny"`
	DailyBudgetCNY    float64 `json:"daily_budget_cny"`
	BudgetSpentCNY    float64 `json:"budget_spent_cny"`
	BudgetAllowed     bool    `json:"budget_allowed"`
}

// ListTasks 按创建时间倒序返回任务列表。
func (s *TaskService) ListTasks(ctx context.Context, limit int) ([]model.ReviewTask, error) {
	if limit <= 0 {
		limit = 30
	}
	if limit > 100 {
		limit = 100
	}
	var tasks []model.ReviewTask
	if err := s.db.WithContext(ctx).Order("created_at DESC, id DESC").Limit(limit).Find(&tasks).Error; err != nil {
		return nil, err
	}
	return tasks, nil
}

// GetTaskDetail 返回任务及其缺陷列表。
func (s *TaskService) GetTaskDetail(ctx context.Context, idOrNo string) (*model.ReviewTask, error) {
	var task model.ReviewTask
	q := s.db.WithContext(ctx).Preload("Findings", func(db *gorm.DB) *gorm.DB {
		return db.Order("id ASC")
	})
	if id, err := parseUint(idOrNo); err == nil {
		q = q.Where("id = ?", id)
	} else {
		q = q.Where("task_no = ?", idOrNo)
	}
	if err := q.First(&task).Error; err != nil {
		return nil, err
	}
	return &task, nil
}

// GetStats 汇总任务与 Token/成本统计，并附带当日预算熔断状态。
func (s *TaskService) GetStats(ctx context.Context) (*TaskStats, error) {
	stats := &TaskStats{BudgetAllowed: true}

	type statusRow struct {
		Status string
		Count  int64
	}
	var rows []statusRow
	if err := s.db.WithContext(ctx).
		Model(&model.ReviewTask{}).
		Select("status, count(*) AS count").
		Group("status").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	for _, r := range rows {
		stats.TotalTasks += r.Count
		switch model.TaskStatus(r.Status) {
		case model.TaskCompleted:
			stats.Completed = r.Count
		case model.TaskFailed:
			stats.Failed = r.Count
		case model.TaskRunning:
			stats.Running = r.Count
		case model.TaskPending:
			stats.Pending = r.Count
		case model.TaskSuperseded:
			stats.Superseded = r.Count
		case model.TaskPendingApproval:
			stats.PendingApproval = r.Count
		}
	}

	var total struct {
		Input  int64
		Output int64
		Cost   float64
	}
	if err := s.db.WithContext(ctx).
		Model(&model.ReviewTask{}).
		Select("COALESCE(SUM(input_tokens),0) AS input, COALESCE(SUM(output_tokens),0) AS output, COALESCE(SUM(cost_cny),0) AS cost").
		Scan(&total).Error; err != nil {
		return nil, err
	}
	stats.TotalInputTokens = total.Input
	stats.TotalOutputTokens = total.Output
	stats.TotalCostCNY = total.Cost

	now := time.Now()
	startOfDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	var today struct {
		Input  int64
		Output int64
		Cost   float64
	}
	if err := s.db.WithContext(ctx).
		Model(&model.ReviewTask{}).
		Where("created_at >= ?", startOfDay).
		Select("COALESCE(SUM(input_tokens),0) AS input, COALESCE(SUM(output_tokens),0) AS output, COALESCE(SUM(cost_cny),0) AS cost").
		Scan(&today).Error; err != nil {
		return nil, err
	}
	stats.TodayInputTokens = today.Input
	stats.TodayOutputTokens = today.Output
	stats.TodayCostCNY = today.Cost

	if s.limiter != nil {
		stats.DailyBudgetCNY = s.limiter.DailyBudgetCNY()
		if st, err := s.limiter.CheckBudget(ctx); err == nil {
			stats.BudgetAllowed = st.Allowed
			stats.BudgetSpentCNY = st.SpentCNY
		} else {
			stats.BudgetSpentCNY = today.Cost
		}
	}
	return stats, nil
}

// ManualTaskParams Web 控制台手动触发审查的参数。
type ManualTaskParams struct {
	RepoFullName   string
	PRNumber       int
	HeadSHA        string
	BaseSHA        string
	Model          string
	EventType      string             // 默认 "manual"；游客 BYOK 为 "manual_byok"
	SkipBudget     bool               // BYOK 任务跳过服务端每日预算检查
	AllowSupersede bool               // 仅管理员触发允许抢占同 PR 活跃任务
	BeforeEnqueue  func(taskID uint64) // 在 DB 创建后、Redis 入队前同步执行（消除 BYOK 读写竞态）
	OnRollback     func(taskID uint64) // 入队失败时的内存状态清理回调
}

// CreateManualTask 创建手动审查任务并投递到队列。
func (s *TaskService) CreateManualTask(ctx context.Context, p ManualTaskParams) (*model.ReviewTask, error) {
	p.RepoFullName = strings.TrimSpace(p.RepoFullName)
	p.HeadSHA = strings.TrimSpace(p.HeadSHA)
	if p.RepoFullName == "" || strings.Count(p.RepoFullName, "/") != 1 {
		return nil, fmt.Errorf("%w: repo_full_name 格式应为 owner/repo", ErrInvalidInput)
	}
	if p.PRNumber <= 0 {
		return nil, fmt.Errorf("%w: pr_number 必须大于 0", ErrInvalidInput)
	}
	if p.HeadSHA == "" {
		return nil, fmt.Errorf("%w: head_sha 不能为空", ErrInvalidInput)
	}
	if err := s.checkLimitsWith(ctx, p.RepoFullName, "web", p.SkipBudget); err != nil {
		return nil, err
	}

	eventType := strings.TrimSpace(p.EventType)
	if eventType == "" {
		eventType = "manual"
	}

	task := &model.ReviewTask{
		TaskNo:       "task_" + uuid.NewString(),
		RepoFullName: p.RepoFullName,
		PRNumber:     p.PRNumber,
		HeadSHA:      p.HeadSHA,
		BaseSHA:      p.BaseSHA,
		EventType:    eventType,
		Status:       model.TaskPending,
		Model:        p.Model,
	}
	if err := s.db.WithContext(ctx).Create(task).Error; err != nil {
		return nil, fmt.Errorf("创建手动审查任务失败: %w", err)
	}
	if p.BeforeEnqueue != nil {
		p.BeforeEnqueue(task.ID)
	}
	if p.AllowSupersede {
		s.supersedeOldTasks(ctx, p.RepoFullName, p.PRNumber, p.HeadSHA)
	}
	if err := queue.Enqueue(ctx, s.rdb, task.ID); err != nil {
		if p.OnRollback != nil {
			p.OnRollback(task.ID)
		}
		_ = s.db.WithContext(ctx).Unscoped().Delete(task).Error
		return nil, fmt.Errorf("任务入队失败: %w", err)
	}
	return task, nil
}

func parseUint(s string) (uint64, error) {
	var id uint64
	if s == "" {
		return 0, errors.New("empty")
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, errors.New("not uint")
		}
		id = id*10 + uint64(r-'0')
	}
	return id, nil
}
