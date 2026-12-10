package audio

import (
	"sync"
	"testing"
	"time"
)

// newTestToneEngine 造一个「Start 会立刻成功」的引擎：ModeTestTone 走的是
// startTestTone 分支，不需要真实音频设备，所以能在 CI/无头环境里确定性地
// 反复启停（未设 ANY_DEVICE_TEST_TONE 时它只打一行日志就返回）。
func newTestToneEngine() *Engine {
	return NewEngine(KindSystem, ModeTestTone, -1, func([]byte) {})
}

// TestStopWaitsEncodeLoopExit 锁定「Stop 返回时编码 goroutine 一定已退出」这一契约。
//
// 原实现只 close(encDone) 就往下销毁编码器，注释却写着「编码 goroutine 已退出」；
// 快速 Stop→Start 时旧 goroutine 仍可能在排空途中，用新一代编码器编码积压帧。
func TestStopWaitsEncodeLoopExit(t *testing.T) {
	e := newTestToneEngine()
	if err := e.Start(); err != nil {
		t.Fatalf("Start 失败: %v", err)
	}

	e.lifecycleMu.Lock()
	exited := e.encExited
	e.lifecycleMu.Unlock()
	if exited == nil {
		t.Fatal("Start 之后 encExited 不应为 nil")
	}

	e.Stop()

	select {
	case <-exited:
	default:
		t.Fatal("Stop 已返回，但 encodeLoop 仍在运行——销毁编码器等操作会与它竞争")
	}
}

// TestStartStopConcurrentNoPanic 覆盖并发启停：
//
// 原实现 Start 完全不取锁，只靠 isRunning 的 CAS 表达状态。Stop 落在
// 「CAS 之后、encQueue/encDone 赋值之前」时会 close 到 nil 通道（panic:
// close of nil channel）；落在赋值之后则可能关掉新一代通道。加 lifecycleMu
// 串行化后这里必须稳定通过。
func TestStartStopConcurrentNoPanic(t *testing.T) {
	e := newTestToneEngine()

	const rounds = 200
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		for i := 0; i < rounds; i++ {
			if err := e.Start(); err != nil {
				t.Errorf("Start 失败: %v", err)
				return
			}
		}
	}()

	go func() {
		defer wg.Done()
		for i := 0; i < rounds; i++ {
			e.Stop()
		}
	}()

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("并发启停在 30s 内未收敛")
	}

	e.Stop() // 收尾：确保最终处于停止状态
}
