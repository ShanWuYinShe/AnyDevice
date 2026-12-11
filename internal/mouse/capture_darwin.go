//go:build darwin

package mouse

/*
#cgo LDFLAGS: -framework CoreGraphics -framework CoreFoundation
#include <CoreGraphics/CoreGraphics.h>
#include <pthread.h>

// 本应用注入事件的标记（kCGEventSourceUserData），事件钩子据此过滤，
// 防止“注入 → 自己捕获 → 再转发 → 再注入”的无限回环。
#define ANYD_INJECTED_MAGIC 0x414E5944

extern CGEventRef msTapCallback(CGEventTapProxy proxy, CGEventType type, CGEventRef event, void* refcon);

static CFMachPortRef msTapPort = NULL;
static CFRunLoopSourceRef msTapSource = NULL;
static CFRunLoopRef msTapLoop = NULL;

// tap 全局状态的互斥锁：install（调用方线程）、halt（任意线程）、
// reenable（runloop 回调线程）会并发触碰这些指针；完整的资源释放（stop）
// 只在 runloop 线程自身执行，杜绝跨线程 CFRelease 与在途回调的竞争
// （此前三处并发 stop 曾实测双重释放崩溃，2026-10-24）。
static pthread_mutex_t msTapMutex = PTHREAD_MUTEX_INITIALIZER;

// msTapInstall 安装会话级只听鼠标钩子（移动/按下/抬起/滚轮）。
// 未授予「辅助功能」权限时 CGEventTapCreate 返回 NULL（返回 0 → 回退轮询）。
static int msTapInstall(void) {
    pthread_mutex_lock(&msTapMutex);
    CGEventMask mask = CGEventMaskBit(kCGEventMouseMoved)
                     | CGEventMaskBit(kCGEventLeftMouseDown)
                     | CGEventMaskBit(kCGEventLeftMouseUp)
                     | CGEventMaskBit(kCGEventRightMouseDown)
                     | CGEventMaskBit(kCGEventRightMouseUp)
                     | CGEventMaskBit(kCGEventOtherMouseDown)
                     | CGEventMaskBit(kCGEventOtherMouseUp)
                     | CGEventMaskBit(kCGEventLeftMouseDragged)
                     | CGEventMaskBit(kCGEventRightMouseDragged)
                     | CGEventMaskBit(kCGEventOtherMouseDragged)
                     | CGEventMaskBit(kCGEventScrollWheel);
    msTapPort = CGEventTapCreate(kCGSessionEventTap, kCGHeadInsertEventTap,
                                 kCGEventTapOptionListenOnly, mask, msTapCallback, NULL);
    if (!msTapPort) { pthread_mutex_unlock(&msTapMutex); return 0; }
    msTapSource = CFMachPortCreateRunLoopSource(NULL, msTapPort, 0);
    msTapLoop = CFRunLoopGetCurrent();
    CFRunLoopAddSource(msTapLoop, msTapSource, kCFRunLoopDefaultMode);
    CGEventTapEnable(msTapPort, true);
    pthread_mutex_unlock(&msTapMutex);
    return 1;
}

static void msTapRun(void) {
    CFRunLoopRun();
}

// msTapStop 完整清理（remove source / release / stop loop）。
// 只允许 runloop 线程在 msTapRun 返回后调用：跨线程 CFRelease 可能与
// 在途回调竞争导致过度释放崩溃（2026-10-24 审查实测 SIGTRAP 复现）。
static void msTapStop(void) {
    pthread_mutex_lock(&msTapMutex);
    if (msTapSource) {
        CFRunLoopRemoveSource(msTapLoop, msTapSource, kCFRunLoopDefaultMode);
        CFRelease(msTapSource);
        msTapSource = NULL;
    }
    if (msTapPort) {
        CFRelease(msTapPort);
        msTapPort = NULL;
    }
    if (msTapLoop) {
        CFRunLoopStop(msTapLoop);
        msTapLoop = NULL;
    }
    pthread_mutex_unlock(&msTapMutex);
}

// msTapHalt 仅请求 runloop 退出、不释放任何资源，任意线程可安全调用；
// 完整清理交给 runloop 线程自己的 msTapStop。
static void msTapHalt(void) {
    pthread_mutex_lock(&msTapMutex);
    if (msTapLoop) {
        CFRunLoopStop(msTapLoop);
    }
    pthread_mutex_unlock(&msTapMutex);
}

static void msTapReenable(void) {
    pthread_mutex_lock(&msTapMutex);
    if (msTapPort) {
        CGEventTapEnable(msTapPort, true);
    }
    pthread_mutex_unlock(&msTapMutex);
}

static void get_mouse_info(double* x, double* y, int* lDown, int* rDown, int* mDown) {
    CGEventRef event = CGEventCreate(NULL);
    if (event) {
        CGPoint point = CGEventGetLocation(event);
        *x = point.x;
        *y = point.y;
        CFRelease(event);
    }
    *lDown = CGEventSourceButtonState(kCGEventSourceStateCombinedSessionState, kCGMouseButtonLeft);
    *rDown = CGEventSourceButtonState(kCGEventSourceStateCombinedSessionState, kCGMouseButtonRight);
    *mDown = CGEventSourceButtonState(kCGEventSourceStateCombinedSessionState, kCGMouseButtonCenter);
}

static void get_main_display_bounds(double* w, double* h) {
    CGRect bounds = CGDisplayBounds(CGMainDisplayID());
    *w = bounds.size.width;
    *h = bounds.size.height;
}

// 虚拟桌面 bounds：全部活动显示器 CGDisplayBounds 的并集。
// API 与坐标系核实（SDK CoreGraphics 头文件注释）：CGDirectDisplay.h 中
// CGGetActiveDisplayList「Return a list of active displays」、CGDisplayBounds
// 「Return the screen size and screen origin in global coordinates」；
// CGEvent.h 中 CGEventGetLocation 返回同一 global display coordinates
// （与 CGEventGetUnflippedLocation 的 lower-left 坐标系相对），故 RawX/RawY
// 与该并集原点同系，可直接相减归一化。主屏在 global coordinates 中原点为
// (0,0)，单屏时并集即主屏 bounds，归一化/反归一化与改前 w/h 路径逐值一致。
// 显示器数上限 32，超出截断（并集只覆盖前 32 台，实际桌面远小于此）。
// 取数失败时四值清零，交由 Go 层按非法 bounds 保守处理。
static void get_virtual_display_bounds(double* x, double* y, double* w, double* h) {
    CGDirectDisplayID displays[32];
    uint32_t count = 0;
    if (CGGetActiveDisplayList(32, displays, &count) != 0 || count == 0) {
        *x = 0; *y = 0; *w = 0; *h = 0;
        return;
    }
    CGRect uni = CGDisplayBounds(displays[0]);
    for (uint32_t i = 1; i < count; i++) {
        uni = CGRectUnion(uni, CGDisplayBounds(displays[i]));
    }
    *x = uni.origin.x;
    *y = uni.origin.y;
    *w = uni.size.width;
    *h = uni.size.height;
}

static void sim_mouse_move(int dx, int dy) {
    CGEventRef cur = CGEventCreate(NULL);
    if (!cur) return;
    CGPoint pt = CGEventGetLocation(cur);
    CFRelease(cur);

    pt.x += dx;
    pt.y += dy;

    int lDown = CGEventSourceButtonState(kCGEventSourceStateCombinedSessionState, kCGMouseButtonLeft);
    int rDown = CGEventSourceButtonState(kCGEventSourceStateCombinedSessionState, kCGMouseButtonRight);
    int mDown = CGEventSourceButtonState(kCGEventSourceStateCombinedSessionState, kCGMouseButtonCenter);

    CGEventType t = kCGEventMouseMoved;
    CGMouseButton b = kCGMouseButtonLeft;
    if (lDown) {
        t = kCGEventLeftMouseDragged;
        b = kCGMouseButtonLeft;
    } else if (rDown) {
        t = kCGEventRightMouseDragged;
        b = kCGMouseButtonRight;
    } else if (mDown) {
        t = kCGEventOtherMouseDragged;
        b = kCGMouseButtonCenter;
    }

    CGEventRef move = CGEventCreateMouseEvent(NULL, t, pt, b);
    if (move) {
        CGEventSetIntegerValueField(move, kCGEventSourceUserData, ANYD_INJECTED_MAGIC);
        CGEventPost(kCGHIDEventTap, move);
        CFRelease(move);
    }
}

static void sim_mouse_to(double x, double y) {
    CGPoint pt = CGPointMake(x, y);

    int lDown = CGEventSourceButtonState(kCGEventSourceStateCombinedSessionState, kCGMouseButtonLeft);
    int rDown = CGEventSourceButtonState(kCGEventSourceStateCombinedSessionState, kCGMouseButtonRight);
    int mDown = CGEventSourceButtonState(kCGEventSourceStateCombinedSessionState, kCGMouseButtonCenter);

    CGEventType t = kCGEventMouseMoved;
    CGMouseButton b = kCGMouseButtonLeft;
    if (lDown) {
        t = kCGEventLeftMouseDragged;
        b = kCGMouseButtonLeft;
    } else if (rDown) {
        t = kCGEventRightMouseDragged;
        b = kCGMouseButtonRight;
    } else if (mDown) {
        t = kCGEventOtherMouseDragged;
        b = kCGMouseButtonCenter;
    }

    CGEventRef move = CGEventCreateMouseEvent(NULL, t, pt, b);
    if (move) {
        CGEventSetIntegerValueField(move, kCGEventSourceUserData, ANYD_INJECTED_MAGIC);
        CGEventPost(kCGHIDEventTap, move);
        CFRelease(move);
    }
}

static void sim_mouse_btn(int btn, int down) {
    CGEventRef cur = CGEventCreate(NULL);
    if (!cur) return;
    CGPoint pt = CGEventGetLocation(cur);
    CFRelease(cur);

    CGEventType t = down ? kCGEventLeftMouseDown : kCGEventLeftMouseUp;
    CGMouseButton b = kCGMouseButtonLeft;
    if (btn == 2) {
        t = down ? kCGEventRightMouseDown : kCGEventRightMouseUp;
        b = kCGMouseButtonRight;
    } else if (btn == 3) {
        t = down ? kCGEventOtherMouseDown : kCGEventOtherMouseUp;
        b = kCGMouseButtonCenter;
    }

    CGEventRef ev = CGEventCreateMouseEvent(NULL, t, pt, b);
    if (ev) {
        CGEventSetIntegerValueField(ev, kCGEventSourceUserData, ANYD_INJECTED_MAGIC);
        CGEventPost(kCGHIDEventTap, ev);
        CFRelease(ev);
    }
}

static void sim_mouse_scroll(int dy) {
    CGEventRef scroll = CGEventCreateScrollWheelEvent(NULL, kCGScrollEventUnitLine, 1, dy);
    if (scroll) {
        CGEventSetIntegerValueField(scroll, kCGEventSourceUserData, ANYD_INJECTED_MAGIC);
        CGEventPost(kCGHIDEventTap, scroll);
        CFRelease(scroll);
    }
}
*/
import "C"

import (
	"context"
	"runtime"
	"sync/atomic"
	"time"
	"unsafe"

	"any_device/internal/util"
)

func getScreenSize() (int, int) {
	var w, h C.double
	C.get_main_display_bounds(&w, &h)
	return int(w), int(h)
}

// queryVirtualBounds 平台真查：取虚拟桌面并集 bounds（见前导 get_virtual_display_bounds）；
// 取数失败时 W/H 为 0（非法 bounds），由上层保守处理。
// 本函数仅由 virtual_bounds.go 的 getVirtualBounds 缓存层调用，勿在事件路径直调。
func queryVirtualBounds() DisplayBounds {
	var x, y, w, h C.double
	C.get_virtual_display_bounds(&x, &y, &w, &h)
	return DisplayBounds{X: float64(x), Y: float64(y), W: float64(w), H: float64(h)}
}

func getCursor() (int, int, bool, bool, bool) {
	var x, y C.double
	var lDown, rDown, mDown C.int
	C.get_mouse_info(&x, &y, &lDown, &rDown, &mDown)
	return int(x), int(y), lDown != 0, rDown != 0, mDown != 0
}

func SimulateMove(dx, dy int) {
	C.sim_mouse_move(C.int(dx), C.int(dy))
}

// SimulateAbsolute moves the host cursor to normalized coordinates (0.0 ~ 1.0)
// interpreted over the local virtual desktop (union of all active displays).
// 虚拟 bounds 不可用时回退主屏语义（SimulateAbsolutePrimary），与改前行为一致。
// 坐标与 CGEventGetLocation 同为 global display coordinates（见前导注释）。
func SimulateAbsolute(normX, normY float64) {
	b := getVirtualBounds()
	if !b.valid() {
		SimulateAbsolutePrimary(normX, normY)
		return
	}
	rawX, rawY := denormalizeFromVirtual(normX, normY, b)
	C.sim_mouse_to(C.double(rawX), C.double(rawY))
}

// SimulateAbsolutePrimary moves the host cursor to normalized coordinates (0.0 ~ 1.0)
// interpreted over the main display only (legacy peer semantics, pre-virtual-desktop behavior).
func SimulateAbsolutePrimary(normX, normY float64) {
	var w, h C.double
	C.get_main_display_bounds(&w, &h)
	targetX := normX * float64(w)
	targetY := normY * float64(h)
	C.sim_mouse_to(C.double(targetX), C.double(targetY))
}

// darwinButtonCode 把标准按钮名映射为 sim_mouse_btn 的整数码（1=左 2=右 3=中）。
// 抽为纯函数便于单测白名单判定；未知按钮返回 ok=false。
func darwinButtonCode(btn string) (int, bool) {
	switch btn {
	case "left":
		return 1, true
	case "right":
		return 2, true
	case "middle":
		return 3, true
	default:
		return 0, false
	}
}

func SimulateButton(btn string, down bool) {
	b, ok := darwinButtonCode(btn)
	if !ok {
		// 白名单兜底：上游仅对空 Button 做回退，非空未知字符串（如 "back"、
		// 大小写变体）会原样到达此处。此前默认映射左键会误击左键；与
		// Windows 实现（未知按钮 flag=0 不发事件）对齐，记日志后不注入。
		util.Logf("[鼠标执行] 收到未知按钮 %q，已忽略（down=%v）\n", btn, down)
		return
	}
	d := 0
	if down {
		d = 1
	}
	C.sim_mouse_btn(C.int(b), C.int(d))
}

func SimulateScroll(dy int) {
	// dy 已是本机注入单位（行），跨平台换算见 WheelDeltaForLocal
	C.sim_mouse_scroll(C.int(dy))
}

// ReleaseAllButtons 保险性抬起全部鼠标按钮（对端连接断开时防卡键）。
func ReleaseAllButtons() {
	SimulateButton("left", false)
	SimulateButton("right", false)
	SimulateButton("middle", false)
}

// —— 事件钩子（CGEventTap）——

// msEventCh 用 atomic.Pointer 持有：按需启停会 Stop→Start，旧 tap 线程的
// 回调可能在新一轮安装后才返回，直接读写包级 chan 变量是数据竞争。
var msEventCh atomic.Pointer[chan MouseEvent]

//export msTapCallback
func msTapCallback(proxy C.CGEventTapProxy, etype C.CGEventType, event C.CGEventRef, refcon unsafe.Pointer) C.CGEventRef {
	// 系统因超时或用户交互临时禁用钩子时自动恢复，防止鼠标捕获静默失效
	if etype == C.kCGEventTapDisabledByTimeout || etype == C.kCGEventTapDisabledByUserInput {
		C.msTapReenable()
		return event
	}

	// 本应用注入的事件：跳过，防止捕获/注入无限回环
	if C.CGEventGetIntegerValueField(event, C.kCGEventSourceUserData) == C.int64_t(0x414E5944) {
		return event
	}
	ch := msEventCh.Load()
	if ch == nil {
		return event
	}

	var evt MouseEvent
	evt.Type = "mouse"
	evt.Timestamp = time.Now().UnixMilli()

	var isMove bool
	switch etype {
	case C.kCGEventMouseMoved, C.kCGEventLeftMouseDragged, C.kCGEventRightMouseDragged, C.kCGEventOtherMouseDragged:
		isMove = true
		evt.Action = "move"
	case C.kCGEventScrollWheel:
		evt.Action = "wheel"
		// deltaAxis1：正 = 向上；单位为行
		evt.WheelDelta = int(C.CGEventGetIntegerValueField(event, C.kCGScrollWheelEventDeltaAxis1))
		evt.WheelUnit = WheelUnitLine
	case C.kCGEventLeftMouseDown:
		evt.Action, evt.Button = "down", "left"
	case C.kCGEventLeftMouseUp:
		evt.Action, evt.Button = "up", "left"
	case C.kCGEventRightMouseDown:
		evt.Action, evt.Button = "down", "right"
	case C.kCGEventRightMouseUp:
		evt.Action, evt.Button = "up", "right"
	case C.kCGEventOtherMouseDown:
		evt.Action, evt.Button = "down", "middle"
	case C.kCGEventOtherMouseUp:
		evt.Action, evt.Button = "up", "middle"
	default:
		return event
	}

	// tap 回调只做免费字段读取：定位取自事件本身；屏幕尺寸归一化下沉到
	// 消费循环（fillMouseEventGeometry），按钮状态改由事件类型推导——
	// 此前每事件额外做 1 次 CGDisplayBounds + 3 次 CGEventSourceButtonState，
	// 游戏级回报率（≥1000Hz）下是纯开销放大。按钮态字段仅被接收端
	// 「旧对端 Button 为空」的回退读取，而 darwin 恒设置 Button，从未生效
	pt := C.CGEventGetLocation(event)
	evt.RawX, evt.RawY = int(pt.x), int(pt.y)
	if evt.Action == "down" {
		switch evt.Button {
		case "left":
			evt.LeftDown = true
		case "right":
			evt.RightDown = true
		case "middle":
			evt.MiddleDown = true
		}
	}

	// move 高频事件：标记为最新位置，由消费循环按 ~60Hz 合并发送
	if isMove {
		select {
		case *ch <- evt:
		default:
		}
		return event
	}
	select {
	case *ch <- evt:
	default:
	}
	return event
}

// runEventCapture 以 CGEventTap 事件驱动捕获鼠标：移动合并到 ~60Hz 发送，
// 按下/抬起/滚轮即时发送。未授权或安装失败返回 false（调用方回退轮询）。
func runEventCapture(ctx context.Context, emit func(MouseEvent)) bool {
	events := make(chan MouseEvent, 512)
	msEventCh.Store(&events)

	// install 与 run 必须在同一线程：CFRunLoopSource 挂在「安装时线程」的
	// runloop 上，而 CFRunLoopRun 运行的是「当前线程」的 runloop。此前 install
	// 在调用方 goroutine、run 另起 goroutine 且无 LockOSThread，goroutine 线程
	// 迁移后 source 与 runloop 错位——钩子装上却收不到事件且完全静默失效。
	// LockOSThread 把 install→run→stop 整个生命周期钉死在同一 OS 线程。
	installed := make(chan bool, 1)
	tapExited := make(chan struct{})
	go func() {
		defer close(tapExited)
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		ok := C.msTapInstall() == 1
		installed <- ok
		if !ok {
			return
		}
		// 安装完成后若 ctx 已取消（早停窗口），直接在同线程完成完整清理
		select {
		case <-ctx.Done():
			C.msTapStop()
			return
		default:
		}
		C.msTapRun()
		C.msTapStop()
	}()

	if !<-installed {
		util.Logf("[鼠标捕获] CGEventTap 安装失败（未授予辅助功能权限），回退轮询模式")
		return false
	}

	go func() {
		<-ctx.Done()
		C.msTapHalt()
	}()

	// waitTapExit 等待 tap 线程完成 msTapStop 再返回：按需启停会 Stop→Start，
	// 旧 tap 必须先卸载，否则全局 tap/source 状态会与新安装冲突。
	waitTapExit := func() {
		select {
		case <-tapExited:
		case <-time.After(2 * time.Second):
			util.Logf("[鼠标捕获] CGEventTap 停止等待超时（继续，避免卡死退出路径）")
		}
	}

	// move 合并节流：仅保留最新位置，按 ~60Hz 发送
	var pending *MouseEvent
	ticker := time.NewTicker(16 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			C.msTapHalt()
			waitTapExit()
			return true
		case evt := <-events:
			if evt.Action == "move" {
				cp := evt
				pending = &cp
				continue
			}
			pending = nil
			// 回调只填了 RawX/RawY：发送前统一补全归一化坐标与虚拟桌面 bounds
			fillMouseEventGeometry(&evt, getVirtualBounds())
			emit(evt)
		case <-ticker.C:
			if pending != nil {
				fillMouseEventGeometry(pending, getVirtualBounds())
				emit(*pending)
				pending = nil
			}
		}
	}
}
