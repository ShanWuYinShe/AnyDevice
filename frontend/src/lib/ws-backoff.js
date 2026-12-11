// WebSocket 重连退避延迟（纯函数）：1s 起步、每次 x2、上限 30s，
// 带 ±20% 随机抖动，下限不低于 500ms。放在普通 .js 模块里，
// 使 node/bun 脚本可直接 import 数值验证（.svelte.js 编译产物不便直跑）。
// 接口：nextReconnectDelay(attempt, rand)
//   attempt：从 0 开始的连续失败次数（连接成功后由调用方归零）；
//   rand：可注入随机源，契约返回 [0, 1]（默认 Math.random），便于测试取边界。
const BASE_MS = 1000;
const MAX_MS = 30000;
const MIN_MS = 500;

export function nextReconnectDelay(attempt, rand = Math.random) {
  const n = Math.max(0, Math.floor(Number(attempt) || 0));
  const base = Math.min(MAX_MS, BASE_MS * 2 ** n);
  // rand 契约 [0,1]，但测试会取端点值 0 与 1：钳到 [0,1] 防越界放大
  const r = Math.min(1, Math.max(0, Number(rand()) || 0));
  const jittered = base * (0.8 + 0.4 * r);
  // 封顶在抖动之后钳制再套下限：保证任何 attempt/rand 下都不超过 30s、
  // 不低于 500ms；未触顶时抖动严格落在 ±20% 内
  return Math.max(MIN_MS, Math.min(MAX_MS, Math.round(jittered)));
}
