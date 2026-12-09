//go:build android

package proxy

import (
	"context"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

// init 为 Android 无 CGO 纯 Go 二进制注入自定义 DNS 解析器：
// Android 系统不存在 /etc/resolv.conf，默认纯 Go 解析器会退回 [::1]:53 导致域名解析失败。
// 优先使用宿主页通过 ROBIN_DNS_SERVERS 注入的当前网络/VPN DNS（兼容 Clash Fake-IP），
// 并自动附加公共 DNS 作为兜底。
func init() {
	servers := collectAndroidDNSServers()
	var rr uint64
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			d := &net.Dialer{Timeout: 4 * time.Second}
			idx := int(atomic.AddUint64(&rr, 1)-1) % len(servers)
			// 优先尝试轮询目标，失败时顺次尝试其余 DNS 服务器。
			var lastErr error
			for i := 0; i < len(servers); i++ {
				target := servers[(idx+i)%len(servers)]
				conn, err := d.DialContext(ctx, network, target)
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			return nil, lastErr
		},
	}
}

func collectAndroidDNSServers() []string {
	seen := make(map[string]bool)
	var out []string
	add := func(raw string) {
		s := strings.TrimSpace(raw)
		if s == "" {
			return
		}
		if _, _, err := net.SplitHostPort(s); err != nil {
			s = net.JoinHostPort(strings.Trim(s, "[]"), "53")
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	if envDNS := strings.TrimSpace(os.Getenv("ROBIN_DNS_SERVERS")); envDNS != "" {
		for _, item := range strings.Split(envDNS, ",") {
			add(item)
		}
	}
	// 兜底公共 DNS（Clash/v2rayNG TUN 模式会自动劫持 53 端口；直连网络也可正常解析）。
	add("8.8.8.8:53")
	add("1.1.1.1:53")
	add("223.5.5.5:53")
	return out
}
