package banner

import (
	"strings"
	"testing"
)

func TestBannerRenderWidthAndContent(t *testing.T) {
	for _, line := range strings.Split(asciiLogo, "\n") {
		if w := displayWidth(line); w > 80 {
			t.Fatalf("ASCII logo line exceeds 80 columns (%d): %s", w, line)
		}
	}
	out := Render(Info{
		ListenAddr:         "127.0.0.1:8787",
		Host:               "127.0.0.1",
		Port:               "8787",
		ReadyAccounts:      2,
		TotalAccounts:      3,
		PrefixCacheEnabled: true,
		Version:            "1.0.0",
	})
	for _, want := range []string{
		"原生 HTTP/2 多账号轮询池 (Robin2API)",
		"http://127.0.0.1:8787/v1/chat/completions",
		"http://127.0.0.1:8787/v1/messages",
		"http://127.0.0.1:8787/mcp",
		"2 个 (共 3 个)",
		"已开启 (Robin 1014 临时会话续传)",
		"[ 系统状态 ] 已成功启动 | 作者: VILK | 版本: v1.0.0",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("rendered banner missing %q:\n%s", want, out)
		}
	}
}
