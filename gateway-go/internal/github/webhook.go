package github

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
)

// 支持的 PR 事件动作
var targetPRActions = map[string]bool{
	"opened":      true,
	"synchronize": true,
	"reopened":    true,
}

// VerifySignature 校验 X-Hub-Signature-256（HMAC-SHA256）。
func VerifySignature(secret string, body []byte, signatureHeader string) bool {
	if secret == "" || signatureHeader == "" {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	expected := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(expected), []byte(signatureHeader))
}

// IsTargetPRAction 判断是否为需要审查的 PR 动作。
func IsTargetPRAction(action string) bool {
	return targetPRActions[action]
}

// IsApprovalCommand 判断评论是否为 /review 审批指令（允许后面带空白或参数）。
func IsApprovalCommand(body string) bool {
	trimmed := strings.TrimSpace(body)
	if !strings.HasPrefix(trimmed, "/review") {
		return false
	}
	if len(trimmed) == len("/review") {
		return true
	}
	// /review 后必须是空白或换行，避免误匹配 /reviewer 之类
	return strings.ContainsAny(trimmed[len("/review"):len("/review")+1], " \t\r\n")
}

// CanApprove 判断评论者是否有权限放行 Fork PR 审查。
func CanApprove(authorAssociation string) bool {
	switch strings.ToUpper(authorAssociation) {
	case "OWNER", "MEMBER", "COLLABORATOR":
		return true
	default:
		return false
	}
}

type PullRequestPayload struct {
	Action      string `json:"action"`
	Number      int    `json:"number"`
	PullRequest struct {
		Number int    `json:"number"`
		Head   PRRef  `json:"head"`
		Base   PRRef  `json:"base"`
	} `json:"pull_request"`
	Repository Repository `json:"repository"`
	Sender     struct {
		Login string `json:"login"`
	} `json:"sender"`
}

type PRRef struct {
	SHA  string     `json:"sha"`
	Repo PRRefRepo  `json:"repo"`
}

type PRRefRepo struct {
	FullName string `json:"full_name"`
	Fork     bool   `json:"fork"`
	Private  bool   `json:"private"`
}

type Repository struct {
	FullName string `json:"full_name"`
	Private  bool   `json:"private"`
}

type IssueCommentPayload struct {
	Action  string `json:"action"`
	Issue   struct {
		Number      int `json:"number"`
		PullRequest *struct {
			URL string `json:"url"`
		} `json:"pull_request"`
	} `json:"issue"`
	Comment struct {
		Body              string `json:"body"`
		User              struct{ Login string `json:"login"` } `json:"user"`
		AuthorAssociation string `json:"author_association"`
	} `json:"comment"`
	Repository Repository `json:"repository"`
}

// IsExternalForkPR 判断是否为公开仓库的外部 Fork PR。
func (p *PullRequestPayload) IsExternalForkPR() bool {
	if p.Repository.Private {
		return false
	}
	if p.PullRequest.Head.Repo.Fork {
		return true
	}
	head := p.PullRequest.Head.Repo.FullName
	base := p.PullRequest.Base.Repo.FullName
	return head != "" && base != "" && !strings.EqualFold(head, base)
}

func ParsePullRequestPayload(body []byte) (*PullRequestPayload, error) {
	var p PullRequestPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, err
	}
	if p.Repository.FullName == "" || p.PullRequest.Number == 0 || p.PullRequest.Head.SHA == "" {
		return nil, errors.New("pull_request payload 缺少必要字段")
	}
	return &p, nil
}

func ParseIssueCommentPayload(body []byte) (*IssueCommentPayload, error) {
	var p IssueCommentPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, err
	}
	if p.Repository.FullName == "" || p.Issue.Number == 0 {
		return nil, errors.New("issue_comment payload 缺少必要字段")
	}
	return &p, nil
}
