/**
 * 诊断脚本：定位“处理后白噪声更明显”的原因。
 *
 * 对比：
 *   input                         原始含噪样本
 *   denoise                       仅实时降噪
 *   denoise+eq                    实时降噪 + 低通/2.8k 提升
 *   denoise+eq+comp               完整实时链路（含压缩）
 *   eq+comp                       不降噪，仅 EQ + 压缩（对照组）
 *
 * 指标：噪声段 RMS、谱平坦度、帧间谱通量、增益波动、各倍频程变化、段信噪比。
 */
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { SpectralDenoiser } from '../extension/lib/spectral-denoise.js';

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const SR = 48000;
const HOP = 128;

function readWav(file) {
  const buf = fs.readFileSync(file);
  let offset = 12;
  let fmt = null;
  let data = null;
  while (offset + 8 <= buf.length) {
    const id = buf.toString('ascii', offset, offset + 4);
    const size = buf.readUInt32LE(offset + 4);
    const start = offset + 8;
    if (id === 'fmt ') {
      fmt = {
        channels: buf.readUInt16LE(start + 2),
        sampleRate: buf.readUInt32LE(start + 4),
        bits: buf.readUInt16LE(start + 14)
      };
    } else if (id === 'data') {
      data = buf.subarray(start, start + size);
    }
    offset = start + size + (size % 2);
  }
  const channels = fmt.channels;
  const raw = new Int16Array(data.buffer, data.byteOffset, data.length / 2);
  const mono = new Float32Array(raw.length / channels);
  for (let i = 0; i < mono.length; i++) {
    let s = 0;
    for (let c = 0; c < channels; c++) s += raw[i * channels + c];
    mono[i] = s / channels / 32768;
  }
  return { audio: mono, sampleRate: fmt.sampleRate };
}

function rmsDb(x, from, to) {
  let sum = 0;
  for (let i = from; i < to; i++) sum += x[i] * x[i];
  const rms = Math.sqrt(sum / Math.max(1, to - from));
  return 20 * Math.log10(Math.max(rms, 1e-9));
}

/* ---------------- FFT (512) for metrics ---------------- */
function makeFFT(n) {
  const bits = Math.round(Math.log2(n));
  const rev = new Uint16Array(n);
  for (let i = 0; i < n; i++) {
    let x = i, r = 0;
    for (let b = 0; b < bits; b++) { r = (r << 1) | (x & 1); x >>= 1; }
    rev[i] = r;
  }
  const cos = new Float32Array(n / 2), sin = new Float32Array(n / 2);
  for (let k = 0; k < n / 2; k++) {
    cos[k] = Math.cos(2 * Math.PI * k / n);
    sin[k] = Math.sin(2 * Math.PI * k / n);
  }
  return function fft(re, im) {
    for (let i = 0; i < n; i++) {
      const j = rev[i];
      if (j > i) { let t = re[i]; re[i] = re[j]; re[j] = t; t = im[i]; im[i] = im[j]; im[j] = t; }
    }
    for (let size = 2; size <= n; size <<= 1) {
      const half = size >> 1, step = n / size;
      for (let i = 0; i < n; i += size) {
        for (let j = 0; j < half; j++) {
          const tw = j * step;
          const wr = cos[tw], wi = -sin[tw];
          const a = i + j, b = a + half;
          const br = re[b], bi = im[b];
          const tr = wr * br - wi * bi, ti = wr * bi + wi * br;
          re[b] = re[a] - tr; im[b] = im[a] - ti;
          re[a] += tr; im[a] += ti;
        }
      }
    }
  };
}
const NFFT = 512;
const fft = makeFFT(NFFT);
const win = new Float32Array(NFFT);
for (let n = 0; n < NFFT; n++) win[n] = 0.5 - 0.5 * Math.cos(2 * Math.PI * n / NFFT);

/* ---------------- noise metrics ---------------- */
function frameSpectra(audio, from, to, hop = 256) {
  const frames = [];
  for (let pos = from; pos + NFFT <= to; pos += hop) {
    const re = new Float32Array(NFFT), im = new Float32Array(NFFT);
    for (let n = 0; n < NFFT; n++) re[n] = audio[pos + n] * win[n];
    fft(re, im);
    const mag = new Float32Array(NFFT / 2 + 1);
    for (let b = 0; b <= NFFT / 2; b++) mag[b] = Math.hypot(re[b], im[b]);
    frames.push(mag);
  }
  return frames;
}

function spectralStats(audio, from, to) {
  const frames = frameSpectra(audio, from, to);
  const binsFrom = 4, binsTo = 180;
  let flat = 0, flux = 0, framesCount = 0;
  let prev = null;
  for (const mag of frames) {
    let logSum = 0, sum = 0;
    for (let b = binsFrom; b < binsTo; b++) {
      const p = mag[b] * mag[b] + 1e-12;
      logSum += Math.log(p);
      sum += p;
    }
    const count = binsTo - binsFrom;
    const geo = Math.exp(logSum / count);
    const arith = sum / count;
    flat += geo / arith;
    if (prev) {
      let d = 0, m = 0;
      for (let b = binsFrom; b < binsTo; b++) {
        d += (mag[b] - prev[b]) ** 2;
        m += mag[b];
      }
      flux += Math.sqrt(d / count) / (m / count + 1e-9);
    }
    prev = mag;
    framesCount++;
  }
  return { flatness: flat / framesCount, flux: flux / Math.max(1, framesCount - 1) };
}

function bandLevels(audio, from, to) {
  const frames = frameSpectra(audio, from, to, 256);
  const bands = [
    [60, 125], [125, 250], [250, 500], [500, 1000],
    [1000, 2000], [2000, 4000], [4000, 8000], [8000, 16000]
  ];
  const sums = new Float64Array(bands.length);
  for (const mag of frames) {
    for (let bi = 0; bi < bands.length; bi++) {
      const lo = Math.max(1, Math.round(bands[bi][0] / (SR / NFFT)));
      const hi = Math.min(NFFT / 2, Math.round(bands[bi][1] / (SR / NFFT)));
      for (let b = lo; b <= hi; b++) sums[bi] += mag[b] * mag[b];
    }
  }
  const total = frames.length || 1;
  return Array.from(sums).map((s) => 10 * Math.log10(Math.max(s / total, 1e-12)));
}

/* ---------------- 与干净人声对比 ---------------- */
const LATENCY = NFFT - HOP; // 实时降噪算法延迟

function shiftLeft(y, n) {
  const out = new Float32Array(y.length);
  if (n < y.length) out.set(y.subarray(n));
  return out;
}

function cleanMetrics(proc, clean, sr) {
  const from = Math.floor(1.2 * sr);
  const to = Math.min(proc.length, clean.length) - Math.floor(1.2 * sr);
  const aligned = shiftLeft(proc, LATENCY);
  const procFrames = frameSpectra(aligned, from, to, 256);
  const cleanFrames = frameSpectra(clean, from, to, 256);

  let lsd2 = 0, lsdCount = 0;
  let segSum = 0, segFrames = 0;
  const envP = [], envC = [];
  for (let k = 0; k < cleanFrames.length; k++) {
    const pos = from + k * 256;
    let e = 0;
    for (let i = 0; i < NFFT; i++) e += clean[pos + i] * clean[pos + i];
    const rms = Math.sqrt(e / NFFT);
    if (rms < 0.01) continue;

    envC.push(rms);
    let pe = 0;
    for (let i = 0; i < NFFT; i++) pe += aligned[pos + i] * aligned[pos + i];
    envP.push(Math.sqrt(pe / NFFT));

    const pm = procFrames[k], cm = cleanFrames[k];
    for (let b = 4; b <= 170; b++) {
      const d = 20 * Math.log10((pm[b] + 1e-6) / (cm[b] + 1e-6));
      lsd2 += d * d;
      lsdCount++;
    }

    let sig = 0, err = 0;
    for (let i = 0; i < NFFT; i++) {
      const c = clean[pos + i];
      const d = aligned[pos + i] - c;
      sig += c * c;
      err += d * d;
    }
    const snr = 10 * Math.log10((sig + 1e-12) / (err + 1e-12));
    segSum += Math.max(-10, Math.min(35, snr));
    segFrames++;
  }

  // 包络相关
  let corr = 0;
  if (envP.length > 2) {
    const mp = envP.reduce((a, b) => a + b, 0) / envP.length;
    const mc = envC.reduce((a, b) => a + b, 0) / envC.length;
    let num = 0, dp = 0, dc = 0;
    for (let i = 0; i < envP.length; i++) {
      num += (envP[i] - mp) * (envC[i] - mc);
      dp += (envP[i] - mp) ** 2;
      dc += (envC[i] - mc) ** 2;
    }
    corr = num / Math.sqrt(dp * dc + 1e-12);
  }

  return {
    lsd: Math.sqrt(lsd2 / Math.max(1, lsdCount)),
    segSnr: segSum / Math.max(1, segFrames),
    corr
  };
}

/* ---------------- live chain building blocks ---------------- */
function biquad(type, freq, Q, gainDb = 0) {
  const w0 = 2 * Math.PI * freq / SR;
  const cosw = Math.cos(w0);
  const sinw = Math.sin(w0);
  const alpha = sinw / (2 * Q);
  let b0, b1, b2, a0, a1, a2;
  if (type === 'highpass') {
    b0 = (1 + cosw) / 2; b1 = -(1 + cosw); b2 = (1 + cosw) / 2;
    a0 = 1 + alpha; a1 = -2 * cosw; a2 = 1 - alpha;
  } else if (type === 'lowpass') {
    b0 = (1 - cosw) / 2; b1 = 1 - cosw; b2 = (1 - cosw) / 2;
    a0 = 1 + alpha; a1 = -2 * cosw; a2 = 1 - alpha;
  } else {
    const A = 10 ** (gainDb / 40);
    b0 = 1 + alpha * A; b1 = -2 * cosw; b2 = 1 - alpha * A;
    a0 = 1 + alpha / A; a1 = -2 * cosw; a2 = 1 - alpha / A;
  }
  return {
    b0: b0 / a0, b1: b1 / a0, b2: b2 / a0,
    a1: a1 / a0, a2: a2 / a0,
    x1: 0, x2: 0, y1: 0, y2: 0,
    process(x) {
      const y = this.b0 * x + this.b1 * this.x1 + this.b2 * this.x2
        - this.a1 * this.y1 - this.a2 * this.y2;
      this.x2 = this.x1; this.x1 = x;
      this.y2 = this.y1; this.y1 = y;
      return y;
    }
  };
}

function compressor(audio, { thresholdDb = -14, ratio = 4, attack = 0.003, release = 0.25 } = {}) {
  const out = new Float32Array(audio.length);
  const th = 10 ** (thresholdDb / 20);
  const attackCoef = 1 - Math.exp(-1 / (SR * attack));
  const releaseCoef = 1 - Math.exp(-1 / (SR * release));
  let env = 0;
  let gain = 1;
  for (let i = 0; i < audio.length; i++) {
    const abs = Math.abs(audio[i]);
    const coef = abs > env ? attackCoef : releaseCoef;
    env += (abs - env) * coef;
    let target = 1;
    if (env > th) target = (th / env) ** (1 - 1 / ratio);
    const gcoef = target < gain ? attackCoef : releaseCoef;
    gain += (target - gain) * gcoef;
    out[i] = audio[i] * gain;
  }
  return out;
}

function applyEq(audio) {
  const hp = biquad('highpass', 80, 0.7);
  const lp = biquad('lowpass', 11000, 0.7);
  const peak = biquad('peaking', 2800, 1.0, 2.5);
  const out = new Float32Array(audio.length);
  for (let i = 0; i < audio.length; i++) out[i] = peak.process(lp.process(hp.process(audio[i])));
  return out;
}

// 修正后的实时链路：9k 低通 + 2.5k/1dB + 固定 +2dB 补偿
function applyEqNew(audio, lowpassFreq = 9000) {
  const hp = biquad('highpass', 80, 0.7);
  const lp = biquad('lowpass', lowpassFreq, 0.7);
  const peak = biquad('peaking', 2500, 1.0, 1.0);
  const out = new Float32Array(audio.length);
  for (let i = 0; i < audio.length; i++) out[i] = peak.process(lp.process(hp.process(audio[i])));
  return out;
}

function makeup(audio, gain = 1.25) {
  const out = new Float32Array(audio.length);
  for (let i = 0; i < audio.length; i++) out[i] = audio[i] * gain;
  return out;
}

function limiter(audio) {
  return compressor(audio, { thresholdDb: -1, ratio: 20, attack: 0.001, release: 0.1 });
}

/* ---------------- denoise with gain tracking ---------------- */
function denoise(audio, strength = 'medium', trackGains = false, method = 'wiener') {
  const d = new SpectralDenoiser({ fftSize: 512, hopSize: HOP, sampleRate: SR, strength, channels: 1, method });
  const out = new Float32Array(audio.length);
  const inBlock = [new Float32Array(HOP)];
  const outBlock = [new Float32Array(HOP)];
  const gainFrames = [];
  for (let pos = 0; pos < audio.length; pos += HOP) {
    const n = Math.min(HOP, audio.length - pos);
    inBlock[0].fill(0);
    inBlock[0].set(audio.subarray(pos, pos + n));
    outBlock[0].fill(0);
    d.process(inBlock, outBlock, HOP);
    out.set(outBlock[0].subarray(0, n), pos);
    if (trackGains) {
      // 记录中频段增益（约 200Hz–6kHz）
      gainFrames.push(Array.from(d.gains.slice(8, 96)));
    }
  }
  let modulation = 0;
  if (trackGains) {
    for (let t = 1; t < gainFrames.length; t++) {
      let s = 0;
      for (let b = 0; b < gainFrames[t].length; b++) {
        s += Math.abs(gainFrames[t][b] - gainFrames[t - 1][b]);
      }
      modulation += s / gainFrames[t].length;
    }
    modulation /= Math.max(1, gainFrames.length - 1);
  }
  return { audio: out, modulation };
}

let cleanRef = null;

function analyze(name, audio, noiseSlice, speechSlice, inputBands, inputStats) {
  const noiseRms = rmsDb(audio, noiseSlice[0], noiseSlice[1]);
  const speechRms = rmsDb(audio, speechSlice[0], speechSlice[1]);
  const stats = spectralStats(audio, noiseSlice[0], noiseSlice[1]);
  const bands = bandLevels(audio, noiseSlice[0], noiseSlice[1]);
  const bandDelta = bands.map((v, i) => v - inputBands[i]);
  console.log(`\n── ${name}`);
  console.log(`   噪声 RMS: ${noiseRms.toFixed(1)} dBFS | 人声 RMS: ${speechRms.toFixed(1)} dBFS | 段 SNR: ${(speechRms - noiseRms).toFixed(1)} dB`);
  console.log(`   噪声谱平坦度: ${stats.flatness.toFixed(3)} (输入 ${inputStats.flatness.toFixed(3)}) | 帧间谱通量: ${stats.flux.toFixed(3)} (输入 ${inputStats.flux.toFixed(3)})`);
  console.log(`   倍频程变化(dB): ${bandDelta.map((d, i) => `${['63-125','125-250','250-500','500-1k','1-2k','2-4k','4-8k','8-16k'][i]}:${d >= 0 ? '+' : ''}${d.toFixed(1)}`).join(' ')}`);
  if (cleanRef) {
    const m = cleanMetrics(audio, cleanRef, SR);
    console.log(`   相对干净人声: LSD ${m.lsd.toFixed(2)} dB | 分段SNR ${m.segSnr.toFixed(1)} dB | 包络相关 ${m.corr.toFixed(3)}`);
  }
}

function main() {
  const wavPath = path.join(__dirname, 'test_noisy.wav');
  if (!fs.existsSync(wavPath)) {
    console.error('缺少 test_noisy.wav，请先运行 make_test_audio.py');
    return 1;
  }
  const { audio, sampleRate } = readWav(wavPath);
  const cleanPath = path.join(__dirname, 'clean.wav');
  if (fs.existsSync(cleanPath)) cleanRef = readWav(cleanPath).audio;
  const noiseSlice = [Math.floor(0.2 * sampleRate), Math.floor(0.8 * sampleRate)];
  const speechSlice = [Math.floor(1.3 * sampleRate), audio.length - Math.floor(1.3 * sampleRate)];
  const inputBands = bandLevels(audio, noiseSlice[0], noiseSlice[1]);
  const inputStats = spectralStats(audio, noiseSlice[0], noiseSlice[1]);

  analyze('input', audio, noiseSlice, speechSlice, inputBands, inputStats);

  const specMedium = denoise(audio, 'medium', true, 'spectral');
  analyze('SPECTRAL denoise(medium)', specMedium.audio, noiseSlice, speechSlice, inputBands, inputStats);
  console.log(`   增益帧间波动: ${specMedium.modulation.toFixed(4)}`);

  const specStrong = denoise(audio, 'strong', true, 'spectral');
  analyze('SPECTRAL denoise(strong)', specStrong.audio, noiseSlice, speechSlice, inputBands, inputStats);
  console.log(`   增益帧间波动: ${specStrong.modulation.toFixed(4)}`);

  for (const strength of ['light', 'medium', 'strong']) {
    const w = denoise(audio, strength, true, 'wiener');
    analyze(`WIENER denoise(${strength})`, w.audio, noiseSlice, speechSlice, inputBands, inputStats);
    console.log(`   增益帧间波动: ${w.modulation.toFixed(4)}`);
  }

  const wienerMedium = denoise(audio, 'medium', false, 'wiener').audio;

  const oldChain = compressor(applyEq(specMedium.audio));
  analyze('OLD 谱减 + 11k/2.8k/压缩', oldChain, noiseSlice, speechSlice, inputBands, inputStats);

  const newEq = applyEqNew(wienerMedium, 12000);
  analyze('NEW Wiener medium + 12k/2.5k EQ', newEq, noiseSlice, speechSlice, inputBands, inputStats);

  const newChain = limiter(makeup(newEq));
  analyze('NEW 完整实时链路 12k (含 +2dB 补偿/限幅)', newChain, noiseSlice, speechSlice, inputBands, inputStats);

  const wienerLight = denoise(audio, 'light', false, 'wiener').audio;
  const wienerStrong = denoise(audio, 'strong', false, 'wiener').audio;
  const newLight = limiter(makeup(applyEqNew(wienerLight, 12000)));
  const newStrong = limiter(makeup(applyEqNew(wienerStrong, 12000)));
  analyze('NEW 完整链路 light', newLight, noiseSlice, speechSlice, inputBands, inputStats);
  analyze('NEW 完整链路 strong', newStrong, noiseSlice, speechSlice, inputBands, inputStats);

  // 导出可试听文件
  function writeWav(file, y) {
    const buf = Buffer.alloc(44 + y.length * 2);
    buf.write('RIFF', 0); buf.writeUInt32LE(36 + y.length * 2, 4); buf.write('WAVE', 8);
    buf.write('fmt ', 12); buf.writeUInt32LE(16, 16); buf.writeUInt16LE(1, 20);
    buf.writeUInt16LE(1, 22); buf.writeUInt32LE(sampleRate, 24);
    buf.writeUInt32LE(sampleRate * 2, 28); buf.writeUInt16LE(2, 32); buf.writeUInt16LE(16, 34);
    buf.write('data', 36); buf.writeUInt32LE(y.length * 2, 40);
    for (let i = 0; i < y.length; i++) {
      buf.writeInt16LE(Math.max(-32768, Math.min(32767, Math.round(y[i] * 32767))), 44 + i * 2);
    }
    fs.writeFileSync(file, buf);
  }
  fs.mkdirSync(path.join(__dirname, 'ab'), { recursive: true });
  writeWav(path.join(__dirname, 'ab', 'input.wav'), audio);
  writeWav(path.join(__dirname, 'ab', 'OLD_spectral_live_chain.wav'), oldChain);
  writeWav(path.join(__dirname, 'ab', 'NEW_live_light.wav'), newLight);
  writeWav(path.join(__dirname, 'ab', 'NEW_live_medium.wav'), newChain);
  writeWav(path.join(__dirname, 'ab', 'NEW_live_strong.wav'), newStrong);
  console.log('\nA/B 试听文件已写入 test/ab/');
  return 0;
}

process.exitCode = main();
