package audio

import (
	"context"
	"fmt"
	"math"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gen2brain/malgo"

	"any_device/internal/util"
)

const (
	SampleRate = 48000
	Channels   = 2
	BitDepth   = 32                        // F32: 4 bytes per sample
	FrameSize  = Channels * (BitDepth / 8) // 4 bytes per stereo frame
)

func isAllZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

type AudioKind string

const (
	KindSystem AudioKind = "system"
	KindMic    AudioKind = "mic"
)

var (
	TagSystemAudio     = []byte("AUDS") // float32 PCM（回退协议）
	TagMicAudio        = []byte("AUDM")
	TagSystemAudioOpus = []byte("AUPS") // Opus 包（新协议）
	TagMicAudioOpus    = []byte("AUPM")
)

// 音频协议标识：随发现广播给对端，对端前端据此判断能否解码。
// 当前捕获链路统一输出 Opus（AUPS/AUPM）；float32 PCM（AUDS/AUDM，
// 标识为 f32le-48000-stereo）是历史格式，旧版对端仍可能使用；
// 该字段为空 = 更早的 int16 协议（前端禁止映射）。
const ProtocolFormatOpus = "opus-48000-stereo"

type CaptureMode string

const (
	ModeAuto     CaptureMode = "auto"
	ModeLoopback CaptureMode = "loopback"
	ModeCapture  CaptureMode = "capture"
	ModeTestTone CaptureMode = "test-tone"
)

type Engine struct {
	kind        AudioKind
	mode        CaptureMode
	deviceIndex int
	onChunk     func([]byte)

	// 按需启停（空闲零空转）：采集设备只在有订阅者时运行。
	// 订阅数由 hub 回调经 SetSubscribers 写入；supervisor goroutine 独占
	// Start/Stop 调用权（malgo 初始化/停止是阻塞调用，绝不能放在 hub
	// 广播循环里），订阅归零后延迟 idleGrace 再停——避免映射开关抖动
	// 导致音频设备反复初始化，也避免短暂的订阅空窗打断正在播放的音频。
	supWake     chan struct{} // 订阅数变化唤醒（容量 1，合并重复通知）
	supDone     chan struct{} // 关闭后 supervisor 退出
	supExited   chan struct{} // supervisor 退出完成（StopSupervisor 等待）
	supStarted  atomic.Bool
	supOnce     sync.Once
	supStopOnce sync.Once
	idleGrace   time.Duration // 订阅归零后延迟多久停采集
	retryDelay  time.Duration // 启动失败后的重试间隔
	startFn     func() error  // 测试可替换（默认 e.Start）
	stopFn      func()        // 测试可替换（默认 e.Stop）
	defName     string        // 未启动时的展示名（来自默认设备枚举）
	// enabled 对应 UI「本机共享」开关：关闭后即使仍有对端订阅也不采集
	// （此前该开关只改发现广播，关掉共享麦克风仍会被采集——隐私与 CPU 双输）。
	enabled atomic.Bool

	ctx       *malgo.AllocatedContext
	device    *malgo.Device
	cancelGen context.CancelFunc
	// wasapiDone 自研 WASAPI 捕获 goroutine 的退出确认 channel（仅
	// ANY_DEVICE_NATIVE_WASAPI 路径非 nil）：Stop 在 cancel 后带超时等待
	// 其关闭，保证快速 Stop→Start 时旧 goroutine 对 e.encQueue 等字段的
	// 裸读（emitPCM）已结束，与新 Start 的重新赋值不再构成数据竞争。
	wasapiDone <-chan struct{}
	opus       *OpusEncoder // float32 PCM → Opus（新协议 AUPS/AUPM）；nil=输出 float32 PCM（AUDS/AUDM 旧协议）

	// opusMu 仅保护 opus 指针与 Feed 调用：编码在独立 goroutine 执行，
	// Stop 销毁编码器与 Feed 之间靠本锁互斥，避免 use-after-free。
	opusMu sync.Mutex

	// 编码卸载：音频实时回调线程只做拷贝入队（原实现把 cgo 建编码器、
	// 逐样本转换与 Opus Feed 全放在回调线程，与「实时线程绝不
	// 阻塞」的项目经验冲突），Opus 编码移至独立 goroutine。
	encQueue chan queuedFrame // 待编码帧（含采集时间戳，用于发送端延迟统计）
	encDone  chan struct{}    // Stop 关闭后编码 goroutine 排空队列退出

	// mu 只保护 Stop 自身；音频回调线程绝不碰它。
	mu sync.Mutex
	// lifecycleMu 串行化 Start 与 Stop 的整个函数体。
	//
	// 为什么需要第二把锁：Start 以前完全不取锁，只靠 isRunning 的 CAS 表达状态。
	// 若 Stop 恰好落在 CAS 之后、encQueue/encDone 赋值之前，它会 close 上一代
	// 甚至 nil 的 encDone（panic: close of closed/nil channel）；落在赋值之后则可能
	// 关掉新一代的通道，让新 encodeLoop 立即退出、声音静默到下次重启。
	// 本锁只被 Start/Stop 持有——音频回调线程不碰它，所以不会重演历史上
	// 「回调线程 ↔ 阻塞初始化」的互等死锁（那个环由 isTestTone 等 atomic 改造解决）。
	lifecycleMu sync.Mutex
	encExited   chan struct{} // 本次运行 encodeLoop 的退出确认；Stop 关闭 encDone 后等待
	toneDone    chan struct{} // 占位测试音 goroutine 的退出确认（仅调试路径非 nil）
	isRunning   atomic.Bool
	// isTestTone 用 atomic：onChunk（编码 goroutine）会查询它，若与 Stop 的
	// e.mu 互斥会形成 Stop(持 mu 等 opusMu) ↔ encodeLoop(持 opusMu 等 mu)
	// 的死锁环。
	isTestTone atomic.Bool // 当前来源为占位测试音（无真实虚拟声卡时的回退）
	// nameMu 只保护设备展示名：HTTP/UI 高频读取，不能与阻塞的 Start/Stop 抢 mu。
	nameMu      sync.Mutex
	devName     string
	subscribers int64 // 音频订阅数（atomic）：无订阅者时引擎静默，避免空转生成与广播 PCM

	// 诊断统计（ANY_DEVICE_AUDIO_DEBUG=1 时输出）：捕获 chunk 数/字节量/
	// 全零 chunk 数（SILENT 补丁后静音段表现为全零）/累计帧数。
	// 全部 atomic：emit 在音频实时回调线程执行，绝不能阻塞（曾因
	// 音频回调线程抢 e.mu 与 Start/Stop 死锁，服务整体卡死）。
	dbgChunks     atomic.Uint64
	dbgZeroChunks atomic.Uint64
	dbgBytes      atomic.Int64
	dbgFrames     atomic.Uint64
	dbgDropped    atomic.Uint64 // 编码队列满被丢弃的最旧帧数（异步编码卸载后新增）

	// 发送端延迟统计（atomic，ms，EWMA 平滑）：供对端/UI 展示「采集端」分项。
	//   latChunkMs  = 采集块时长（设备回调周期，约 10ms，代表采集缓冲粒度）
	//   latEncodeMs = 采集回调 → Opus 编码完成（含 20ms 组帧与队列等待）
	latChunkMs  atomic.Int64
	latEncodeMs atomic.Int64

	// Opus 编码参数自适应状态（atomic）：bitrate 单位 bit/s，level 为
	// LevelLow/LevelBalanced/LevelQuality。只在 encodeLoop 内写入，Start 复位
	// 为默认平衡档；HTTP/UI 与 audio_stats 高频读取，不能读 e.opus/自适应
	// 控制器字段（Stop/Start 会改写或重建它们，跨 goroutine 读是数据竞争）。
	encBitrate    atomic.Int64
	encComplexity atomic.Int64
	encLevel      atomic.Int64
	encQueueDepth atomic.Int64 // 编码队列积压帧数（仅诊断；encodeLoop 写入）
}

// queuedFrame 是待编码的一帧 PCM 及其采集时间：编码卸载到独立 goroutine 后，
// 仍能统计「采集回调 → 编码完成」的链路延迟（发送端延迟分项）。
type queuedFrame struct {
	data       []byte
	capturedAt time.Time
}

// ewmaAtomic 用 1/4 步长对 atomic 值做指数平滑（0 表示尚未有样本），
// 避免单帧抖动让 UI 上的延迟数字乱跳。
func ewmaAtomic(v *atomic.Int64, cur int64) {
	if cur < 0 {
		cur = 0
	}
	if prev := v.Load(); prev != 0 {
		cur = (prev*3 + cur) / 4
	}
	v.Store(cur)
}

func NewEngine(kind AudioKind, mode CaptureMode, deviceIndex int, onChunk func([]byte)) *Engine {
	if kind == "" {
		kind = KindSystem
	}
	e := &Engine{
		kind:        kind,
		mode:        mode,
		deviceIndex: deviceIndex,
		onChunk:     onChunk,
		supWake:     make(chan struct{}, 1),
		supDone:     make(chan struct{}),
		supExited:   make(chan struct{}),
		idleGrace:   8 * time.Second,
		retryDelay:  5 * time.Second,
	}
	if kind == KindMic {
		e.defName = "麦克风输入（按需启用）"
	} else {
		e.defName = "系统扬声器输出（按需启用）"
	}
	e.startFn = e.Start
	e.stopFn = e.Stop
	e.enabled.Store(true)
	// 未启动时 /api/status 也应显示合理默认值（NewOpusEncoder 的初始参数）
	e.resetEncoderParams()
	return e
}

// SetEnabled 由「本机共享」设置驱动：关闭后即使仍有对端订阅也立即停止采集，
// 重新打开且仍有订阅时自动恢复采集。
func (e *Engine) SetEnabled(v bool) {
	e.enabled.Store(v)
	e.wakeSupervisor()
}

// wantActive 报告当前是否应该采集：有订阅者且本机共享未关闭。
func (e *Engine) wantActive() bool {
	return atomic.LoadInt64(&e.subscribers) > 0 && e.enabled.Load()
}

// SetSubscribers 由 hub 在音频订阅数变化时回调更新；<=0 表示当前无人订阅音频。
// 会唤醒 supervisor 按需启停采集设备（本函数不做阻塞操作，可在 hub 循环中调用）。
func (e *Engine) SetSubscribers(n int64) {
	atomic.StoreInt64(&e.subscribers, n)
	e.wakeSupervisor()
}

// wakeSupervisor 非阻塞地通知 supervisor「订阅数变了」。
func (e *Engine) wakeSupervisor() {
	select {
	case e.supWake <- struct{}{}:
	default:
	}
}

// StartSupervisor 启动按需启停监督 goroutine（幂等）。
// 启动后采集设备不再由调用方直接 Start：订阅数 > 0 才启动，归零 idleGrace 后停止。
func (e *Engine) StartSupervisor() {
	e.supOnce.Do(func() {
		e.supStarted.Store(true)
		go e.supervise()
	})
}

// supervisorExitTimeout 是 StopSupervisor 等待监督循环退出的上限。
// 监督循环可能正卡在阻塞的 start()（miniaudio 初始化）里，关机时不能无限等。
// 用 var 而非 const：单测注入更短的值，避免为验证超时让整个测试套件等 3 秒。
var supervisorExitTimeout = 3 * time.Second

// StopSupervisor 停止监督 goroutine 并等待其退出（幂等）。
// 之后由调用方按需执行最终的 Stop() 释放资源。
//
// 等待带超时：原先裸等 <-e.supExited，若监督循环正卡在设备初始化里，关机路径
// 会一直挂着（用户表现为关窗后进程不退，需要强杀）。对齐 mouse/keyboard 的
// 3s 上限做法；超时只是让收尾继续，进程仍在退出，不会留下常驻循环。
func (e *Engine) StopSupervisor() {
	if !e.supStarted.Load() {
		return
	}
	e.supStopOnce.Do(func() { close(e.supDone) })
	select {
	case <-e.supExited:
	case <-time.After(supervisorExitTimeout):
		util.Logf("[音频] %s 监督循环退出超时（%s），继续停止流程", e.kindName(), supervisorExitTimeout)
	}
}

// supervise 是采集设备的唯一启停决策者：订阅数 > 0 → 启动采集；
// 订阅归零 → 延迟 idleGrace 后停止采集。启动失败按 retryDelay 重试
// （不热循环重试，避免设备不可用时反而持续占 CPU）。
func (e *Engine) supervise() {
	// 采集设备监督循环：panic 会带走整个进程；隔离后至少保留键鼠映射与 UI。
	// 注意 defer 顺序：RecoverGoroutine 必须在 close(supExited) 之前登记，
	// 这样它最后执行，能捕获 close 之前的任何 panic。
	defer util.RecoverGoroutine("audio.supervise." + e.kindName())
	defer close(e.supExited)

	var idleTimer, retryTimer *time.Timer
	var idleC, retryC <-chan time.Time
	stopIdle := func() {
		if idleTimer != nil {
			idleTimer.Stop()
			idleTimer, idleC = nil, nil
		}
	}
	stopRetry := func() {
		if retryTimer != nil {
			retryTimer.Stop()
			retryTimer, retryC = nil, nil
		}
	}
	startIfIdle := func() {
		if e.isRunning.Load() {
			return
		}
		if err := e.startFn(); err != nil {
			util.Logf("[音频] %s采集启动失败（%v），%v 后重试", e.kindName(), err, e.retryDelay)
			stopRetry()
			retryTimer = time.NewTimer(e.retryDelay)
			retryC = retryTimer.C
		}
	}

	for {
		select {
		case <-e.supDone:
			stopIdle()
			stopRetry()
			return
		case <-e.supWake:
			if e.wantActive() {
				stopIdle()
				stopRetry()
				startIfIdle()
				continue
			}
			stopRetry()
			// 本机共享被关闭：立即停止采集（隐私优先，不等宽限期）
			if !e.enabled.Load() {
				stopIdle()
				if e.isRunning.Load() {
					util.Logf("[音频] 本机共享已关闭，停止%s采集", e.kindName())
					e.stopFn()
				}
				continue
			}
			// 订阅归零：若采集仍在跑，安排延迟停止
			if e.isRunning.Load() && idleTimer == nil {
				idleTimer = time.NewTimer(e.idleGrace)
				idleC = idleTimer.C
			}
		case <-idleC:
			idleTimer, idleC = nil, nil
			if atomic.LoadInt64(&e.subscribers) <= 0 && e.isRunning.Load() {
				util.Logf("[音频] 无订阅者，停止%s采集（空闲零空转）", e.kindName())
				e.stopFn()
			}
		case <-retryC:
			retryTimer, retryC = nil, nil
			if e.wantActive() {
				startIfIdle()
			}
		}
	}
}

// kindName 返回日志用的流名称。
func (e *Engine) kindName() string {
	if e.kind == KindMic {
		return "麦克风"
	}
	return "系统声"
}

// SetDefaultName 设置未启动时的展示名（启动后会被真实设备名覆盖）。
// 用于「按需启动」场景：应用启动时采集设备尚未打开，UI/发现广播仍需要
// 一个人类可读的设备名。
func (e *Engine) SetDefaultName(name string) {
	if name == "" {
		return
	}
	e.nameMu.Lock()
	e.defName = name
	e.nameMu.Unlock()
}

// DeviceName returns the active audio source name.
func (e *Engine) DeviceName() string {
	e.nameMu.Lock()
	defer e.nameMu.Unlock()
	if e.devName != "" {
		return e.devName
	}
	return e.defName
}

// IsRunning 报告采集设备当前是否在运行（诊断用）。
func (e *Engine) IsRunning() bool {
	return e.isRunning.Load()
}

// setDevName 线程安全地写入当前音频源名称。
func (e *Engine) setDevName(name string) {
	e.nameMu.Lock()
	e.devName = name
	e.nameMu.Unlock()
}

// Kind returns whether this engine captures system output or mic input.
func (e *Engine) Kind() AudioKind {
	return e.kind
}

// Start begins capturing or generating audio.
//
// 重要：本函数持 lifecycleMu（不是 e.mu）——e.mu 只保护 Stop 自身。
// miniaudio 初始化是阻塞调用，期间音频回调线程可能已启动并调用 emit；
// 历史上「回调线程抢 e.mu」与初始化互等造成死锁，那次是靠在回调路径改用
// atomic 解决的。lifecycleMu 只有 Start/Stop 两个调用方会拿，回调线程不碰，
// 因此既能防住并发启停互踩，也不会重演那个死锁。
// 已知微泄漏：malgo DeviceInfo.ID.Pointer() 每次调用 C.CBytes 分配且
// vendored malgo 无释放入口（third_party/malgo/device_info.go）——InitDevice
// 同步复制 ID 后指针即无用，每次 Start 残留数十字节，量级可忽略，不做
// vendored 改造（升级 malgo 会丢补丁）。
func (e *Engine) Start() error {
	e.lifecycleMu.Lock()
	defer e.lifecycleMu.Unlock()

	if !e.isRunning.CompareAndSwap(false, true) {
		return nil
	}
	// 每次运行重新判定来源：上一次运行若是占位测试音，本次必须先复位
	e.isTestTone.Store(false)
	// 编码卸载队列与消费者随本次运行创建（Stop 关 encDone 收尾）。
	// 队列/退出信号以参数传给 encodeLoop：按需启停 Stop→Start 时旧编码
	// goroutine 可能尚未退出，若它继续读 e.encQueue/e.encDone 字段就会与
	// Start 的重新赋值构成数据竞争。
	e.encQueue = make(chan queuedFrame, 8)
	e.encDone = make(chan struct{})
	encExited := make(chan struct{})
	e.encExited = encExited
	e.latChunkMs.Store(0)
	e.latEncodeMs.Store(0)
	// 编码参数每次运行复位为默认平衡档：上一次运行可能已自适应到 Low/Quality，
	// 而新编码器按 NewOpusEncoder 的默认参数创建，暴露的状态必须与之一致。
	e.resetEncoderParams()
	go e.encodeLoop(e.encQueue, e.encDone, encExited)
	if err := e.start(); err != nil {
		// 失败路径回滚 isRunning：否则引擎永久卡在「已运行」，后续 Start 假成功
		e.isRunning.Store(false)
		close(e.encDone) // 让编码 goroutine 随之退出
		// 等它真的退出再返回：调用方（supervisor）可能在失败后立刻重试 Start，
		// 那时旧 goroutine 还活着就会与新一代的队列/信号并存。
		select {
		case <-encExited:
		case <-time.After(2 * time.Second):
			util.Logf("[音频] 启动失败后编码 goroutine 退出超时（2s）")
		}
		// 设备未启动成功的失败路径里，malgo 上下文可能已创建：清理避免泄漏
		if e.device == nil && e.ctx != nil {
			e.ctx.Uninit()
			e.ctx.Free()
			e.ctx = nil
		}
		return err
	}
	return nil
}

// encodeLoop 在独立 goroutine 中消费编码队列：cgo 建编码器、逐样本 unsafe
// 转换与 Opus Feed 都不再占用音频实时回调线程（2026-10-24 审查加固项 P6）。
// Opus 编码参数自适应也在本 goroutine 内按 2s 节拍驱动（不新增常驻
// goroutine/定时器——按需启停会反复 Start/Stop，常驻对象容易泄漏）。
func (e *Engine) encodeLoop(queue <-chan queuedFrame, done <-chan struct{}, exited chan struct{}) {
	// 编码循环跑在独立 goroutine：panic 会带走整个进程，隔离后只影响本路音频。
	// 先登记 recover、再 close(exited)，保证退出信号一定发出（Stop 在等它）。
	defer util.RecoverGoroutine("audio.encodeLoop." + e.kindName())
	defer close(exited)
	tag := TagSystemAudioOpus
	if e.kind == KindMic {
		tag = TagMicAudioOpus
	}
	// 自适应控制器是「本次运行」独占的局部状态：按需启停 Stop→Start 时旧编码
	// goroutine 可能尚未退出，若把状态挂在 Engine 字段上会与下一次 Start 的
	// 复位构成数据竞争（与 queue/done 按参数传递的原因相同）。
	ctrl := newAdaptiveState()
	ctrl.seedDropped(e.dbgDropped.Load()) // 首次采样前的丢帧也要计入降档判定
	nextSample := time.Now().Add(adaptiveSampleInterval)
	for {
		var frame queuedFrame
		select {
		case <-done:
			// Stop 关闭编码通道：立即退出，绝不常驻（否则每次「按需启停」
			// 都会泄漏一个编码 goroutine，长期运行会持续堆积）
			e.encQueueDepth.Store(0)
			return
		case frame = <-queue:
		}
		// 队列深度只经 atomic 暴露给 HTTP/UI：它们不能读 e.encQueue 字段
		//（Start/Stop 会重新赋值，跨 goroutine 读是数据竞争）。
		e.encQueueDepth.Store(int64(len(queue)))
		e.opusMu.Lock()
		// Stop 已销毁编码器（isRunning=false）后到达的迟到帧直接丢弃，
		// 防止这里重建孤儿编码器（重建后无人销毁）
		if !e.isRunning.Load() {
			e.opusMu.Unlock()
			continue
		}
		if e.opus == nil {
			opus, err := NewOpusEncoder(func(packet []byte) {
				buf := make([]byte, 4+len(packet))
				copy(buf[:4], tag)
				copy(buf[4:], packet)
				e.onChunk(buf)
			})
			if err != nil {
				util.Logf("[音频] Opus 编码器创建失败: %v", err)
				e.opusMu.Unlock()
				continue
			}
			e.opus = opus
		}
		// float32 小端字节流直接进编码器：省掉每帧一份 []float32 中转分配
		// （opus_encode 内部仍按 float 入口编码，不做位模式转换）
		if err := e.opus.FeedF32LE(frame.data); err != nil {
			util.Logf("[音频] Opus 编码失败: %v", err)
		}
		// 发送端延迟分项：采集回调 → 编码完成（含 20ms 组帧与队列等待）。
		// 在 opusMu 内更新：Stop 复位统计前会先等本锁，避免在途写入覆盖复位值。
		ewmaAtomic(&e.latEncodeMs, time.Since(frame.capturedAt).Milliseconds())

		// 编码参数自适应：每 adaptiveSampleInterval 采样一次。切换用的
		// SetBitrate/SetComplexity 就在本次已持有的 opusMu 内调用，与 Feed
		// 串行化（libopus 编码器不是并发安全的）。切换应用失败则不 commit
		// 控制器状态，下个采样按旧档位重新判定（等同于本次未切换）。
		var switched Level
		var switchedOK bool
		var setErr error
		if now := time.Now(); !now.Before(nextSample) {
			nextSample = now.Add(adaptiveSampleInterval)
			level, change := ctrl.sample(now, e.latEncodeMs.Load(), len(queue), e.dbgDropped.Load())
			if change {
				bitrate, complexity := level.params()
				err := e.opus.SetBitrate(bitrate)
				if err == nil {
					err = e.opus.SetComplexity(complexity)
				}
				if err == nil {
					e.encBitrate.Store(int64(bitrate))
					e.encComplexity.Store(int64(complexity))
					e.encLevel.Store(int64(level))
					ctrl.commit(level, now)
					switched, switchedOK = level, true
				} else {
					setErr = err
				}
			}
		}
		e.opusMu.Unlock()
		if setErr != nil {
			util.Logf("[音频] %s编码参数自适应切换失败（保持当前档位，稍后重试）: %v", e.kindName(), setErr)
		} else if switchedOK {
			bitrate, complexity := switched.params()
			util.Logf("[音频] %s编码档位切换: %s（%dkbps / 复杂度 %d）", e.kindName(), switched, bitrate/1000, complexity)
		}
	}
}

func (e *Engine) start() error {
	if e.mode == ModeTestTone {
		e.setDevName("系统扬声器 (未安装虚拟声卡)")
		e.startTestTone()

		return nil
	}

	// Windows 系统声音捕获路径：默认使用 miniaudio loopback（用户实测
	// 能正确捕获游戏音频），自研 WASAPI 仅在显式设置
	// ANY_DEVICE_NATIVE_WASAPI=1 时启用（其捕获内容经抓包分析为周期性
	// 方波噪声，捕不到真实音频，原因待查）。
	if runtime.GOOS == "windows" && e.kind == KindSystem && os.Getenv("ANY_DEVICE_NATIVE_WASAPI") != "" {
		captureCtx, cancel := context.WithCancel(context.Background())
		capDone, err := startNativeSystemCapture(captureCtx, func(pcm []byte) { e.emitPCM(pcm) })
		if err == nil {
			e.cancelGen = cancel
			// 保存退出确认 channel：Stop 在 cancel 后等待捕获 goroutine 结束，
			// 再允许后续 Start 重新赋值 e.encQueue 等字段（防数据竞争）
			e.wasapiDone = capDone
			e.setDevName("系统声音输出 (WASAPI 原生 Loopback)")

			return nil
		} else {
			cancel()
			util.Logf("[音频] 自研 WASAPI Loopback 启动失败，回退 miniaudio：%v", err)
		}
	}

	// Try hardware capture via malgo
	//
	// 线程优先级保持 miniaudio 默认（HIGHEST）：实测采集线程稳态 CPU 仅约
	// 0.5% 单核，降优先级对游戏帧率几乎无感，却会在 CPU 满载时拉长调度延迟
	// 导致 WASAPI overrun（断音）——收益/风险不成比例，故不调。
	ctx, err := malgo.InitContext(nil, malgo.ContextConfig{}, nil)
	if err != nil {
		util.Logf("[Audio] Malgo context init failed for %s: %v\n", e.kind, err)
		if e.kind == KindSystem {
			e.setDevName("系统扬声器 (音频驱动不可用)")
			e.startTestTone()

			return nil
		}
		return fmt.Errorf("malgo init failed: %w", err)
	}
	e.ctx = ctx

	var devType malgo.DeviceType
	if e.kind == KindMic {
		devType = malgo.Capture
		e.setDevName("麦克风输入")
	} else {
		// System audio loopback
		if runtime.GOOS == "windows" {
			devType = malgo.Loopback
			e.setDevName("系统扬声器输出 (WASAPI Loopback)")
		} else {
			// On macOS / Linux: check for virtual loopback (BlackHole, Soundflower...)
			devType = malgo.Capture
		}
	}

	deviceConfig := malgo.DefaultDeviceConfig(devType)
	deviceConfig.Capture.Format = malgo.FormatF32
	deviceConfig.Capture.Channels = Channels
	deviceConfig.SampleRate = SampleRate
	// 周期使用设备默认值（不手动指定毫秒周期）：
	// WASAPI Loopback 下手动设 20ms 周期与设备实际周期（通常 10ms）不匹配，
	// 会导致约一半回调拿到 SILENT 空数据（表现为 20ms 声音/20ms 静音交替，
	// 听感为"嘟嘟"断续与电流声）。让 miniaudio 按设备周期驱动回调，
	// 配合 miniaudio 的 SILENT 清零补丁可获得连续音频流。

	if e.kind == KindMic {
		devices, err := e.ctx.Devices(malgo.Capture)
		if err == nil {
			if e.deviceIndex >= 0 && e.deviceIndex < len(devices) {
				e.setDevName(devices[e.deviceIndex].Name())
				deviceConfig.Capture.DeviceID = devices[e.deviceIndex].ID.Pointer()
			} else {
				for _, d := range devices {
					if d.IsDefault > 0 {
						e.setDevName(d.Name())
						deviceConfig.Capture.DeviceID = d.ID.Pointer()
						break
					}
				}
				if e.DeviceName() == "麦克风输入" && len(devices) > 0 {
					e.setDevName(devices[0].Name())
					deviceConfig.Capture.DeviceID = devices[0].ID.Pointer()
				}
			}
		}
	} else {
		// System audio
		if runtime.GOOS == "windows" {
			devices, err := e.ctx.Devices(malgo.Playback)
			if err == nil {
				if e.deviceIndex >= 0 && e.deviceIndex < len(devices) {
					e.setDevName(fmt.Sprintf("系统输出 [%s]", devices[e.deviceIndex].Name()))
					deviceConfig.Playback.DeviceID = devices[e.deviceIndex].ID.Pointer()
				} else {
					for _, d := range devices {
						if d.IsDefault > 0 {
							e.setDevName(fmt.Sprintf("系统输出 [%s]", d.Name()))
							deviceConfig.Playback.DeviceID = d.ID.Pointer()
							break
						}
					}
				}
			}
		} else {
			// macOS / Linux: Try finding virtual loopback device。
			// 注意：必须用返回值判断「本次是否找到虚拟设备」，不能看 e.devName——
			// devName 是展示名且 Stop 后不清空，按需启停的第二次 Start 会因上次
			// 回退写入的「未安装虚拟声卡」名字而误判为已找到设备，继续用
			// Capture 设备初始化 → 把默认麦克风当作系统声采集推流（隐私事故）。
			if !e.autoSelectVirtualDevice(&deviceConfig, devType) {
				// No virtual audio driver installed on macOS -> run test tone for system audio
				// Do NOT capture user microphone!
				e.setDevName("系统扬声器 (未安装虚拟声卡，无法捕获原声)")
				e.startTestTone()

				return nil
			}
		}
	}

	// 诊断：每 2 秒输出一次捕获统计（ANY_DEVICE_AUDIO_DEBUG=1 时）
	if util.DebugAudio() {
		kindName := "系统声"
		if e.kind == KindMic {
			kindName = "麦克风"
		}
		// done 以局部变量捕获：按需启停 Stop→Start 时本次运行的诊断 goroutine
		// 可能尚未退出，读 e.encDone 字段会与下一次 Start 的赋值构成数据竞争。
		done := e.encDone
		go func() {
			// 诊断 goroutine 随本次运行退出（Stop 关闭 encDone）：按需启停
			// 会反复 Start/Stop，不能每次泄漏一个 2s ticker 死循环。
			ticker := time.NewTicker(2 * time.Second)
			defer ticker.Stop()
			var lastChunks, lastZero, lastBytes, lastFrames, lastDropped uint64
			for {
				select {
				case <-done:
					return
				case <-ticker.C:
				}
				c := e.dbgChunks.Load()
				z := e.dbgZeroChunks.Load()
				b := uint64(e.dbgBytes.Load())
				f := e.dbgFrames.Load()
				d := e.dbgDropped.Load()
				if c == lastChunks && lastBytes != 0 {
					util.Logf("[音频诊断] %s 捕获已停止增长（chunks=%d）", kindName, c)
					continue
				}
				nChunks := c - lastChunks
				avgFrames := 0
				if nChunks > 0 {
					avgFrames = int((f - lastFrames) / nChunks)
				}
				zeroRatio := 0.0
				if nChunks > 0 {
					zeroRatio = float64(z-lastZero) / float64(nChunks) * 100
				}
				util.Logf("[音频诊断] %s 捕获: %d chunks/2s, %d KB/2s, 平均 %d 帧/chunk, 全零 chunk %.0f%%, 编码队列丢帧 %d",
					kindName, nChunks, (b-lastBytes)/1024, avgFrames, zeroRatio, d-lastDropped)
				lastChunks, lastZero, lastBytes, lastFrames, lastDropped = c, z, b, f, d
			}
		}()
	}

	callbacks := malgo.DeviceCallbacks{
		Data: func(_ []byte, pInputSamples []byte, _ uint32) {
			// 订阅门控 + tag 前缀 + 诊断统计统一由 emit 处理（与自研 WASAPI 路径一致）
			e.emitPCM(pInputSamples)
		},
	}

	device, err := malgo.InitDevice(e.ctx.Context, deviceConfig, callbacks)
	if err != nil {
		util.Logf("[Audio] Warning: Failed to init audio device for %s (%v).\n", e.kind, err)
		if e.kind == KindSystem {
			e.setDevName("系统扬声器 (未安装虚拟声卡)")
			e.startTestTone()

			return nil
		}
		return err
	}
	e.device = device

	if err := e.device.Start(); err != nil {
		e.device.Uninit()
		e.device = nil
		if e.kind == KindSystem {
			e.setDevName("系统扬声器 (未安装虚拟声卡)")
			e.startTestTone()

			return nil
		}
		return err
	}

	return nil
}

// autoSelectVirtualDevice 在非 Windows 平台寻找虚拟回环设备并写入 config。
// 返回 true 表示找到并已配置；false 表示本机没有虚拟回环设备（调用方必须
// 回退为测试音/不可用，绝不能退化为采集默认麦克风）。
func (e *Engine) autoSelectVirtualDevice(config *malgo.DeviceConfig, devType malgo.DeviceType) bool {
	var listType malgo.DeviceType
	if devType == malgo.Loopback {
		listType = malgo.Playback
	} else {
		listType = malgo.Capture
	}

	devices, err := e.ctx.Devices(listType)
	if err != nil {
		return false
	}

	for _, d := range devices {
		name := d.Name()
		if isVirtualDeviceName(name) {
			util.Logf("[Audio] Auto-detected virtual audio loopback: %s\n", name)
			e.setDevName(fmt.Sprintf("系统输出 [%s]", name))
			if devType == malgo.Loopback {
				config.Playback.DeviceID = d.ID.Pointer()
			} else {
				config.Capture.DeviceID = d.ID.Pointer()
			}
			return true
		}
	}
	return false
}

// Stop stops capture or test tone.
//
// 顺序关键：必须先停设备（等待 miniaudio 回调线程退出）再销毁 Opus 编码器，
// isRunning 也要在销毁前置 false。emitPCM 在音频回调线程 / 自研 WASAPI
// 捕获 goroutine 中仅靠 opusMu 互斥使用 e.opus——若先 Destroy，Feed 正在
// 执行时会 use-after-free（销毁与 Feed 的互斥由 opusMu 保证，此顺序进一步
// 收窄竞争窗口并杜绝「Stop 后回调又惰性新建编码器」的孤儿泄漏）。
func (e *Engine) Stop() {
	// 与 Start 同一把锁：并发启停时不允许交错（见 lifecycleMu 字段注释）
	e.lifecycleMu.Lock()
	defer e.lifecycleMu.Unlock()

	e.mu.Lock()
	defer e.mu.Unlock()

	if !e.isRunning.Load() {
		return
	}

	if e.cancelGen != nil {
		e.cancelGen()
		e.cancelGen = nil
		// 自研 WASAPI 路径：等待捕获 goroutine 退出（含 COM 清理）后再继续。
		// 旧 goroutine 的 emitPCM 会裸读 e.encQueue/e.latEncodeMs 等字段，
		// 不等它退出就进入下一次 Start（重新赋值字段）是数据竞争，迟到帧
		// 还会污染 latEncodeMs EWMA、触发自适应误降档。对齐 mouse/keyboard
		// 的 done 等待模式；超时兜底（goroutine 会随 ctx 取消自行退出），
		// 避免异常时阻塞 Stop 流程。
		if e.wasapiDone != nil {
			select {
			case <-e.wasapiDone:
			case <-time.After(2 * time.Second):
				util.Logf("[音频] 等待自研 WASAPI 捕获 goroutine 退出超时（2s），继续停止流程")
			}
			e.wasapiDone = nil
		}
		// 占位测试音（ANY_DEVICE_TEST_TONE=1 或 WASAPI 回退）同样要等退出：
		// 原实现只 cancel，在途 tick 可在 Stop 返回后仍调 onChunk 广播一帧，
		// 并写已复位的 latChunkMs。
		if e.toneDone != nil {
			select {
			case <-e.toneDone:
			case <-time.After(2 * time.Second):
				util.Logf("[音频] 等待占位测试音 goroutine 退出超时（2s），继续停止流程")
			}
			e.toneDone = nil
		}
	}

	if e.device != nil {
		_ = e.device.Stop()
		e.device.Uninit()
		e.device = nil
	}

	if e.ctx != nil {
		e.ctx.Uninit()
		e.ctx.Free()
		e.ctx = nil
	}

	// 先关闸再销毁：迟到的回调线程进入 emitPCM 后看到 isRunning=false 直接返回，
	// 不会新建孤儿编码器；其后 opusMu 互斥下销毁，与任何在途 Feed 不重叠
	e.isRunning.Store(false)

	// 关闭编码队列：编码 goroutine 在 done 分支立即退出（绝不常驻，也
	// 不排空积压帧——Stop 场景丢帧语义可接受）；close 与入队无竞争——
	// 设备已停、回调不再入队（Feed 前检查 isRunning，迟到帧丢弃）
	close(e.encDone)
	// 等编码 goroutine 真正退出，再销毁它正在使用的编码器。
	// 原实现只 close 不等待，注释却声称「编码 goroutine 已退出」：快速
	// Stop→Start 时旧 goroutine 仍可能在排空途中，用新一代编码器编码积压帧，
	// 把过期时间戳喂进 latEncodeMs（进而触发自适应误降档）。
	if e.encExited != nil {
		select {
		case <-e.encExited:
		case <-time.After(2 * time.Second):
			util.Logf("[音频] 编码 goroutine 退出超时（2s），继续停止流程")
		}
		e.encExited = nil
	}

	e.opusMu.Lock()
	if e.opus != nil {
		e.opus.Destroy()
		e.opus = nil
	}
	e.opusMu.Unlock()

	// 复位延迟统计（放在 opusMu 释放之后）：停止后 UI 不应再显示上一次运行的
	// 采集端数字；在途 encodeLoop 的 EWMA 写也在 opusMu 内，先等锁可保证不覆盖。
	e.latChunkMs.Store(0)
	e.latEncodeMs.Store(0)
	// 复位编码参数/档位：停止后 /api/status 不应继续显示上次运行自适应到的档位。
	// 此时编码 goroutine 已在 encDone 关闭后退出（在途 Set* 均已持锁完成），
	// 下一次 Start 也会复位，两处保持一致默认值。
	e.resetEncoderParams()
}

// emit 把 PCM 交付给订阅者：订阅门控、tag 前缀与诊断统计统一在此处理。
// 供 miniaudio 回调与自研 WASAPI 捕获共用，保证两条路径行为一致。
// emitPCM 是音频实时回调线程的入口：只做订阅门控、诊断统计与拷贝入队，
// Opus 编码（cgo 建编码器/逐样本转换/Feed）全部移至 encodeLoop goroutine
// ——实时线程绝不执行重活，高负载下不会因编码超时产生音频毛刺。
func (e *Engine) emitPCM(pcm []byte) {
	if len(pcm) == 0 || e.onChunk == nil {
		return
	}
	if atomic.LoadInt64(&e.subscribers) <= 0 {
		return
	}
	if util.DebugAudio() {
		zero := isAllZero(pcm)
		e.dbgChunks.Add(1)
		if zero {
			e.dbgZeroChunks.Add(1)
		}
		e.dbgBytes.Add(int64(len(pcm)))
		e.dbgFrames.Add(uint64(len(pcm) / 8))
	}
	if !e.isRunning.Load() {
		return
	}
	// 延迟统计：采集块时长（设备回调周期）＝采集缓冲粒度
	if frames := len(pcm) / FrameSize; frames > 0 {
		ewmaAtomic(&e.latChunkMs, int64(frames)*1000/SampleRate)
	}
	// 拷贝入队：miniaudio 回调返回后其内部缓冲可能被复用，异步编码前
	// 必须持有副本。队列满（编码积压 >160ms）时丢最旧保时延，实时流
	// 语义下 Opus 解码端 PLC 可平滑丢帧；不阻塞实时线程
	frame := queuedFrame{data: make([]byte, len(pcm)), capturedAt: time.Now()}
	copy(frame.data, pcm)
	select {
	case e.encQueue <- frame:
	default:
		// 丢最旧腾位：维持低时延优于保帧完整
		select {
		case <-e.encQueue:
			e.dbgDropped.Add(1)
		default:
		}
		select {
		case e.encQueue <- frame:
		default:
		}
	}
}

// LatencyStats 返回本路采集的发送端延迟分项（ms，EWMA 平滑）：
//   - chunkMs：采集块时长（设备回调周期，约 10ms，代表采集缓冲粒度）；
//   - encodeMs：采集回调 → Opus 编码完成（含 20ms 组帧与队列等待）。
//
// 引擎未运行/无数据时为 0。供 /api/status 诊断与对端延迟展示使用。
func (e *Engine) LatencyStats() (chunkMs, encodeMs int) {
	return int(e.latChunkMs.Load()), int(e.latEncodeMs.Load())
}

// EncoderParams 返回当前 Opus 编码参数与自适应档位：
//   - bitrate 单位 bit/s（128000 = 128kbps）；
//   - complexity 为 libopus 编码复杂度（默认 5，自适应范围 3-7）；
//   - level 为自适应档位（LevelLow=0 / LevelBalanced=1 / LevelQuality=2）。
//
// 全部经 atomic 读取：不触碰 Start/Stop 改写的字段，供 /api/status、
// audio_stats 与 /api/peers 高频读取（HTTP handler / 广播 goroutine）。
func (e *Engine) EncoderParams() (bitrate, complexity, level int) {
	return int(e.encBitrate.Load()), int(e.encComplexity.Load()), int(e.encLevel.Load())
}

// DroppedFrames 返回累计因编码队列满被丢弃的采集帧数（诊断用；跨运行累计）。
func (e *Engine) DroppedFrames() uint64 {
	return e.dbgDropped.Load()
}

// QueueDepth 返回编码队列当前积压帧数（诊断用）。该 atomic 只由 encodeLoop
// 写入，读取方不直接读 e.encQueue 字段（Start/Stop 会重新赋值）。
func (e *Engine) QueueDepth() int {
	return int(e.encQueueDepth.Load())
}

// resetEncoderParams 把编码参数/档位/队列深度复位为默认平衡档。
// 由 NewEngine（未启动时的默认展示值）与 Start（每次运行起点）调用。
func (e *Engine) resetEncoderParams() {
	bitrate, complexity := LevelBalanced.params()
	e.encBitrate.Store(int64(bitrate))
	e.encComplexity.Store(int64(complexity))
	e.encLevel.Store(int64(LevelBalanced))
	e.encQueueDepth.Store(0)
}

// AudioFormat 返回本机音频链路对外广播的协议描述。
// 编码器在首次输出时才惰性创建，但输出格式与是否已创建无关：
// 捕获链路统一编码为 Opus，故这里返回固定标识（唯一事实来源）。
func (e *Engine) AudioFormat() string {
	return ProtocolFormatOpus
}

// IsTestTone 报告当前系统声来源是否为占位测试音。
// 测试音仅用于远程接收端确认链路，不应广播给本机 UI 播放。
func (e *Engine) IsTestTone() bool {
	return e.isTestTone.Load()
}

// startTestTone 启动占位测试音（仅调试用，默认关闭）。
// 没有虚拟声卡时真实系统声无法捕获，此时静默并提示即可——
// 生成可听见的占位提示音只会干扰用户（映射真实音频时完全不需要）。
func (e *Engine) startTestTone() {
	if !util.EnableTestTone() {
		util.Logf("[音频] 系统声捕获不可用（未安装虚拟声卡/无默认输出设备）。" +
			"如需链路调试占位音，设置 ANY_DEVICE_TEST_TONE=1")
		return
	}
	e.isTestTone.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	e.cancelGen = cancel
	done := make(chan struct{})
	e.toneDone = done

	go func() {
		defer close(done)
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()

		var sampleIndex int64
		framesPerChunk := SampleRate / 50 // 960 frames for 20ms
		buf := make([]byte, framesPerChunk*FrameSize)

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				// 无订阅者时静默：跳过本 chunk 的生成（不停 ticker，恢复订阅后立即生效）
				if atomic.LoadInt64(&e.subscribers) <= 0 {
					continue
				}
				// 延迟统计：占位测试音是 20ms 一块（不走 Opus 编码，encode=0）
				ewmaAtomic(&e.latChunkMs, int64(framesPerChunk)*1000/SampleRate)
				for i := 0; i < framesPerChunk; i++ {
					// 占位测试音使用「每 1.5 秒一短哔（660Hz，260ms）」的模式：
					// 与真实声音/环境噪声截然不同，一听即知是占位信号，
					// 避免连续双频正弦被误认为电流声或杂音。
					t := float64(sampleIndex) / float64(SampleRate)
					phase := math.Mod(t, 1.5)
					var val float32
					if phase < 0.26 {
						amp := 0.22 * math.Min(1.0, phase/0.02) * math.Min(1.0, (0.26-phase)/0.02)
						val = float32(math.Sin(2*math.Pi*660*t) * amp)
					}

					offset := i * FrameSize
					// 立体声交错 float32（Little Endian）
					lf := math.Float32bits(val)
					buf[offset] = byte(lf)
					buf[offset+1] = byte(lf >> 8)
					buf[offset+2] = byte(lf >> 16)
					buf[offset+3] = byte(lf >> 24)
					buf[offset+4] = byte(lf)
					buf[offset+5] = byte(lf >> 8)
					buf[offset+6] = byte(lf >> 16)
					buf[offset+7] = byte(lf >> 24)

					sampleIndex++
				}

				if e.onChunk != nil {
					chunkCopy := make([]byte, 4+len(buf))
					copy(chunkCopy[:4], TagSystemAudio)
					copy(chunkCopy[4:], buf)
					e.onChunk(chunkCopy)
				}
			}
		}
	}()
}
