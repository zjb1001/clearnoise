//go:build !windows

package main

// 非 Windows 的终端本身就是 UTF-8，无需切换代码页；
// 这个空实现只是为了保证在其它系统上也能编译。
func setupConsole() func() { return func() {} }
