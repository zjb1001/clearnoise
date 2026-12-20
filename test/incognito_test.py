"""
隐身模式端到端验证。

1. 通过 edge://extensions 的 developerPrivate API 为本扩展开启「允许在隐身模式下运行」
2. 用 CDP 创建独立浏览上下文（等同于隐身窗口）
3. 在该上下文中打开 popup，确认 inIncognitoContext=true
4. 启动实时降噪（假麦克风），确认 offscreen + AudioWorklet + 实时链路在隐身下工作

用法（Windows Python）：
    python incognito_test.py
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
PROFILE = os.path.join(os.path.dirname(__file__), "e2e-profile")
SHOT = os.path.join(os.path.dirname(__file__), "e2e-incognito.png")
PORT = 9335


def get_json(path, method="GET"):
    req = urllib.request.Request(f"http://127.0.0.1:{PORT}{path}", method=method)
    with urllib.request.urlopen(req, timeout=3) as r:
        body = r.read().decode("utf-8", "replace")
    try:
        return json.loads(body)
    except json.JSONDecodeError:
        return {"raw": body}


class CDP:
    def __init__(self, url, timeout=30):
        self.ws = websocket.create_connection(url, timeout=timeout)
        self.i = 0

    def call(self, method, params=None, timeout=60):
        self.i += 1
        mid = self.i
        self.ws.send(json.dumps({"id": mid, "method": method, "params": params or {}}))
        self.ws.settimeout(timeout)
        while True:
            msg = json.loads(self.ws.recv())
            if msg.get("id") == mid:
                if "error" in msg:
                    raise RuntimeError(f"{method}: {msg['error']}")
                return msg.get("result", {})

    def eval(self, expression, await_promise=False, timeout=60):
        result = self.call("Runtime.evaluate", {
            "expression": expression,
            "returnByValue": True,
            "awaitPromise": await_promise,
            "userGesture": True
        }, timeout=timeout)
        if "exceptionDetails" in result:
            raise RuntimeError(f"JS 异常: {result['exceptionDetails']}")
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
    raise TimeoutError(f"等待超时: {desc} (last={last})")


def main():
    os.makedirs(PROFILE, exist_ok=True)
    stderr = open(os.path.join(os.path.dirname(__file__), "edge_incognito_stderr.log"), "wb")
    proc = subprocess.Popen([
        EDGE, "--headless=new", "--disable-gpu", "--no-first-run",
        "--no-default-browser-check", "--disable-sync",
        "--use-fake-device-for-media-stream", "--use-fake-ui-for-media-stream",
        f"--use-file-for-fake-audio-capture={os.path.join(ROOT, 'test', 'test_noisy.wav')}",
        "--autoplay-policy=no-user-gesture-required",
        f"--user-data-dir={PROFILE}",
        f"--load-extension={EXT}", f"--disable-extensions-except={EXT}",
        f"--remote-debugging-port={PORT}", "about:blank",
    ], stdout=subprocess.DEVNULL, stderr=stderr)

    browser = None
    page = None
    try:
        wait_until(lambda: get_json("/json/version"), 30, desc="CDP 启动")

        # ---------- 1. 打开隐身授权 ----------
        req = urllib.request.Request(
            f"http://127.0.0.1:{PORT}/json/new?" + urllib.parse.quote("edge://extensions/", safe=""),
            method="PUT",
        )
        with urllib.request.urlopen(req, timeout=3) as r:
            target = json.loads(r.read().decode())
        ext_page = CDP(target["webSocketDebuggerUrl"])
        time.sleep(2)

        info = ext_page.eval(
            """new Promise((resolve) => chrome.developerPrivate.getExtensionsInfo({}, infos => {
                const hit = infos.find(i => i.name.includes('清音'));
                resolve(hit ? JSON.stringify({id: hit.id, name: hit.name, incognito: hit.incognitoAccess, state: hit.state}) : 'not found');
            }))""",
            await_promise=True,
        )
        print("[incognito] 扩展信息:", info)
        if info == "not found":
            raise RuntimeError("edge://extensions 中未找到清音扩展")
        ext_info = json.loads(info)
        ext_id = ext_info["id"]

        if ext_info.get("state") != "ENABLED":
            enabled = ext_page.eval(
                f"""new Promise((resolve) => {{
                    try {{
                        chrome.management.setEnabled('{ext_id}', true, () =>
                            resolve('ok:' + (chrome.runtime.lastError ? chrome.runtime.lastError.message : 'enabled')));
                    }} catch (e) {{ resolve('error:' + e.message); }}
                }})""",
                await_promise=True,
            )
            print("[incognito] 启用扩展:", enabled)
            time.sleep(1.0)

        result = ext_page.eval(
            f"""new Promise((resolve) => {{
                try {{
                    chrome.developerPrivate.updateExtensionConfiguration({{
                        extensionId: '{ext_id}',
                        incognitoAccess: true
                    }}, () => {{
                        chrome.developerPrivate.getExtensionsInfo({{}}, infos => {{
                            const hit = infos.find(i => i.id === '{ext_id}');
                            resolve(JSON.stringify(hit ? hit.incognitoAccess : null));
                        }});
                    }});
                }} catch (e) {{ resolve('ERROR: ' + e.message); }}
            }})""",
            await_promise=True,
        )
        print("[incognito] 开启后 incognitoAccess:", result)
        ext_page.close()
        time.sleep(1)

        # ---------- 2. 创建隐身浏览上下文 ----------
        version = get_json("/json/version")
        browser = CDP(version["webSocketDebuggerUrl"])
        ctx = browser.call("Target.createBrowserContext")["browserContextId"]
        print(f"[incognito] 浏览器上下文: {ctx}")

        popup_url = f"chrome-extension://{ext_id}/popup.html"
        created = browser.call("Target.createTarget", {
            "url": popup_url,
            "browserContextId": ctx,
        })
        target_id = created["targetId"]

        def find_target():
            for t in get_json("/json/list"):
                if t.get("id") == target_id:
                    return t
            return None

        target = wait_until(find_target, 15, desc="隐身 popup target")
        page = CDP(target["webSocketDebuggerUrl"])
        wait_until(
            lambda: page.eval("document.readyState === 'complete' && !!document.getElementById('liveBtn')"),
            20,
            desc="隐身 popup 加载",
        )
        time.sleep(1)

        in_incognito = page.eval("!!(chrome.extension && chrome.extension.inIncognitoContext)")
        tag_visible = page.eval("!document.getElementById('incognitoTag').classList.contains('hidden')")
        print(f"[incognito] inIncognitoContext={in_incognito} 标记显示={tag_visible}")
        assert in_incognito, "页面未运行在隐身上下文"
        assert tag_visible, "隐身模式 UI 标记未显示"

        # ---------- 3. 隐身下启动实时降噪 ----------
        page.eval("document.querySelector('#liveSourceSwitch button[data-live-source=\"mic\"]').click()")
        time.sleep(0.3)
        page.eval("document.getElementById('liveBtn').click()")
        active = wait_until(
            lambda: page.eval("document.getElementById('liveBtn').classList.contains('recording')") or None,
            30,
            desc="隐身下实时降噪启动",
        )
        level = wait_until(
            lambda: (lambda v: v if v > 0.02 else None)(
                page.eval(
                    """(() => {
                        const m = /scaleX\\(([\\d.]+)\\)/.exec(document.getElementById('liveMeterFill').style.transform || '');
                        return m ? parseFloat(m[1]) : 0;
                    })()"""
                )
            ),
            15,
            interval=0.5,
            desc="隐身下实时电平",
        )
        print(f"[incognito] 隐身模式实时降噪运行中：电平={level:.3f}")

        page.call("Emulation.setDeviceMetricsOverride", {
            "width": 384, "height": 860, "deviceScaleFactor": 2, "mobile": False
        })
        time.sleep(0.4)
        shot = page.call("Page.captureScreenshot", {"format": "png"}, timeout=30)
        with open(SHOT, "wb") as f:
            f.write(base64.b64decode(shot["data"]))
        print(f"[incognito] 截图: {SHOT}")

        page.eval("document.getElementById('liveBtn').click()")
        wait_until(
            lambda: not page.eval("document.getElementById('liveBtn').classList.contains('recording')"),
            15,
            desc="隐身下停止实时降噪",
        )

        print("\n[incognito] 隐身模式测试通过 ✔")
        return 0

    except Exception as err:  # noqa: BLE001
        print(f"\n[incognito] 测试失败: {err}")
        if page:
            try:
                print("[incognito] 页面状态:", page.eval(
                    "({href: location.href, hasRuntime: typeof chrome !== 'undefined' && !!chrome.runtime, liveBtn: !!document.getElementById('liveBtn'), text: document.body ? document.body.innerText.slice(0,300) : ''})"
                ))
            except Exception:
                pass
        return 1

    finally:
        if page:
            page.close()
        if browser:
            browser.close()
        subprocess.run(["taskkill", "/PID", str(proc.pid), "/T", "/F"],
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        stderr.close()
        print(f"[incognito] {'PASS' if 'ok' in dir() else 'DONE'}")


if __name__ == "__main__":
    raise SystemExit(main())
