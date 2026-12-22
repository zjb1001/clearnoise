#!/usr/bin/env python3
"""清音 ClearVoice · Go 版本地服务的端到端测试。

启动真实的 ClearVoiceService.exe，通过 HTTP 把整套对外接口走一遍：
健康检查、状态页、CORS、降噪接口的参数与错误分支、与 Python 版参考数据的
逐样本对齐、并发正确性与处理耗时。

只用 Python 标准库；multipart 请求体手工拼装。

用法
    python test/go_service_test.py [--exe 路径] [--port 18765] [--reference-exe 另一个服务exe]

    --exe            被测服务的可执行文件，默认仓库根目录的 ClearVoiceService.exe
    --port           服务监听端口（通过环境变量 CLEARVOICE_PORT 下发），默认 18765
    --reference-exe  可选：另一个实现了同一接口的服务（例如 Python 版打包的 exe），
                     会在 --port+1 上启动，与被测服务逐组比对降噪输出与耗时

脚本结束时按进程号结束自己启动的全部进程，并确认端口已释放。
"""
from __future__ import annotations

import argparse
import json
import math
import os
import socket
import struct
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request
import uuid
from concurrent.futures import ThreadPoolExecutor

TEST_DIR = os.path.dirname(os.path.abspath(__file__))
REPO_ROOT = os.path.dirname(TEST_DIR)
TESTDATA = os.path.join(REPO_ROOT, "service-go", "internal", "denoise", "testdata")

# 启动就绪等待时间：Go 版毫秒级就绪；PyInstaller 打包的 Python 版要解压数秒
STARTUP_TIMEOUT_GO = 15
STARTUP_TIMEOUT_PY = 30

results: list[tuple[str, bool, str]] = []


def record(name: str, ok: bool, detail: str = "") -> None:
    """打印一行 PASS/FAIL 并记入汇总；失败时带上细节。"""
    results.append((name, ok, detail))
    line = ("PASS " if ok else "FAIL ") + name
    if not ok and detail:
        line += "  | " + detail
    print(line)


# ----------------------------------------------------------------------
# HTTP 与 multipart
# ----------------------------------------------------------------------

def http_request(method: str, url: str, body: bytes | None = None,
                 content_type: str | None = None, timeout: float = 60):
    """发一个请求，返回 (状态码, 响应头, 响应体)。4xx/5xx 也正常返回。"""
    headers = {"User-Agent": "clearvoice-e2e/1.0"}
    if content_type:
        headers["Content-Type"] = content_type
    req = urllib.request.Request(url, data=body, headers=headers, method=method)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            return resp.status, resp.headers, resp.read()
    except urllib.error.HTTPError as err:
        return err.code, err.headers, err.read()


def build_multipart(fields=None, file_part=None) -> tuple[bytes, str]:
    """手工拼 multipart/form-data。file_part = (字段名, 文件名, 内容) 或 None。"""
    boundary = "----clearvoice-e2e-" + uuid.uuid4().hex
    out = bytearray()

    def crlf() -> None:
        out.extend(b"\r\n")

    for key, value in (fields or {}).items():
        out.extend(f"--{boundary}".encode())
        crlf()
        out.extend(f'Content-Disposition: form-data; name="{key}"'.encode())
        crlf()
        crlf()
        out.extend(str(value).encode("utf-8"))
        crlf()
    if file_part is not None:
        field, fname, content = file_part
        out.extend(f"--{boundary}".encode())
        crlf()
        out.extend(f'Content-Disposition: form-data; name="{field}"; filename="{fname}"'.encode())
        crlf()
        out.extend(b"Content-Type: application/octet-stream")
        crlf()
        crlf()
        out.extend(content)
        crlf()
    out.extend(f"--{boundary}--".encode())
    crlf()
    return bytes(out), f"multipart/form-data; boundary={boundary}"


def post_denoise(port: int, wav: bytes, fields=None, timeout: float = 300):
    body, ctype = build_multipart({"strength": "medium", "vocalFocus": "1", "engine": "auto",
                                   **(fields or {})},
                                  ("file", "audio.wav", wav))
    return http_request("POST", f"http://127.0.0.1:{port}/api/denoise", body, ctype, timeout)


# ----------------------------------------------------------------------
# WAV 解码 / 比较 / 拼接
# ----------------------------------------------------------------------

def decode_wav(data: bytes) -> tuple[list[int], int]:
    """解析 16-bit PCM WAV，返回 (样本, 采样率)。只支持本服务产出的整型 PCM。"""
    if len(data) < 12 or data[0:4] != b"RIFF" or data[8:12] != b"WAVE":
        raise ValueError("不是 WAV 文件")
    sr = None
    raw = None
    pos = 12
    while pos + 8 <= len(data):
        cid = data[pos:pos + 4]
        size = int.from_bytes(data[pos + 4:pos + 8], "little")
        if pos + 8 + size > len(data):
            break
        if cid == b"fmt ":
            body = data[pos + 8:pos + 8 + size]
            fmt_tag = int.from_bytes(body[0:2], "little")
            if fmt_tag != 1:
                raise ValueError(f"非 PCM WAV（格式标签 {fmt_tag}）")
            sr = int.from_bytes(body[4:8], "little")
        elif cid == b"data":
            raw = data[pos + 8:pos + 8 + size]
            break
        pos += 8 + size
        if size % 2:
            pos += 1
    if sr is None or raw is None:
        raise ValueError("WAV 缺少 fmt 或 data 块")
    n = len(raw) // 2
    return list(struct.unpack("<%dh" % n, raw[:2 * n])), sr


def compare_lsb(got: list[int], ref: list[int]):
    """逐样本比较，返回 (max|diff|, RMS)，单位 int16 步长（1 LSB = 1/32767）。"""
    maxd = 0
    acc = 0.0
    for a, b in zip(got, ref):
        d = a - b
        ad = d if d >= 0 else -d
        if ad > maxd:
            maxd = ad
        acc += d * d
    return maxd, math.sqrt(acc / len(got))


def wav_concat_seconds(data: bytes, seconds: float) -> bytes:
    """把 16-bit 单声道 WAV 的采样在内存里循环拼接，重建 44 字节标准头。"""
    samples, sr = decode_wav(data)
    target = int(seconds * sr)
    copies = -(-target // len(samples))  # 向上取整
    body = b"".join([data[44:]] * copies)[:target * 2]
    header = (b"RIFF" + (36 + len(body)).to_bytes(4, "little") + b"WAVE"
              + b"fmt " + (16).to_bytes(4, "little")
              + struct.pack("<HHIIHH", 1, 1, sr, sr * 2, 2, 16)
              + b"data" + len(body).to_bytes(4, "little"))
    return header + body


# ----------------------------------------------------------------------
# 进程管理
# ----------------------------------------------------------------------

def port_in_use(port: int) -> bool:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.settimeout(0.5)
        return sock.connect_ex(("127.0.0.1", port)) == 0


def start_service(exe: str, port: int, log_path: str, timeout: float):
    """用 CLEARVOICE_PORT 指定端口启动服务，轮询 /health 等就绪。失败返回 (None, 原因)。"""
    logf = open(log_path, "wb")
    env = os.environ.copy()
    env["CLEARVOICE_PORT"] = str(port)
    try:
        proc = subprocess.Popen([exe], stdout=logf, stderr=subprocess.STDOUT, env=env)
    finally:
        logf.close()
    deadline = time.time() + timeout
    while time.time() < deadline:
        if proc.poll() is not None:
            # 进程已退出但对象仍返回，交给调用方的 finally 统一确认端口释放
            return proc, f"进程提前退出（码 {proc.returncode}）"
        try:
            status, _, _ = http_request("GET", f"http://127.0.0.1:{port}/health", timeout=2)
            if status == 200:
                return proc, None
        except OSError:
            pass
        time.sleep(0.25)
    return proc, f"{timeout:.0f} 秒内 /health 未就绪"


def listening_pids(port: int) -> list[int] | None:
    """用 netstat 找出正在监听该端口的进程号（仅 Windows 支持）。

    返回 [] 表示 netstat 正常执行且没有该端口的 LISTENING 行（端口已释放）；
    返回 None 表示无法判断（非 Windows 平台，或 netstat 执行失败）。
    """
    if sys.platform != "win32":
        return None
    try:
        out = subprocess.run(["netstat", "-ano"], capture_output=True, text=True,
                             check=True, timeout=15).stdout
    except (subprocess.SubprocessError, OSError):
        return None
    pids = []
    for line in out.splitlines():
        parts = line.split()
        if len(parts) >= 5 and parts[3] == "LISTENING" and parts[1].endswith(f":{port}"):
            try:
                pid = int(parts[4])
            except ValueError:
                continue
            if pid not in pids:
                pids.append(pid)
    return pids


# stop_service 结束时记录的「端口占用者」快照：{标签: 最近一次 netstat 查到的
# 监听进程号列表；None 表示 netstat 未能给出结论}。供结尾打印日志尾部时说明原因。
LAST_PORT_HOLDERS: dict[str, list[int] | None] = {}


def wait_port_free_by_netstat(port: int, seconds: float = 10.0) -> tuple[bool, list[int] | None]:
    """以 netstat 的 LISTENING 行为准等待端口释放（进程退出后的唯一判据）。

    返回 (是否已释放, 最近一次查到的监听进程号列表或 None)。
    netstat 不可用（非 Windows / 执行失败）时退回连接探测，避免在
    不支持 netstat -ano 的平台上永远等不到「已释放」。
    """
    holders: list[int] | None = None
    deadline = time.time() + seconds
    while time.time() < deadline:
        holders = listening_pids(port)
        if holders == []:
            return True, holders
        if holders is None and not port_in_use(port):
            return True, holders
        time.sleep(0.25)
    return False, holders


def stop_service(proc, port: int, label: str) -> bool:
    """按进程号结束自己启动的进程，并确认端口已释放。返回端口是否已释放。

    判据分两段：进程还活着时用连接探测；进程退出（proc.wait() 返回）之后，
    端口是否释放一律以 netstat 里有没有该端口的 LISTENING 行为准，不再用
    连接探测——连接探测会被残留的 TIME_WAIT/半开连接或第三方进程的瞬时
    占用干扰，此前出现过停止成功却偶发误报「端口未释放」的情况。
    """
    holders: list[int] | None = None
    released = False
    try:
        if proc is not None and proc.poll() is None:
            proc.terminate()
            try:
                proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                print(f"[警告] {label} 未响应 terminate，改用 kill（pid={proc.pid}）")
                proc.kill()
                proc.wait(timeout=10)
        # 到这里进程已退出：以 netstat 的 LISTENING 行为准确认端口释放
        released, holders = wait_port_free_by_netstat(port)
        # 引导进程（如 PyInstaller onefile）退出后仍可能留下占着端口的子进程；
        # 端口仍被监听时，按 netstat 查到的进程号（含子树）强制结束，
        # 绝不按进程名批量清理。
        if not released:
            for pid in holders or []:
                print(f"[提示] {label} 端口 {port} 由 pid={pid} 占用，按进程号强制结束进程树")
                if sys.platform == "win32":
                    subprocess.run(["taskkill", "/PID", str(pid), "/T", "/F"],
                                   capture_output=True, check=False)
                else:
                    os.kill(pid, 9)
            released, holders = wait_port_free_by_netstat(port)
        if not released:
            if holders:
                print(f"[错误] {label} 停止后端口 {port} 仍被 pid={holders} 监听")
            else:
                # released=False 且 holders 为空只可能是 netstat 持续失败：
                # netstat 正常时要么给出 LISTENING 行、要么给出空列表（已释放）
                print(f"[错误] {label} 停止后端口 {port} 的释放状态无法确认"
                      f"（netstat 持续失败，且连接探测显示端口仍可连接，占用者未知）")
    finally:
        if proc is not None:
            print(f"[清理] {label} pid={proc.pid} 已停止")
    LAST_PORT_HOLDERS[label] = holders
    return released


def print_log_tail(path: str, n: int = 40) -> None:
    try:
        with open(path, "r", encoding="utf-8", errors="replace") as f:
            lines = f.read().splitlines()
        print(f"--- 服务日志尾部（{os.path.basename(path)}，最后 {min(n, len(lines))} 行）---")
        for line in lines[-n:]:
            print("  " + line)
    except OSError as err:
        print(f"(无法读取日志: {err})")


# ----------------------------------------------------------------------
# 各项检查
# ----------------------------------------------------------------------

CORS_HEADERS = [
    ("Access-Control-Allow-Origin", "*"),
    ("Access-Control-Allow-Methods", "GET, POST, OPTIONS"),
    ("Access-Control-Allow-Headers", "Content-Type"),
    ("Access-Control-Expose-Headers",
     "X-Engine, X-Processing-Ms, X-Duration-Sec, X-Sample-Rate, Content-Disposition"),
    ("Cache-Control", "no-store"),
]


def check_health_headers_status(base: str, port: int) -> None:
    """检查 1–6：路由与方法、状态码；响应存下来供检查 7 复核 CORS 头。"""
    # 1. /health
    status, headers, body = http_request("GET", base + "/health")
    ok = status == 200
    detail = f"状态码 {status}" if not ok else ""
    if ok and "application/json" not in headers.get("Content-Type", ""):
        ok, detail = False, f"Content-Type={headers.get('Content-Type')!r}"
    fields = {}
    if ok:
        try:
            fields = json.loads(body.decode("utf-8"))
        except (ValueError, UnicodeDecodeError) as err:
            ok, detail = False, f"JSON 解析失败: {err}"
    want = {"ok": True, "service": "ClearVoiceService", "app": "清音 ClearVoice",
            "version": "1.0.0", "engine": "spectral", "noisereduce": False,
            "demucs": False, "maxUploadMB": 200, "port": port, "implementation": "go"}
    if ok:
        bad = {k: (fields.get(k), v) for k, v in want.items() if fields.get(k) != v}
        if bad or len(fields) != len(want):
            ok = False
            detail = f"字段不符（got {fields} want {want}）"
    record("1 GET /health 字段逐一相等", ok, detail)

    # 2. / 状态页
    status, headers, body = http_request("GET", base + "/")
    page = body.decode("utf-8", errors="replace")
    ok = status == 200 and "text/html" in headers.get("Content-Type", "")
    detail = f"状态码 {status} CT={headers.get('Content-Type')!r}" if not ok else ""
    if ok and "清音 ClearVoice" not in page:
        ok, detail = False, "缺少「清音 ClearVoice」"
    if ok and f"http://127.0.0.1:{port}" not in page:
        ok, detail = False, f"缺少 http://127.0.0.1:{port}"
    if ok and "{{" in page:
        ok, detail = False, "仍有未替换的 {{"
    record("2 GET / 状态页", ok, detail)

    # 3. favicon
    status, _, body = http_request("GET", base + "/favicon.ico")
    record("3 GET /favicon.ico 204", status == 204 and len(body) == 0,
           f"状态码 {status} 正文 {len(body)} 字节")

    # 4. 未知路径
    status, _, _ = http_request("GET", base + "/no-such-path")
    record("4 GET /no-such-path 404", status == 404, f"状态码 {status}")

    # 5. 预检
    status, _, _ = http_request("OPTIONS", base + "/api/denoise")
    record("5 OPTIONS /api/denoise 204", status == 204, f"状态码 {status}")

    # 6. 方法不对
    status, _, _ = http_request("GET", base + "/api/denoise")
    record("6 GET /api/denoise 405", status == 405, f"状态码 {status}")


def check_cors(base: str) -> None:
    """检查 7：上面每一个响应都带五个 CORS 头且取值正确。"""
    probes = [
        ("GET /health", "GET", base + "/health", None, None),
        ("GET /", "GET", base + "/", None, None),
        ("GET /favicon.ico", "GET", base + "/favicon.ico", None, None),
        ("GET /no-such-path", "GET", base + "/no-such-path", None, None),
        ("OPTIONS /api/denoise", "OPTIONS", base + "/api/denoise", None, None),
        ("GET /api/denoise(405)", "GET", base + "/api/denoise", None, None),
    ]
    bad = []
    for label, method, url, body, ctype in probes:
        status, headers, _ = http_request(method, url, body, ctype)
        for key, want in CORS_HEADERS:
            got = headers.get(key)
            if got != want:
                bad.append(f"{label}[{status}] {key}={got!r} 期望 {want!r}")
    record("7 各响应的五个 CORS 头", not bad, "; ".join(bad[:6]))


def check_parity(port: int, serial: dict) -> None:
    """检查 8：与 testdata 参考文件逐样本对齐（核心）。"""
    rows = [
        ("parity_48k", "light", "parity_48k_light"),
        ("parity_48k", "medium", "parity_48k_medium"),
        ("parity_48k", "strong", "parity_48k_strong"),
        ("parity_22050", "medium", "parity_22050_medium"),
        ("parity_16k", "medium", "parity_16k_medium"),
    ]
    for input_name, strength, ref_name in rows:
        label = f"8 对齐 {input_name}/{strength}"
        with open(os.path.join(TESTDATA, ref_name + ".wav"), "rb") as f:
            ref_bytes = f.read()
        with open(os.path.join(TESTDATA, input_name + ".wav"), "rb") as f:
            wav = f.read()
        ref, ref_sr = decode_wav(ref_bytes)
        try:
            status, headers, body = post_denoise(port, wav, {"strength": strength})
            serial[("parity", input_name, strength)] = body
            ok = status == 200
            detail = f"状态码 {status}" if not ok else ""
            if ok and headers.get("Content-Type") != "audio/wav":
                ok, detail = False, f"Content-Type={headers.get('Content-Type')!r}"
            if ok and headers.get("Content-Disposition") != 'attachment; filename="clearvoice-denoised.wav"':
                ok, detail = False, f"Content-Disposition={headers.get('Content-Disposition')!r}"
            if ok and headers.get("X-Engine") != "spectral":
                ok, detail = False, f"X-Engine={headers.get('X-Engine')!r}"
            if ok:
                ms = headers.get("X-Processing-Ms")
                if not (ms is not None and ms.isdigit()):
                    ok, detail = False, f"X-Processing-Ms={ms!r} 应为非负整数"
            if ok and headers.get("X-Sample-Rate") != str(ref_sr):
                ok, detail = False, f"X-Sample-Rate={headers.get('X-Sample-Rate')} 期望 {ref_sr}"
            if ok:
                dur = float(headers.get("X-Duration-Sec", "nan"))
                if abs(dur - len(ref) / ref_sr) > 0.001:
                    ok, detail = False, f"X-Duration-Sec={dur} 期望 {len(ref) / ref_sr:.3f}"
            if ok:
                got, got_sr = decode_wav(body)
                if got_sr != ref_sr or len(got) != len(ref):
                    ok, detail = False, f"形状不符 sr={got_sr} len={len(got)} 期望 sr={ref_sr} len={len(ref)}"
                else:
                    maxd, rms = compare_lsb(got, ref)
                    if maxd > 2 or rms > 0.35:
                        ok = False
                        detail = f"max|diff|={maxd} RMS={rms:.3f}（要求 <=2 / <=0.35）"
                    else:
                        detail = f"max|diff|={maxd} RMS={rms:.3f}"
        except Exception as err:  # noqa: BLE001
            ok, detail = False, f"异常: {err!r}"
        record(label, ok, detail)

    # 多分块那组的参考文件用非生产分块参数生成，不能逐样本比，只验形状
    label = "8 对齐 parity_chunked/medium（仅形状）"
    with open(os.path.join(TESTDATA, "parity_chunked.wav"), "rb") as f:
        wav = f.read()
    n_in, sr_in = decode_wav(wav)
    try:
        status, headers, body = post_denoise(port, wav, {"strength": "medium"})
        ok = status == 200
        detail = f"状态码 {status}" if not ok else ""
        if ok:
            got, got_sr = decode_wav(body)
            if got_sr != sr_in or len(got) != len(n_in):
                ok, detail = False, f"形状不符 sr={got_sr} len={len(got)} 期望 sr={sr_in} len={len(n_in)}"
    except Exception as err:  # noqa: BLE001
        ok, detail = False, f"异常: {err!r}"
    record(label, ok, detail)


def check_vocal_focus_off(port: int) -> None:
    """检查 9：vocalFocus=0 仍正常返回，形状正确；并与 Python 版参考逐样本对齐。"""
    with open(os.path.join(TESTDATA, "parity_48k.wav"), "rb") as f:
        wav = f.read()
    n_in, sr_in = decode_wav(wav)
    try:
        status, _, body = post_denoise(port, wav, {"vocalFocus": "0"})
        ok = status == 200
        detail = f"状态码 {status}" if not ok else ""
        if ok:
            got, got_sr = decode_wav(body)
            if got_sr != sr_in or len(got) != len(n_in):
                ok, detail = False, f"形状不符 sr={got_sr} len={len(got)}"
    except Exception as err:  # noqa: BLE001
        ok, detail = False, f"异常: {err!r}"
    record("9 vocalFocus=0", ok, detail)

    # vocalFocus=0 的输出与 Python 版参考 parity_48k_medium_vfoff.wav 逐样本对齐
    label = "9 vocalFocus=0 对齐 parity_48k_medium_vfoff"
    try:
        with open(os.path.join(TESTDATA, "parity_48k_medium_vfoff.wav"), "rb") as f:
            ref, ref_sr = decode_wav(f.read())
        status, _, body = post_denoise(port, wav, {"strength": "medium", "vocalFocus": "0"})
        ok = status == 200
        detail = f"状态码 {status}" if not ok else ""
        if ok:
            got, got_sr = decode_wav(body)
            if got_sr != ref_sr or len(got) != len(ref):
                ok, detail = False, f"形状不符 sr={got_sr} len={len(got)} 期望 sr={ref_sr} len={len(ref)}"
            else:
                maxd, rms = compare_lsb(got, ref)
                if maxd > 2 or rms > 0.35:
                    ok, detail = False, f"max|diff|={maxd} RMS={rms:.3f}（要求 <=2 / <=0.35）"
                else:
                    detail = f"max|diff|={maxd} RMS={rms:.3f}"
    except Exception as err:  # noqa: BLE001
        ok, detail = False, f"异常: {err!r}"
    record(label, ok, detail)


def check_engine_demucs(port: int, serial: dict) -> None:
    """检查 10：engine=demucs 落回 spectral，字节与 engine=auto 完全相同。"""
    with open(os.path.join(TESTDATA, "parity_48k.wav"), "rb") as f:
        wav = f.read()
    try:
        status, headers, body = post_denoise(port, wav, {"engine": "demucs"})
        ok = status == 200 and headers.get("X-Engine") == "spectral"
        detail = f"状态码 {status} X-Engine={headers.get('X-Engine')!r}" if not ok else ""
        auto = serial.get(("parity", "parity_48k", "medium"))
        if ok and body != auto:
            ok, detail = False, "与 engine=auto 的返回字节不一致"
    except Exception as err:  # noqa: BLE001
        ok, detail = False, f"异常: {err!r}"
    record("10 engine=demucs 与 auto 一致", ok, detail)


def make_short_wav(sr: int = 16000, seconds: float = 0.02) -> bytes:
    """现场生成一段合法但太短的 16-bit 单声道 WAV。"""
    n = int(sr * seconds)
    body = struct.pack("<%dh" % n, *([0] * n))
    return (b"RIFF" + (36 + len(body)).to_bytes(4, "little") + b"WAVE"
            + b"fmt " + (16).to_bytes(4, "little")
            + struct.pack("<HHIIHH", 1, 1, sr, sr * 2, 2, 16)
            + b"data" + len(body).to_bytes(4, "little") + body)


def check_errors(port: int) -> None:
    """检查 11：错误分支都回可解析的 JSON 且 ok=false。"""
    cases = []

    # 不带文件字段
    body, ctype = build_multipart({"strength": "medium"})
    cases.append(("缺少文件字段", 400, "缺少上传文件，请使用 multipart 字段 file 上传 WAV。",
                  body, ctype))

    # 文件内容为空
    body, ctype = build_multipart({}, ("file", "empty.wav", b""))
    cases.append(("文件内容为空", 400, "上传的音频为空。", body, ctype))

    # 任意非 WAV 字节
    body, ctype = build_multipart({}, ("file", "garbage.bin", bytes(range(256)) * 8))
    cases.append(("非 WAV 字节", 400, None, body, ctype))

    # 太短的合法 WAV
    body, ctype = build_multipart({}, ("file", "short.wav", make_short_wav()))
    cases.append(("0.02s 太短", 400, "音频太短（少于 50ms）", body, ctype))

    # 请求体不是 multipart
    cases.append(("非 multipart 请求", 400, None, b"hello", "text/plain"))

    for label, want_status, want_err, body, ctype in cases:
        try:
            status, headers, resp_body = http_request(
                "POST", f"http://127.0.0.1:{port}/api/denoise", body, ctype)
            ok = status == want_status
            detail = f"状态码 {status}" if not ok else ""
            if ok:
                try:
                    fields = json.loads(resp_body.decode("utf-8"))
                except (ValueError, UnicodeDecodeError) as err:
                    ok, detail = False, f"JSON 解析失败: {err} body={resp_body[:120]!r}"
                else:
                    if fields.get("ok") is not False:
                        ok, detail = False, f"ok={fields.get('ok')!r} 期望 false"
                    elif want_err is not None and fields.get("error") != want_err:
                        ok, detail = False, f"error={fields.get('error')!r} 期望 {want_err!r}"
        except Exception as err:  # noqa: BLE001
            ok, detail = False, f"异常: {err!r}"
        record(f"11 错误分支 {label}", ok, detail)


def check_concurrency(port: int, serial: dict) -> None:
    """检查 12：4 个并发请求全部 200 且结果与串行一致。"""
    with open(os.path.join(TESTDATA, "parity_16k.wav"), "rb") as f:
        wav = f.read()
    ref = serial.get(("parity", "parity_16k", "medium"))
    try:
        with ThreadPoolExecutor(max_workers=4) as pool:
            futures = [pool.submit(post_denoise, port, wav, {"strength": "medium"})
                       for _ in range(4)]
            outcomes = [f.result() for f in futures]
        bad = []
        for idx, (status, headers, body) in enumerate(outcomes):
            if status != 200:
                bad.append(f"#{idx} 状态码 {status}")
            elif ref is not None and body != ref:
                bad.append(f"#{idx} 与串行结果不一致")
        record("12 并发 4 请求一致", not bad, "; ".join(bad))
    except Exception as err:  # noqa: BLE001
        record("12 并发 4 请求一致", False, f"异常: {err!r}")


def check_timing(port: int, serial: dict) -> dict:
    """检查 13：4 秒素材的 X-Processing-Ms；60 秒素材的处理耗时与实时倍数。"""
    timing = {}
    ms4 = None
    with open(os.path.join(TESTDATA, "parity_48k.wav"), "rb") as f:
        wav = f.read()
    try:
        status, headers, _ = post_denoise(port, wav, {"strength": "medium"})
        if status == 200:
            ms4 = int(headers.get("X-Processing-Ms", "-1"))
    except Exception:  # noqa: BLE001
        pass
    if ms4 is not None and ms4 >= 0:
        print(f"      4 秒素材（parity_48k/medium）处理 {ms4} ms，实时倍数 {4000.0 / max(ms4, 1):.2f}x")
        record("13 计时 4 秒素材", True, "")
    else:
        record("13 计时 4 秒素材", False, "未取到 X-Processing-Ms")

    try:
        long_wav = wav_concat_seconds(wav, 60)
        t0 = time.perf_counter()
        status, headers, body = post_denoise(port, long_wav, {"strength": "medium"})
        wall = time.perf_counter() - t0
        if status != 200:
            record("13 计时 60 秒素材", False, f"状态码 {status}")
            return timing
        got, got_sr = decode_wav(body)
        ms = int(headers.get("X-Processing-Ms", "-1"))
        factor = 60000.0 / max(ms, 1)
        print(f"      60 秒素材处理 {ms} ms（墙钟 {wall:.2f}s），折合实时倍数 {factor:.2f}x")
        ok = len(got) == 60 * got_sr
        record("13 计时 60 秒素材", ok, f"输出 {len(got)} 样本 @ {got_sr}Hz")
        timing = {"ms60": ms, "factor": factor}
    except Exception as err:  # noqa: BLE001
        record("13 计时 60 秒素材", False, f"异常: {err!r}")
    return timing


def check_reference(ref_port: int, port: int, serial: dict, timing: dict) -> None:
    """检查 14：与参考服务的输出逐组对齐，并对比 60 秒耗时。"""
    rows = [
        ("parity_48k", "light"),
        ("parity_48k", "medium"),
        ("parity_48k", "strong"),
        ("parity_22050", "medium"),
        ("parity_16k", "medium"),
    ]
    for input_name, strength in rows:
        label = f"14 参考对齐 {input_name}/{strength}"
        with open(os.path.join(TESTDATA, input_name + ".wav"), "rb") as f:
            wav = f.read()
        try:
            st_a, _, body_a = post_denoise(port, wav, {"strength": strength})
            st_b, _, body_b = post_denoise(ref_port, wav, {"strength": strength})
            if st_a != 200 or st_b != 200:
                record(label, False, f"状态码 go={st_a} ref={st_b}")
                continue
            got_a, sr_a = decode_wav(body_a)
            got_b, sr_b = decode_wav(body_b)
            if sr_a != sr_b or len(got_a) != len(got_b):
                record(label, False, f"形状不符 sr={sr_a}/{sr_b} len={len(got_a)}/{len(got_b)}")
                continue
            maxd, rms = compare_lsb(got_a, got_b)
            ok = maxd <= 2 and rms <= 0.35
            record(label, ok, f"max|diff|={maxd} RMS={rms:.3f}")
        except Exception as err:  # noqa: BLE001
            record(label, False, f"异常: {err!r}")

    # 耗时对比：同一个 60 秒素材发给参考服务
    try:
        with open(os.path.join(TESTDATA, "parity_48k.wav"), "rb") as f:
            wav = f.read()
        long_wav = wav_concat_seconds(wav, 60)
        status, headers, _ = post_denoise(ref_port, long_wav, {"strength": "medium"})
        if status == 200:
            ms = int(headers.get("X-Processing-Ms", "-1"))
            factor = 60000.0 / max(ms, 1)
            print(f"      60 秒素材耗时对比：Go {timing.get('ms60', '?')} ms"
                  f"（{timing.get('factor', 0):.2f}x） vs 参考 {ms} ms（{factor:.2f}x）")
    except Exception as err:  # noqa: BLE001
        print(f"      （参考服务 60 秒请求失败: {err!r}）")


# ----------------------------------------------------------------------
# 主流程
# ----------------------------------------------------------------------

def main() -> int:
    parser = argparse.ArgumentParser(description="ClearVoice Go 服务端到端测试")
    parser.add_argument("--exe", default=os.path.join(REPO_ROOT, "ClearVoiceService.exe"),
                        help="被测服务 exe 路径（默认仓库根目录 ClearVoiceService.exe）")
    parser.add_argument("--port", type=int, default=18765, help="监听端口（默认 18765）")
    parser.add_argument("--reference-exe", default=None,
                        help="可选：参考服务 exe（例如 Python 版），在 --port+1 启动并比对")
    args = parser.parse_args()

    if not os.path.exists(args.exe):
        print(f"[错误] 找不到被测服务：{args.exe}")
        print("请先运行 service-go 目录的 build_exe.bat 构建 ClearVoiceService.exe，或用 --exe 指定路径。")
        return 1
    if args.reference_exe and not os.path.exists(args.reference_exe):
        print(f"[错误] 找不到参考服务：{args.reference_exe}")
        return 1
    if port_in_use(args.port):
        print(f"[错误] 端口 {args.port} 已被占用，测试无法启动服务。请换 --port 或先释放端口。")
        return 1

    log_dir = tempfile.mkdtemp(prefix="clearvoice-e2e-")
    log_path = os.path.join(log_dir, "go-service.log")
    ref_log_path = os.path.join(log_dir, "ref-service.log")

    proc = None
    ref_proc = None
    cleanup_ok = True
    try:
        print(f"启动被测服务 {args.exe}（端口 {args.port}）...")
        proc, err = start_service(args.exe, args.port, log_path, STARTUP_TIMEOUT_GO)
        if proc is None or err:
            # proc 非 None 时 finally 里仍会把它停掉，不会遗留进程
            print(f"[错误] 服务启动失败：{err}")
            print_log_tail(log_path)
            return 1
        print(f"服务就绪（pid={proc.pid}）")

        base = f"http://127.0.0.1:{args.port}"
        serial: dict = {}
        timing: dict = {}

        check_health_headers_status(base, args.port)
        check_cors(base)
        check_parity(args.port, serial)
        check_vocal_focus_off(args.port)
        check_engine_demucs(args.port, serial)
        check_errors(args.port)
        check_concurrency(args.port, serial)
        timing = check_timing(args.port, serial)

        if args.reference_exe:
            ref_port = args.port + 1
            print(f"启动参考服务 {args.reference_exe}（端口 {ref_port}）...")
            ref_proc, err = start_service(args.reference_exe, ref_port, ref_log_path,
                                          STARTUP_TIMEOUT_PY)
            if ref_proc is None or err:
                record("14 参考服务启动", False, err or "")
                print_log_tail(ref_log_path)
            else:
                print(f"参考服务就绪（pid={ref_proc.pid}）")
                check_reference(ref_port, args.port, serial, timing)
    finally:
        if proc is not None:
            if not stop_service(proc, args.port, "被测服务"):
                cleanup_ok = False
        if ref_proc is not None:
            if not stop_service(ref_proc, args.port + 1, "参考服务"):
                cleanup_ok = False

    passed = sum(1 for _, ok, _ in results if ok)
    failed = len(results) - passed
    print()
    print(f"===== 汇总：{passed} PASS / {failed} FAIL =====")
    for name, ok, detail in results:
        if not ok:
            print(f"  FAIL {name}  | {detail}")
    if failed or not cleanup_ok:
        # 打印日志尾部前先写明触发原因：哪几项 FAIL，或端口被哪些进程占用
        reasons = [f"FAIL {name}（{detail}）" for name, ok, detail in results if not ok]
        for lbl, holders in LAST_PORT_HOLDERS.items():
            if holders:
                reasons.append(f"端口未释放：{lbl} 仍被 pid={holders} 监听")
        if reasons:
            print(">>> 打印服务日志尾部的触发原因：" + "；".join(reasons))
        print_log_tail(log_path)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
