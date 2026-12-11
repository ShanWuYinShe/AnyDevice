//go:build windows

package mouse

import (
	"context"
	"runtime"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"any_device/internal/util"
)

var (
	user32                  = syscall.NewLazyDLL("user32.dll")
	kernel32                = syscall.NewLazyDLL("kernel32.dll")
	procGetCursorPos        = user32.NewProc("GetCursorPos")
	procGetSystemMetrics    = user32.NewProc("GetSystemMetrics")
	procGetAsyncKeyState    = user32.NewProc("GetAsyncKeyState")
	procSetCursorPos        = user32.NewProc("SetCursorPos")
	procSendInput           = user32.NewProc("SendInput")
	procSetWindowsHookExW   = user32.NewProc("SetWindowsHookExW")
	procUnhookWindowsHookEx = user32.NewProc("UnhookWindowsHookEx")
	procCallNextHookEx      = user32.NewProc("CallNextHookEx")
	procGetMessageW         = user32.NewProc("GetMessageW")
	procPostThreadMessageW  = user32.NewProc("PostThreadMessageW")
	procGetModuleHandleW    = kernel32.NewProc("GetModuleHandleW")
	procGetCurrentThreadId  = kernel32.NewProc("GetCurrentThreadId")
)

const (
	mOUSEEVENTF_MOVE       = 0x0001
	mOUSEEVENTF_LEFTDOWN   = 0x0002
	mOUSEEVENTF_LEFTUP     = 0x0004
	mOUSEEVENTF_RIGHTDOWN  = 0x0008
	mOUSEEVENTF_RIGHTUP    = 0x0010
	mOUSEEVENTF_MIDDLEDOWN = 0x0020
	mOUSEEVENTF_MIDDLEUP   = 0x0040
	mOUSEEVENTF_WHEEL      = 0x0800
	wH_MOUSE_LL            = 14
	llmhfInjected          = 0x1 // 低级钩子标记：该事件由本进程注入（防回环）
	wM_QUIT                = 0x0012
	inputMouse             = 0 // SendInput 的鼠标事件类型
)

// SendInput 的鼠标输入结构（x64 布局）
type mouseInput struct {
	Dx          int32
	Dy          int32
	MouseData   uint32
	Dwflags     uint32
	Time        uint32
	Dwextrainfo uintptr
}

type hardwareInput struct {
	Umsg   uint32
	Wparam uint16
	Lparam uint16
}

type sendInputRec struct {
	Type  uint32
	Union struct {
		Mi mouseInput
		Hi hardwareInput
	}
}

type point struct {
	X, Y int32
}

type msllhookstruct struct {
	Pt        point
	MouseData uint32
	Flags     uint32
	Time      uint32
	ExtraInfo uintptr
}

var (
	// msEventCh 用 atomic.Pointer：按需启停 Stop→Start 时旧钩子线程可能仍在
	// 投递事件，直接读写包级 chan 变量是数据竞争。
	msEventCh     atomic.Pointer[chan MouseEvent]
	msHookProcRef = syscall.NewCallback(msHookProc) // 包级持有，防止回调被 GC 回收
	msHookHandle  uintptr
)

// msHookProc 低级鼠标钩子回调：只做注入过滤 + 非阻塞投递。
func msHookProc(code int32, wParam uintptr, lParam uintptr) (rc uintptr) {
	defer func() {
		if r := recover(); r != nil {
			util.Logf("[鼠标捕获] 钩子回调异常: %v\n", r)
			rc = 0
		}
	}()
	// 最快路径：无订阅者时除转发给下一个钩子外什么都不做。钩子只在有订阅者
	// 时安装，这里覆盖「订阅刚归零、钩子尚未卸载」的宽限期。
	if code >= 0 && atomic.LoadInt64(&activeSubs) > 0 {
		ms := (*msllhookstruct)(unsafe.Pointer(lParam))
		// 过滤注入事件，防止捕获/注入无限回环
		if ms.Flags&llmhfInjected == 0 {
			if ch := msEventCh.Load(); ch != nil {
				evt := MouseEvent{
					Type:      "mouse",
					RawX:      int(ms.Pt.X),
					RawY:      int(ms.Pt.Y),
					Timestamp: time.Now().UnixMilli(),
				}
				switch wParam {
				case 0x0200: // WM_MOUSEMOVE
					evt.Action = "move"
				case 0x0201: // WM_LBUTTONDOWN
					evt.Action, evt.LeftDown, evt.Button = "down", true, "left"
				case 0x0202: // WM_LBUTTONUP
					evt.Action, evt.Button = "up", "left"
				case 0x0204: // WM_RBUTTONDOWN
					evt.Action, evt.RightDown, evt.Button = "down", true, "right"
				case 0x0205: // WM_RBUTTONUP
					evt.Action, evt.Button = "up", "right"
				case 0x0206: // WM_MBUTTONDOWN
					evt.Action, evt.MiddleDown, evt.Button = "down", true, "middle"
				case 0x0207: // WM_MBUTTONUP
					evt.Action, evt.Button = "up", "middle"
				case 0x020A: // WM_MOUSEWHEEL
					evt.Action = "wheel"
					// mouseData 高 16 位为有符号滚轮增量（正 = 向上）
					evt.WheelDelta = int(int16(uint16(ms.MouseData >> 16)))
					// 单位 = notch（120/格；精度触控板可能是 1/40 等细分值，单位相同）
					evt.WheelUnit = WheelUnitNotch
				default:
					ret, _, _ := procCallNextHookEx.Call(msHookHandle, uintptr(code), wParam, lParam)
					return ret
				}
				select {
				case *ch <- evt:
				default:
				}
			}
		}
	}
	ret, _, _ := procCallNextHookEx.Call(msHookHandle, uintptr(code), wParam, lParam)
	return ret
}

const wM_MOUSEMOVE_ = 0x0200
const wM_RBUTTONDOWN_ = 0x0204
const wM_RBUTTONUP_ = 0x0205
const wM_MBUTTONDOWN_ = 0x0206
const wM_MBUTTONUP_ = 0x0207
const wM_MOUSEWHEEL_ = 0x020A

// GetSystemMetrics 虚拟桌面度量索引。核实来源：本机 mingw-w64 头文件
// winuser.h（toolchain-x86_64/.../include/winuser.h）grep 确认：
// SM_XVIRTUALSCREEN 76、SM_YVIRTUALSCREEN 77、SM_CXVIRTUALSCREEN 78、
// SM_CYVIRTUALSCREEN 79（与微软 GetSystemMetrics 文档一致）。主屏索引为
// SM_CXSCREEN 0 / SM_CYSCREEN 1（同文件 3072-3073 行），仅主屏、不可用于多屏。
const (
	smXVirtualScreen  = 76 // SM_XVIRTUALSCREEN：虚拟桌面左上角 X（可为负）
	smYVirtualScreen  = 77 // SM_YVIRTUALSCREEN：虚拟桌面左上角 Y（可为负）
	smCXVirtualScreen = 78 // SM_CXVIRTUALSCREEN：虚拟桌面总宽
	smCYVirtualScreen = 79 // SM_CYVIRTUALSCREEN：虚拟桌面总高
)

func getScreenSize() (int, int) {
	w, _, _ := procGetSystemMetrics.Call(0) // SM_CXSCREEN
	h, _, _ := procGetSystemMetrics.Call(1) // SM_CYSCREEN
	return int(w), int(h)
}

// queryVirtualBounds 平台真查：取虚拟桌面包围盒（全部显示器并集）：坐标与 GetCursorPos /
// 低级钩子同一全局坐标系（副屏在主屏左/上时原点可为负）。取数失败返回零值
// bounds，由上层按非法 bounds 保守处理（不伪造原点）。
// 本函数仅由 virtual_bounds.go 的 getVirtualBounds 缓存层调用，勿在事件路径直调。
func queryVirtualBounds() DisplayBounds {
	x, _, _ := procGetSystemMetrics.Call(smXVirtualScreen)
	y, _, _ := procGetSystemMetrics.Call(smYVirtualScreen)
	w, _, _ := procGetSystemMetrics.Call(smCXVirtualScreen)
	h, _, _ := procGetSystemMetrics.Call(smCYVirtualScreen)
	return DisplayBounds{X: float64(int32(x)), Y: float64(int32(y)), W: float64(int32(w)), H: float64(int32(h))}
}

func getCursor() (int, int, bool, bool, bool) {
	var pt point
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))

	lBtn, _, _ := procGetAsyncKeyState.Call(1)
	rBtn, _, _ := procGetAsyncKeyState.Call(2)
	mBtn, _, _ := procGetAsyncKeyState.Call(4)

	lDown := (lBtn & 0x8000) != 0
	rDown := (rBtn & 0x8000) != 0
	mDown := (mBtn & 0x8000) != 0

	return int(pt.X), int(pt.Y), lDown, rDown, mDown
}

// runEventCapture 以 WH_MOUSE_LL 低级钩子事件驱动捕获鼠标：
// 移动合并到 ~60Hz 发送，按下/抬起/滚轮即时发送（过滤注入事件防回环）。
// 系统 API 解析失败时回退轮询模式；钩子全程 recover 防护。
func runEventCapture(ctx context.Context, emit func(MouseEvent)) bool {
	defer func() {
		if r := recover(); r != nil {
			util.Logf("[鼠标捕获] 事件钩子异常退出，已回退轮询模式: %v\n", r)
		}
	}()
	for _, p := range []*syscall.LazyProc{procSetWindowsHookExW, procUnhookWindowsHookEx, procCallNextHookEx, procGetMessageW, procPostThreadMessageW, procGetModuleHandleW, procGetCurrentThreadId} {
		if err := p.Find(); err != nil {
			util.Logf("[鼠标捕获] 系统 API 不可用 (%v)，回退轮询模式\n", err)
			return false
		}
	}
	events := make(chan MouseEvent, 512)
	msEventCh.Store(&events)
	installed := make(chan bool, 1)
	hookExited := make(chan struct{})
	var hookTID uint32 // 本钩子线程 id（局部保存：避免重启时全局变量被新钩子覆盖）

	go func() {
		defer close(hookExited)
		// 低级钩子要求常驻消息循环，必须独占 OS 线程
		runtime.LockOSThread()
		// 与 darwin 实现对称：线程独占必须配对释放，否则按需启停反复安装/卸载
		// 钩子时会把 OS 线程一路钉死（goroutine 退出后线程无法回收）
		defer runtime.UnlockOSThread()
		mod, _, _ := procGetModuleHandleW.Call(0)
		hhk, _, _ := procSetWindowsHookExW.Call(
			wH_MOUSE_LL, msHookProcRef, mod, 0)
		if hhk == 0 {
			installed <- false
			return
		}
		msHookHandle = hhk
		tid, _, _ := procGetCurrentThreadId.Call()
		hookTID = uint32(tid)
		installed <- true

		var msg [7]uintptr
		for {
			ret, _, _ := procGetMessageW.Call(
				uintptr(unsafe.Pointer(&msg[0])), 0, 0, 0)
			if ret == 0 || ret == ^uintptr(0) {
				break
			}
		}
		procUnhookWindowsHookEx.Call(hhk)
	}()

	// waitHookExit 等待钩子线程真正执行完 UnhookWindowsHookEx 再返回：
	// 按需启停会在 Stop 后再次 Start，旧钩子未卸载就装新钩子会让全局钩子
	// 链出现重复项、且旧线程可能把 WM_QUIT 投给新线程。
	waitHookExit := func() {
		select {
		case <-hookExited:
		case <-time.After(2 * time.Second):
			util.Logf("[鼠标捕获] 钩子线程卸载超时（继续，避免卡死退出路径）")
		}
	}

	select {
	case ok := <-installed:
		if !ok {
			return false
		}
		util.Logf("[鼠标捕获] 系统级鼠标钩子已安装（事件驱动捕获）")
	case <-ctx.Done():
		// 早停窗口：钩子 goroutine 可能仍在安装流程中，必须等它的 installed
		// 结果——若已安装成功，补发 WM_QUIT 让其退出 GetMessageW 并执行
		// UnhookWindowsHookEx；否则 WH_MOUSE_LL 系统级钩子泄漏到进程退出
		// （期间全系统鼠标事件都过一遍僵尸钩子，2026-10-24 审查发现）。
		ok := <-installed
		if ok && hookTID != 0 {
			procPostThreadMessageW.Call(uintptr(hookTID), wM_QUIT, 0, 0)
			waitHookExit()
		}
		return true
	}

	go func() {
		<-ctx.Done()
		if hookTID != 0 {
			procPostThreadMessageW.Call(uintptr(hookTID), wM_QUIT, 0, 0)
		}
	}()

	var pending *MouseEvent
	ticker := time.NewTicker(16 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			waitHookExit()
			return true
		case evt := <-events:
			switch evt.Action {
			case "move":
				cp := evt
				pending = &cp
			case "down", "up", "wheel":
				// 钩子回调只填 RawX/RawY：按下/抬起/滚轮即时发送前同样要补全
				// 归一化坐标，否则接收端把落点当成 (0,0)（点击跑到屏幕左上角）
				pending = nil
				fillMouseEventGeometry(&evt, getVirtualBounds())
				emit(evt)
			default:
				emit(evt)
			}
		case <-ticker.C:
			if pending != nil {
				fillMouseEventGeometry(pending, getVirtualBounds())
				emit(*pending)
				pending = nil
			}
		}
	}
}

// SimulateMove moves the host cursor relatively by dx and dy.
func SimulateMove(dx, dy int) {
	sendMouseButton(mOUSEEVENTF_MOVE, int32(dx), int32(dy), 0)
}

// SimulateAbsolute moves the host cursor to normalized coordinates (0.0 ~ 1.0)
// interpreted over the local virtual desktop (all displays; origin may be negative).
// 虚拟 bounds 不可用时回退主屏语义（SimulateAbsolutePrimary），与改前行为一致。
func SimulateAbsolute(normX, normY float64) {
	b := getVirtualBounds()
	if !b.valid() {
		SimulateAbsolutePrimary(normX, normY)
		return
	}
	rawX, rawY := denormalizeFromVirtual(normX, normY, b)
	// SetCursorPos 的参数为 int：经 int32 截断传入，低 32 位即补码坐标，
	// 负坐标（副屏在主屏左侧时）可达虚拟桌面左界。
	procSetCursorPos.Call(uintptr(int32(rawX)), uintptr(int32(rawY)))
}

// SimulateAbsolutePrimary moves the host cursor to normalized coordinates (0.0 ~ 1.0)
// interpreted over the primary monitor only (legacy peer semantics, pre-virtual-desktop behavior).
func SimulateAbsolutePrimary(normX, normY float64) {
	w, h := getScreenSize()
	targetX := int(normX * float64(w))
	targetY := int(normY * float64(h))
	procSetCursorPos.Call(uintptr(targetX), uintptr(targetY))
}

// SimulateButton triggers mouse button press or release (SendInput).
func SimulateButton(btn string, down bool) {
	var flag uint32
	switch btn {
	case "left":
		if down {
			flag = mOUSEEVENTF_LEFTDOWN
		} else {
			flag = mOUSEEVENTF_LEFTUP
		}
	case "right":
		if down {
			flag = mOUSEEVENTF_RIGHTDOWN
		} else {
			flag = mOUSEEVENTF_RIGHTUP
		}
	case "middle":
		if down {
			flag = mOUSEEVENTF_MIDDLEDOWN
		} else {
			flag = mOUSEEVENTF_MIDDLEUP
		}
	}
	if flag != 0 {
		sendMouseButton(flag, 0, 0, 0)
	}
}

// SimulateScroll triggers mouse wheel vertical scrolling (SendInput).
func SimulateScroll(dy int) {
	// dy 已是本机注入单位（120/格，含高精度细分值），跨平台换算见 WheelDeltaForLocal
	sendMouseButton(mOUSEEVENTF_WHEEL, 0, 0, uint32(dy))
}

// sendMouseButton 通过 SendInput 注入鼠标事件（keybd_event/mouse_event 已过时）。
func sendMouseButton(flags uint32, dx, dy int32, wheelData uint32) {
	var in sendInputRec
	in.Type = inputMouse
	in.Union.Mi = mouseInput{
		Dx:        dx,
		Dy:        dy,
		MouseData: wheelData,
		Dwflags:   flags,
	}
	procSendInput.Call(1, uintptr(unsafe.Pointer(&in)), unsafe.Sizeof(in))
}

// ReleaseAllButtons 保险性抬起全部鼠标按钮（对端连接断开时防卡键）。
func ReleaseAllButtons() {
	sendMouseButton(mOUSEEVENTF_LEFTUP, 0, 0, 0)
	sendMouseButton(mOUSEEVENTF_RIGHTUP, 0, 0, 0)
	sendMouseButton(mOUSEEVENTF_MIDDLEUP, 0, 0, 0)
}
