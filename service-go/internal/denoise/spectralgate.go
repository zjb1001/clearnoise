package denoise

// noisereduce 非平稳谱门限的移植（stationary=False 路径），
// 含 STFT/ISTFT（FFT 用 gonum）、时间平滑、sigmoid 掩膜与掩膜平滑。
// 生产分块参数 600000/30000 与 Python 版一致；分块参数与单块处理函数
// 做成包级变量，仅为测试可替换，业务逻辑不要改动它们。

import (
	"math"

	"gonum.org/v1/gonum/dsp/fourier"
)

var (
	// 生产环境的分块参数：先按块加 padding 处理再拼回，避免块边界伪影
	defaultChunkSize    = 600000
	defaultChunkPadding = 30000
	// 单块门限函数，测试里可换成假实现来验证分块拼装
	chunkGate = spectralGateChunk
)

// spectralGate 按块调度非平稳谱门限，对应 noisereduce 的 get_traces 分块逻辑：
//   - N <= chunk：整段加前后 pad 个零做一次门限，取 [pad : pad+N]；
//   - N >  chunk：逐块取 [ich*chunk - pad, (ich+1)*chunk + pad)（越界补零），
//     门限后取本块有效区间依次写回。
//
// 结果原地写回 y 并返回 y 本身（调用方交出切片的所有权），省掉一份等长副本。
// 第 ich 块的输入区间开头 pad 个样本落在上一块已写回的区间里，原始值已不在
// y 中，因此维护一个「最近 pad 个原始样本」的历史缓冲：每块写回之前先把本块
// 区间的原始样本追加进缓冲（只保留最后 pad 个），下一块补零缓冲开头那 pad 个
// 位置从这里取（历史不足 pad 个时前面补 0，第一块全补 0），pad > chunk 时
// 历史自然跨多块累积。
func spectralGate(y []float64, sr int, prop float64, chunk, pad int) []float64 {
	n := len(y)
	if n <= chunk {
		padded := make([]float64, n+2*pad)
		copy(padded[pad:], y)
		filtered := chunkGate(padded, sr, prop)
		copy(y, filtered[pad:pad+n])
		return y
	}
	hist := make([]float64, pad)
	nHist := 0 // hist 里的有效原始样本数，对应原始区间 [ich*chunk-nHist, ich*chunk)
	nChunks := (n + chunk - 1) / chunk
	for ich := 0; ich < nChunks; ich++ {
		i1 := ich*chunk - pad
		i2 := (ich+1)*chunk + pad
		s := ich * chunk
		e := (ich + 1) * chunk
		if e > n {
			e = n
		}
		padded := make([]float64, i2-i1)
		// 补零缓冲开头 pad 个位置是上一块写过的区间，用历史原始样本还原
		copy(padded[pad-nHist:], hist[:nHist])
		// 其余位置（[ich*chunk, min(i2, n))）仍是原始样本，直接从 y 取，越界保持 0
		bnd := i2
		if bnd > n {
			bnd = n
		}
		copy(padded[pad:], y[s:bnd])
		filtered := chunkGate(padded, sr, prop)
		// 写回之前把本块区间的原始样本记入历史（只保留最后 pad 个）
		if e-s >= pad {
			copy(hist, y[e-pad:e])
			nHist = pad
		} else {
			drop := (e - s) + nHist - pad
			if drop > 0 {
				copy(hist, hist[drop:nHist])
				nHist -= drop
			}
			copy(hist[nHist:nHist+(e-s)], y[s:e])
			nHist += e - s
		}
		copy(y[s:e], filtered[s-i1:e-i1])
	}
	return y
}

// spectralGateChunk 对单块输入做非平稳谱门限，对应 spectral_gating_nonstationary。
// 帧长 1024、跳距 256、时间常数 2s、sigmoid 阈值 2/斜率 10 均与 Python 版写死的一致。
func spectralGateChunk(x []float64, sr int, prop float64) []float64 {
	out := make([]float64, len(x))
	// 两端各补半个帧长的零，保证首尾样本也被完整帧覆盖（对应 scipy.stft 的 boundary）
	xp := make([]float64, len(x)+1024)
	copy(xp[512:], x)
	nseg := 0
	if len(xp) >= 1024 {
		nseg = 1 + (len(xp)-1024)/256
	}
	if nseg <= 0 {
		return out
	}

	// 1024 点周期 Hann 窗：gonum 的 window.Hann 是对称窗，不能用，必须按公式自己算
	win := make([]float64, 1024)
	for i := range win {
		win[i] = 0.5 - 0.5*math.Cos(2*math.Pi*float64(i)/1024)
	}
	wsum := 0.0
	for _, w := range win {
		wsum += w
	}

	fft := fourier.NewFFT(1024)
	coef := make([]complex128, 513)
	seg := make([]float64, 1024)
	const nBins = 513
	// 频谱按 [频点][帧] 排布（频点优先），便于沿时间平滑与逐帧逆变换
	zr := make([]float64, nBins*nseg)
	zi := make([]float64, nBins*nseg)
	absZ := make([]float64, nBins*nseg)
	for k := 0; k < nseg; k++ {
		// 不做去均值：本机 SciPy 的 stft 默认 detrend=False，Python 版实际不去均值
		for i := 0; i < 1024; i++ {
			seg[i] = xp[k*256+i] * win[i]
		}
		fft.Coefficients(coef, seg)
		for f := 0; f < nBins; f++ {
			re := real(coef[f]) / wsum
			im := imag(coef[f]) / wsum
			zr[f*nseg+k] = re
			zi[f*nseg+k] = im
			absZ[f*nseg+k] = math.Hypot(re, im)
		}
	}

	// 一阶 IIR 正反各一遍（filtfilt），初值取信号端点值（lfilter_zi 的稳态近似）
	tFrames := 2.0 * float64(sr) / 256.0
	b := (math.Sqrt(1+4*tFrames*tFrames) - 1) / (2 * tFrames * tFrames)
	smooth := make([]float64, nBins*nseg)
	for f := 0; f < nBins; f++ {
		row := absZ[f*nseg : (f+1)*nseg]
		dst := smooth[f*nseg : (f+1)*nseg]
		onePoleFiltfiltInto(row, dst, b)
	}

	// ratio = (abs - smooth) / smooth，smooth 为 0 时取 0（静音块，Python 在此产生 NaN）
	mask := make([]float64, nBins*nseg)
	for i := range mask {
		ratio := 0.0
		if smooth[i] != 0 {
			ratio = (absZ[i] - smooth[i]) / smooth[i]
		}
		mask[i] = 1 / (1 + math.Exp(-(ratio-2)*10))
	}

	// 掩膜平滑：可分离的三角核二维卷积（两端补零、输出等长），再按核总和归一化
	nGradFreq, nGradTime := maskSmoothTaps(sr)
	if nGradFreq != 1 || nGradTime != 1 {
		fv := triKernel(nGradFreq)
		tv := triKernel(nGradTime)
		m := convolveRows(mask, nBins, nseg, tv) // 先沿时间
		m = convolveCols(m, nBins, nseg, fv)     // 再沿频率
		norm := 0.0
		for _, v := range fv {
			norm += v
		}
		tvSum := 0.0
		for _, v := range tv {
			tvSum += v
		}
		norm *= tvSum
		for i := range m {
			m[i] /= norm
		}
		mask = m
	}

	// 掩膜按降噪比例收缩：prop=1 全降，prop<1 保留部分原谱
	for i := range mask {
		mask[i] = mask[i]*prop + (1 - prop)
	}

	// ISTFT：逐帧逆变换、乘回窗和、加窗重叠相加，窗平方归一化
	seq := make([]float64, 1024)
	total := 1024 + (nseg-1)*256
	xout := make([]float64, total)
	normAcc := make([]float64, total)
	for k := 0; k < nseg; k++ {
		for f := 0; f < nBins; f++ {
			mk := mask[f*nseg+k]
			coef[f] = complex(zr[f*nseg+k]*mk, zi[f*nseg+k]*mk)
		}
		// gonum 的 Sequence 未归一化，相当于 numpy.irfft * 1024，所以要除回 1024
		fft.Sequence(seq, coef)
		base := k * 256
		for t := 0; t < 1024; t++ {
			xs := seq[t] / 1024 * wsum
			xout[base+t] += xs * win[t]
			normAcc[base+t] += win[t] * win[t]
		}
	}
	// 去掉两端补零再逐点除以窗平方和（和太小处保持原值，避免除零放大噪声）
	nCopy := total - 1024
	if nCopy > len(out) {
		nCopy = len(out)
	}
	for i := 0; i < nCopy; i++ {
		v := xout[512+i]
		if normAcc[512+i] > 1e-10 {
			v /= normAcc[512+i]
		}
		out[i] = v
	}
	return out
}

// onePoleFiltfiltInto 对 v 沿时间做一阶 IIR 正反两遍平滑，结果写入 dst。
// 正向初值取 v[0]，反向初值取正向输出的末值（对应 filtfilt padtype=None 的稳态处理）。
func onePoleFiltfiltInto(v, dst []float64, b float64) {
	n := len(v)
	acc := v[0]
	for k := 0; k < n; k++ {
		acc = b*v[k] + (1-b)*acc
		dst[k] = acc
	}
	acc = dst[n-1]
	for k := n - 1; k >= 0; k-- {
		acc = b*dst[k] + (1-b)*acc
		dst[k] = acc
	}
}

// maskSmoothTaps 计算掩膜平滑核的半径：频率方向按 400Hz、时间方向按 60ms
// 折算成帧数（int 向零截断）。两者都为 1 时跳过平滑。
func maskSmoothTaps(sr int) (nGradFreq, nGradTime int) {
	nGradFreq = int(400 / (float64(sr) / 512.0))
	nGradTime = int(60 / ((256.0 / float64(sr)) * 1000))
	return nGradFreq, nGradTime
}

// triKernel 生成长度 2n+1 的对称三角核：峰值 1 在中心，两端为 1/(n+1)。
func triKernel(n int) []float64 {
	k := make([]float64, 2*n+1)
	for i := range k {
		d := i - n
		if d < 0 {
			d = -d
		}
		k[i] = float64(n+1-d) / float64(n+1)
	}
	return k
}

// convolveRows 对按 [rows][cols] 排布的数据沿行（时间）方向做零填充线性卷积，
// 输出等长，第 i 个输出对应以 i 为中心的加权和（对应 fftconvolve mode="same"）。
func convolveRows(data []float64, rows, cols int, kern []float64) []float64 {
	out := make([]float64, len(data))
	n := len(kern) / 2
	for r := 0; r < rows; r++ {
		src := data[r*cols : (r+1)*cols]
		dst := out[r*cols : (r+1)*cols]
		for i := 0; i < cols; i++ {
			s := 0.0
			for j, kv := range kern {
				c := i + j - n
				if c < 0 || c >= cols {
					continue
				}
				s += src[c] * kv
			}
			dst[i] = s
		}
	}
	return out
}

// convolveCols 沿列（频率）方向做同样的零填充线性卷积。
func convolveCols(data []float64, rows, cols int, kern []float64) []float64 {
	out := make([]float64, len(data))
	n := len(kern) / 2
	for i := 0; i < rows; i++ {
		dst := out[i*cols : (i+1)*cols]
		for j, kv := range kern {
			r := i + j - n
			if r < 0 || r >= rows {
				continue
			}
			src := data[r*cols : r*cols+cols]
			for c := 0; c < cols; c++ {
				dst[c] += src[c] * kv
			}
		}
	}
	return out
}
