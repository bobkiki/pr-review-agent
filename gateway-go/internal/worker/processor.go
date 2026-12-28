package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"

	reviewerv1 "github.com/bobkiki/pr-review-agent/gateway-go/gen/reviewer/v1"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/lease"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/model"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/preempt"
)

// Processor 负责执行单个审查任务：调用 Python Agent 的 gRPC 流并回写任务状态。
type Processor struct {
	db       *gorm.DB
	agent    reviewerv1.ReviewerClient
	rdb      *redis.Client
	registry *preempt.Registry
	owner    string
}

func NewProcessor(db *gorm.DB, agent reviewerv1.ReviewerClient, rdb *redis.Client, registry *preempt.Registry, owner string) *Processor {
	return &Processor{db: db, agent: agent, rdb: rdb, registry: registry, owner: owner}
}

// Process 处理指定任务；状态流转 PENDING -> RUNNING -> COMPLETED/FAILED/SUPERSEDED。
func (p *Processor) Process(ctx context.Context, taskID uint64) error {
	var task model.ReviewTask
	if err := p.db.WithContext(ctx).First(&task, taskID).Error; err != nil {
		return fmt.Errorf("加载任务失败: %w", err)
	}
	// 只处理仍处于 PENDING 的任务（已取消/已完成的直接跳过）
	if task.Status != model.TaskPending {
		slog.Info("跳过任务，状态已变更", "task_id", task.ID, "status", task.Status)
		return nil
	}

	execCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	key := preempt.Key(task.RepoFullName, task.PRNumber)
	taskLease := lease.Start(p.rdb, task.ID, p.owner, lease.ActivePRKey(task.RepoFullName, task.PRNumber))
	defer taskLease.Release()

	startedAt := time.Now()
	res := p.db.WithContext(ctx).
		Model(&model.ReviewTask{}).
		Where("id = ? AND status = ?", task.ID, model.TaskPending).
		Updates(map[string]any{
			"status":     model.TaskRunning,
			"started_at": startedAt,
		})
	if res.Error != nil {
		return fmt.Errorf("更新任务为 RUNNING 失败: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		// 抢在启动前被抢占或状态已变更
		slog.Info("任务启动前状态已变更，跳过", "task_id", task.ID)
		return nil
	}

	p.registry.Register(key, task.ID, cancel)
	defer p.registry.Unregister(key, task.ID)

	findings, usage, err := p.runAgent(execCtx, &task)
	finishedAt := time.Now()
	durationMS := finishedAt.Sub(startedAt).Milliseconds()

	if err != nil {
		// 若任务已被新 Commit 抢占，不覆盖 SUPERSEDED 状态
		if p.isSuperseded(ctx, task.ID) {
			slog.Info("任务已被抢占取消，停止执行", "task_no", task.TaskNo)
			return nil
		}
		upd := p.db.WithContext(ctx).
			Model(&model.ReviewTask{}).
			Where("id = ? AND status = ?", task.ID, model.TaskRunning).
			Updates(map[string]any{
				"status":        model.TaskFailed,
				"error_message": err.Error(),
				"finished_at":   finishedAt,
				"duration_ms":   durationMS,
			})
		if upd.Error != nil {
			return fmt.Errorf("更新任务为 FAILED 失败: %w", upd.Error)
		}
		return err
	}

	// 写回前再次确认仍处于 RUNNING，避免已抢占任务写入过期结果
	if p.isSuperseded(ctx, task.ID) {
		slog.Info("任务已被抢占取消，丢弃审查结果", "task_no", task.TaskNo)
		return nil
	}

	updates := map[string]any{
		"status":      model.TaskCompleted,
		"finished_at": finishedAt,
		"duration_ms": durationMS,
	}
	if usage != nil {
		updates["input_tokens"] = usage.GetInputTokens()
		updates["output_tokens"] = usage.GetOutputTokens()
		updates["cost_cny"] = usage.GetCostCny()
	}

	err = p.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if len(findings) > 0 {
			if err := tx.Create(&findings).Error; err != nil {
				return fmt.Errorf("保存缺陷记录失败: %w", err)
			}
		}
		r := tx.Model(&model.ReviewTask{}).
			Where("id = ? AND status = ?", task.ID, model.TaskRunning).
			Updates(updates)
		if r.Error != nil {
			return fmt.Errorf("更新任务为 COMPLETED 失败: %w", r.Error)
		}
		if r.RowsAffected == 0 {
			return errSuperseded
		}
		return nil
	})
	if errors.Is(err, errSuperseded) {
		slog.Info("写回时发现任务已被抢占，丢弃结果", "task_no", task.TaskNo)
		return nil
	}
	return err
}

var errSuperseded = errors.New("task superseded")

func (p *Processor) isSuperseded(ctx context.Context, taskID uint64) bool {
	var cur model.ReviewTask
	if err := p.db.WithContext(ctx).Select("status").First(&cur, taskID).Error; err != nil {
		return false
	}
	return cur.Status == model.TaskSuperseded
}

func (p *Processor) runAgent(ctx context.Context, task *model.ReviewTask) ([]model.ReviewFinding, *reviewerv1.TokenUsage, error) {
	if p.agent == nil {
		return nil, nil, errors.New("Agent gRPC 客户端未初始化")
	}

	stream, err := p.agent.StartReview(ctx, &reviewerv1.StartReviewRequest{
		RepoFullName:  task.RepoFullName,
		PrNumber:      int32(task.PRNumber),
		HeadSha:       task.HeadSHA,
		BaseSha:       task.BaseSHA,
		DiffPath:      task.DiffPath,
		WorkspacePath: task.WorkspacePath,
		Model:         task.Model,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("调用 Agent 失败: %w", err)
	}

	var findings []model.ReviewFinding
	var usage *reviewerv1.TokenUsage

	for {
		ev, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, fmt.Errorf("接收 Agent 事件流失败: %w", err)
		}

		switch payload := ev.GetPayload().(type) {
		case *reviewerv1.ReviewEvent_Thinking:
			slog.Info("thinking", "task_no", task.TaskNo, "stage", payload.Thinking.GetStage(), "content", payload.Thinking.GetContent())
		case *reviewerv1.ReviewEvent_ToolCall:
			slog.Info("tool_call", "task_no", task.TaskNo, "tool", payload.ToolCall.GetToolName())
		case *reviewerv1.ReviewEvent_FinalReview:
			for _, f := range payload.FinalReview.GetFindings() {
				findings = append(findings, model.ReviewFinding{
					TaskID:     task.ID,
					FilePath:   f.GetFilePath(),
					Line:       int(f.GetLine()),
					Side:       defaultString(f.GetSide(), "RIGHT"),
					Severity:   severityString(f.GetSeverity()),
					Category:   f.GetCategory(),
					Title:      f.GetTitle(),
					Message:    f.GetMessage(),
					Suggestion: f.GetSuggestion(),
					Confidence: f.GetConfidence(),
				})
			}
		case *reviewerv1.ReviewEvent_TokenUsage:
			usage = payload.TokenUsage
		case *reviewerv1.ReviewEvent_Error:
			if payload.Error.GetMessage() != "" {
				slog.Warn("agent error", "task_no", task.TaskNo, "message", payload.Error.GetMessage())
			}
		}
	}

	return findings, usage, nil
}

func defaultString(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

func severityString(s reviewerv1.Severity) string {
	name := s.String()
	if len(name) > len("SEVERITY_") && name[:len("SEVERITY_")] == "SEVERITY_" {
		return name[len("SEVERITY_"):]
	}
	return name
}
