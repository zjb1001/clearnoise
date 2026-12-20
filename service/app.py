"""
清音 ClearVoice - 本地降噪服务（供 Chrome 扩展调用）。

启动后监听 http://127.0.0.1:8765：
  GET  /health        健康检查
  POST /api/denoise   上传 WAV，返回降噪后的 WAV
"""
from __future__ import annotations

import importlib.util
import logging
import os
import sys
import time

from flask import Flask, Response, jsonify, request

from denoise_audio import process_wav

APP_NAME = "清音 ClearVoice"
SERVICE_NAME = "ClearVoiceService"
VERSION = "1.0.0"
PORT = int(os.environ.get("CLEARVOICE_PORT", "8765"))
HOST = "127.0.0.1"
MAX_UPLOAD_BYTES = 200 * 1024 * 1024  # 200 MB，约 3 小时 16-bit 48kHz 单声道

has_noisereduce = importlib.util.find_spec("noisereduce") is not None
has_demucs = importlib.util.find_spec("demucs") is not None

logging.basicConfig(
    level=logging.INFO,
    format="[%(asctime)s] %(levelname)s %(message)s",
    datefmt="%H:%M:%S",
)
logger = logging.getLogger("clearvoice")

app = Flask(__name__)
app.config["MAX_CONTENT_LENGTH"] = MAX_UPLOAD_BYTES


@app.after_request
def add_cors_headers(resp: Response) -> Response:
    resp.headers["Access-Control-Allow-Origin"] = "*"
    resp.headers["Access-Control-Allow-Methods"] = "GET, POST, OPTIONS"
    resp.headers["Access-Control-Allow-Headers"] = "Content-Type"
    resp.headers["Access-Control-Expose-Headers"] = (
        "X-Engine, X-Processing-Ms, X-Duration-Sec, X-Sample-Rate, Content-Disposition"
    )
    resp.headers["Cache-Control"] = "no-store"
    return resp


def engine_summary() -> str:
    if has_demucs:
        return "demucs"
    if has_noisereduce:
        return "spectral"
    return "spectral-fallback"


@app.get("/health")
def health():
    return jsonify(
        ok=True,
        service=SERVICE_NAME,
        app=APP_NAME,
        version=VERSION,
        engine=engine_summary(),
        noisereduce=has_noisereduce,
        demucs=has_demucs,
        maxUploadMB=MAX_UPLOAD_BYTES // (1024 * 1024),
        port=PORT,
    )


@app.get("/favicon.ico")
def favicon():
    return Response(status=204)


@app.get("/")
def index():
    engine = engine_summary()
    engine_label = {
        "demucs": "Demucs 人声分离",
        "spectral": "频谱降噪（noisereduce）",
        "spectral-fallback": "频谱降噪（scipy 兜底）",
    }.get(engine, engine)
    html = f"""<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<title>{APP_NAME} · 本地服务</title>
<style>
  body {{ margin: 0; min-height: 100vh; display: grid; place-items: center;
         background: radial-gradient(1200px 600px at 20% 0%, #eef0ff, #f7f8fc 60%);
         font-family: system-ui, "Segoe UI", "Microsoft YaHei", sans-serif; color: #1b1f2a; }}
  .card {{ width: min(560px, 90vw); background: #fff; border: 1px solid #e7e9f1;
          border-radius: 18px; padding: 28px 30px; box-shadow: 0 18px 50px rgba(30,34,60,.08); }}
  h1 {{ margin: 0 0 4px; font-size: 22px; }}
  .sub {{ color: #6b7280; font-size: 13px; margin-bottom: 20px; }}
  .status {{ display: flex; align-items: center; gap: 8px; background: #f2fbf6;
            border: 1px solid #c9eed8; color: #12a150; padding: 10px 14px;
            border-radius: 10px; font-size: 13px; font-weight: 600; margin-bottom: 18px; }}
  .dot {{ width: 8px; height: 8px; border-radius: 50%; background: #12a150; }}
  table {{ width: 100%; border-collapse: collapse; font-size: 13px; }}
  td {{ padding: 7px 0; border-bottom: 1px dashed #eceef5; }}
  td:first-child {{ color: #6b7280; width: 40%; }}
  code {{ background: #f1f2f8; border-radius: 5px; padding: 1px 6px; font-size: 12px; }}
  .foot {{ margin-top: 20px; color: #9aa0b0; font-size: 11.5px; }}
</style>
</head>
<body>
  <div class="card">
    <h1>{APP_NAME}</h1>
    <div class="sub">本地降噪服务 {SERVICE_NAME} v{VERSION}</div>
    <div class="status"><span class="dot"></span>服务运行中 · http://{HOST}:{PORT}</div>
    <table>
      <tr><td>降噪引擎</td><td>{engine_label}</td></tr>
      <tr><td>noisereduce</td><td>{'已安装' if has_noisereduce else '未安装'}</td></tr>
      <tr><td>demucs（人声分离）</td><td>{'已安装' if has_demucs else '未安装（可选）'}</td></tr>
      <tr><td>上传上限</td><td>{MAX_UPLOAD_BYTES // (1024 * 1024)} MB</td></tr>
      <tr><td>健康检查</td><td><code>GET /health</code></td></tr>
      <tr><td>降噪接口</td><td><code>POST /api/denoise</code>（multipart 字段 file）</td></tr>
    </table>
    <div class="foot">此窗口可以最小化，关闭窗口即停止服务。Chrome 扩展「清音」会自动检测本服务。</div>
  </div>
</body>
</html>"""
    return Response(html, mimetype="text/html; charset=utf-8")


@app.post("/api/denoise")
def denoise():
    started = time.perf_counter()

    upload = request.files.get("file") or request.files.get("audio")
    if upload is None:
        return jsonify(ok=False, error="缺少上传文件，请使用 multipart 字段 file 上传 WAV。"), 400

    data = upload.read(MAX_UPLOAD_BYTES + 1)
    if not data:
        return jsonify(ok=False, error="上传的音频为空。"), 400
    if len(data) > MAX_UPLOAD_BYTES:
        return jsonify(ok=False, error="音频超过 200MB 上限。"), 413

    strength = (request.form.get("strength") or "medium").lower()
    vocal_raw = (request.form.get("vocalFocus") or "1").lower()
    vocal_focus = vocal_raw not in ("0", "false", "off", "no")
    engine = (request.form.get("engine") or "auto").lower()
    if engine not in ("auto", "demucs", "spectral"):
        engine = "auto"
    if engine == "auto":
        engine = "demucs" if has_demucs else "spectral"

    try:
        result = process_wav(data, strength=strength, vocal_focus=vocal_focus, engine=engine)
    except ValueError as err:
        logger.warning("拒绝无效音频: %s", err)
        return jsonify(ok=False, error=str(err)), 400
    except Exception as err:  # noqa: BLE001
        logger.exception("降噪处理失败")
        return jsonify(ok=False, error=f"处理失败: {err}"), 500

    elapsed_ms = int((time.perf_counter() - started) * 1000)
    logger.info(
        "降噪完成 %.2fs 音频 / %d ms / 引擎 %s / %.1f KB -> %.1f KB",
        result.duration_sec,
        elapsed_ms,
        result.engine,
        len(data) / 1024.0,
        len(result.wav_bytes) / 1024.0,
    )

    resp = Response(result.wav_bytes, mimetype="audio/wav")
    resp.headers["Content-Disposition"] = 'attachment; filename="clearvoice-denoised.wav"'
    resp.headers["X-Engine"] = result.engine
    resp.headers["X-Processing-Ms"] = str(elapsed_ms)
    resp.headers["X-Duration-Sec"] = str(result.duration_sec)
    resp.headers["X-Sample-Rate"] = str(result.sample_rate)
    return resp


@app.errorhandler(413)
def too_large(_err):
    return jsonify(ok=False, error="音频超过 200MB 上限。"), 413


def banner() -> None:
    line = "=" * 56
    print(line)
    print(f"  {APP_NAME} · 本地降噪服务 {SERVICE_NAME} v{VERSION}")
    print(f"  监听地址: http://{HOST}:{PORT}")
    print(f"  降噪引擎: {engine_summary()}")
    print("  浏览器打开上面的地址可查看服务状态")
    print("  保持此窗口运行，然后在 Chrome 中打开「清音」扩展")
    print(line)
    print()


def main() -> None:
    banner()
    try:
        app.run(host=HOST, port=PORT, debug=False, threaded=True, use_reloader=False)
    except OSError as err:
        print(f"\n[错误] 无法监听端口 {PORT}: {err}")
        print("可能已有另一个清音服务在运行，或端口被其他程序占用。")
        if sys.stdin and sys.stdin.isatty():
            input("按回车键退出...")


if __name__ == "__main__":
    main()
