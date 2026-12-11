// WS 重连退避数值验证：直接 import src/lib/ws-backoff.js 的纯函数，
// 用固定 rand 序列锁定退避行为：1s 起步、x2 增长、30s 封顶、±20% 抖动
// 且不低于 500ms、新连接后首次退避回到 1s 档（调用方 attempt 归零语义）。
// 改退避规则后必须重跑：bun run test:ws（CI macos job 已挂）。
import { nextReconnectDelay } from "../src/lib/ws-backoff.js";

let failures = 0;
function check(name, cond, detail) {
  if (cond) { console.log("PASS " + name); }
  else { console.error("FAIL " + name + (detail ? " —— " + detail : "")); failures++; }
}

const half = () => 0.5; // 抖动因子恰 1.0，看纯退避阶梯
const zero = () => 0;
const one = () => 1;

// B1：rand=0.5 时阶梯 1s→2s→4s→8s→16s→30s 封顶，单调不减
{
  const expected = [1000, 2000, 4000, 8000, 16000, 30000, 30000, 30000];
  const got = expected.map((_, a) => nextReconnectDelay(a, half));
  check("B1 rand=0.5 阶梯精确值", got.every((v, i) => v === expected[i]), got.join(","));
  let mono = true;
  for (let i = 1; i < got.length; i++) if (got[i] < got[i - 1]) mono = false;
  check("B1 连续 attempt 单调不减", mono, got.join(","));
  check("B1 封顶 30s", got.every((v) => v <= 30000), got.join(","));
}

// B2：抖动边界 rand=0（-20%）与 rand=1（+20%），未触顶时严格 ±20%
{
  check("B2 rand=0 首次为 800ms", nextReconnectDelay(0, zero) === 800, "实得 " + nextReconnectDelay(0, zero));
  check("B2 rand=1 首次为 1200ms", nextReconnectDelay(0, one) === 1200, "实得 " + nextReconnectDelay(0, one));
  check("B2 rand=0 第二次为 1600ms", nextReconnectDelay(1, zero) === 1600, "实得 " + nextReconnectDelay(1, zero));
  check("B2 rand=1 第二次为 2400ms", nextReconnectDelay(1, one) === 2400, "实得 " + nextReconnectDelay(1, one));
  // 大 attempt：基础值触顶后 rand=1 的 +20% 应被钳回 30s，rand=0 为 24000
  check("B2 rand=1 大 attempt 钳制 30s", nextReconnectDelay(10, one) === 30000, "实得 " + nextReconnectDelay(10, one));
  check("B2 rand=0 大 attempt 为 24000ms", nextReconnectDelay(10, zero) === 24000, "实得 " + nextReconnectDelay(10, zero));
  for (const r of [zero, half, one]) {
    let ok = true;
    for (let a = 0; a <= 4; a++) {
      const base = 1000 * 2 ** a;
      const v = nextReconnectDelay(a, r);
      if (v < base * 0.8 || v > base * 1.2) ok = false;
    }
    check("B2 抖动在 ±20% 内 rand=" + r(), ok);
  }
}

// B3：任何 attempt/rand 组合都不低于 500ms（下限）且不超过 30s（上限）
{
  let ok = true;
  for (const r of [zero, half, one, () => 0.25, () => 0.75]) {
    for (let a = 0; a <= 12; a++) {
      const v = nextReconnectDelay(a, r);
      if (v < 500 || v > 30000) ok = false;
    }
  }
  check("B3 全部在 [500, 30000] 内", ok);
}

// B4：复位语义——函数无内部状态，连接成功后调用方归零 attempt，
// 首次退避回到 1s 档（rand=0.5 时恰 1000ms）
{
  let attempt = 0;
  const seq = [];
  for (let i = 0; i < 3; i++) { seq.push(nextReconnectDelay(attempt, half)); attempt++; }
  attempt = 0; // 模拟 onopen 成功复位
  const afterReset = nextReconnectDelay(attempt, half);
  check("B4 复位前阶梯 1000/2000/4000", seq.join(",") === "1000,2000,4000", seq.join(","));
  check("B4 复位后首次回到 1000ms", afterReset === 1000, "实得 " + afterReset);
}

if (failures > 0) { console.error("=== WS-BACKOFF-VALIDATE-FAILED: " + failures + " 项 ==="); process.exit(1); }
console.log("=== WS-BACKOFF-VALIDATE-ALL-PASS ===");
