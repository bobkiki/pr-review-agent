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
