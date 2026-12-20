/**
 * Offscreen 文档：实际执行音频采集、降噪调用、结果保存与下载。
 * 由 background.js 创建，生命周期内一直存活以保留录音结果。
 */
import { encodeWav, concatFloat32, normalizePeak } from './lib/wav.js';

const SERVICE_URL = 'http://127.0.0.1:8765';
const MAX_DURATION_MS = 15 * 60 * 1000; // 最长 15 分钟，避免占用过多内存

const DEFAULT_SETTINGS = {
  strength: 'medium',
  vocalFocus: true,
  engine: 'auto'
};

const state = {
  recording: false,
  processing: false,
  source: null,
  startedAt: 0,
  level: 0,
  hasResult: false,
  rawBlob: null,
  rawDuration: 0,
  resultBlob: null,
  resultUrl: null,
  meta: null,
  lastError: null,
  settings: { ...DEFAULT_SETTINGS },

  // 运行期对象
  stream: null,
  audioContext: null,
  sourceNode: null,
  workletNode: null,
  monitorGain: null,
  chunks: [],
  totalSamples: 0,
  sampleRate: 48000,
  maxTimer: null,
  lastLevelEmit: 0,
  smoothedLevel: 0
};

/* ------------------------------------------------------------------ */
/* 与 UI / background 通信                                              */
/* ------------------------------------------------------------------ */

function emit(event, payload = {}) {
  chrome.runtime.sendMessage({ target: 'ui', type: 'EVENT', event, payload }).catch(() => {});
}

function snapshot() {
  return {
    ok: true,
    recording: state.recording,
    processing: state.processing,
    source: state.source,
    startedAt: state.startedAt,
    level: state.level,
    hasResult: state.hasResult,
    resultUrl: state.resultUrl,
    meta: state.meta,
    lastError: state.lastError,
    settings: state.settings,
    durationMs: state.recording ? Date.now() - state.startedAt : 0
  };
}

function normalizeSettings(input = {}) {
  return {
    strength: ['light', 'medium', 'strong'].includes(input.strength) ? input.strength : 'medium',
    vocalFocus: input.vocalFocus !== false,
    engine: input.engine === 'demucs' ? 'demucs' : 'auto'
  };
}

/* ------------------------------------------------------------------ */
/* 实时降噪                                                            */
/* ------------------------------------------------------------------ */

const LIVE_DEFAULT_SETTINGS = { strength: 'medium', vocalFocus: true };

const live = {
  active: false,
  starting: false,
  source: 'tab',
  startedAt: 0,
  level: 0,
  volume: 1,
  settings: { ...LIVE_DEFAULT_SETTINGS },
  error: null,
  tabId: null,
  lastEmit: 0,

  stream: null,
  audioContext: null,
  sourceNode: null,
  workletNode: null,
  highpass: null,
  limiter: null,
  gainNode: null
};

function normalizeLiveSettings(input = {}) {
  return {
    strength: ['light', 'medium', 'strong'].includes(input.strength) ? input.strength : 'medium',
    vocalFocus: input.vocalFocus !== false,
    engine: input.engine === 'dsp' ? 'dsp' : 'rnnoise'
  };
}

function liveSnapshot() {
  return {
    ok: true,
    active: live.active,
    starting: live.starting,
    source: live.source,
    startedAt: live.startedAt,
    level: live.level,
    volume: live.volume,
    settings: live.settings,
    error: live.error,
    tabId: live.tabId,
    durationMs: live.active ? Date.now() - live.startedAt : 0
  };
}

function emitLiveState() {
  emit('live-state', liveSnapshot());
}

function rmsToMeter(rms) {
  const db = 20 * Math.log10(Math.max(rms, 1e-8));
  return Math.max(0, Math.min(1, (db + 60) / 60));
}

function teardownLive() {
  try { live.workletNode?.port.close(); } catch {}
  try { live.sourceNode?.disconnect(); } catch {}
  try { live.highpass?.disconnect(); } catch {}
  try { live.workletNode?.disconnect(); } catch {}
  try { live.limiter?.disconnect(); } catch {}
  try { live.gainNode?.disconnect(); } catch {}
  try { live.stream?.getTracks().forEach((track) => track.stop()); } catch {}

  const ctx = live.audioContext;
  live.stream = null;
  live.audioContext = null;
  live.sourceNode = null;
  live.workletNode = null;
  live.highpass = null;
  live.limiter = null;
  live.gainNode = null;

  if (ctx && ctx.state !== 'closed') ctx.close().catch(() => {});
}

async function startLive({ source, deviceId, streamId, settings, volume, tabId }) {
  if (state.recording) return { ok: false, error: '录音进行中，请先停止录音。' };
  if (state.processing) return { ok: false, error: '录音正在处理，请稍候。' };
  if (live.active) await stopLive({ silent: true });

  live.starting = true;
  live.error = null;
  live.source = source === 'mic' ? 'mic' : 'tab';
  live.settings = normalizeLiveSettings({ ...live.settings, ...(settings || {}) });
  live.volume = Math.max(0, Math.min(1.5, Number(volume ?? live.volume) || 0));
  live.tabId = tabId || null;

  let stream;
  try {
    stream = await navigator.mediaDevices.getUserMedia(
      buildConstraints(live.source, deviceId, streamId)
    );
  } catch (err) {
    const message = friendlyMediaError(err);
    live.starting = false;
    live.error = message;
    emitLiveState();
    emit('error', { message });
    return { ok: false, error: message };
  }

  let ctx;
  try {
    try {
      ctx = new AudioContext({ sampleRate: 48000, latencyHint: 'interactive' });
    } catch {
      ctx = new AudioContext({ latencyHint: 'interactive' });
    }
    if (ctx.state === 'suspended') await ctx.resume();
    await ctx.audioWorklet.addModule(chrome.runtime.getURL('worklets/rt-denoise-worklet.js'));

    const sourceNode = ctx.createMediaStreamSource(stream);
    const highpass = ctx.createBiquadFilter();
    highpass.type = 'highpass';
    highpass.frequency.value = 80;
    highpass.Q.value = 0.7;

    const workletNode = new AudioWorkletNode(ctx, 'rt-denoise-processor', {
      numberOfInputs: 1,
      numberOfOutputs: 1,
      outputChannelCount: [2],
      processorOptions: {
        strength: live.settings.strength,
        vocalFocus: live.settings.vocalFocus,
        engine: live.settings.engine
      }
    });

    // 只做安全限幅，避免高音量削波；不再压缩语音动态
    const limiter = ctx.createDynamicsCompressor();
    limiter.threshold.value = -1;
    limiter.knee.value = 0;
    limiter.ratio.value = 20;
    limiter.attack.value = 0.001;
    limiter.release.value = 0.1;

    const gainNode = ctx.createGain();
    gainNode.gain.value = live.volume;

    sourceNode
      .connect(highpass)
      .connect(workletNode)
      .connect(gainNode)
      .connect(limiter)
      .connect(ctx.destination);

    live.stream = stream;
    live.audioContext = ctx;
    live.sourceNode = sourceNode;
    live.workletNode = workletNode;
    live.highpass = highpass;
    live.limiter = limiter;
    live.gainNode = gainNode;

    workletNode.port.onmessage = (event) => {
      const data = event.data;
      if (!data || data.type !== 'level') return;
      const target = rmsToMeter(data.rms || 0);
      live.level = live.level * 0.55 + target * 0.45;
      const now = Date.now();
      if (now - live.lastEmit > 80) {
        live.lastEmit = now;
        emitLiveState();
      }
    };

    stream.getAudioTracks().forEach((track) => {
      track.addEventListener('ended', () => {
        if (live.active) stopLive({ reason: '音频流已结束（页面关闭或设备断开）' });
      });
    });

    live.active = true;
    live.starting = false;
    live.startedAt = Date.now();
    live.level = 0;
    live.lastEmit = Date.now();
    emitLiveState();
    return { ok: true, state: liveSnapshot() };
  } catch (err) {
    live.starting = false;
    teardownLive();
    try { stream.getTracks().forEach((track) => track.stop()); } catch {}
    const message = `实时降噪启动失败：${err?.message || err}`;
    live.error = message;
    emitLiveState();
    emit('error', { message });
    return { ok: false, error: message };
  }
}

async function stopLive({ silent = false, reason = '' } = {}) {
  const wasActive = live.active;
  live.active = false;
  live.starting = false;
  live.level = 0;
  teardownLive();
  if (!silent) emitLiveState();
  if (reason && wasActive) emit('notice', { message: reason });
  return { ok: true, state: liveSnapshot() };
}

function setLiveVolume(volume) {
  const value = Math.max(0, Math.min(1.5, Number(volume)));
  if (!Number.isFinite(value)) return { ok: false, error: '音量参数无效' };
  live.volume = value;
  if (live.gainNode && live.audioContext) {
    live.gainNode.gain.setTargetAtTime(value, live.audioContext.currentTime, 0.02);
  }
  emitLiveState();
  return { ok: true, state: liveSnapshot() };
}

function updateLiveSettings(settings) {
  live.settings = normalizeLiveSettings({ ...live.settings, ...(settings || {}) });
  if (live.workletNode) {
    live.workletNode.port.postMessage({
      type: 'settings',
      strength: live.settings.strength,
      vocalFocus: live.settings.vocalFocus
    });
  }
  emitLiveState();
  return { ok: true, state: liveSnapshot() };
}

/* ------------------------------------------------------------------ */
/* 录音                                                                */
/* ------------------------------------------------------------------ */

function friendlyMediaError(err) {
  const name = err?.name || '';
  if (name === 'NotAllowedError' || name === 'SecurityError') {
    return '麦克风权限被拒绝：请在弹窗中点击允许，或在 Chrome 设置中允许本扩展使用麦克风。';
  }
  if (name === 'NotFoundError' || name === 'OverconstrainedError') return '没有找到可用的麦克风设备。';
  if (name === 'NotReadableError') return '麦克风正被其他程序占用，请关闭后重试。';
  if (name === 'AbortError') return '录音启动被中断，请重试。';
  return err?.message || String(err);
}

function buildConstraints(source, deviceId, streamId) {
  if (source === 'tab') {
    if (!streamId) throw new Error('标签页音频流获取失败，请重新点击按钮。');
    return {
      audio: {
        mandatory: {
          chromeMediaSource: 'tab',
          chromeMediaSourceId: streamId
        }
      },
      video: false
    };
  }
  const audio = {
    echoCancellation: false,
    noiseSuppression: false,
    autoGainControl: false,
    channelCount: 1
  };
  if (deviceId) audio.deviceId = { exact: deviceId };
  return { audio, video: false };
}

async function startRecording({ source, deviceId, streamId, settings }) {
  if (state.recording) return { ok: false, error: '已有录音进行中。' };
  if (state.processing) return { ok: false, error: '上一段音频还在处理，请稍候。' };
  if (live.active) return { ok: false, error: '实时降噪运行中，请先在「实时降噪」页停止。' };

  clearResult();
  state.settings = normalizeSettings({ ...state.settings, ...(settings || {}) });
  state.lastError = null;
  state.source = source === 'tab' ? 'tab' : 'mic';

  let stream;
  try {
    stream = await navigator.mediaDevices.getUserMedia(
      buildConstraints(state.source, deviceId, streamId)
    );
  } catch (err) {
    const message = friendlyMediaError(err);
    state.lastError = message;
    emit('error', { message });
    return { ok: false, error: message };
  }

  let ctx;
  try {
    try {
      ctx = new AudioContext({ sampleRate: 48000, latencyHint: 'interactive' });
    } catch {
      ctx = new AudioContext({ latencyHint: 'interactive' });
    }
    if (ctx.state === 'suspended') await ctx.resume();
    await ctx.audioWorklet.addModule(chrome.runtime.getURL('worklets/recorder-worklet.js'));

    const workletNode = new AudioWorkletNode(ctx, 'recorder-processor', {
      numberOfInputs: 1,
      numberOfOutputs: 1,
      outputChannelCount: [1],
      processorOptions: { bufferSize: 4096 }
    });

    const sourceNode = ctx.createMediaStreamSource(stream);

    // Worklet 需要一个输出路径才会持续被调度，用 0 增益连到 destination。
    const silentGain = ctx.createGain();
    silentGain.gain.value = 0;
    sourceNode.connect(workletNode);
    workletNode.connect(silentGain).connect(ctx.destination);

    // 标签页音频需要放回扬声器；麦克风不回放，避免啸叫。
    let monitorGain = null;
    if (state.source === 'tab') {
      monitorGain = ctx.createGain();
      monitorGain.gain.value = 1;
      sourceNode.connect(monitorGain).connect(ctx.destination);
    }

    state.stream = stream;
    state.audioContext = ctx;
    state.sourceNode = sourceNode;
    state.workletNode = workletNode;
    state.monitorGain = monitorGain;
    state.chunks = [];
    state.totalSamples = 0;
    state.sampleRate = ctx.sampleRate;

    workletNode.port.onmessage = (event) => {
      const data = event.data;
      if (!data || data.type !== 'data') return;
      state.chunks.push(new Float32Array(data.buffer));
      state.totalSamples += data.buffer.byteLength / 4;

      const rawLevel = Math.min(1, Math.sqrt(data.rms || 0) * 6);
      state.smoothedLevel = state.smoothedLevel * 0.6 + rawLevel * 0.4;
      state.level = state.smoothedLevel;
      const now = Date.now();
      if (now - state.lastLevelEmit > 80) {
        state.lastLevelEmit = now;
        emit('level', { level: state.level });
      }
    };

    stream.getAudioTracks().forEach((track) => {
      track.addEventListener('ended', () => {
        if (state.recording) stopRecording({ auto: true, reason: '音频流已结束' });
      });
    });

    state.recording = true;
    state.processing = false;
    state.startedAt = Date.now();
    state.level = 0;

    setupMaxDurationTimer();
    emit('state', snapshot());
    return { ok: true, state: snapshot() };
  } catch (err) {
    cleanupRuntime();
    try { stream.getTracks().forEach((t) => t.stop()); } catch {}
    const message = `录音初始化失败：${err?.message || err}`;
    state.lastError = message;
    emit('error', { message });
    return { ok: false, error: message };
  }
}

function setupMaxDurationTimer() {
  clearTimeout(state.maxTimer);
  state.maxTimer = setTimeout(() => {
    if (state.recording) {
      emit('notice', { message: '已达到单次最长录音时长（15 分钟），已自动停止。' });
      stopRecording({ auto: true, reason: '达到最长录音时长' });
    }
  }, MAX_DURATION_MS);
}

function cleanupRuntime() {
  clearTimeout(state.maxTimer);
  state.maxTimer = null;
  try { state.workletNode?.port.close(); } catch {}
  try { state.workletNode?.disconnect(); } catch {}
  try { state.sourceNode?.disconnect(); } catch {}
  try { state.monitorGain?.disconnect(); } catch {}
  try { state.stream?.getTracks().forEach((t) => t.stop()); } catch {}
  const ctx = state.audioContext;
  state.stream = null;
  state.sourceNode = null;
  state.workletNode = null;
  state.monitorGain = null;
  state.audioContext = null;
  if (ctx && ctx.state !== 'closed') ctx.close().catch(() => {});
}

async function stopRecording({ auto = false, reason = '' } = {}) {
  if (!state.recording) return { ok: false, error: '当前没有正在进行的录音。' };

  state.recording = false;
  state.level = 0;
  state.smoothedLevel = 0;

  // 让 worklet 把不足一个 block 的尾巴吐出来，再关闭。
  try { state.workletNode?.port.postMessage({ type: 'flush' }); } catch {}
  await new Promise((resolve) => setTimeout(resolve, 120));

  const chunks = state.chunks;
  const totalSamples = state.totalSamples;
  const sampleRate = state.sampleRate;

  cleanupRuntime();
  state.chunks = [];
  state.totalSamples = 0;

  if (!totalSamples) {
    state.lastError = '没有录到任何声音，请检查声源后重试。';
    emit('error', { message: state.lastError });
    emit('state', snapshot());
    return { ok: false, error: state.lastError };
  }

  const float32 = concatFloat32(chunks, totalSamples);
  state.rawBlob = encodeWav(float32, sampleRate);
  state.rawDuration = totalSamples / sampleRate;
  state.meta = null;

  emit('state', snapshot());
  if (reason) emit('notice', { message: reason });

  // 不阻塞停止操作，异步完成降噪处理。
  processAndPublish(float32, sampleRate).catch((err) => {
    state.processing = false;
    state.lastError = err?.message || String(err);
    emit('error', { message: state.lastError });
    emit('state', snapshot());
  });

  return { ok: true };
}

/* ------------------------------------------------------------------ */
/* 降噪处理                                                            */
/* ------------------------------------------------------------------ */

async function denoiseViaService(rawBlob, settings) {
  const form = new FormData();
  form.append('file', rawBlob, 'recording.wav');
  form.append('strength', settings.strength);
  form.append('vocalFocus', settings.vocalFocus ? '1' : '0');
  form.append('engine', settings.engine);

  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), 240000);
  try {
    const res = await fetch(`${SERVICE_URL}/api/denoise`, {
      method: 'POST',
      body: form,
      signal: controller.signal
    });
    if (!res.ok) {
      let detail = '';
      try {
        const body = await res.json();
        if (body && body.error) detail = `：${body.error}`;
      } catch {}
      throw new Error(`本地服务返回 HTTP ${res.status}${detail}`);
    }
    const blob = await res.blob();
    if (!blob.size) throw new Error('本地服务返回了空音频。');
    return {
      blob,
      engine: res.headers.get('X-Engine') || 'spectral',
      processingMs: Number(res.headers.get('X-Processing-Ms') || 0)
    };
  } catch (err) {
    if (err?.name === 'AbortError') throw new Error('本地服务处理超时。');
    throw err;
  } finally {
    clearTimeout(timer);
  }
}

/** 本地兜底：高通 + 低通 + 软噪声门 + 压缩 + 峰值归一化。 */
async function fallbackProcess(float32, sampleRate) {
  const length = float32.length;
  const ctx = new OfflineAudioContext(1, length, sampleRate);
  const buffer = ctx.createBuffer(1, length, sampleRate);
  buffer.copyToChannel(float32, 0);

  const src = ctx.createBufferSource();
  src.buffer = buffer;

  const highpass = ctx.createBiquadFilter();
  highpass.type = 'highpass';
  highpass.frequency.value = 80;
  highpass.Q.value = 0.7;

  const lowpass = ctx.createBiquadFilter();
  lowpass.type = 'lowpass';
  lowpass.frequency.value = 10500;
  lowpass.Q.value = 0.7;

  const compressor = ctx.createDynamicsCompressor();
  compressor.threshold.value = -42;
  compressor.knee.value = 12;
  compressor.ratio.value = 5;
  compressor.attack.value = 0.004;
  compressor.release.value = 0.25;

  src.connect(highpass).connect(lowpass).connect(compressor).connect(ctx.destination);
  src.start();

  const rendered = await ctx.startRendering();
  const out = rendered.getChannelData(0).slice();
  return normalizePeak(out);
}

async function decodeWavToFloat(blob, sampleRate) {
  const arrayBuffer = await blob.arrayBuffer();
  const ctx = new OfflineAudioContext(1, 1, sampleRate);
  const decoded = await ctx.decodeAudioData(arrayBuffer);
  const out = new Float32Array(decoded.length);
  const channels = decoded.numberOfChannels;
  for (let ch = 0; ch < channels; ch++) {
    const data = decoded.getChannelData(ch);
    for (let i = 0; i < data.length; i++) out[i] += data[i] / channels;
  }
  return out;
}

async function processAndPublish(float32, sampleRate) {
  state.processing = true;
  state.lastError = null;
  emit('state', snapshot());

  const started = performance.now();
  let resultBlob;
  let engine;
  let fallback = false;
  let fallbackReason = '';

  try {
    const result = await denoiseViaService(state.rawBlob, state.settings);
    resultBlob = result.blob;
    engine = result.engine;
  } catch (err) {
    fallback = true;
    fallbackReason = err?.message || String(err);
    try {
      const processed = await fallbackProcess(float32, sampleRate);
      resultBlob = encodeWav(processed, sampleRate);
      engine = 'builtin-fallback';
    } catch (fallbackErr) {
      state.processing = false;
      state.lastError = `降噪失败：${fallbackReason}；内置降噪也失败：${fallbackErr?.message || fallbackErr}`;
      emit('error', { message: state.lastError });
      emit('state', snapshot());
      return;
    }
  }

  revokeResultUrl();
  state.resultBlob = resultBlob;
  state.resultUrl = URL.createObjectURL(resultBlob);
  state.hasResult = true;
  state.processing = false;
  state.meta = {
    engine,
    source: state.source,
    durationSec: Math.round((sampleRate ? float32.length / sampleRate : state.rawDuration) * 10) / 10,
    sampleRate,
    sizeBytes: resultBlob.size,
    processingMs: Math.round(performance.now() - started),
    fallback,
    fallbackReason,
    settings: { ...state.settings }
  };

  emit('result', snapshot());
  emit('state', snapshot());
}

async function reprocess(settings) {
  if (state.recording) return { ok: false, error: '请先停止当前录音。' };
  if (state.processing) return { ok: false, error: '正在处理中，请稍候。' };
  if (!state.rawBlob) return { ok: false, error: '没有可重新处理的录音。' };

  state.settings = normalizeSettings({ ...state.settings, ...(settings || {}) });
  try {
    const float32 = await decodeWavToFloat(state.rawBlob, state.sampleRate);
    processAndPublish(float32, state.sampleRate);
    return { ok: true };
  } catch (err) {
    const message = `读取原始录音失败：${err?.message || err}`;
    state.lastError = message;
    emit('error', { message });
    return { ok: false, error: message };
  }
}

/* ------------------------------------------------------------------ */
/* 结果管理                                                            */
/* ------------------------------------------------------------------ */

function revokeResultUrl() {
  if (state.resultUrl) {
    try { URL.revokeObjectURL(state.resultUrl); } catch {}
    state.resultUrl = null;
  }
}

function clearResult() {
  revokeResultUrl();
  state.rawBlob = null;
  state.rawDuration = 0;
  state.resultBlob = null;
  state.hasResult = false;
  state.meta = null;
  state.lastError = null;
}

function timestampName() {
  const d = new Date();
  const pad = (n) => String(n).padStart(2, '0');
  return `清音-${d.getFullYear()}${pad(d.getMonth() + 1)}${pad(d.getDate())}-${pad(d.getHours())}${pad(d.getMinutes())}${pad(d.getSeconds())}.wav`;
}

async function downloadResult() {
  if (!state.resultUrl) return { ok: false, error: '还没有可下载的处理结果。' };
  try {
    const id = await chrome.downloads.download({
      url: state.resultUrl,
      filename: timestampName(),
      saveAs: true
    });
    return { ok: true, downloadId: id };
  } catch (err) {
    return { ok: false, error: err?.message || String(err) };
  }
}

/* ------------------------------------------------------------------ */
/* 消息入口                                                            */
/* ------------------------------------------------------------------ */

async function handleMessage(msg) {
  switch (msg.type) {
    case 'START':
      return startRecording(msg);
    case 'STOP':
      return stopRecording({ reason: '用户停止录音' });
    case 'GET_STATE':
      return snapshot();
    case 'DOWNLOAD':
      return downloadResult();
    case 'REPROCESS':
      return reprocess(msg.settings);
    case 'CLEAR':
      if (state.recording) return { ok: false, error: '请先停止当前录音。' };
      if (state.processing) return { ok: false, error: '正在处理中，请稍候再清除。' };
      clearResult();
      emit('state', snapshot());
      return { ok: true };

    case 'LIVE_START':
      return startLive(msg);
    case 'LIVE_STOP':
      return stopLive({ reason: '用户停止实时降噪' });
    case 'GET_LIVE_STATE':
      return liveSnapshot();
    case 'LIVE_VOLUME':
      return setLiveVolume(msg.volume);
    case 'LIVE_SETTINGS':
      return updateLiveSettings(msg.settings);

    default:
      return { ok: false, error: `未知命令: ${msg.type}` };
  }
}

chrome.runtime.onMessage.addListener((msg, _sender, sendResponse) => {
  if (!msg || msg.target !== 'offscreen') return false;
  handleMessage(msg)
    .then((res) => sendResponse(res))
    .catch((err) => sendResponse({ ok: false, error: err?.message || String(err) }));
  return true;
});

// 处理音频需要保持页面活跃；此处仅初始化状态。
console.log('[ClearVoice] offscreen ready');
