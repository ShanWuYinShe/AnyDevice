package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"any_device/internal/audio"
	"any_device/internal/discovery"
	"any_device/internal/keyboard"
	"any_device/internal/mouse"
	"any_device/internal/util"

	"github.com/gorilla/websocket"
)

// PeerMappingState stores what the local user chooses to map from a specific remote peer.
type PeerMappingState struct {
	PlaySystemAudioLocal bool   `json:"play_system_audio_local"`
	PlayMicAudioLocal    bool   `json:"play_mic_audio_local"`
	ExecuteMouseLocal    bool   `json:"execute_mouse_local"`
	ExecuteKeyboardLocal bool   `json:"execute_keyboard_local"`
	ConnectionStatus     string `json:"connection_status"` // "connected", "connecting", "disconnected", "error"
	LatencyMs            int64  `json:"latency_ms"`
	LastError            string `json:"last_error,omitempty"`

	// 对端推流到本机的实际码率（KiB/s，服务端按 ~2 秒窗口统计）。
	// 这是「网络侧」字节率：Opus 约 16 KB/s，旧版对端 float32 PCM 约 350–380 KB/s。
	// UI 必须显示这个值而不是本机窗口收到的字节数——原生窗口收到的是解码后的
	// PCM（约 375 KB/s），比真实网络码率大 24 倍，会把带宽显示成假的。
	RxSystemAudioKBps int `json:"rx_system_audio_kbps"`
	RxMicAudioKBps    int `json:"rx_mic_audio_kbps"`

	// 网络延迟：与对端 WebSocket 的 ping RTT（ms，每 ~3s 更新；0=未知）。
	// 单程网络延迟约 RTT/2（LAN 上通常 <5ms）。
	NetRttMs int `json:"net_rtt_ms"`

	// 对端（发送端）上报的音频链路延迟分项；nil=旧版对端未上报。
	// UI 用它区分「延迟发生在发送端（采集/编码/发送队列）」还是本机接收端。
	SenderSysLatency *SenderLatencyStats `json:"sender_sys_latency,omitempty"`
	SenderMicLatency *SenderLatencyStats `json:"sender_mic_latency,omitempty"`

	// Backward compatibility fields
	PlayAudioLocal bool `json:"play_audio_local"`
}

// UnifiedPeer is the clean, discoverer-centric peer model exposed to the UI.
type UnifiedPeer struct {
	ID       string                       `json:"id"`
	Name     string                       `json:"name"`
	Alias    string                       `json:"alias,omitempty"` // 本机备注（后端已把 Name 解析为“备注优先”的显示名）
	OS       string                       `json:"os"`
	IP       string                       `json:"ip"`
	Port     int                          `json:"port"`
	Target   string                       `json:"target"`
	Online   bool                         `json:"online"`
	Provides discovery.DeviceCapabilities `json:"provides"`
	Mapping  PeerMappingState             `json:"mapping"`
	LastSeen string                       `json:"last_seen"`
	IsManual bool                         `json:"is_manual"`
	Source   string                       `json:"source,omitempty"` // beacon=自动发现 inbound=外部UI接入 manual=手动添加
}

type peerConnection struct {
	conn      *websocket.Conn
	cancel    context.CancelFunc
	startTime time.Time
	// writeMu 串行化对该连接的写：gorilla/websocket 禁止并发写，
	// SetMapping（HTTP handler goroutine）与 connectAndLoop（连接 goroutine）
	// 都会写握手，无互斥时会 panic 或帧交错（2026-10-24 审查发现）。
	writeMu sync.Mutex
	// decoders 按音频流 tag 懒创建的 Opus→float32 PCM 解码器：
	// 本机 UI 客户端（Wails macOS WKWebView / Safari）没有 WebCodecs
	// AudioDecoder，转发对端音频时需要服务端先解码成 PCM 再下发。
	decoders map[string]*audio.OpusDecoder
	// peerOS 对端 OS：旧版对端没有 wheel_unit 字段时，用它推断滚轮单位。
	peerOS string
	// wheelAccum 滚轮余量：Windows notch 增量换算成 macOS 行单位时累积
	// （精度触控板的 1/40 增量会累积到一格再滚）。仅本机为 macOS 时使用。
	wheelAccum int
}

// peerOS 返回对端 OS（用于旧版对端缺少 wheel_unit 时推断滚轮单位）。
// 仅在建立连接时调用一次，不在高频路径上。
func (pm *PeerManager) peerOS(peerID string) string {
	if pm.discovery == nil {
		return ""
	}
	for _, p := range pm.discovery.GetPeers() {
		if p.ID == peerID {
			return p.OS
		}
	}
	return ""
}

// writeJSON 对对端连接的串行化写入口：所有 WriteJSON 必须经此发送。
func (pc *peerConnection) writeJSON(v interface{}) error {
	pc.writeMu.Lock()
	defer pc.writeMu.Unlock()
	// 出站写超时 5s（与 hub.writePump 同口径）：假死对端（TCP 未断但不收
	// 数据）会让 WriteJSON 无限阻塞，挂住 SetMapping 的 HTTP handler 与
	// connectAndLoop 的连接 goroutine。
	_ = pc.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return pc.conn.WriteJSON(v)
}

// peerRetry 承载一个对端会话的自动重连控制器：cancel 供 disconnect 立即
// 打断重连等待/读循环；sessionCtx 用于会话收尾时与 ensureConnected 侧的
// cancel 配对，防 context 泄漏。
type peerRetry struct {
	sessionCtx context.Context
	cancel     context.CancelFunc
}

type PeerManager struct {
	discovery *discovery.Service
	hub       *Hub
	mappings  map[string]*PeerMappingState
	conns     map[string]*peerConnection
	// retries：仍在生命周期内的对端会话（连接中/退避重试中/已连接）。
	// 存在即表示 ensureConnected 不应再起第二个会话。
	retries map[string]*peerRetry
	mu      sync.RWMutex

	// 自动重连退避参数（测试注入短值用）：1s 起步、30s 上限
	reconnectInitial time.Duration
	reconnectMax     time.Duration
	// reconnectStableAfter：连接存活达到该时长，断开后才把退避重置回起点。
	// 低于它视为「握手成功即断」的 flapping 对端，退避继续翻倍——否则对方
	// 崩溃循环或被异类服务占用端口时，本机会以约 1 次/秒的节奏无限重拨。
	reconnectStableAfter time.Duration
}

func NewPeerManager(disc *discovery.Service, hub *Hub) *PeerManager {
	return &PeerManager{
		discovery:            disc,
		hub:                  hub,
		mappings:             make(map[string]*PeerMappingState),
		conns:                make(map[string]*peerConnection),
		retries:              make(map[string]*peerRetry),
		reconnectInitial:     time.Second,
		reconnectMax:         30 * time.Second,
		reconnectStableAfter: 10 * time.Second,
	}
}

// viewerHost 从 remoteAddr 提取纯 IP（去端口与 IPv6 方括号）。
func viewerHost(addr string) string {
	host := addr
	if h, _, err := net.SplitHostPort(addr); err == nil {
		host = h
	}
	return strings.Trim(host, "[]")
}

// ListPeers returns all discovered peers with their current local mapping settings.
// viewerIP 是发起本次请求的客户端 IP：
// 手机/另一台电脑打开本 UI 时会被服务端登记为“入站对端”，
// 若不按查看者过滤，该设备自己的列表里会永远出现一台“自己”
// （用户报告的“设备列表一直显示自己”的根因），因此这里按 IP 剔除。
func (pm *PeerManager) ListPeers(viewerIP string) []UnifiedPeer {
	discPeers := pm.discovery.GetPeers()

	pm.mu.RLock()
	defer pm.mu.RUnlock()

	result := make([]UnifiedPeer, 0, len(discPeers))
	for _, dp := range discPeers {
		// 手动添加的条目豁免（回环双实例调试）；isSelfUnlocked 语义由
		// discovery.AddManualPeer 时把关，这里只豁免 IsLocalIP 过滤
		if !dp.IsManual && (pm.discovery.IsSelf(dp.ID, dp.IP, dp.Port) || util.IsLocalIP(dp.IP) || util.IsLocalIP(dp.Target)) {
			continue
		}
		// 按“查看者”剔除查看者自己（手机/外部浏览器接入被登记为入站对端，
		// 不过滤就会在自己的列表里看到自己）；手动添加的条目豁免——
		// 本机浏览器调试回环双实例时，手动添加的 127.0.0.1 对端必须可见
		if viewerIP != "" && viewerIP == viewerHost(dp.IP) && !dp.IsManual {
			continue
		}

		mapping, exists := pm.mappings[dp.ID]
		if !exists {
			mapping = &PeerMappingState{
				ConnectionStatus: "disconnected",
			}
		}

		result = append(result, UnifiedPeer{
			ID:       dp.ID,
			Name:     dp.Name,
			Alias:    dp.Alias,
			OS:       dp.OS,
			IP:       dp.IP,
			Port:     dp.Port,
			Target:   dp.Target,
			Online:   dp.Online,
			Provides: dp.Provides,
			Mapping:  *mapping,
			LastSeen: dp.LastSeen.Format("15:04:05"),
			IsManual: dp.IsManual,
			Source:   string(dp.Source),
		})
	}
	return result
}

// AddManualPeer adds a peer by IP:port and returns it.
func (pm *PeerManager) AddManualPeer(target, name string) (UnifiedPeer, error) {
	dp := pm.discovery.AddManualPeer(target, name)
	if dp == nil {
		return UnifiedPeer{}, fmt.Errorf("无法添加该地址 (不能添加本机作为对端设备)")
	}
	// 手动添加没有发现广播，能力（provides）为空会让 UI 禁用全部映射按钮；
	// 异步拉取对端 /api/self 补全，失败静默（对端可能尚未就绪）。
	go pm.probeManualPeer(dp.ID, dp.Target)
	return UnifiedPeer{
		ID:       dp.ID,
		Name:     dp.Name,
		OS:       dp.OS,
		IP:       dp.IP,
		Port:     dp.Port,
		Target:   dp.Target,
		Online:   dp.Online,
		Provides: dp.Provides,
		Mapping: PeerMappingState{
			ConnectionStatus: "disconnected",
		},
		LastSeen: dp.LastSeen.Format("15:04:05"),
		IsManual: true,
	}, nil
}

// probeManualPeer 异步探测手动添加对端的能力信息（/api/self → provides/OS），
// 让「手动添加 IP」也能正常显示对端能力并映射（此前 provides 为空导致按钮全禁用）。
func (pm *PeerManager) probeManualPeer(peerID, target string) {
	if pm.discovery == nil || target == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+target+"/api/self", nil)
	if err != nil {
		return
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return
	}
	var self struct {
		OS       string                       `json:"os"`
		Provides discovery.DeviceCapabilities `json:"provides"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&self); err != nil {
		return
	}
	pm.discovery.UpdatePeerCapabilities(peerID, self.OS, self.Provides)
}

// RenamePeer assigns a custom name or alias to a peer.
func (pm *PeerManager) RenamePeer(peerID, newName string) error {
	newName = strings.TrimSpace(newName)
	if newName == "" {
		return fmt.Errorf("设备名称不能为空")
	}
	if !pm.discovery.RenamePeer(peerID, newName) {
		return fmt.Errorf("未找到该对端设备")
	}
	return nil
}

// SetMapping updates the discoverer's local mapping decisions for a peer.
func (pm *PeerManager) SetMapping(peerID string, playSystemAudio, playMicAudio, executeMouse, executeKeyboard *bool) error {
	pm.mu.Lock()
	mapping, exists := pm.mappings[peerID]
	if !exists {
		mapping = &PeerMappingState{
			ConnectionStatus: "disconnected",
		}
		pm.mappings[peerID] = mapping
	}

	if playSystemAudio != nil {
		mapping.PlaySystemAudioLocal = *playSystemAudio
		mapping.PlayAudioLocal = *playSystemAudio
	}
	if playMicAudio != nil {
		mapping.PlayMicAudioLocal = *playMicAudio
	}
	if executeMouse != nil {
		mapping.ExecuteMouseLocal = *executeMouse
	}
	if executeKeyboard != nil {
		mapping.ExecuteKeyboardLocal = *executeKeyboard
	}
	// 关闭音频映射后立即清零码率，避免重开映射前卡片展示上次的旧数值
	if playSystemAudio != nil && !*playSystemAudio {
		mapping.RxSystemAudioKBps = 0
	}
	if playMicAudio != nil && !*playMicAudio {
		mapping.RxMicAudioKBps = 0
	}

	needsConn := mapping.PlaySystemAudioLocal || mapping.PlayMicAudioLocal || mapping.ExecuteMouseLocal || mapping.ExecuteKeyboardLocal
	pm.mu.Unlock()

	// Find peer target
	var target string
	for _, dp := range pm.discovery.GetPeers() {
		if dp.ID == peerID {
			target = dp.Target
			break
		}
	}
	if target == "" {
		return fmt.Errorf("找不到该对端设备信息")
	}

	if needsConn {
		pm.ensureConnected(peerID, target)
	} else {
		pm.disconnect(peerID)
		return nil
	}

	// 若本次决策关闭了本地鼠标或键盘执行，立即释放可能卡住的按钮与按键
	if executeMouse != nil && !*executeMouse {
		mouse.ReleaseAllButtons()
	}
	if executeKeyboard != nil && !*executeKeyboard {
		keyboard.ReleaseAll()
	}

	// 连接已建立时同步推送最新订阅声明：中途追加映射（如再开鼠标/键盘）
	// 无需断开重连，对端 hub 会按声明开关对应流转发。
	pm.mu.RLock()
	connObj, connected := pm.conns[peerID]
	var snap PeerMappingState
	if connected && pm.mappings[peerID] != nil {
		snap = *pm.mappings[peerID]
	}
	pm.mu.RUnlock()
	if connected && connObj != nil && connObj.conn != nil {
		_ = connObj.writeJSON(pm.mappingHandshake(snap))
	}

	return nil
}

// mappingHandshake 依据本地映射决策生成发给对端的握手声明：
//   - 订阅部分（audio/sys_audio/mic_audio/mouse/keyboard）：对端 hub 按此决定
//     是否把对应流转发给本连接。sys_audio/mic_audio 是新协议的按流订阅——
//     只映射系统声时对端不必采集麦克风（省 CPU、避免麦克风常驻）；
//     audio 仍发并集，供旧版对端读取（旧协议只有一个 audio 开关）；
//   - 身份部分（node_id/node_name）：让对端把本连接归并到本机的设备档案，
//     避免“同一台设备因自动发现/主动连接出现多条目”。
func (pm *PeerManager) mappingHandshake(m PeerMappingState) map[string]interface{} {
	return map[string]interface{}{
		"action":    "set_mapping",
		"audio":     m.PlaySystemAudioLocal || m.PlayMicAudioLocal || m.PlayAudioLocal,
		"sys_audio": m.PlaySystemAudioLocal || m.PlayAudioLocal,
		"mic_audio": m.PlayMicAudioLocal,
		"mouse":     m.ExecuteMouseLocal,
		"keyboard":  m.ExecuteKeyboardLocal,
		"node_id":   pm.discovery.ID(),
		"node_name": pm.discovery.Name(),
	}
}

// handshakeDecisionsEqual 判断两个映射快照对握手声明的影响是否一致：
// 只比较 mappingHandshake 实际读取的订阅字段，延迟统计等展示字段不参与
// （连接初期 audio_stats 到达会更新指针字段，不该因此触发补发）。
func handshakeDecisionsEqual(a, b PeerMappingState) bool {
	return a.PlaySystemAudioLocal == b.PlaySystemAudioLocal &&
		a.PlayMicAudioLocal == b.PlayMicAudioLocal &&
		a.PlayAudioLocal == b.PlayAudioLocal &&
		a.ExecuteMouseLocal == b.ExecuteMouseLocal &&
		a.ExecuteKeyboardLocal == b.ExecuteKeyboardLocal
}

func (pm *PeerManager) ensureConnected(peerID, target string) {
	pm.mu.Lock()
	if _, exists := pm.conns[peerID]; exists {
		pm.mu.Unlock()
		return
	}
	// 自动重连会话已在跑（连接中/退避重试中）：不再另起，否则双会话竞态
	if _, retrying := pm.retries[peerID]; retrying {
		pm.mu.Unlock()
		return
	}

	mapping := pm.mappings[peerID]
	if mapping == nil {
		// 映射条目可能已被清理（连接生命周期结束且订阅全关时删除）：
		// 正常路径 SetMapping 已先创建条目，这里兜底新建防 nil 解引用
		mapping = &PeerMappingState{ConnectionStatus: "connecting"}
		pm.mappings[peerID] = mapping
	} else {
		mapping.ConnectionStatus = "connecting"
	}
	mapping.LastError = ""
	retryCtx, cancel := context.WithCancel(context.Background())
	pm.retries[peerID] = &peerRetry{sessionCtx: retryCtx, cancel: cancel}
	pm.mu.Unlock()

	go func() {
		defer cancel() // 会话收尾兜底 cancel，防 context 泄漏
		pm.connectAndLoop(retryCtx, peerID, target)
	}()
}

func (pm *PeerManager) disconnect(peerID string) {
	pm.mu.Lock()
	// 同时打断自动重连会话（若有）：用户已明确关闭映射，不得再重连
	if rc, ok := pm.retries[peerID]; ok {
		rc.cancel()
		delete(pm.retries, peerID)
	}
	connObj, exists := pm.conns[peerID]
	if exists {
		delete(pm.conns, peerID)
		if connObj.cancel != nil {
			connObj.cancel()
		}
		if connObj.conn != nil {
			_ = connObj.conn.Close()
		}
	}

	if mapping, ok := pm.mappings[peerID]; ok {
		mapping.ConnectionStatus = "disconnected"
	}
	pm.mu.Unlock()
}

// setNetRtt 写入与对端的 WebSocket ping RTT（ms）。
func (pm *PeerManager) setNetRtt(peerID string, ms int) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	if m, ok := pm.mappings[peerID]; ok {
		m.NetRttMs = ms
	}
}

// audioStatsMsg 对端 audio_stats 文本消息：发送端延迟分项（按流）。
type audioStatsMsg struct {
	Sys *SenderLatencyStats `json:"sys"`
	Mic *SenderLatencyStats `json:"mic"`
}

// applySenderLatency 解析对端上报的延迟分项并写入映射状态（/api/peers 暴露给 UI）。
func (pm *PeerManager) applySenderLatency(peerID string, data []byte) {
	var msg audioStatsMsg
	if err := json.Unmarshal(data, &msg); err != nil {
		return
	}
	pm.mu.Lock()
	defer pm.mu.Unlock()
	if m, ok := pm.mappings[peerID]; ok {
		m.SenderSysLatency = msg.Sys
		m.SenderMicLatency = msg.Mic
	}
}

// setRxRates 把服务端统计的对端推流码率写入映射状态（UI 轮询 /api/peers 读取）。
func (pm *PeerManager) setRxRates(peerID string, sysKBps, micKBps int) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	if m, ok := pm.mappings[peerID]; ok {
		m.RxSystemAudioKBps = sysKBps
		m.RxMicAudioKBps = micKBps
	}
}

// kibPerSec 把窗口内累计字节数换算成 KiB/s（窗口长度按实际经过时间归一化，
// 避免消息到达抖动导致读数跳变）。
// maxWheelDelta 滚轮增量的安全上限（WHEEL_DELTA=120/格，±83 格足够任何真实滚动）。
const maxWheelDelta = 10000

// clampUnit 把对端发来的归一化坐标限制到 [0,1]，NaN 归零：
// 异常/恶意对端发任意浮点值时，避免 CGEvent/SendInput 收到未定义参数。
func clampUnit(v float64) float64 {
	if math.IsNaN(v) || v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func kibPerSec(bytes int64, seconds float64) int {
	if bytes <= 0 || seconds <= 0 {
		return 0
	}
	return int(float64(bytes) / seconds / 1024)
}

// forwardPeerAudio 把对端 Opus 音频转发给本机订阅客户端：
//   - 有 WebCodecs AudioDecoder 的客户端（Chrome/WebView2）收 Opus 原始包；
//   - 没有的客户端（Wails macOS WKWebView、Safari）收解码后的 float32 PCM。
//
// 为什么要在这里解码：对端只发 Opus（自适应 96–160kbps，带宽约为 PCM 的 1/24），而
// WKWebView 目前只有 VideoDecoder、没有 AudioDecoder，无法前端解码。
// 服务端在回环转发路径上解码，收到的仍是省带宽的 Opus，付出的是本机 CPU
// （两条流各 50 帧/秒，可忽略），且不改变对端协议、旧版本对端照常可用。
//
// 每个 peer 连接按流 tag 各持一个解码器（Opus 解码器有状态，不能跨流复用）；
// 解码失败时退回只发 Opus，保证有解码能力的客户端不受影响。
func (pm *PeerManager) forwardPeerAudio(pc *peerConnection, data []byte) {
	if len(data) < 4 || pc == nil {
		return
	}
	tag := string(data[:4])
	// 只有确实存在需要 PCM 形态的订阅客户端时才解码：本机 UI 是 Chrome/WebView2
	// （自带 WebCodecs AudioDecoder）或当前没有人映射该流时，解码纯属浪费 CPU
	// 与每帧 7.7KB 分配，直接按 Opus 转发即可（PCM 客户端由 hub 侧继续收 Opus）。
	needPCM := (tag == "AUPS" && pm.hub.PCMSysAudioClientCount() > 0) ||
		(tag == "AUPM" && pm.hub.PCMMicAudioClientCount() > 0)
	if !needPCM {
		pm.hub.BroadcastAudio(data)
		return
	}
	dec := pc.decoders[tag]
	if dec == nil {
		d, err := audio.NewOpusDecoder()
		if err != nil {
			util.Logf("[音频] 转发端创建 Opus 解码器失败: %v\n", err)
			pm.hub.BroadcastAudio(data)
			return
		}
		pc.decoders[tag] = d
		dec = d
	}
	pcm, err := dec.DecodeToPCM(data[4:])
	if err != nil {
		util.Logf("[音频] 转发端 Opus 解码失败: %v\n", err)
		pm.hub.BroadcastAudio(data)
		return
	}
	if len(pcm) == 0 {
		return
	}
	pcmTag := audio.TagSystemAudio
	if tag == "AUPM" {
		pcmTag = audio.TagMicAudio
	}
	pcmChunk := make([]byte, 0, len(pcmTag)+len(pcm))
	pcmChunk = append(pcmChunk, pcmTag...)
	pcmChunk = append(pcmChunk, pcm...)
	pm.hub.BroadcastAudioDual(data, pcmChunk)
}

// connectAndLoop 维持到对端的连接：Dial 成功后进入读循环；连接失败或中断
// 且映射仍开启时按指数退避自动重连（1s 起步、上限 reconnectMax、带随机抖动
// 防多对端同步重连风暴），直到用户断开映射或会话被取消。
func (pm *PeerManager) connectAndLoop(sessionCtx context.Context, peerID, target string) {
	// 每条对端连接一个 goroutine：panic 会带走整个进程。
	// 先登记 recover，再登记清理 —— 保证清理（retries 去重）在任何退出路径都执行。
	defer util.RecoverGoroutine("peer.connectAndLoop")
	defer func() {
		pm.mu.Lock()
		// 只删除仍指向本次会话的控制器：防止误删 disconnect 后用户新开的会话
		if rc, ok := pm.retries[peerID]; ok && rc.sessionCtx == sessionCtx {
			delete(pm.retries, peerID)
		}
		pm.mu.Unlock()
	}()

	u, dialer := pm.buildDialer(target)
	backoff := pm.reconnectInitial

	for {
		if sessionCtx.Err() != nil {
			return
		}

		t0 := time.Now()
		// 带会话 ctx：用户在拨号窗口内关闭映射（disconnect → cancel）时，
		// 在途拨号立即中断，不再留下注册后无人订阅的僵尸连接
		conn, _, err := dialer.DialContext(sessionCtx, u.String(), nil)
		latency := time.Since(t0).Milliseconds()

		if err != nil {
			pm.mu.Lock()
			mapping, ok := pm.mappings[peerID]
			if !ok {
				pm.mu.Unlock()
				if conn != nil {
					_ = conn.Close()
				}
				return
			}
			mapping.ConnectionStatus = "error"
			mapping.LastError = fmt.Sprintf("连接失败: %v", err)
			_, stillWanted := pm.retries[peerID]
			pm.mu.Unlock()
			if !stillWanted {
				return
			}
			// 指数退避 + 随机抖动；等待期间 disconnect 会 cancel 立即打断
			jitter := time.Duration(rand.Int63n(int64(backoff)/4 + 1))
			select {
			case <-sessionCtx.Done():
				return
			case <-time.After(backoff + jitter):
			}
			if backoff < pm.reconnectMax {
				backoff *= 2
				if backoff > pm.reconnectMax {
					backoff = pm.reconnectMax
				}
			}
			continue
		}

		// 连接存活起点：runPeerConnection 会一直阻塞到连接结束，
		// 用它统计本次连接实际跑了多久（决定断开后是否重置退避）。
		connectedAt := time.Now()
		if !pm.runPeerConnection(sessionCtx, peerID, target, conn, latency) {
			return
		}
		if pm.resetBackoffAfterDisconnect(time.Since(connectedAt)) {
			backoff = pm.reconnectInitial
		}
	}
}

// resetBackoffAfterDisconnect 判断一次连接断开后是否把退避重置回起点。
//
// 只有「存活够久」的连接才算恢复正常，重置回 1s；握手成功但立刻断开的
// flapping 对端（崩溃循环、端口被异类服务占用）不重置，让退避继续翻倍，
// 否则每轮都会被拉回 1s，形成约 1 次/秒的无限拨号与日志风暴。
func (pm *PeerManager) resetBackoffAfterDisconnect(lifetime time.Duration) bool {
	return lifetime >= pm.reconnectStableAfter
}

// buildDialer 解析 target 并构造出站拨号器。
func (pm *PeerManager) buildDialer(target string) (*url.URL, *websocket.Dialer) {
	clean := strings.TrimPrefix(target, "ws://")
	clean = strings.TrimPrefix(clean, "http://")
	if !strings.Contains(clean, ":") {
		// 兜底端口与本机服务端口一致（discovery 侧 AddManualPeer 同口径）
		clean = fmt.Sprintf("%s:%d", clean, pm.discovery.Port())
	}
	u := url.URL{Scheme: "ws", Host: clean, Path: "/ws"}
	return &u, &websocket.Dialer{HandshakeTimeout: 4 * time.Second}
}

// shouldRetry 判断连接断开后是否应安排自动重连：会话未被 disconnect 取消、
// 重连控制器仍在（disconnect 会删除），且映射仍需要连接。
func (pm *PeerManager) shouldRetry(peerID string, sessionCtx context.Context) bool {
	if sessionCtx.Err() != nil {
		return false
	}
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	if _, ok := pm.retries[peerID]; !ok {
		return false
	}
	if m := pm.mappings[peerID]; m != nil {
		return m.PlaySystemAudioLocal || m.PlayMicAudioLocal || m.ExecuteMouseLocal || m.ExecuteKeyboardLocal
	}
	return false
}

// runPeerConnection 承载单条对端连接的完整生命周期：注册、握手、读循环、清理。
// 返回 true 表示连接已断开但映射仍需要连接（调用方应安排自动重连）；
// 返回 false 表示不应重连（被 disconnect、映射已关闭或会话取消）。
func (pm *PeerManager) runPeerConnection(sessionCtx context.Context, peerID, target string, conn *websocket.Conn, latency int64) (willRetry bool) {
	// 对端 OS 只在建连时查一次，但 peerOS 内部的 discovery.GetPeers() 会拿
	// discovery 的锁并做 O(n) 去重 + 网卡枚举——放到 pm.mu 里做等于每次建连
	// 短暂阻塞全部 SetMapping/ListPeers。它只依赖 peerID、不依赖 pm 的映射状态，
	// 因此提到加锁之前算。
	peerOS := pm.peerOS(peerID)

	pm.mu.Lock()
	mapping, ok := pm.mappings[peerID]
	if !ok {
		pm.mu.Unlock()
		_ = conn.Close()
		return false
	}

	// 建连竞态防护：另一条连接仍注册在案时本条是多余的（自动重连等待期间
	// 用户手动重开映射等场景），只关自己，不覆盖也不读循环
	if existing, exists := pm.conns[peerID]; exists && existing != nil {
		pm.mu.Unlock()
		_ = conn.Close()
		return false
	}

	// 出站方向的入站防护（与入站 hub.readPump 对齐）：手动添加的对端可以是
	// 任意 LAN 主机，超大帧会整帧读入内存；假死对端（TCP 未断）会让
	// ReadMessage 永久阻塞。读超时靠对端 writePump 的 30s ping 续命。
	conn.SetReadLimit(1 << 20)
	conn.SetReadDeadline(time.Now().Add(90 * time.Second))
	conn.SetPingHandler(func(appData string) error {
		_ = conn.SetReadDeadline(time.Now().Add(90 * time.Second))
		return conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(5*time.Second))
	})

	ctx, cancel := context.WithCancel(context.Background())
	connObj := &peerConnection{
		conn:      conn,
		cancel:    cancel,
		startTime: time.Now(),
		decoders:  make(map[string]*audio.OpusDecoder),
		peerOS:    peerOS,
	}
	// 连接建立即声明本端需要的流订阅（此前依赖对端默认全开；
	// 现在对端把默认订阅收紧后，必须显式握手，否则收不到任何流）。
	// 放锁后经 writeJSON 串行写，避免与 SetMapping 的推送并发写。
	pm.conns[peerID] = connObj
	mapping.ConnectionStatus = "connected"
	mapping.LatencyMs = latency
	mapping.LastError = ""
	// 握手需要的字段在锁内快照：mapping 指针在锁外解引用会与
	// SetMapping 的字段写入构成数据竞争（-race 实测）
	snap := *mapping
	pm.mu.Unlock()
	_ = connObj.writeJSON(pm.mappingHandshake(snap))
	// 乱序竞态防护：conns 注册（锁内）与初始握手发送（解锁后）之间，
	// SetMapping 已能看到本连接并推送新订阅声明；若旧快照握手晚于该推送
	// 到达，会覆盖新决策（违背「关闭即停采」）。发送完成后在锁内重读当前
	// mapping，订阅决策不同则补发一次——写操作经 writeMu 串行且握手为
	// 全量声明（幂等），补发安全收敛到最新决策。
	pm.mu.RLock()
	var latest PeerMappingState
	latestOK := false
	if m := pm.mappings[peerID]; m != nil {
		latest = *m
		latestOK = true
	}
	pm.mu.RUnlock()
	if latestOK && !handshakeDecisionsEqual(latest, snap) {
		_ = connObj.writeJSON(pm.mappingHandshake(latest))
	}

	// 网络 RTT：每 ~3s 发一个 WebSocket ping，pong 回包时更新 mapping.net_rtt_ms。
	// WriteControl 可与其它写并发（gorilla 允许），会话结束由 pingCtx 停止。
	// 注意：这是纯网络往返，不含采集/编码/播放缓冲，用于把「网络」从延迟分项里拆出来。
	var pingSentAt atomic.Int64
	var pingPending atomic.Bool
	conn.SetPongHandler(func(string) error {
		if pingPending.CompareAndSwap(true, false) {
			// 向上取整到 1ms：回环/LAN 常为亚毫秒，0 在契约里表示「未知」，
			// 不能用 0 表达「已测到且 <1ms」。
			rttMs := int(math.Ceil(float64(time.Since(time.Unix(0, pingSentAt.Load()))) / float64(time.Millisecond)))
			if rttMs < 1 {
				rttMs = 1
			}
			pm.setNetRtt(peerID, rttMs)
			if util.DebugAudio() {
				util.Logf("[延迟] 对端 %s 网络 RTT=%dms", peerID, rttMs)
			}
		}
		return nil
	})
	pingCtx, pingCancel := context.WithCancel(context.Background())
	defer pingCancel()
	go func() {
		ticker := time.NewTicker(3 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-pingCtx.Done():
				return
			case <-ticker.C:
				if pingPending.Load() {
					// 上一个 ping 未回：超过 6s（两个周期）视为 pong 丢失（对端忙/丢包），
					// 复位后重新测量，避免 net_rtt_ms 永久停留在陈旧值直到重连。
					if time.Since(time.Unix(0, pingSentAt.Load())) > 6*time.Second {
						pingPending.Store(false)
					} else {
						continue
					}
				}
				pingSentAt.Store(time.Now().UnixNano())
				pingPending.Store(true)
				if err := conn.WriteControl(websocket.PingMessage, []byte("rtt"), time.Now().Add(3*time.Second)); err != nil {
					pingPending.Store(false)
					util.Logf("[延迟] 对端 %s RTT ping 发送失败: %v", peerID, err)
				}
			}
		}
	}()

	// 对端连接断开：释放本机注入的按钮与按键，防止卡在“按住”状态
	defer mouse.ReleaseAllButtons()
	defer keyboard.ReleaseAll()

	var lastMouseDownBtn string

	// 音频链路诊断计数（ANY_DEVICE_AUDIO_DEBUG=1 时输出）
	var audioFwdFrames, audioFwdBytes int
	var audioFwdLastFrames, audioFwdLastBytes int
	audioFwdLastLog := time.Now()

	// 对端推流码率统计（写入映射状态供 UI 展示）：按 tag 区分系统声/麦克风，
	// 每 ~2 秒窗口把字节数换算成 KiB/s。窗口长度按实际经过时间归一化。
	var rxSysBytes, rxMicBytes int64
	rxLast := time.Now()
	flushRxRates := func() {
		now := time.Now()
		elapsed := now.Sub(rxLast)
		if elapsed < 2*time.Second {
			return
		}
		secs := elapsed.Seconds()
		pm.setRxRates(peerID, kibPerSec(rxSysBytes, secs), kibPerSec(rxMicBytes, secs))
		rxSysBytes, rxMicBytes = 0, 0
		rxLast = now
	}

	defer func() {
		for _, d := range connObj.decoders {
			d.Destroy()
		}
		cancel()
		_ = conn.Close()
		pm.mu.Lock()
		// 只清理仍指向自己的条目：避免误删后续重连建立的新连接
		if cur, ok := pm.conns[peerID]; ok && cur == connObj {
			delete(pm.conns, peerID)
		}
		if m, ok := pm.mappings[peerID]; ok {
			if willRetry {
				// 自动重连已排定：UI 显示重连中而非断开（LastError 保留具体原因）
				m.ConnectionStatus = "connecting"
			} else if m.PlaySystemAudioLocal || m.PlayMicAudioLocal || m.ExecuteMouseLocal || m.ExecuteKeyboardLocal {
				m.ConnectionStatus = "disconnected"
			}
			m.RxSystemAudioKBps = 0
			m.RxMicAudioKBps = 0
			// 延迟分项随连接失效：旧值会让 UI 显示过期数字
			m.NetRttMs = 0
			m.SenderSysLatency = nil
			m.SenderMicLatency = nil
			// 不再重连且四个订阅开关全关：该对端的映射条目已无存在意义，
			// 删除以免 LastError/延迟指针等随对端增删无限残留（此前
			// pm.mappings 只增不减）。之后 ListPeers/SetMapping/ensureConnected
			// 对「不存在」条目均按初始状态处理（新建/默认 disconnected）。
			if !willRetry && !(m.PlaySystemAudioLocal || m.PlayMicAudioLocal || m.ExecuteMouseLocal || m.ExecuteKeyboardLocal) {
				delete(pm.mappings, peerID)
			}
		}
		pm.mu.Unlock()
	}()

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		msgType, data, err := conn.ReadMessage()
		if err != nil {
			// 先判重连意愿再写状态：disconnect 会并发关闭连接，若这里
			// 无条件写 error 会覆盖 disconnect 刚设置的 disconnected
			willRetry = pm.shouldRetry(peerID, sessionCtx)
			pm.mu.Lock()
			if m, ok := pm.mappings[peerID]; ok {
				m.LastError = fmt.Sprintf("连接中断: %v", err)
			}
			pm.mu.Unlock()
			return
		}

		pm.mu.RLock()
		// 条目可能在连接清理时被删除（订阅全关）：nil 时按全关零值处理，
		// 消息不转发（安全默认；防御性保护，正常时序下删除晚于读循环退出）
		var curMapping PeerMappingState
		if m := pm.mappings[peerID]; m != nil {
			curMapping = *m
		}
		pm.mu.RUnlock()
		if msgType == websocket.BinaryMessage {
			if len(data) >= 4 {
				tag := string(data[:4])
				// 音频链路诊断：帧到达/转发统计（ANY_DEVICE_AUDIO_DEBUG=1）
				if util.DebugAudio() {
					audioFwdFrames++
					audioFwdBytes += len(data)
					now := time.Now()
					if now.Sub(audioFwdLastLog) >= 2*time.Second {
						util.Logf("[音频诊断] 转发端: 收到对端音频 %d 帧/%d KB（最新 tag=%s, 映射开=%v/%v/%v）\n",
							audioFwdFrames-audioFwdLastFrames, (audioFwdBytes-audioFwdLastBytes)/1024, tag,
							curMapping.PlaySystemAudioLocal, curMapping.PlayMicAudioLocal, curMapping.PlayAudioLocal)
						audioFwdLastFrames = audioFwdFrames
						audioFwdLastBytes = audioFwdBytes
						audioFwdLastLog = now
					}
				}
				if tag == "AUPS" {
					if curMapping.PlaySystemAudioLocal {
						rxSysBytes += int64(len(data))
						pm.forwardPeerAudio(connObj, data)
					}
				} else if tag == "AUPM" {
					if curMapping.PlayMicAudioLocal {
						rxMicBytes += int64(len(data))
						pm.forwardPeerAudio(connObj, data)
					}
				} else if tag == "AUDS" {
					if curMapping.PlaySystemAudioLocal {
						rxSysBytes += int64(len(data))
						pm.hub.BroadcastAudio(data)
					}
				} else if tag == "AUDM" {
					if curMapping.PlayMicAudioLocal {
						rxMicBytes += int64(len(data))
						pm.hub.BroadcastAudio(data)
					}
				} else {
					// Fallback for legacy untagged stream
					if curMapping.PlaySystemAudioLocal || curMapping.PlayMicAudioLocal {
						pm.hub.BroadcastAudio(data)
					}
				}
			}
		} else if msgType == websocket.TextMessage {
			var baseEvt struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal(data, &baseEvt)

			if baseEvt.Type == "audio_stats" {
				// 对端（发送端）上报的延迟分项：写入 mapping 供 UI 展示
				pm.applySenderLatency(peerID, data)
			} else if (baseEvt.Type == "" || baseEvt.Type == "mouse") && curMapping.ExecuteMouseLocal {
				var evt mouse.MouseEvent
				if err := json.Unmarshal(data, &evt); err == nil {
					// Execute remote mouse movements & clicks directly on local OS!
					if util.DebugKeys() && evt.Action != "move" {
						util.Logf("[鼠标链路] 收到对端鼠标 %s (%.2f, %.2f)\n", evt.Action, evt.X, evt.Y)
					}
					if evt.Action == "wheel" {
						// 滚轮同步：正 = 向上；限幅防异常/恶意对端发超大增量。
						// 单位换算：Windows 捕获为 notch（120/格，精度触控板可能是
						// 1/40 细分值）、macOS 为 line（行）；旧版对端无 wheel_unit
						// 时按对端 OS 推断。本机注入端再换算成自己的单位。
						raw := evt.WheelDelta
						if raw > maxWheelDelta {
							raw = maxWheelDelta
						} else if raw < -maxWheelDelta {
							raw = -maxWheelDelta
						}
						if delta := mouse.WheelDeltaForLocal(evt.WheelUnit, raw, runtime.GOOS, connObj.peerOS, &connObj.wheelAccum); delta != 0 {
							mouse.SimulateScroll(delta)
						}
					} else {
						// 新版对端携带虚拟桌面原点（screen_x/screen_y）：归一化坐标相对其
						// 虚拟桌面，落到本机虚拟桌面（SimulateAbsolute）。旧版对端无原点
						// 字段：按改前主屏语义落到本机主屏（SimulateAbsolutePrimary），行为不变。
						if _, virtual := evt.VirtualBounds(); virtual {
							mouse.SimulateAbsolute(clampUnit(evt.X), clampUnit(evt.Y))
						} else {
							mouse.SimulateAbsolutePrimary(clampUnit(evt.X), clampUnit(evt.Y))
						}
						if evt.Action == "down" || evt.Action == "up" {
							btn := evt.Button
							if btn == "" {
								// 兼容旧对端：up 时按上一次按下的按钮回退，或按当前 down 状态推断
								btn = "left"
								if evt.RightDown {
									btn = "right"
								} else if evt.MiddleDown {
									btn = "middle"
								} else if evt.Action == "up" && lastMouseDownBtn != "" {
									btn = lastMouseDownBtn
								}
							}
							if evt.Action == "down" {
								lastMouseDownBtn = btn
							}
							mouse.SimulateButton(btn, evt.Action == "down")
						}
					}
				}

				// Also forward with source metadata so local UI can visualize cursor position
				var obj map[string]interface{}
				if err := json.Unmarshal(data, &obj); err == nil {
					obj["source_peer"] = target
					obj["peer_id"] = peerID
					if enriched, err := json.Marshal(obj); err == nil {
						data = enriched
					}
				}
				pm.hub.BroadcastMouse(data)
			} else if baseEvt.Type == "keyboard" && curMapping.ExecuteKeyboardLocal {
				var evt keyboard.KeyEvent
				if err := json.Unmarshal(data, &evt); err == nil {
					// Execute remote physical keyboard events directly on local OS!
					if util.DebugKeys() {
						util.Logf("[键盘链路] 收到对端按键 %s %s (键码 %d)\n", evt.Key, evt.Action, evt.KeyCode)
					}
					keyboard.SimulateKey(evt.Key, evt.Action == "down")
				}

				// Also forward with source metadata so local UI can visualize active key telemetry
				var obj map[string]interface{}
				if err := json.Unmarshal(data, &obj); err == nil {
					obj["source_peer"] = target
					obj["peer_id"] = peerID
					if enriched, err := json.Marshal(obj); err == nil {
						data = enriched
					}
				}
				pm.hub.BroadcastKeyboard(data)
			}
		}
		// 音频持续时会由音频帧频繁触发；对端停发时也靠其它消息把旧码率衰减下来
		flushRxRates()
	}
}
