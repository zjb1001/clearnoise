# 试听对比样本

## test_noisy/

TTS 英语人声 + 白噪声 + 50/150 Hz 工频干扰，48 kHz。

- `input.wav`：原始含噪
- `rnnoise.wav`：RNNoise 100% 湿声（插件默认引擎，标准档开启人声增强约为 95%）
- `dsp.wav`：低延迟 DD-Wiener（标准档，含 80 Hz 高通）

## acceptance/

来自验收视频 `https://www.youtube.com/shorts/noMgfN1jKVs` 的原始音轨（饭局现场，33.3s）。

- `input.wav`：原始音轨
- `rnnoise.wav`：RNNoise 输出（大部分被判定为非语音，接近静音）
- `rnnoise_norm.wav`：RNNoise 输出峰值归一化，便于试听
- `dsp.wav`：低延迟 DD-Wiener 输出

> 该音轨经 Silero VAD 检测为 0 秒语音、ASR 无有效转写；频谱以音乐/节拍/掌声为主。
> 因此它不包含可恢复的清晰人声，无法作为“剥离人声”的验收样本。
> 请提供有人声的时间段或另一段含清晰人声的片源。

`acceptance/` 下的音频来自第三方视频，不随仓库发布。需要时按 `test/youtube/README.md` 提取
`test/youtube/acceptance_mono.wav`，再运行 `node test/make_samples.mjs` 生成。
