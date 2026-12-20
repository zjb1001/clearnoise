/**
 * 实时降噪 AudioWorklet。
 *
 * 首选 RNNoise（语音专用神经网络，音色自然、非语音段直接静音）；
 * RNNoise 初始化失败时回退到内置的 DD-Wiener STFT 降噪。
 *
 * - RNNoise 按 480 样本（10ms）处理，自身有约 960 样本（20ms）延迟。
 * - 干湿混合时把干声延迟 960 样本，保证与降噪输出相位对齐，避免梳状滤波。
 * - 强度映射为湿声比例：轻度 0.7 / 标准 0.9 / 强力 1.0；人声增强再 +0.1。
 */
import createRNNWasmModuleSync from '../lib/rnnoise/rnnoise-sync.js';
import { SpectralDenoiser } from '../lib/spectral-denoise.js';

const RN_FRAME = 480;
const QUEUE_SIZE = 4096;
const WET_BY_STRENGTH = { light: 0.6, medium: 0.8, strong: 1.0 };

class RTDenoiseProcessor extends AudioWorkletProcessor {
  constructor(options) {
    super();
    const opts = (options && options.processorOptions) || {};
    this.strength = opts.strength || 'medium';
    this.vocalFocus = opts.vocalFocus !== false;
    this.engine = opts.engine === 'dsp' ? 'dsp' : 'rnnoise';
    this.wet = this._computeWet();

    this.useRnnoise = false;
    this.fallback = null;

    try {
      if (this.engine !== 'rnnoise') throw new Error('选择低延迟 DSP 引擎');
      const mod = createRNNWasmModuleSync();
      if (!mod || !mod._rnnoise_create || !mod._rnnoise_process_frame || !mod.HEAPF32) {
        throw new Error('RNNoise 导出缺失');
      }
      this.mod = mod;
      this.states = [mod._rnnoise_create(), mod._rnnoise_create()];
      this.inPtr = mod._malloc(RN_FRAME * 4);
      this.outPtr = mod._malloc(RN_FRAME * 4);
      if (!this.states[0] || !this.states[1] || !this.inPtr || !this.outPtr) {
        throw new Error('RNNoise 内存分配失败');
      }
      // RNNoise 固定 48kHz；其他采样率使用内置 Wiener 兜底
      if (sampleRate !== 48000) throw new Error(`RNNoise 需要 48kHz，当前 ${sampleRate}Hz`);
      this.useRnnoise = true;
    } catch (err) {
      this.mod = null;
      this.fallback = new SpectralDenoiser({
        fftSize: 512,
        hopSize: 128,
        sampleRate,
        strength: this.strength,
        channels: 2,
        method: 'wiener'
      });
    }

    this.inBufs = [new Float32Array(RN_FRAME + 128), new Float32Array(RN_FRAME + 128)];
    this.inCounts = [0, 0];

    this.outRings = [new Float32Array(QUEUE_SIZE), new Float32Array(QUEUE_SIZE)];
    this.outRead = [0, 0];
    this.outCount = [0, 0];

    // 干声历史：hist[0]=上一帧, hist[1]=上上帧（与 RNNoise 的 20ms 延迟对齐）
    this.history = [
      [null, null],
      [null, null]
    ];

    this.primed = false; // 预缓冲一帧，避免 480/128 非整数倍造成周期性欠载
    this.fadeDone = 0;
    this.hopCount = 0;
    this.levelSum = 0;
    this.levelSamples = 0;

    this.port.onmessage = (event) => {
      const data = event.data || {};
      if (data.type === 'settings') {
        if (data.strength && data.strength !== this.strength) {
          this.strength = data.strength;
          if (this.fallback) this.fallback.setStrength(this.strength);
        }
        if (typeof data.vocalFocus === 'boolean') this.vocalFocus = data.vocalFocus;
        this.wet = this._computeWet();
      }
    };
  }

  _computeWet() {
    let wet = WET_BY_STRENGTH[this.strength] ?? 0.8;
    if (this.vocalFocus) wet = Math.min(1, wet + 0.15);
    return wet;
  }

  _pushOutput(channel, samples) {
    let write = (this.outRead[channel] + this.outCount[channel]) % QUEUE_SIZE;
    const ring = this.outRings[channel];
    for (let i = 0; i < samples.length; i++) {
      ring[write] = samples[i];
      write = (write + 1) % QUEUE_SIZE;
    }
    this.outCount[channel] = Math.min(QUEUE_SIZE, this.outCount[channel] + samples.length);
  }

  _drainOutput(channel, target, frames) {
    const ring = this.outRings[channel];
    let read = this.outRead[channel];
    const available = this.outCount[channel];
    const take = Math.min(frames, available);
    for (let i = 0; i < take; i++) {
      target[i] = ring[read];
      read = (read + 1) % QUEUE_SIZE;
    }
    for (let i = take; i < frames; i++) target[i] = 0;
    this.outRead[channel] = read;
    this.outCount[channel] = available - take;
  }

  _processRnnoiseFrame(channel, frame) {
    const mod = this.mod;
    const inIndex = this.inPtr >> 2;
    for (let i = 0; i < RN_FRAME; i++) {
      const sample = Math.max(-1, Math.min(1, frame[i]));
      mod.HEAPF32[inIndex + i] = sample * 32768;
    }

    mod._rnnoise_process_frame(this.states[channel], this.outPtr, this.inPtr);
    const outIndex = this.outPtr >> 2;
    const denoisedFrame = mod.HEAPF32.subarray(outIndex, outIndex + RN_FRAME);

    const history = this.history[channel];
    // RNNoise 输出相对输入延迟 960 样本 = 2 帧。
    const dryRef = history[1];
    const wet = dryRef ? this.wet : 1; // 前两帧还没有对齐的干声，直接全湿

    const mixed = new Float32Array(RN_FRAME);
    for (let i = 0; i < RN_FRAME; i++) {
      const denoised = denoisedFrame[i] / 32768;
      const dry = dryRef ? dryRef[i] : frame[i];
      mixed[i] = denoised * wet + dry * (1 - wet);
    }

    history[1] = history[0];
    history[0] = frame;

    this._pushOutput(channel, mixed);
  }

  _processFallback(inputs, outputs, frames) {
    // DD-Wiener 直接按 128 样本 hop 处理，无需额外缓冲
    this.fallback.process(inputs[0] || [], outputs[0], frames);
  }

  process(inputs, outputs) {
    const out = outputs[0];
    if (!out || out.length === 0) return true;
    const frames = out[0].length;
    const input = inputs[0];

    if (!input || input.length === 0) {
      for (const channel of out) channel.fill(0);
      return true;
    }

    if (!this.useRnnoise) {
      this._processFallback(inputs, outputs, frames);
      this._reportLevel(out[0]);
      return true;
    }

    const outChannels = out.length;
    const processChannels = input.length === 1 ? 1 : outChannels;
    for (let ch = 0; ch < processChannels; ch++) {
      const source = input[ch] || input[0];
      const buf = this.inBufs[ch];
      let count = this.inCounts[ch];

      for (let i = 0; i < frames; i++) buf[count + i] = source[i];
      count += frames;

      while (count >= RN_FRAME) {
        const frame = buf.slice(0, RN_FRAME);
        this._processRnnoiseFrame(ch, frame);
        buf.copyWithin(0, RN_FRAME, count);
        count -= RN_FRAME;
      }
      this.inCounts[ch] = count;
    }

    // 预缓冲：至少积累一个完整帧 + 一个渲染块的输出后再开始播放，
    // 否则 480 样本帧与 128 样本渲染块的非整数倍关系会导致周期性欠载。
    if (!this.primed) {
      let minAvailable = Infinity;
      for (let ch = 0; ch < processChannels; ch++) {
        minAvailable = Math.min(minAvailable, this.outCount[ch]);
      }
      if (minAvailable >= RN_FRAME + frames) {
        this.primed = true;
        this.fadeDone = 0; // 从预缓冲第一帧开始淡入
      }
    }

    for (let ch = 0; ch < processChannels; ch++) {
      if (this.primed) this._drainOutput(ch, out[ch], frames);
      else out[ch].fill(0);
    }

    // 单声道输入：两个 RNNoise 状态处理相同信号会造成浪费且可能略有差异，
    // 直接用左声道结果复制到右声道。
    if (input.length === 1 && outChannels > 1) {
      out[1].set(out[0].subarray(0, frames));
    }

    // 启动淡入，避免从静音直接跳到处理结果产生爆音
    if (this.fadeDone < RN_FRAME) {
      for (let ch = 0; ch < outChannels; ch++) {
        const channel = out[ch];
        for (let i = 0; i < frames; i++) {
          const pos = this.fadeDone + i;
          if (pos < RN_FRAME) channel[i] *= pos / RN_FRAME;
        }
      }
      this.fadeDone += frames;
    }

    this._reportLevel(out[0]);
    return true;
  }

  _reportLevel(channel) {
    let sum = 0;
    for (let i = 0; i < channel.length; i++) sum += channel[i] * channel[i];
    this.levelSum += sum;
    this.levelSamples += channel.length;
    this.hopCount++;
    if (this.hopCount % 8 === 0) {
      const rms = Math.sqrt(this.levelSum / Math.max(1, this.levelSamples));
      this.port.postMessage({ type: 'level', rms });
      this.levelSum = 0;
      this.levelSamples = 0;
    }
  }
}

registerProcessor('rt-denoise-processor', RTDenoiseProcessor);
