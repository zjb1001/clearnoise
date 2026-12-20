# 验收视频调查

目标：https://www.youtube.com/shorts/noMgfN1jKVs （33.3s，饭局现场）

## 复现

```bash
python3 -m yt_dlp --no-playlist -f bestaudio -o noMgfN1jKVs.webm "https://www.youtube.com/shorts/noMgfN1jKVs"
ffmpeg -i noMgfN1jKVs.webm -ar 48000 -ac 1 acceptance_mono.wav
```

## 结论

- Silero VAD（faster-whisper small）：原声检测到 **0.0s 语音**。
- ASR：只产生幻觉文本「字幕by索兰娅」。
- 频谱：以规律宽带脉冲（节拍/掌声）和低频音乐谐波为主，缺少语音共振峰。
- RNNoise 对“高 VAD 帧”也衰减约 19.5 dB，说明这些帧更像音乐/环境声而非近场语音。

该音轨没有可恢复的清晰人声，不能作为“剥离人声”的验收样本。
`samples/acceptance/` 中提供了原始与两种处理输出供试听。

`acceptance_mono.wav` 是原始音轨的单声道 48k 版本；`spectrogram2.png` 与 `zoom_5_12s.png` 是频谱证据。

音轨来自第三方视频：`acceptance_mono.wav` 与抓取元数据 `meta.json` 不随仓库提交，按上面的命令自行提取。
