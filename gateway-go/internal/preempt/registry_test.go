package preempt

import (
	"context"
	"testing"
)

func TestRegistryRegisterCancelUnregister(t *testing.T) {
	r := NewRegistry()
	key := Key("owner/repo", 1)

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	r.Register(key, 101, cancel1)

	// 同 key 新任务覆盖旧句柄
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	r.Register(key, 102, cancel2)

	// 旧任务 Unregister 不应删除新任务
	r.Unregister(key, 101)
	if id, ok := r.Cancel(key); !ok || id != 102 {
		t.Fatalf("Cancel()=(%d,%v), want (102,true)", id, ok)
	}
	if ctx2.Err() == nil {
		t.Fatal("新任务应被取消")
	}
	if ctx1.Err() != nil {
		t.Fatal("旧任务不应被取消")
	}
	if _, ok := r.Cancel(key); ok {
		t.Fatal("重复 Cancel 应返回 false")
	}
}
