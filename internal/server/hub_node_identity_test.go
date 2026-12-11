package server

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestSetNodeIdentityHandlerLoad 顺序验证原子语义：未设置时 Load 为 nil、
// 设置后 Load 到同一回调且能调用、设回 nil 后 Load 再为 nil。
func TestSetNodeIdentityHandlerLoad(t *testing.T) {
	h := NewHub(func(a, b, m, k int) {})
	if fn := h.onNodeIdentity.Load(); fn != nil {
		t.Fatal("未设置回调时 Load 应为 nil")
	}

	calls := 0
	var gotIP, gotID, gotName string
	h.SetNodeIdentityHandler(func(remoteIP, nodeID, nodeName string) {
		calls++
		gotIP, gotID, gotName = remoteIP, nodeID, nodeName
	})
	fn := h.onNodeIdentity.Load()
	if fn == nil {
		t.Fatal("设置回调后 Load 不应为 nil")
	}
	(*fn)("192.0.2.1", "node1", "测试机")
	if calls != 1 || gotIP != "192.0.2.1" || gotID != "node1" || gotName != "测试机" {
		t.Fatalf("回调调用异常: calls=%d ip=%q id=%q name=%q", calls, gotIP, gotID, gotName)
	}

	h.SetNodeIdentityHandler(nil)
	if fn := h.onNodeIdentity.Load(); fn != nil {
		t.Fatal("设回 nil 后 Load 应为 nil")
	}
}

// TestOnNodeIdentityConcurrentSetLoad 并发验证：写者反复 SetNodeIdentityHandler
// （含 nil 切换），多个读者 goroutine 用与 readPump 相同的 Load-判空-调用
// 用法读取。配合 -race 必须无 DATA RACE。测试固定跑 300ms，短且可重复。
func TestOnNodeIdentityConcurrentSetLoad(t *testing.T) {
	h := NewHub(func(a, b, m, k int) {})
	var calls atomic.Int64
	handler := func(remoteIP, nodeID, nodeName string) {
		calls.Add(1)
	}
	h.SetNodeIdentityHandler(handler)

	stop := make(chan struct{})
	var wg sync.WaitGroup

	// 写者：反复设置 / 清除回调。
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				h.SetNodeIdentityHandler(handler)
				h.SetNodeIdentityHandler(nil)
			}
		}
	}()

	// 读者：多 goroutine Load 并调用（复刻 readPump 的用法）。
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					if fn := h.onNodeIdentity.Load(); fn != nil {
						(*fn)("192.0.2.1", "node1", "name")
					}
				}
			}
		}()
	}

	time.Sleep(300 * time.Millisecond)
	close(stop)
	wg.Wait()

	if calls.Load() == 0 {
		t.Fatal("并发期间回调从未被调用")
	}
}
