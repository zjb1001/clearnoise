/**
 * 流式 STFT 降噪器（实时版，面向视频/会议人声）。
 *
 * 默认使用 decision-directed Wiener 增益：
 * - 512 点 FFT / 128 点 hop / Hann 窗，算法延迟 384 样本（48kHz 约 8ms）
 * - 功率谱先做时间平滑，再估计噪声底；噪声底快速下降、缓慢上升，语音段基本冻结
 * - 先验 SNR 由上一帧增益/后验 SNR 平滑递推（decision-directed），
 *   增益曲线连续，显著减少传统谱减产生的“音乐噪声”
 * - 噪声段增益落在下限，残余噪声只是被整体压低，谱形态基本不变，不会变尖/变调
 * - 支持单声道 / 立体声；立体声用中置声道估计增益，保持声像稳定
 *
 * 仍保留传统谱减路径（method='spectral'），用于 A/B 与回归对比。
 * 该文件不依赖 Web API，可在 Node 中直接做离线验证。
 */

// 传统谱减：抑制强，但容易产生音乐噪声（保留用于 A/B）
const STRENGTH_CONFIG = {
  light: { alpha: 1.3, floor: 0.22, temporal: 0.55 },
  medium: { alpha: 1.8, floor: 0.12, temporal: 0.62 },
  strong: { alpha: 2.5, floor: 0.06, temporal: 0.7 }
};

// decision-directed Wiener：语音场景更自然，音乐噪声明显更少
const WIENER_CONFIG = {
  light: { dd: 0.95, floor: 0.15, over: 1.2, freq: 0.60, temporal: 0.45 },
  medium: { dd: 0.97, floor: 0.08, over: 1.6, freq: 0.70, temporal: 0.55 },
  strong: { dd: 0.98, floor: 0.05, over: 2.0, freq: 0.80, temporal: 0.65 }
};

const STARTUP_FRAMES = 20; // 前约 50ms 直通，同时学习初始噪声底

export class SpectralDenoiser {
  constructor({
    fftSize = 512,
    hopSize = 128,
    sampleRate = 48000,
    strength = 'medium',
    channels = 2,
    method = 'wiener'
  } = {}) {
    if ((fftSize & (fftSize - 1)) !== 0) throw new Error('fftSize 必须是 2 的幂');
    if (fftSize % hopSize !== 0) throw new Error('fftSize 必须能被 hopSize 整除');

    this.N = fftSize;
    this.H = hopSize;
    this.sr = sampleRate;
    this.bins = fftSize / 2 + 1;
    this.channels = Math.max(1, Math.min(2, channels));
    this.method = method === 'spectral' ? 'spectral' : 'wiener';
    this.startupFrames = STARTUP_FRAMES;
    this.frameCount = 0;

    this._initWindow();
    this._initFFT();

    this.inBufs = [];
    this.olaBufs = [];
    this.specRe = [];
    this.specIm = [];
    for (let c = 0; c < this.channels; c++) {
      this.inBufs.push(new Float32Array(this.N));
      this.olaBufs.push(new Float32Array(this.N));
      this.specRe.push(new Float32Array(this.N));
      this.specIm.push(new Float32Array(this.N));
    }

    this.mag = new Float32Array(this.bins);
    this.noise = new Float32Array(this.bins);
    this.rawGain = new Float32Array(this.bins);
    this.smoothGain = new Float32Array(this.bins);
    this.prevGain = new Float32Array(this.bins).fill(1);
    this.gains = new Float32Array(this.N).fill(1);

    // Wiener 分支状态
    this.noisePow = new Float32Array(this.bins);
    this.prevGamma = new Float32Array(this.bins).fill(1);
    this.prevPow = new Float32Array(this.bins);
    this.gammaSmooth = new Float32Array(this.bins).fill(1);

    this.setStrength(strength);
  }

  _initWindow() {
    const w = new Float32Array(this.N);
    for (let n = 0; n < this.N; n++) {
      w[n] = 0.5 - 0.5 * Math.cos((2 * Math.PI * n) / this.N);
    }
    this.window = w;
    // Hann² 窗、75% 重叠时 OLA 增益为 1.5
    this.olaScale = 2 / 3;
  }

  _initFFT() {
    const n = this.N;
    const bits = Math.round(Math.log2(n));
    const rev = new Uint16Array(n);
    for (let i = 0; i < n; i++) {
      let x = i;
      let r = 0;
      for (let b = 0; b < bits; b++) {
        r = (r << 1) | (x & 1);
        x >>= 1;
      }
      rev[i] = r;
    }
    this.rev = rev;

    const half = n >> 1;
    this.cosT = new Float32Array(half);
    this.sinT = new Float32Array(half);
    for (let k = 0; k < half; k++) {
      const angle = (2 * Math.PI * k) / n;
      this.cosT[k] = Math.cos(angle);
      this.sinT[k] = Math.sin(angle);
    }
  }

  _fft(re, im, inverse) {
    const n = this.N;
    const rev = this.rev;

    for (let i = 0; i < n; i++) {
      const j = rev[i];
      if (j > i) {
        let t = re[i];
        re[i] = re[j];
        re[j] = t;
        t = im[i];
        im[i] = im[j];
        im[j] = t;
      }
    }

    for (let size = 2; size <= n; size <<= 1) {
      const half = size >> 1;
      const step = n / size;
      for (let i = 0; i < n; i += size) {
        for (let j = 0; j < half; j++) {
          const tw = j * step;
          const wr = this.cosT[tw];
          const wi = inverse ? this.sinT[tw] : -this.sinT[tw];
          const a = i + j;
          const b = a + half;
          const br = re[b];
          const bi = im[b];
          const tr = wr * br - wi * bi;
          const ti = wr * bi + wi * br;
          re[b] = re[a] - tr;
          im[b] = im[a] - ti;
          re[a] += tr;
          im[a] += ti;
        }
      }
    }

    if (inverse) {
      const scale = 1 / n;
      for (let i = 0; i < n; i++) {
        re[i] *= scale;
        im[i] *= scale;
      }
    }
  }

  setStrength(name) {
    const key = STRENGTH_CONFIG[name] ? name : 'medium';
    this.strength = key;
    this.config = this.method === 'wiener' ? WIENER_CONFIG[key] : STRENGTH_CONFIG[key];
  }

  setMethod(method) {
    this.method = method === 'spectral' ? 'spectral' : 'wiener';
    this.setStrength(this.strength);
    this.reset();
  }

  reset() {
    this.frameCount = 0;
    this.noise.fill(0);
    this.noisePow.fill(0);
    this.prevGamma.fill(1);
    this.prevPow.fill(0);
    this.gammaSmooth.fill(1);
    this.prevGain.fill(1);
    this.gains.fill(1);
    for (const buf of this.inBufs) buf.fill(0);
    for (const buf of this.olaBufs) buf.fill(0);
  }

  /**
   * 处理一个 hop（frames 必须等于 hopSize）。
   * @param {Float32Array[]} inputChannels 输入声道数组
   * @param {Float32Array[]} outputChannels 输出声道数组
   * @param {number} frames 本块帧数
   */
  process(inputChannels, outputChannels, frames) {
    const out = outputChannels && outputChannels[0];
    if (!out || out.length === 0) return;

    if (!inputChannels || inputChannels.length === 0) {
      for (const channel of outputChannels) channel.fill(0);
      return;
    }

    const hop = Math.min(frames || this.H, this.H);
    if (hop !== this.H) {
      // AudioWorklet 渲染量固定为 128；若未来变化，仅处理前 hop 个样本。
      for (const channel of outputChannels) channel.fill(0);
      return;
    }

    const inCh = inputChannels;
    const chCount = Math.max(1, Math.min(this.channels, inCh.length));

    // 1) 输入帧缓存：左移 H，追加新样本
    for (let c = 0; c < this.channels; c++) {
      const buf = this.inBufs[c];
      buf.copyWithin(0, this.H);
      const src = inCh[c] || inCh[0];
      if (src) buf.set(src.subarray(0, this.H), this.N - this.H);
      else buf.fill(0, this.N - this.H);
    }

    // 2) 各声道 FFT
    for (let c = 0; c < chCount; c++) {
      const re = this.specRe[c];
      const im = this.specIm[c];
      const buf = this.inBufs[c];
      const w = this.window;
      for (let n = 0; n < this.N; n++) {
        re[n] = buf[n] * w[n];
        im[n] = 0;
      }
      this._fft(re, im, false);
    }

    // 3) 用中置（或单声道）频谱估计增益
    const re0 = this.specRe[0];
    const im0 = this.specIm[0];
    const re1 = chCount > 1 ? this.specRe[1] : null;
    const im1 = chCount > 1 ? this.specIm[1] : null;
    const mag = this.mag;
    for (let b = 0; b < this.bins; b++) {
      let mr = re0[b];
      let mi = im0[b];
      if (re1) {
        mr = (mr + re1[b]) * 0.5;
        mi = (mi + im1[b]) * 0.5;
      }
      mag[b] = Math.sqrt(mr * mr + mi * mi);
    }

    this._updateGains();

    // 4) 应用增益 → IFFT → 加窗 OLA → 输出
    for (let c = 0; c < chCount; c++) {
      const re = this.specRe[c];
      const im = this.specIm[c];
      const gains = this.gains;
      for (let b = 0; b < this.N; b++) {
        const g = gains[b];
        re[b] *= g;
        im[b] *= g;
      }
      this._fft(re, im, true);

      const ola = this.olaBufs[c];
      const w = this.window;
      for (let n = 0; n < this.N; n++) {
        ola[n] += re[n] * w[n] * this.olaScale;
      }

      const target = outputChannels[c] || outputChannels[0];
      for (let i = 0; i < this.H; i++) target[i] = ola[i];

      ola.copyWithin(0, this.H);
      ola.fill(0, this.N - this.H);
    }

    // 单声道输入 → 双声道输出
    if (chCount === 1 && outputChannels.length > 1) {
      outputChannels[1].set(outputChannels[0].subarray(0, this.H));
    }

    this.frameCount++;
  }

  _updateGains() {
    if (this.method === 'wiener') {
      this._updateWienerGains();
      return;
    }

    const bins = this.bins;
    const config = this.config;
    const mag = this.mag;
    const noise = this.noise;
    const raw = this.rawGain;
    const smooth = this.smoothGain;
    const prev = this.prevGain;
    const gains = this.gains;

    if (this.frameCount < this.startupFrames) {
      // 启动阶段直通，同时用滑动均值初始化噪声底（避免取最小值导致低估）
      const n = this.frameCount + 1;
      for (let b = 0; b < bins; b++) {
        noise[b] = this.frameCount === 0 ? mag[b] : noise[b] + (mag[b] - noise[b]) / n;
        prev[b] = 1;
      }
      gains.fill(1);
      return;
    }

    for (let b = 0; b < bins; b++) {
      const m = mag[b];
      let nz = noise[b];
      if (m < nz) {
        nz = 0.8 * nz + 0.2 * m; // 噪声变小时快速跟随
      } else if (m < nz * 2.5) {
        nz = 0.98 * nz + 0.02 * m; // 噪声波动范围内缓慢上升（约 130ms）
      } else {
        nz = 0.9998 * nz + 0.0002 * m; // 明显高于噪声，视为语音，基本冻结
      }
      noise[b] = nz;

      let g = 1 - (config.alpha * nz) / (m + 1e-6);
      if (g < config.floor) g = config.floor;
      if (g > 1) g = 1;
      raw[b] = g;
    }

    // 频率方向 3 点平滑
    for (let b = 0; b < bins; b++) {
      const left = raw[b > 0 ? b - 1 : 0];
      const right = raw[b < bins - 1 ? b + 1 : bins - 1];
      smooth[b] = (left + 2 * raw[b] + right) * 0.25;
    }

    // 时间方向一阶平滑
    const keep = config.temporal;
    const fresh = 1 - keep;
    for (let b = 0; b < bins; b++) {
      const g = keep * prev[b] + fresh * smooth[b];
      prev[b] = g;
      gains[b] = g;
      gains[this.N - b] = g; // 负频率镜像，保证 Hermitian 对称
    }
  }

  /**
   * Decision-directed Wiener 增益。
   * 相比谱减，增益由平滑后的先验 SNR 决定，避免逐帧独立判决造成的音乐噪声。
   */
  _updateWienerGains() {
    const bins = this.bins;
    const config = this.config;
    const mag = this.mag;
    const raw = this.rawGain;
    const smooth = this.smoothGain;
    const prevGain = this.prevGain;
    const prevGamma = this.prevGamma;
    const noisePow = this.noisePow;
    const gains = this.gains;

    if (this.frameCount < this.startupFrames) {
      const n = this.frameCount + 1;
      for (let b = 0; b < bins; b++) {
        const p = mag[b] * mag[b];
        noisePow[b] = this.frameCount === 0 ? p : noisePow[b] + (p - noisePow[b]) / n;
        this.prevPow[b] = p;
        this.gammaSmooth[b] = 1;
        prevGain[b] = 1;
        prevGamma[b] = 1;
      }
      gains.fill(1);
      return;
    }

    const dd = config.dd;
    const floor = config.floor;
    const over = config.over;

    for (let b = 0; b < bins; b++) {
      // 功率谱时间平滑（约 3 帧），显著降低 Rayleigh 波动带来的增益抖动
      const pRaw = mag[b] * mag[b];
      const p = 0.65 * this.prevPow[b] + 0.35 * pRaw;
      this.prevPow[b] = p;

      let nz = noisePow[b];
      if (p < nz) {
        nz = 0.8 * nz + 0.2 * p; // 噪声变小，快速跟随
      } else if (p < nz * 6.25) {
        nz = 0.98 * nz + 0.02 * p; // 噪声波动范围（约 2.5 倍幅度）
      } else {
        nz = 0.9998 * nz + 0.0002 * p; // 明显高于噪声，视为语音，基本冻结
      }
      noisePow[b] = nz;

      const gamma = p / (nz * over + 1e-12);
      const gammaS = 0.75 * this.gammaSmooth[b] + 0.25 * gamma;
      this.gammaSmooth[b] = gammaS;

      let xi = dd * prevGain[b] * prevGain[b] * prevGamma[b]
        + (1 - dd) * Math.max(gammaS - 1, 0);
      if (!(xi > 0)) xi = 0;
      xi = Math.max(xi, 1e-4);

      let g = xi / (1 + xi);
      if (g < floor) g = floor;
      if (g > 1) g = 1;
      raw[b] = g;
      prevGamma[b] = gammaS;
    }

    // 频率方向平滑，进一步打散孤立谱峰
    const freqWeight = config.freq;
    for (let b = 0; b < bins; b++) {
      const left = raw[b > 0 ? b - 1 : 0];
      const right = raw[b < bins - 1 ? b + 1 : bins - 1];
      smooth[b] = freqWeight * raw[b] + (1 - freqWeight) * 0.5 * (left + right);
    }

    const keep = config.temporal;
    const fresh = 1 - keep;
    for (let b = 0; b < bins; b++) {
      const g = keep * prevGain[b] + fresh * smooth[b];
      prevGain[b] = g;
      gains[b] = g;
      gains[this.N - b] = g;
    }
  }
}
