package byok

import (
	"testing"
	"time"
)

func TestStorePopOnceAndExpire(t *testing.T) {
	s := NewStore(time.Minute)
	s.Put(1, Credential{APIKey: "k1", BaseURL: "https://example.com/v1"})
	if s.Len() != 1 {
		t.Fatalf("Len=%d", s.Len())
	}
	cred, ok := s.Pop(1)
	if !ok || cred.APIKey != "k1" || cred.BaseURL != "https://example.com/v1" {
		t.Fatalf("Pop 异常: %+v ok=%v", cred, ok)
	}
	if _, ok := s.Pop(1); ok {
		t.Fatal("凭证应为一次性，取出后即删除")
	}

	s2 := NewStore(30 * time.Millisecond)
	s2.Put(2, Credential{APIKey: "k2"})
	time.Sleep(60 * time.Millisecond)
	if _, ok := s2.Pop(2); ok {
		t.Fatal("过期凭证应被清理")
	}
}

func TestValidateBaseURLBlocksSSRF(t *testing.T) {
	allowed := []string{
		"",
		"https://api.deepseek.com/v1",
		"https://example.com/v1",
		"https://dashscope.aliyuncs.com/compatible-mode/v1",
	}
	for _, u := range allowed {
		if err := ValidateBaseURL(u); err != nil {
			t.Fatalf("合法 BaseURL %q 不应被拦截: %v", u, err)
		}
	}

	blocked := []string{
		"http://api.deepseek.com/v1",
		"http://169.254.169.254/latest/meta-data/",
		"https://169.254.169.254/latest/meta-data/",
		"https://127.0.0.1:8080/v1",
		"https://[::1]:8080/v1",
		"https://10.0.0.8/v1",
		"https://172.18.0.3:50051/v1",
		"https://192.168.1.10/v1",
		"https://localhost:11434/v1",
		"https://gateway:8080/v1",
		"https://postgres:5432",
		"https://svc.internal/v1",
		"https://user:secret@example.com/v1",
	}
	for _, u := range blocked {
		if err := ValidateBaseURL(u); err == nil {
			t.Fatalf("危险 BaseURL %q 应被 SSRF 策略拦截", u)
		}
	}
}
