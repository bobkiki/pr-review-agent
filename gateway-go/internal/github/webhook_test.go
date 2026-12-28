package github

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

func sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestVerifySignature(t *testing.T) {
	body := []byte(`{"action":"opened"}`)
	secret := "test-secret"

	if !VerifySignature(secret, body, sign(secret, body)) {
		t.Fatal("合法签名应通过")
	}
	if VerifySignature(secret, body, sign("wrong", body)) {
		t.Fatal("错误密钥签名不应通过")
	}
	if VerifySignature(secret, body, "") {
		t.Fatal("空签名不应通过")
	}
	if VerifySignature("", body, sign("", body)) {
		t.Fatal("空密钥不应通过")
	}
	if VerifySignature(secret, []byte("tampered"), sign(secret, body)) {
		t.Fatal("篡改请求体不应通过")
	}
}

func TestIsTargetPRAction(t *testing.T) {
	for _, a := range []string{"opened", "synchronize", "reopened"} {
		if !IsTargetPRAction(a) {
			t.Fatalf("%s 应为目标动作", a)
		}
	}
	for _, a := range []string{"closed", "edited", "labeled", ""} {
		if IsTargetPRAction(a) {
			t.Fatalf("%s 不应为目标动作", a)
		}
	}
}

func TestIsApprovalCommand(t *testing.T) {
	cases := map[string]bool{
		"/review":            true,
		"  /review  ":        true,
		"/review please":     true,
		"/review\n":          true,
		"/reviewer":          false,
		"please /review":     false,
		"":                   false,
	}
	for body, want := range cases {
		if got := IsApprovalCommand(body); got != want {
			t.Errorf("IsApprovalCommand(%q)=%v, want %v", body, got, want)
		}
	}
}

func TestCanApprove(t *testing.T) {
	for _, a := range []string{"OWNER", "MEMBER", "COLLABORATOR", "owner"} {
		if !CanApprove(a) {
			t.Fatalf("%s 应有审批权限", a)
		}
	}
	for _, a := range []string{"CONTRIBUTOR", "NONE", ""} {
		if CanApprove(a) {
			t.Fatalf("%s 不应有审批权限", a)
		}
	}
}

func TestIsExternalForkPR(t *testing.T) {
	var p PullRequestPayload
	p.Repository.Private = false
	p.PullRequest.Head.Repo.FullName = "stranger/repo"
	p.PullRequest.Base.Repo.FullName = "owner/repo"
	p.PullRequest.Head.Repo.Fork = true
	if !p.IsExternalForkPR() {
		t.Fatal("公开仓库外部 Fork PR 应判定为外部 Fork")
	}

	p.Repository.Private = true
	if p.IsExternalForkPR() {
		t.Fatal("私有仓库不应判定为外部 Fork")
	}

	p.Repository.Private = false
	p.PullRequest.Head.Repo.Fork = false
	p.PullRequest.Head.Repo.FullName = "owner/repo"
	p.PullRequest.Base.Repo.FullName = "owner/repo"
	if p.IsExternalForkPR() {
		t.Fatal("同仓库分支 PR 不应判定为外部 Fork")
	}
}
