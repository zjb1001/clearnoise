# 清音 ClearVoice

> Chrome / Edge 实时人声降噪插件 + 本地深度降噪服务（exe）

对**当前标签页**或**麦克风**做在线实时降噪：边看视频、边开会、边听播客时，声音在浏览器内完成去噪再输出，不需要先下载或录完再处理。另保留「录音导出」模式，可录音后调用本地 exe 做更强的离线降噪。

![实时降噪](docs/screenshot-live.png)

## 两种模式

### 实时降噪（默认）

- 接管**当前标签页**音频，实时降噪后从扬声器输出；页面声音不会丢。
- 也支持**麦克风**实时监听（请佩戴耳机，避免啸叫）。
- **双引擎可选**：人声优先（RNNoise 语音神经网络，约 40–60ms）/ 低延迟（内置 DSP，约 10–20ms）。
- 降噪强度、人声增强、输出音量均可在运行中实时调整（引擎需停止后切换）。
- 关闭弹窗后继续工作；重新打开弹窗会恢复运行状态。
- 全部在浏览器 AudioWorklet 内完成，**不依赖本地 exe**。

### 录音导出

- 录制麦克风或标签页声音，停止后调用本地 `ClearVoiceService.exe` 做深度降噪。
- 支持试听、下载 16-bit WAV、用新参数重新处理。
- 本地服务未启动时自动使用浏览器内置轻量降噪兜底。

## 功能特性

- **实时双引擎 + 离线 exe**：RNNoise 人声优先 / 低延迟 DSP / 本地离线深度降噪（Go 实现的单文件本地服务，约 6 MB，不依赖 Python）。
- **三档强度**：轻度 / 标准 / 强力，映射为 RNNoise 湿声 75% / 95% / 100%，实时生效。
- **人声增强**：提高语音隔离比例，进一步压制非语音成分；关闭时保留更多自然底噪。
- **输出音量**：0–150%，适合不同片源音量。
- **状态可见**：服务在线状态、实时电平、运行计时、处理引擎标识。
- **隐身模式**：manifest 已配置 `incognito: split`，隐身上下文会显示「隐身模式」标记。
- **全程本地**：实时音频不离开浏览器；录音文件只发送到 `127.0.0.1:8765`。

## 快速开始

### 1. 加载插件

从 [Releases](https://github.com/zjb1001/clearnoise/releases) 下载 `clearvoice-extension-<版本>.zip`（仅扩展）或 `ClearVoice-<版本>-win-x64.zip`（扩展 + 本地服务 exe + 启动脚本），也可以直接克隆本仓库。

1. 打开 `chrome://extensions/`（Edge 为 `edge://extensions/`）。
2. 打开右上角「开发者模式」。
3. 点击「加载已解压的扩展程序」，选择本目录下的 **`extension`** 文件夹。
4. 固定工具栏上的「清音」图标。

### 2. 开始实时降噪

1. 打开要观看的视频 / 会议 / 播客页面，并让它保持发声。
2. 点击工具栏「清音」图标。
3. 声源选择「当前标签页」（默认），设置强度和音量。
4. 点击红色电源按钮开始；标签页声音会由清音接管并实时降噪。
5. 可以关闭弹窗继续观看；需要停止时重新打开弹窗再点一次。

> 修改强度 / 人声增强 / 音量会立即作用到正在播放的音频。

### 3.（可选）启动本地服务

仅「录音导出」模式需要。双击 **`start-service.bat`**（或直接双击 `ClearVoiceService.exe`），保持窗口运行。`ClearVoiceService.exe` 用 Go 编译成单个文件，约 6 MB，启动不到 1 秒，不需要安装 Python。它不提交进仓库：使用 Releases 中的完整包，或按下方「构建 exe」自行生成。

```
========================================================
  清音 ClearVoice · 本地降噪服务 ClearVoiceService v1.0.0
  监听地址: http://127.0.0.1:8765
  降噪引擎: spectral
========================================================
```

浏览器打开 <http://127.0.0.1:8765> 可查看服务状态。首次运行可能弹 SmartScreen，点击「更多信息 → 仍要运行」。

## 隐身模式

浏览器要求用户显式授权，插件无法自行开启：

1. 打开 `chrome://extensions/`（Edge 为 `edge://extensions/`）。
2. 找到「清音 · 实时人声降噪」→ 点击「详情」。
3. 打开「允许在隐身模式下运行」。
4. 打开一个隐身窗口，固定并点击清音图标；标题下方会显示「隐身模式」。

`manifest.json` 已声明 `"incognito": "split"`，隐身上下文拥有独立的扩展实例。已通过 headless Edge 自动化验证：隐身窗口中 popup、offscreen、AudioWorklet 实时降噪均正常。

![隐身模式](docs/screenshot-incognito.png)

## 目录结构

```
ClearVoice/
├── extension/                     Chrome MV3 插件（加载这个目录）
│   ├── manifest.json
│   ├── popup.html/css/js          双模式弹窗 UI
│   ├── background.js              Service Worker：创建 offscreen、转发命令、获取标签页 streamId
│   ├── offscreen.html/js          实时音频图 / 录音 / 调用本地服务 / 结果与下载
│   ├── worklets/
│   │   ├── rt-denoise-worklet.js  实时降噪 AudioWorklet
│   │   └── recorder-worklet.js    录音采集 AudioWorklet
│   ├── lib/
│   │   ├── spectral-denoise.js    流式 STFT 降噪 DSP（可在 Node 中测试）
│   │   └── wav.js                 WAV 编码 / 归一化
│   └── icons/
├── service-go/                    本地服务的 Go 实现（默认发布）
│   ├── cmd/clearvoice-service/        入口：main、Windows 控制台代码页
│   ├── internal/denoise/              离线降噪算法（移植自 service/denoise_audio.py）、单元测试、对齐参考数据
│   ├── internal/server/               HTTP 接口、内嵌状态页
│   ├── vendor/                        依赖只有 FFT 库 gonum
│   └── build_exe.bat                  构建 Go 版 ClearVoiceService.exe
├── service/                       Python 版本地服务源码（可选，需要 Demucs 时从源码运行）
│   ├── app.py                     Flask HTTP API
│   ├── denoise_audio.py           离线降噪算法（Go 版的移植来源与对齐基准）
│   ├── requirements.txt
│   ├── build_exe.bat              用 PyInstaller 打包 Python 版（约 84 MB）
│   └── run_service_dev.bat        源码启动
├── ClearVoiceService.exe          构建产物（约 6 MB；不随仓库提交，见 Releases）
├── start-service.bat / stop-service.bat
├── docs/                          技术方案、测试报告、截图
├── test/                          自动化测试与素材
├── package.json                   仅用于 Node 测试的模块声明
└── README.md
```

## 工作原理

```
实时模式：
  当前标签页 ──tabCapture──┐
  麦克风 ────getUserMedia──┤
                          ▼
                 高通 80Hz → AudioWorklet（RNNoise 或 DD-Wiener）
                 → 音量 → 限幅 → 扬声器

录音模式：
  麦克风/标签页 → AudioWorklet 采集 → WAV
                → POST 127.0.0.1:8765/api/denoise
                → 深度降噪 WAV → 试听 / 下载
```

实时降噪默认使用 **RNNoise**（语音专用神经网络）：按 480 样本（10ms）分帧处理，非语音段会直接压到静音，语音段保留原始音色。RNNoise 自身有约 20ms 延迟，干湿混合时会把干声延迟 960 样本对齐，避免相位抵消。选择「低延迟」时改用内置的 decision-directed Wiener STFT（512 点 FFT / 128 hop，延迟约 8ms），噪声大时可能有轻微谱伪影。

录音模式调用的本地服务用 Go 实现，源码在 `service-go/`。降噪算法（`service-go/internal/denoise`）按 Python 版 `service/denoise_audio.py`（noisereduce 的非平稳谱门限）逐项移植；对齐测试用的参考数据由 Python 版生成，测试保证两者输出逐样本一致（最大偏差 1 个 16-bit 量化步长）。Python 版源码保留在 `service/`，需要 Demucs 人声分离时从源码运行。

### 引擎演进（v1.1.1 → v1.2.0）

- **v1.1.1** 修正谱减音乐噪声、2.8 kHz 提升放大噪声、压缩器降低信噪比的问题。
- **v1.2.0** 引入 RNNoise 作为默认实时引擎；移除实时链路里的 EQ/压缩/补偿，改由 RNNoise 直接处理语音频段；新增「人声优先 / 低延迟」引擎切换与干湿混合。
- 试听样本在 `samples/`：`test_noisy/{input,rnnoise,dsp}.wav`（TTS 人声 + 白噪声）。`acceptance/` 样本来自第三方视频，不随仓库发布，复现方法见 `samples/README.md`。

> 关于验收视频：该片段音轨经 Silero VAD 检测为 **0 秒语音**、ASR 无有效转写，属于音乐/环境声为主的音频，当前算法没有人声可保留。请提供有人声的时间段或另一段片源。

更详细的组件、消息协议与算法参数见 [docs/技术方案.md](docs/技术方案.md)。

## 使用说明

| 项目 | 说明 |
| --- | --- |
| 当前标签页 | 捕获当前活动标签页音频。浏览器内部页面（`chrome://`、扩展页等）不支持。 |
| 麦克风 | 实时监听麦克风并外放，请佩戴耳机；录音模式下可用于采集人声。 |
| 降噪引擎 | 人声优先（RNNoise，语音自然、延迟约 40–60ms）/ 低延迟（内置 DSP，约 10–20ms）。运行中不可切换，需停止后修改。 |
| 降噪强度 | 轻度 75% / 标准 95% / 强力 100% 湿声比例；越强噪声越少、自然底噪也越少。 |
| 人声增强 | 在所选强度上再提高语音隔离比例，适合会议、口播；关闭可保留更多环境感与音色。 |
| 输出音量 | 实时模式专用，0–150%。 |
| 关闭弹窗 | 实时降噪继续运行；录制模式不受影响。 |
| 时长上限 | 录音模式单次最长 15 分钟。 |
| 切换标签页 | 捕获绑定在启动时的标签页；切走不会中断，页面关闭或跳转会结束。 |
| 音画延迟 | 标签页捕获本身有链路延迟；如觉得不同步，切换「低延迟」引擎（约 10–20ms）。 |

## HTTP API（录音模式使用）

服务仅监听回环地址 `127.0.0.1:8765`。

### `GET /health`

```json
{"app":"清音 ClearVoice","demucs":false,"engine":"spectral","implementation":"go",
 "maxUploadMB":200,"noisereduce":false,"ok":true,"port":8765,
 "service":"ClearVoiceService","version":"1.0.0"}
```

### `POST /api/denoise`

`multipart/form-data`：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `file` | WAV 文件 | 必填，PCM WAV，≤ 200 MB |
| `strength` | `light` / `medium` / `strong` | 默认 `medium` |
| `vocalFocus` | `1` / `0` | 默认 `1` |
| `engine` | `auto` / `spectral` / `demucs` | 默认 `auto`。`demucs` 只有从源码运行的 Python 版服务（且已安装）才支持；Go 版一律按 `spectral` 处理 |

成功返回 `audio/wav`，并带 `X-Engine` / `X-Processing-Ms` / `X-Duration-Sec` / `X-Sample-Rate` 响应头。

```bash
curl -F "file=@recording.wav" -F "strength=medium" -F "vocalFocus=1" \
     http://127.0.0.1:8765/api/denoise -o denoised.wav
```

## 从源码运行与构建

### 构建 exe（Go）

`ClearVoiceService.exe` 用 Go 编译成单个文件，约 6 MB，运行时不需要 Python。需要 Go 1.25.9 或更新的版本（<https://go.dev/dl/>）。源码在 `service-go/`，唯一的依赖是 FFT 库 gonum，已放在 `service-go/vendor/`，构建不需要联网。

```bat
service-go\build_exe.bat
```

等价命令是在 `service-go` 目录执行 `go build -trimpath -buildvcs=false -ldflags="-s -w" -o ..\ClearVoiceService.exe ./cmd/clearvoice-service`。产物在仓库根目录。

### 用 Python 源码运行服务（可选）

```bat
cd service
python -m pip install -r requirements.txt
python app.py
```

或双击 `service\run_service_dev.bat`。HTTP 接口与 Go 版相同，另外支持下面「Demucs 人声分离」一节的 `engine=demucs`。

### 用 PyInstaller 打包 Python 版（可选）

```bat
service\build_exe.bat
```

脚本安装依赖与 PyInstaller，产物复制到产品根目录，约 84 MB。只在需要分发改过的 Python 版算法时使用；一般情况请用上面的 Go 版构建。

### 自动化测试

```bat
python -m pip install -r service\requirements-dev.txt
test\run_tests.bat
```

测试内容：

- `test/run_pipeline_test.py`：离线降噪三档效果（生成人声 + 白噪声 + 工频干扰样本）。
- `test/rt_denoise_test.mjs`：实时 STFT DSP 的离线流式验证（需 Node.js）。
- `test/e2e_extension.py`：headless Edge 假麦克风，验证实时降噪启动 / 调参 / 关闭弹窗继续 / 录音导出全链路。
- `test/incognito_test.py`：开启测试 profile 的隐身授权，在真实隐身上下文验证 popup 与实时降噪。
- `go test ./...`（在 `service-go` 目录执行）：Go 版本地服务的单元测试（需已安装 Go），其中 `TestParityWithPython` 用 Python 版的输出做逐样本对齐。
- `test/go_service_test.py`：启动真实的 `ClearVoiceService.exe`，通过 HTTP 把整套接口走一遍，并与 Python 版的输出比对。
- `test/make_go_golden.py`：重新生成对齐用的参考数据。只有 Python 版算法或依赖版本变化时才需要；`--check` 只校验不覆盖。

`test\run_tests.bat` 会按本机是否装有 Go、是否已构建 exe 来决定执行哪些步骤。

实测数据见 [docs/测试报告.md](docs/测试报告.md)。

### 可选：Demucs 人声分离

若需要从**音乐/伴奏**中剥离人声（而不只是去环境噪声）：

```bat
python -m pip install demucs soundfile
```

Go 版本地服务和 PyInstaller 打包的 Python 版都不包含 Demucs，`engine=demucs` 会按 `spectral` 处理。需要人声分离时，按上面「用 Python 源码运行服务」启动 Python 版，请求时传 `engine=demucs`。首次使用会下载模型，CPU 处理较慢。插件录音模式固定请求 `auto`，Python 版服务在安装 demucs 后会自动优先使用。

## 常见问题

| 现象 | 处理 |
| --- | --- |
| 实时开启后没声音 | 检查输出音量是否为 0；标签页是否仍在播放；尝试停止后重新开启。捕获期间标签页原声会被扩展接管。 |
| 当前标签页无法实时降噪 | 浏览器内部页面、扩展页面、部分 DRM 播放器不支持；切换到普通网页。 |
| 音画轻微不同步 | 实时链路有约 10–20ms 延迟，一般不可感知；对音画同步极敏感的片源可暂停实时降噪。 |
| 麦克风模式啸叫 | 必须佩戴耳机；不要用外放。 |
| 徽标显示「本地服务未连接」 | 只影响录音导出；实时降噪不受影响。需要深度降噪时双击 `start-service.bat`。 |
| 下载没有反应 | 会弹出「另存为」对话框；检查下载拦截。 |
| 杀毒软件误报 exe | Go 版是普通的原生程序，少见误报；如果用的是 PyInstaller 打包的 Python 版（`service\build_exe.bat`），单文件程序常见误报，可添加信任或改用 Go 版。 |
| 隐身模式不能用 | 需在扩展详情页打开「允许在隐身模式下运行」，浏览器不允许插件自行授权。 |
| 端口被占用 | 先运行 `stop-service.bat`；仍占用时用 `netstat -ano` 找到 8765 对应的 PID 并结束。 |
| 处理后仍觉得噪声明显/发闷 | 先对比 `samples/` 下的输入/RNNoise/DSP；人声优先更干净，低延迟更自然。仍不理想时切换强度或引擎，并反馈具体片源。 |
| 实时时视频看起来变慢/音画不同步 | 标签页捕获链路有固有延迟；切换到「低延迟」引擎可减少约 20ms。若是画面卡顿而非唇音不同步，请检查 CPU 占用。 |

## 权限与隐私

- `offscreen`：后台实时音频图 / 录音，生命周期独立于弹窗。
- `tabCapture` / `activeTab`：捕获当前标签页音频。
- `storage`：保存声源、设备、强度、音量与模式。
- `downloads`：保存录音处理结果。
- `host_permissions: http://127.0.0.1:8765/*`：调用本地离线服务。

实时音频完全在浏览器内处理，不发起网络请求；录音文件只发送到本机回环地址。插件不含统计、遥测或外部网络访问。服务端 CORS 为 `*`，但只绑定 `127.0.0.1`，局域网无法访问。

## 已验证环境

- Windows 11 + Microsoft Edge 158（Chromium 内核，headless 自动化）。
- 实时 DSP：Node 18 离线流式验证。
- 本地服务：Go 1.27.5 构建（要求 1.25.9 及以上），产物为约 6 MB 的单文件；降噪输出与 Python 版逐样本对齐。
- Python 版服务端：Windows Python 3.10、Flask 3、noisereduce 3.0.3。
- 隐身模式：真实隐身上下文（`Target.createBrowserContext`）验证通过。
- 插件使用标准 Manifest V3 API，要求 Chrome/Edge 116+。

尚未自动化覆盖：真实标签页音频捕获（需要真实工具栏点击授予 `activeTab`）、真实麦克风、真实 Chrome 浏览器、另存为对话框。建议按 [测试报告](docs/测试报告.md) 的手动清单验收一次。

## 版本

- v1.2.0 — 实时引擎升级为 RNNoise（语音专用），新增「人声优先 / 低延迟」切换、干湿混合，移除实时 EQ/压缩；新增试听样本。
- v1.1.1 — 修复实时降噪后“白噪声/不清晰感增加”：谱减改为 decision-directed Wiener，移除压缩器，降低临场提升，加入固定补偿与限幅。
- v1.1.0 — 新增在线实时降噪、实时音量/调参、关闭弹窗持续运行、隐身模式支持。
- v1.0.0 — 首次实现：MV3 插件、本地降噪服务 exe、录音导出与自动化测试。
