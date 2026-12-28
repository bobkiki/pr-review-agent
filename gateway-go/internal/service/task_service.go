package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"

	"github.com/bobkiki/pr-review-agent/gateway-go/internal/github"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/model"
)

const deliveryKeyPrefix = "webhook:delivery:"
const deliveryTTL = 24 * time.Hour

// TaskService 负责审查任务的持久化、Webhook 幂等与审批放行。
type TaskService struct {
	db  *gorm.DB
	rdb *redis.Client
}

func NewTaskService(db *gorm.DB, rdb *redis.Client) *TaskService {
	return &TaskService{db: db, rdb: rdb}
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
	return task, false, nil
}

// ApprovePending 将指定 PR 的待审批任务放行为 PENDING。
func (s *TaskService) ApprovePending(ctx context.Context, repoFullName string, prNumber int) (int64, error) {
	res := s.db.WithContext(ctx).
		Model(&model.ReviewTask{}).
		Where("repo_full_name = ? AND pr_number = ? AND status = ?", repoFullName, prNumber, model.TaskPendingApproval).
		Update("status", model.TaskPending)
	if res.Error != nil {
		if errors.Is(res.Error, gorm.ErrRecordNotFound) {
			return 0, nil
		}
		return 0, fmt.Errorf("审批任务失败: %w", res.Error)
	}
	return res.RowsAffected, nil
}
