/**
 * 轻量 WAV 编解码工具（16-bit PCM 单声道）。
 * 仅在扩展内部使用，避免引入第三方依赖。
 */

/** 把 Float32 [-1,1] 样本编码为 16-bit PCM WAV Blob。 */
export function encodeWav(float32, sampleRate) {
  const samples = float32.length;
  const buffer = new ArrayBuffer(44 + samples * 2);
  const view = new DataView(buffer);

  const writeString = (offset, str) => {
    for (let i = 0; i < str.length; i++) view.setUint8(offset + i, str.charCodeAt(i));
  };

  writeString(0, 'RIFF');
  view.setUint32(4, 36 + samples * 2, true);
  writeString(8, 'WAVE');
  writeString(12, 'fmt ');
  view.setUint32(16, 16, true);
  view.setUint16(20, 1, true); // PCM
  view.setUint16(22, 1, true); // mono
  view.setUint32(24, sampleRate, true);
  view.setUint32(28, sampleRate * 2, true);
  view.setUint16(32, 2, true);
  view.setUint16(34, 16, true);
  writeString(36, 'data');
  view.setUint32(40, samples * 2, true);

  let offset = 44;
  for (let i = 0; i < samples; i++) {
    let s = float32[i];
    if (!Number.isFinite(s)) s = 0;
    s = Math.max(-1, Math.min(1, s));
    view.setInt16(offset, s < 0 ? s * 0x8000 : s * 0x7fff, true);
    offset += 2;
  }
  return new Blob([buffer], { type: 'audio/wav' });
}

/** 把多个 Float32Array 块拼接成一个数组。 */
export function concatFloat32(chunks, totalLength) {
  const out = new Float32Array(totalLength);
  let offset = 0;
  for (const chunk of chunks) {
    out.set(chunk, offset);
    offset += chunk.length;
  }
  return out;
}

/** 峰值归一化到 targetPeak（默认约 -1 dBFS）。 */
export function normalizePeak(float32, targetPeak = 0.89) {
  let peak = 0;
  for (let i = 0; i < float32.length; i++) {
    const v = Math.abs(float32[i]);
    if (v > peak) peak = v;
  }
  if (peak < 1e-6) return float32;
  const gain = targetPeak / peak;
  for (let i = 0; i < float32.length; i++) float32[i] *= gain;
  return float32;
}
