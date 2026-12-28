package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"

	reviewerv1 "github.com/bobkiki/pr-review-agent/gateway-go/gen/reviewer/v1"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/byok"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/events"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/github"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/lease"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/model"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/preempt"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/ratelimit"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/review"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/sandbox"
)

type agentOutput struct {
	findings   []model.ReviewFinding
	usage      *reviewerv1.TokenUsage
	summary    string
	lgtm       bool
	validLines map[string]map[int]bool
}

// Processor 负责执行单个审查任务：调用 Python Agent 的 gRPC 流并回写任务状态与 GitHub。
type Processor struct {
	db       *gorm.DB
	agent    reviewerv1.ReviewerClient
	rdb      *redis.Client
	registry *preempt.Registry
	owner    string
	gh       *github.Client
	poster   *review.Poster
	events   *events.Stream
	limiter  *ratelimit.Limiter
	sandbox  *sandbox.Executor
	byok     *byok.Store
}

func NewProcessor(
	db *gorm.DB,
	agent reviewerv1.ReviewerClient,
	rdb *redis.Client,
	registry *preempt.Registry,
	owner string,
	gh *github.Client,
	poster *review.Poster,
	eventStream *events.Stream,
	limiter *ratelimit.Limiter,
	sandboxExec *sandbox.Executor,
	byokStore *byok.Store,
) *Processor {
	return &Processor{
		db: db, agent: agent, rdb: rdb, registry: registry, owner: owner, gh: gh, poster: poster,
		events: eventStream, limiter: limiter, sandbox: sandboxExec, byok: byokStore,
	}
}

func (p *Processor) publish(ctx context.Context, taskID uint64, eventType string, payload any) {
	if p.events == nil {
		return
	}
	if _, err := p.events.Publish(ctx, taskID, eventType, payload); err != nil {
		slog.Warn("写入任务事件失败", "task_id", taskID, "type", eventType, "error", err)
	}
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
	p.publish(ctx, task.ID, "status", map[string]any{"status": string(model.TaskRunning)})

	// BYOK 凭证仅内存一次性取出，用完即焚，绝不落库
	var byokCred *byok.Credential
	if p.byok != nil {
		if cred, ok := p.byok.Pop(task.ID); ok {
			byokCred = &cred
		}
	}

	// 熔断保护：当日预算已触及硬顶时拒绝继续调用 LLM（BYOK 使用用户自己的 Key，不占用服务端预算）
	if byokCred == nil && p.limiter != nil {
		if st, err := p.limiter.CheckBudget(execCtx); err != nil {
			slog.Warn("检查每日预算失败", "task_no", task.TaskNo, "error", err)
		} else if !st.Allowed {
			msg := fmt.Sprintf("当日预算已熔断（%.4f/%.2f 元）", st.SpentCNY, st.CapCNY)
			upd := p.db.WithContext(ctx).
				Model(&model.ReviewTask{}).
				Where("id = ? AND status = ?", task.ID, model.TaskRunning).
				Updates(map[string]any{
					"status":        model.TaskFailed,
					"error_message": msg,
					"finished_at":   time.Now(),
					"duration_ms":   time.Since(startedAt).Milliseconds(),
				})
			if upd.Error == nil {
				p.publish(ctx, task.ID, "status", map[string]any{"status": string(model.TaskFailed), "error": msg})
			}
			return errors.New(msg)
		}
	}

	// 解析待审查 Diff 文本：优先读取本地预设 DiffPath，否则从 GitHub API 拉取并通过 gRPC 直接传输（避免跨容器临时文件路径失效）
	diffText := ""
	if task.DiffPath != "" {
		if raw, err := os.ReadFile(task.DiffPath); err != nil {
			slog.Warn("读取本地 DiffPath 失败", "task_no", task.TaskNo, "path", task.DiffPath, "error", err)
		} else {
			diffText = string(raw)
		}
	}
	if diffText == "" && p.gh != nil && task.PRNumber > 0 {
		if diff, err := p.gh.FetchPRDiff(execCtx, task.RepoFullName, task.PRNumber); err != nil {
			slog.Warn("拉取 PR Diff 失败，将交由 Agent 工作区兜底生成", "task_no", task.TaskNo, "error", err)
		} else {
			diffText = diff
		}
	}

	// 在隔离沙箱中运行单测/Linter，失败报告将传给 Python Agent 定位根因
	sandboxReport := ""
	if p.sandbox != nil && p.sandbox.Enabled() {
		wsDir, cleanup, err := p.sandbox.CloneWorkspace(execCtx, task.RepoFullName, task.HeadSHA)
		if err != nil {
			slog.Warn("准备沙箱工作区失败，跳过沙箱", "task_no", task.TaskNo, "error", err)
		} else {
			defer cleanup()
			res, ran, err := p.sandbox.RunTests(execCtx, wsDir)
			if err != nil {
				slog.Warn("沙箱执行失败", "task_no", task.TaskNo, "error", err)
			} else if ran {
				slog.Info("沙箱测试完成", "task_no", task.TaskNo, "exit_code", res.ExitCode,
					"timed_out", res.TimedOut, "oom_killed", res.OOMKilled, "duration_ms", res.Duration.Milliseconds())
				if res.ExitCode != 0 || res.TimedOut || res.OOMKilled {
					sandboxReport = sandbox.BuildFailureReport(res)
				}
			}
		}
	}

	out, err := p.runAgent(execCtx, &task, diffText, sandboxReport, byokCred)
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
		p.publish(ctx, task.ID, "status", map[string]any{"status": string(model.TaskFailed), "error": err.Error()})
		return err
	}

	// 写回前再次确认仍处于 RUNNING，避免已抢占任务写入过期结果
	if p.isSuperseded(ctx, task.ID) {
		slog.Info("任务已被抢占取消，丢弃审查结果", "task_no", task.TaskNo)
		return nil
	}

	// 校验行号并回写 GitHub（未配置 token 时跳过；游客 BYOK 隔离演示任务仅在观测台展示，不代发 GitHub PR 评论）
	if p.poster != nil && task.EventType != "manual_byok" {
		skipPost := false
		if p.gh != nil {
			// 回写前校验 PR 最新状态，已关闭/已合并的 PR 不再打扰
			prState, stateErr := p.gh.GetPRState(execCtx, task.RepoFullName, task.PRNumber)
			if stateErr != nil {
				slog.Warn("校验 PR 状态失败，继续尝试回写", "task_no", task.TaskNo, "error", stateErr)
			} else if prState != "open" {
				slog.Info("PR 已关闭或合并，跳过 GitHub 回写", "task_no", task.TaskNo, "pr_state", prState)
				skipPost = true
			}
		}
		if !skipPost {
			postRes, flags, postErr := p.poster.Post(execCtx, &task, out.summary, out.lgtm, out.findings, out.validLines)
			if postErr != nil {
				slog.Warn("回写 GitHub Review 失败", "task_no", task.TaskNo, "error", postErr)
			} else if !postRes.Skipped {
				slog.Info("已回写 GitHub Review",
					"task_no", task.TaskNo,
					"inline", postRes.InlineCount,
					"downgraded", postRes.DowngradedCount,
					"fallback", postRes.Fallback,
				)
			}
			for i := range out.findings {
				if i < len(flags) {
					out.findings[i].PostedInline = flags[i]
				}
			}
		}
	}

	updates := map[string]any{
		"status":      model.TaskCompleted,
		"finished_at": finishedAt,
		"duration_ms": durationMS,
		"summary":     out.summary,
		"lgtm":        out.lgtm,
	}
	if out.usage != nil {
		cost := out.usage.GetCostCny()
		if cost <= 0 && p.limiter != nil {
			cost = p.limiter.EstimateCostCNY(out.usage.GetInputTokens(), out.usage.GetOutputTokens())
		}
		updates["input_tokens"] = out.usage.GetInputTokens()
		updates["output_tokens"] = out.usage.GetOutputTokens()
		updates["cost_cny"] = cost
		if cost > 0 && p.limiter != nil && byokCred == nil {
			if st, err := p.limiter.AddCost(ctx, cost); err != nil {
				slog.Warn("累加当日预算失败", "task_no", task.TaskNo, "error", err)
			} else if !st.Allowed {
				slog.Warn("当日预算已达硬顶，已开启熔断", "spent_cny", st.SpentCNY, "cap_cny", st.CapCNY)
			}
		}
	}

	err = p.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if len(out.findings) > 0 {
			if err := tx.Create(&out.findings).Error; err != nil {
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
	if err == nil {
		p.publish(ctx, task.ID, "status", map[string]any{"status": string(model.TaskCompleted)})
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

func (p *Processor) runAgent(ctx context.Context, task *model.ReviewTask, diffText, sandboxReport string, byokCred *byok.Credential) (agentOutput, error) {
	if p.agent == nil {
		return agentOutput{}, errors.New("Agent gRPC 客户端未初始化")
	}

	stream, err := p.agent.StartReview(ctx, &reviewerv1.StartReviewRequest{
		RepoFullName:  task.RepoFullName,
		PrNumber:      int32(task.PRNumber),
		HeadSha:       task.HeadSHA,
		BaseSha:       task.BaseSHA,
		DiffPath:      task.DiffPath,
		WorkspacePath: task.WorkspacePath,
		Model:         task.Model,
		SandboxReport: sandboxReport,
		Byok:          toProtoByok(byokCred),
		TaskNo:        task.TaskNo,
		DiffText:      diffText,
	})
	if err != nil {
		return agentOutput{}, fmt.Errorf("调用 Agent 失败: %w", err)
	}

	out := agentOutput{validLines: map[string]map[int]bool{}}

	for {
		ev, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return agentOutput{}, fmt.Errorf("接收 Agent 事件流失败: %w", err)
		}

		switch payload := ev.GetPayload().(type) {
		case *reviewerv1.ReviewEvent_Thinking:
			slog.Info("thinking", "task_no", task.TaskNo, "stage", payload.Thinking.GetStage(), "content", payload.Thinking.GetContent())
			p.publish(ctx, task.ID, "thinking", map[string]any{
				"stage": payload.Thinking.GetStage(), "content": payload.Thinking.GetContent(),
			})
		case *reviewerv1.ReviewEvent_ToolCall:
			slog.Info("tool_call", "task_no", task.TaskNo, "tool", payload.ToolCall.GetToolName())
			p.publish(ctx, task.ID, "tool_call", map[string]any{
				"call_id": payload.ToolCall.GetCallId(), "tool_name": payload.ToolCall.GetToolName(),
				"arguments_json": payload.ToolCall.GetArgumentsJson(),
			})
		case *reviewerv1.ReviewEvent_ToolResult:
			p.publish(ctx, task.ID, "tool_result", map[string]any{
				"call_id": payload.ToolResult.GetCallId(), "tool_name": payload.ToolResult.GetToolName(),
				"result_json": payload.ToolResult.GetResultJson(), "is_error": payload.ToolResult.GetIsError(),
			})
		case *reviewerv1.ReviewEvent_FinalReview:
			final := payload.FinalReview
			out.summary = final.GetSummary()
			out.lgtm = final.GetLgtm()
			for path, set := range final.GetValidRightLines() {
				lines := make(map[int]bool, len(set.GetLines()))
				for _, ln := range set.GetLines() {
					lines[int(ln)] = true
				}
				out.validLines[path] = lines
			}
			publishedFindings := make([]map[string]any, 0, len(final.GetFindings()))
			for _, f := range final.GetFindings() {
				severity := severityString(f.GetSeverity())
				out.findings = append(out.findings, model.ReviewFinding{
					TaskID:     task.ID,
					FilePath:   f.GetFilePath(),
					Line:       int(f.GetLine()),
					Side:       defaultString(f.GetSide(), "RIGHT"),
					Severity:   severity,
					Category:   f.GetCategory(),
					Title:      f.GetTitle(),
					Message:    f.GetMessage(),
					Suggestion: f.GetSuggestion(),
					Confidence: f.GetConfidence(),
				})
				publishedFindings = append(publishedFindings, map[string]any{
					"file_path": f.GetFilePath(), "line": f.GetLine(), "side": defaultString(f.GetSide(), "RIGHT"),
					"severity": severity, "category": f.GetCategory(), "title": f.GetTitle(),
					"message": f.GetMessage(), "suggestion": f.GetSuggestion(), "confidence": f.GetConfidence(),
				})
			}
			p.publish(ctx, task.ID, "final_review", map[string]any{
				"summary": out.summary, "lgtm": out.lgtm, "findings": publishedFindings,
			})
		case *reviewerv1.ReviewEvent_TokenUsage:
			out.usage = payload.TokenUsage
			p.publish(ctx, task.ID, "token_usage", map[string]any{
				"input_tokens":  payload.TokenUsage.GetInputTokens(),
				"output_tokens": payload.TokenUsage.GetOutputTokens(),
				"cost_cny":      payload.TokenUsage.GetCostCny(),
				"model":         payload.TokenUsage.GetModel(),
			})
		case *reviewerv1.ReviewEvent_Error:
			if payload.Error.GetMessage() != "" {
				slog.Warn("agent error", "task_no", task.TaskNo, "message", payload.Error.GetMessage())
			}
			p.publish(ctx, task.ID, "error", map[string]any{
				"code": payload.Error.GetCode(), "message": payload.Error.GetMessage(),
				"retryable": payload.Error.GetRetryable(),
			})
		}
	}

	return out, nil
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

func toProtoByok(cred *byok.Credential) *reviewerv1.ByokCredential {
	if cred == nil {
		return nil
	}
	return &reviewerv1.ByokCredential{ApiKey: cred.APIKey, BaseUrl: cred.BaseURL}
}
