package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const defaultAPIBase = "https://api.github.com"

// Client 封装 GitHub REST API 调用（回写 Review / 拉取 PR Diff）。
type Client struct {
	token      string
	baseURL    string
	httpClient *http.Client
}

func NewClient(token, baseURL string, httpClient *http.Client) *Client {
	if baseURL == "" {
		baseURL = defaultAPIBase
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 20 * time.Second}
	}
	return &Client{
		token:      token,
		baseURL:    strings.TrimRight(baseURL, "/"),
		httpClient: httpClient,
	}
}

func (c *Client) do(ctx context.Context, method, path string, body any, accept string) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("序列化请求失败: %w", err)
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return nil, err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	req.Header.Set("User-Agent", "pr-review-agent")
	req.Header.Set("Accept", accept)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("调用 GitHub API 失败: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("GitHub API %s %s 返回 %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return respBody, nil
}

// FetchPRDiff 拉取 PR 的 Unified Diff（Accept: application/vnd.github.v3.diff）。
func (c *Client) FetchPRDiff(ctx context.Context, repoFullName string, prNumber int) (string, error) {
	path := fmt.Sprintf("/repos/%s/pulls/%d", repoFullName, prNumber)
	data, err := c.do(ctx, http.MethodGet, path, nil, "application/vnd.github.v3.diff")
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// GetPRHeadSHA 获取 PR 当前 head commit SHA（Web 控制台手动触发审查时使用）。
func (c *Client) GetPRHeadSHA(ctx context.Context, repoFullName string, prNumber int) (string, error) {
	path := fmt.Sprintf("/repos/%s/pulls/%d", repoFullName, prNumber)
	data, err := c.do(ctx, http.MethodGet, path, nil, "application/vnd.github+json")
	if err != nil {
		return "", err
	}
	var payload struct {
		Head struct {
			SHA string `json:"sha"`
		} `json:"head"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return "", fmt.Errorf("解析 PR head SHA 失败: %w", err)
	}
	if payload.Head.SHA == "" {
		return "", fmt.Errorf("GitHub API 未返回 PR head SHA")
	}
	return payload.Head.SHA, nil
}

// GetPRState 获取 PR 最新状态：open / closed / merged。
func (c *Client) GetPRState(ctx context.Context, repoFullName string, prNumber int) (string, error) {
	path := fmt.Sprintf("/repos/%s/pulls/%d", repoFullName, prNumber)
	data, err := c.do(ctx, http.MethodGet, path, nil, "application/vnd.github+json")
	if err != nil {
		return "", err
	}
	var payload struct {
		State  string `json:"state"`
		Merged bool   `json:"merged"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return "", fmt.Errorf("解析 PR 状态失败: %w", err)
	}
	if payload.Merged {
		return "merged", nil
	}
	if payload.State == "" {
		return "", fmt.Errorf("GitHub API 未返回 PR 状态")
	}
	return strings.ToLower(payload.State), nil
}

type ReviewComment struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Side string `json:"side,omitempty"`
	Body string `json:"body"`
}

type ReviewRequest struct {
	CommitID string          `json:"commit_id,omitempty"`
	Body     string          `json:"body,omitempty"`
	Event    string          `json:"event,omitempty"`
	Comments []ReviewComment `json:"comments,omitempty"`
}

// CreateReview 批量提交 PR Review（行级评论 + 顶层摘要）。
func (c *Client) CreateReview(ctx context.Context, repoFullName string, prNumber int, req ReviewRequest) error {
	path := fmt.Sprintf("/repos/%s/pulls/%d/reviews", repoFullName, prNumber)
	_, err := c.do(ctx, http.MethodPost, path, req, "application/vnd.github+json")
	return err
}

// CreateIssueComment 发表 PR 顶层评论（回退路径）。
func (c *Client) CreateIssueComment(ctx context.Context, repoFullName string, prNumber int, body string) error {
	path := fmt.Sprintf("/repos/%s/issues/%d/comments", repoFullName, prNumber)
	_, err := c.do(ctx, http.MethodPost, path, map[string]string{"body": body}, "application/vnd.github+json")
	return err
}
