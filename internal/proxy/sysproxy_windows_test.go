//go:build windows

package proxy

import (
	"testing"
)

func TestWindowsThreeTierAutoProxyAndDynamicToggle(t *testing.T) {
	origReader := readSystemProxyFn
	t.Cleanup(func() { readSystemProxyFn = origReader })

	// Isolate environment variables for deterministic 3-tier verification.
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(k, "")
	}

	var (
		sysEnabled  = true
		sysServer   = "127.0.0.1:7897"
		sysOverride = "<local>;localhost;127.*;192.168.*;*.corp.lan"
	)
	readSystemProxyFn = func() (bool, string, string) {
		return sysEnabled, sysServer, sysOverride
	}

	d := NewDialer("")

	// 1. Tier 3: Windows system proxy ON (single host:port)
	u, err := d.ResolveProxy("https", "oauth2.googleapis.com", "443", nil)
	if err != nil || u == nil || u.String() != "http://127.0.0.1:7897" {
		t.Fatalf("expected system proxy http://127.0.0.1:7897, got %v (err=%v)", u, err)
	}
	if sum := d.ActiveProxySummary(); sum != "自动跟随系统代理 (127.0.0.1:7897)" {
		t.Fatalf("unexpected summary with sysproxy ON: %q", sum)
	}

	// ProxyOverride & loopback bypass must go direct
	for _, bypassHost := range []string{"127.0.0.1", "localhost", "intranet", "192.168.1.5", "api.corp.lan"} {
		bu, err := d.ResolveProxy("https", bypassHost, "443", nil)
		if err != nil || bu != nil {
			t.Fatalf("expected bypass for %q, got %v (err=%v)", bypassHost, bu, err)
		}
	}

	// 2. Dynamic toggle OFF without restarting Dialer -> must go direct cleanly
	sysEnabled = false
	u, err = d.ResolveProxy("https", "oauth2.googleapis.com", "443", nil)
	if err != nil || u != nil {
		t.Fatalf("expected direct connection when sysproxy OFF, got %v (err=%v)", u, err)
	}
	if sum := d.ActiveProxySummary(); sum != "直连" {
		t.Fatalf("expected 直连 summary when sysproxy OFF, got %q", sum)
	}

	// 3. Dynamic toggle back ON with multi-protocol format ("http=...;https=...;socks=...")
	sysEnabled = true
	sysServer = "http=127.0.0.1:7890;https=127.0.0.1:7891;socks=127.0.0.1:7892"
	uHTTPS, err := d.ResolveProxy("https", "oauth2.googleapis.com", "443", nil)
	if err != nil || uHTTPS == nil || uHTTPS.String() != "http://127.0.0.1:7891" {
		t.Fatalf("expected https protocol proxy 7891, got %v (err=%v)", uHTTPS, err)
	}
	uHTTP, err := d.ResolveProxy("http", "example.com", "80", nil)
	if err != nil || uHTTP == nil || uHTTP.String() != "http://127.0.0.1:7890" {
		t.Fatalf("expected http protocol proxy 7890, got %v (err=%v)", uHTTP, err)
	}

	// 4. SOCKS-only Windows system proxy ("socks=127.0.0.1:10808")
	sysServer = "socks=127.0.0.1:10808"
	uSocks, err := d.ResolveProxy("https", "oauth2.googleapis.com", "443", nil)
	if err != nil || uSocks == nil || uSocks.String() != "socks5://127.0.0.1:10808" {
		t.Fatalf("expected socks5://127.0.0.1:10808, got %v (err=%v)", uSocks, err)
	}
	if sum := d.ActiveProxySummary(); sum != "自动跟随系统代理 (socks5://127.0.0.1:10808)" {
		t.Fatalf("unexpected socks summary: %q", sum)
	}

	// 5. Tier 2: Environment variable overrides Windows system proxy
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9999")
	uEnv, err := d.ResolveProxy("https", "oauth2.googleapis.com", "443", nil)
	if err != nil || uEnv == nil || uEnv.String() != "http://127.0.0.1:9999" {
		t.Fatalf("expected env proxy 9999 to override sysproxy, got %v (err=%v)", uEnv, err)
	}
	if sum := d.ActiveProxySummary(); sum != "环境变量代理 (http://127.0.0.1:9999)" {
		t.Fatalf("unexpected env summary: %q", sum)
	}

	// 6. Tier 1: Manual explicit proxy overrides both env and Windows system proxy
	d.SetExplicitProxy("socks5://127.0.0.1:6666")
	uMan, err := d.ResolveProxy("https", "oauth2.googleapis.com", "443", nil)
	if err != nil || uMan == nil || uMan.String() != "socks5://127.0.0.1:6666" {
		t.Fatalf("expected manual proxy 6666 to override all, got %v (err=%v)", uMan, err)
	}
	if sum := d.ActiveProxySummary(); sum != "手动代理 (socks5://127.0.0.1:6666)" {
		t.Fatalf("unexpected manual summary: %q", sum)
	}

	// Clear manual proxy -> immediately falls back to env
	d.SetExplicitProxy("")
	uBack, err := d.ResolveProxy("https", "oauth2.googleapis.com", "443", nil)
	if err != nil || uBack == nil || uBack.String() != "http://127.0.0.1:9999" {
		t.Fatalf("expected fallback to env proxy 9999 after clearing manual proxy, got %v (err=%v)", uBack, err)
	}
}
