//go:build windows

package banner

import (
	"os"
	"syscall"
	"unsafe"
)

const (
	enableVirtualTerminalProcessing = 0x0004
	cpUTF8                          = 65001
)

// InitConsole 在 Windows 控制台中自动开启 ANSI 颜色、UTF-8 编码并设置窗口标题。
func InitConsole(title string) {
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	getConsoleMode := kernel32.NewProc("GetConsoleMode")
	setConsoleMode := kernel32.NewProc("SetConsoleMode")
	setConsoleOutputCP := kernel32.NewProc("SetConsoleOutputCP")
	setConsoleCP := kernel32.NewProc("SetConsoleCP")
	setConsoleTitleW := kernel32.NewProc("SetConsoleTitleW")

	_, _, _ = setConsoleOutputCP.Call(uintptr(cpUTF8))
	_, _, _ = setConsoleCP.Call(uintptr(cpUTF8))

	for _, f := range []*os.File{os.Stdout, os.Stderr} {
		handle := syscall.Handle(f.Fd())
		var mode uint32
		r1, _, _ := getConsoleMode.Call(uintptr(handle), uintptr(unsafe.Pointer(&mode)))
		if r1 == 0 {
			continue
		}
		if mode&enableVirtualTerminalProcessing == 0 {
			_, _, _ = setConsoleMode.Call(uintptr(handle), uintptr(mode|enableVirtualTerminalProcessing))
		}
	}

	if title != "" {
		if ptr, err := syscall.UTF16PtrFromString(title); err == nil {
			_, _, _ = setConsoleTitleW.Call(uintptr(unsafe.Pointer(ptr)))
		}
	}
}
