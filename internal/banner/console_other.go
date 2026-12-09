//go:build !windows

package banner

// InitConsole 在类 Unix 终端中默认支持 ANSI 与 UTF-8。
func InitConsole(string) {}
