package github

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClientFetchPRDiff(t *testing.T) {
	var gotPath, gotAccept, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAccept = r.Header.Get("Accept")
		gotAuth = r.Header.Get("Authorization")
		_, _ = io.WriteString(w, "diff --git a/a.go b/a.go\n")
	}))
	defer srv.Close()

	c := NewClient("test-token", srv.URL, srv.Client())
	diff, err := c.FetchPRDiff(context.Background(), "owner/repo", 7)
	if err != nil {
		t.Fatalf("FetchPRDiff 失败: %v", err)
	}
	if !strings.Contains(diff, "diff --git") {
		t.Fatalf("diff 内容异常: %q", diff)
	}
	if gotPath != "/repos/owner/repo/pulls/7" {
		t.Fatalf("path=%s", gotPath)
	}
	if gotAccept != "application/vnd.github.v3.diff" {
		t.Fatalf("accept=%s", gotAccept)
	}
	if gotAuth != "Bearer test-token" {
		t.Fatalf("auth=%s", gotAuth)
	}
}

func TestClientCreateReviewAndError(t *testing.T) {
	var gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &gotBody)
		if r.Method == http.MethodPost && strings.Contains(r.Header.Get("X-Fail"), "1") {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = io.WriteString(w, `{"message":"line not in diff"}`)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":1}`)
	}))
	defer srv.Close()

	c := NewClient("tok", srv.URL, srv.Client())
	err := c.CreateReview(context.Background(), "owner/repo", 8, ReviewRequest{
		CommitID: "abc123",
		Body:     "summary",
		Event:    "COMMENT",
		Comments: []ReviewComment{{Path: "a.go", Line: 3, Side: "RIGHT", Body: "issue"}},
	})
	if err != nil {
		t.Fatalf("CreateReview 失败: %v", err)
	}
	if gotPath != "/repos/owner/repo/pulls/8/reviews" {
		t.Fatalf("path=%s", gotPath)
	}
	if gotBody["commit_id"] != "abc123" || gotBody["event"] != "COMMENT" {
		t.Fatalf("请求体异常: %v", gotBody)
	}
	comments, ok := gotBody["comments"].([]any)
	if !ok || len(comments) != 1 {
		t.Fatalf("comments 异常: %v", gotBody["comments"])
	}

	// 422 错误应返回带状态码的错误
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = io.WriteString(w, `{"message":"line not in diff"}`)
	}))
	defer failSrv.Close()
	c2 := NewClient("tok", failSrv.URL, failSrv.Client())
	err = c2.CreateReview(context.Background(), "owner/repo", 8, ReviewRequest{Body: "x"})
	if err == nil || !strings.Contains(err.Error(), "422") {
		t.Fatalf("期望 422 错误，实际: %v", err)
	}
}

func TestClientGetPRState(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{name: "open", body: `{"state":"open","merged":false}`, want: "open"},
		{name: "closed", body: `{"state":"closed","merged":false}`, want: "closed"},
		{name: "merged", body: `{"state":"closed","merged":true}`, want: "merged"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			c := NewClient("", srv.URL, srv.Client())
			got, err := c.GetPRState(context.Background(), "owner/repo", 7)
			if err != nil {
				t.Fatalf("GetPRState 失败: %v", err)
			}
			if got != tc.want {
				t.Fatalf("want %s got %s", tc.want, got)
			}
		})
	}
}
