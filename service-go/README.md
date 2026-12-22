# 清音本地降噪服务（Go 版）

`service/` 里 Python 版本地服务的 Go 实现，替代 PyInstaller 打包，
对扩展暴露的 HTTP 接口与 Python 版完全相同：浏览器扩展把录音 WAV POST 到
`http://127.0.0.1:8765/api/denoise`，本服务离线降噪后返回 WAV。

## 目录

- `cmd/clearvoice-service/`：入口（package main）。读端口环境变量、打印横幅、
  只绑定 127.0.0.1 并启动 HTTP 服务；Windows 控制台 UTF-8 代码页切换也在这里。
- `internal/denoise/`：降噪算法（WAV 读写、Butterworth/peaking EQ、非平稳谱门限），
  与 Python 版 `service/denoise_audio.py` 逐样本对齐；对齐参考数据在同目录 `testdata/`。
- `internal/server/`：HTTP 层。路由、CORS、上传大小与并发限制、访问日志、内嵌状态页。

## 构建

需要 Go 1.25.9+。在本目录运行 `build_exe.bat`，产物 `ClearVoiceService.exe`
放到仓库根目录（`start-service.bat` 与扩展测试都从根目录找它）。

## 测试

在本目录执行 `go test ./...`。其中与 Python 版的逐样本对齐测试
（`internal/denoise` 的 `TestParityWithPython`）使用 `internal/denoise/testdata/`
里的参考数据，由仓库的 `test/make_go_golden.py` 从 Python 版生成，不要手工改动。
长录音峰值内存回归测试 `TestProcessWAVPeakMemory` 跑十几秒、占几百 MB 内存，
默认跳过，设 `CLEARVOICE_MEM_TEST=1` 才运行（峰值超 1000 MB 判失败）。
