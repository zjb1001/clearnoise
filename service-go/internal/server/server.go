package server

// HTTP 服务层：路由、CORS、上传大小限制、并发限制、访问日志与 panic 兜底。
// 行为对应 Python 版的 service/app.py（Flask），对外接口不变：
//   GET  /health        健康检查
//   GET  /              状态页
//   GET  /favicon.ico   空图标
//   POST /api/denoise   上传 WAV，返回降噪后的 WAV
//
// 不用 encoding/json 与 text/template：这里只有两种固定结构的 JSON 和一个
// 只填几个常量的静态页，手写输出能让 exe 小约 2.8MB。

import (
	_ "embed"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/zjb1001/clearnoise/service-go/internal/denoise"
)

const (
	// AppName / ServiceName / Version / DefaultPort 与 Python 版一致，
	// 入口（cmd/clearvoice-service）的横幅也引用它们，不要重复定义
	AppName     = "清音 ClearVoice"
	ServiceName = "ClearVoiceService"
	Version     = "1.0.0"
	DefaultPort = 8765
	maxUploadMB = 200

	// 同时允许几个请求在做降噪。降噪是 CPU 密集操作，更多并发只会互相拖慢
	maxConcurrentDenoise = 2

	// 解析 multipart 时允许驻留内存的上限，文件超出部分落临时文件
	multipartFormMem = 32 << 20
)

// maxUploadBytes 请求体大小上限；测试里可以改小，用来验证 413
var maxUploadBytes int64 = 200 << 20

// 状态页内嵌进二进制，运行时不依赖磁盘上的文件
//
//go:embed status.html
var statusHTML string

// renderStatus 把占位符替换成实际值。端口固定，New 启动时渲染一次缓存即可。
// 待替换的值全部来自常量与端口，不含需要转义的内容
func renderStatus(port int) string {
	s := statusHTML
	s = strings.ReplaceAll(s, "{{.App}}", AppName)
	s = strings.ReplaceAll(s, "{{.Service}}", ServiceName)
	s = strings.ReplaceAll(s, "{{.Version}}", Version)
	s = strings.ReplaceAll(s, "{{.Port}}", strconv.Itoa(port))
	s = strings.ReplaceAll(s, "{{.MaxUploadMB}}", strconv.Itoa(maxUploadMB))
	return s
}

// corsHeaders 与 Python 版 after_request 逐字一致。
// 扩展在 chrome-extension:// 源下用 fetch 读取 X-* 响应头，少了这些头录音导出会失败
var corsHeaders = [][2]string{
	{"Access-Control-Allow-Origin", "*"},
	{"Access-Control-Allow-Methods", "GET, POST, OPTIONS"},
	{"Access-Control-Allow-Headers", "Content-Type"},
	{"Access-Control-Expose-Headers", "X-Engine, X-Processing-Ms, X-Duration-Sec, X-Sample-Rate, Content-Disposition"},
	{"Cache-Control", "no-store"},
}

// 错误文案与 Python 版逐字一致（413 的 200MB 是文案的一部分，不随 maxUploadBytes 变）
const (
	errNoFile    = "缺少上传文件，请使用 multipart 字段 file 上传 WAV。"
	errEmptyFile = "上传的音频为空。"
	errTooLarge  = "音频超过 200MB 上限。"
	errBadForm   = "无法解析上传的表单数据。"
)

// New 组装全部路由。生产传 denoise.ProcessWAV 与监听到的实际端口，测试传假函数，
// 让 HTTP 层的测试不依赖真实降噪耗时。
func New(process func([]byte, string, bool, string) (*denoise.ProcessResult, error), port int) http.Handler {
	s := &server{
		process:    process,
		port:       port,
		sem:        make(chan struct{}, maxConcurrentDenoise),
		statusPage: renderStatus(port),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("GET /{$}", s.handleIndex) // {$} 只匹配根路径，未注册的路径照常 404
	mux.HandleFunc("GET /favicon.ico", s.handleFavicon)
	mux.HandleFunc("POST /api/denoise", s.handleDenoise)
	return withCORS(withAccessLog(mux))
}

type server struct {
	process    func([]byte, string, bool, string) (*denoise.ProcessResult, error)
	port       int
	sem        chan struct{}
	statusPage string // 启动时渲染好的状态页
}

// withCORS 给每一个响应（成功、错误、404、405、OPTIONS）都加 CORS 头；
// OPTIONS 统一短路成 204 空正文，对应扩展发来的预检请求
func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		for _, kv := range corsHeaders {
			h.Set(kv[0], kv[1])
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// statusRecorder 记录下游写出的状态码，供访问日志使用
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (w *statusRecorder) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

// withAccessLog 在请求结束时打印一行仿 werkzeug 的访问日志。
// /health 被扩展高频轮询、/favicon.ico 由浏览器自动请求，都不打
func withAccessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" || r.URL.Path == "/favicon.ico" {
			next.ServeHTTP(w, r)
			return
		}
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		status := rec.status
		if status == 0 {
			status = http.StatusOK // 未显式 WriteHeader 的 200 响应
		}
		// werkzeug 只记主机名不带端口
		host := r.RemoteAddr
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		fmt.Fprintf(os.Stderr, "%s - - [%s] \"%s %s %s\" %d -\n",
			host, time.Now().Format("02/Jan/2006 15:04:05"), r.Method, r.URL.Path, r.Proto, status)
	})
}

// logLine 按 Python logging 的「[HH:MM:SS] LEVEL message」格式输出服务日志
func logLine(level, format string, args ...any) {
	fmt.Fprintf(os.Stderr, "[%s] %s %s\n", time.Now().Format("15:04:05"), level, fmt.Sprintf(format, args...))
}

// jsonString 编码带引号的 JSON 字符串字面量。消息都是我们自己生成的文本，
// 只需转义引号、反斜杠与控制字符；其余字节（中文、emoji）原样输出，不转 \uXXXX
func jsonString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '"':
			b.WriteString(`\"`)
		case c == '\\':
			b.WriteString(`\\`)
		case c == '\n':
			b.WriteString(`\n`)
		case c == '\r':
			b.WriteString(`\r`)
		case c == '\t':
			b.WriteString(`\t`)
		case c < 0x20:
			b.WriteString(fmt.Sprintf(`\u%04x`, c))
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// writeRawJSON 写出一个已拼好的 JSON 正文
func writeRawJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

// writeHealthJSON 手写 /health 的 JSON。键按字母排序，与 Python jsonify 的排序输出一致；
// maxUploadMB 报常量（Python 版也报常量），不随测试改小的 maxUploadBytes 变化
func writeHealthJSON(w http.ResponseWriter, status, port int) {
	body := `{"app":` + jsonString(AppName) +
		`,"demucs":false` +
		`,"engine":"spectral"` +
		`,"implementation":"go"` +
		`,"maxUploadMB":` + strconv.Itoa(maxUploadMB) +
		`,"noisereduce":false` +
		`,"ok":true` +
		`,"port":` + strconv.Itoa(port) +
		`,"service":` + jsonString(ServiceName) +
		`,"version":` + jsonString(Version) + `}` + "\n"
	writeRawJSON(w, status, body)
}

// writeAPIError 输出统一的错误 JSON，键按字母排序：error 在前、ok 在后
func writeAPIError(w http.ResponseWriter, status int, msg string) {
	writeRawJSON(w, status, `{"error":`+jsonString(msg)+`,"ok":false}`+"\n")
}

func (s *server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeHealthJSON(w, http.StatusOK, s.port)
}

func (s *server) handleIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, s.statusPage)
}

func (s *server) handleFavicon(w http.ResponseWriter, r *http.Request) {
	// 浏览器会自动请求图标，没有就回 204，避免当作错误
	w.WriteHeader(http.StatusNoContent)
}

// fileFromForm 取上传的文件字段，以 file 为主、audio 兼容旧客户端
// （对应 Python 的 request.files.get("file") or request.files.get("audio")）
func fileFromForm(form *multipart.Form) *multipart.FileHeader {
	if form == nil {
		return nil
	}
	for _, name := range []string{"file", "audio"} {
		if files := form.File[name]; len(files) > 0 {
			return files[0]
		}
	}
	return nil
}

// formatDurationSec 按 Python str() 的样子输出时长浮点数：
// 整数值也要带 .0（4.0 而不是 4），小数用最短表示（18.73 而不是 18.730）
func formatDurationSec(v float64) string {
	s := strconv.FormatFloat(v, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}

func (s *server) handleDenoise(w http.ResponseWriter, r *http.Request) {
	started := time.Now()

	// panic 兜底：处理过程中的任何 panic 都按 500 回给客户端，进程本身不能挂
	defer func() {
		if rec := recover(); rec != nil {
			logLine("ERROR", "降噪处理失败: panic: %v\n%s", rec, debug.Stack())
			writeAPIError(w, http.StatusInternalServerError, "处理失败: 内部错误")
		}
	}()

	// 超限会在解析阶段就失败（对应 Python 的 MAX_CONTENT_LENGTH）
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
	if err := r.ParseMultipartForm(multipartFormMem); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeAPIError(w, http.StatusRequestEntityTooLarge, errTooLarge)
			return
		}
		writeAPIError(w, http.StatusBadRequest, errBadForm)
		return
	}
	defer r.MultipartForm.RemoveAll() // 解析时落盘的临时文件，读完即删

	upload := fileFromForm(r.MultipartForm)
	if upload == nil {
		writeAPIError(w, http.StatusBadRequest, errNoFile)
		return
	}
	f, err := upload.Open()
	if err != nil {
		logLine("ERROR", "读取上传文件失败: %v", err)
		writeAPIError(w, http.StatusInternalServerError, "处理失败: "+err.Error())
		return
	}
	data, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeAPIError(w, http.StatusRequestEntityTooLarge, errTooLarge)
			return
		}
		logLine("ERROR", "读取上传文件失败: %v", err)
		writeAPIError(w, http.StatusInternalServerError, "处理失败: "+err.Error())
		return
	}
	if len(data) == 0 {
		writeAPIError(w, http.StatusBadRequest, errEmptyFile)
		return
	}

	// 参数解析与 Python 版一致：一律转小写，缺省值 medium / "1" / auto，
	// 引擎只在 auto / demucs / spectral 里取值，非法值按 auto 交给 ProcessWAV 处理
	strength := strings.ToLower(r.PostFormValue("strength"))
	if strength == "" {
		strength = "medium"
	}
	vocalRaw := strings.ToLower(r.PostFormValue("vocalFocus"))
	if vocalRaw == "" {
		vocalRaw = "1"
	}
	vocalFocus := true
	switch vocalRaw {
	case "0", "false", "off", "no":
		vocalFocus = false
	}
	engine := strings.ToLower(r.PostFormValue("engine"))
	if engine == "" {
		engine = "auto"
	}
	switch engine {
	case "auto", "demucs", "spectral":
	default:
		engine = "auto"
	}

	// 同时最多 2 个请求在做降噪，多的在这里排队等待
	s.sem <- struct{}{}
	defer func() { <-s.sem }()

	// 先记下输入长度：之后的日志不能引用 data，否则 200MB 内的输入字节
	// 在整个处理期间都无法回收，白占一份峰值内存
	inputLen := len(data)
	result, procErr := s.process(data, strength, vocalFocus, engine)
	data = nil // 处理期间不再需要输入字节，尽早解除引用
	if procErr != nil {
		var userErr *denoise.UserError
		if errors.As(procErr, &userErr) {
			logLine("WARNING", "拒绝无效音频: %s", userErr.Msg)
			writeAPIError(w, http.StatusBadRequest, userErr.Msg)
			return
		}
		logLine("ERROR", "降噪处理失败: %v", procErr)
		writeAPIError(w, http.StatusInternalServerError, "处理失败: "+procErr.Error())
		return
	}

	elapsedMs := time.Since(started).Milliseconds()
	logLine("INFO", "降噪完成 %.2fs 音频 / %d ms / 引擎 %s / %.1f KB -> %.1f KB",
		result.DurationSec, elapsedMs, result.Engine,
		float64(inputLen)/1024.0, float64(len(result.WAVBytes))/1024.0)

	wav := result.WAVBytes
	h := w.Header()
	h.Set("Content-Type", "audio/wav")
	h.Set("Content-Disposition", `attachment; filename="clearvoice-denoised.wav"`)
	h.Set("X-Engine", result.Engine)
	h.Set("X-Processing-Ms", strconv.FormatInt(elapsedMs, 10))
	h.Set("X-Duration-Sec", formatDurationSec(result.DurationSec))
	h.Set("X-Sample-Rate", strconv.Itoa(result.SampleRate))
	h.Set("Content-Length", strconv.Itoa(len(wav))) // 显式给出，避免 net/http 对大响应改用 chunked
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(wav)
}
