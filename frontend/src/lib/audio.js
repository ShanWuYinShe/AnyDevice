// Web Audio 播放器（AudioWorklet 环形缓冲版）。
//
// 为什么改：此前每个 PCM chunk 创建一个 BufferSource（每秒 100 个），
// 网络突发/抖动时调度会重置并造成多个 source 重叠播放（音量叠加=爆音"炸"）
// 与跳变（断续）。AudioWorklet + 环形缓冲是流媒体/VoIP 的标准做法：
//   - 主线程把 PCM 连续写入 worklet 的环形缓冲区；
//   - worklet 音频线程按采样时钟连续读取输出，天然无缝；
//   - 自适应抖动缓冲（40–200ms，初始 60ms）吸收网络抖动：欠载快升、稳定慢降；
//   - 缓冲溢出时丢弃最旧数据（延迟不累积），欠载时输出静音（不爆音）。
//
// 系统声（sys）与麦克风（mic）各持有一个独立的 ring 实例，互不干扰。

// AudioWorklet 处理器源码（内联加载，无需额外文件）
const WORKLET_SOURCE = `
class PCMRingPlayer extends AudioWorkletProcessor {
  constructor(options) {
    super();
    const cap = (options && options.processorOptions && options.processorOptions.capacityFrames) || 96000;
    this.cap = cap;
    this.ringL = new Float32Array(cap);
    this.ringR = new Float32Array(cap);
    this.writeIdx = 0;
    this.readIdx = 0;
    this.filled = 0;
    this.underflows = 0;
    this.overflows = 0;
    this.reportTimer = 0;
    // —— 自适应抖动缓冲 ——
    // 目标水位用毫秒表达、按 worklet 全局实际采样率换算帧数，取代此前固定 100ms 预缓冲：
    //   - 初始 60ms，下限 40ms、上限 200ms；
    //   - 欠载（水位被抽空）→ 目标 +30ms 并重新 priming（快升，先保住不断音）；
    //   - 稳定运行（未 priming 且期间无欠载）持续 5s → 目标 -5ms（慢降，逐步压低延迟）。
    this.sampleRate = sampleRate || 48000;
    this.minTargetMs = 40;
    this.maxTargetMs = 200;
    this.targetMs = 60; // 初始 60ms（2880 帧 @48kHz）
    this.priming = true;
    this.stableFrames = 0; // 稳定条件「连续」满足的累计帧数，一旦不满足立即清零
    // 软限幅器（专业音频链标准配置）：任何峰值过载平滑压缩，
    // 防止突发音量/叠加峰值造成削波爆音（"炸"）
    this.limiterGain = 1.0;
    this.port.onmessage = (e) => {
      const msg = e.data;
      if (msg && msg.type === 'clear') {
        // 清空环形缓冲并回到预缓冲等待：关闭播放后丢弃积压尾音，
        // 不再把已缓冲音频播完。targetMs 与 limiterGain 故意不动——
        // 自适应目标跨关开保持，避免每次重开都从 60ms 重新起跳。
        this.filled = 0;
        this.readIdx = 0;
        this.writeIdx = 0;
        this.priming = true;
        this.stableFrames = 0;
        this.underflows = 0;
        this.overflows = 0;
        return;
      }
      if (!msg || msg.type !== 'pcm') return;
      const left = msg.left, right = msg.right;
      const n = left.length;
      // 溢出处理：丢弃最旧数据，保持延迟恒定
      if (this.filled + n > this.cap) {
        const drop = this.filled + n - this.cap;
        this.readIdx = (this.readIdx + drop) % this.cap;
        this.filled -= drop;
        this.overflows++;
      }
      for (let i = 0; i < n; i++) {
        this.ringL[this.writeIdx] = left[i];
        this.ringR[this.writeIdx] = right[i];
        this.writeIdx = (this.writeIdx + 1) % this.cap;
      }
      this.filled += n;
    };
  }
  // targetFrames 目标水位换算为帧数（随 worklet 实际采样率变化，48kHz 下 60ms=2880 帧）
  targetFrames() {
    return Math.round((this.targetMs / 1000) * this.sampleRate);
  }
  // reportStats 上报水位与自适应目标（targetMs 与 filled/cap/underflows/overflows 同一消息）
  reportStats() {
    this.port.postMessage({
      type: 'stats',
      filled: this.filled,
      cap: this.cap,
      underflows: this.underflows,
      overflows: this.overflows,
      targetMs: this.targetMs,
    });
  }
  process(inputs, outputs) {
    const out = outputs[0];
    const ch0 = out[0], ch1 = out[1];
    const n = ch0.length;
    const targetFrames = this.targetFrames();
    // 预缓冲策略：水位达到自适应目标才开始出声；发生欠载后重新积攒，避免碎音
    if (this.priming) {
      if (this.filled >= targetFrames) {
        this.priming = false;
      } else {
        for (let i = 0; i < n; i++) { ch0[i] = 0; ch1[i] = 0; }
        this.stableFrames = 0; // 预缓冲期间不算稳定运行
        this.reportTimer++;
        if (this.reportTimer >= 187) {
          this.reportTimer = 0;
          this.reportStats();
        }
        return true;
      }
    }
    for (let i = 0; i < n; i++) {
      let l = 0, r = 0;
      if (this.filled > 0) {
        l = this.ringL[this.readIdx];
        r = this.ringR[this.readIdx];
        this.readIdx = (this.readIdx + 1) % this.cap;
        this.filled--;
      }
      // 软限幅（只衰减、永不放大——放大是失真"炸"的来源）：
      // 峰值超过阈值时把增益压到阈值以下，随后缓慢恢复到 1。
      const peak = Math.max(Math.abs(l), Math.abs(r));
      if (peak > 0.95) {
        this.limiterGain = Math.min(this.limiterGain, 0.95 / peak);
      } else if (this.limiterGain < 1.0) {
        this.limiterGain = Math.min(1.0, this.limiterGain + 0.0002);
      }
      ch0[i] = l * this.limiterGain;
      ch1[i] = r * this.limiterGain;
    }
    if (this.filled === 0) {
      // 欠载：目标水位快升 +30ms（上限 200）并重新预缓冲（恢复时无碎音），先保住不断音
      this.underflows++;
      this.targetMs = Math.min(this.maxTargetMs, this.targetMs + 30);
      this.priming = true;
      this.stableFrames = 0;
    } else if (this.targetMs > this.minTargetMs) {
      // 稳定运行：走到这里已不处于 priming（能连续出声），且本量子未欠载；
      // 连续累计 5s 后慢降 5ms，然后计时清零（避免连续快降）。
      // 注意：不能逐量子要求「水位 >= targetFrames」——20ms 数据到达后水位峰值才到目标，
      // 随即被消费走低，该条件只在单个量子成立，逐量子校验会让慢降永不触发（仿真验证）。
      this.stableFrames += n;
      if (this.stableFrames >= this.sampleRate * 5) {
        this.stableFrames = 0;
        this.targetMs = Math.max(this.minTargetMs, this.targetMs - 5);
      }
    } else {
      this.stableFrames = 0; // 已到 40ms 下限、无可降空间，不再累计
    }
    // 每约 0.5 秒上报一次水位（128 帧/process → 约 187 次）
    this.reportTimer++;
    if (this.reportTimer >= 187) {
      this.reportTimer = 0;
      this.reportStats();
    }
    return true;
  }
}
registerProcessor('pcm-ring-player', PCMRingPlayer);
`;

let audioCtx = null;
let workletReady = false;
const nodes = { sys: null, mic: null };
const pending = { sys: [], mic: [] }; // worklet 就绪前的缓存
const streamStats = {
  sys: { filled: 0, cap: 0, underflows: 0, overflows: 0, targetMs: 0 },
  mic: { filled: 0, cap: 0, underflows: 0, overflows: 0, targetMs: 0 },
};
let workletError = '';

// —— 播放链路延迟可观测数据（供状态层/UI 展示） ——
// AudioWorklet 每 ~0.5s 上报一次水位统计；这里把「缓冲水位 → 毫秒」的换算与
// AudioContext 输出延迟统一收口，UI 侧不重复推导采样率常量。
// 采样率固定 48kHz（ensureAudioContext 以 sampleRate: 48000 创建）。
const SAMPLE_RATE = 48000;

// 统计回调单槽：状态层在 startPolling 注册一次（多次注册后者覆盖）
let statsCallback = null;

// onStreamStats 注册 worklet 统计回调：cb({ stream, filled, cap, underflows, overflows, targetMs })
export function onStreamStats(cb) {
  statsCallback = typeof cb === 'function' ? cb : null;
}

// getStreamStats 返回某路环形缓冲统计的副本（外部只读，避免直接改内部状态）
export function getStreamStats(stream) {
  const s = streamStats[stream === 'mic' ? 'mic' : 'sys'];
  return {
    filled: s.filled,
    cap: s.cap,
    underflows: s.underflows,
    overflows: s.overflows,
    targetMs: s.targetMs,
  };
}

// getBufferTargetMs 当前自适应目标缓冲（ms，0=尚未收到 worklet 统计）。
// 与 getPlaybackLatencyMs 分工：后者是当前实际水位，前者是自适应算法收放的目标水位。
export function getBufferTargetMs(stream) {
  return getStreamStats(stream).targetMs;
}

// getPlaybackLatencyMs 播放缓冲延迟（ms）= 当前水位帧数 / 48000 * 1000
export function getPlaybackLatencyMs(stream) {
  return (getStreamStats(stream).filled / SAMPLE_RATE) * 1000;
}

// getOutputLatencyMs 音频输出链路延迟（ms）：baseLatency + outputLatency。
// WKWebView/Safari 等环境可能不提供这些字段（undefined），按 0 处理，不抛错。
export function getOutputLatencyMs() {
  if (!audioCtx) return 0;
  const base = Number(audioCtx.baseLatency);
  const output = Number(audioCtx.outputLatency);
  return ((Number.isFinite(base) ? base : 0) + (Number.isFinite(output) ? output : 0)) * 1000;
}

// getAudioContextInfo AudioContext 概况：状态 / 采样率 / 是否已创建
export function getAudioContextInfo() {
  return {
    state: audioCtx ? audioCtx.state : '未创建',
    sampleRate: audioCtx ? audioCtx.sampleRate : SAMPLE_RATE,
    hasCtx: !!audioCtx,
  };
}

// 诊断快照：播放链路状态（UI 卡片显示）
export function audioContextState() {
  if (!audioCtx) return '未创建（未点击过播放）';
  let text = audioCtx.state + ' @ ' + audioCtx.sampleRate + 'Hz';
  // 顺带显示输出延迟（部分环境不可测时为 0，不显示）
  const outMs = getOutputLatencyMs();
  if (outMs > 0) text += ' | 输出 ' + outMs.toFixed(1) + 'ms';
  if (workletError) return text + ' | AudioWorklet 加载失败: ' + workletError;
  const s = streamStats.sys;
  if (s.cap > 0) {
    const bufferMs = Math.round((s.filled / 48000) * 1000);
    text += ' | 缓冲 ' + bufferMs + 'ms | 欠载 ' + s.underflows + ' 次';
  }
  return text;
}

// AudioWorklet 不可用时的错误信息（前端自检上报用）
export function audioWorkletError() {
  return workletError;
}

// abandonAudioContext 作废本次创建/加载失败的 AudioContext：关闭并置空、
// 复位就绪标志与节点/待播队列，使下一次 ensureAudioContext 能重新走
// 创建+加载流程。此前失败后 ctx 留在原地，入口守卫（if (audioCtx) 直接
// resume 返回）使加载流程永不再走——一次失败即本次页面生命周期内
// 永久无声。close() 返回 Promise，这里忽略结果。
function abandonAudioContext() {
  const ctx = audioCtx;
  audioCtx = null;
  workletReady = false;
  nodes.sys = null;
  nodes.mic = null;
  pending.sys = [];
  pending.mic = [];
  if (ctx) {
    try {
      const p = ctx.close();
      if (p && p.catch) p.catch(() => {});
    } catch (_) { /* 已关闭则忽略 */ }
  }
}

export function ensureAudioContext() {
  if (audioCtx) {
    if (audioCtx.state === 'suspended') {
      audioCtx.resume();
    }
    return;
  }
  const Ctx = window.AudioContext || window.webkitAudioContext;
  // 构造可能抛错（部分 WKWebView 对强制 sampleRate 支持不佳）：先按 48kHz
  // 构造，失败回退为不指定采样率（跟随设备默认）再试一次；仍失败时把错误
  // 写入 workletError 诊断通道并保持 audioCtx 为空——primeAudio/resumeAudio
  // 等调用方安全跳过，不阻断 toggleMapping 的 API 调用。
  try {
    audioCtx = new Ctx({ sampleRate: 48000 });
  } catch (_) {
    try {
      audioCtx = new Ctx();
    } catch (e) {
      workletError = 'AudioContext 创建失败: ' + String((e && e.message) || e);
      return;
    }
  }
  if (!audioCtx.audioWorklet) {
    workletError = '浏览器不支持 AudioWorklet';
    // 同样作废 ctx：只 return 会让 ctx 留在原地，入口守卫永不重试
    abandonAudioContext();
    return;
  }
  const blob = new Blob([WORKLET_SOURCE], { type: 'application/javascript' });
  const url = URL.createObjectURL(blob);
  audioCtx.audioWorklet
    .addModule(url)
    .then(() => {
      URL.revokeObjectURL(url);
      for (const key of ['sys', 'mic']) {
        const node = new AudioWorkletNode(audioCtx, 'pcm-ring-player', {
          numberOfOutputs: 1,
          outputChannelCount: [2],
          processorOptions: { capacityFrames: 96000 },
        });
        node.port.onmessage = (e) => {
          const m = e.data;
          if (m && m.type === 'stats') {
            streamStats[key].filled = m.filled;
            streamStats[key].cap = m.cap;
            streamStats[key].underflows = m.underflows;
            streamStats[key].overflows = m.overflows;
            streamStats[key].targetMs = m.targetMs || 0;
            // 转发给 UI 状态层；回调异常不能打断音频线程消息链，必须吞掉
            if (statsCallback) {
              try {
                statsCallback({
                  stream: key,
                  filled: m.filled,
                  cap: m.cap,
                  underflows: m.underflows,
                  overflows: m.overflows,
                  targetMs: m.targetMs || 0,
                });
              } catch (_) { /* UI 回调异常不影响音频播放 */ }
            }
          }
        };
        node.connect(audioCtx.destination);
        nodes[key] = node;
        for (const msg of pending[key]) node.port.postMessage(msg);
        pending[key] = [];
      }
      workletReady = true;
      if (audioCtx.state === 'suspended') {
        audioCtx.resume();
      }
    })
    .catch((e) => {
      // 加载失败：回收 blob URL 防泄漏，并作废本次 ctx 使下次能重试；
      // 仍只写 workletError 不抛异常，不阻断 toggleMapping 的 API 调用
      URL.revokeObjectURL(url);
      workletError = String((e && e.message) || e);
      abandonAudioContext();
    });
}

// clearAudioBuffers 清空两个播放环形缓冲并丢弃未就绪前缓存的待播包：
// 关闭最后一个播放映射时调用，停止后不再播完积压尾音。
export function clearAudioBuffers() {
  for (const key of ['sys', 'mic']) {
    const node = nodes[key];
    if (node && workletReady) node.port.postMessage({ type: 'clear' });
  }
  pending.sys = [];
  pending.mic = [];
}

// suspendAudio 挂起 AudioContext 停止音频线程空转（静音循环）：
// 全部播放关闭时调用；可逆——之后重新开启时 ensureAudioContext 的
// resume 分支恢复。不用 disconnect 或 process 返回 false（不可逆）。
export function suspendAudio() {
  if (audioCtx && audioCtx.state === 'running') {
    audioCtx.suspend();
  }
}

// pushPCMFloats 把立体声 float 帧写入对应 ring
function pushPCMFloats(key, left, right) {
  const msg = { type: 'pcm', left, right };
  const node = nodes[key];
  if (node && workletReady) {
    node.port.postMessage(msg);
  } else if (pending[key].length < 200) {
    pending[key].push(msg);
  }
}

// playPCM 播放一个 PCM chunk（float32 交错立体声 48kHz）。
// stream: 'sys' | 'mic'
export function playPCM(arrayBuffer, stream) {
  if (!audioCtx) return;
  const key = stream === 'mic' ? 'mic' : 'sys';
  const f32 = new Float32Array(arrayBuffer);
  const frames = f32.length / 2;
  if (frames <= 0) return;
  const left = new Float32Array(frames);
  const right = new Float32Array(frames);
  for (let i = 0; i < frames; i++) {
    left[i] = f32[i * 2];
    right[i] = f32[i * 2 + 1];
  }
  pushPCMFloats(key, left, right);
}

// skipPCM 为静音段写入静音帧：保持环形缓冲的时间轴连续。
// （不写入会让后续音频紧接，导致时间轴缩短、播放速度异常）
export function skipPCM(arrayBuffer, stream) {
  if (!audioCtx) return;
  const key = stream === 'mic' ? 'mic' : 'sys';
  const frames = new Float32Array(arrayBuffer).length / 2;
  if (frames <= 0) return;
  pushPCMFloats(key, new Float32Array(frames), new Float32Array(frames));
}

// 调试快照（排查播放链路用，控制台/Debug 工具可查）
window.__audioDebug = () => ({
  hasCtx: !!audioCtx,
  ctxState: audioCtx ? audioCtx.state : null,
  workletReady,
  workletError,
  nodes: { sys: !!nodes.sys, mic: !!nodes.mic },
  pending: { sys: pending.sys.length, mic: pending.mic.length },
  stats: JSON.parse(JSON.stringify(streamStats)),
});


// —— Opus 解码（WebCodecs 原生）——
// 服务端推送 Opus 包（AUPS/AUPM tag 的 payload），此处解码为 float32
// 平面帧（左/右声道各一段）后送入对应环形缓冲。
//
// 两个 WebCodecs 硬约束（此前踩过）：
//   1) configure() 之后的第一块必须标记 type:'key'，否则 Chrome 抛
//      DataError: Failed to execute 'decode' on 'AudioDecoder'，整条链路无声；
//   2) AudioDecoder 输出的是平面（planar）数据，而 pushPCMFloats 接收
//      左右两段 Float32Array——不能把交错数据当单参数传进去（会静音/抛错）。
const opusDecoders = { sys: null, mic: null };
// 每个解码器实例的首块必须是 key frame；解码报错后需重置按关键帧重来
const opusNeedKey = { sys: true, mic: true };
let opusTsUs = 0;
// 「无 AudioDecoder」提示只写一次：ensureOpusDecoder 每包调用（约 50 次/秒），
// 重复赋值同一字符串纯属浪费
let noDecoderNoteWritten = false;

function ensureOpusDecoder(key) {
  if (opusDecoders[key]) return;
  if (typeof AudioDecoder === 'undefined') {
    // 没有 AudioDecoder 的客户端（macOS Wails 窗口的 WKWebView、Safari）不会走到
    // 这里：连接建立时 set_mapping 已声明 pcm=true，服务端把对端音频解码成
    // float32 PCM 下发（AUDS/AUDM），由 playPCM 路径播放。这里只做兜底提示。
    if (!noDecoderNoteWritten) {
      noDecoderNoteWritten = true;
      workletError = '当前环境无 WebCodecs AudioDecoder（服务端将改为下发 PCM）';
    }
    return;
  }
  const decoder = new AudioDecoder({
    output: (audioData) => {
      const frames = audioData.numberOfFrames;
      const channels = audioData.numberOfChannels;
      const l = new Float32Array(frames);
      const r = new Float32Array(frames);
      try {
        audioData.copyTo(l, { planeIndex: 0, format: 'f32-planar' });
        if (channels > 1) {
          audioData.copyTo(r, { planeIndex: 1, format: 'f32-planar' });
        } else {
          r.set(l); // 单声道包：复制到右声道
        }
      } finally {
        audioData.close();
      }
      pushPCMFloats(key, l, r);
    },
    error: (e) => {
      workletError = 'Opus 解码: ' + String((e && e.message) || e);
      // fatal error 后 decoder 进入 closed 态：销毁并置空，由 ensureOpusDecoder
      // 在下一包重建。否则后续每包 decode 都抛 InvalidStateError 被吞，
      // Opus 链路从此静默失效直到刷新页面（2026-10-24 审查发现）。
      try { decoder.close(); } catch (_) { /* 已关闭则忽略 */ }
      opusDecoders[key] = null;
      opusNeedKey[key] = true;
    },
  });
  decoder.configure({ codec: 'opus', sampleRate: 48000, numberOfChannels: 2 });
  opusDecoders[key] = decoder;
  opusNeedKey[key] = true;
}

// decodeOpus 解码一个 Opus 包并送入对应流缓冲。
export function decodeOpus(packet, stream) {
  const key = stream === 'mic' ? 'mic' : 'sys';
  ensureOpusDecoder(key);
  const d = opusDecoders[key];
  if (!d) return;
  const type = opusNeedKey[key] ? 'key' : 'delta';
  opusTsUs += 20000; // 每包 20ms，时间戳仅用于顺序标记
  try {
    d.decode(new EncodedAudioChunk({
      type,
      timestamp: opusTsUs,
      data: new Uint8Array(packet),
    }));
    opusNeedKey[key] = false;
  } catch (e) {
    // 不让异常冒泡到 WebSocket 消息处理链（会打断后续包的接收）；
    // 记录到诊断状态并在下一包按关键帧重试
    workletError = 'Opus 解码: ' + String((e && e.message) || e);
    opusNeedKey[key] = true;
  }
}
