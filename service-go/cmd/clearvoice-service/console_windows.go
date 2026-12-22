package main

// Windows 控制台的默认输出代码页是 936（GBK），Go 直接往控制台写的 UTF-8 中文会显示成乱码。
// Python 版走的是 Windows 的 Unicode 控制台接口，没有这个问题；
// Go 版需要在启动时把输出代码页切到 UTF-8，退出前再恢复原值。

import (
	"os"
	"syscall"
)

var kernel32 = syscall.NewLazyDLL("kernel32.dll")

var (
	procGetConsoleOutputCP = kernel32.NewProc("GetConsoleOutputCP")
	procSetConsoleOutputCP = kernel32.NewProc("SetConsoleOutputCP")
)

// setupConsole 把控制台输出代码页切到 UTF-8（65001），返回恢复原代码页的函数。
// 标准输出不是终端（重定向到管道、文件）或本来就是 UTF-8 时不做任何修改：
// 前者的字节流本来就是 UTF-8，不该动接收方的代码页。
func setupConsole() func() {
	st, err := os.Stdout.Stat()
	if err != nil || st.Mode()&os.ModeCharDevice == 0 {
		return func() {}
	}
	orig, _, _ := procGetConsoleOutputCP.Call()
	if orig == 65001 {
		return func() {}
	}
	procSetConsoleOutputCP.Call(65001)
	return func() { procSetConsoleOutputCP.Call(orig) }
}
