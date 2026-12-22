package denoise

// WAV 读写的单元测试：各位深解码、多声道降混、错误分支、头部字节与读写往返。

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math/rand"
	"testing"
)

// buildWavBytes 组装一个最小 PCM WAV，可指定格式标签、声道数、采样率、位深与原始样本字节，
// leadChunks 为放在 fmt 与 data 之间的附加块（用于测试块遍历与奇数长度补齐）。
func buildWavBytes(t *testing.T, format, channels, rate, bits int, raw []byte, leadChunks ...[]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(36+len(raw)))
	buf.WriteString("WAVE")
	buf.WriteString("fmt ")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(format))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(channels))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(rate))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(rate*channels*bits/8))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(channels*bits/8))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(bits))
	for _, c := range leadChunks {
		buf.Write(c)
	}
	buf.WriteString("data")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(raw)))
	buf.Write(raw)
	return buf.Bytes()
}

// wantUserError 断言 err 是 *UserError 且消息一致
func wantUserError(t *testing.T, err error, msg string) {
	t.Helper()
	var ue *UserError
	if !errors.As(err, &ue) {
		t.Fatalf("期望 *UserError，得到 %v", err)
	}
	if ue.Msg != msg {
		t.Fatalf("错误消息不符：got %q want %q", ue.Msg, msg)
	}
}

// wavWithCorruptDataSize 深拷贝后把 data 块的长度字段（偏移 40）改成巨大值，
// 用来模拟 data 块被截断的文件（解析器应取到文件末尾为止）；不动原切片，避免污染后续用例
func wavWithCorruptDataSize(t *testing.T, good []byte) []byte {
	t.Helper()
	bad := append([]byte(nil), good...)
	copy(bad[40:44], []byte{0xff, 0xff, 0xff, 0x7f})
	return bad
}

func TestReadWAV16Bit(t *testing.T) {
	samples := []int16{-32768, -16384, -1, 0, 1, 16383, 32767}
	raw := make([]byte, 2*len(samples))
	for i, s := range samples {
		binary.LittleEndian.PutUint16(raw[2*i:], uint16(s))
	}
	y, sr, err := readWAV(buildWavBytes(t, 1, 1, 48000, 16, raw))
	if err != nil {
		t.Fatalf("readWAV 失败: %v", err)
	}
	if sr != 48000 {
		t.Fatalf("采样率不符: got %d want 48000", sr)
	}
	if len(y) != len(samples) {
		t.Fatalf("样本数不符: got %d want %d", len(y), len(samples))
	}
	for i, s := range samples {
		if want := float64(s) / 32768.0; y[i] != want {
			t.Fatalf("样本 %d: got %v want %v", i, y[i], want)
		}
	}
}

func TestReadWAV8Bit(t *testing.T) {
	raw := []byte{128, 255, 0, 200}
	y, _, err := readWAV(buildWavBytes(t, 1, 1, 16000, 8, raw))
	if err != nil {
		t.Fatalf("readWAV 失败: %v", err)
	}
	want := []float64{0, 127.0 / 128.0, -1, 72.0 / 128.0}
	for i := range want {
		if y[i] != want[i] {
			t.Fatalf("样本 %d: got %v want %v", i, y[i], want[i])
		}
	}
}

func TestReadWAV24Bit(t *testing.T) {
	raw := []byte{
		0x00, 0x00, 0x00, // 0
		0x00, 0x00, 0x80, // -8388608 → -1
		0xff, 0xff, 0x7f, // 8388607
		0x01, 0x00, 0x00, // 1
	}
	y, _, err := readWAV(buildWavBytes(t, 1, 1, 48000, 24, raw))
	if err != nil {
		t.Fatalf("readWAV 失败: %v", err)
	}
	want := []float64{0, -1, 8388607.0 / 8388608.0, 1.0 / 8388608.0}
	for i := range want {
		if y[i] != want[i] {
			t.Fatalf("样本 %d: got %v want %v", i, y[i], want[i])
		}
	}
}

func TestReadWAV32Bit(t *testing.T) {
	raw := make([]byte, 12)
	binary.LittleEndian.PutUint32(raw[0:], 0x80000000) // -2147483648 → -1
	binary.LittleEndian.PutUint32(raw[4:], 0x7fffffff)
	binary.LittleEndian.PutUint32(raw[8:], 0)
	y, _, err := readWAV(buildWavBytes(t, 1, 1, 48000, 32, raw))
	if err != nil {
		t.Fatalf("readWAV 失败: %v", err)
	}
	want := []float64{-1, 2147483647.0 / 2147483648.0, 0}
	for i := range want {
		if y[i] != want[i] {
			t.Fatalf("样本 %d: got %v want %v", i, y[i], want[i])
		}
	}
}

func TestReadWAVStereoDownmix(t *testing.T) {
	frames := [][2]int16{{100, -100}, {300, 300}, {-10, 40}}
	raw := make([]byte, 4*len(frames))
	for i, f := range frames {
		binary.LittleEndian.PutUint16(raw[4*i:], uint16(f[0]))
		binary.LittleEndian.PutUint16(raw[4*i+2:], uint16(f[1]))
	}
	y, _, err := readWAV(buildWavBytes(t, 1, 2, 44100, 16, raw))
	if err != nil {
		t.Fatalf("readWAV 失败: %v", err)
	}
	want := []float64{0, 300.0 / 32768.0, 15.0 / 32768.0}
	if len(y) != len(want) {
		t.Fatalf("降混后样本数不符: got %d want %d", len(y), len(want))
	}
	for i := range want {
		if y[i] != want[i] {
			t.Fatalf("样本 %d: got %v want %v", i, y[i], want[i])
		}
	}
}

func TestReadWAVSkipsExtraChunks(t *testing.T) {
	// 一个奇数长度的附加块（内容后补 1 字节对齐），fmt/data 仍应被正确解析
	odd := append([]byte("odd "), 0, 0, 0, 0)
	binary.LittleEndian.PutUint32(odd[4:], 3)
	odd = append(odd, 1, 2, 3, 0) // 3 字节内容 + 1 字节补齐
	raw := []byte{0, 0, 128, 255}
	y, sr, err := readWAV(buildWavBytes(t, 1, 1, 44100, 16, raw, odd))
	if err != nil {
		t.Fatalf("readWAV 失败: %v", err)
	}
	if sr != 44100 || len(y) != 2 || y[0] != 0 || y[1] != -1.0/256.0 {
		t.Fatalf("跳过附加块后解析结果不符: sr=%d y=%v", sr, y)
	}
}

func TestReadWAVErrors(t *testing.T) {
	good := buildWavBytes(t, 1, 1, 48000, 16, []byte{0, 0, 0, 0})
	cases := []struct {
		name string
		data []byte
		msg  string
	}{
		{"文件头不是 RIFF", append([]byte("RIFX"), good[4:]...), "不是有效的 WAV 文件"},
		{"缺 WAVE 标识", append([]byte("RIFF\x00\x00\x00\x00XXXX"), good[12:]...), "不是有效的 WAV 文件"},
		{"数据太小", good[:8], "不是有效的 WAV 文件"},
		{"IEEE float 格式", buildWavBytes(t, 3, 1, 48000, 16, []byte{0, 0, 0, 0}), "不支持的 WAV 格式: 3"},
		{"EXTENSIBLE 格式", buildWavBytes(t, 0xfffe, 1, 48000, 16, []byte{0, 0, 0, 0}), "不支持的 WAV 格式: 65534"},
		{"位深不支持", buildWavBytes(t, 1, 1, 48000, 12, []byte{0, 0}), "不支持的 WAV 位深: 12 bit"},
		{"data 为空", buildWavBytes(t, 1, 1, 48000, 16, nil), "音频文件为空"},
		{"采样率无效", buildWavBytes(t, 1, 1, 0, 16, []byte{0, 0, 0, 0}), "WAV 采样率无效"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := readWAV(tc.data)
			wantUserError(t, err, tc.msg)
		})
	}

	// 缺 fmt：把 fmt 块的 ID 改掉。解析会先遇到 data 块且此时还没读到 fmt，
	// 按 Python wave 的语义报「WAV 缺少 fmt 块」
	noFmt := append([]byte(nil), good...)
	copy(noFmt[12:16], "abcd")
	_, _, err := readWAV(noFmt)
	wantUserError(t, err, "WAV 缺少 fmt 块")

	// 缺 data：把 data 块的 ID 改掉（偏移 36）
	noData := append([]byte(nil), good...)
	copy(noData[36:40], "abcd")
	_, _, err = readWAV(noData)
	wantUserError(t, err, "WAV 缺少 fmt 或 data 块")
}

// makeChunk 组装一个 RIFF 顶层块：ID + 小端长度 + 内容，奇数长度补 1 字节对齐
func makeChunk(id string, body []byte) []byte {
	buf := make([]byte, 8+len(body)+len(body)%2)
	copy(buf[0:4], id)
	binary.LittleEndian.PutUint32(buf[4:8], uint32(len(body)))
	copy(buf[8:], body)
	return buf
}

// makeFmtChunk 组装标准的 16 字节 PCM fmt 块（已含块头）
func makeFmtChunk(channels, rate, bits int) []byte {
	body := make([]byte, 16)
	binary.LittleEndian.PutUint16(body[0:2], 1) // PCM
	binary.LittleEndian.PutUint16(body[2:4], uint16(channels))
	binary.LittleEndian.PutUint32(body[4:8], uint32(rate))
	binary.LittleEndian.PutUint32(body[8:12], uint32(rate*channels*bits/8))
	binary.LittleEndian.PutUint16(body[12:14], uint16(channels*bits/8))
	binary.LittleEndian.PutUint16(body[14:16], uint16(bits))
	return makeChunk("fmt ", body)
}

// makeWave 把若干顶层块按给定顺序拼成 WAV 文件。
// RIFF 总长字段不参与解析（解析器只看块头逐块走），写个占位即可
func makeWave(chunks ...[]byte) []byte {
	buf := []byte("RIFF\x04\x00\x00\x00WAVE")
	for _, c := range chunks {
		buf = append(buf, c...)
	}
	return buf
}

// Python wave 模块对畸形文件的容忍语义（解析器与它对齐）：
// data 之后停止解析、截断的 data 取可用部分、多个 data 取第一个、data 在 fmt 之前报错。
func TestReadWAVPythonScanSemantics(t *testing.T) {
	raw16 := []byte{0, 0, 128, 255} // 两个样本：0、-1/256
	want := []float64{0, -1.0 / 256.0}
	fmtCh := makeFmtChunk(1, 48000, 16)
	dataCh := makeChunk("data", raw16)
	otherData := makeChunk("data", []byte{1, 1, 1, 1}) // 内容不同的第二个 data 块

	// data 块长度字段写成巨大值，模拟文件被截断
	truncData := append([]byte(nil), dataCh[:8]...)
	binary.LittleEndian.PutUint32(truncData[4:8], 0x7fffffff)
	truncData = append(truncData, raw16...)

	// data 之后的一个坏块：块头声称 2GB 却没有内容
	badTail := []byte{'b', 'a', 'd', ' ', 0xff, 0xff, 0xff, 0x7f}

	cases := []struct {
		name    string
		wav     []byte
		wantErr string // 空串表示应解析成功
		want    []float64
	}{
		{"data 之后还有坏块 → 正常解析", makeWave(fmtCh, dataCh, badTail), "", want},
		{"data 块被截断 → 取可用部分", wavWithCorruptDataSize(t, buildWavBytes(t, 1, 1, 48000, 16, raw16)), "", want},
		{"有两个 data 块 → 取第一个", makeWave(fmtCh, dataCh, otherData), "", want},
		{"data 在 fmt 之前 → 报错", makeWave(dataCh, fmtCh), "WAV 缺少 fmt 块", nil},
		{"截断的 data 在 fmt 之前 → 报错", makeWave(truncData, fmtCh), "WAV 缺少 fmt 块", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			y, sr, err := readWAV(tc.wav)
			if tc.wantErr != "" {
				wantUserError(t, err, tc.wantErr)
				return
			}
			if err != nil {
				t.Fatalf("readWAV 失败: %v", err)
			}
			if sr != 48000 {
				t.Fatalf("采样率不符: got %d want 48000", sr)
			}
			if len(y) != len(tc.want) {
				t.Fatalf("样本数不符: got %d want %d", len(y), len(tc.want))
			}
			for i := range tc.want {
				if y[i] != tc.want[i] {
					t.Fatalf("样本 %d: got %v want %v", i, y[i], tc.want[i])
				}
			}
		})
	}
}

func TestWriteWAVHeader(t *testing.T) {
	buf := writeWAV([]float64{0.5, -0.5, 0}, 44100)
	if len(buf) != 44+6 {
		t.Fatalf("输出长度不符: got %d want %d", len(buf), 44+6)
	}
	if string(buf[0:4]) != "RIFF" || string(buf[8:12]) != "WAVE" ||
		string(buf[12:16]) != "fmt " || string(buf[36:40]) != "data" {
		t.Fatalf("块标识不符: %q %q %q %q", buf[0:4], buf[8:12], buf[12:16], buf[36:40])
	}
	checks := []struct {
		off  int
		want uint32
	}{
		{4, 42},     // RIFF 大小 = 36 + 数据字节数
		{16, 16},    // fmt 块长度
		{24, 44100}, // 采样率
		{28, 88200}, // 字节率
		{40, 6},     // 数据字节数
	}
	for _, c := range checks {
		if got := binary.LittleEndian.Uint32(buf[c.off : c.off+4]); got != c.want {
			t.Fatalf("偏移 %d: got %d want %d", c.off, got, c.want)
		}
	}
	u16 := []struct {
		off  int
		want uint16
	}{
		{20, 1},  // PCM
		{22, 1},  // 单声道
		{32, 2},  // 块对齐
		{34, 16}, // 位深
	}
	for _, c := range u16 {
		if got := binary.LittleEndian.Uint16(buf[c.off : c.off+2]); got != c.want {
			t.Fatalf("偏移 %d: got %d want %d", c.off, got, c.want)
		}
	}
	// 0.5*32767=16383.5 向零截断为 16383；-16383.5 截断为 -16383。
	// 用变量而非常量转换：-16383 不能直接常量转成 uint16（会编译报错），
	// 运行期按补码转换才是我们想断言的字节。
	wantNeg := int16(-16383)
	if binary.LittleEndian.Uint16(buf[44:46]) != 16383 ||
		binary.LittleEndian.Uint16(buf[46:48]) != uint16(wantNeg) ||
		binary.LittleEndian.Uint16(buf[48:50]) != 0 {
		t.Fatalf("样本字节不符: % x", buf[44:50])
	}
}

func TestWriteWAVClipsAndTruncates(t *testing.T) {
	buf := writeWAV([]float64{2.0, -2.0, 100.0 / 32767.0}, 48000)
	got := []int16{
		int16(binary.LittleEndian.Uint16(buf[44:])),
		int16(binary.LittleEndian.Uint16(buf[46:])),
		int16(binary.LittleEndian.Uint16(buf[48:])),
	}
	want := []int16{32767, -32767, 100} // 越界钳到 ±1 后截断；100/32767*32767 精确为 100
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("样本 %d: got %d want %d", i, got[i], want[i])
		}
	}
}

func TestWriteReadRoundtrip(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	y := make([]float64, 1000)
	for i := range y {
		y[i] = rng.NormFloat64() * 0.4
	}
	back, sr, err := readWAV(writeWAV(y, 48000))
	if err != nil {
		t.Fatalf("readWAV 失败: %v", err)
	}
	if sr != 48000 || len(back) != len(y) {
		t.Fatalf("往返后采样率/长度不符: sr=%d len=%d", sr, len(back))
	}
	for i := range y {
		// 往返后应精确等于「钳位 → 乘 32767 截断 → 除 32768」的期望值
		// （写用 32767、读用 32768，两种刻度之间本身允许不到 1 步的偏差）
		v := y[i]
		if v > 1 {
			v = 1
		} else if v < -1 {
			v = -1
		}
		want := float64(int16(v*32767)) / 32768.0
		if back[i] != want {
			t.Fatalf("样本 %d 往返不符: got %v want %v", i, back[i], want)
		}
	}
}
