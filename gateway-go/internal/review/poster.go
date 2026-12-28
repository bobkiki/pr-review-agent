package review

import (
	"context"
	"fmt"
	"strings"

	"github.com/bobkiki/pr-review-agent/gateway-go/internal/github"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/model"
)

// Poster 负责把审查结果校验行号后回写 GitHub PR Review。
type Poster struct {
	client *github.Client
}

func NewPoster(client *github.Client) *Poster {
	return &Poster{client: client}
}

type PostResult struct {
	InlineCount     int
	DowngradedCount int
	Skipped         bool
	Fallback        bool
}

// IsValidRightLine 校验评论行号是否位于本次 Diff Hunk 的合法右侧行号集合内。
func IsValidRightLine(validLines map[string]map[int]bool, filePath string, line int, side string) bool {
	if side == "" {
		side = "RIGHT"
	}
	if side != "RIGHT" {
		return false
	}
	lines, ok := validLines[filePath]
	if !ok {
		return false
	}
	return lines[line]
}

// FormatCommentBody 生成行级评论正文，附带可一键采纳的 suggestion 代码块。
func FormatCommentBody(f model.ReviewFinding) string {
	header := fmt.Sprintf("**%s · %s** %s", f.Severity, f.Category, f.Title)
	parts := []string{header, "", f.Message}
	suggestion := strings.TrimRight(f.Suggestion, "\n")
	if strings.TrimSpace(suggestion) != "" {
		parts = append(parts, "", "```suggestion", suggestion, "```")
	}
	return strings.Join(parts, "\n")
}

func formatSummaryLine(f model.ReviewFinding) string {
	return fmt.Sprintf("- `%s:%d` **[%s/%s]** %s — %s", f.FilePath, f.Line, f.Severity, f.Category, f.Title, f.Message)
}

// BuildReviewBody 生成 PR 顶层 Summary 正文（含降级到摘要的问题）。
func BuildReviewBody(summary string, lgtm bool, downgraded []model.ReviewFinding) string {
	var b strings.Builder
	if strings.TrimSpace(summary) != "" {
		b.WriteString(summary)
	} else if lgtm {
		b.WriteString("LGTM")
	}
	if len(downgraded) > 0 {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString("### 补充问题（行号不在本次 Diff Hunk 内，已降级到摘要）")
		for _, f := range downgraded {
			b.WriteString("\n")
			b.WriteString(formatSummaryLine(f))
		}
	}
	if b.Len() == 0 {
		return "LGTM"
	}
	return b.String()
}

func buildFallbackBody(summary string, lgtm bool, findings []model.ReviewFinding) string {
	body := BuildReviewBody(summary, lgtm, nil)
	if len(findings) == 0 {
		return body
	}
	var b strings.Builder
	b.WriteString(body)
	b.WriteString("\n\n### 审查问题列表")
	for _, f := range findings {
		b.WriteString("\n")
		b.WriteString(formatSummaryLine(f))
	}
	return b.String()
}

// BuildReviewRequest 将 findings 分为合法行级评论与降级摘要，返回请求与逐条是否行级回写标记。
func BuildReviewRequest(
	task *model.ReviewTask,
	summary string,
	lgtm bool,
	findings []model.ReviewFinding,
	validLines map[string]map[int]bool,
) (github.ReviewRequest, []bool) {
	flags := make([]bool, len(findings))
	comments := make([]github.ReviewComment, 0, len(findings))
	downgraded := make([]model.ReviewFinding, 0)

	for i, f := range findings {
		side := f.Side
		if side == "" {
			side = "RIGHT"
		}
		if IsValidRightLine(validLines, f.FilePath, f.Line, side) {
			comments = append(comments, github.ReviewComment{
				Path: f.FilePath,
				Line: f.Line,
				Side: side,
				Body: FormatCommentBody(f),
			})
			flags[i] = true
		} else {
			downgraded = append(downgraded, f)
		}
	}

	req := github.ReviewRequest{
		CommitID: task.HeadSHA,
		Event:    "COMMENT",
		Body:     BuildReviewBody(summary, lgtm, downgraded),
		Comments: comments,
	}
	return req, flags
}

// Post 校验行号并回写 GitHub；CreateReview 失败时回退为顶层 Issue Comment。
func (p *Poster) Post(
	ctx context.Context,
	task *model.ReviewTask,
	summary string,
	lgtm bool,
	findings []model.ReviewFinding,
	validLines map[string]map[int]bool,
) (PostResult, []bool, error) {
	flags := make([]bool, len(findings))
	if p == nil || p.client == nil {
		return PostResult{Skipped: true}, flags, nil
	}

	req, flags := BuildReviewRequest(task, summary, lgtm, findings, validLines)
	if err := p.client.CreateReview(ctx, task.RepoFullName, task.PRNumber, req); err != nil {
		// 回退：整单作为顶层评论，避免审查结果丢失
		fallbackBody := buildFallbackBody(summary, lgtm, findings)
		if err2 := p.client.CreateIssueComment(ctx, task.RepoFullName, task.PRNumber, fallbackBody); err2 != nil {
			return PostResult{}, flags, fmt.Errorf("提交 Review 失败(%v)，回退评论也失败: %w", err, err2)
		}
		return PostResult{
			DowngradedCount: len(findings),
			Fallback:        true,
		}, make([]bool, len(findings)), nil
	}

	inline := len(req.Comments)
	return PostResult{
		InlineCount:     inline,
		DowngradedCount: len(findings) - inline,
	}, flags, nil
}
