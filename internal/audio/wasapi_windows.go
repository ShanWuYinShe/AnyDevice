//go:build windows

package audio

// Windows WASAPI Loopback 捕获（纯 Go syscall 实现，不依赖 miniaudio）。
//
// 为什么自研：miniaudio 的 loopback 实现存在两个已实证的问题—
//  1. 不处理 AUDCLNT_BUFFERFLAGS_SILENT，静音段返回未定义数据（电流声）；
//  2. 固定回调周期与 WASAPI 设备周期不匹配时约一半回调拿到空数据，
//     形成 "20ms 声音 / 20ms 静音" 交替（嘟嘟声）。
// 本实现事件驱动读取音频包，精确处理 SILENT 标志与设备原生格式
// （float32/int16/int24/int32，任意采样率/声道），统一输出 48kHz 立体声 float32
// （float 全链防削波：采集→传输→播放全程不落 int16）。

import (
	"context"
	"fmt"
	"math"
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"any_device/internal/util"
)

var (
	ole32    = syscall.NewLazyDLL("ole32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")

	procCoInitializeEx   = ole32.NewProc("CoInitializeEx")
	procCoUninitialize   = ole32.NewProc("CoUninitialize")
	procCoCreateInstance = ole32.NewProc("CoCreateInstance")
	procCoTaskMemFree    = ole32.NewProc("CoTaskMemFree")
	procCloseHandle      = kernel32.NewProc("CloseHandle")

	// avrt.dll：MMCSS 多媒体调度服务——捕获线程注册为 "Audio" 任务后
	// 系统优先调度（游戏高负载下不被饿死，避免缓冲溢出撕裂）
	avrt                                = syscall.NewLazyDLL("avrt.dll")
	procAvSetMmThreadCharacteristicsW   = avrt.NewProc("AvSetMmThreadCharacteristicsW")
	procAvRevertMmThreadCharacteristics = avrt.NewProc("AvRevertMmThreadCharacteristics")
)

const (
	coinitMultithreaded    = 0x0
	clsctxAll              = 0x17
	audclntShareModeShared = 0
	// AUDCLNT_STREAMFLAGS_LOOPBACK：loopback 捕获（轮询读取，不支持事件驱动）
	audclntStreamFlagsLoopback = 0x00020000
	// AUDCLNT_BUFFERFLAGS_SILENT：本段静音（数据未定义，必须按静音处理）
	audclntBufferFlagsSilent        = 0x2
	audclntBufferFlagsDiscontinuity = 0x1 // 数据流断点：有包被丢弃/覆盖（撕裂）
	waveFormatExtensible            = 0xFFFE
	waveFormatIEEEFloat             = 0x0003

	// WAVEFORMATEX 的**逻辑**长度是 18 字节（2+2+4+4+2+2+2）。Go 结构体因
	// uint32 对齐实际占 20 字节，取扩展区绝对偏移时必须用逻辑长度，
	// 不能用 unsafe.Sizeof——曾因此把 SubFormat GUID 读偏 2 字节，
	// float32 设备被误判成 int32，采到的全是垃圾样点。
	// WAVEFORMATEXTENSIBLE 扩展紧随 18 字节之后：
	//   wValidBitsPerSample uint16 (2) → dwChannelMask uint32 (4) → SubFormat GUID (16)
	waveFormatExSize = 18
	subFormatOffset  = waveFormatExSize + 2 + 4 // = 24

	// 统一输出格式
	outSampleRate = 48000
)

type guid struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

var (
	clsidMMDeviceEnumerator = guid{0xBCDE0395, 0xE52F, 0x467C, [8]byte{0x8E, 0x3D, 0xC4, 0x57, 0x92, 0x91, 0x69, 0x2E}}
	iidIMMDeviceEnumerator  = guid{0xA95664D2, 0x9614, 0x4F35, [8]byte{0xA7, 0x46, 0xDE, 0x8D, 0xB6, 0x36, 0x17, 0xE6}}
	iidIAudioClient         = guid{0x1CB9AD4C, 0xDBFA, 0x4C32, [8]byte{0xB1, 0x78, 0xC2, 0xF5, 0x68, 0xA7, 0x03, 0xB2}}
	iidIAudioCaptureClient  = guid{0xC8ADBD64, 0xE71E, 0x48A0, [8]byte{0xA4, 0xDE, 0x18, 0x5C, 0x39, 0x5C, 0xD3, 0x17}}
)

// callCom 调用 COM 接口 vtable 上第 index 个方法（0-based，含 IUnknown 前 3 个方法）。
func callCom(this unsafe.Pointer, index int, args ...uintptr) uintptr {
	vtbl := *(*unsafe.Pointer)(this)
	fn := *(*uintptr)(unsafe.Add(vtbl, index*int(unsafe.Sizeof(uintptr(0)))))
	all := make([]uintptr, 0, len(args)+1)
	all = append(all, uintptr(this))
	all = append(all, args...)
	ret, _, _ := syscall.SyscallN(fn, all...)
	return ret
}

func comRelease(p unsafe.Pointer) {
	if p != nil {
		callCom(p, 2)
	}
}

func hrFailed(hr uintptr) bool { return int32(hr) < 0 }

// waveFormatEx 与 WAVEFORMATEX 布局一致；cbSize 后可能跟随 WAVEFORMATEXTENSIBLE 扩展。
type waveFormatEx struct {
	FormatTag      uint16
	Channels       uint16
	SamplesPerSec  uint32
	AvgBytesPerSec uint32
	BlockAlign     uint16
	BitsPerSample  uint16
	CbSize         uint16
}

// wasapiCapture 封装一次 WASAPI Loopback 会话。
type wasapiCapture struct {
	enumerator    unsafe.Pointer
	device        unsafe.Pointer
	audioClient   unsafe.Pointer
	captureClient unsafe.Pointer
	event         uintptr

	// 设备原生格式
	srcIsFloat  bool
	srcChannels int
	srcRate     int
	srcBits     int

	// 流式重采样状态（原生采样率 → 48kHz）
	resampleRatio float64 // srcRate / 48000
	resampleFrac  float64 // 下一输出点在包内的浮点起始位置（可为负，跨包保留小数部分）

	// DC 高通滤波状态（一阶 IIR，20Hz 截止，去除设备直流偏移）。
	// 部分音频端点（如 HDMI）在无音频播放时 loopback 数据含巨大直流偏移，
	// 直接播放会造成低频"爆炸"声；高通去除 <20Hz 能量，对音频内容无损。
	hpX1L, hpY1L float64
	hpX1R, hpY1R float64
	lastL, lastR float64 // 上一包最后一帧（跨包插值用）
	haveLast     bool

	// DISCONTINUITY 诊断状态（仅捕获 goroutine 读写，无并发）：
	// discFrames 累计丢弃的撕裂帧数，lastDiscLog 上次限频日志时刻。
	// 持续 overrun 时每个断点包都打日志会每秒上百条，日志 IO 反向
	// 加剧负载，故限频每秒 1 条并在日志里带上累计值。
	discFrames  int64
	lastDiscLog time.Time
}

// Close 释放全部 COM 资源与事件句柄。
func (w *wasapiCapture) Close() {
	if w.captureClient != nil {
		comRelease(w.captureClient)
		w.captureClient = nil
	}
	if w.audioClient != nil {
		callCom(w.audioClient, 11) // Stop
		comRelease(w.audioClient)
		w.audioClient = nil
	}
	if w.device != nil {
		comRelease(w.device)
		w.device = nil
	}
	if w.enumerator != nil {
		comRelease(w.enumerator)
		w.enumerator = nil
	}
	if w.event != 0 {
		procCloseHandle.Call(w.event)
		w.event = 0
	}
}

// startNativeSystemCapture 启动自研 WASAPI Loopback 捕获。
// 成功时在后台 goroutine 中持续回调 onPCM（48kHz float32 立体声交错），
// 并返回该 goroutine 的退出确认 channel：ctx 取消后捕获 goroutine 退出
// （含 COM 清理）时关闭。调用方（Engine.Stop）必须等待其关闭后再重建
// 采集——快速 Stop→Start 时旧 goroutine 的 emitPCM 裸读 e.encQueue 等
// Engine 字段，不等退出就重新赋值会构成数据竞争。
//
// 线程亲和：COM 的 CoInitializeEx/CoUninitialize 必须同线程配对，且 Go
// goroutine 会在调用间迁移线程。原实现 Init 在调用方 goroutine、Uninit
// 在捕获 goroutine，违反配对契约。现在初始化、捕获循环与清理全部在
// 同一 goroutine 内完成并用 LockOSThread 钉死单一线程；初始化结果经
// ready 通道同步回调用方，保持原有的同步错误语义（失败回退 miniaudio）。
func startNativeSystemCapture(ctx context.Context, onPCM func([]byte)) (<-chan struct{}, error) {
	for _, p := range []*syscall.LazyProc{procCoInitializeEx, procCoCreateInstance, procCoTaskMemFree} {
		if err := p.Find(); err != nil {
			return nil, fmt.Errorf("WASAPI 依赖不可用: %w", err)
		}
	}

	// initialized 由下方 start 闭包设置、goroutine 清理段读取，二者同 goroutine
	var initialized bool
	start := func() (*wasapiCapture, error) {
		w := &wasapiCapture{}
		hr, _, _ := procCoInitializeEx.Call(0, coinitMultithreaded)
		if !hrFailed(hr) || int32(hr) == 1 { // S_FALSE：当前线程已初始化
			initialized = true
		}
		fail := func(msg string, hr uintptr) error {
			w.Close()
			if initialized {
				procCoUninitialize.Call()
			}
			return fmt.Errorf("WASAPI: %s (hr=%#x)", msg, uint32(hr))
		}

		// IMMDeviceEnumerator
		var ppv unsafe.Pointer
		hr, _, _ = procCoCreateInstance.Call(
			uintptr(unsafe.Pointer(&clsidMMDeviceEnumerator)), 0, clsctxAll,
			uintptr(unsafe.Pointer(&iidIMMDeviceEnumerator)),
			uintptr(unsafe.Pointer(&ppv)))
		if hrFailed(hr) || ppv == nil {
			return nil, fail("创建设备枚举器失败", hr)
		}
		w.enumerator = ppv

		// GetDefaultAudioEndpoint(eRender=0, eConsole=0)
		ppv = nil
		hr = callCom(w.enumerator, 4, 0, 0, uintptr(unsafe.Pointer(&ppv)))
		if hrFailed(hr) || ppv == nil {
			return nil, fail("获取默认输出设备失败", hr)
		}
		w.device = ppv

		// Activate(IAudioClient)
		ppv = nil
		hr = callCom(w.device, 3,
			uintptr(unsafe.Pointer(&iidIAudioClient)), clsctxAll, 0,
			uintptr(unsafe.Pointer(&ppv)))
		if hrFailed(hr) || ppv == nil {
			return nil, fail("激活 IAudioClient 失败", hr)
		}
		w.audioClient = ppv

		// GetMixFormat：设备原生混音格式（Initialize 需要显式传入，最后再释放）
		var pFormat *waveFormatEx
		hr = callCom(w.audioClient, 8, uintptr(unsafe.Pointer(&pFormat)))
		if hrFailed(hr) || pFormat == nil {
			return nil, fail("获取混音格式失败", hr)
		}
		if err := w.parseFormat(pFormat); err != nil {
			procCoTaskMemFree.Call(uintptr(unsafe.Pointer(pFormat)))
			w.Close()
			if initialized {
				procCoUninitialize.Call()
			}
			return nil, err
		}

		// Initialize：共享模式 + LOOPBACK（轮询模式）。
		// 注意：WASAPI 的 loopback 捕获不支持事件驱动（AUDCLNT_STREAMFLAGS_EVENTCALLBACK）——
		// 事件在该模式下不会按音频周期可靠触发，实测会造成约一半数据包被当作
		// SILENT 空包、以及数据重复读取（宽带翻倍、20ms 声音/20ms 静音交替）。
		// 正确做法是轮询（见 loop 中的 sleep + GetNextPacketSize 循环）。
		//
		// 缓冲给足 200ms：捕获 goroutine 与游戏等高负载应用共享 CPU，调度
		// 停顿一旦超过缓冲时长，WASAPI 会覆盖未读取的包（数据撕裂=破音）。
		// 200ms 缓冲 + 5ms 轮询可扛住数百毫秒级的调度停顿；延迟代价仅 200ms。
		const hnsBufferDuration = 2000000 // 200ms（100ns 单位）
		hr = callCom(w.audioClient, 3,
			audclntShareModeShared,
			uintptr(audclntStreamFlagsLoopback),
			hnsBufferDuration, 0,
			uintptr(unsafe.Pointer(pFormat)), 0)
		procCoTaskMemFree.Call(uintptr(unsafe.Pointer(pFormat)))
		if hrFailed(hr) {
			return nil, fail("Initialize 失败", hr)
		}

		// GetService(IAudioCaptureClient)
		ppv = nil
		hr = callCom(w.audioClient, 14,
			uintptr(unsafe.Pointer(&iidIAudioCaptureClient)),
			uintptr(unsafe.Pointer(&ppv)))
		if hrFailed(hr) || ppv == nil {
			return nil, fail("获取捕获客户端失败", hr)
		}
		w.captureClient = ppv

		hr = callCom(w.audioClient, 10) // Start
		if hrFailed(hr) {
			return nil, fail("Start 失败", hr)
		}
		util.Logf("[音频] 自研 WASAPI Loopback 已启动（设备格式 %.1fkHz %dch %dbit%s，输出 48kHz 立体声）",
			float64(w.srcRate)/1000, w.srcChannels, w.srcBits, map[bool]string{true: " float", false: ""}[w.srcIsFloat])

		return w, nil
	}

	ready := make(chan error, 1)
	exited := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		// 退出确认：无论初始化失败还是捕获循环结束，close(exited) 都是
		// 本 goroutine 的最后一个动作，Stop 侧据此确认 emitPCM 不会再被调用
		defer close(exited)

		w, err := start()
		ready <- err
		if err != nil || w == nil {
			return
		}
		defer func() {
			w.Close()
			if initialized {
				procCoUninitialize.Call()
			}
		}()

		// 注册 MMCSS "Audio" 任务：游戏等高负载下系统优先调度本线程，
		// 避免 WASAPI 缓冲溢出造成数据撕裂（破音）
		if err := procAvSetMmThreadCharacteristicsW.Find(); err == nil {
			var idx uint32
			namePtr, _ := syscall.UTF16PtrFromString("Audio")
			if hTask, _, _ := procAvSetMmThreadCharacteristicsW.Call(uintptr(unsafe.Pointer(namePtr)), uintptr(unsafe.Pointer(&idx))); hTask != 0 {
				defer procAvRevertMmThreadCharacteristics.Call(hTask)
			}
		}
		w.loop(ctx, onPCM)
	}()
	return exited, <-ready
}

// parseFormat 解析 WAVEFORMATEX / WAVEFORMATEXTENSIBLE。
func (w *wasapiCapture) parseFormat(p *waveFormatEx) error {
	w.srcChannels = int(p.Channels)
	w.srcRate = int(p.SamplesPerSec)
	w.srcBits = int(p.BitsPerSample)
	if w.srcChannels < 1 || w.srcRate < 8000 || w.srcBits < 8 {
		return fmt.Errorf("WASAPI: 无法识别的混音格式 (channels=%d, rate=%d, bits=%d)", w.srcChannels, w.srcRate, w.srcBits)
	}
	w.srcIsFloat = p.FormatTag == waveFormatIEEEFloat
	if p.FormatTag == waveFormatExtensible {
		if p.CbSize < 22 {
			return fmt.Errorf("WASAPI: WAVEFORMATEXTENSIBLE 扩展长度异常 (cbSize=%d)", p.CbSize)
		}
		// WAVEFORMATEXTENSIBLE 扩展布局（紧接 WAVEFORMATEX 的 18 字节之后）：
		//   wValidBitsPerSample uint16（2 字节）
		//   dwChannelMask       uint32（4 字节）
		//   SubFormat           GUID （16 字节，偏移 +6）
		// KSDATAFORMAT_SUBTYPE_IEEE_FLOAT 的 Data1 = 3；PCM 的 Data1 = 1
		sub := (*guid)(unsafe.Add(unsafe.Pointer(p), subFormatOffset))
		w.srcIsFloat = sub.Data1 == 3
	}
	w.resampleRatio = float64(w.srcRate) / float64(outSampleRate)
	w.resampleFrac = 0
	return nil
}

// loop 事件驱动读取音频包。
func (w *wasapiCapture) loop(ctx context.Context, onPCM func([]byte)) {
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		// 轮询读取所有可用包（loopback 不支持事件驱动）
		for {
			var packetFrames uint32
			hr := callCom(w.captureClient, 5, uintptr(unsafe.Pointer(&packetFrames)))
			if hrFailed(hr) || packetFrames == 0 {
				break
			}
			var pData unsafe.Pointer
			var nframes uint32
			var flags uint32
			hr = callCom(w.captureClient, 3,
				uintptr(unsafe.Pointer(&pData)),
				uintptr(unsafe.Pointer(&nframes)),
				uintptr(unsafe.Pointer(&flags)), 0, 0)
			if hrFailed(hr) || pData == nil || nframes == 0 {
				break
			}

			var pcm []byte
			if flags&audclntBufferFlagsDiscontinuity != 0 {
				// 撕裂包（缓冲溢出/流断点）：包内数据不可信，丢弃并以静音
				// 维持时间轴——输出撕裂数据才是可闻"破音"的来源。
				// 日志限频每秒最多 1 条：持续 overrun 时断点包每秒可达上百个，
				// 逐包打日志的 IO 反向加剧负载（音频线程被日志拖慢 → 更多 overrun）。
				w.discFrames += int64(nframes)
				if now := time.Now(); now.Sub(w.lastDiscLog) >= time.Second {
					util.Logf("[音频] 检测到数据流断点（DISCONTINUITY），丢弃 %d 帧撕裂数据（本次捕获累计丢弃 %d 帧）", nframes, w.discFrames)
					w.lastDiscLog = now
				}
				pcm = w.renderSilence(int(nframes))
			} else if flags&audclntBufferFlagsSilent != 0 {
				// 静音段：缓冲区数据未定义，按静音输出（miniaudio 缺失的关键处理）
				pcm = w.renderSilence(int(nframes))
			} else {
				frames := unsafe.Slice((*byte)(pData), int(nframes)*w.frameBytes())
				pcm = w.convert(frames, int(nframes))
			}
			callCom(w.captureClient, 4, uintptr(nframes)) // ReleaseBuffer

			if len(pcm) > 0 && onPCM != nil {
				onPCM(pcm)
			}
			if ctx.Err() != nil {
				return
			}
		}
	}
}

// frameBytes 一帧的字节数。
func (w *wasapiCapture) frameBytes() int {
	return w.srcChannels * w.srcBits / 8
}

// readChannel 从一帧中读取第 ch 声道，返回归一化值（正常 -1..1；
// float 混音可能 >1.0——全链 float 传输下不削波，交给播放端限幅器）。
func (w *wasapiCapture) readChannel(data []byte, frame int, ch int) float64 {
	base := frame*w.frameBytes() + ch*w.srcBits/8
	if base+w.srcBits/8 > len(data) {
		return 0
	}
	switch {
	case w.srcIsFloat && w.srcBits == 32:
		v := math.Float32frombits(*(*uint32)(unsafe.Pointer(&data[base])))
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return 0
		}
		return float64(v)
	case w.srcBits == 16:
		return float64(int16(*(*uint16)(unsafe.Pointer(&data[base])))) / 32768.0
	case w.srcBits == 24:
		v := int32(data[base]) | int32(data[base+1])<<8 | int32(data[base+2])<<16
		if v&0x800000 != 0 {
			v -= 1 << 24
		}
		return float64(v) / 8388608.0
	case w.srcBits == 32:
		v := int32(*(*uint32)(unsafe.Pointer(&data[base])))
		return float64(v) / 2147483648.0
	}
	return 0
}

// appendFloat32Frame 编码一帧立体声 float32（小端交错）。
// 不做钳位：float 域全程保真，超过 1.0 的峰值交给播放端软限幅器平滑处理。
func (w *wasapiCapture) appendFloat32Frame(buf []byte, l, r float64) []byte {
	lb := math.Float32bits(float32(l))
	rb := math.Float32bits(float32(r))
	buf = append(buf,
		byte(lb), byte(lb>>8), byte(lb>>16), byte(lb>>24),
		byte(rb), byte(rb>>8), byte(rb>>16), byte(rb>>24))
	return buf
}

// convert 原生帧序列 → 48kHz 立体声 float32 交错（流式线性重采样，跨包保留小数位置）。
func (w *wasapiCapture) convert(data []byte, nframes int) []byte {
	// 目标输出帧数（含跨包余量）
	outCap := int(float64(nframes)/w.resampleRatio) + 2
	out := make([]byte, 0, outCap*8)

	// 快路径：48kHz 直通（无重采样损失）
	if w.srcRate == outSampleRate {
		for i := 0; i < nframes; i++ {
			l := w.readChannel(data, i, 0)
			r := l
			if w.srcChannels > 1 {
				r = w.readChannel(data, i, 1)
			}
			out = w.appendFrame(out, l, r)
		}
		if nframes > 0 {
			w.lastL = w.readChannel(data, nframes-1, 0)
			w.lastR = w.lastL
			if w.srcChannels > 1 {
				w.lastR = w.readChannel(data, nframes-1, 1)
			}
			w.haveLast = true
		}
		return out
	}

	// 重采样：pos 为本包内的浮点位置（可为负，表示需要上一包最后一帧插值）
	pos := w.resampleFrac
	for {
		if pos >= float64(nframes)-1 {
			break // 末尾一个采样点留到下一包（需要右邻样本做插值）
		}
		i := int(math.Floor(pos))
		a := pos - float64(i)

		var l0, r0, l1, r1 float64
		if i < 0 {
			if !w.haveLast {
				if pos < -1 {
					break
				}
				l0, r0 = 0, 0
			} else {
				l0, r0 = w.lastL, w.lastR
			}
			l1 = w.readChannel(data, 0, 0)
			r1 = l1
			if w.srcChannels > 1 {
				r1 = w.readChannel(data, 0, 1)
			}
		} else {
			l0 = w.readChannel(data, i, 0)
			r0 = l0
			if w.srcChannels > 1 {
				r0 = w.readChannel(data, i, 1)
			}
			l1 = w.readChannel(data, i+1, 0)
			r1 = l1
			if w.srcChannels > 1 {
				r1 = w.readChannel(data, i+1, 1)
			}
		}
		out = w.appendFrame(out,
			l0+(l1-l0)*a,
			r0+(r1-r0)*a)
		pos += w.resampleRatio
	}
	// 保存跨包状态
	if nframes > 0 {
		w.lastL = w.readChannel(data, nframes-1, 0)
		w.lastR = w.lastL
		if w.srcChannels > 1 {
			w.lastR = w.readChannel(data, nframes-1, 1)
		}
		w.haveLast = true
	}
	w.resampleFrac = pos - float64(nframes)
	return out
}

// renderSilence 生成与输入时长等价的静音输出，并同步推进重采样状态
// （静音段同样消耗时间轴，否则恢复音频后输出节奏会漂移）。
func (w *wasapiCapture) renderSilence(nframes int) []byte {
	pos := w.resampleFrac
	outFrames := 0
	for pos < float64(nframes) {
		pos += w.resampleRatio
		outFrames++
	}
	w.resampleFrac = pos - float64(nframes)
	return make([]byte, outFrames*8) // float32 立体声帧 = 8 字节
}

// dcHighPass 一阶 IIR 高通（20Hz 截止 @48kHz），去除设备直流偏移。
// 无音频播放时部分端点（HDMI 等）的 loopback 数据带巨大 DC 分量，
// 直出会造成低频爆炸声；高通对正常音频内容无影响。
func (w *wasapiCapture) dcHighPass(x float64, x1, y1 *float64) float64 {
	const alpha = 0.99739 // 1/(1+2π·20/48000)
	y := alpha * (*y1 + x - *x1)
	*x1 = x
	*y1 = y
	return y
}

// appendFrame 应用 DC 高通后追加一帧立体声 float32。
func (w *wasapiCapture) appendFrame(buf []byte, l, r float64) []byte {
	l = w.dcHighPass(l, &w.hpX1L, &w.hpY1L)
	r = w.dcHighPass(r, &w.hpX1R, &w.hpY1R)
	return w.appendFloat32Frame(buf, l, r)
}
