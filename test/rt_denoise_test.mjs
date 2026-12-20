/**
 * 实时降噪 DSP 离线验证（Node）。
 * 读取 test_noisy.wav，按 128 样本块流式处理，统计噪声抑制与人声保真。
 *
 * 运行：node test/rt_denoise_test.mjs
 */
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { SpectralDenoiser } from '../extension/lib/spectral-denoise.js';

const __dirname = path.dirname(fileURLToPath(import.meta.url));

function readWav(file) {
  const buf = fs.readFileSync(file);
  if (buf.toString('ascii', 0, 4) !== 'RIFF' || buf.toString('ascii', 8, 12) !== 'WAVE') {
    throw new Error('不是 WAV 文件');
  }
  let offset = 12;
  let fmt = null;
  let data = null;
  while (offset + 8 <= buf.length) {
    const id = buf.toString('ascii', offset, offset + 4);
    const size = buf.readUInt32LE(offset + 4);
    const start = offset + 8;
    if (id === 'fmt ') {
      fmt = {
        format: buf.readUInt16LE(start),
        channels: buf.readUInt16LE(start + 2),
        sampleRate: buf.readUInt32LE(start + 4),
        bits: buf.readUInt16LE(start + 14)
      };
    } else if (id === 'data') {
      data = buf.subarray(start, start + size);
    }
    offset = start + size + (size % 2);
  }
  if (!fmt || !data) throw new Error('WAV 缺少 fmt/data 块');
  if (fmt.format !== 1 || fmt.bits !== 16) throw new Error('测试仅支持 16-bit PCM');
  const samples = data.length / 2;
  const channels = fmt.channels;
  const raw = new Int16Array(data.buffer, data.byteOffset, samples);
  const mono = new Float32Array(samples / channels);
  for (let i = 0; i < mono.length; i++) {
    let sum = 0;
    for (let c = 0; c < channels; c++) sum += raw[i * channels + c];
    mono[i] = sum / channels / 32768;
  }
  return { audio: mono, sampleRate: fmt.sampleRate };
}

function rmsDb(segment) {
  let sum = 0;
  for (let i = 0; i < segment.length; i++) sum += segment[i] * segment[i];
  const rms = Math.sqrt(sum / Math.max(1, segment.length));
  return 20 * Math.log10(Math.max(rms, 1e-9));
}

function processStream(audio, sampleRate, strength, stereo = false) {
  const HOP = 128;
  const denoiser = new SpectralDenoiser({
    fftSize: 512,
    hopSize: HOP,
    sampleRate,
    strength,
    channels: stereo ? 2 : 1
  });

  const left = new Float32Array(audio.length);
  const right = stereo ? new Float32Array(audio.length) : null;
  const inBlock = [new Float32Array(HOP), new Float32Array(HOP)];
  const outBlock = [new Float32Array(HOP), new Float32Array(HOP)];

  const t0 = process.hrtime.bigint();
  for (let pos = 0; pos < audio.length; pos += HOP) {
    const n = Math.min(HOP, audio.length - pos);
    for (let c = 0; c < 2; c++) inBlock[c].fill(0);
    // 简单立体声扩展：左右相同
    inBlock[0].set(audio.subarray(pos, pos + n));
    if (stereo) inBlock[1].set(audio.subarray(pos, pos + n));

    for (let c = 0; c < 2; c++) outBlock[c].fill(0);
    denoiser.process(inBlock, outBlock, HOP);

    left.set(outBlock[0].subarray(0, n), pos);
    if (stereo) right.set(outBlock[1].subarray(0, n), pos);
  }
  const elapsedMs = Number(process.hrtime.bigint() - t0) / 1e6;
  return { left, right, elapsedMs };
}

function main() {
  const wavPath = path.join(__dirname, 'test_noisy.wav');
  if (!fs.existsSync(wavPath)) {
    console.error('缺少 test_noisy.wav，请先运行 make_test_audio.py');
    return 1;
  }
  const { audio, sampleRate } = readWav(wavPath);
  const sr = sampleRate;
  const noiseSlice = [Math.floor(0.2 * sr), Math.floor(0.8 * sr)];
  const speechSlice = [Math.floor(1.3 * sr), audio.length - Math.floor(1.3 * sr)];
  const inNoise = rmsDb(audio.subarray(...noiseSlice));
  const inSpeech = rmsDb(audio.subarray(...speechSlice));
  console.log(
    `输入 ${(audio.length / sr).toFixed(2)}s @ ${sr}Hz | 噪声底 ${inNoise.toFixed(1)} dBFS | 人声 ${inSpeech.toFixed(1)} dBFS`
  );

  let ok = true;
  for (const strength of ['light', 'medium', 'strong']) {
    const { left, right, elapsedMs } = processStream(audio, sr, strength, true);
    let nan = false;
    let peak = 0;
    for (let i = 0; i < left.length; i++) {
      if (!Number.isFinite(left[i]) || !Number.isFinite(right[i])) nan = true;
      peak = Math.max(peak, Math.abs(left[i]), Math.abs(right[i]));
    }
    let stereoDiff = 0;
    for (let i = 0; i < left.length; i++) stereoDiff = Math.max(stereoDiff, Math.abs(left[i] - right[i]));

    const outNoise = rmsDb(left.subarray(...noiseSlice));
    const outSpeech = rmsDb(left.subarray(...speechSlice));
    const drop = inNoise - outNoise;
    const change = outSpeech - inSpeech;
    const speed = audio.length / sr / (elapsedMs / 1000);

    console.log(`\n[${strength}] 处理 ${elapsedMs.toFixed(0)}ms，实时倍率 ${speed.toFixed(0)}x`);
    console.log(`  噪声底: ${inNoise.toFixed(1)} -> ${outNoise.toFixed(1)} dBFS（下降 ${drop.toFixed(1)} dB）`);
    console.log(`  人声段: ${inSpeech.toFixed(1)} -> ${outSpeech.toFixed(1)} dBFS（变化 ${change.toFixed(1)} dB）`);
    console.log(`  峰值 ${peak.toFixed(3)} | 立体声最大差 ${stereoDiff.toExponential(2)} | NaN=${nan}`);

    if (nan || peak > 1.2) {
      console.log('  [FAIL] 输出异常');
      ok = false;
    } else if (drop < 5) {
      console.log('  [FAIL] 降噪不足（要求 >= 5 dB）');
      ok = false;
    } else if (Math.abs(change) > 12) {
      console.log('  [FAIL] 人声电平变化过大');
      ok = false;
    } else if (speed < 5) {
      console.log('  [FAIL] 实时性能不足（要求 >= 5x 实时）');
      ok = false;
    } else {
      console.log('  [OK] 通过');
    }
  }

  console.log('\n结果:', ok ? '全部通过' : '存在失败项');
  return ok ? 0 : 1;
}

process.exitCode = main();
