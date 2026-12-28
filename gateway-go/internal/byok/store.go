package byok

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
)

// ErrUnsafeBaseURL 表示用户传入的 BYOK BaseURL 不符合安全策略（防 SSRF）。
var ErrUnsafeBaseURL = errors.New("unsafe byok_base_url")

// ValidateBaseURL 校验用户自定义 BYOK BaseURL，阻止访问非 HTTPS、内网服务、环回地址与云元数据端点。
func ValidateBaseURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%w: URL 格式非法", ErrUnsafeBaseURL)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("%w: 仅允许 https:// 协议", ErrUnsafeBaseURL)
	}
	if u.User != nil {
		return fmt.Errorf("%w: 禁止在 URL 中内嵌账号密码", ErrUnsafeBaseURL)
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return fmt.Errorf("%w: 缺少主机名", ErrUnsafeBaseURL)
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return fmt.Errorf("%w: 禁止访问本地或内网域名", ErrUnsafeBaseURL)
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		addr = addr.Unmap()
		if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() ||
			addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
			return fmt.Errorf("%w: 禁止访问私网、环回或元数据 IP 地址", ErrUnsafeBaseURL)
		}
		return nil
	}
	// 拦截 Docker 内部单标签容器主机名（如 https://caddy、https://gateway、https://postgres）
	if !strings.Contains(host, ".") {
		return fmt.Errorf("%w: 主机名必须是合法公网域名", ErrUnsafeBaseURL)
	}
	return nil
}

// Credential 用户临时提供的 LLM 凭证，仅在内存中短暂保存，绝不落库或写日志。
type Credential struct {
	APIKey  string
	BaseURL string
}

type entry struct {
	cred    Credential
	expires time.Time
}

// Store 进程内一次性凭证仓库：Worker 取出即删除，并带 TTL 兜底清理。
type Store struct {
	mu    sync.Mutex
	items map[uint64]entry
	ttl   time.Duration
}

func NewStore(ttl time.Duration) *Store {
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	return &Store{items: make(map[uint64]entry), ttl: ttl}
}

func (s *Store) Put(taskID uint64, cred Credential) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	s.purgeLocked(now)
	s.items[taskID] = entry{cred: cred, expires: now.Add(s.ttl)}
}

func (s *Store) Pop(taskID uint64) (Credential, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	s.purgeLocked(now)
	e, ok := s.items[taskID]
	if !ok {
		return Credential{}, false
	}
	delete(s.items, taskID)
	return e.cred, true
}

func (s *Store) Delete(taskID uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.items, taskID)
}

func (s *Store) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeLocked(time.Now())
	return len(s.items)
}

func (s *Store) purgeLocked(now time.Time) {
	for id, e := range s.items {
		if now.After(e.expires) {
			delete(s.items, id)
		}
	}
}
