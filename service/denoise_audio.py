"""
清音 ClearVoice - 音频降噪核心。

处理链：
  1. 转单声道、去直流、去除低频轰鸣
  2. 人声频段处理（低通去嘶声 + 2.8kHz 临场感提升）
  3. 谱减/谱门限降噪（优先 noisereduce，缺失时使用 scipy 兜底）
  4. 软噪声门，压掉残余底噪
  5. 峰值归一化并输出 16-bit PCM WAV

可选：安装 demucs 后可用 engine=demucs 做人声分离（音轨剥离）。
"""
from __future__ import annotations

import io
import math
import wave
from dataclasses import dataclass

import numpy as np
from scipy import signal as sps

try:
    import noisereduce as nr
except Exception:  # pragma: no cover - 仅在缺少依赖时触发
    nr = None

STRENGTHS = {
    "light": 0.65,
    "medium": 0.85,
    "strong": 0.95,
}

MIN_PEAK = 1e-5


@dataclass
class ProcessResult:
    wav_bytes: bytes
    engine: str
    duration_sec: float
    sample_rate: int
    input_peak: float
    output_peak: float


# ----------------------------------------------------------------------
# WAV 读写
# ----------------------------------------------------------------------

def read_wav(data: bytes) -> tuple[np.ndarray, int]:
    """读取 PCM WAV，返回 (float32 单声道, 采样率)。"""
    with wave.open(io.BytesIO(data), "rb") as wav:
        channels = wav.getnchannels()
        width = wav.getsampwidth()
        rate = wav.getframerate()
        frames = wav.getnframes()
        raw = wav.readframes(frames)

    if not raw:
        raise ValueError("音频文件为空")

    if width == 1:
        y = (np.frombuffer(raw, dtype=np.uint8).astype(np.float32) - 128.0) / 128.0
    elif width == 2:
        y = np.frombuffer(raw, dtype="<i2").astype(np.float32) / 32768.0
    elif width == 3:
        b = np.frombuffer(raw, dtype=np.uint8).reshape(-1, 3).astype(np.int32)
        values = b[:, 0] | (b[:, 1] << 8) | (b[:, 2] << 16)
        values = np.where(values & 0x800000, values - 0x1000000, values)
        y = values.astype(np.float32) / 8388608.0
    elif width == 4:
        # 16-bit 之外的 4 字节 WAV 一般是 32-bit PCM；扩展端不会产生这种格式。
        y = np.frombuffer(raw, dtype="<i4").astype(np.float32) / 2147483648.0
    else:
        raise ValueError(f"不支持的 WAV 位深: {width * 8} bit")

    if channels > 1:
        y = y.reshape(-1, channels).mean(axis=1)

    if rate <= 0:
        raise ValueError("WAV 采样率无效")

    return np.ascontiguousarray(y, dtype=np.float32), rate


def write_wav(y: np.ndarray, sample_rate: int) -> bytes:
    """输出 16-bit PCM 单声道 WAV。"""
    clipped = np.clip(y, -1.0, 1.0)
    pcm = (clipped * 32767.0).astype("<i2")
    buffer = io.BytesIO()
    with wave.open(buffer, "wb") as wav:
        wav.setnchannels(1)
        wav.setsampwidth(2)
        wav.setframerate(int(sample_rate))
        wav.writeframes(pcm.tobytes())
    return buffer.getvalue()


# ----------------------------------------------------------------------
# 滤波器
# ----------------------------------------------------------------------

def _butter(y: np.ndarray, sr: int, kind: str, freq, order: int = 4) -> np.ndarray:
    nyquist = sr / 2.0
    if isinstance(freq, (list, tuple)):
        freq = [min(max(f, 1.0), nyquist * 0.98) for f in freq]
    else:
        freq = min(max(freq, 1.0), nyquist * 0.98)
    sos = sps.butter(order, freq, btype=kind, fs=sr, output="sos")
    return sps.sosfilt(sos, y).astype(np.float32)


def _peaking_eq(y: np.ndarray, sr: int, freq: float, gain_db: float, q: float = 1.0) -> np.ndarray:
    """RBJ peaking EQ，用于人声临场感提升。"""
    a_amp = 10 ** (gain_db / 40.0)
    w0 = 2.0 * math.pi * freq / sr
    alpha = math.sin(w0) / (2.0 * q)
    cos_w0 = math.cos(w0)
    b = np.array([1 + alpha * a_amp, -2 * cos_w0, 1 - alpha * a_amp])
    a = np.array([1 + alpha / a_amp, -2 * cos_w0, 1 - alpha / a_amp])
    return sps.lfilter(b / a[0], a / a[0], y).astype(np.float32)


# ----------------------------------------------------------------------
# 降噪
# ----------------------------------------------------------------------

def _spectral_gate_fallback(y: np.ndarray, sr: int, prop_decrease: float) -> np.ndarray:
    """noisereduce 缺失时的谱门限兜底。"""
    nperseg = 1024
    noverlap = 768
    freqs, times, stft = sps.stft(y, fs=sr, nperseg=nperseg, noverlap=noverlap)
    magnitude = np.abs(stft)
    # 每个频点的低分位能量视作噪声底
    noise = np.percentile(magnitude, 15, axis=1, keepdims=True)
    gain = 1.0 - prop_decrease * (noise / (magnitude + 1e-10))
    gain = np.clip(gain, 1.0 - prop_decrease, 1.0)
    # 时间方向平滑，减少音乐噪声
    gain = sps.lfilter([0.35, 0.35, 0.3], [1.0], gain, axis=1)
    _, restored = sps.istft(stft * gain, fs=sr, nperseg=nperseg, noverlap=noverlap)
    out = restored[: len(y)].astype(np.float32)
    if len(out) < len(y):
        out = np.pad(out, (0, len(y) - len(out)))
    return out


def _denoise(y: np.ndarray, sr: int, strength: str) -> np.ndarray:
    prop = STRENGTHS.get(strength, STRENGTHS["medium"])
    if nr is not None:
        try:
            return nr.reduce_noise(
                y=y,
                sr=sr,
                stationary=False,
                prop_decrease=prop,
                n_fft=1024,
                win_length=1024,
                hop_length=256,
                time_mask_smooth_ms=60,
                freq_mask_smooth_hz=400,
                n_jobs=1,
                use_tqdm=False,
            ).astype(np.float32)
        except Exception:
            pass
    return _spectral_gate_fallback(y, sr, prop)


def _soft_gate(y: np.ndarray, sr: int, strength: str) -> np.ndarray:
    """按帧估计噪声底，对底噪做平滑衰减（最多 -18dB），避免切断人声起音。"""
    frame = max(1, int(0.02 * sr))
    count = int(math.ceil(len(y) / frame))
    padded = np.zeros(count * frame, dtype=np.float32)
    padded[: len(y)] = y
    frames = padded.reshape(count, frame)
    rms = np.sqrt(np.mean(frames * frames, axis=1) + 1e-12)
    levels_db = 20.0 * np.log10(rms + 1e-9)

    floor_db = float(np.percentile(levels_db, 20))
    if floor_db < -55.0:
        return y  # 已经很安静，无需门限

    ceiling = float(np.percentile(levels_db, 90))
    if ceiling - floor_db < 6.0:
        return y  # 动态范围过小，说明全是噪声或全是人声，跳过

    open_db = floor_db + 14.0
    close_db = floor_db + 7.0
    max_atten = {"light": -6.0, "medium": -12.0, "strong": -18.0}.get(strength, -12.0)

    t = np.clip((levels_db - close_db) / max(1e-6, open_db - close_db), 0.0, 1.0)
    t = t * t * (3.0 - 2.0 * t)  # smoothstep
    target_db = max_atten * (1.0 - t)

    # 起音快、释放慢的一阶平滑
    attack = 1.0 - math.exp(-1.0 / max(1.0, (0.005 * sr) / frame))
    release = 1.0 - math.exp(-1.0 / max(1.0, (0.12 * sr) / frame))
    smoothed = np.empty_like(target_db)
    current = target_db[0]
    for i, value in enumerate(target_db):
        coeff = attack if value > current else release
        current += coeff * (value - current)
        smoothed[i] = current

    gains = 10 ** (smoothed / 20.0)
    centers = np.arange(count) * frame + frame / 2.0
    per_sample = np.interp(np.arange(len(y)), centers, gains).astype(np.float32)
    return y * per_sample


def _fade(y: np.ndarray, sr: int, ms: float = 6.0) -> np.ndarray:
    n = min(int(sr * ms / 1000.0), len(y) // 2)
    if n <= 1:
        return y
    ramp = np.linspace(0.0, 1.0, n, dtype=np.float32)
    out = y.copy()
    out[:n] *= ramp
    out[-n:] *= ramp[::-1]
    return out


def _normalize(y: np.ndarray, target_peak: float = 0.89, max_gain_db: float = 12.0) -> tuple[np.ndarray, float]:
    peak = float(np.max(np.abs(y))) if len(y) else 0.0
    if peak < MIN_PEAK:
        return y, 0.0
    gain = min(target_peak / peak, 10 ** (max_gain_db / 20.0))
    return (y * gain).astype(np.float32), float(np.max(np.abs(y * gain)))


# ----------------------------------------------------------------------
# 可选：Demucs 人声分离
# ----------------------------------------------------------------------

def _try_demucs(y: np.ndarray, sr: int) -> np.ndarray | None:
    """安装了 demucs 时，分离出 vocals 音轨；否则返回 None。"""
    try:
        import tempfile

        from demucs.api import Separator
    except Exception:
        return None

    try:
        import soundfile as sf

        with tempfile.NamedTemporaryFile(suffix=".wav", delete=False) as f:
            temp_path = f.name
        sf.write(temp_path, y, sr)

        separator = Separator(model="htdemucs", progress=False)
        _origin, separated = separator.separate_audio_file(temp_path)
        vocals = separated.get("vocals")
        if vocals is None:
            return None
        track = vocals.mean(dim=0).detach().cpu().numpy()
        out = np.asarray(track, dtype=np.float32)
        if sr != 44100:
            # demucs 内部按 44.1kHz 处理，必要时线性重采样回原采样率
            target_len = int(round(len(out) * sr / 44100.0))
            out = np.interp(
                np.linspace(0, len(out) - 1, target_len),
                np.arange(len(out)),
                out,
            ).astype(np.float32)
        return out
    except Exception:
        return None


# ----------------------------------------------------------------------
# 主流程
# ----------------------------------------------------------------------

def process_wav(
    data: bytes,
    strength: str = "medium",
    vocal_focus: bool = True,
    engine: str = "auto",
) -> ProcessResult:
    strength = strength if strength in STRENGTHS else "medium"
    y, sr = read_wav(data)

    input_peak = float(np.max(np.abs(y))) if len(y) else 0.0
    if len(y) < int(0.05 * sr):
        raise ValueError("音频太短（少于 50ms）")

    engine_used = "spectral"

    if engine == "demucs":
        separated = _try_demucs(y, sr)
        if separated is not None and len(separated) > 0:
            y = separated
            engine_used = "demucs"

    # 去直流
    y = y - float(np.mean(y))

    # 低频轰鸣 / 桌面震动
    y = _butter(y, sr, "highpass", 75, order=4)

    if engine_used != "demucs":
        y = _denoise(y, sr, strength)

    if vocal_focus:
        # 收掉高频嘶声，保留人声清晰度
        if sr > 19000:
            y = _butter(y, sr, "lowpass", 12000, order=4)
        y = _peaking_eq(y, sr, 2500.0, 1.0, q=1.0)
        y = _peaking_eq(y, sr, 380.0, 1.0, q=0.9)

    y = _soft_gate(y, sr, strength)
    y = _fade(y, sr)
    y, output_peak = _normalize(y)

    wav_bytes = write_wav(y, sr)
    return ProcessResult(
        wav_bytes=wav_bytes,
        engine=engine_used if nr is not None or engine_used == "demucs" else f"{engine_used}-fallback",
        duration_sec=round(len(y) / float(sr), 3),
        sample_rate=sr,
        input_peak=input_peak,
        output_peak=output_peak,
    )
