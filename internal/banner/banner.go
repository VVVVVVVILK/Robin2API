package banner

import (
	"fmt"
	"io"
	"strings"
	"unicode"
)

const (
	ansiGreen       = "\033[32m"
	ansiBrightGreen = "\033[92m"
	ansiReset       = "\033[0m"
)

// 宽度 66 列（严格控制在 80 列以内），防止终端换行错位。
const asciiLogo = ` ██████╗  ██████╗ ██████╗ ██╗███╗   ██╗██████╗  █████╗ ██████╗ ██╗
 ██╔══██╗██╔═══██╗██╔══██╗██║████╗  ██║╚════██╗██╔══██╗██╔══██╗██║
 ██████╔╝██║   ██║██████╔╝██║██╔██╗ ██║ █████╔╝███████║██████╔╝██║
 ██╔══██╗██║   ██║██╔══██╗██║██║╚██╗██║██╔═══╝ ██╔══██║██╔═══╝ ██║
 ██║  ██║╚██████╔╝██████╔╝██║██║ ╚████║███████╗██║  ██║██║     ██║
 ╚═╝  ╚═╝ ╚═════╝ ╚═════╝ ╚═╝╚═╝  ╚═══╝╚══════╝╚═╝  ╚═╝╚═╝     ╚═╝`

// Info 描述启动横幅中展示的动态运行状态。
type Info struct {
	ListenAddr         string
	Host               string
	Port               string
	ReadyAccounts      int
	TotalAccounts      int
	PrefixCacheEnabled bool
	Version            string
}

// Render 渲染完整的绿色 ANSI 启动横幅文本。
func Render(info Info) string {
	host := strings.TrimSpace(info.Host)
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	port := strings.TrimSpace(info.Port)
	if port == "" {
		port = "8787"
	}
	ver := strings.TrimSpace(info.Version)
	if ver == "" {
		ver = "v1.1.0"
	} else if !strings.HasPrefix(ver, "v") {
		ver = "v" + ver
	}
	listenAddr := strings.TrimSpace(info.ListenAddr)
	if listenAddr == "" {
		listenAddr = host + ":" + port
	}

	cacheText := "未开启"
	if info.PrefixCacheEnabled {
		cacheText = "已开启 (Robin 1014 临时会话续传)"
	}

	readyText := fmt.Sprintf("%d 个 (共 %d 个)", info.ReadyAccounts, info.TotalAccounts)

	rows := [][2]string{
		{"运行模式：", "原生 HTTP/2 多账号轮询池 (Robin2API)"},
		{"管理控制台：", fmt.Sprintf("http://%s:%s", host, port)},
		{"OpenAI 接口：", fmt.Sprintf("http://%s:%s/v1/chat/completions", host, port)},
		{"Anthropic：", fmt.Sprintf("http://%s:%s/v1/messages", host, port)},
		{"MCP 接口：", fmt.Sprintf("http://%s:%s/mcp", host, port)},
		{"就绪账号：", readyText},
		{"Prefix-Cache：", cacheText},
		{"监听地址：", listenAddr},
	}

	const labelColWidth = 15
	innerWidth := 68
	formatted := make([]string, 0, len(rows))
	for _, r := range rows {
		line := "  " + padRightDisplay(r[0], labelColWidth) + r[1]
		if w := displayWidth(line) + 2; w > innerWidth {
			innerWidth = w
		}
		formatted = append(formatted, line)
	}

	var b strings.Builder
	b.WriteString("\n")
	b.WriteString(ansiBrightGreen)
	b.WriteString(asciiLogo)
	b.WriteString("\n\n")
	b.WriteString(ansiGreen)
	b.WriteString("┌")
	b.WriteString(strings.Repeat("─", innerWidth))
	b.WriteString("┐\n")
	for _, line := range formatted {
		b.WriteString("│")
		b.WriteString(padRightDisplay(line, innerWidth))
		b.WriteString("│\n")
	}
	b.WriteString("└")
	b.WriteString(strings.Repeat("─", innerWidth))
	b.WriteString("┘\n\n")
	b.WriteString(ansiBrightGreen)
	b.WriteString(fmt.Sprintf("[ 系统状态 ] 已成功启动 | 作者: VILK | 版本: %s", ver))
	b.WriteString(ansiReset)
	b.WriteString("\n")
	return b.String()
}

// Print 初始化终端 ANSI/UTF-8/标题并将启动横幅打印至目标输出流。
func Print(w io.Writer, info Info) {
	InitConsole("Robin2API (by VILK)")
	_, _ = io.WriteString(w, Render(info))
}

func displayWidth(s string) int {
	width := 0
	for _, r := range s {
		if isWideRune(r) {
			width += 2
		} else {
			width++
		}
	}
	return width
}

func padRightDisplay(s string, targetWidth int) string {
	w := displayWidth(s)
	if w >= targetWidth {
		return s
	}
	return s + strings.Repeat(" ", targetWidth-w)
}

func isWideRune(r rune) bool {
	if r < 0x1100 {
		return false
	}
	if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r) {
		return true
	}
	switch {
	case r >= 0x3000 && r <= 0x303F:
		return true
	case r >= 0xFF00 && r <= 0xFF60:
		return true
	case r >= 0xFFE0 && r <= 0xFFE6:
		return true
	}
	return false
}
