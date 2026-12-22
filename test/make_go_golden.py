#!/usr/bin/env python3
"""重新生成 service-go/internal/denoise/testdata/parity_*.wav —— Go 版降噪与 Python 版对齐的参考数据。

这些文件是什么
    19 个 PCM WAV：8 个「带噪输入」与 11 个「Python 版服务的参考输出」
    （以 16-bit 为主，另有 8/24/32-bit 位深与一组立体声的输入）。
    denoise_test.go 的 TestParityWithPython 用它们逐样本验证 Go 版 ProcessWAV
    与 Python 版 process_wav 的输出对齐（max|diff| <= 2 LSB 且 RMS <= 0.35 LSB）。
    test/go_service_test.py 也拿其中几组做端到端对齐检查。

各组覆盖点
    parity_48k(.wav + light/medium/strong)   三档强度，单块路径
    parity_22050(.wav + _medium)             12kHz 低通被钳到 0.98*奈奎斯特
    parity_16k(.wav + _medium)               不走 12kHz 低通分支
    parity_chunked(.wav + _medium)           多分块路径（chunk_size=30000, padding=30000，
                                             非生产参数，只为用短素材覆盖分块拼装）
    parity_8bit(.wav + _medium)              8-bit 无符号 PCM 解码（readWAV case 8）
    parity_24bit(.wav + _medium)             24-bit PCM 解码（readWAV case 24）
    parity_32bit(.wav + _medium)             32-bit PCM 解码（readWAV case 32）
    parity_stereo(.wav + _medium)            多声道降混为单声道
    parity_48k_medium_vfoff                  vocalFocus=False（不做 12kHz 低通与两段 peaking EQ）

什么时候需要重新生成
    只有当 Python 版算法（service/denoise_audio.py、noisereduce）或依赖版本
    （numpy / scipy / noisereduce）变化时才需要。重新生成前应三思：这批文件是
    Go 版对齐验收的基准，一旦变化，Go 版代码很可能也要跟着改；并且新参考必须
    与 Go 版重新核对偏差后才能提交。

用法
    python test/make_go_golden.py           # 重新生成 service-go/internal/denoise/testdata/parity_*.wav
    python test/make_go_golden.py --check   # 只在内存中生成，与 service-go/internal/denoise/testdata/
                                            # 现有文件比对 SHA-256；不一致时退出码 1，不写任何文件

依赖
    test/speech.wav（仓库内有）。test/test_noisy.wav 被 .gitignore 忽略，不存在时
    会自动调用 test/make_test_audio.py 从 speech.wav 生成。
    注意：test_noisy.wav 是输入素材的来源，本脚本只在它缺失时才生成；它若被
    重新生成，parity 输入文件也会随之变化。
"""
from __future__ import annotations

import argparse
import hashlib
import io
import os
import subprocess
import sys
import wave

import numpy as np
import scipy.io.wavfile as wf
import scipy.signal as sps

TEST_DIR = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(TEST_DIR)
TESTDATA_DIR = os.path.join(ROOT, "service-go", "internal", "denoise", "testdata")

sys.path.insert(0, os.path.join(ROOT, "service"))
import denoise_audio as da  # noqa: E402
import noisereduce as nr  # noqa: E402

# 多分块那一组用的非生产分块参数（生产是 600000/30000；用小 chunk 是为了
# 让 4 秒素材也能走多块路径）
CHUNKED_CHUNK_SIZE = 30000
CHUNKED_PADDING = 30000

# 脚本会生成的全部文件，与 testdata/ 里现有的一一对应
GENERATED_FILES = [
    "parity_48k.wav",
    "parity_48k_light.wav",
    "parity_48k_medium.wav",
    "parity_48k_strong.wav",
    "parity_22050.wav",
    "parity_22050_medium.wav",
    "parity_16k.wav",
    "parity_16k_medium.wav",
    "parity_chunked.wav",
    "parity_chunked_medium.wav",
    "parity_8bit.wav",
    "parity_8bit_medium.wav",
    "parity_24bit.wav",
    "parity_24bit_medium.wav",
    "parity_32bit.wav",
    "parity_32bit_medium.wav",
    "parity_stereo.wav",
    "parity_stereo_medium.wav",
    "parity_48k_medium_vfoff.wav",
]


def sha256(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def ensure_test_noisy() -> None:
    """test_noisy.wav 被 .gitignore 忽略，缺失时用 make_test_audio.py 现场生成。"""
    dst = os.path.join(TEST_DIR, "test_noisy.wav")
    if os.path.exists(dst):
        return
    print("test/test_noisy.wav 不存在，调用 make_test_audio.py 生成...")
    subprocess.run([sys.executable, os.path.join(TEST_DIR, "make_test_audio.py")], check=True)


def int16_wav(y_int16: np.ndarray, sr: int) -> bytes:
    """把 int16 样本按 Python wave 模块的标准头打包成 WAV 字节。"""
    buf = io.BytesIO()
    wf.write(buf, sr, y_int16.astype(np.int16))
    return buf.getvalue()


def pcm_wav(frames: bytes, sr: int, channels: int, sampwidth: int) -> bytes:
    """用标准库 wave 模块把原始帧字节打包成 WAV（支持 1/2/3/4 字节位宽与多声道）。"""
    buf = io.BytesIO()
    with wave.open(buf, "wb") as w:
        w.setnchannels(channels)
        w.setsampwidth(sampwidth)
        w.setframerate(int(sr))
        w.writeframes(frames)
    return buf.getvalue()


def check_wav_shape(data: bytes, name: str, *, sr: int, channels: int,
                    sampwidth: int, frames: int) -> None:
    """生成后读回 WAV 头，确认位深、声道数、采样率与帧数符合预期，不符直接抛错。"""
    with wave.open(io.BytesIO(data), "rb") as w:
        got = (w.getframerate(), w.getnchannels(), w.getsampwidth(), w.getnframes())
    want = (int(sr), int(channels), int(sampwidth), int(frames))
    if got != want:
        raise AssertionError(f"{name} 形状不符: got {got} want {want}")


def add_noise(y_float: np.ndarray, sr: int, seed: int) -> np.ndarray:
    """叠加固定种子的白噪声与 50/150Hz 工频哼声，输入输出都是 float32。"""
    rng = np.random.default_rng(seed)
    t = np.arange(len(y_float)) / sr
    noise = rng.standard_normal(len(y_float)).astype(np.float32) * 0.02
    hum = (0.01 * np.sin(2 * np.pi * 50 * t) + 0.005 * np.sin(2 * np.pi * 150 * t)).astype(np.float32)
    return np.clip(y_float + noise + hum, -1, 1)


def process_chunked(data: bytes, strength: str, chunk_size: int, padding: int) -> bytes:
    """与 denoise_audio.process_wav 相同的流水线，只是显式指定 noisereduce 的分块参数。"""
    strength = strength if strength in da.STRENGTHS else "medium"
    y, sr = da.read_wav(data)
    y = y - float(np.mean(y))
    y = da._butter(y, sr, "highpass", 75, order=4)
    prop = da.STRENGTHS[strength]
    y = nr.reduce_noise(
        y=y, sr=sr, stationary=False, prop_decrease=prop, n_fft=1024, win_length=1024, hop_length=256,
        time_mask_smooth_ms=60, freq_mask_smooth_hz=400, n_jobs=1, use_tqdm=False,
        chunk_size=chunk_size, padding=padding,
    ).astype(np.float32)
    if sr > 19000:
        y = da._butter(y, sr, "lowpass", 12000, order=4)
    y = da._peaking_eq(y, sr, 2500.0, 1.0, q=1.0)
    y = da._peaking_eq(y, sr, 380.0, 1.0, q=0.9)
    y = da._soft_gate(y, sr, strength)
    y = da._fade(y, sr)
    y, _ = da._normalize(y)
    return da.write_wav(y, sr)


def generate_all() -> dict[str, bytes]:
    """生成全部 19 个文件，返回 {文件名: 字节}。随机噪声全部用固定种子。"""
    out: dict[str, bytes] = {}
    ensure_test_noisy()

    # 1) 48kHz：test_noisy.wav 的 0.2–4.2s（先 1s 噪声后 3s 语音），三档强度
    sr, noisy = wf.read(os.path.join(TEST_DIR, "test_noisy.wav"))
    seg = noisy[int(0.2 * sr): int(4.2 * sr)]
    data = int16_wav(seg, sr)
    out["parity_48k.wav"] = data
    for s in ("light", "medium", "strong"):
        r = da.process_wav(data, strength=s, vocal_focus=True, engine="spectral")
        out[f"parity_48k_{s}.wav"] = r.wav_bytes

    # 2) 22.05kHz：TTS 语音前 3s + 噪声（12k 低通会被钳到 0.98*奈奎斯特）
    sr0, sp0 = wf.read(os.path.join(TEST_DIR, "speech.wav"))
    sr0 = int(sr0)
    y = sp0[: 3 * sr0].astype(np.float32) / 32768.0
    if abs(y).max() > 0:
        y = y / max(1e-9, float(np.abs(y).max())) * 0.5
    data = int16_wav(np.round(add_noise(y, sr0, 7) * 32767), sr0)
    out["parity_22050.wav"] = data
    out["parity_22050_medium.wav"] = da.process_wav(
        data, strength="medium", vocal_focus=True, engine="spectral").wav_bytes

    # 3) 16kHz：同一素材重采样后加噪（不走 12k 低通分支）
    g = np.gcd(sr0, 16000)
    y16 = sps.resample_poly(y, 16000 // g, sr0 // g).astype(np.float32)
    data = int16_wav(np.round(add_noise(y16, 16000, 11) * 32767), 16000)
    out["parity_16k.wav"] = data
    out["parity_16k_medium.wav"] = da.process_wav(
        data, strength="medium", vocal_focus=True, engine="spectral").wav_bytes

    # 4) 多分块：test_noisy.wav 的 1.0–5.0s，用非生产分块参数走多块路径
    seg = noisy[int(1.0 * sr): int(5.0 * sr)]
    data = int16_wav(seg, sr)
    out["parity_chunked.wav"] = data
    out["parity_chunked_medium.wav"] = process_chunked(data, "medium", CHUNKED_CHUNK_SIZE, CHUNKED_PADDING)

    # 下面几组的位深/声道素材：统一取 test_noisy.wav 的 0.2–4.2s（与 parity_48k 同源）
    base = noisy[int(0.2 * sr): int(4.2 * sr)]

    # 5) 8-bit 无符号 PCM：前 2s，int16 → 8-bit 无符号（128 为零点），sampwidth=1
    x = base[: 2 * sr]
    u8 = np.clip(np.round(x.astype(np.float64) / 32768.0 * 128.0) + 128.0, 0, 255).astype(np.uint8)
    data = pcm_wav(u8.tobytes(), sr, channels=1, sampwidth=1)
    check_wav_shape(data, "parity_8bit.wav", sr=sr, channels=1, sampwidth=1, frames=2 * sr)
    out["parity_8bit.wav"] = data
    out["parity_8bit_medium.wav"] = da.process_wav(
        data, strength="medium", vocal_focus=True, engine="spectral").wav_bytes

    # 6) 24-bit PCM：前 1s，int16 左移 8 位成 24-bit 有符号，3 字节小端
    x = base[: sr]
    v24 = (x.astype(np.int32) << 8).astype("<i4")
    frames24 = v24.view(np.uint8).reshape(-1, 4)[:, :3].tobytes()
    data = pcm_wav(frames24, sr, channels=1, sampwidth=3)
    check_wav_shape(data, "parity_24bit.wav", sr=sr, channels=1, sampwidth=3, frames=sr)
    out["parity_24bit.wav"] = data
    out["parity_24bit_medium.wav"] = da.process_wav(
        data, strength="medium", vocal_focus=True, engine="spectral").wav_bytes

    # 7) 32-bit PCM：前 1s，int16 左移 16 位成 32-bit 有符号
    x = base[: sr]
    v32 = x.astype(np.int32) << 16
    data = pcm_wav(v32.astype("<i4").tobytes(), sr, channels=1, sampwidth=4)
    check_wav_shape(data, "parity_32bit.wav", sr=sr, channels=1, sampwidth=4, frames=sr)
    out["parity_32bit.wav"] = data
    out["parity_32bit_medium.wav"] = da.process_wav(
        data, strength="medium", vocal_focus=True, engine="spectral").wav_bytes

    # 8) 立体声：前 2s 做左声道、往后错开 2s 的片段做右声道，16-bit 交错，让降混真正起作用
    left = base[: 2 * sr]
    right = base[2 * sr: 4 * sr]
    inter = np.empty(2 * len(left), dtype=np.int16)
    inter[0::2] = left
    inter[1::2] = right
    data = pcm_wav(inter.tobytes(), sr, channels=2, sampwidth=2)
    check_wav_shape(data, "parity_stereo.wav", sr=sr, channels=2, sampwidth=2, frames=2 * sr)
    out["parity_stereo.wav"] = data
    out["parity_stereo_medium.wav"] = da.process_wav(
        data, strength="medium", vocal_focus=True, engine="spectral").wav_bytes

    # 9) vocalFocus=False：复用 parity_48k.wav 输入，走无 12kHz 低通、无 peaking EQ 的分支
    out["parity_48k_medium_vfoff.wav"] = da.process_wav(
        out["parity_48k.wav"], strength="medium", vocal_focus=False, engine="spectral").wav_bytes

    return out


def do_check(generated: dict[str, bytes]) -> int:
    """--check：与 testdata 目录现有文件比对 SHA-256，不写任何文件。"""
    ok = True
    for name in GENERATED_FILES:
        want = generated[name]
        path = os.path.join(TESTDATA_DIR, name)
        with open(path, "rb") as f:
            have = f.read()
        same = sha256(want) == sha256(have)
        mark = "OK  " if same else "DIFF"
        print(f"[{mark}] {name}: 生成 {sha256(want)[:16]}… 现有 {sha256(have)[:16]}…")
        ok = ok and same
    if ok:
        print(f"全部 {len(GENERATED_FILES)} 个文件与 testdata/ 现有内容逐字节一致。")
        return 0
    print("有不一致的文件！这批文件是对齐验收基准，请勿直接覆盖；先核对 Python 依赖版本或算法改动。")
    return 1


def do_write(generated: dict[str, bytes]) -> None:
    """默认模式：重新生成 testdata 目录里的 parity_*.wav。与现有内容不同时给出显著警告。

    文件尚不存在（新增组）时直接写入，不打警告。
    """
    os.makedirs(TESTDATA_DIR, exist_ok=True)
    for name in GENERATED_FILES:
        data = generated[name]
        path = os.path.join(TESTDATA_DIR, name)
        note = ""
        if os.path.exists(path):
            with open(path, "rb") as f:
                old = f.read()
            if sha256(old) != sha256(data):
                note = "  [警告] 与原文件不同，已覆盖！如非有意为之，请用 git 恢复 testdata/"
        else:
            note = "  [新增]"
        with open(path, "wb") as f:
            f.write(data)
        print(f"写入 {name}: {len(data)} 字节  sha256={sha256(data)[:16]}…{note}")


def main() -> int:
    parser = argparse.ArgumentParser(description="重新生成 Go 版对齐测试的参考数据 testdata/parity_*.wav")
    parser.add_argument("--check", action="store_true",
                        help="只生成到临时目录并与 testdata/ 比对 SHA-256，不写文件")
    args = parser.parse_args()

    generated = generate_all()

    if args.check:
        # --check 不落盘：生成结果只在内存里比对
        return do_check(generated)
    do_write(generated)
    return 0


if __name__ == "__main__":
    sys.exit(main())
