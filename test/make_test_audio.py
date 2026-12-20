"""生成用于测试降噪效果的「人声 + 噪声」样本。"""
from pathlib import Path

import numpy as np
import scipy.io.wavfile as wf
import scipy.signal as sps

BASE = Path(__file__).resolve().parent
SRC = str(BASE / "speech.wav")
DST = str(BASE / "test_noisy.wav")
CLEAN = str(BASE / "clean.wav")
TARGET_SR = 48000


def main():
    sr, y = wf.read(SRC)
    y = y.astype(np.float32)
    if y.ndim > 1:
        y = y.mean(axis=1)
    if np.max(np.abs(y)) > 1.5:
        y /= 32768.0
    if sr != TARGET_SR:
        gcd = np.gcd(sr, TARGET_SR)
        y = sps.resample_poly(y, TARGET_SR // gcd, sr // gcd).astype(np.float32)
        sr = TARGET_SR

    y = y / max(1e-9, float(np.max(np.abs(y)))) * 0.5
    one_sec = np.zeros(sr, dtype=np.float32)
    speech = np.concatenate([one_sec, y, one_sec])

    rng = np.random.default_rng(42)
    noise = (rng.standard_normal(len(speech)) * 0.025).astype(np.float32)
    t = np.arange(len(speech)) / sr
    hum = (0.012 * np.sin(2 * np.pi * 50 * t) + 0.006 * np.sin(2 * np.pi * 150 * t)).astype(np.float32)

    wf.write(CLEAN, sr, (speech * 32767.0).astype(np.int16))
    mix = np.clip(speech + noise + hum, -1.0, 1.0)
    wf.write(DST, sr, (mix * 32767.0).astype(np.int16))
    print(f"wrote clean.wav + {DST}: {len(mix)/sr:.2f}s @ {sr}Hz")


if __name__ == "__main__":
    main()
