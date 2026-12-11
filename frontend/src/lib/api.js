// 后端 API 封装：统一 JSON POST 与错误抛出
// 请求超时 3s：用 AbortController + setTimeout 主动中止挂起的 fetch。
// 不用 AbortSignal.timeout —— 旧 WebKit/WKWebView 对该 API 的支持不一，
// AbortController 是全环境可用的保守写法。超时抛含 timeout 的 Error，
// 保持既有 throw new Error(...) 契约（调用方按 err.message 展示）。
const REQUEST_TIMEOUT_MS = 3000;

async function fetchWithTimeout(path, options) {
  const controller = new AbortController();
  let timedOut = false;
  const timer = setTimeout(() => {
    timedOut = true;
    controller.abort();
  }, REQUEST_TIMEOUT_MS);
  try {
    return await fetch(path, { ...options, signal: controller.signal });
  } catch (e) {
    if (timedOut) throw new Error('request timeout after ' + REQUEST_TIMEOUT_MS + 'ms: ' + path);
    throw e;
  } finally {
    clearTimeout(timer);
  }
}

async function postJSON(path, body) {
  const res = await fetchWithTimeout(path, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
  if (!res.ok) {
    throw new Error(await res.text());
  }
  return res.json();
}

export const api = {
  fetchSelf: async () => {
    const res = await fetchWithTimeout('/api/self');
    if (!res.ok) throw new Error('fetch /api/self failed');
    return res.json();
  },
  fetchPeers: async () => {
    const res = await fetchWithTimeout('/api/peers');
    if (!res.ok) throw new Error('fetch /api/peers failed');
    return res.json();
  },
  renameSelf: (name) => postJSON('/api/self', { name }),
  updateSelfProvides: (payload) => postJSON('/api/self', payload),
  renamePeer: (peerId, name) => postJSON('/api/peers/rename', { peer_id: peerId, name }),
  addPeer: (target, name) => postJSON('/api/peers/add', { target, name }),
  updateMapping: (peerId, payload) => postJSON('/api/peers/map', { peer_id: peerId, ...payload }),
  selectNic: (ip) => postJSON('/api/interfaces/select', { ip }),
};
