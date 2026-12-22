package denoise

// WAV 读写：解析 RIFF/WAVE 结构，把常见位深的整型 PCM 解码到 [-1, 1] 的 float64，
// 输出与 Python wave 模块字节一致的 16-bit 单声道 WAV。
// 只支持整型 PCM（格式标签 1）；其余格式按用户错误处理（服务端回 HTTP 400）。

import (
	"encoding/binary"
	"fmt"
)

// readWAV 解析 PCM WAV，返回降混后的单声道采样与采样率。
// 对应 Python 版的 read_wav；所有解析失败一律返回 *UserError。
func readWAV(data []byte) ([]float64, int, error) {
	if len(data) < 12 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return nil, 0, &UserError{Msg: "不是有效的 WAV 文件"}
	}

	var (
		rate     int
		channels int
		bits     int
		hasFmt   bool
		hasData  bool
		raw      []byte
	)
	// 按「块 ID(4 字节) + 小端 u32 长度 + 内容，奇数长度补 1 字节」逐块遍历。
	// 解析语义与 Python wave 模块一致：
	//   - 遇到第一个 data 块就停止解析，后面的块不再看；
	//   - 块长度超过文件剩余字节时不报错：data 块取到文件末尾为止（容忍截断的文件），
	//     其它块停止解析、忽略其后内容。
	pos := 12
scan:
	for pos+8 <= len(data) {
		id := string(data[pos : pos+4])
		size := int(binary.LittleEndian.Uint32(data[pos+4 : pos+8]))
		if end := pos + 8 + size; end > len(data) {
			if id != "data" {
				break // 块头与文件实际长度不符，其后内容不可信，停止解析
			}
			if !hasFmt {
				return nil, 0, &UserError{Msg: "WAV 缺少 fmt 块"}
			}
			raw = data[pos+8:] // data 块被截断：取到文件末尾为止
			hasData = true
			break
		}
		body := data[pos+8 : pos+8+size]
		switch id {
		case "fmt ":
			if len(body) < 16 {
				return nil, 0, &UserError{Msg: "WAV fmt 块不完整"}
			}
			format := binary.LittleEndian.Uint16(body[0:2])
			if format != 1 {
				// IEEE float、EXTENSIBLE 等都不支持，与 Python 版保持同一提示语
				return nil, 0, &UserError{Msg: fmt.Sprintf("不支持的 WAV 格式: %d", format)}
			}
			channels = int(binary.LittleEndian.Uint16(body[2:4]))
			rate = int(binary.LittleEndian.Uint32(body[4:8]))
			bits = int(binary.LittleEndian.Uint16(body[14:16]))
			hasFmt = true
		case "data":
			if !hasFmt {
				return nil, 0, &UserError{Msg: "WAV 缺少 fmt 块"}
			}
			raw = body
			hasData = true
			break scan // 第一个 data 块之后的内容不再解析
		}
		pos += 8 + size
		if size%2 == 1 {
			pos++ // RIFF 规定奇数长度内容后补 1 字节对齐
		}
	}
	if !hasFmt || !hasData {
		return nil, 0, &UserError{Msg: "WAV 缺少 fmt 或 data 块"}
	}
	if len(raw) == 0 {
		return nil, 0, &UserError{Msg: "音频文件为空"}
	}

	var y []float64
	switch bits {
	case 8: // 无符号 8-bit，中点 128 为零
		y = make([]float64, len(raw))
		for i, b := range raw {
			y[i] = (float64(b) - 128.0) / 128.0
		}
	case 16:
		n := len(raw) / 2
		y = make([]float64, n)
		for i := range y {
			y[i] = float64(int16(binary.LittleEndian.Uint16(raw[2*i:]))) / 32768.0
		}
	case 24: // 3 字节小端有符号
		n := len(raw) / 3
		y = make([]float64, n)
		for i := range y {
			v := int(raw[3*i]) | int(raw[3*i+1])<<8 | int(raw[3*i+2])<<16
			if v&0x800000 != 0 {
				v -= 0x1000000
			}
			y[i] = float64(v) / 8388608.0
		}
	case 32:
		n := len(raw) / 4
		y = make([]float64, n)
		for i := range y {
			y[i] = float64(int32(binary.LittleEndian.Uint32(raw[4*i:]))) / 2147483648.0
		}
	default:
		return nil, 0, &UserError{Msg: fmt.Sprintf("不支持的 WAV 位深: %d bit", bits)}
	}

	if channels > 1 {
		// 多声道按帧取各声道平均，降为单声道
		frames := len(y) / channels
		mono := make([]float64, frames)
		for f := 0; f < frames; f++ {
			sum := 0.0
			for c := 0; c < channels; c++ {
				sum += y[f*channels+c]
			}
			mono[f] = sum / float64(channels)
		}
		y = mono
	}

	if rate <= 0 {
		return nil, 0, &UserError{Msg: "WAV 采样率无效"}
	}
	return y, rate, nil
}

// writeWAV 输出 16-bit 单声道 PCM WAV：标准 44 字节头 + 小端样本，
// 与 Python wave 模块写出的字节完全一致。截断（向零取整）而非四舍五入，
// 这一步影响与 Python 版的对齐结果，不能改。
func writeWAV(y []float64, sr int) []byte {
	n := len(y)
	buf := make([]byte, 44+2*n)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+2*n))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)           // fmt 块长度
	binary.LittleEndian.PutUint16(buf[20:22], 1)            // PCM
	binary.LittleEndian.PutUint16(buf[22:24], 1)            // 单声道
	binary.LittleEndian.PutUint32(buf[24:28], uint32(sr))   // 采样率
	binary.LittleEndian.PutUint32(buf[28:32], uint32(sr*2)) // 字节率 = 采样率 × 块对齐 × 2
	binary.LittleEndian.PutUint16(buf[32:34], 2)            // 块对齐（字节）
	binary.LittleEndian.PutUint16(buf[34:36], 16)           // 位深
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(2*n))
	for i, v := range y {
		if v > 1 {
			v = 1
		} else if v < -1 {
			v = -1
		}
		// 先钳到 [-1, 1] 再乘 32767 向零截断，对应 numpy 的 astype("<i2")
		binary.LittleEndian.PutUint16(buf[44+2*i:46+2*i], uint16(int16(v*32767)))
	}
	return buf
}
