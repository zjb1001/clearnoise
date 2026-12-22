package main

// 入口层的测试：控制台代码页在重定向下不做修改、端口监听与退出码。

import (
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
)

// ---------------- 控制台代码页 ----------------

// 标准输出被重定向（管道、文件）时 setupConsole 必须是空操作：
// 返回的恢复函数可以直接调用，且不应改动任何控制台状态。
// go test 下输出本来就被捕获，这里再用管道把前提固定下来。
func TestSetupConsoleNoopWhenStdoutRedirected(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("创建管道失败: %v", err)
	}
	defer func() {
		_ = r.Close()
		_ = w.Close()
	}()
	// 前提：管道不是字符设备，确实落入重定向分支
	if st, statErr := w.Stat(); statErr != nil || st.Mode()&os.ModeCharDevice != 0 {
		t.Fatalf("前提不成立: 管道不应是字符设备 (err=%v)", statErr)
	}
	old := os.Stdout
	os.Stdout = w
	restore := setupConsole()
	os.Stdout = old
	if restore == nil {
		t.Fatal("setupConsole 返回 nil，期望可调用的恢复函数")
	}
	restore() // 重定向分支的恢复函数应是空操作，调用不应 panic
}

// ---------------- 端口监听 ----------------

func TestListenPortConflict(t *testing.T) {
	// 先用 :0 找一个系统保证空闲的端口
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("分配临时端口失败: %v", err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	if err := probe.Close(); err != nil {
		t.Fatalf("释放临时端口失败: %v", err)
	}

	ln1, err := listen(port)
	if err != nil {
		t.Fatalf("第一次监听 %d 失败: %v", port, err)
	}
	t.Cleanup(func() { _ = ln1.Close() })

	_, err = listen(port)
	if err == nil {
		t.Fatal("期望第二次监听同端口失败, 实际成功")
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("127.0.0.1:%d", port)) {
		t.Errorf("错误信息应包含监听地址, 实际: %v", err)
	}
}

// 端口环境变量不是整数时 run 返回退出码 1，且不会走到监听
func TestRunInvalidPort(t *testing.T) {
	t.Setenv("CLEARVOICE_PORT", "abc")
	if code := run(); code != 1 {
		t.Errorf("run() = %d, 期望 1", code)
	}
}
