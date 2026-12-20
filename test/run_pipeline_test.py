"""直接调用降噪核心，验证降噪有效性与输出格式。"""
import os
from pathlib import Path
import io
import sys
import time
import wave

import numpy as np

BASE = Path(__file__).resolve().parent
sys.path.insert(0, os.path.abspath(os.path.join(BASE, "..", "service")))

from denoise_audio import process_wav  # noqa: E402

if hasattr(sys.stdout, "reconfigure"):
    sys.stdout.reconfigure(encoding="utf-8", errors="replace")


def read_wav(path):
    with wave.open(path, "rb") as w:
        sr = w.getframerate()
        ch = w.getnchannels()
        raw = w.readframes(w.getnframes())
    y = np.frombuffer(raw, dtype="<i2").astype(np.float32) / 32768.0
    if ch > 1:
        y = y.reshape(-1, ch).mean(axis=1)
    return y, sr


def rms_db(segment):
    rms = float(np.sqrt(np.mean(segment.astype(np.float64) ** 2) + 1e-12))
    return 20 * np.log10(max(rms, 1e-9))


def main():
    with open(BASE / "test_noisy.wav", "rb") as f:
        data = f.read()

    y_in, sr = read_wav(str(BASE / "test_noisy.wav"))
    noise_slice = slice(int(0.2 * sr), int(0.8 * sr))
    speech_slice = slice(int(1.3 * sr), len(y_in) - int(1.3 * sr))
    in_noise = rms_db(y_in[noise_slice])
    in_speech = rms_db(y_in[speech_slice])
    print(f"输入: {len(y_in)/sr:.2f}s @ {sr}Hz | 噪声底 {in_noise:.1f} dBFS | 人声段 {in_speech:.1f} dBFS")

    ok = True
    for strength in ("light", "medium", "strong"):
        t0 = time.perf_counter()
        result = process_wav(data, strength=strength, vocal_focus=True, engine="auto")
        elapsed = time.perf_counter() - t0
        out_path = str(BASE / f"out_{strength}.wav")
        with open(out_path, "wb") as f:
            f.write(result.wav_bytes)

        y_out, out_sr = read_wav(out_path)
        out_noise = rms_db(y_out[noise_slice])
        out_speech = rms_db(y_out[speech_slice])
        noise_drop = in_noise - out_noise
        speech_change = out_speech - in_speech

        print(
            f"\n[{strength}] 引擎={result.engine} 用时={elapsed:.2f}s "
            f"采样率={out_sr} 时长={result.duration_sec:.2f}s"
        )
        print(f"  噪声底: {in_noise:.1f} -> {out_noise:.1f} dBFS (下降 {noise_drop:.1f} dB)")
        print(f"  人声段: {in_speech:.1f} -> {out_speech:.1f} dBFS (变化 {speech_change:+.1f} dB)")

        if abs(len(y_out) - len(y_in)) > sr * 0.05:
            print("  [FAIL] 输出时长偏差过大")
            ok = False
        elif noise_drop < 6.0:
            print("  [FAIL] 降噪效果不足（要求 >= 6 dB）")
            ok = False
        elif abs(speech_change) > 12.0:
            print("  [FAIL] 人声电平变化过大（要求 <= 12 dB）")
            ok = False
        else:
            print("  [OK] 通过")

    print("\n结果:", "全部通过" if ok else "存在失败项")
    return 0 if ok else 1


if __name__ == "__main__":
    raise SystemExit(main())
