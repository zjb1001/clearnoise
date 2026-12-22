package server

// HTTP 层的测试：CORS、各路由、上传校验、参数解析、并发限制。
// 降噪函数一律用假函数替换，测试不依赖真实降噪耗时；
// 另保留一个用真实 denoise.ProcessWAV 的集成用例兜底。

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zjb1001/clearnoise/service-go/internal/denoise"
)

// ---------------- 假降噪函数与请求工具 ----------------

// okBody 是成功路径假函数返回的固定 WAV 字节
var okBody = []byte("FAKE-WAV-DATA")

func okProcess([]byte, string, bool, string) (*denoise.ProcessResult, error) {
	return &denoise.ProcessResult{
		WAVBytes:    okBody,
		Engine:      "spectral",
		DurationSec: 4.0,
		SampleRate:  16000,
	}, nil
}

func startTestServer(t *testing.T, h http.Handler) string {
	t.Helper()
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return ts.URL
}

// testHandler 用默认端口组装 handler；HTTP 层的测试不关心端口值，统一用 DefaultPort
func testHandler(p func([]byte, string, bool, string) (*denoise.ProcessResult, error)) http.Handler {
	return New(p, DefaultPort)
}

func doRequestWithBody(t *testing.T, baseURL, method, target string, body []byte, contentType string) (*http.Response, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, baseURL+target, reader)
	if err != nil {
		t.Fatalf("构造请求 %s %s 失败: %v", method, target, err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("请求 %s %s 失败: %v", method, target, err)
	}
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读取 %s %s 响应体失败: %v", method, target, err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("关闭 %s %s 响应体失败: %v", method, target, err)
	}
	return resp, respBody
}

func doRequest(t *testing.T, baseURL, method, target string) (*http.Response, []byte) {
	t.Helper()
	return doRequestWithBody(t, baseURL, method, target, nil, "")
}

// buildMultipart 构造带一个文件字段（fieldName 为空则不发文件）与若干表单字段的
// multipart 请求体，返回请求体与对应的 Content-Type
func buildMultipart(t *testing.T, fieldName, fileName string, content []byte, fields map[string]string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	if fieldName != "" {
		fw, err := w.CreateFormFile(fieldName, fileName)
		if err != nil {
			t.Fatalf("创建文件字段失败: %v", err)
		}
		if _, err := fw.Write(content); err != nil {
			t.Fatalf("写入文件内容失败: %v", err)
		}
	}
	for k, v := range fields {
		if err := w.WriteField(k, v); err != nil {
			t.Fatalf("写入字段 %s 失败: %v", k, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("收尾 multipart 失败: %v", err)
	}
	return buf.Bytes(), w.FormDataContentType()
}

// ---------------- CORS ----------------

// wantCORSHeaders 是规格 4.5 节要求的五个头与取值
var wantCORSHeaders = [][2]string{
	{"Access-Control-Allow-Origin", "*"},
	{"Access-Control-Allow-Methods", "GET, POST, OPTIONS"},
	{"Access-Control-Allow-Headers", "Content-Type"},
	{"Access-Control-Expose-Headers", "X-Engine, X-Processing-Ms, X-Duration-Sec, X-Sample-Rate, Content-Disposition"},
	{"Cache-Control", "no-store"},
}

func checkCORS(t *testing.T, label string, resp *http.Response) {
	t.Helper()
	for _, kv := range wantCORSHeaders {
		if got := resp.Header.Get(kv[0]); got != kv[1] {
			t.Errorf("%s: %s = %q, 期望 %q", label, kv[0], got, kv[1])
		}
	}
}

// 每一个响应都要带 CORS 头：成功、400、500、404、405、OPTIONS（204）逐个验证
func TestCORSOnEveryResponse(t *testing.T) {
	userErrProcess := func([]byte, string, bool, string) (*denoise.ProcessResult, error) {
		return nil, &denoise.UserError{Msg: "音频太短（少于 50ms）"}
	}
	errProcess := func([]byte, string, bool, string) (*denoise.ProcessResult, error) {
		return nil, errors.New("boom")
	}
	denoiseBody, denoiseCT := buildMultipart(t, "file", "a.wav", []byte("wav-data"), nil)

	tests := []struct {
		name    string
		handler http.Handler
		method  string
		target  string
		body    []byte
		ct      string
		want    int
	}{
		{"GET /health", testHandler(okProcess), http.MethodGet, "/health", nil, "", http.StatusOK},
		{"GET /", testHandler(okProcess), http.MethodGet, "/", nil, "", http.StatusOK},
		{"GET /favicon.ico", testHandler(okProcess), http.MethodGet, "/favicon.ico", nil, "", http.StatusNoContent},
		{"POST /api/denoise 成功", testHandler(okProcess), http.MethodPost, "/api/denoise", denoiseBody, denoiseCT, http.StatusOK},
		{"POST /api/denoise 400", testHandler(userErrProcess), http.MethodPost, "/api/denoise", denoiseBody, denoiseCT, http.StatusBadRequest},
		{"POST /api/denoise 500", testHandler(errProcess), http.MethodPost, "/api/denoise", denoiseBody, denoiseCT, http.StatusInternalServerError},
		{"不存在的路径 404", testHandler(okProcess), http.MethodGet, "/no/such/page", nil, "", http.StatusNotFound},
		{"OPTIONS /api/denoise 204", testHandler(okProcess), http.MethodOptions, "/api/denoise", nil, "", http.StatusNoContent},
		{"POST /health 方法不允许 405", testHandler(okProcess), http.MethodPost, "/health", nil, "", http.StatusMethodNotAllowed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := startTestServer(t, tt.handler)
			resp, _ := doRequestWithBody(t, base, tt.method, tt.target, tt.body, tt.ct)
			if resp.StatusCode != tt.want {
				t.Errorf("状态码 = %d, 期望 %d", resp.StatusCode, tt.want)
			}
			checkCORS(t, tt.target, resp)
		})
	}
}

// ---------------- /health、/、/favicon.ico ----------------

func TestHealth(t *testing.T) {
	base := startTestServer(t, testHandler(okProcess))
	resp, body := doRequest(t, base, http.MethodGet, "/health")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码 = %d, 期望 %d", resp.StatusCode, http.StatusOK)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q, 期望 application/json", ct)
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v (%q)", err, body)
	}
	want := map[string]any{
		"ok":             true,
		"service":        "ClearVoiceService",
		"app":            "清音 ClearVoice",
		"version":        "1.0.0",
		"engine":         "spectral",
		"noisereduce":    false,
		"demucs":         false,
		"maxUploadMB":    float64(maxUploadMB),
		"port":           float64(DefaultPort),
		"implementation": "go",
	}
	if len(m) != len(want) {
		t.Errorf("字段数 = %d, 期望 %d, 实际: %v", len(m), len(want), m)
	}
	for k, v := range want {
		got, ok := m[k]
		if !ok {
			t.Errorf("缺少字段 %s", k)
			continue
		}
		if got != v {
			t.Errorf("字段 %s = %v, 期望 %v", k, got, v)
		}
	}
}

func TestIndexAndFavicon(t *testing.T) {
	base := startTestServer(t, testHandler(okProcess))

	t.Run("/ 返回状态页", func(t *testing.T) {
		resp, body := doRequest(t, base, http.MethodGet, "/")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("状态码 = %d, 期望 %d", resp.StatusCode, http.StatusOK)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "text/html; charset=utf-8" {
			t.Errorf("Content-Type = %q, 期望 %q", ct, "text/html; charset=utf-8")
		}
		page := string(body)
		for _, want := range []string{
			"清音 ClearVoice",
			fmt.Sprintf("http://127.0.0.1:%d", DefaultPort),
			"GET /health",
			"POST /api/denoise",
		} {
			if !strings.Contains(page, want) {
				t.Errorf("状态页缺少内容 %q", want)
			}
		}
	})

	t.Run("/favicon.ico 返回 204 空正文", func(t *testing.T) {
		resp, body := doRequest(t, base, http.MethodGet, "/favicon.ico")
		if resp.StatusCode != http.StatusNoContent {
			t.Errorf("状态码 = %d, 期望 %d", resp.StatusCode, http.StatusNoContent)
		}
		if len(body) != 0 {
			t.Errorf("期望空正文, 实际 %d 字节", len(body))
		}
	})
}

// ---------------- /api/denoise 的 400 ----------------

func TestDenoise400(t *testing.T) {
	base := startTestServer(t, testHandler(okProcess))

	assertJSONError := func(t *testing.T, resp *http.Response, body []byte, wantErr string) {
		t.Helper()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("状态码 = %d, 期望 %d", resp.StatusCode, http.StatusBadRequest)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Errorf("Content-Type = %q, 期望 application/json", ct)
		}
		var m struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		}
		if err := json.Unmarshal(body, &m); err != nil {
			t.Fatalf("响应体不是合法 JSON: %v (%q)", err, body)
		}
		if m.OK {
			t.Error("ok = true, 期望 false")
		}
		if m.Error != wantErr {
			t.Errorf("error = %q, 期望 %q", m.Error, wantErr)
		}
	}

	t.Run("没有文件字段", func(t *testing.T) {
		body, ct := buildMultipart(t, "", "", nil, map[string]string{"strength": "medium"})
		resp, respBody := doRequestWithBody(t, base, http.MethodPost, "/api/denoise", body, ct)
		assertJSONError(t, resp, respBody, errNoFile)
	})

	t.Run("文件内容为空", func(t *testing.T) {
		body, ct := buildMultipart(t, "file", "empty.wav", nil, nil)
		resp, respBody := doRequestWithBody(t, base, http.MethodPost, "/api/denoise", body, ct)
		assertJSONError(t, resp, respBody, errEmptyFile)
	})

	t.Run("不是 multipart 请求", func(t *testing.T) {
		resp, _ := doRequestWithBody(t, base, http.MethodPost, "/api/denoise", []byte("hello"), "text/plain")
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("状态码 = %d, 期望 %d", resp.StatusCode, http.StatusBadRequest)
		}
	})

	t.Run("ProcessWAV 返回 UserError 时正文原样透传", func(t *testing.T) {
		msg := "音频太短（少于 50ms）"
		h := testHandler(func([]byte, string, bool, string) (*denoise.ProcessResult, error) {
			return nil, &denoise.UserError{Msg: msg}
		})
		userBase := startTestServer(t, h)
		body, ct := buildMultipart(t, "file", "a.wav", []byte("short"), nil)
		resp, respBody := doRequestWithBody(t, userBase, http.MethodPost, "/api/denoise", body, ct)
		assertJSONError(t, resp, respBody, msg)
	})
}

// ---------------- 413 ----------------

func TestDenoise413(t *testing.T) {
	old := maxUploadBytes
	maxUploadBytes = 1024 // 改小上限，便于构造超限请求
	t.Cleanup(func() { maxUploadBytes = old })

	base := startTestServer(t, testHandler(okProcess))
	body, ct := buildMultipart(t, "file", "big.wav", bytes.Repeat([]byte("x"), 4096), nil)
	resp, respBody := doRequestWithBody(t, base, http.MethodPost, "/api/denoise", body, ct)
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("状态码 = %d, 期望 %d", resp.StatusCode, http.StatusRequestEntityTooLarge)
	}
	var m struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(respBody, &m); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v (%q)", err, respBody)
	}
	if m.Error != errTooLarge {
		t.Errorf("error = %q, 期望 %q", m.Error, errTooLarge)
	}
	checkCORS(t, "/api/denoise", resp)
}

// ---------------- 500 与 panic 兜底 ----------------

func TestDenoise500(t *testing.T) {
	assertJSON := func(t *testing.T, resp *http.Response, body []byte, wantErr string) {
		t.Helper()
		if resp.StatusCode != http.StatusInternalServerError {
			t.Fatalf("状态码 = %d, 期望 %d", resp.StatusCode, http.StatusInternalServerError)
		}
		var m struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(body, &m); err != nil {
			t.Fatalf("响应体不是合法 JSON: %v (%q)", err, body)
		}
		if m.Error != wantErr {
			t.Errorf("error = %q, 期望 %q", m.Error, wantErr)
		}
	}
	body, ct := buildMultipart(t, "file", "a.wav", []byte("wav-data"), nil)

	t.Run("普通错误回 500", func(t *testing.T) {
		h := testHandler(func([]byte, string, bool, string) (*denoise.ProcessResult, error) {
			return nil, errors.New("boom")
		})
		base := startTestServer(t, h)
		resp, respBody := doRequestWithBody(t, base, http.MethodPost, "/api/denoise", body, ct)
		assertJSON(t, resp, respBody, "处理失败: boom")
	})

	t.Run("panic 回 500 且进程不崩", func(t *testing.T) {
		h := testHandler(func([]byte, string, bool, string) (*denoise.ProcessResult, error) {
			panic("kaboom")
		})
		base := startTestServer(t, h)
		resp, respBody := doRequestWithBody(t, base, http.MethodPost, "/api/denoise", body, ct)
		assertJSON(t, resp, respBody, "处理失败: 内部错误")
		// 再发一次请求：服务器应继续工作，而不是 panic 后崩溃
		resp2, _ := doRequestWithBody(t, base, http.MethodPost, "/api/denoise", body, ct)
		if resp2.StatusCode != http.StatusInternalServerError {
			t.Errorf("第二次请求状态码 = %d, 期望 %d", resp2.StatusCode, http.StatusInternalServerError)
		}
	})
}

// ---------------- 参数解析 ----------------

func TestDenoiseParams(t *testing.T) {
	type call struct {
		data       []byte
		strength   string
		vocalFocus bool
		engine     string
	}
	cases := []struct {
		name         string
		fields       map[string]string
		fieldName    string // 文件字段名，audio 验证兼容旧字段
		wantStrength string
		wantVocal    bool
		wantEngine   string
	}{
		{"全部缺省", nil, "file", "medium", true, "auto"},
		{"vocalFocus=0", map[string]string{"vocalFocus": "0"}, "file", "medium", false, "auto"},
		{"vocalFocus=false", map[string]string{"vocalFocus": "false"}, "file", "medium", false, "auto"},
		{"vocalFocus=off", map[string]string{"vocalFocus": "off"}, "file", "medium", false, "auto"},
		{"vocalFocus=no", map[string]string{"vocalFocus": "no"}, "file", "medium", false, "auto"},
		{"vocalFocus=1", map[string]string{"vocalFocus": "1"}, "file", "medium", true, "auto"},
		{"vocalFocus=yes", map[string]string{"vocalFocus": "yes"}, "file", "medium", true, "auto"},
		{"vocalFocus=TRUE 大写视为真", map[string]string{"vocalFocus": "TRUE"}, "file", "medium", true, "auto"},
		{"vocalFocus=OFF 大写视为假", map[string]string{"vocalFocus": "OFF"}, "file", "medium", false, "auto"},
		{"strength 大写转小写", map[string]string{"strength": "STRONG"}, "file", "strong", true, "auto"},
		{"engine=DEMUCS 大写转小写", map[string]string{"engine": "DEMUCS"}, "file", "medium", true, "demucs"},
		{"engine=spectral 原样传递", map[string]string{"engine": "spectral"}, "file", "medium", true, "spectral"},
		{"engine 非法值回落 auto", map[string]string{"engine": "bogus"}, "file", "medium", true, "auto"},
		{"字段名 audio 兼容", nil, "audio", "medium", true, "auto"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			var got call
			h := testHandler(func(data []byte, strength string, vocalFocus bool, engine string) (*denoise.ProcessResult, error) {
				mu.Lock()
				defer mu.Unlock()
				got = call{data: append([]byte(nil), data...), strength: strength, vocalFocus: vocalFocus, engine: engine}
				return okProcess(nil, "", false, "")
			})
			base := startTestServer(t, h)
			content := []byte("wav-data")
			body, ct := buildMultipart(t, tt.fieldName, "a.wav", content, tt.fields)
			resp, _ := doRequestWithBody(t, base, http.MethodPost, "/api/denoise", body, ct)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("状态码 = %d, 期望 %d", resp.StatusCode, http.StatusOK)
			}
			mu.Lock()
			defer mu.Unlock()
			if !bytes.Equal(got.data, content) {
				t.Errorf("收到的音频数据不匹配: %q", got.data)
			}
			if got.strength != tt.wantStrength {
				t.Errorf("strength = %q, 期望 %q", got.strength, tt.wantStrength)
			}
			if got.vocalFocus != tt.wantVocal {
				t.Errorf("vocalFocus = %v, 期望 %v", got.vocalFocus, tt.wantVocal)
			}
			if got.engine != tt.wantEngine {
				t.Errorf("engine = %q, 期望 %q", got.engine, tt.wantEngine)
			}
		})
	}
}

// ---------------- 成功响应 ----------------

func TestDenoiseSuccessHeaders(t *testing.T) {
	base := startTestServer(t, testHandler(okProcess))
	body, ct := buildMultipart(t, "file", "a.wav", []byte("wav-data"), nil)
	resp, respBody := doRequestWithBody(t, base, http.MethodPost, "/api/denoise", body, ct)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码 = %d, 期望 %d", resp.StatusCode, http.StatusOK)
	}
	if got := resp.Header.Get("Content-Type"); got != "audio/wav" {
		t.Errorf("Content-Type = %q, 期望 %q", got, "audio/wav")
	}
	wantHeaders := map[string]string{
		"Content-Disposition": `attachment; filename="clearvoice-denoised.wav"`,
		"X-Engine":            "spectral",
		"X-Duration-Sec":      "4.0", // 整数时长也要带 .0，同 Python str() 的输出
		"X-Sample-Rate":       "16000",
	}
	for k, want := range wantHeaders {
		if got := resp.Header.Get(k); got != want {
			t.Errorf("%s = %q, 期望 %q", k, got, want)
		}
	}
	if ms, err := strconv.Atoi(resp.Header.Get("X-Processing-Ms")); err != nil || ms < 0 {
		t.Errorf("X-Processing-Ms = %q, 期望非负整数", resp.Header.Get("X-Processing-Ms"))
	}
	if !bytes.Equal(respBody, okBody) {
		t.Errorf("响应正文与假函数返回不一致: got %q want %q", respBody, okBody)
	}
}

func TestFormatDurationSec(t *testing.T) {
	tests := []struct {
		in   float64
		want string
	}{
		{4.0, "4.0"},
		{18.73, "18.73"},
		{0.05, "0.05"},
		{100.0, "100.0"},
		{3.523, "3.523"},
		{0.123, "0.123"},
		{0, "0.0"},
	}
	for _, tt := range tests {
		if got := formatDurationSec(tt.in); got != tt.want {
			t.Errorf("formatDurationSec(%v) = %q, 期望 %q", tt.in, got, tt.want)
		}
	}
}

// 状态页在启动时渲染一次缓存：渲染结果不能残留任何占位符
func TestRenderStatus(t *testing.T) {
	page := renderStatus(DefaultPort)
	if strings.Contains(page, "{{") {
		t.Error("状态页仍有未替换的占位符")
	}
	for _, want := range []string{
		AppName,
		ServiceName,
		"v" + Version,
		fmt.Sprintf("http://127.0.0.1:%d", DefaultPort),
		strconv.Itoa(maxUploadMB) + " MB",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("状态页缺少 %q", want)
		}
	}
}

// jsonString 的转义必须能被标准 JSON 解析还原；中文与 emoji 原样保留，不转 \uXXXX
func TestJSONString(t *testing.T) {
	raw := "引号\"反斜杠\\换行\n回车\r制表\t控制\x01中文与emoji😀"
	encoded := jsonString(raw)
	var decoded string
	if err := json.Unmarshal([]byte(encoded), &decoded); err != nil {
		t.Fatalf("jsonString 输出不是合法 JSON: %v (%q)", err, encoded)
	}
	if decoded != raw {
		t.Errorf("转义后解码不一致: got %q want %q", decoded, raw)
	}
	if !strings.Contains(encoded, "中文与emoji😀") {
		t.Errorf("非 ASCII 字符不应被转义: %q", encoded)
	}
}

// 黑盒复核：含特殊字符的错误消息经 HTTP 响应输出后，
// 必须仍能被 encoding/json 解析回原字符串
func TestDenoiseErrorMessageEscaping(t *testing.T) {
	msg := "带\"引号\"、反斜杠\\、换行\n、制表\t与控制字符\x01，中文与emoji😀"
	h := testHandler(func([]byte, string, bool, string) (*denoise.ProcessResult, error) {
		return nil, &denoise.UserError{Msg: msg}
	})
	base := startTestServer(t, h)
	body, ct := buildMultipart(t, "file", "a.wav", []byte("wav-data"), nil)
	resp, respBody := doRequestWithBody(t, base, http.MethodPost, "/api/denoise", body, ct)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, 期望 %d", resp.StatusCode, http.StatusBadRequest)
	}
	var m struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(respBody, &m); err != nil {
		t.Fatalf("错误响应不是合法 JSON: %v (%q)", err, respBody)
	}
	if m.Error != msg {
		t.Errorf("error 解码不一致: got %q want %q", m.Error, msg)
	}
	if !strings.Contains(string(respBody), "中文与emoji😀") {
		t.Errorf("非 ASCII 字符不应转义: %q", respBody)
	}
}

// ---------------- 集成：真实 ProcessWAV ----------------

// buildPCM16WAV 按 denoise 包 writeWAV 的字节布局拼一个 16-bit 单声道 WAV
// （标准 44 字节头 + 小端样本），供集成测试构造上传内容——writeWAV 未导出，包外拿不到
func buildPCM16WAV(y []float64, sr int) []byte {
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
	binary.LittleEndian.PutUint32(buf[28:32], uint32(sr*2)) // 字节率
	binary.LittleEndian.PutUint16(buf[32:34], 2)            // 块对齐
	binary.LittleEndian.PutUint16(buf[34:36], 16)           // 位深
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(2*n))
	for i, v := range y {
		if v > 1 {
			v = 1
		} else if v < -1 {
			v = -1
		}
		binary.LittleEndian.PutUint16(buf[44+2*i:46+2*i], uint16(int16(v*32767)))
	}
	return buf
}

// decodePCM16WAV 解析 16-bit PCM WAV，返回样本与采样率，用于复核响应正文
// （readWAV 未导出，包外拿不到；服务只会输出这种格式）
func decodePCM16WAV(data []byte) ([]float64, int, error) {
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
	out := make([]float64, n)
	for i := range out {
		out[i] = float64(int16(binary.LittleEndian.Uint16(raw[2*i:]))) / 32768.0
	}
	return out, sr, nil
}

// 用真实 ProcessWAV 处理一小段正弦波，覆盖解析、处理到 WAV 输出的完整链路
func TestDenoiseIntegrationRealProcess(t *testing.T) {
	base := startTestServer(t, testHandler(denoise.ProcessWAV))

	sr := 16000
	n := int(0.2 * float64(sr)) // 0.2 秒，高于 50ms 的最短音频限制
	y := make([]float64, n)
	for i := range y {
		y[i] = math.Sin(2*math.Pi*440*float64(i)/float64(sr)) * 0.5
	}
	upload, ct := buildMultipart(t, "file", "sine.wav", buildPCM16WAV(y, sr), map[string]string{"strength": "medium"})
	resp, respBody := doRequestWithBody(t, base, http.MethodPost, "/api/denoise", upload, ct)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码 = %d, 期望 %d, 正文: %q", resp.StatusCode, http.StatusOK, respBody)
	}
	if got := resp.Header.Get("X-Engine"); got != "spectral" {
		t.Errorf("X-Engine = %q, 期望 %q", got, "spectral")
	}
	if got := resp.Header.Get("X-Duration-Sec"); got != "0.2" {
		t.Errorf("X-Duration-Sec = %q, 期望 %q", got, "0.2")
	}
	samples, gotSR, err := decodePCM16WAV(respBody)
	if err != nil {
		t.Fatalf("响应正文不是可解析的 WAV: %v", err)
	}
	if gotSR != sr {
		t.Errorf("输出采样率 = %d, 期望 %d", gotSR, sr)
	}
	if len(samples) == 0 {
		t.Error("输出采样为空")
	}
}

// ---------------- 并发限制 ----------------

// 同时最多 2 个请求进入降噪，其余排队；放行后全部成功
func TestDenoiseConcurrencyLimit(t *testing.T) {
	const total = 5
	entered := make(chan struct{}, total) // 假函数每进入一次发一个信号
	release := make(chan struct{})
	blocking := func([]byte, string, bool, string) (*denoise.ProcessResult, error) {
		entered <- struct{}{}
		<-release
		return okProcess(nil, "", false, "")
	}
	base := startTestServer(t, testHandler(blocking))
	body, ct := buildMultipart(t, "file", "a.wav", []byte("wav-data"), nil)

	statuses := make(chan int, total)
	for i := 0; i < total; i++ {
		go func() {
			resp, err := http.Post(base+"/api/denoise", ct, bytes.NewReader(body))
			if err != nil {
				statuses <- -1
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			statuses <- resp.StatusCode
		}()
	}

	// 等待前两个请求进入假函数
	deadline := time.Now().Add(5 * time.Second)
	for len(entered) < maxConcurrentDenoise && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(entered) != maxConcurrentDenoise {
		t.Fatalf("进入假函数的请求数 = %d, 期望 %d", len(entered), maxConcurrentDenoise)
	}
	// 稳定片刻，确认没有第三个请求同时进入
	time.Sleep(100 * time.Millisecond)
	if len(entered) != maxConcurrentDenoise {
		t.Fatalf("并发限制失效: %d 个请求同时进入假函数", len(entered))
	}

	close(release) // 全部放行
	for i := 0; i < total; i++ {
		select {
		case st := <-statuses:
			if st != http.StatusOK {
				t.Errorf("状态码 = %d, 期望 %d", st, http.StatusOK)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("等待第 %d 个响应超时", i+1)
		}
	}
}
