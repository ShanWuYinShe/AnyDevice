package util

import (
	"testing"
	"time"
)

// TestRecoverGoroutine 验证「长驻 goroutine panic 被隔离、进程不崩」这一契约。
//
// 若 RecoverGoroutine 失效，panic 会直接终止测试进程（整个包 FAIL 且无正常
// 断言输出）——所以这个测试本身就是判据，不需要额外断言语义。
func TestRecoverGoroutine(t *testing.T) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer RecoverGoroutine("test.panic")
		panic("boom")
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("panic 后 goroutine 未按预期退出")
	}
}

// TestRecoverGoroutineNoPanic 确认正常返回时不会误判、也不影响返回值路径。
func TestRecoverGoroutineNoPanic(t *testing.T) {
	func() {
		defer RecoverGoroutine("test.normal")
	}()
}
