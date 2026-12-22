package denoise

// 谱门限测试：三角核、平滑半径折算、正反向一阶平滑初值、静音输入、
// 以及分块拼装的不丢不重（用假单块函数验证）。

import (
	"math"
	"math/rand"
	"testing"
)

func TestTriKernel(t *testing.T) {
	k1 := triKernel(1)
	want1 := []float64{0.5, 1, 0.5}
	if len(k1) != len(want1) {
		t.Fatalf("n=1 核长度不符: got %d want %d", len(k1), len(want1))
	}
	for i := range want1 {
		if k1[i] != want1[i] {
			t.Fatalf("n=1 核[%d]: got %v want %v", i, k1[i], want1[i])
		}
	}

	k4 := triKernel(4)
	if len(k4) != 9 {
		t.Fatalf("n=4 核长度不符: got %d want 9", len(k4))
	}
	for i := range k4 {
		if k4[i] != k4[len(k4)-1-i] {
			t.Fatalf("n=4 核不对称: [%d]=%v [%d]=%v", i, k4[i], len(k4)-1-i, k4[len(k4)-1-i])
		}
	}
	// 两端为 1/(n+1)，中心为 1
	if k4[0] != 1.0/5.0 || k4[8] != 1.0/5.0 {
		t.Fatalf("n=4 核两端应为 1/5: %v %v", k4[0], k4[8])
	}
	if k4[4] != 1 {
		t.Fatalf("n=4 核中心应为 1: %v", k4[4])
	}
}

func TestMaskSmoothTaps(t *testing.T) {
	cases := []struct {
		sr                   int
		nGradFreq, nGradTime int
	}{
		{48000, 4, 11},
		{22050, 9, 5},
		{16000, 12, 3},
		{8000, 25, 1}, // 时间方向为 1 时频率方向仍平滑
	}
	for _, tc := range cases {
		nf, nt := maskSmoothTaps(tc.sr)
		if nf != tc.nGradFreq || nt != tc.nGradTime {
			t.Errorf("sr=%d: got (%d,%d) want (%d,%d)", tc.sr, nf, nt, tc.nGradFreq, tc.nGradTime)
		}
	}
}

func TestOnePoleFiltfilt(t *testing.T) {
	const b = 0.25
	// 常量输入：正反两遍后应保持常量（稳态）
	constIn := []float64{1, 1, 1, 1}
	out := make([]float64, len(constIn))
	onePoleFiltfiltInto(constIn, out, b)
	for i, v := range out {
		if v != 1 {
			t.Fatalf("常量输入输出应为 1: out[%d]=%v", i, v)
		}
	}

	// 单脉冲输入，手工推演的正反向结果（正向初值取 v[0]，反向初值取正向末值）
	spike := []float64{1, 0, 0, 0}
	onePoleFiltfiltInto(spike, out, b)
	want := []float64{0.647705078125, 0.5302734375, 0.45703125, 0.421875}
	for i := range want {
		if math.Abs(out[i]-want[i]) > 1e-12 {
			t.Fatalf("脉冲响应[%d]: got %v want %v", i, out[i], want[i])
		}
	}
}

func TestSpectralGateChunkSilence(t *testing.T) {
	out := spectralGateChunk(make([]float64, 8192), 48000, 0.85)
	if len(out) != 8192 {
		t.Fatalf("输出长度不符: got %d want 8192", len(out))
	}
	for i, v := range out {
		if v != 0 {
			t.Fatalf("静音输入输出应为 0: out[%d]=%v", i, v)
		}
		if math.IsNaN(v) || math.IsInf(v, 0) {
			t.Fatalf("静音输入输出出现 NaN/Inf: out[%d]=%v", i, v)
		}
	}
}

// 极短输入凑不满「首尾 512 点补零 + 一帧重叠」的输出区间：nseg=1 时
// 整块输出为 0（对应 Python 版 len(xp) 太短的静音分支），且无 NaN。
// 255 = 恰好仍只有一帧的上限；256 起就会进入两帧重叠的正常路径。
func TestSpectralGateChunkTinyInput(t *testing.T) {
	for _, n := range []int{1, 100, 255} {
		x := make([]float64, n)
		for i := range x {
			x[i] = float64(i+1) * 0.01
		}
		out := spectralGateChunk(x, 48000, 0.85)
		if len(out) != n {
			t.Fatalf("n=%d 输出长度不符: got %d want %d", n, len(out), n)
		}
		for i, v := range out {
			if v != 0 {
				t.Fatalf("n=%d 极短输入输出应为 0: out[%d]=%v", n, i, v)
			}
			if math.IsNaN(v) || math.IsInf(v, 0) {
				t.Fatalf("n=%d 输出出现 NaN/Inf: out[%d]=%v", n, i, v)
			}
		}
	}
	if out := spectralGateChunk(nil, 48000, 0.85); len(out) != 0 {
		t.Fatalf("空输入输出长度不符: got %d want 0", len(out))
	}
}

func TestSpectralGateChunkAttenuatesSteadyNoise(t *testing.T) {
	// 稳态噪声（每个频点都贴近其时间平滑值）应被按 prop 比例衰减，且不产生 NaN
	rms := func(x []float64) float64 {
		s := 0.0
		for _, v := range x {
			s += v * v
		}
		return math.Sqrt(s / float64(len(x)))
	}
	rng := fixedRand(11)
	x := make([]float64, 16384)
	for i := range x {
		x[i] = rng.Float64()*2 - 1
	}
	in := rms(x)
	out := rms(spectralGateChunk(x, 48000, 0.85))
	if out >= in || out < in*0.05 || out > in*0.5 {
		t.Errorf("稳态噪声衰减比异常: in=%v out=%v", in, out)
	}
}

// fixedRand 返回固定种子的随机源，保证测试可复现
func fixedRand(seed int64) *rand.Rand {
	return rand.New(rand.NewSource(seed))
}

func TestSpectralGateAssembling(t *testing.T) {
	// 把单块函数换成「每个样本加 1000」的假实现，验证拼装不丢样本、不重复、不错位
	orig := chunkGate
	chunkGate = func(x []float64, sr int, prop float64) []float64 {
		out := make([]float64, len(x))
		for i, v := range x {
			out[i] = v + 1000
		}
		return out
	}
	defer func() { chunkGate = orig }()

	cases := []struct {
		n, chunk, pad int
		note          string
	}{
		{100, 200, 10, "单块（N <= chunk）"},
		{1000, 300, 50, "多块"},
		{1000, 333, 100, "N 不整除块长"},
		{900, 300, 40, "N 整除块长"},
		{50, 10, 500, "padding 大于 chunk"},
		{5, 2, 1, "极小输入"},
	}
	for _, tc := range cases {
		t.Run(tc.note, func(t *testing.T) {
			y := make([]float64, tc.n)
			for i := range y {
				y[i] = float64(i) * 0.001
			}
			src := append([]float64(nil), y...) // spectralGate 原地写回，先留一份原始输入
			got := spectralGate(y, 48000, 0.85, tc.chunk, tc.pad)
			if len(got) != tc.n {
				t.Fatalf("输出长度不符: got %d want %d", len(got), tc.n)
			}
			for i := range got {
				if want := src[i] + 1000; got[i] != want {
					t.Fatalf("样本 %d: got %v want %v", i, got[i], want)
				}
			}
		})
	}
}

func TestSpectralGateEndToEndShape(t *testing.T) {
	// 真实单块函数下检查输出形状：长度与输入一致、值为有限数
	rng := fixedRand(5)
	n := 5000
	x := make([]float64, n)
	for i := range x {
		x[i] = 0.3*math.Sin(2*math.Pi*440*float64(i)/48000) + 0.05*(rng.Float64()*2-1)
	}
	out := spectralGate(x, 48000, 0.85, 600000, 30000)
	if len(out) != n {
		t.Fatalf("输出长度不符: got %d want %d", len(out), n)
	}
	for i, v := range out {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			t.Fatalf("输出出现 NaN/Inf: out[%d]=%v", i, v)
		}
	}
}
