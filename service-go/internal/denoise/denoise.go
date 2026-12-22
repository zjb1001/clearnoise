package denoise

// 降噪主流程：读 WAV → 去直流 → 高通 → 非平稳谱门限 → （可选）人声频段处理
// → 软噪声门 → 淡入淡出 → 峰值归一化 → 写 16-bit WAV。
// 与 Python 版 service/denoise_audio.py 的 process_wav 一一对应。

import (
	"math"
	"sort"
)

// ProcessResult 对应 Python 的 ProcessResult。
type ProcessResult struct {
	WAVBytes    []byte
	Engine      string  // Go 版恒为 "spectral"（没有 Demucs）
	DurationSec float64 // 保留 3 位小数的输出时长（秒）
	SampleRate  int
	InputPeak   float64
	OutputPeak  float64
}

// UserError 表示请求本身无效，对应 Python 版抛出的 ValueError。
// 服务端应回 HTTP 400，并把 Msg 原样放进 JSON 的 error 字段。
type UserError struct{ Msg string }

func (e *UserError) Error() string { return e.Msg }

// strengthProps 降噪强度对应的比例（谱门限的 prop_decrease）
var strengthProps = map[string]float64{
	"light":  0.65,
	"medium": 0.85,
	"strong": 0.95,
}

// softGateAttens 软噪声门的最大衰减（dB），未知的强度按 medium 处理
var softGateAttens = map[string]float64{
	"light":  -6.0,
	"medium": -12.0,
	"strong": -18.0,
}

// ProcessWAV 对应 Python 的 process_wav(data, strength, vocal_focus, engine)。
//   - strength 不是 light/medium/strong 时按 medium 处理；
//   - Go 版没有 Demucs，engine 为 "demucs" 时照 Python 版「未安装 demucs」的路径
//     落回 spectral（音频处理路径与 auto 完全相同，engine 参数只影响不到任何分支）；
//   - 音频太短、WAV 无法解析时返回 *UserError。
func ProcessWAV(data []byte, strength string, vocalFocus bool, engine string) (*ProcessResult, error) {
	prop, ok := strengthProps[strength]
	if !ok {
		strength = "medium"
		prop = strengthProps[strength]
	}

	y, sr, err := readWAV(data)
	if err != nil {
		return nil, err
	}
	data = nil // 输入已解码进 y，尽早解除对 WAV 字节的引用，降低处理期间峰值内存

	inputPeak := 0.0
	for _, v := range y {
		if a := math.Abs(v); a > inputPeak {
			inputPeak = a
		}
	}
	if len(y) < int(0.05*float64(sr)) {
		return nil, &UserError{Msg: "音频太短（少于 50ms）"}
	}

	// 去直流
	mean := 0.0
	for _, v := range y {
		mean += v
	}
	mean /= float64(len(y))
	for i := range y {
		y[i] -= mean
	}

	// 低频轰鸣 / 桌面震动
	y = butterworth(y, sr, 75, true)

	y = spectralGate(y, sr, prop, defaultChunkSize, defaultChunkPadding)

	if vocalFocus {
		// 收掉高频嘶声，保留人声清晰度
		if sr > 19000 {
			y = butterworth(y, sr, 12000, false)
		}
		y = peakingEQ(y, sr, 2500, 1.0, 1.0)
		y = peakingEQ(y, sr, 380, 1.0, 0.9)
	}

	y = softGate(y, sr, strength)
	y = fade(y, sr)
	y, outputPeak := normalize(y)

	return &ProcessResult{
		WAVBytes:    writeWAV(y, sr),
		Engine:      "spectral",
		DurationSec: math.Round(float64(len(y))/float64(sr)*1000) / 1000,
		SampleRate:  sr,
		InputPeak:   inputPeak,
		OutputPeak:  outputPeak,
	}, nil
}

// softGate 按帧估计噪声底，对底噪做平滑衰减（最多 -18dB），避免切断人声起音，
// 原地写回 y 并返回 y 本身：调用方交出切片的所有权。
// 对应 Python 版的 _soft_gate。
func softGate(y []float64, sr int, strength string) []float64 {
	frame := int(0.02 * float64(sr))
	if frame < 1 {
		frame = 1
	}
	// 末尾不足一帧按补零算（求和不受影响，均值按整帧长度除）
	count := (len(y) + frame - 1) / frame
	rms := make([]float64, count)
	for k := 0; k < count; k++ {
		end := (k + 1) * frame
		if end > len(y) {
			end = len(y)
		}
		sum := 0.0
		for _, v := range y[k*frame : end] {
			sum += v * v
		}
		rms[k] = math.Sqrt(sum/float64(frame) + 1e-12)
	}
	levels := make([]float64, count)
	for k, r := range rms {
		levels[k] = 20 * math.Log10(r+1e-9)
	}

	sorted := append([]float64(nil), levels...)
	sort.Float64s(sorted)
	floorDb := percentile(sorted, 0.20)
	if floorDb < -55.0 {
		return y // 已经很安静，无需门限
	}
	ceilingDb := percentile(sorted, 0.90)
	if ceilingDb-floorDb < 6.0 {
		return y // 动态范围过小说明全是噪声或全是人声，跳过
	}

	openDb := floorDb + 14.0
	closeDb := floorDb + 7.0
	maxAtten, ok := softGateAttens[strength]
	if !ok {
		maxAtten = -12.0
	}

	// smoothstep：低于 closeDb 全衰减、高于 openDb 全放开，中间平滑过渡
	denom := openDb - closeDb
	if denom < 1e-6 {
		denom = 1e-6
	}
	target := make([]float64, count)
	for k, lv := range levels {
		t := (lv - closeDb) / denom
		if t < 0 {
			t = 0
		} else if t > 1 {
			t = 1
		}
		target[k] = maxAtten * (1 - t*t*(3-2*t))
	}

	// 起音快、释放慢的一阶平滑
	attack := 1 - math.Exp(-1/math.Max(1, (0.005*float64(sr))/float64(frame)))
	release := 1 - math.Exp(-1/math.Max(1, (0.12*float64(sr))/float64(frame)))
	smoothed := make([]float64, count)
	current := target[0]
	for k, value := range target {
		coeff := release
		if value > current {
			coeff = attack
		}
		current += coeff * (value - current)
		smoothed[k] = current
	}

	gains := make([]float64, count)
	centers := make([]float64, count)
	for k := 0; k < count; k++ {
		gains[k] = math.Pow(10, smoothed[k]/20)
		centers[k] = float64(k*frame) + float64(frame)/2
	}

	// 帧中心增益逐样本线性插值（两端外侧取端点值，同 np.interp），原地写回 y
	seg := 0
	for i := range y {
		x := float64(i)
		for seg < count-2 && x > centers[seg+1] {
			seg++
		}
		g := gains[count-1]
		if x <= centers[0] {
			g = gains[0]
		} else if x < centers[count-1] {
			frac := (x - centers[seg]) / (centers[seg+1] - centers[seg])
			g = gains[seg] + frac*(gains[seg+1]-gains[seg])
		}
		y[i] *= g
	}
	return y
}

// percentile 在已排序数据上做线性插值的分位数，与 np.percentile 默认方法一致：
// 下标 q*(n-1)，落在相邻两个排序值之间时线性插值。
func percentile(sorted []float64, q float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	idx := q * float64(n-1)
	lo := int(idx)
	if lo >= n-1 {
		return sorted[n-1]
	}
	frac := idx - float64(lo)
	return sorted[lo] + frac*(sorted[lo+1]-sorted[lo])
}

// fade 首尾各 6ms 线性淡入淡出，消除首尾爆音。对应 Python 版的 _fade。
func fade(y []float64, sr int) []float64 {
	n := int(float64(sr) * 0.006)
	if half := len(y) / 2; half < n {
		n = half
	}
	if n <= 1 {
		return y
	}
	for i := 0; i < n; i++ {
		ramp := float64(i) / float64(n-1)
		y[i] *= ramp
		y[len(y)-1-i] *= ramp
	}
	return y
}

// minPeak 归一化下限：峰值低于此值视为静音，不做放大
const minPeak = 1e-5

// normalize 峰值归一化到 0.89，最大增益 12dB，原地写回 y 并返回 y 与输出峰值。
// 对应 Python 版的 _normalize。
func normalize(y []float64) ([]float64, float64) {
	peak := 0.0
	for _, v := range y {
		if a := math.Abs(v); a > peak {
			peak = a
		}
	}
	if peak < minPeak {
		return y, 0.0
	}
	gain := math.Min(0.89/peak, math.Pow(10, 12.0/20))
	outputPeak := 0.0
	for i, v := range y {
		y[i] = v * gain
		if a := math.Abs(y[i]); a > outputPeak {
			outputPeak = a
		}
	}
	return y, outputPeak
}
