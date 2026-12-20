"""
清音 ClearVoice 端到端测试（headless Edge + CDP）。

覆盖：
  1. 扩展加载 / popup 初始化 / 本地服务检测
  2. 实时降噪：麦克风（假设备）→ 启动 → 电平 → 改参数/音量 → 停止
  3. 实时降噪跨 popup 关闭继续运行（offscreen 持久化）
  4. 录音导出：录音 → 本地 exe 降噪 → 结果卡片

用法（Windows Python）：
    python e2e_extension.py
"""
from __future__ import annotations

import base64
import json
import os
import subprocess
import sys
import time
import urllib.parse
import urllib.request

import websocket

if hasattr(sys.stdout, "reconfigure"):
    sys.stdout.reconfigure(encoding="utf-8", errors="replace")

EDGE = r"C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe"
ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
EXT = os.path.join(ROOT, "extension")
EXE = os.path.join(ROOT, "ClearVoiceService.exe")
PROFILE = os.path.join(os.path.dirname(__file__), "e2e-profile")
SHOT_LIVE = os.path.join(os.path.dirname(__file__), "e2e-live.png")
SHOT_RECORD = os.path.join(os.path.dirname(__file__), "e2e-popup.png")
STDERR_LOG = os.path.join(os.path.dirname(__file__), "edge_stderr.log")

PORT = 9333
SERVICE = "http://127.0.0.1:8765"


# ---------------------------------------------------------------- helpers

def http_json(path, method="GET"):
    req = urllib.request.Request(f"http://127.0.0.1:{PORT}{path}", method=method)
    with urllib.request.urlopen(req, timeout=3) as r:
        return json.loads(r.read().decode("utf-8"))


def service_online() -> bool:
    try:
        with urllib.request.urlopen(f"{SERVICE}/health", timeout=2) as r:
            return r.status == 200
    except Exception:
        return False


def ensure_service():
    if service_online():
        print("[e2e] 本地服务已在运行")
        return False
    print("[e2e] 启动本地服务 exe ...")
    subprocess.Popen(
        [EXE],
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
        creationflags=0x08000000,  # CREATE_NO_WINDOW
    )
    for _ in range(60):
        if service_online():
            print("[e2e] 本地服务已就绪")
            return True
        time.sleep(0.5)
    raise RuntimeError("本地服务启动失败")


class CDP:
    def __init__(self, ws_url, timeout=30):
        self.ws = websocket.create_connection(ws_url, timeout=timeout)
        self.next_id = 0

    def call(self, method, params=None, timeout=60):
        self.next_id += 1
        mid = self.next_id
        self.ws.send(json.dumps({"id": mid, "method": method, "params": params or {}}))
        self.ws.settimeout(timeout)
        while True:
            msg = json.loads(self.ws.recv())
            if msg.get("id") == mid:
                if "error" in msg:
                    raise RuntimeError(f"{method} 失败: {msg['error']}")
                return msg.get("result", {})

    def eval(self, expression, await_promise=False, timeout=60):
        result = self.call(
            "Runtime.evaluate",
            {
                "expression": expression,
                "returnByValue": True,
                "awaitPromise": await_promise,
                "userGesture": True,
            },
            timeout=timeout,
        )
        if "exceptionDetails" in result:
            details = result["exceptionDetails"]
            raise RuntimeError(f"JS 异常: {details.get('text')} {details.get('exception', {})}")
        return result.get("result", {}).get("value")

    def close(self):
        try:
            self.ws.close()
        except Exception:
            pass


def wait_until(fn, timeout, interval=0.4, desc=""):
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        try:
            value = fn()
            if value:
                return value
        except Exception as err:  # noqa: BLE001
            last = err
        time.sleep(interval)
    raise TimeoutError(f"等待超时: {desc or fn} (last={last})")


def enable_extension():
    """在全新 profile 上，命令加载的扩展可能处于 DISABLED，先确保启用。"""
    req = urllib.request.Request(
        f"http://127.0.0.1:{PORT}/json/new?" + urllib.parse.quote("edge://extensions/", safe=""),
        method="PUT",
    )
    with urllib.request.urlopen(req, timeout=3) as r:
        target = json.loads(r.read().decode())
    cdp = CDP(target["webSocketDebuggerUrl"], timeout=20)
    time.sleep(2.0)
    info = cdp.eval(
        """new Promise((resolve) => chrome.developerPrivate.getExtensionsInfo({}, infos => {
            const hit = infos.find(i => i.name.includes('清音'));
            resolve(hit ? JSON.stringify({id: hit.id, state: hit.state}) : '');
        }))""",
        await_promise=True,
    )
    if not info:
        cdp.close()
        raise RuntimeError("edge://extensions 中未找到清音扩展")
    data = json.loads(info)
    ext_id = data["id"]
    print(f"[e2e] 扩展状态: {data['state']} (id={ext_id})")
    if data["state"] != "ENABLED":
        result = cdp.eval(
            f"""new Promise((resolve) => {{
                try {{
                    chrome.management.setEnabled('{ext_id}', true, () =>
                        resolve('ok:' + (chrome.runtime.lastError ? chrome.runtime.lastError.message : 'enabled')));
                }} catch (e) {{ resolve('error:' + e.message); }}
            }})""",
            await_promise=True,
        )
        print(f"[e2e] 启用扩展: {result}")
    cdp.close()
    try:
        http_json(f"/json/close/{target['id']}")
    except Exception:
        pass
    time.sleep(1.5)
    return ext_id


def find_extension_id(timeout=20):
    deadline = time.time() + timeout
    while time.time() < deadline:
        targets = http_json("/json/list")
        candidates = [
            t for t in targets
            if t.get("type") == "service_worker" and t.get("url", "").endswith("/background.js")
        ]
        for target in candidates:
            try:
                cdp = CDP(target["webSocketDebuggerUrl"], timeout=10)
                name = cdp.eval("chrome.runtime.getManifest().name")
                cdp.close()
            except Exception:
                continue
            if name and "清音" in name:
                print(f"[e2e] service worker {target['url']} -> {name}")
                return target["url"].split("/")[2]
        time.sleep(0.5)
    return None


def open_popup(ext_id):
    url = f"chrome-extension://{ext_id}/popup.html"
    target = http_json("/json/new?" + urllib.parse.quote(url, safe=""), method="PUT")
    cdp = CDP(target["webSocketDebuggerUrl"])
    wait_until(
        lambda: cdp.eval(
            "document.readyState === 'complete' && !!document.getElementById('liveBtn')"
        ),
        20,
        desc="popup 加载",
    )
    time.sleep(1.0)
    return cdp, target


def ui_state(cdp):
    return cdp.eval(
        """(() => {
            const liveBtn = document.getElementById('liveBtn');
            const recordBtn = document.getElementById('recordBtn');
            const fill = document.getElementById('liveMeterFill');
            const match = /scaleX\\(([\\d.]+)\\)/.exec(fill.style.transform || '');
            const liveSourceBtns = [...document.querySelectorAll('#liveSourceSwitch button')];
            return {
                hint: (document.getElementById('hint') || {}).textContent || '',
                service: (document.getElementById('serviceText') || {}).textContent || '',
                liveVisible: !document.getElementById('livePanel').classList.contains('hidden'),
                recordVisible: !document.getElementById('recordPanel').classList.contains('hidden'),
                liveActive: liveBtn.classList.contains('recording'),
                liveProcessing: liveBtn.classList.contains('processing'),
                liveLevel: match ? parseFloat(match[1]) : 0,
                liveHint: (document.getElementById('liveHint') || {}).textContent || '',
                liveTimer: (document.getElementById('liveTimer') || {}).textContent || '',
                liveVolume: (document.getElementById('liveVolume') || {}).value || '',
                liveVolumeLabel: (document.getElementById('liveVolumeLabel') || {}).textContent || '',
                liveSourceLocked: liveSourceBtns.length > 0 && liveSourceBtns.every(b => b.disabled),
                recording: recordBtn.classList.contains('recording'),
                processing: recordBtn.classList.contains('processing'),
                resultVisible: !document.getElementById('resultCard').classList.contains('hidden'),
                engine: (document.getElementById('engineTag') || {}).textContent || '',
                meta: (document.getElementById('resultMeta') || {}).textContent || '',
                audioSrc: (document.getElementById('player') || {}).getAttribute?.('src') || '',
                timer: (document.getElementById('timer') || {}).textContent || '',
                modeLiveDot: document.querySelector('#modeSwitch button[data-mode="live"]').classList.contains('running')
            };
        })()"""
    )


def screenshot(cdp, path, width=384, height=860):
    cdp.call(
        "Emulation.setDeviceMetricsOverride",
        {"width": width, "height": height, "deviceScaleFactor": 2, "mobile": False},
    )
    time.sleep(0.5)
    shot = cdp.call("Page.captureScreenshot", {"format": "png"}, timeout=30)
    with open(path, "wb") as f:
        f.write(base64.b64decode(shot["data"]))
    print(f"[e2e] 截图已保存: {path}")


# ---------------------------------------------------------------- main

def main():
    os.makedirs(PROFILE, exist_ok=True)
    started_service = ensure_service()

    stderr_file = open(STDERR_LOG, "wb")
    args = [
        EDGE,
        "--headless=new",
        "--disable-gpu",
        "--no-first-run",
        "--no-default-browser-check",
        "--disable-sync",
        "--use-fake-device-for-media-stream",
        "--use-fake-ui-for-media-stream",
        f"--use-file-for-fake-audio-capture={os.path.join(ROOT, 'test', 'test_noisy.wav')}",
        "--autoplay-policy=no-user-gesture-required",
        f"--user-data-dir={PROFILE}",
        f"--load-extension={EXT}",
        f"--disable-extensions-except={EXT}",
        f"--remote-debugging-port={PORT}",
        "about:blank",
    ]
    proc = subprocess.Popen(args, stdout=subprocess.DEVNULL, stderr=stderr_file)
    popup = None
    ok = False

    try:
        wait_until(lambda: http_json("/json/version"), 30, desc="CDP 启动")
        ext_id = enable_extension()
        found = find_extension_id()
        if found and found != ext_id:
            ext_id = found
        print(f"[e2e] 扩展 ID: {ext_id}")

        popup, popup_target = open_popup(ext_id)
        state = ui_state(popup)
        print(f"[e2e] 初始: 服务={state['service']!r} 实时面板={state['liveVisible']} 录音面板={state['recordVisible']}")
        assert state["service"] == "本地服务在线", "本地服务未连接"

        # 上次测试可能停在录音模式（模式会持久化），先显式切到实时
        popup.eval("document.querySelector('#modeSwitch button[data-mode=\"live\"]').click()")
        time.sleep(0.4)
        state = ui_state(popup)
        assert state["liveVisible"] and not state["recordVisible"], "模式切换失败"

        # ---------- 实时降噪（麦克风，假设备） ----------
        popup.eval("document.querySelector('#liveSourceSwitch button[data-live-source=\"mic\"]').click()")
        time.sleep(0.4)
        mic_visible = popup.eval("!document.getElementById('liveDeviceSelect').classList.contains('hidden')")
        assert mic_visible, "切到麦克风后设备下拉未显示"

        print("[e2e] 开启实时降噪 ...")
        popup.eval("document.getElementById('liveBtn').click()")
        wait_until(lambda: ui_state(popup)["liveActive"], 30, desc="实时降噪启动")
        locked = ui_state(popup)["liveSourceLocked"]
        level = wait_until(
            lambda: (lambda v: v if v > 0.02 else None)(ui_state(popup)["liveLevel"]),
            20,
            interval=0.5,
            desc="实时电平",
        )
        print(f"[e2e] 实时降噪运行中：电平={level:.3f} 声源锁定={locked} 计时={ui_state(popup)['liveTimer']}")
        assert locked, "运行中声源按钮未锁定"

        popup.eval(
            """(() => {
                const s = document.getElementById('liveStrength');
                s.value = 'strong';
                s.dispatchEvent(new Event('change', { bubbles: true }));
                const v = document.getElementById('liveVolume');
                v.value = '60';
                v.dispatchEvent(new Event('input', { bubbles: true }));
            })()"""
        )
        time.sleep(1.0)
        state = ui_state(popup)
        print(f"[e2e] 运行中调参：音量={state['liveVolume']}% 标签={state['liveVolumeLabel']} 仍运行={state['liveActive']}")
        assert state["liveActive"], "调参后实时降噪停止"
        assert state["liveVolumeLabel"] == "60%", "音量标签未更新"

        screenshot(popup, SHOT_LIVE)

        print("[e2e] 停止实时降噪 ...")
        popup.eval("document.getElementById('liveBtn').click()")
        wait_until(lambda: not ui_state(popup)["liveActive"], 15, desc="实时降噪停止")
        assert not ui_state(popup)["liveSourceLocked"], "停止后声源按钮仍锁定"

        # ---------- 低延迟 DSP 引擎 ----------
        print("[e2e] 切换到低延迟 DSP 引擎 ...")
        popup.eval("""(() => {
            const e = document.getElementById('liveEngine');
            e.value = 'dsp';
            e.dispatchEvent(new Event('change', { bubbles: true }));
        })()""")
        time.sleep(0.3)
        popup.eval("document.getElementById('liveBtn').click()")
        wait_until(lambda: ui_state(popup)["liveActive"], 30, desc="DSP 引擎启动")
        dsp_level = wait_until(
            lambda: (lambda v: v if v > 0.02 else None)(ui_state(popup)["liveLevel"]),
            15, interval=0.5, desc="DSP 引擎电平")
        print(f"[e2e] DSP 引擎运行中：电平={dsp_level:.3f}")
        popup.eval("document.getElementById('liveBtn').click()")
        wait_until(lambda: not ui_state(popup)["liveActive"], 15, desc="DSP 引擎停止")
        popup.eval("""(() => {
            const e = document.getElementById('liveEngine');
            e.value = 'rnnoise';
            e.dispatchEvent(new Event('change', { bubbles: true }));
        })()""")
        time.sleep(0.3)

        # ---------- 关闭 popup 后实时降噪保持 ----------
        print("[e2e] 重启实时降噪并关闭 popup，验证后台持续运行 ...")
        popup.eval("document.getElementById('liveBtn').click()")
        wait_until(lambda: ui_state(popup)["liveActive"], 30, desc="实时降噪再次启动")

        popup.close()
        try:
            http_json(f"/json/close/{popup_target['id']}")
        except Exception as err:  # noqa: BLE001
            print(f"[e2e] 关闭 popup target 失败（忽略）: {err}")
        popup = None
        time.sleep(1.5)

        popup, popup_target = open_popup(ext_id)
        wait_until(lambda: ui_state(popup)["liveActive"], 15, desc="重新打开后恢复实时状态")
        print("[e2e] 重新打开 popup：实时降噪仍在运行 ✓")
        popup.eval("document.getElementById('liveBtn').click()")
        wait_until(lambda: not ui_state(popup)["liveActive"], 15, desc="停止恢复的实时降噪")

        # ---------- 录音导出回归 ----------
        print("[e2e] 切换到录音导出模式 ...")
        popup.eval("document.querySelector('#modeSwitch button[data-mode=\"record\"]').click()")
        time.sleep(0.4)
        assert ui_state(popup)["recordVisible"], "录音面板未显示"

        popup.eval("document.querySelector('#sourceSwitch button[data-source=\"tab\"]').click()")
        time.sleep(0.3)
        hidden_for_tab = popup.eval("document.getElementById('deviceSelect').classList.contains('hidden')")
        popup.eval("document.querySelector('#sourceSwitch button[data-source=\"mic\"]').click()")
        time.sleep(0.3)
        visible_for_mic = popup.eval("!document.getElementById('deviceSelect').classList.contains('hidden')")
        print(f"[e2e] 录音声源切换: tab隐藏设备={hidden_for_tab} mic显示设备={visible_for_mic}")

        print("[e2e] 录音 3 秒 ...")
        popup.eval("document.getElementById('recordBtn').click()")
        wait_until(lambda: ui_state(popup)["recording"], 25, desc="进入录音状态")
        time.sleep(3.0)
        popup.eval("document.getElementById('recordBtn').click()")

        result = wait_until(
            lambda: (lambda s: s if s["resultVisible"] else None)(ui_state(popup)),
            180,
            interval=0.8,
            desc="降噪结果出现",
        )
        print(f"[e2e] 录音结果: engine={result['engine']!r} meta={result['meta']!r}")
        assert result["engine"], "引擎标签为空"
        assert result["audioSrc"].startswith("blob:"), "播放器没有绑定结果音频"
        assert result["meta"], "结果元数据为空"

        screenshot(popup, SHOT_RECORD)

        ok = True
        print("\n[e2e] 端到端测试通过 ✔")
        return 0

    except Exception as err:  # noqa: BLE001
        print(f"\n[e2e] 测试失败: {err}")
        if popup:
            try:
                print("[e2e] 失败时页面状态:", json.dumps(ui_state(popup), ensure_ascii=False))
            except Exception:
                pass
        return 1

    finally:
        if popup:
            popup.close()
        subprocess.run(["taskkill", "/PID", str(proc.pid), "/T", "/F"],
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        stderr_file.close()
        if started_service:
            subprocess.run(["taskkill", "/IM", "ClearVoiceService.exe", "/F"],
                           stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        print(f"[e2e] {'PASS' if ok else 'FAIL'}")


if __name__ == "__main__":
    raise SystemExit(main())
