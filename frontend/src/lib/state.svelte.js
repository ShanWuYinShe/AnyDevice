// 全局响应式状态（Svelte 5 runes 模块）：数据轮询、WebSocket 流、订阅同步
import { api } from './api.js';
import { nextReconnectDelay } from './ws-backoff.js';
import {
  ensureAudioContext, playPCM, skipPCM, decodeOpus, audioContextState,
  clearAudioBuffers, suspendAudio,
  onStreamStats, getPlaybackLatencyMs, getOutputLatencyMs, getAudioContextInfo,
} from './audio.js';

// —— 可变状态（对象属性形式，跨模块保持响应式） ——
export const selfState = $state({ data: null }); // /api/self：本机信息
export const peerState = $state({ list: [] });   // /api/peers：已发现对端（服务端已过滤查看者自己）
// modal: '' | 'qr' | 'add' | 'self' | 'rename'
// rename: null | { kind: 'self' | 'peer', id, currentName, value }
export const uiState = $state({ toast: '', toastType: 'info', modal: '', rename: null });
export const connState = $state({ wsOpen: false });
export const telemetry = $state({ cursor: {}, keyboard: {} }); // peerId -> 遥测文本

let toastTimer = null;
export function showToast(msg, type = 'info') {
  uiState.toast = msg;
  uiState.toastType = type;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => {
    uiState.toast = '';
    uiState.toastType = 'info';
  }, 2800);
}

// —— 派生状态 ——
// Svelte 5 不允许模块直接导出 $derived，这里导出取值函数（调用处保持响应式追踪）。
// 各对端映射的汇总播放标志（驱动本地音频播放与订阅同步）
export function playState() {
  return {
    system: peerState.list.some((p) => p.mapping && (p.mapping.play_system_audio_local || p.mapping.play_audio_local)),
    mic: peerState.list.some((p) => p.mapping && p.mapping.play_mic_audio_local),
  };
}
// 目标订阅组合：只有真正开启了映射才向服务端订阅对应流（本机客户端默认不订阅）。
// sys/mic 分开声明：只映射系统声时服务端不必采集/下发麦克风流。
export function targetSubs() {
  const play = playState();
  return {
    audio: play.system || play.mic, // 旧协议并集字段（兼容旧服务端）
    sys: play.system,
    mic: play.mic,
    mouse: peerState.list.some((p) => p.mapping && p.mapping.execute_mouse_local),
    keyboard: peerState.list.some((p) => p.mapping && p.mapping.execute_keyboard_local),
  };
}

let lastSubs = { audio: null, sys: null, mic: null, mouse: null, keyboard: null };
// 上一次计算出的播放并集（sys||mic），用于「从有到无」边沿判定：独立于
// lastSubs 维护——lastSubs 是 WS 已协商的快照，连接关闭时会被重置为
// null，拿它判边沿会漏掉断线期间关闭播放的情形。
let lastPlayAudio = false;
// 本端 set_mapping 已协商的 pcm 标志（无 WebCodecs AudioDecoder 时为 true，
// 服务端会把音频解码成无 tag 的裸 float32 PCM 下发）。二进制帧兜底播放
// 用它区分「确实会收到裸 PCM」与「带未知 tag 的新协议帧」。
let negotiatedPcm = typeof AudioDecoder === 'undefined';

export function openModal(id) {
  uiState.modal = id;
}
export function closeModal() {
  uiState.modal = '';
  uiState.rename = null;
}

// isSelfPeer：服务端已按查看者过滤，这里是前端兜底
// （ID 匹配、回环地址、本机网卡 IP；不按名称判断，避免误伤同名设备）
export function isSelfPeer(p) {
  if (!p) return true;
  if (selfState.data && p.id && p.id === selfState.data.id) return true;
  // 手动添加的对端豁免（回环双实例调试）：服务端 ListPeers 对 is_manual 条目
  // 已豁免 IsLocalIP/查看者过滤（AddManualPeer 会拒绝把本机加为对端），前端
  // 兜底必须保持同一口径，否则手动添加的 127.0.0.1 对端在页面上永远不显示。
  if (p.is_manual) return false;

  const rawIP = (p.ip || '').trim();
  const cleanIP = rawIP.replace(/[\[\]]/g, '').split(':')[0].trim();
  if (!cleanIP || cleanIP === '127.0.0.1' || cleanIP === 'localhost' || cleanIP === '::1' || cleanIP === '0.0.0.0' || cleanIP.startsWith('127.')) {
    return true;
  }
  if (selfState.data) {
    const selfCleanIP = (selfState.data.current_ip || '').replace(/[\[\]]/g, '').split(':')[0].trim();
    if (selfCleanIP && cleanIP === selfCleanIP) return true;
    if (selfState.data.interfaces && selfState.data.interfaces.some((i) => i.ip && i.ip.trim() === cleanIP)) return true;
  }
  if (p.target) {
    const cleanTarget = p.target.replace(/[\[\]]/g, '').trim();
    const targetHost = cleanTarget.split(':')[0].trim();
    if (!targetHost || targetHost === '127.0.0.1' || targetHost === 'localhost' || targetHost === '::1' || targetHost.startsWith('127.')) {
      return true;
    }
    if (selfState.data) {
      const selfCleanIP = (selfState.data.current_ip || '').replace(/[\[\]]/g, '').split(':')[0].trim();
      if (selfCleanIP && targetHost === selfCleanIP) return true;
      if (selfState.data.interfaces && selfState.data.interfaces.some((i) => i.ip && i.ip.trim() === targetHost)) return true;
    }
  }
  return false;
}

// OS 标识 → 展示名（App 本机卡片与 PeerCard 对端卡片共用，避免两份映射漂移）
export function formatOs(os) {
  const o = String(os || '').toLowerCase();
  return o === 'windows' ? 'Windows'
    : o === 'darwin' || o === 'macos' ? 'macOS'
    : o === 'ios' ? 'iOS'
    : o === 'android' ? 'Android'
    : o === 'linux' ? 'Linux'
    : os || '未知系统';
}

// 遥测文本过期上限（ms）：光标/按键条目超过此时长无新事件即清除，
// 由 ~1.2s 的 fetchPeers 轮询驱动，不新增定时器
const TELEMETRY_TTL_MS = 4000;
// pruneTelemetry 清除过期的遥测条目，让卡片回到「等待对端事件」占位
function pruneTelemetry() {
  const now = Date.now();
  for (const id of Object.keys(telemetry.cursor)) {
    if (!telemetry.cursor[id] || now - telemetry.cursor[id].at > TELEMETRY_TTL_MS) delete telemetry.cursor[id];
  }
  for (const id of Object.keys(telemetry.keyboard)) {
    if (!telemetry.keyboard[id] || now - telemetry.keyboard[id].at > TELEMETRY_TTL_MS) delete telemetry.keyboard[id];
  }
}

// —— 数据轮询 ——
// 请求序号守卫：轮询是无守卫的 async，服务端变慢时会多个请求并发，
// 先发后至的旧响应会覆盖新响应（设备列表闪回旧状态、离线设备“复活”）。
let fetchSelfSeq = 0;
let fetchPeersSeq = 0;

export async function fetchSelf() {
  const seq = ++fetchSelfSeq;
  try {
    const data = await api.fetchSelf();
    if (seq === fetchSelfSeq) {
      selfState.data = data;
    }
  } catch (e) {
    console.error('fetchSelf failed:', e);
  }
}

export async function fetchPeers() {
  const seq = ++fetchPeersSeq;
  try {
    if (!selfState.data) {
      await fetchSelf();
    }
    const data = await api.fetchPeers();
    if (seq !== fetchPeersSeq) return;
    // 服务端已按查看者过滤“自己”，这里再兜底过滤一次
    peerState.list = (data.peers || []).filter((p) => !isSelfPeer(p));
    // 复用本次轮询清除过期遥测（不新增定时器）
    pruneTelemetry();
  } catch (e) {
    console.error('fetchPeers failed:', e);
  }
}

// 订阅同步：目标组合变化且 WS 就绪时发送 set_mapping
export function sendSubscriptions() {
  const t = targetSubs();
  // 关闭最后一个播放映射（播放并集由有到无）：清空环形缓冲积压并挂起
  // AudioContext 停止空转。调用点选本函数开头：App 的 $effect 在每次
  // 目标订阅变化时都调用这里（toggleMapping 回拉与轮询更新
  // peerState.list 都会触发），且这里已算好 t；边沿判定放在 wsOpen
  // 早退之前，断线期间关播放也能立即生效。重新开启由 PeerCard 的
  // primeAudio 触发 ensureAudioContext 的 resume 分支恢复，无需在此处理。
  if (lastPlayAudio && !t.audio) {
    clearAudioBuffers();
    suspendAudio();
  }
  lastPlayAudio = t.audio;
  if (!connState.wsOpen) return;
  if (lastSubs.audio === t.audio && lastSubs.sys === t.sys && lastSubs.mic === t.mic
    && lastSubs.mouse === t.mouse && lastSubs.keyboard === t.keyboard) return;
  // pcm：客户端没有 WebCodecs AudioDecoder（Wails macOS WKWebView / Safari）时
  // 声明 true，服务端把对端音频解码成 float32 PCM 再下发（见 server/hub.go）。
  // sys_audio/mic_audio 为新协议分流订阅；audio 是旧协议并集字段。
  negotiatedPcm = typeof AudioDecoder === 'undefined';
  ws.send(JSON.stringify({
    action: 'set_mapping',
    audio: t.audio,
    sys_audio: t.sys,
    mic_audio: t.mic,
    mouse: t.mouse,
    keyboard: t.keyboard,
    pcm: negotiatedPcm,
  }));
  lastSubs = { audio: t.audio, sys: t.sys, mic: t.mic, mouse: t.mouse, keyboard: t.keyboard };
}

// —— WebSocket 音频与遥测流 ——
let ws = null;
let reconnectTimer = null;
// 连续重连失败次数：onopen 时归零，onclose 时传给纯函数算退避并自增
let reconnectAttempt = 0;
// 心跳判活：最近一次收到任何 WS 消息的时刻 + 本连接是否收到过 pong。
// 「至少收到过一次 pong」才启用 watchdog：旧服务端不支持 pong 时空闲
// 无消息是正常态，强判活会每 30s 误杀一次连接。
let lastInboundAt = 0;
let hasReceivedPong = false;
// 生命周期停止标志：startPolling 的清理函数置位，阻止 close() 异步触发的
// onclose 再无条件安排重连（否则组件卸载后会留下无人管理的僵尸 WS）；
// 重新 startPolling 时复位，重连走同一套防重入路径。
let stopped = false;

// isAllZeroPCM 判断 float32 交错 PCM 是否全零（静音段）。
// 全扫描开销在 50 帧/秒下可忽略，避免误伤真实音频开头的静音采样。
function isAllZeroPCM(pcm) {
  const f32 = new Float32Array(pcm);
  for (let i = 0; i < f32.length; i++) {
    if (f32[i] !== 0) return false;
  }
  return true;
}

// 本窗口接收字节率（2 秒窗口）：只代表「这个 UI 客户端收到的字节」。
// 注意原生窗口收到的是服务端解码后的 float32 PCM（约 375 KB/s），不代表
// 对端网络码率，因此卡片主显示用服务端 /api/peers 的 rx_*_kbps（按 2 秒窗口
// 统计的真实推流码率）；本值仅作为旧服务端缺字段时的回退。
// 必须同时覆盖两种协议标签，否则新协议下会统计不到：
//   AUPS/AUPM = Opus · AUDS/AUDM = float32 PCM
const AUDIO_RATE_TAGS = { AUPS: 'sys', AUDS: 'sys', AUPM: 'mic', AUDM: 'mic' };
export const audioRate = $state({ sys: 0, mic: 0 });
let audioRateBytes = { sys: 0, mic: 0 };
let audioRateLast = 0;
// 播放链路状态描述（AudioContext 是否被系统挂起等）
export const audioPlayState = $state({ text: '未创建' });

// 播放链路延迟/水位（卡片展示用）：由 AudioWorklet 每 ~0.5s 上报后刷新，
// 不额外起定时器。bufferMs 为环形缓冲水位换算的毫秒数；targetMs 为
// 自适应目标水位（40–200ms，Worklet 欠载快升/稳定慢降）；outputMs 为
// AudioContext 输出延迟（baseLatency + outputLatency）；ctxState/sampleRate
// 用于区分「未点击播放」与「被系统挂起」。
export const audioStats = $state({
  sys: { bufferMs: 0, filled: 0, underflows: 0, overflows: 0, targetMs: 0 },
  mic: { bufferMs: 0, filled: 0, underflows: 0, overflows: 0, targetMs: 0 },
  outputMs: 0,
  ctxState: '未创建',
  sampleRate: 48000,
});

// 刷新 AudioContext 概况（状态/采样率/输出延迟）：只在已有刷新点调用
// （2s 一次码率刷新、resume/prime），不新增高频定时器。
function refreshAudioCtxInfo() {
  const info = getAudioContextInfo();
  audioStats.ctxState = info.state;
  audioStats.sampleRate = info.sampleRate;
  audioStats.outputMs = Math.round(getOutputLatencyMs());
}

// onStreamStats 只注册一次：startPolling 可能被重复调用（组件重新挂载、
// 后续轮询重连等），audio.js 是回调单槽，重复注册会互相覆盖。
let statsHooked = false;
function hookStreamStats() {
  if (statsHooked) return;
  statsHooked = true;
  onStreamStats((s) => {
    const key = s.stream === 'mic' ? 'mic' : 'sys';
    const bucket = audioStats[key];
    bucket.filled = s.filled;
    bucket.underflows = s.underflows;
    bucket.overflows = s.overflows;
    // 自适应目标水位（ms）：由 Worklet 上报，UI 展示「实际缓冲 vs 目标」
    bucket.targetMs = s.targetMs || 0;
    // 水位 → 毫秒沿用 audio.js 的唯一换算口径（48kHz）
    bucket.bufferMs = Math.round(getPlaybackLatencyMs(key));
    refreshAudioCtxInfo();
  });
}

// 是否为 Wails 原生桌面窗口：
//   darwin/linux 的页面 origin 是 wails://wails（自定义 scheme，由 Wails
//   的 WKWebView/WKURLSchemeHandler 承载，不是本项目真正的 HTTP 服务端）；
//   windows 是 http://wails.localhost（Wails 资产服务虚拟主机，同样不是监听地址）。
// 两者 location.host 都不能用于推导 /ws 地址，必须显式连本机回环端口。
function isDesktopShell() {
  if (location.protocol !== 'http:' && location.protocol !== 'https:') return true;
  return location.hostname === 'wails.localhost' || location.hostname.endsWith('.wails.localhost');
}

// 解析 WebSocket 基地址：
//   - 浏览器/手机：同源相对地址（location.host 就是服务监听地址）；
//   - 桌面窗口：ws://127.0.0.1:<真实端口>；端口以 /api/self 的 port 为准
//     （-port 可改端口）。相对路径 fetch('/api/...') 会经 Wails 的
//     AssetsHandler 直达本服务的 handler，因此 /api/self 在窗口内可用。
async function resolveWsBase() {
  if (!isDesktopShell()) {
    const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
    return proto + '//' + location.host;
  }
  if (!selfState.data) {
    try {
      await fetchSelf();
    } catch {
      // 拿不到本机信息时先按默认端口连接，后续轮询仍会刷新 selfState
    }
  }
  const port = (selfState.data && selfState.data.port) || 8080;
  return 'ws://127.0.0.1:' + port;
}

export async function connectWebSocket() {
  // 已停止（清理函数已执行）时不再新建连接：拦截残留的重连定时器等外部调用
  if (stopped) return;
  // 异步解析基地址期间可能被再次调用（轮询/重连），已有连接时直接跳过
  if (ws && (ws.readyState === WebSocket.CONNECTING || ws.readyState === WebSocket.OPEN)) return;
  const wsBase = await resolveWsBase();
  // await 窗口内可能有并发调用已创建连接：复查一次避免双连——否则旧 socket
  // 的 handlers 仍在，覆盖引用后广播音频会被两路重复喂缓冲
  if (stopped) return;
  if (ws && (ws.readyState === WebSocket.CONNECTING || ws.readyState === WebSocket.OPEN)) return;
  ws = new WebSocket(wsBase + '/ws');
  ws.binaryType = 'arraybuffer';

  // 前端自检上报：桌面窗口无控制台/DevTools，把连接状态 POST 给服务端日志
  const report = (event, detail) => {
    try {
      fetch('/api/client-report', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ event, detail: String(detail || ''), url: wsBase + '/ws' }),
      }).catch(() => {});
    } catch (e) { /* 忽略 */ }
  };

  ws.onopen = () => {
    connState.wsOpen = true;
    // 连接成功：退避归零；本连接判活状态重新开始计（须等首个 pong 才启用 watchdog）
    reconnectAttempt = 0;
    lastInboundAt = Date.now();
    hasReceivedPong = false;
    report('ws_open', 'readyState=' + ws.readyState);
    // 连接建立即同步当前订阅（服务端对本机客户端默认不订阅）
    sendSubscriptions();
  };

  ws.onerror = (e) => {
    report('ws_error', 'readyState=' + ws.readyState + ' type=' + (e && e.type));
  };

  ws.onmessage = (event) => {
    // 任何入站消息（音频帧/遥测/pong）都刷新判活时间戳
    lastInboundAt = Date.now();
    if (event.data instanceof ArrayBuffer) {
      // 接收速率统计：每 2 秒刷新到 audioRate（卡片可见）
      const nowMs = performance.now();
      // 帧 tag 只解析一次：此前同一帧在速率统计与分发两处各做一次
      // String.fromCharCode(...u8[4])，属于纯重复开销。
      let tag = '';
      if (event.data.byteLength > 4) {
        tag = String.fromCharCode(...new Uint8Array(event.data, 0, 4));
        const rateStream = AUDIO_RATE_TAGS[tag];
        if (rateStream) audioRateBytes[rateStream] += event.data.byteLength;
      }
      if (nowMs - audioRateLast >= 2000) {
        const kb = (n) => Math.round((audioRateBytes[n] || 0) / 2 / 1024);
        audioRate.sys = kb('sys');
        audioRate.mic = kb('mic');
        audioRateBytes = { sys: 0, mic: 0 };
        audioRateLast = nowMs;
        // 同步刷新播放器状态（缓冲水位/欠载次数实时可见）
        audioPlayState.text = 'ctx=' + audioContextState();
        refreshAudioCtxInfo();
      }
      if (tag) {
        if (tag === 'AUDS') {
          if (playState().system) {
            const pcm = event.data.slice(4);
            // 静音段推进时间轴但不发声：直接丢弃会造成时间轴漂移与调度重置
            // 爆音，播放静音段又浪费资源——推进时间轴是最优处理
            if (isAllZeroPCM(pcm)) skipPCM(pcm, 'sys');
            else playPCM(pcm, 'sys');
          }
          return;
        } else if (tag === 'AUDM') {
          if (playState().mic) {
            const pcm = event.data.slice(4);
            if (isAllZeroPCM(pcm)) skipPCM(pcm, 'mic');
            else playPCM(pcm, 'mic');
          }
          return;
        } else if (tag === 'AUPS') {
          if (playState().system) decodeOpus(event.data.slice(4), 'sys');
          return;
        } else if (tag === 'AUPM') {
          if (playState().mic) decodeOpus(event.data.slice(4), 'mic');
          return;
        }
      }
      // 兜底播放仅限旧协议裸 PCM：帧短到解析不出 tag，或本端 set_mapping
      // 协商过 pcm=true（服务端确实会下发无 tag 裸 PCM）。带未知 tag 的帧
      // 一律丢弃——否则未来新增帧类型会连 4 字节 tag 一起被当 PCM 播（噪声）。
      if ((!tag || negotiatedPcm) && (playState().system || playState().mic)) {
        playPCM(event.data, playState().system ? 'sys' : 'mic');
      }
      return;
    }
    if (typeof event.data === 'string') {
      try {
        const msg = JSON.parse(event.data);
        if (msg.type === 'pong') hasReceivedPong = true;
        // 写入带时间戳（{ text, at }）：光标/按键是瞬时状态，由 fetchPeers
        // 轮询清除过期条目（pruneTelemetry），不新增定时器
        if (msg.type === 'mouse' && msg.peer_id) {
          // screen_w/h 是对端屏幕尺寸，坐标是对端屏幕上的位置（不是本地执行位置）
          const posX = Math.round(msg.x * (msg.screen_w || 1920));
          const posY = Math.round(msg.y * (msg.screen_h || 1080));
          telemetry.cursor[msg.peer_id] = { text: '● 对端光标 (' + posX + ', ' + posY + ')', at: Date.now() };
        } else if (msg.type === 'keyboard' && msg.peer_id) {
          const actionText = msg.action === 'down' ? '按下' : '释放';
          const keyName = msg.friendly || msg.key || '按键';
          telemetry.keyboard[msg.peer_id] = { text: '● 正在本地执行: ' + actionText + ' [' + keyName + ']', at: Date.now() };
        }
      } catch {
        // 忽略非 JSON 文本帧
      }
    }
  };

  ws.onclose = (e) => {
    // 清理函数已先摘除本 handler 再 close()；这里只在摘除与事件派发竞态等
    // 边界下兜底生效，绝不能再安排重连（否则卸载后留下僵尸 WS）
    if (stopped) return;
    connState.wsOpen = false;
    report('ws_close', 'code=' + (e && e.code) + ' reason=' + (e && e.reason) + ' wasClean=' + (e && e.wasClean));
    // 重连后服务端订阅回到默认值：重置已发送标记，onopen 时重新同步
    lastSubs = { audio: null, sys: null, mic: null, mouse: null, keyboard: null };
    // 指数退避（1s 起、x2、封顶 30s、±20% 抖动），替代固定 2s：服务端
    // 长时间不可用时不空转重连，短暂抖动又能尽快恢复
    const delay = nextReconnectDelay(reconnectAttempt);
    reconnectAttempt++;
    reconnectTimer = setTimeout(connectWebSocket, delay);
  };
}

// 播放对端音频前先解锁 AudioContext
// resumeAudio 供"点击恢复播放"按钮调用：用户手势内恢复被系统挂起的 AudioContext
export function resumeAudio() {
  ensureAudioContext();
  audioPlayState.text = 'ctx=' + audioContextState();
  refreshAudioCtxInfo();
  setTimeout(() => {
    audioPlayState.text = 'ctx=' + audioContextState();
    refreshAudioCtxInfo();
  }, 600);
}

export function primeAudio() {
  ensureAudioContext();
  // 播放链路状态对外可见：AudioContext 是否被系统挂起（无声排查关键线索）
  audioPlayState.text = 'ctx=' + audioContextState();
  refreshAudioCtxInfo();
}

// —— 映射与改名操作 ——
export async function toggleMapping(peer, field, nextState, toastOn, toastOff) {
  try {
    await api.updateMapping(peer.id, { [field]: nextState });
    showToast(nextState ? toastOn : toastOff, nextState ? 'success' : 'info');
    await fetchPeers();
  } catch (e) {
    showToast('映射设置失败: ' + ((e && e.message) || e), 'error');
  }
}

// 改名走应用内弹窗：window.prompt/alert 无法随深色主题定制，
// 在原生窗口（Wails/WKWebView）中还会脱离页面视觉与焦点链路。
export function openRenameSelf() {
  const name = selfState.data ? selfState.data.name : '';
  uiState.rename = { kind: 'self', id: '', currentName: name, value: name };
  uiState.modal = 'rename';
}

export function openRenamePeer(peer) {
  const name = (peer && peer.name) || '';
  uiState.rename = { kind: 'peer', id: peer.id, currentName: name, value: name };
  uiState.modal = 'rename';
}

export async function submitRename() {
  const r = uiState.rename;
  if (!r) return;
  const trimmed = String(r.value || '').trim();
  if (!trimmed) {
    showToast('名称不能为空', 'error');
    return;
  }
  if (trimmed === r.currentName) {
    closeModal();
    return;
  }
  try {
    if (r.kind === 'self') {
      await api.renameSelf(trimmed);
      await fetchSelf();
      showToast('本机名称已更新为 ' + trimmed, 'success');
    } else {
      await api.renamePeer(r.id, trimmed);
      await fetchPeers();
      showToast('对端备注已更新为 ' + trimmed, 'success');
    }
    closeModal();
  } catch (e) {
    showToast('修改名称失败: ' + ((e && e.message) || e), 'error');
  }
}

export async function switchNic(ip) {
  if (!ip) return;
  try {
    await api.selectNic(ip);
    showToast('已切换通信网卡至 ' + ip, 'success');
    await fetchSelf();
  } catch (e) {
    showToast('切换网卡失败: ' + ((e && e.message) || e), 'error');
  }
}

// 添加对端：返回结果对象由弹窗内联展示错误（不再用 alert 阻塞浏览器）
export async function addPeer(target, name) {
  if (!target) {
    return { ok: false, error: '请输入对端的 IP:端口，例如 192.168.1.100:8080' };
  }
  try {
    await api.addPeer(target, name);
    await fetchPeers();
    showToast('已添加对端 ' + target, 'success');
    return { ok: true };
  } catch (e) {
    return { ok: false, error: String((e && e.message) || e) };
  }
}

export async function saveSelfSettings(payload) {
  try {
    await api.updateSelfProvides(payload);
  } catch (e) {
    // 失败时 Modal 保持打开、toast 明确报错（此前是 unhandled rejection，
    // 用户看不到任何反馈，与 toggleMapping/rename/switchNic 的处理不一致）
    showToast('保存本机共享设置失败: ' + ((e && e.message) || e), 'error');
    return;
  }
  closeModal();
  await fetchSelf();
  showToast('本机共享设置已更新', 'success');
}

// —— 生命周期：轮询定时器（供组件 onMount/onDestroy 调用） ——
export function startPolling() {
  // 组件重新挂载会再次调用：复位清理函数置位的停止标志，重连走同一套防重入路径
  stopped = false;
  hookStreamStats(); // 播放水位/延迟接入 UI 状态（重复调用由 guard 兜底）
  refreshAudioCtxInfo();
  fetchSelf().then(fetchPeers);
  connectWebSocket();
  // 窗口隐藏/最小化时暂停 HTTP 轮询：页面不可见时刷新 UI 没有意义，可减少
  // 与游戏同机时的后台开销；音频播放不受影响（WS 流与 AudioWorklet 照常）。
  const peersTimer = setInterval(() => {
    if (document.hidden) return;
    fetchPeers();
  }, 1200);
  const selfTimer = setInterval(() => {
    if (document.hidden) return;
    fetchSelf();
  }, 5000);
  // 应用层心跳：连上后每 10s 发 ping（服务端回 pong）。只在连接 OPEN 且
  // 未停止时发；stopped 置位后（卸载中）不得再发。
  const heartbeatTimer = setInterval(() => {
    if (stopped || !ws || ws.readyState !== WebSocket.OPEN) return;
    try {
      ws.send(JSON.stringify({ action: 'ping' }));
    } catch {
      // readyState 检查与 send 之间连接可能已断（InvalidStateError）：
      // 定时器回调内未捕获异常在桌面壳无控制台可查，直接忽略，
      // 下一轮 watchdog/onclose 会走正常重连路径
    }
  }, 10000);
  // 判活 watchdog：每 5s 检查，本连接收到过 pong 且 30s 无任何入站消息
  // （3 次 ping 无回应）才主动 close 走既有 onclose 重连路径。仅靠
  // TCP 存活发现不了对端进程假死/网络黑洞，必须用应用层消息判活。
  const watchdogTimer = setInterval(() => {
    if (stopped || !connState.wsOpen || !hasReceivedPong) return;
    if (!ws || ws.readyState !== WebSocket.OPEN) return;
    if (Date.now() - lastInboundAt > 30000) {
      ws.close();
    }
  }, 5000);
  return () => {
    stopped = true;
    clearInterval(peersTimer);
    clearInterval(selfTimer);
    clearInterval(heartbeatTimer);
    clearInterval(watchdogTimer);
    clearTimeout(reconnectTimer);
    if (ws) {
      // 先摘除 onclose 再 close：close 异步触发的 onclose 不再无条件安排重连
      //（close 事件由浏览器异步派发，置位 stopped 只是兜底）
      ws.onclose = null;
      ws.close();
      ws = null;
    }
    // 与 onclose 保持同一不变量：连接已断，下次 onopen 必须重新同步订阅
    lastSubs = { audio: null, sys: null, mic: null, mouse: null, keyboard: null };
    connState.wsOpen = false;
  };
}
