package denoise

// 主流程测试：错误分支、强度归一、engine 回落、输出形状，
// 以及与 Python 版（testdata/ 参考数据）的逐样本对齐。

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
)

// decodePCM16 从 WAV 字节里取出 16-bit 样本与采样率，用于对齐比较（LSB 精度）
func decodePCM16(data []byte) ([]int16, int, error) {
	if len(data) < 12 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return nil, 0, errors.New("不是 WAV 文件")
	}
	var (
		sr   int
		raw  []byte
		hasD bool
	)
	pos := 12
	for pos+8 <= len(data) {
		id := string(data[pos : pos+4])
		size := int(binary.LittleEndian.Uint32(data[pos+4 : pos+8]))
		if pos+8+size > len(data) {
			return nil, 0, errors.New("块越界")
		}
		switch id {
		case "fmt ":
			sr = int(binary.LittleEndian.Uint32(data[pos+12 : pos+16]))
		case "data":
			raw = data[pos+8 : pos+8+size]
			hasD = true
		}
		pos += 8 + size
		if size%2 == 1 {
			pos++
		}
	}
	if !hasD {
		return nil, 0, errors.New("缺 data 块")
	}
	n := len(raw) / 2
	out := make([]int16, n)
	for i := range out {
		out[i] = int16(binary.LittleEndian.Uint16(raw[2*i:]))
	}
	return out, sr, nil
}

// testSignal 生成确定性的「人声 + 噪声」测试信号
func testSignal(sr int, seconds float64) []float64 {
	n := int(seconds * float64(sr))
	rng := fixedRand(42)
	y := make([]float64, n)
	for i := range y {
		t := float64(i) / float64(sr)
		y[i] = 0.25*math.Sin(2*math.Pi*220*t) +
			0.08*math.Sin(2*math.Pi*1500*t) +
			0.05*rng.NormFloat64()
	}
	return y
}

func TestProcessWAVTooShort(t *testing.T) {
	data := writeWAV(make([]float64, 1000), 48000) // 1000 < int(0.05*48000)
	_, err := ProcessWAV(data, "medium", false, "auto")
	wantUserError(t, err, "音频太短（少于 50ms）")

	// 恰好等于下限不算太短
	border := writeWAV(make([]float64, int(0.05*48000)), 48000)
	res, err := ProcessWAV(border, "medium", false, "auto")
	if err != nil {
		t.Fatalf("下限长度音频不应报错: %v", err)
	}
	if res.SampleRate != 48000 {
		t.Fatalf("采样率不符: %d", res.SampleRate)
	}
}

func TestProcessWAVUnparsable(t *testing.T) {
	_, err := ProcessWAV([]byte("not a wav"), "medium", false, "auto")
	wantUserError(t, err, "不是有效的 WAV 文件")
}

func TestProcessWAVUnknownStrengthUsesMedium(t *testing.T) {
	data := writeWAV(testSignal(48000, 1), 48000)
	a, err := ProcessWAV(data, "bogus", false, "auto")
	if err != nil {
		t.Fatalf("ProcessWAV 失败: %v", err)
	}
	b, err := ProcessWAV(data, "medium", false, "auto")
	if err != nil {
		t.Fatalf("ProcessWAV 失败: %v", err)
	}
	if !bytes.Equal(a.WAVBytes, b.WAVBytes) {
		t.Fatal("未知强度应按 medium 处理，输出不一致")
	}
	if a.DurationSec != b.DurationSec || a.OutputPeak != b.OutputPeak {
		t.Fatal("未知强度与 medium 的元数据不一致")
	}
}

func TestProcessWAVDemucsFallsBackToSpectral(t *testing.T) {
	data := writeWAV(testSignal(48000, 1), 48000)
	auto, err := ProcessWAV(data, "medium", false, "auto")
	if err != nil {
		t.Fatalf("ProcessWAV 失败: %v", err)
	}
	demucs, err := ProcessWAV(data, "medium", false, "demucs")
	if err != nil {
		t.Fatalf("ProcessWAV 失败: %v", err)
	}
	if demucs.Engine != "spectral" {
		t.Fatalf("engine=demucs 应回落到 spectral: got %q", demucs.Engine)
	}
	if !bytes.Equal(auto.WAVBytes, demucs.WAVBytes) {
		t.Fatal("demucs 回落路径的音频输出应与 auto 完全一致")
	}
}

func TestProcessWAVBasicShape(t *testing.T) {
	const sr = 48000
	for _, vocalFocus := range []bool{false, true} {
		name := fmt.Sprintf("vocalFocus=%v", vocalFocus)
		t.Run(name, func(t *testing.T) {
			in := testSignal(sr, 1)
			data := writeWAV(in, sr)
			res, err := ProcessWAV(data, "strong", vocalFocus, "auto")
			if err != nil {
				t.Fatalf("ProcessWAV 失败: %v", err)
			}
			if res.Engine != "spectral" {
				t.Errorf("Engine 应为 spectral: got %q", res.Engine)
			}
			if res.SampleRate != sr {
				t.Errorf("采样率不符: got %d want %d", res.SampleRate, sr)
			}
			if res.DurationSec != 1 {
				t.Errorf("时长不符: got %v want 1", res.DurationSec)
			}
			got, outSR, err := decodePCM16(res.WAVBytes)
			if err != nil {
				t.Fatalf("解码输出失败: %v", err)
			}
			if outSR != sr || len(got) != len(in) {
				t.Fatalf("输出形状不符: sr=%d len=%d want len=%d", outSR, len(got), len(in))
			}
			// 输入峰值按 16-bit 解码后的实际输入算（经过一次量化）；输出峰值在归一化上限内
			inPCM, _, err := decodePCM16(data)
			if err != nil {
				t.Fatalf("解码输入失败: %v", err)
			}
			inPeak := 0.0
			for _, s := range inPCM {
				if a := math.Abs(float64(s)) / 32768.0; a > inPeak {
					inPeak = a
				}
			}
			if res.InputPeak != inPeak {
				t.Errorf("InputPeak 不符: got %v want %v", res.InputPeak, inPeak)
			}
			if res.OutputPeak <= 0 || res.OutputPeak > 0.891 {
				t.Errorf("OutputPeak 异常: %v", res.OutputPeak)
			}
		})
	}
}

func TestProcessWAVSampleRates(t *testing.T) {
	// 覆盖 22.05k（12k 低通被钳位）与 16k（不走低通分支）两条路径
	for _, sr := range []int{22050, 16000} {
		t.Run(fmt.Sprintf("sr=%d", sr), func(t *testing.T) {
			data := writeWAV(testSignal(sr, 1), sr)
			res, err := ProcessWAV(data, "medium", true, "auto")
			if err != nil {
				t.Fatalf("ProcessWAV 失败: %v", err)
			}
			if res.SampleRate != sr || res.DurationSec != 1 {
				t.Fatalf("元数据不符: sr=%d dur=%v", res.SampleRate, res.DurationSec)
			}
			got, _, err := decodePCM16(res.WAVBytes)
			if err != nil {
				t.Fatalf("解码输出失败: %v", err)
			}
			if len(got) != sr {
				t.Fatalf("输出长度不符: got %d want %d", len(got), sr)
			}
		})
	}
}

// ---------------- 软噪声门 ----------------

// 底噪远低于 -55dB 时应原样返回，一个样本都不动
func TestSoftGateQuietInputUnchanged(t *testing.T) {
	y := make([]float64, 48000)
	for i := range y {
		y[i] = 1e-6 * math.Sin(2*math.Pi*220*float64(i)/48000)
	}
	src := append([]float64(nil), y...) // softGate 原地处理，先留一份输入作对照
	got := softGate(y, 48000, "medium")
	if len(got) != len(src) {
		t.Fatalf("输出长度不符: got %d want %d", len(got), len(src))
	}
	for i := range src {
		if got[i] != src[i] {
			t.Fatalf("安静输入应原样返回: 样本 %d got %v want %v", i, got[i], src[i])
		}
	}
}

// 各帧响度几乎相同（动态范围不足 6dB）时应原样返回
func TestSoftGateLowDynamicRangeUnchanged(t *testing.T) {
	y := make([]float64, 48000) // 50 个整帧
	for i := range y {
		v := 0.3
		if i%2 == 1 {
			v = -0.3
		}
		y[i] = v
	}
	src := append([]float64(nil), y...) // softGate 原地处理，先留一份输入作对照
	got := softGate(y, 48000, "medium")
	for i := range src {
		if got[i] != src[i] {
			t.Fatalf("动态范围不足时应原样返回: 样本 %d got %v want %v", i, got[i], src[i])
		}
	}
}

// 起音快、释放慢：响段第一帧中心的增益应已大幅回升（接近全开），
// 而响段结束后的第一帧中心只轻微回落（远未衰减到位）。
// 用整帧同幅度的方波构造已知帧电平：安静帧 0.18（约 -14.9dB）、响帧 0.9（约 -0.9dB），
// floor=-14.9、ceiling=-0.9、open=-0.89，响帧恰好在门限之上、安静帧在门限之下。
func TestSoftGateAttackFasterThanRelease(t *testing.T) {
	const sr = 48000
	frame := int(0.02 * sr) // 960
	const quietAmp, loudAmp = 0.18, 0.9
	const loudFrom, loudTo = 20, 40 // 帧 [20,40) 为响段
	y := make([]float64, 60*frame)
	for k := 0; k < 60; k++ {
		amp := quietAmp
		if k >= loudFrom && k < loudTo {
			amp = loudAmp
		}
		for i := 0; i < frame; i++ {
			v := amp
			if i%2 == 1 {
				v = -amp
			}
			y[k*frame+i] = v
		}
	}

	src := append([]float64(nil), y...) // softGate 原地处理，先留一份输入算增益
	out := softGate(y, sr, "medium")
	gainDbAt := func(idx int) float64 {
		if src[idx] == 0 {
			return 0
		}
		return 20 * math.Log10(math.Abs(out[idx]/src[idx]))
	}
	center := func(k int) int { return k*frame + frame/2 } // 帧中心恰为增益插值节点

	for i, v := range out {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			t.Fatalf("输出出现 NaN/Inf: 样本 %d", i)
		}
	}

	quietSteady := gainDbAt(center(10)) // 安静段稳态，应接近 maxAtten -12dB
	if quietSteady > -10.5 {
		t.Fatalf("安静段稳态增益 %v dB，门限未生效（期望接近 -12dB）", quietSteady)
	}
	attackMove := gainDbAt(center(loudFrom)) - quietSteady // 起音一帧内的回升幅度，期望约 7.6dB
	if attackMove < 6 {
		t.Errorf("起音不够快: 第一响帧中心增益 %v dB，一帧内只回升 %v dB（期望 > 6dB）",
			gainDbAt(center(loudFrom)), attackMove)
	}
	releaseMove := math.Abs(gainDbAt(center(loudTo))) // 释放一帧内的回落幅度，期望约 1.8dB
	if releaseMove > 3 {
		t.Errorf("释放偏快: 响段结束第一帧中心增益 %v dB，一帧内回落 %v dB（期望 < 3dB）",
			gainDbAt(center(loudTo)), releaseMove)
	}
	if attackMove <= releaseMove+3 {
		t.Errorf("应起音快、释放慢: 起音回升 %v dB vs 释放回落 %v dB", attackMove, releaseMove)
	}
}

// ---------------- 淡入淡出 ----------------

// 长度不足（首尾斜坡不足 2 个样本）时应原样返回
func TestFadeShortAudioUnchanged(t *testing.T) {
	for _, n := range []int{0, 1, 2, 3} {
		y := append([]float64(nil), []float64{0.5, -0.5, 0.25}[:n]...)
		got := fade(y, 48000)
		if len(got) != n {
			t.Fatalf("len=%d 输出长度不符: got %d", n, len(got))
		}
		for i := range y {
			if got[i] != y[i] {
				t.Fatalf("len=%d 短音频应原样返回: 样本 %d got %v want %v", n, i, got[i], y[i])
			}
		}
	}
}

// 正常长度时首尾各 6ms 线性斜坡：端点为 0、斜坡内线性、中段不受影响
func TestFadeRampShape(t *testing.T) {
	const sr = 48000
	y := make([]float64, sr) // 1 秒
	for i := range y {
		y[i] = 0.5
	}
	got := fade(y, sr)
	n := int(float64(sr) * 0.006) // 288
	if n <= 1 {
		t.Fatalf("测试前提不成立: 斜坡长度 %d", n)
	}
	if got[0] != 0 || got[len(got)-1] != 0 {
		t.Fatalf("首尾样本应为 0: got[0]=%v got[-1]=%v", got[0], got[len(got)-1])
	}
	for i := 1; i < n; i++ {
		want := 0.5 * float64(i) / float64(n-1)
		if got[i] != want {
			t.Fatalf("淡入斜坡 样本 %d: got %v want %v", i, got[i], want)
		}
		if got[len(got)-1-i] != want {
			t.Fatalf("淡出斜坡 样本 %d: got %v want %v", len(got)-1-i, got[len(got)-1-i], want)
		}
	}
	if got[sr/2] != 0.5 {
		t.Fatalf("中段不应被改动: got %v want 0.5", got[sr/2])
	}
}

// ---------------- 归一化 ----------------

// 峰值低于 1e-5 视为静音：不放大，OutputPeak 为 0
func TestNormalizeSilenceUntouched(t *testing.T) {
	y := []float64{4e-6, -4e-6, 0}
	src := append([]float64(nil), y...) // normalize 原地处理，先留一份输入作对照
	got, peak := normalize(y)
	if peak != 0 {
		t.Errorf("静音输入 OutputPeak = %v, 期望 0", peak)
	}
	for i := range src {
		if got[i] != src[i] {
			t.Errorf("静音输入不应被放大: 样本 %d got %v want %v", i, got[i], src[i])
		}
	}
}

// 峰值高于目标时缩到 0.89；增益需要超过 12dB 时被钳在上限
func TestNormalizeGainCapAndTarget(t *testing.T) {
	cases := []struct {
		name     string
		in       []float64
		wantPeak float64
	}{
		{"峰值高于目标", []float64{2, -2, 1}, 0.89},
		{"增益触及 12dB 上限", []float64{0.05, -0.05, 0.01}, 0.05 * math.Pow(10, 12.0/20)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// normalize 原地处理，喂一份输入副本，断言仍对原始输入做
			in := append([]float64(nil), tc.in...)
			got, peak := normalize(in)
			if len(got) != len(tc.in) {
				t.Fatalf("输出长度不符: got %d want %d", len(got), len(tc.in))
			}
			if math.Abs(peak-tc.wantPeak) > 1e-9 {
				t.Errorf("OutputPeak = %v, 期望 %v", peak, tc.wantPeak)
			}
			gain := got[0] / tc.in[0]
			for i := range tc.in {
				if math.Abs(got[i]-tc.in[i]*gain) > 1e-12 {
					t.Errorf("样本 %d 未按同一增益缩放: got %v want %v", i, got[i], tc.in[i]*gain)
				}
			}
		})
	}
}

// TestParityWithPython 是验收核心：testdata/ 里的输入跑 Go 版，
// 与 Python 版的参考输出逐样本比较（单位：16-bit LSB）。
func TestParityWithPython(t *testing.T) {
	cases := []struct {
		name, strength     string
		refSuffix          string // 参考输出文件名的额外后缀（如 "_vfoff"）
		chunkSize, padding int
		vocalFocus         bool
	}{
		{"parity_48k", "light", "", 600000, 30000, true},
		{"parity_48k", "medium", "", 600000, 30000, true},
		{"parity_48k", "strong", "", 600000, 30000, true},
		{"parity_22050", "medium", "", 600000, 30000, true},
		{"parity_16k", "medium", "", 600000, 30000, true},
		{"parity_chunked", "medium", "", 30000, 30000, true},     // 多分块路径
		{"parity_8bit", "medium", "", 600000, 30000, true},       // 8-bit 无符号 PCM 解码
		{"parity_24bit", "medium", "", 600000, 30000, true},      // 24-bit PCM 解码
		{"parity_32bit", "medium", "", 600000, 30000, true},      // 32-bit PCM 解码
		{"parity_stereo", "medium", "", 600000, 30000, true},     // 立体声降混
		{"parity_48k", "medium", "_vfoff", 600000, 30000, false}, // vocalFocus=false
	}
	for _, tc := range cases {
		t.Run(tc.name+"/"+tc.strength+tc.refSuffix, func(t *testing.T) {
			input, err := os.ReadFile(filepath.Join("testdata", tc.name+".wav"))
			if err != nil {
				t.Fatalf("读取输入失败: %v", err)
			}
			refData, err := os.ReadFile(filepath.Join("testdata", tc.name+"_"+tc.strength+tc.refSuffix+".wav"))
			if err != nil {
				t.Fatalf("读取参考输出失败: %v", err)
			}
			ref, refSR, err := decodePCM16(refData)
			if err != nil {
				t.Fatalf("解码参考失败: %v", err)
			}

			// 对齐测试需要指定分块参数（生产默认 600000/30000）
			oldChunk, oldPad := defaultChunkSize, defaultChunkPadding
			defaultChunkSize, defaultChunkPadding = tc.chunkSize, tc.padding
			defer func() { defaultChunkSize, defaultChunkPadding = oldChunk, oldPad }()

			res, err := ProcessWAV(input, tc.strength, tc.vocalFocus, "auto")
			if err != nil {
				t.Fatalf("ProcessWAV 失败: %v", err)
			}
			got, gotSR, err := decodePCM16(res.WAVBytes)
			if err != nil {
				t.Fatalf("解码输出失败: %v", err)
			}
			if gotSR != refSR {
				t.Fatalf("采样率不符: got %d want %d", gotSR, refSR)
			}
			if len(got) != len(ref) {
				t.Fatalf("输出长度不符: got %d want %d", len(got), len(ref))
			}
			maxDiff, sumSq := 0, 0.0
			for i := range got {
				d := int(got[i]) - int(ref[i])
				if d < 0 {
					d = -d
				}
				if d > maxDiff {
					maxDiff = d
				}
				sumSq += float64(d) * float64(d)
			}
			rms := math.Sqrt(sumSq / float64(len(got)))
			t.Logf("max|diff|=%d LSB, RMS=%.3f LSB", maxDiff, rms)
			if maxDiff > 2 {
				t.Errorf("max|diff|=%d 超过 2 LSB", maxDiff)
			}
			if rms > 0.35 {
				t.Errorf("RMS=%.3f 超过 0.35 LSB", rms)
			}
		})
	}
}
