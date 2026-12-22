package denoise

// 内存回归测试：15 分钟 48kHz 长录音（扩展单次录音上限）处理期间的峰值堆内存
// 必须留在 1GB 以内。跑一次要十几秒、占几百 MB 内存，所以只在设置
// CLEARVOICE_MEM_TEST=1 时运行：
//
//	CLEARVOICE_MEM_TEST=1 go test -count=1 -v -run TestProcessWAVPeakMemory ./internal/denoise

import (
	"math"
	"os"
	"runtime"
	"testing"
	"time"
)

func TestProcessWAVPeakMemory(t *testing.T) {
	if os.Getenv("CLEARVOICE_MEM_TEST") != "1" {
		t.Skip("未设置 CLEARVOICE_MEM_TEST=1（本测试跑十几秒、占几百 MB 内存，只按需运行）")
	}

	const sr = 48000
	const n = sr * 15 * 60 // 15 分钟
	// 两个不同频率正弦相加的合成信号，确定性且无需参考数据
	sig := make([]float64, n)
	for i := range sig {
		ts := float64(i) / float64(sr)
		sig[i] = 0.25*math.Sin(2*math.Pi*220*ts) + 0.08*math.Sin(2*math.Pi*1500*ts)
	}
	data := writeWAV(sig, sr)
	sig = nil // 丢掉信号数组，让起始状态只剩输入 WAV 字节
	runtime.GC()

	// 后台协程每 20ms 采一次 HeapInuse，记录峰值
	var peak uint64
	stop := make(chan struct{})
	samplerDone := make(chan struct{})
	go func() {
		defer close(samplerDone)
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		var ms runtime.MemStats
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				runtime.ReadMemStats(&ms)
				if ms.HeapInuse > peak {
					peak = ms.HeapInuse
				}
			}
		}
	}()

	inputLen := len(data)
	start := time.Now()
	res, err := ProcessWAV(data, "medium", true, "auto")
	elapsed := time.Since(start)
	data = nil // 同服务端：处理结束即解除对输入字节的引用
	close(stop)
	<-samplerDone

	if err != nil {
		t.Fatalf("ProcessWAV 失败: %v", err)
	}
	peakMB := float64(peak) / (1024 * 1024)
	t.Logf("峰值内存 %.1f MB，耗时 %v，输入 %d 字节，输出 %d 字节",
		peakMB, elapsed, inputLen, len(res.WAVBytes))
	if peakMB > 1000 {
		t.Errorf("峰值内存 %.1f MB 超过 1000 MB", peakMB)
	}
}
