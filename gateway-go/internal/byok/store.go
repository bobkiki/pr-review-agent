package byok

import (
	"sync"
	"time"
)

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
