/**
 * 录音 AudioWorklet：把输入音频降混为单声道，按固定块大小回传给主线程，
 * 同时计算 RMS 供电平表使用。
 */
class RecorderProcessor extends AudioWorkletProcessor {
  constructor(options) {
    super();
    const opts = (options && options.processorOptions) || {};
    this.blockSize = opts.bufferSize || 4096;
    this.buffer = new Float32Array(this.blockSize);
    this.offset = 0;
    this.sumSq = 0;
    this.sampleCount = 0;
    this.lastLevelPost = 0;

    this.port.onmessage = (event) => {
      if (event.data && event.data.type === 'flush') this.flush();
    };
  }

  flush() {
    if (this.offset === 0) return;
    const rms = this.sampleCount ? Math.sqrt(this.sumSq / this.sampleCount) : 0;
    const chunk = this.buffer.slice(0, this.offset);
    this.port.postMessage({ type: 'data', buffer: chunk.buffer, rms, final: true }, [chunk.buffer]);
    this.offset = 0;
    this.sumSq = 0;
    this.sampleCount = 0;
  }

  process(inputs) {
    const input = inputs[0];
    if (!input || input.length === 0) return true;

    const frames = input[0].length;
    const channels = input.length;

    for (let i = 0; i < frames; i++) {
      let sample = 0;
      for (let c = 0; c < channels; c++) {
        sample += input[c][i];
      }
      sample /= channels;

      this.buffer[this.offset++] = sample;
      this.sumSq += sample * sample;
      this.sampleCount++;

      if (this.offset === this.blockSize) {
        const rms = this.sampleCount ? Math.sqrt(this.sumSq / this.sampleCount) : 0;
        const chunk = this.buffer.slice();
        this.port.postMessage({ type: 'data', buffer: chunk.buffer, rms }, [chunk.buffer]);
        this.offset = 0;
        this.sumSq = 0;
        this.sampleCount = 0;
      }
    }
    return true;
  }
}

registerProcessor('recorder-processor', RecorderProcessor);
