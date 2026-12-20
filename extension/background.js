/**
 * Service Worker：负责创建 offscreen 文档、转发录音控制命令，
 * 并处理「当前标签页」音频捕获所需的 streamId。
 */

const OFFSCREEN_URL = 'offscreen.html';
const SERVICE_URL = 'http://127.0.0.1:8765';

let creatingOffscreen = null;

async function hasOffscreen() {
  try {
    return await chrome.offscreen.hasDocument();
  } catch {
    return false;
  }
}

async function ensureOffscreen() {
  if (await hasOffscreen()) return;
  if (creatingOffscreen) {
    await creatingOffscreen;
    return;
  }
  creatingOffscreen = chrome.offscreen.createDocument({
    url: OFFSCREEN_URL,
    reasons: ['USER_MEDIA', 'AUDIO_PLAYBACK'],
    justification: '录制麦克风或标签页音频，并在处理完成后播放试听。'
  });
  try {
    await creatingOffscreen;
  } finally {
    creatingOffscreen = null;
  }
}

/** 向 offscreen 文档发送 RPC，若文档不存在返回 null。 */
async function offscreenRpc(message) {
  if (!(await hasOffscreen())) return null;
  try {
    return await chrome.runtime.sendMessage({ target: 'offscreen', ...message });
  } catch (err) {
    console.warn('[background] offscreen RPC 失败:', err);
    return null;
  }
}

async function startRecording(msg) {
  await ensureOffscreen();

  let streamId = null;
  if (msg.source === 'tab') {
    const [tab] = await chrome.tabs.query({ active: true, currentWindow: true });
    if (!tab || !tab.id) throw new Error('找不到当前标签页，请先切换到要录制的页面。');
    const url = tab.url || '';
    if (/^(chrome|edge|about|devtools|chrome-extension):/i.test(url)) {
      throw new Error('浏览器内部页面无法录音，请切换到普通网页。');
    }
    streamId = await chrome.tabCapture.getMediaStreamId({ targetTabId: tab.id });
  }

  return offscreenRpc({
    type: 'START',
    source: msg.source,
    deviceId: msg.deviceId || null,
    streamId,
    settings: msg.settings || {}
  });
}

async function startLive(msg) {
  await ensureOffscreen();

  let streamId = null;
  let tabId = null;
  if (msg.source === 'tab') {
    const [tab] = await chrome.tabs.query({ active: true, currentWindow: true });
    if (!tab || !tab.id) throw new Error('找不到当前标签页，请先切换到要观看的页面。');
    const url = tab.url || '';
    if (/^(chrome|edge|about|devtools|chrome-extension|edge-extension):/i.test(url)) {
      throw new Error('浏览器内部页面无法实时降噪，请切换到普通网页。');
    }
    streamId = await chrome.tabCapture.getMediaStreamId({ targetTabId: tab.id });
    tabId = tab.id;
  }

  return offscreenRpc({
    type: 'LIVE_START',
    source: msg.source || 'tab',
    deviceId: msg.deviceId || null,
    streamId,
    tabId,
    settings: msg.settings || {},
    volume: msg.volume
  });
}

async function handleMessage(msg) {
  switch (msg.type) {
    case 'START': {
      try {
        const result = await startRecording(msg);
        if (result === null) throw new Error('录音模块初始化失败，请重试。');
        return result;
      } catch (err) {
        return { ok: false, error: err?.message || String(err) };
      }
    }

    case 'STOP':
      return (await offscreenRpc({ type: 'STOP' })) || { ok: false, error: '没有正在进行的录音。' };

    case 'GET_STATE': {
      const state = await offscreenRpc({ type: 'GET_STATE' });
      return state || {
        ok: true,
        recording: false,
        processing: false,
        hasResult: false,
        resultUrl: null,
        meta: null,
        lastError: null,
        settings: null
      };
    }

    case 'DOWNLOAD':
      return (await offscreenRpc({ type: 'DOWNLOAD' })) || { ok: false, error: '没有可下载的录音。' };

    case 'REPROCESS':
      return (await offscreenRpc({ type: 'REPROCESS', settings: msg.settings || {} })) ||
        { ok: false, error: '没有可重新处理的录音。' };

    case 'CLEAR':
      return (await offscreenRpc({ type: 'CLEAR' })) || { ok: true };

    case 'LIVE_START': {
      try {
        const result = await startLive(msg);
        if (result === null) throw new Error('实时降噪模块初始化失败，请重试。');
        return result;
      } catch (err) {
        return { ok: false, error: err?.message || String(err) };
      }
    }

    case 'LIVE_STOP':
      return (await offscreenRpc({ type: 'LIVE_STOP' })) || { ok: true };

    case 'GET_LIVE_STATE':
      return (await offscreenRpc({ type: 'GET_LIVE_STATE' })) || {
        ok: true,
        active: false,
        starting: false,
        source: 'tab',
        startedAt: 0,
        level: 0,
        volume: 1,
        settings: { strength: 'medium', vocalFocus: true },
        error: null,
        durationMs: 0
      };

    case 'LIVE_VOLUME':
      return (await offscreenRpc({ type: 'LIVE_VOLUME', volume: msg.volume })) ||
        { ok: false, error: '实时降噪未运行。' };

    case 'LIVE_SETTINGS':
      return (await offscreenRpc({ type: 'LIVE_SETTINGS', settings: msg.settings })) ||
        { ok: false, error: '实时降噪未运行。' };

    case 'CHECK_SERVICE':
      try {
        const ctrl = new AbortController();
        const timer = setTimeout(() => ctrl.abort(), 1500);
        const res = await fetch(`${SERVICE_URL}/health`, { cache: 'no-store', signal: ctrl.signal });
        clearTimeout(timer);
        if (!res.ok) return { ok: false, error: `HTTP ${res.status}` };
        const info = await res.json();
        return { ok: true, info };
      } catch (err) {
        return { ok: false, error: err?.message || '无法连接本地服务' };
      }

    default:
      return { ok: false, error: `未知命令: ${msg.type}` };
  }
}

chrome.runtime.onMessage.addListener((msg, _sender, sendResponse) => {
  if (!msg || msg.target !== 'background') return false;
  handleMessage(msg)
    .then((res) => sendResponse(res))
    .catch((err) => sendResponse({ ok: false, error: err?.message || String(err) }));
  return true;
});

chrome.runtime.onInstalled.addListener(() => {
  // 首次安装时探测一次本地服务，便于用户知道是否已启动 exe。
  fetch(`${SERVICE_URL}/health`).catch(() => {});
});
