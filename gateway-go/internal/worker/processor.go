package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"time"

	"gorm.io/gorm"

	reviewerv1 "github.com/bobkiki/pr-review-agent/gateway-go/gen/reviewer/v1"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/model"
)

// Processor 负责执行单个审查任务：调用 Python Agent 的 gRPC 流并回写任务状态。
type Processor struct {
	db    *gorm.DB
	agent reviewerv1.ReviewerClient
}

func NewProcessor(db *gorm.DB, agent reviewerv1.ReviewerClient) *Processor {
	return &Processor{db: db, agent: agent}
}

// Process 处理指定任务；状态流转 PENDING -> RUNNING -> COMPLETED/FAILED。
func (p *Processor) Process(ctx context.Context, taskID uint64) error {
	var task model.ReviewTask
	if err := p.db.WithContext(ctx).First(&task, taskID).Error; err != nil {
		return fmt.Errorf("加载任务失败: %w", err)
	}
	// 只处理仍处于 PENDING 的任务（已取消/已完成的直接跳过）
	if task.Status != model.TaskPending {
		log.Printf("[worker] 跳过任务 %d，当前状态=%s", task.ID, task.Status)
		return nil
	}

	startedAt := time.Now()
	if err := p.db.WithContext(ctx).Model(&task).Updates(map[string]any{
		"status":     model.TaskRunning,
		"started_at": startedAt,
	}).Error; err != nil {
		return fmt.Errorf("更新任务为 RUNNING 失败: %w", err)
	}

	err := p.runAgent(ctx, &task)

	finishedAt := time.Now()
	durationMS := finishedAt.Sub(startedAt).Milliseconds()
	if err != nil {
		_ = p.db.WithContext(ctx).Model(&task).Updates(map[string]any{
			"status":        model.TaskFailed,
			"error_message": err.Error(),
			"finished_at":   finishedAt,
			"duration_ms":   durationMS,
		}).Error
		return err
	}

	_ = p.db.WithContext(ctx).Model(&task).Updates(map[string]any{
		"status":      model.TaskCompleted,
		"finished_at": finishedAt,
		"duration_ms": durationMS,
	}).Error
	return nil
}

func (p *Processor) runAgent(ctx context.Context, task *model.ReviewTask) error {
	if p.agent == nil {
		return errors.New("Agent gRPC 客户端未初始化")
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
		return fmt.Errorf("调用 Agent 失败: %w", err)
	}

	var findings []model.ReviewFinding
	var usage *reviewerv1.TokenUsage

	for {
		ev, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("接收 Agent 事件流失败: %w", err)
		}

		switch payload := ev.GetPayload().(type) {
		case *reviewerv1.ReviewEvent_Thinking:
			log.Printf("[task %s] thinking[%s]: %s", task.TaskNo, payload.Thinking.GetStage(), payload.Thinking.GetContent())
		case *reviewerv1.ReviewEvent_ToolCall:
			log.Printf("[task %s] tool_call: %s", task.TaskNo, payload.ToolCall.GetToolName())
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
				log.Printf("[task %s] agent error: %s", task.TaskNo, payload.Error.GetMessage())
			}
		}
	}

	if len(findings) > 0 {
		if err := p.db.WithContext(ctx).Create(&findings).Error; err != nil {
			return fmt.Errorf("保存缺陷记录失败: %w", err)
		}
	}

	updates := map[string]any{}
	if usage != nil {
		updates["input_tokens"] = usage.GetInputTokens()
		updates["output_tokens"] = usage.GetOutputTokens()
		updates["cost_cny"] = usage.GetCostCny()
	}
	if len(updates) > 0 {
		if err := p.db.WithContext(ctx).Model(task).Updates(updates).Error; err != nil {
			return fmt.Errorf("更新 Token 统计失败: %w", err)
		}
	}
	return nil
}

func defaultString(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

func severityString(s reviewerv1.Severity) string {
	name := s.String()
	// 去掉 SEVERITY_ 前缀
	if len(name) > len("SEVERITY_") && name[:len("SEVERITY_")] == "SEVERITY_" {
		return name[len("SEVERITY_"):]
	}
	return name
}
