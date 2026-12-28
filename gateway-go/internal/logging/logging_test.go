package logging

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

// 测试用假凭证在运行时拼接，避免静态扫描误报。
func fakeCreds() (sk, ghp, pat, bearer, aws string) {
	body := "test12345678"
	return "sk-" + body, "ghp_" + "1234567890abcdefghij", "github_pat_" + "11ABCDEFG0123456789abcd", "Bearer " + body, "AKIA" + "TEST123456789012"
}

func TestRedact(t *testing.T) {
	sk, ghp, pat, bearer, aws := fakeCreds()
	cases := map[string]string{
		"key=" + sk:                     "key=sk-****",
		"token " + ghp:                  "token ghp_****",
		"pat " + pat:                    "pat github_pat_****",
		"Authorization: " + bearer:      "Authorization: Bearer ****",
		"aws " + aws:                    "aws AKIA****",
		"url?token=" + sk + "&x=1":      "url?token=****&x=1",
		"normal text":                   "normal text",
	}
	for in, want := range cases {
		if got := Redact(in); got != want {
			t.Errorf("Redact(%q)=%q, want %q", in, got, want)
		}
	}
}

func TestHandlerRedactsMessageAndAttrs(t *testing.T) {
	sk, ghp, _, bearer, _ := fakeCreds()
	var buf bytes.Buffer
	logger := New("debug", &buf)

	logger.Info("calling api with "+sk,
		"authorization", bearer,
		"github_token", ghp,
		"api_key", sk,
		"safe", sk,
		"err", errors.New("upstream failed: "+ghp),
		slog.Group("nested", "password", "p@ss", "note", "token "+sk),
	)

	line := strings.TrimSpace(buf.String())
	var parsed map[string]any
	if err := json.Unmarshal([]byte(line), &parsed); err != nil {
		t.Fatalf("日志不是合法 JSON: %v\n%s", err, line)
	}

	for _, leak := range []string{sk, ghp, "p@ss"} {
		if strings.Contains(line, leak) {
			t.Fatalf("日志泄漏敏感值 %q: %s", leak, line)
		}
	}
	if parsed["authorization"] != "****" || parsed["github_token"] != "****" || parsed["api_key"] != "****" {
		t.Fatalf("敏感字段未掩码: %s", line)
	}
	if !strings.Contains(parsed["msg"].(string), "sk-****") {
		t.Fatalf("消息未脱敏: %s", line)
	}
}

func TestHandlerWithAttrs(t *testing.T) {
	sk, _, _, _, _ := fakeCreds()
	var buf bytes.Buffer
	logger := New("info", &buf).With("token", sk, "component", "worker")
	logger.Info("started")

	line := buf.String()
	if strings.Contains(line, sk) {
		t.Fatalf("WithAttrs 泄漏敏感值: %s", line)
	}
	if !strings.Contains(line, `"component":"worker"`) {
		t.Fatalf("普通属性丢失: %s", line)
	}
}
