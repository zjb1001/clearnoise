package main

// 启动器：读端口环境变量、打印横幅、监听 127.0.0.1 并启动 HTTP 服务。
// 交互行为与 Python 版一致：端口被占时给出可读提示，
// 双击运行的窗口等一次回车再退出，避免用户来不及看到错误信息。

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"

	"github.com/zjb1001/clearnoise/service-go/internal/denoise"
	"github.com/zjb1001/clearnoise/service-go/internal/server"
)

// os.Exit 会跳过 defer，所以代码页的恢复在两条出口路径上都要显式执行：
// 正常返回在 main 末尾恢复；Ctrl+C 的默认终止不会跑任何 defer，
// 需要捕获信号、先恢复再退出，否则关掉服务后控制台会一直留在 UTF-8 代码页。
func main() {
	restore := setupConsole()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	go func() {
		<-sig
		restore()
		os.Exit(130) // 128 + SIGINT(2)，沿用 Unix 惯例
	}()

	code := run()
	restore()
	os.Exit(code)
}

func run() int {
	port := server.DefaultPort
	if raw := os.Getenv("CLEARVOICE_PORT"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil {
			fmt.Printf("[错误] CLEARVOICE_PORT 必须是整数，当前: %s\n", raw)
			return 1
		}
		port = v
	}

	printBanner(port)

	ln, err := listen(port)
	if err != nil {
		fmt.Printf("\n[错误] 无法监听端口 %d: %v\n", port, err)
		fmt.Println("可能已有另一个清音服务在运行，或端口被其他程序占用。")
		waitEnterOnTerminal()
		return 1
	}
	defer ln.Close()

	// health 与状态页要报告实际端口；本服务不做端口回退，这里就等于配置的端口
	actualPort := ln.Addr().(*net.TCPAddr).Port

	srv := &http.Server{
		ReadHeaderTimeout: 30 * time.Second, // 慢客户端不能无限期占住连接
		Handler:           server.New(denoise.ProcessWAV, actualPort),
	}
	if err := srv.Serve(ln); err != nil {
		fmt.Printf("服务器异常退出: %v\n", err)
		return 1
	}
	return 0
}

// listen 只绑定 127.0.0.1：服务只供本机的浏览器扩展访问，不暴露到局域网
func listen(port int) (net.Listener, error) {
	return net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
}

// printBanner 与 Python 版逐字一致；分隔线固定 56 个等号
func printBanner(port int) {
	line := strings.Repeat("=", 56)
	fmt.Println(line)
	fmt.Printf("  %s · 本地降噪服务 %s v%s\n", server.AppName, server.ServiceName, server.Version)
	fmt.Printf("  监听地址: http://127.0.0.1:%d\n", port)
	// Go 版只有内置的谱降噪引擎（Python 版装了 demucs 时才显示 demucs）
	fmt.Println("  降噪引擎: spectral")
	fmt.Println("  浏览器打开上面的地址可查看服务状态")
	fmt.Println("  保持此窗口运行，然后在 Chrome 中打开「清音」扩展")
	fmt.Println(line)
	fmt.Println()
}

// waitEnterOnTerminal 在交互式窗口里等一次回车；
// 标准输入不是终端（脚本、重定向）时直接返回，不阻塞自动化调用
func waitEnterOnTerminal() {
	st, err := os.Stdin.Stat()
	if err != nil || st.Mode()&os.ModeCharDevice == 0 {
		return
	}
	fmt.Println("按回车键退出...")
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
}
