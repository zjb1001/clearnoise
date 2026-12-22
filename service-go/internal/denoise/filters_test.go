package denoise

// 滤波器测试：Butterworth 的截止/通带/阻带特性、peaking EQ 的中心增益、
// 级联稳定性（脉冲输入无 NaN/Inf 且收敛）。

import (
	"math"
	"math/cmplx"
	"testing"
)

// sectionResponse 计算二阶节级联在角频率 w 处的复数频率响应（z = e^{-jw}）
func sectionResponse(secs [][6]float64, w float64) complex128 {
	z := cmplx.Exp(complex(0, -w))
	h := complex(1, 0)
	for _, s := range secs {
		num := complex(s[0], 0) + complex(s[1], 0)*z + complex(s[2], 0)*z*z
		den := complex(s[3], 0) + complex(s[4], 0)*z + complex(s[5], 0)*z*z
		h *= num / den
	}
	return h
}

// measureGain 用正弦稳态响应测实际滤波器在 freq 处的幅度增益（黑盒，不经系数推算）
func measureGain(t *testing.T, filter func([]float64) []float64, sr, freq float64) float64 {
	t.Helper()
	n := int(sr / 2) // 0.5 秒足够稳态
	phase := 0.7     // 非零初相，避免只测到特殊点
	x := make([]float64, n)
	for i := range x {
		x[i] = math.Sin(2*math.Pi*freq*float64(i)/sr + phase)
	}
	// 滤波器是原地处理，先复制一份输入再喂进去，x 保留原始信号作对照
	y := filter(append([]float64(nil), x...))
	// 取最后 1/4 段的峰值作为稳态幅度（暂态已衰减）
	peakIn, peakOut := 0.0, 0.0
	for i := n - n/4; i < n; i++ {
		if a := math.Abs(x[i]); a > peakIn {
			peakIn = a
		}
		if a := math.Abs(y[i]); a > peakOut {
			peakOut = a
		}
	}
	return peakOut / peakIn
}

func TestButterworthCutoffIs3dB(t *testing.T) {
	cases := []struct {
		sr       int
		freq     float64
		highpass bool
		cutoffAt float64 // 实际截止频率（经过钳位后的值）
	}{
		{48000, 75, true, 75},
		{48000, 12000, false, 12000},
		{22050, 12000, false, 10804.5}, // 钳位到 0.98 * 奈奎斯特
		{16000, 75, true, 75},
		{8000, 3920, false, 3920},
	}
	want := 1.0 / math.Sqrt2
	for _, tc := range cases {
		secs := butterSections(tc.sr, tc.freq, tc.highpass)
		w := 2 * math.Pi * tc.cutoffAt / float64(tc.sr)
		got := cmplx.Abs(sectionResponse(secs, w))
		if math.Abs(got-want) > 1e-6 {
			t.Errorf("sr=%d freq=%v hp=%v 截止处增益 got %v want %v", tc.sr, tc.freq, tc.highpass, got, want)
		}
	}
}

func TestButterworthPassbandAndStopband(t *testing.T) {
	// 高通 75Hz@48k：通带 1000Hz 增益≈1，直流处增益=0
	hp := butterSections(48000, 75, true)
	if got := cmplx.Abs(sectionResponse(hp, 2*math.Pi*1000/48000)); math.Abs(got-1) > 1e-6 {
		t.Errorf("高通通带增益 got %v want 1", got)
	}
	if got := cmplx.Abs(sectionResponse(hp, 0)); got > 1e-12 {
		t.Errorf("高通直流增益 got %v want 0", got)
	}
	// 低通 12kHz@48k：通带 1000Hz 增益≈1，奈奎斯特处增益=0
	lp := butterSections(48000, 12000, false)
	if got := cmplx.Abs(sectionResponse(lp, 2*math.Pi*1000/48000)); math.Abs(got-1) > 1e-6 {
		t.Errorf("低通通带增益 got %v want 1", got)
	}
	if got := cmplx.Abs(sectionResponse(lp, math.Pi)); got > 1e-12 {
		t.Errorf("低通奈奎斯特增益 got %v want 0", got)
	}
}

func TestButterworthTimeDomain(t *testing.T) {
	// 时域黑盒验证：截止以下的 20Hz 分量被四阶高通强烈衰减
	// （稳态幅度比 ≈ (20/75)^4 / sqrt(1+(20/75)^8) ≈ 0.005），通带内 1000Hz 分量基本不变
	hp := func(x []float64) []float64 { return butterworth(x, 48000, 75, true) }
	low := measureGain(t, hp, 48000, 20)
	if low > 0.01 {
		t.Errorf("20Hz 分量衰减不足: got %v want < 0.01", low)
	}
	high := measureGain(t, hp, 48000, 1000)
	if math.Abs(high-1) > 1e-3 {
		t.Errorf("1000Hz 分量增益 got %v want 1", high)
	}
}

func TestFiltersImpulseStability(t *testing.T) {
	impulse := make([]float64, 48000)
	impulse[0] = 1
	y := butterworth(impulse, 48000, 75, true)
	y = peakingEQ(y, 48000, 2500, 1.0, 1.0)
	y = peakingEQ(y, 48000, 380, 1.0, 0.9)
	for i, v := range y {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			t.Fatalf("样本 %d 出现 NaN/Inf: %v", i, v)
		}
	}
	for _, i := range []int{10000, 20000, 39999, 47999} {
		if math.Abs(y[i]) > 1e-9 {
			t.Errorf("脉冲响应未收敛: y[%d]=%v", i, y[i])
		}
	}
}

func TestPeakingEqCenterGain(t *testing.T) {
	// 中心频率处幅度比应为 10^(gainDb/20)，即 +1dB（RBJ 用 A=10^(dB/40) 做系数，
	// 中心幅度比是 A 的平方）
	sr := 48000.0
	got := measureGain(t, func(x []float64) []float64 {
		return peakingEQ(x, 48000, 2500, 1.0, 1.0)
	}, sr, 2500)
	want := math.Pow(10, 1.0/20)
	if math.Abs(got-want) > 1e-3 {
		t.Errorf("2500Hz 处增益 got %v want %v", got, want)
	}
	// Q=0.9 的 380Hz 一档同样验证
	got = measureGain(t, func(x []float64) []float64 {
		return peakingEQ(x, 48000, 380, 1.0, 0.9)
	}, sr, 380)
	if math.Abs(got-want) > 1e-3 {
		t.Errorf("380Hz 处增益 got %v want %v", got, want)
	}
}

func TestPeakingEqUnityOutsideBand(t *testing.T) {
	// 远离中心频率处（直流、奈奎斯特）增益应为 1
	sr := 48000
	dc := make([]float64, 4800)
	for i := range dc {
		dc[i] = 0.3
	}
	y := peakingEQ(dc, sr, 2500, 1.0, 1.0)
	// 直流分量经均衡后应基本不变（首尾有暂态，取中段均值）
	var sum float64
	for _, v := range y[2400:3600] {
		sum += v
	}
	mean := sum / 1200
	if math.Abs(mean-0.3) > 1e-4 {
		t.Errorf("直流增益 got %v want 1", mean/0.3)
	}
	if math.IsNaN(y[0]) || math.IsInf(y[0], 0) {
		t.Fatal("输出出现 NaN/Inf")
	}
}

// 越界的截止频率必须被钳到 [1, 0.98*奈奎斯特]：直接给非法值的系数
// 应与给钳位后频率的系数完全一致，且时域滤波输出全部有限
func TestButterworthCutoffClamped(t *testing.T) {
	cases := []struct {
		name    string
		sr      int
		freq    float64
		clamped float64
		hp      bool
	}{
		{"8kHz 采样率给 12kHz 低通，钳到 0.98*奈奎斯特", 8000, 12000, 0.98 * (8000.0 / 2), false},
		{"8kHz 采样率给 12kHz 高通，钳到 0.98*奈奎斯特", 8000, 12000, 0.98 * (8000.0 / 2), true},
		{"截止频率低于 1Hz，钳到 1", 48000, 0.0001, 1, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := butterSections(tc.sr, tc.freq, tc.hp)
			want := butterSections(tc.sr, tc.clamped, tc.hp)
			if len(got) != len(want) {
				t.Fatalf("节数不符: got %d want %d", len(got), len(want))
			}
			for i := range got {
				for j := 0; j < 6; j++ {
					if got[i][j] != want[i][j] {
						t.Fatalf("节 %d 系数 %d: got %v want %v", i, j, got[i][j], want[i][j])
					}
				}
			}
			// 钳位后的设计在截止频率处仍应为 -3dB
			w := 2 * math.Pi * tc.clamped / float64(tc.sr)
			if g := cmplx.Abs(sectionResponse(got, w)); math.Abs(g-1/math.Sqrt2) > 1e-6 {
				t.Errorf("钳位截止处增益 got %v want %v", g, 1/math.Sqrt2)
			}
		})
	}

	// 钳位路径的实际滤波不产生 NaN/Inf（滤波原地处理，每种各喂一份输入副本）
	x := make([]float64, 8000)
	for i := range x {
		x[i] = math.Sin(2 * math.Pi * 300 * float64(i) / 8000)
	}
	for _, hp := range []bool{false, true} {
		y := butterworth(append([]float64(nil), x...), 8000, 12000, hp)
		for i, v := range y {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				t.Fatalf("hp=%v 输出出现 NaN/Inf: 样本 %d = %v", hp, i, v)
			}
		}
	}
}
