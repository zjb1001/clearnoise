/**
 * 生成试听对比样本。
 *   samples/test_noisy/{input,rnnoise,dsp}.wav
 *   samples/acceptance/{input,rnnoise,dsp,rnnoise_norm}.wav
 */
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import createRNNWasmModuleSync from '../extension/lib/rnnoise/rnnoise-sync.js';
import { SpectralDenoiser } from '../extension/lib/spectral-denoise.js';

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const ROOT = path.resolve(__dirname, '..');

function readWav(file) {
  const buf = fs.readFileSync(file);
  let offset = 12, fmt = null, data = null;
  while (offset + 8 <= buf.length) {
    const id = buf.toString('ascii', offset, offset + 4);
    const size = buf.readUInt32LE(offset + 4);
    const start = offset + 8;
    if (id === 'fmt ') fmt = { channels: buf.readUInt16LE(start + 2), rate: buf.readUInt32LE(start + 4) };
    if (id === 'data') data = buf.subarray(start, start + size);
    offset = start + size + (size % 2);
  }
  const raw = new Int16Array(data.buffer, data.byteOffset, data.length / 2);
  const mono = new Float32Array(raw.length / fmt.channels);
  for (let i = 0; i < mono.length; i++) {
    let s = 0;
    for (let c = 0; c < fmt.channels; c++) s += raw[i * fmt.channels + c];
    mono[i] = s / fmt.channels / 32768;
  }
  return { audio: mono, rate: fmt.rate };
}

function writeWav(file, audio, rate) {
  const buf = Buffer.alloc(44 + audio.length * 2);
  buf.write('RIFF', 0); buf.writeUInt32LE(36 + audio.length * 2, 4); buf.write('WAVE', 8);
  buf.write('fmt ', 12); buf.writeUInt32LE(16, 16); buf.writeUInt16LE(1, 20);
  buf.writeUInt16LE(1, 22); buf.writeUInt32LE(rate, 24);
  buf.writeUInt32LE(rate * 2, 28); buf.writeUInt16LE(2, 32); buf.writeUInt16LE(16, 34);
  buf.write('data', 36); buf.writeUInt32LE(audio.length * 2, 40);
  for (let i = 0; i < audio.length; i++) {
    buf.writeInt16LE(Math.max(-32768, Math.min(32767, Math.round(audio[i] * 32767))), 44 + i * 2);
  }
  fs.writeFileSync(file, buf);
}

function rnnoise(audio) {
  const mod = createRNNWasmModuleSync();
  const state = mod._rnnoise_create();
  const inPtr = mod._malloc(480 * 4);
  const outPtr = mod._malloc(480 * 4);
  const out = new Float32Array(audio.length);
  for (let pos = 0; pos + 480 <= audio.length; pos += 480) {
    for (let i = 0; i < 480; i++) {
      mod.HEAPF32[(inPtr >> 2) + i] = Math.max(-1, Math.min(1, audio[pos + i])) * 32768;
    }
    mod._rnnoise_process_frame(state, outPtr, inPtr);
    for (let i = 0; i < 480; i++) out[pos + i] = mod.HEAPF32[(outPtr >> 2) + i] / 32768;
  }
  mod._rnnoise_destroy(state);
  mod._free(inPtr);
  mod._free(outPtr);
  return out;
}

function highpass80(audio, rate) {
  const w0 = 2 * Math.PI * 80 / rate;
  const cosw = Math.cos(w0), sinw = Math.sin(w0);
  const alpha = sinw / (2 * 0.7);
  const b0 = (1 + cosw) / 2, b1 = -(1 + cosw), b2 = (1 + cosw) / 2;
  const a0 = 1 + alpha, a1 = -2 * cosw, a2 = 1 - alpha;
  const out = new Float32Array(audio.length);
  let x1 = 0, x2 = 0, y1 = 0, y2 = 0;
  for (let i = 0; i < audio.length; i++) {
    const x = audio[i];
    const y = (b0 * x + b1 * x1 + b2 * x2 - a1 * y1 - a2 * y2) / a0;
    x2 = x1; x1 = x; y2 = y1; y1 = y;
    out[i] = y;
  }
  return out;
}

function dsp(audio, rate) {
  const d = new SpectralDenoiser({
    fftSize: 512, hopSize: 128, sampleRate: rate,
    strength: 'medium', channels: 1, method: 'wiener'
  });
  const out = new Float32Array(audio.length);
  const inB = [new Float32Array(128)], outB = [new Float32Array(128)];
  for (let pos = 0; pos < audio.length; pos += 128) {
    const n = Math.min(128, audio.length - pos);
    inB[0].fill(0); inB[0].set(audio.subarray(pos, pos + n));
    outB[0].fill(0);
    d.process(inB, outB, 128);
    out.set(outB[0].subarray(0, n), pos);
  }
  return highpass80(out, rate);
}

function peakNorm(audio, peak = 0.89) {
  let max = 0;
  for (const v of audio) max = Math.max(max, Math.abs(v));
  if (max < 1e-6) return audio;
  const g = peak / max;
  return audio.map((v) => v * g);
}

function processSet(name, srcPath, outDir) {
  // acceptance 源音频来自第三方视频，不随仓库发布；缺失时跳过
  if (!fs.existsSync(srcPath)) {
    console.log(`${name}: 跳过（缺少 ${path.relative(ROOT, srcPath)}）`);
    return;
  }
  const { audio, rate } = readWav(srcPath);
  fs.mkdirSync(outDir, { recursive: true });
  const rn = rnnoise(audio);
  const ds = dsp(audio, rate);
  writeWav(path.join(outDir, 'input.wav'), audio, rate);
  writeWav(path.join(outDir, 'rnnoise.wav'), rn, rate);
  writeWav(path.join(outDir, 'dsp.wav'), ds, rate);
  if (name === 'acceptance') {
    writeWav(path.join(outDir, 'rnnoise_norm.wav'), peakNorm(rn), rate);
  }
  console.log(`${name}: ${(audio.length / rate).toFixed(1)}s @ ${rate}Hz -> ${outDir}`);
}

const samples = path.join(ROOT, 'samples');
processSet('test_noisy', path.join(ROOT, 'test', 'test_noisy.wav'), path.join(samples, 'test_noisy'));
processSet('acceptance', path.join(ROOT, 'test', 'youtube', 'acceptance_mono.wav'), path.join(samples, 'acceptance'));
console.log('done');
