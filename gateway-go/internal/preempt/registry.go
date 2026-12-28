package preempt

import (
	"context"
	"fmt"
	"sync"
)

// Key 生成 repo_full_name + pr_number 的活跃任务键。
func Key(repoFullName string, prNumber int) string {
	return fmt.Sprintf("%s#%d", repoFullName, prNumber)
}

type entry struct {
	taskID uint64
	cancel context.CancelFunc
}

// Registry 维护同一 PR 当前活跃任务的取消句柄（进程内）。
type Registry struct {
	mu     sync.Mutex
	active map[string]*entry
}

func NewRegistry() *Registry {
	return &Registry{active: make(map[string]*entry)}
}

// Register 注册活跃任务；同一 key 的新任务会覆盖旧句柄。
func (r *Registry) Register(key string, taskID uint64, cancel context.CancelFunc) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.active[key] = &entry{taskID: taskID, cancel: cancel}
}

// Unregister 仅当 key 上仍是该任务时移除，避免误删后来注册的新任务。
func (r *Registry) Unregister(key string, taskID uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.active[key]; ok && e.taskID == taskID {
		delete(r.active, key)
	}
}

// Cancel 取消 key 上当前活跃任务，返回被取消的任务 ID。
func (r *Registry) Cancel(key string) (uint64, bool) {
	r.mu.Lock()
	e, ok := r.active[key]
	if ok {
		delete(r.active, key)
	}
	r.mu.Unlock()
	if !ok {
		return 0, false
	}
	e.cancel()
	return e.taskID, true
}
