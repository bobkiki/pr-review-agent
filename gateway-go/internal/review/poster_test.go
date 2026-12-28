package review

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bobkiki/pr-review-agent/gateway-go/internal/github"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/model"
)

func sampleFindings() []model.ReviewFinding {
	return []model.ReviewFinding{
		{
			FilePath: "app/main.go", Line: 12, Side: "RIGHT", Severity: "HIGH", Category: "bug",
			Title: "空指针风险", Message: "未判空直接解引用", Suggestion: "if x == nil { return }",
		},
		{
			FilePath: "app/main.go", Line: 99, Side: "RIGHT", Severity: "MEDIUM", Category: "performance",
			Title: "越界行号", Message: "该行不在 Diff Hunk 内",
		},
		{
			FilePath: "app/old.go", Line: 5, Side: "LEFT", Severity: "LOW", Category: "style",
			Title: "左侧评论", Message: "不支持左侧",
		},
	}
}

func TestBuildReviewRequestValidatesLinesAndSuggestion(t *testing.T) {
	task := &model.ReviewTask{RepoFullName: "owner/repo", PRNumber: 3, HeadSHA: "sha123"}
	valid := map[string]map[int]bool{"app/main.go": {12: true, 13: true}}

	req, flags := BuildReviewRequest(task, "总体摘要", false, sampleFindings(), valid)
	if req.CommitID != "sha123" || req.Event != "COMMENT" {
		t.Fatalf("请求头字段异常: %+v", req)
	}
	if len(req.Comments) != 1 {
		t.Fatalf("期望 1 条行级评论，实际 %d", len(req.Comments))
	}
	c := req.Comments[0]
	if c.Path != "app/main.go" || c.Line != 12 || c.Side != "RIGHT" {
		t.Fatalf("行级评论锚点异常: %+v", c)
	}
	if !strings.Contains(c.Body, "```suggestion\nif x == nil { return }\n```") {
		t.Fatalf("缺少 suggestion 代码块: %s", c.Body)
	}
	if !strings.Contains(req.Body, "总体摘要") {
		t.Fatalf("摘要缺失: %s", req.Body)
	}
	if !strings.Contains(req.Body, "app/main.go:99") || !strings.Contains(req.Body, "app/old.go:5") {
		t.Fatalf("越界/左侧问题未降级到摘要: %s", req.Body)
	}
	wantFlags := []bool{true, false, false}
	for i := range wantFlags {
		if flags[i] != wantFlags[i] {
			t.Fatalf("flags[%d]=%v want %v", i, flags[i], wantFlags[i])
		}
	}
}

func TestPosterPostsInlineAndSummary(t *testing.T) {
	var got map[string]any
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &got)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id": 1}`)
	}))
	defer srv.Close()

	client := github.NewClient("tok", srv.URL, srv.Client())
	poster := NewPoster(client)
	task := &model.ReviewTask{RepoFullName: "owner/repo", PRNumber: 3, HeadSHA: "sha123"}
	valid := map[string]map[int]bool{"app/main.go": {12: true}}

	res, flags, err := poster.Post(context.Background(), task, "总体摘要", false, sampleFindings(), valid)
	if err != nil {
		t.Fatalf("Post 失败: %v", err)
	}
	if gotPath != "/repos/owner/repo/pulls/3/reviews" {
		t.Fatalf("path=%s", gotPath)
	}
	if res.InlineCount != 1 || res.DowngradedCount != 2 || res.Fallback {
		t.Fatalf("结果异常: %+v", res)
	}
	if flags[0] != true || flags[1] || flags[2] {
		t.Fatalf("flags 异常: %v", flags)
	}
	comments := got["comments"].([]any)
	if len(comments) != 1 {
		t.Fatalf("comments=%v", comments)
	}
}

func TestPosterFallbackOnCreateReviewError(t *testing.T) {
	var reviewCalls, commentCalls int
	var commentBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/reviews") {
			reviewCalls++
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = io.WriteString(w, `{"message":"line not in diff"}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/comments") {
			commentCalls++
			data, _ := io.ReadAll(r.Body)
			var body map[string]string
			_ = json.Unmarshal(data, &body)
			commentBody = body["body"]
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"id": 2}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	client := github.NewClient("tok", srv.URL, srv.Client())
	poster := NewPoster(client)
	task := &model.ReviewTask{RepoFullName: "owner/repo", PRNumber: 3, HeadSHA: "sha123"}
	valid := map[string]map[int]bool{"app/main.go": {12: true}}

	res, flags, err := poster.Post(context.Background(), task, "总体摘要", false, sampleFindings(), valid)
	if err != nil {
		t.Fatalf("回退路径应成功: %v", err)
	}
	if !res.Fallback || res.InlineCount != 0 || res.DowngradedCount != 3 {
		t.Fatalf("回退结果异常: %+v", res)
	}
	for i, f := range flags {
		if f {
			t.Fatalf("回退后 flags[%d] 应为 false", i)
		}
	}
	if reviewCalls != 1 || commentCalls != 1 {
		t.Fatalf("reviewCalls=%d commentCalls=%d", reviewCalls, commentCalls)
	}
	if !strings.Contains(commentBody, "总体摘要") || !strings.Contains(commentBody, "空指针风险") {
		t.Fatalf("回退评论内容异常: %s", commentBody)
	}
}
