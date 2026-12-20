/**
 * 清音 ClearVoice - 弹窗 UI 逻辑
 * 两种模式：实时降噪（默认）/ 录音导出
 */

const SERVICE_URL = 'http://127.0.0.1:8765';

const STORAGE_KEY = 'clearVoiceSettings';
const SOURCE_KEY = 'clearVoiceSource';
const DEVICE_KEY = 'clearVoiceDeviceId';

const LIVE_SETTINGS_KEY = 'clearVoiceLiveSettings';
const LIVE_SOURCE_KEY = 'clearVoiceLiveSource';
const LIVE_DEVICE_KEY = 'clearVoiceLiveDeviceId';
const LIVE_VOLUME_KEY = 'clearVoiceLiveVolume';
const MODE_KEY = 'clearVoiceMode';

const $ = (id) => document.getElementById(id);

let mode = 'live';

const ui = {
  source: 'mic',
  deviceId: '',
  recording: false,
  processing: false,
  starting: false,
  startedAt: 0,
  level: 0,
  hasResult: false,
  resultUrl: null,
  meta: null,
  errorUntil: 0
};

const live = {
  active: false,
  starting: false,
  source: 'tab',
  deviceId: '',
  startedAt: 0,
  level: 0,
  volume: 1,
  settings: { strength: 'medium', vocalFocus: true },
  error: null,
  errorUntil: 0,
  lastVolumeSent: 0,
  volumeTimer: null
};

/* ------------------------------------------------------------------ */
/* 与 background 通信                                                   */
/* ------------------------------------------------------------------ */

function rpc(message) {
  return chrome.runtime
    .sendMessage({ target: 'background', ...message })
    .then((res) => res || { ok: false, error: '后台没有响应，请重新打开插件。' })
    .catch((err) => ({ ok: false, error: err?.message || String(err) }));
}

/* ------------------------------------------------------------------ */
/* 初始化                                                              */
/* ------------------------------------------------------------------ */

async function init() {
  if (chrome.extension && chrome.extension.inIncognitoContext) {
    $('incognitoTag').classList.remove('hidden');
  }

  bindEvents();
  await loadSettings();
  await loadLiveSettings();
  updateModeUI();
  updateSourceUI();
  updateLiveSourceUI();
  await refreshDevices();
  refreshService();

  const [recordState, liveState] = await Promise.all([
    rpc({ type: 'GET_STATE' }),
    rpc({ type: 'GET_LIVE_STATE' })
  ]);
  if (recordState && recordState.ok) renderState(recordState);
  if (liveState && liveState.ok) renderLiveState(liveState);

  setInterval(tickTimer, 250);
  setInterval(refreshService, 10000);
}

function bindEvents() {
  // 模式切换
  document.querySelectorAll('#modeSwitch button').forEach((btn) => {
    btn.addEventListener('click', () => setMode(btn.dataset.mode));
  });

  // 录音模式
  document.querySelectorAll('#sourceSwitch button').forEach((btn) => {
    btn.addEventListener('click', () => {
      if (ui.recording || ui.processing) return;
      ui.source = btn.dataset.source;
      updateSourceUI();
      saveSettings();
    });
  });

  $('deviceSelect').addEventListener('change', () => {
    ui.deviceId = $('deviceSelect').value;
    saveSettings();
  });

  $('strength').addEventListener('change', saveSettings);
  $('vocalFocus').addEventListener('change', saveSettings);

  $('recordBtn').addEventListener('click', () => {
    if (ui.recording) stopRecording();
    else startRecording();
  });

  $('downloadBtn').addEventListener('click', downloadResult);
  $('reprocessBtn').addEventListener('click', reprocess);
  $('clearBtn').addEventListener('click', clearResult);

  // 实时模式
  document.querySelectorAll('#liveSourceSwitch button').forEach((btn) => {
    btn.addEventListener('click', () => {
      if (live.active || live.starting) return;
      live.source = btn.dataset.liveSource;
      updateLiveSourceUI();
      saveLiveSettings();
    });
  });

  $('liveDeviceSelect').addEventListener('change', () => {
    live.deviceId = $('liveDeviceSelect').value;
    saveLiveSettings();
  });

  $('liveStrength').addEventListener('change', onLiveSettingChange);
  $('liveVocalFocus').addEventListener('change', onLiveSettingChange);
  $('liveEngine').addEventListener('change', () => {
    saveLiveSettings();
    updateLiveLatencyNote();
  });
  $('liveVolume').addEventListener('input', onLiveVolumeInput);
  $('liveBtn').addEventListener('click', () => {
    if (live.active) stopLive();
    else startLive();
  });

  $('refreshService').addEventListener('click', refreshService);
  $('serviceBadge').addEventListener('click', refreshService);

  chrome.runtime.onMessage.addListener((msg) => {
    if (!msg || msg.target !== 'ui' || msg.type !== 'EVENT') return;
    handleEvent(msg.event, msg.payload || {});
  });
}

function handleEvent(event, payload) {
  switch (event) {
    case 'state':
      renderState(payload);
      break;
    case 'live-state':
      renderLiveState(payload);
      break;
    case 'level':
      ui.level = payload.level || 0;
      updateMeter(ui.level);
      break;
    case 'result':
      renderState(payload);
      setHint('处理完成，可以试听或下载 WAV。', 'ok');
      break;
    case 'error':
      setHint(payload.message, 'error');
      setLiveHint(payload.message, 'error');
      break;
    case 'notice':
      setHint(payload.message || '');
      if (mode === 'live') setLiveHint(payload.message || '');
      break;
    default:
      break;
  }
}

/* ------------------------------------------------------------------ */
/* 模式                                                                */
/* ------------------------------------------------------------------ */

function setMode(next) {
  mode = next === 'record' ? 'record' : 'live';
  updateModeUI();
  chrome.storage.local.set({ [MODE_KEY]: mode }).catch(() => {});
}

function updateModeUI() {
  document.querySelectorAll('#modeSwitch button').forEach((btn) => {
    btn.classList.toggle('active', btn.dataset.mode === mode);
  });
  $('livePanel').classList.toggle('hidden', mode !== 'live');
  $('recordPanel').classList.toggle('hidden', mode !== 'record');
}

/* ------------------------------------------------------------------ */
/* 实时降噪                                                            */
/* ------------------------------------------------------------------ */

async function startLive() {
  if (live.starting) return;
  if (live.active) {
    stopLive();
    return;
  }
  if (ui.recording || ui.processing) {
    setLiveHint('录音进行中，请先停止录音。', 'error');
    return;
  }

  if (live.source === 'mic') {
    const perm = await ensureMicPermission();
    if (!perm.ok) {
      setLiveHint(perm.error, 'error');
      return;
    }
    await refreshDevices();
  }

  live.starting = true;
  $('liveBtn').classList.add('processing');
  $('liveBtn').disabled = true;
  setLiveHint('正在启动实时降噪…');

  const res = await rpc({
    type: 'LIVE_START',
    source: live.source,
    deviceId: live.source === 'mic' ? live.deviceId : null,
    settings: collectLiveSettings(),
    volume: live.volume
  });

  live.starting = false;
  $('liveBtn').classList.remove('processing');

  if (!res || !res.ok) {
    $('liveBtn').disabled = false;
    setLiveHint(res?.error || '启动实时降噪失败。', 'error');
    updateLiveSourceUI();
    return;
  }
  if (res.state) renderLiveState(res.state);
}

async function stopLive() {
  setLiveHint('正在停止实时降噪…');
  const res = await rpc({ type: 'LIVE_STOP' });
  if (!res || !res.ok) {
    setLiveHint(res?.error || '停止实时降噪失败。', 'error');
  } else if (res.state) {
    renderLiveState(res.state);
  }
}

function renderLiveState(s) {
  if (!s) return;

  live.active = !!s.active;
  live.starting = !!s.starting;
  if (live.active) {
    live.source = s.source === 'mic' ? 'mic' : 'tab';
    live.startedAt = s.startedAt || Date.now();
    if (s.settings) live.settings = { ...live.settings, ...s.settings };
    if (typeof s.volume === 'number') live.volume = s.volume;
  }
  if (typeof s.level === 'number') live.level = s.level;
  live.error = s.error || null;

  const btn = $('liveBtn');
  btn.classList.toggle('recording', live.active);
  btn.classList.toggle('processing', live.starting);
  btn.disabled = live.starting;
  btn.setAttribute('aria-label', live.active ? '停止实时降噪' : '开启实时降噪');

  $('liveMeterFill').style.transform =
    `scaleX(${(live.active ? Math.max(0, Math.min(1, live.level)) : 0).toFixed(3)})`;
  if (!live.active) $('liveTimer').textContent = '未运行';

  if (document.activeElement !== $('liveVolume')) {
    const pct = Math.round((live.volume ?? 1) * 100);
    $('liveVolume').value = String(pct);
    $('liveVolumeLabel').textContent = `${pct}%`;
  }

  updateLiveSourceUI();
  const liveModeBtn = document.querySelector('#modeSwitch button[data-mode="live"]');
  if (liveModeBtn) liveModeBtn.classList.toggle('running', live.active);

  if (live.starting) setLiveHint('正在启动实时降噪…');
  else if (live.active) setLiveHint('实时降噪中，声音已由清音处理并输出。', 'ok');
  else if (live.error) setLiveHint(live.error, 'error');
  else renderLiveDefaultHint();
}

function renderLiveDefaultHint() {
  if (Date.now() < live.errorUntil) return;
  if (live.source === 'mic') {
    setLiveHint('点击开启麦克风实时监听（请佩戴耳机，避免啸叫）');
  } else {
    setLiveHint('点击开启；可关闭弹窗，降噪持续生效');
  }
}

function setLiveHint(text, kind = '') {
  const hint = $('liveHint');
  hint.textContent = text || '';
  hint.classList.toggle('error', kind === 'error');
  hint.classList.toggle('ok', kind === 'ok');
  if (kind === 'error') live.errorUntil = Date.now() + 7000;
}

function updateLiveSourceUI() {
  document.querySelectorAll('#liveSourceSwitch button').forEach((btn) => {
    btn.classList.toggle('active', btn.dataset.liveSource === live.source);
    btn.disabled = live.active || live.starting;
  });

  const isMic = live.source === 'mic';
  $('liveDeviceSelect').classList.toggle('hidden', !isMic);
  $('liveDeviceSelect').disabled = live.active || live.starting;
  $('liveEngine').disabled = live.active || live.starting;

  $('liveSourceHint').textContent = isMic
    ? '实时处理麦克风并外放，请佩戴耳机避免啸叫。'
    : '接管当前标签页音频，边看边降噪。';

  updateLiveLatencyNote();
}

function updateLiveLatencyNote() {
  const engine = $('liveEngine').value;
  const base = engine === 'dsp'
    ? '低延迟引擎约 10–20ms，噪声复杂时可能有轻微谱伪影。'
    : '人声优先引擎约 40–60ms，语音更自然。';
  const extra = live.source === 'mic'
    ? '麦克风会外放，请务必佩戴耳机。'
    : '降噪期间标签页声音由清音接管输出。';
  $('liveLatencyNote').textContent = `${base}${extra}`;
}

function collectLiveSettings() {
  return {
    strength: $('liveStrength').value,
    vocalFocus: $('liveVocalFocus').checked,
    engine: $('liveEngine').value
  };
}

function onLiveSettingChange() {
  saveLiveSettings();
  if (live.active) {
    rpc({ type: 'LIVE_SETTINGS', settings: collectLiveSettings() });
  }
}

function onLiveVolumeInput() {
  const percent = Number($('liveVolume').value);
  live.volume = Math.max(0, Math.min(1.5, percent / 100));
  $('liveVolumeLabel').textContent = `${percent}%`;
  chrome.storage.local.set({ [LIVE_VOLUME_KEY]: live.volume }).catch(() => {});

  if (!live.active) return;
  const now = Date.now();
  const send = () => {
    live.lastVolumeSent = Date.now();
    rpc({ type: 'LIVE_VOLUME', volume: live.volume });
  };
  if (now - live.lastVolumeSent > 100) {
    send();
  } else {
    clearTimeout(live.volumeTimer);
    live.volumeTimer = setTimeout(send, 120);
  }
}

/* ------------------------------------------------------------------ */
/* 录音控制                                                            */
/* ------------------------------------------------------------------ */

async function startRecording() {
  if (ui.starting || ui.recording || ui.processing) return;
  if (live.active || live.starting) {
    showError('实时降噪运行中，请先在「实时降噪」页停止。');
    return;
  }

  if (ui.source === 'mic') {
    const perm = await ensureMicPermission();
    if (!perm.ok) {
      showError(perm.error);
      return;
    }
    await refreshDevices();
  }

  ui.starting = true;
  renderControls();
  setHint('正在启动录音…');

  const res = await rpc({
    type: 'START',
    source: ui.source,
    deviceId: ui.source === 'mic' ? ui.deviceId : null,
    settings: collectSettings()
  });

  ui.starting = false;
  if (!res || !res.ok) {
    showError(res?.error || '启动录音失败。');
    renderControls();
    return;
  }
  if (res.state) renderState(res.state);
}

async function stopRecording() {
  setHint('正在停止并保存录音…');
  const res = await rpc({ type: 'STOP' });
  if (!res || !res.ok) showError(res?.error || '停止录音失败。');
}

async function ensureMicPermission() {
  try {
    const stream = await navigator.mediaDevices.getUserMedia({ audio: true });
    stream.getTracks().forEach((track) => track.stop());
    return { ok: true };
  } catch (err) {
    return { ok: false, error: friendlyMediaError(err) };
  }
}

function friendlyMediaError(err) {
  const name = err?.name || '';
  if (name === 'NotAllowedError' || name === 'SecurityError') {
    return '麦克风权限被拒绝：请在弹窗提示中点击允许。若弹窗已关闭，请重新打开插件再试一次。';
  }
  if (name === 'NotFoundError' || name === 'OverconstrainedError') return '没有找到可用的麦克风设备。';
  if (name === 'NotReadableError') return '麦克风正被其他程序占用，请关闭后重试。';
  return err?.message || String(err);
}

/* ------------------------------------------------------------------ */
/* 设备与设置                                                          */
/* ------------------------------------------------------------------ */

async function refreshDevices() {
  let mics = [];
  try {
    const devices = await navigator.mediaDevices.enumerateDevices();
    mics = devices.filter((device) => device.kind === 'audioinput');
  } catch {
    /* 部分环境不允许枚举设备 */
  }

  fillDeviceSelect($('deviceSelect'), mics, ui.deviceId, '默认麦克风');
  ui.deviceId = $('deviceSelect').value;

  fillDeviceSelect($('liveDeviceSelect'), mics, live.deviceId, '默认麦克风');
  live.deviceId = $('liveDeviceSelect').value;
}

function fillDeviceSelect(select, mics, previous, defaultLabel) {
  select.innerHTML = '';
  if (mics.length === 0) {
    const option = document.createElement('option');
    option.value = '';
    option.textContent = defaultLabel;
    select.appendChild(option);
    return;
  }
  mics.forEach((device, index) => {
    const option = document.createElement('option');
    option.value = device.deviceId;
    option.textContent = device.label || `麦克风 ${index + 1}`;
    select.appendChild(option);
  });
  if (previous && [...select.options].some((option) => option.value === previous)) {
    select.value = previous;
  }
}

async function loadSettings() {
  try {
    const data = await chrome.storage.local.get([STORAGE_KEY, SOURCE_KEY, DEVICE_KEY]);
    const settings = data[STORAGE_KEY] || {};
    if (['light', 'medium', 'strong'].includes(settings.strength)) {
      $('strength').value = settings.strength;
    }
    $('vocalFocus').checked = settings.vocalFocus !== false;
    if (data[SOURCE_KEY] === 'tab') ui.source = 'tab';
    ui.deviceId = data[DEVICE_KEY] || '';
  } catch {
    /* 使用默认设置 */
  }
}

async function loadLiveSettings() {
  try {
    const data = await chrome.storage.local.get([
      LIVE_SETTINGS_KEY, LIVE_SOURCE_KEY, LIVE_DEVICE_KEY, LIVE_VOLUME_KEY, MODE_KEY
    ]);
    const settings = data[LIVE_SETTINGS_KEY] || {};
    if (['light', 'medium', 'strong'].includes(settings.strength)) {
      $('liveStrength').value = settings.strength;
    }
    $('liveVocalFocus').checked = settings.vocalFocus !== false;
    $('liveEngine').value = settings.engine === 'dsp' ? 'dsp' : 'rnnoise';
    live.source = data[LIVE_SOURCE_KEY] === 'mic' ? 'mic' : 'tab';
    live.deviceId = data[LIVE_DEVICE_KEY] || '';

    const volume = Number(data[LIVE_VOLUME_KEY]);
    if (Number.isFinite(volume) && volume >= 0 && volume <= 1.5) live.volume = volume;
    const percent = Math.round(live.volume * 100);
    $('liveVolume').value = String(percent);
    $('liveVolumeLabel').textContent = `${percent}%`;

    mode = data[MODE_KEY] === 'record' ? 'record' : 'live';
  } catch {
    /* 使用默认设置 */
  }
}

function collectSettings() {
  return {
    strength: $('strength').value,
    vocalFocus: $('vocalFocus').checked,
    engine: 'auto'
  };
}

async function saveSettings() {
  try {
    await chrome.storage.local.set({
      [STORAGE_KEY]: collectSettings(),
      [SOURCE_KEY]: ui.source,
      [DEVICE_KEY]: ui.deviceId
    });
  } catch {
    /* 忽略存储失败 */
  }
}

async function saveLiveSettings() {
  try {
    await chrome.storage.local.set({
      [LIVE_SETTINGS_KEY]: collectLiveSettings(),
      [LIVE_SOURCE_KEY]: live.source,
      [LIVE_DEVICE_KEY]: live.deviceId
    });
  } catch {
    /* 忽略存储失败 */
  }
}

function updateSourceUI() {
  document.querySelectorAll('#sourceSwitch button').forEach((btn) => {
    btn.classList.toggle('active', btn.dataset.source === ui.source);
  });
  const isMic = ui.source === 'mic';
  $('deviceSelect').classList.toggle('hidden', !isMic);
  $('sourceHint').textContent = isMic
    ? '使用所选麦克风录音，不会回放以免啸叫。'
    : '录制当前标签页播放的声音（如会议、视频），录音期间声音会正常外放。';
}

/* ------------------------------------------------------------------ */
/* 录音渲染                                                            */
/* ------------------------------------------------------------------ */

function renderState(s) {
  if (!s) return;

  if (typeof s.recording === 'boolean') ui.recording = s.recording;
  if (typeof s.processing === 'boolean') ui.processing = s.processing;
  if (typeof s.startedAt === 'number' && s.startedAt) ui.startedAt = s.startedAt;
  if (typeof s.level === 'number') ui.level = s.level;
  ui.hasResult = !!s.hasResult;
  ui.resultUrl = s.resultUrl || null;
  ui.meta = s.meta || null;

  renderControls();
  updateMeter(ui.recording ? ui.level : 0);
  renderResult();
  renderDefaultHint();
}

function renderControls() {
  const btn = $('recordBtn');
  btn.classList.toggle('recording', ui.recording);
  btn.classList.toggle('processing', ui.processing);
  btn.disabled = ui.starting || ui.processing;
  btn.setAttribute('aria-label', ui.recording ? '停止录音' : '开始录音');

  const locked = ui.recording || ui.processing || ui.starting;
  document.querySelectorAll('#sourceSwitch button').forEach((b) => { b.disabled = locked; });
  $('deviceSelect').disabled = locked;

  const reprocessBtn = $('reprocessBtn');
  if (reprocessBtn) reprocessBtn.disabled = ui.processing || !ui.hasResult;

  const recordModeBtn = document.querySelector('#modeSwitch button[data-mode="record"]');
  if (recordModeBtn) recordModeBtn.classList.toggle('running', ui.recording);

  if (ui.starting) setHint('正在启动录音…');
  else if (ui.recording) setHint('正在录音，再次点击红色按钮停止。');
  else if (ui.processing) setHint('正在降噪处理，请稍候…');
}

function updateMeter(level) {
  const value = Math.max(0, Math.min(1, level || 0));
  $('meterFill').style.transform = `scaleX(${value.toFixed(3)})`;
}

function tickTimer() {
  const timer = $('timer');
  if (ui.recording) {
    timer.textContent = formatDuration(Date.now() - ui.startedAt);
  } else if (ui.processing) {
    timer.textContent = '--:--';
  } else {
    timer.textContent = '00:00';
  }

  if (live.active) {
    $('liveTimer').textContent = formatDuration(Date.now() - live.startedAt);
  } else if (!live.starting) {
    $('liveTimer').textContent = '未运行';
  }
}

function renderResult() {
  const card = $('resultCard');
  const player = $('player');

  if (!ui.hasResult || !ui.resultUrl) {
    card.classList.add('hidden');
    player.removeAttribute('src');
    return;
  }

  card.classList.remove('hidden');
  if (player.getAttribute('src') !== ui.resultUrl) {
    player.src = ui.resultUrl;
  }

  const meta = ui.meta || {};
  $('engineTag').textContent = engineName(meta.engine);
  $('resultMeta').textContent = [
    `${meta.durationSec ?? 0}s`,
    formatSize(meta.sizeBytes),
    `处理 ${((meta.processingMs || 0) / 1000).toFixed(1)}s`,
    meta.settings?.strength ? `强度 ${strengthName(meta.settings.strength)}` : ''
  ].filter(Boolean).join(' · ');

  if (meta.fallback) {
    $('resultMeta').textContent += '（本地服务未连接，已使用内置轻量降噪）';
  }
  $('reprocessBtn').disabled = ui.processing;
}

function renderDefaultHint() {
  if (Date.now() < ui.errorUntil) return;
  if (ui.starting) return;
  if (ui.recording || ui.processing) return;

  if (ui.hasResult) setHint('处理完成，可以试听或下载 WAV。', 'ok');
  else setHint('点击开始录音，停止后调用本地服务深度降噪', '');
}

function setHint(text, kind = '') {
  const hint = $('hint');
  hint.textContent = text || '';
  hint.classList.toggle('error', kind === 'error');
  hint.classList.toggle('ok', kind === 'ok');
  if (kind === 'error') ui.errorUntil = Date.now() + 7000;
}

function showError(message) {
  setHint(message || '发生未知错误', 'error');
}

function engineName(engine) {
  switch (engine) {
    case 'demucs': return 'Demucs 人声分离';
    case 'spectral':
    case 'noisereduce': return '本地服务 · 频谱降噪';
    case 'builtin-fallback': return '浏览器内置降噪';
    default: return '本地服务';
  }
}

function strengthName(strength) {
  return { light: '轻度', medium: '标准', strong: '强力' }[strength] || strength;
}

/* ------------------------------------------------------------------ */
/* 服务状态与结果操作                                                  */
/* ------------------------------------------------------------------ */

async function refreshService() {
  const res = await rpc({ type: 'CHECK_SERVICE' });
  const badge = $('serviceBadge');
  const text = $('serviceText');

  if (res && res.ok) {
    badge.className = 'badge badge-online';
    text.textContent = '本地服务在线';
    badge.title = `已连接 ${SERVICE_URL}，录音深度降噪可用。点击重新检测`;
  } else {
    badge.className = 'badge badge-offline';
    text.textContent = '本地服务未连接';
    badge.title = `未连接本地服务：${res?.error || '请启动 ClearVoiceService.exe'}。实时降噪不受影响，录音将使用内置轻量降噪。点击重新检测`;
  }
}

async function downloadResult() {
  const res = await rpc({ type: 'DOWNLOAD' });
  if (!res || !res.ok) {
    if (/cancel/i.test(res?.error || '')) return;
    showError(res?.error || '下载失败。');
  }
}

async function reprocess() {
  const res = await rpc({ type: 'REPROCESS', settings: collectSettings() });
  if (!res || !res.ok) showError(res?.error || '重新处理失败。');
  else setHint('正在使用新设置重新处理…');
}

async function clearResult() {
  const res = await rpc({ type: 'CLEAR' });
  if (!res || !res.ok) {
    showError(res?.error || '清除失败。');
    return;
  }
  ui.hasResult = false;
  ui.resultUrl = null;
  ui.meta = null;
  $('player').removeAttribute('src');
  $('resultCard').classList.add('hidden');
  updateMeter(0);
  setHint('已清除当前录音结果。');
  renderControls();
}

/* ------------------------------------------------------------------ */
/* 工具函数                                                            */
/* ------------------------------------------------------------------ */

function formatDuration(ms) {
  const total = Math.max(0, Math.floor(ms / 1000));
  const h = Math.floor(total / 3600);
  const m = Math.floor((total % 3600) / 60);
  const s = total % 60;
  const pad = (n) => String(n).padStart(2, '0');
  return h > 0 ? `${pad(h)}:${pad(m)}:${pad(s)}` : `${pad(m)}:${pad(s)}`;
}

function formatSize(bytes) {
  if (!bytes) return '—';
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(0)} KB`;
  return `${(bytes / (1024 * 1024)).toFixed(1)} MB`;
}

init();
