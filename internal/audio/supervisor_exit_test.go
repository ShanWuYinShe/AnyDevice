package audio

import (
	"testing"
	"time"
)

// TestStopSupervisorTimesOutWhenLoopStuck 锁定「监督循环卡住时 StopSupervisor
// 不会永久阻塞」这一契约。
//
// 原实现是裸等 <-e.supExited：若 supervise 正卡在阻塞的设备初始化里（关机时
// 完全可能），关窗流程会一直挂着，用户只能强杀进程。
func TestStopSupervisorTimesOutWhenLoopStuck(t *testing.T) {
	old := supervisorExitTimeout
	supervisorExitTimeout = 50 * time.Millisecond
	defer func() { supervisorExitTimeout = old }()

	e := &Engine{}
	e.supStarted.Store(true)
	e.supDone = make(chan struct{})
	e.supExited = make(chan struct{}) // 永不关闭，模拟监督循环卡住

	done := make(chan struct{})
	go func() {
		e.StopSupervisor()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("StopSupervisor 在监督循环不退出时永久阻塞——超时兜底失效")
	}
}
