package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"

	"github.com/bobkiki/pr-review-agent/gateway-go/internal/github"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/model"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/preempt"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/queue"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/ratelimit"
)

const deliveryKeyPrefix = "webhook:delivery:"
const deliveryTTL = 24 * time.Hour

// TaskService 负责审查任务的持久化、Webhook 幂等与审批放行。
type TaskService struct {
	db       *gorm.DB
	rdb      *redis.Client
	registry *preempt.Registry
	limiter  *ratelimit.Limiter
}

func NewTaskService(db *gorm.DB, rdb *redis.Client, registry *preempt.Registry, limiter *ratelimit.Limiter) *TaskService {
	return &TaskService{db: db, rdb: rdb, registry: registry, limiter: limiter}
}

// checkLimits 检查全局预算与按仓库/用户的令牌桶限流。
func (s *TaskService) checkLimits(ctx context.Context, repoFullName, userLogin string) error {
	return s.checkLimitsWith(ctx, repoFullName, userLogin, false)
}

// checkLimitsWith 支持 BYOK 任务跳过服务端预算检查（仍保留令牌桶限流）。
func (s *TaskService) checkLimitsWith(ctx context.Context, repoFullName, userLogin string, skipBudget bool) error {
	if s.limiter == nil {
		return nil
	}
	if !skipBudget {
		if st, err := s.limiter.CheckBudget(ctx); err != nil {
			slog.Warn("检查每日预算失败", "error", err)
		} else if !st.Allowed {
			return fmt.Errorf("%w: 当日预算已达上限（%.4f/%.2f 元）", ratelimit.ErrBudgetExceeded, st.SpentCNY, st.CapCNY)
		}
	}
	cost := s.limiter.TaskTokenCost()
	if st, err := s.limiter.Allow(ctx, "repo", repoFullName, cost); err != nil {
		slog.Warn("仓库限流检查失败", "error", err)
	} else if !st.Allowed {
		return fmt.Errorf("%w: 仓库 %s 触发限流，请 %.1fs 后重试", ratelimit.ErrRateLimited, repoFullName, st.RetryAfter.Seconds())
	}
	if userLogin != "" {
		if st, err := s.limiter.Allow(ctx, "user", userLogin, cost); err != nil {
			slog.Warn("用户限流检查失败", "error", err)
		} else if !st.Allowed {
			return fmt.Errorf("%w: 用户 %s 触发限流，请 %.1fs 后重试", ratelimit.ErrRateLimited, userLogin, st.RetryAfter.Seconds())
		}
	}
	return nil
}

// HandlePullRequest 将目标 PR 事件落库为审查任务。
// 返回值 duplicate=true 表示该 Delivery 已处理过。
func (s *TaskService) HandlePullRequest(ctx context.Context, deliveryID string, p *github.PullRequestPayload) (*model.ReviewTask, bool, error) {
	ok, err := s.rdb.SetNX(ctx, deliveryKeyPrefix+deliveryID, "1", deliveryTTL).Result()
	if err != nil {
		return nil, false, fmt.Errorf("写入幂等键失败: %w", err)
	}
	if !ok {
		return nil, true, nil
	}

	if err := s.checkLimits(ctx, p.Repository.FullName, p.Sender.Login); err != nil {
		_ = s.rdb.Del(ctx, deliveryKeyPrefix+deliveryID).Err()
		return nil, false, err
	}

	status := model.TaskPending
	if p.IsExternalForkPR() {
		status = model.TaskPendingApproval
	}

	task := &model.ReviewTask{
		TaskNo:       "task_" + uuid.NewString(),
		RepoFullName: p.Repository.FullName,
		PRNumber:     p.PullRequest.Number,
		HeadSHA:      p.PullRequest.Head.SHA,
		BaseSHA:      p.PullRequest.Base.SHA,
		EventType:    p.Action,
		DeliveryID:   &deliveryID,
		Status:       status,
	}

	if err := s.db.WithContext(ctx).Create(task).Error; err != nil {
		// Redis 幂等键存在但 DB 无记录（如 Redis 被清空后重放）：若已存在同 Delivery 任务则视为重复
		var existing model.ReviewTask
		if findErr := s.db.WithContext(ctx).Where("delivery_id = ?", deliveryID).First(&existing).Error; findErr == nil {
			return &existing, true, nil
		}
		_ = s.rdb.Del(ctx, deliveryKeyPrefix+deliveryID).Err()
		return nil, false, fmt.Errorf("创建审查任务失败: %w", err)
	}

	// 同 PR 新 Commit 到达：立即抢占并取消旧任务
	s.supersedeOldTasks(ctx, p.Repository.FullName, p.PullRequest.Number, p.PullRequest.Head.SHA)

	// 仅 PENDING 任务入队；PENDING_APPROVAL 需等待 /review 审批放行
	if status == model.TaskPending {
		if err := queue.Enqueue(ctx, s.rdb, task.ID); err != nil {
			_ = s.db.WithContext(ctx).Unscoped().Delete(task).Error
			_ = s.rdb.Del(ctx, deliveryKeyPrefix+deliveryID).Err()
			return nil, false, err
		}
	}
	return task, false, nil
}

// supersedeOldTasks 将同一 PR 上旧 Commit 的非终态任务标记为 SUPERSEDED，并取消其执行。
func (s *TaskService) supersedeOldTasks(ctx context.Context, repoFullName string, prNumber int, newHeadSHA string) {
	var olds []model.ReviewTask
	err := s.db.WithContext(ctx).
		Where("repo_full_name = ? AND pr_number = ? AND head_sha <> ? AND status IN ?",
			repoFullName, prNumber, newHeadSHA,
			[]model.TaskStatus{model.TaskPending, model.TaskRunning, model.TaskPendingApproval}).
		Find(&olds).Error
	if err != nil {
		slog.Warn("查询旧任务失败", "error", err)
		return
	}
	if len(olds) == 0 {
		return
	}

	// 先把 DB 状态置为 SUPERSEDED，再取消执行；避免 worker 在取消后抢先写成 FAILED
	for _, old := range olds {
		res := s.db.WithContext(ctx).
			Model(&model.ReviewTask{}).
			Where("id = ? AND status IN ?", old.ID,
				[]model.TaskStatus{model.TaskPending, model.TaskRunning, model.TaskPendingApproval}).
			Updates(map[string]any{
				"status":        model.TaskSuperseded,
				"finished_at":   time.Now(),
				"error_message": "superseded by " + newHeadSHA,
			})
		if res.Error != nil {
			slog.Warn("标记旧任务为 SUPERSEDED 失败", "task_id", old.ID, "error", res.Error)
			continue
		}
		if res.RowsAffected > 0 {
			slog.Info("旧任务已标记为 SUPERSEDED", "task_id", old.ID)
		}
	}

	// 再取消进程内正在执行的旧任务（中断下游 gRPC 流）
	key := preempt.Key(repoFullName, prNumber)
	if s.registry != nil {
		if taskID, ok := s.registry.Cancel(key); ok {
			slog.Info("已取消同 PR 活跃任务", "repo", repoFullName, "pr", prNumber, "task_id", taskID, "new_head", newHeadSHA)
		}
	}
}

// GetTask 按数字 ID 或 task_no 查询任务。
func (s *TaskService) GetTask(ctx context.Context, idOrNo string) (*model.ReviewTask, error) {
	var task model.ReviewTask
	q := s.db.WithContext(ctx)
	if id, err := strconv.ParseUint(idOrNo, 10, 64); err == nil {
		q = q.Where("id = ?", id)
	} else {
		q = q.Where("task_no = ?", idOrNo)
	}
	if err := q.First(&task).Error; err != nil {
		return nil, err
	}
	return &task, nil
}

// ApprovePending 将指定 PR 的待审批任务放行为 PENDING 并重新入队。
func (s *TaskService) ApprovePending(ctx context.Context, repoFullName string, prNumber int) (int64, error) {
	if err := s.checkLimits(ctx, repoFullName, ""); err != nil {
		return 0, err
	}
	var tasks []model.ReviewTask
	if err := s.db.WithContext(ctx).
		Where("repo_full_name = ? AND pr_number = ? AND status = ?", repoFullName, prNumber, model.TaskPendingApproval).
		Find(&tasks).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, nil
		}
		return 0, fmt.Errorf("查询待审批任务失败: %w", err)
	}

	var approved int64
	for _, task := range tasks {
		res := s.db.WithContext(ctx).
			Model(&model.ReviewTask{}).
			Where("id = ? AND status = ?", task.ID, model.TaskPendingApproval).
			Update("status", model.TaskPending)
		if res.Error != nil {
			return approved, fmt.Errorf("审批任务失败: %w", res.Error)
		}
		if res.RowsAffected == 0 {
			continue
		}
		if err := queue.Enqueue(ctx, s.rdb, task.ID); err != nil {
			// 入队失败则回滚状态，保留审批后可重试的机会
			_ = s.db.WithContext(ctx).Model(&model.ReviewTask{}).
				Where("id = ?", task.ID).
				Update("status", model.TaskPendingApproval).Error
			return approved, err
		}
		approved++
	}
	return approved, nil
}
