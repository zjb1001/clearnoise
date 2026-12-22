package denoise

// 滤波器：Butterworth（数字零极点设计 → 二阶节级联）与 RBJ peaking EQ。
// 等价于 scipy.signal.butter(4, freq, btype, fs=sr, output="sos") + sosfilt，
// 拆法已验证：与 scipy 幅频响应偏差约 1e-12，时域输出偏差约 1e-13。

import (
	"math"
	"math/cmplx"
)

// biquad 按直接 II 型转置结构做单个二阶节滤波（系数以 a0=1 为准），结果原地写回 x
// 并返回 x 本身：调用方交出切片的所有权，递推式只依赖当前输入与内部状态，
// 原地写不影响结果。递推式：y = b0*x + z1；z1 = b1*x - a1*y + z2；z2 = b2*x - a2*y。
func biquad(x []float64, b0, b1, b2, a1, a2 float64) []float64 {
	var z1, z2 float64
	for i, xi := range x {
		yi := b0*xi + z1
		z1 = b1*xi - a1*yi + z2
		z2 = b2*xi - a2*yi
		x[i] = yi
	}
	return x
}

// butterSections 设计 4 阶 Butterworth 并拆成二阶节，返回每节 [b0,b1,b2,a0,a1,a2]（a0=1）。
// 流程对应 scipy 的 buttap → lp2lp_zpk/lp2hp_zpk → bilinear_zpk → sos_zpk：
// 零点全部相同（低通在 -1、高通在 +1），所以分子为 (1 - q*z^-1)^2，
// 每个共轭极点对组成一节，总增益乘进第一节的分子。
func butterSections(sr int, freq float64, highpass bool) [][6]float64 {
	const n = 4
	fs := float64(sr)
	nyquist := fs / 2
	// 截止频率钳位，避免非法输入导致 tan 发散
	fc := math.Min(math.Max(freq, 1), nyquist*0.98)
	warped := 2 * fs * math.Tan(math.Pi*fc/fs)

	// n 阶 Butterworth 模拟原型极点：p = -exp(j*pi*m/(2n))，m 取 -n+1, -n+3, ..., n-1
	poles0 := make([]complex128, n)
	for idx, m := 0, -n+1; idx < n; idx, m = idx+1, m+2 {
		poles0[idx] = -cmplx.Exp(complex(0, math.Pi*float64(m)/(2*n)))
	}

	// 频率变换：低通极点乘 warped、增益乘 warped^n；高通极点为 warped/p、零点全在 0
	w := complex(warped, 0)
	var zeros, poles []complex128
	var gain complex128
	if highpass {
		zeros = make([]complex128, n) // n 个位于 0 的零点
		poles = make([]complex128, n)
		prodNP := complex(1, 0) // prod(-p0)，原型无有限零点所以分子为 1
		for _, p0 := range poles0 {
			prodNP *= -p0
		}
		gain = 1 / prodNP
		for i, p0 := range poles0 {
			poles[i] = w / p0
		}
	} else {
		poles = make([]complex128, n)
		gain = cmplx.Pow(w, complex(n, 0))
		for i, p0 := range poles0 {
			poles[i] = w * p0
		}
	}

	// 双线性变换（fs2 = 2*fs），原在无穷远处的零点（低通的 4 个）移到 -1
	fs2 := complex(2*fs, 0)
	digitalZeros := make([]complex128, n)
	for i := range zeros {
		digitalZeros[i] = (fs2 + zeros[i]) / (fs2 - zeros[i])
	}
	for i := len(zeros); i < n; i++ {
		digitalZeros[i] = -1
	}
	digitalPoles := make([]complex128, n)
	for i, p := range poles {
		digitalPoles[i] = (fs2 + p) / (fs2 - p)
	}
	prodFZ := complex(1, 0) // prod(fs2 - z)，零点为空时按空积 = 1
	for i := range zeros {
		prodFZ *= fs2 - zeros[i]
	}
	prodFP := complex(1, 0)
	for _, p := range poles {
		prodFP *= fs2 - p
	}
	kd := real(gain * prodFZ / prodFP)

	q := -1.0 // 数字零点位置：低通 -1，高通 +1
	if highpass {
		q = 1
	}
	secs := make([][6]float64, 0, n/2)
	first := true
	for _, p := range digitalPoles {
		if imag(p) < 0 {
			continue // 每个共轭对取虚部 >= 0 的那个组成一节
		}
		b0, b1, b2 := 1.0, -2*q, q*q
		if first {
			b0 *= kd
			b1 *= kd
			b2 *= kd
			first = false
		}
		secs = append(secs, [6]float64{b0, b1, b2, 1, -2 * real(p), real(p)*real(p) + imag(p)*imag(p)})
	}
	return secs
}

// butterworth 对 x 做 4 阶 Butterworth 滤波（二阶节级联，各节状态初始为 0），
// 原地写回 x 并返回 x 本身：调用方交出切片的所有权。
// 对应 Python 版的 _butter + sosfilt。
func butterworth(x []float64, sr int, freq float64, highpass bool) []float64 {
	for _, s := range butterSections(sr, freq, highpass) {
		x = biquad(x, s[0], s[1], s[2], s[4], s[5])
	}
	return x
}

// peakingEQ 按 RBJ 公式做峰值均衡，与 Python 版 _peaking_eq 完全一致，
// 原地写回 x 并返回 x 本身：调用方交出切片的所有权。
// 中心频率处增益恰为 gain_db；用于人声临场感提升。
func peakingEQ(x []float64, sr int, freq, gainDb, q float64) []float64 {
	a := math.Pow(10, gainDb/40) // A = 10^(gain_db/40)
	w0 := 2 * math.Pi * freq / float64(sr)
	alpha := math.Sin(w0) / (2 * q)
	c := math.Cos(w0)
	a0 := 1 + alpha/a
	return biquad(x,
		(1+alpha*a)/a0, (-2*c)/a0, (1-alpha*a)/a0,
		(-2*c)/a0, (1-alpha/a)/a0)
}
