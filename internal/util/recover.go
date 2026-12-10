package util

import (
	"runtime/debug"
)

// RecoverGoroutine 用于长驻后台 goroutine 的入口，形如：
//
//	go func() {
//		defer util.RecoverGoroutine("hub.Run")
//		...
//	}()
//
// 为什么需要它：Go 里任何一个 goroutine panic 都会带走整个进程。本项目是
// 桌面应用——hub 或音频编码循环里一次未预料的 panic，会让整个窗口闪退、正在
// 同步的键鼠与音频一并中断，而且用户拿不到任何可诊断的信息（GUI 无控制台）。
//
// 语义边界（刻意保守）：只记日志（含堆栈）并让该 goroutine 退出，不做重启。
// 重启需要各组件事先维护「这次运行走到哪一步」的状态，贸然重入可能比退出更糟；
// 先把「整进程闪退」降级为「单一通道失效 + 有日志可查」，重启留给后续按需设计。
// 调用方在 recover 之后不会继续执行，defer 已登记的清理照常运行。
func RecoverGoroutine(component string) {
	if r := recover(); r != nil {
		Logf("[panic] %s 崩溃，已隔离该 goroutine（进程继续运行）: %v\n%s", component, r, debug.Stack())
	}
}

// RecoverGoroutineFn 是 RecoverGoroutine 的可 defer 形式，便于与其它 defer
// 并列书写：defer util.RecoverGoroutineFn("hub.Run")()
func RecoverGoroutineFn(component string) func() {
	return func() { RecoverGoroutine(component) }
}
