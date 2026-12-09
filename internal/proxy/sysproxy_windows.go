//go:build windows

package proxy

import (
	"net"
	"strings"
	"syscall"
	"unsafe"
)

var (
	advapi32            = syscall.NewLazyDLL("advapi32.dll")
	procRegOpenKeyExW   = advapi32.NewProc("RegOpenKeyExW")
	procRegQueryValueEx = advapi32.NewProc("RegQueryValueExW")
	procRegCloseKey     = advapi32.NewProc("RegCloseKey")
)

const (
	hkeyCurrentUser = uintptr(0x80000001)
	keyQueryValue   = uintptr(0x0001)
	regSZ           = 1
	regExpandSZ     = 2
	regDword        = 4
)

// readSystemProxyFn is overridable in tests so Windows Registry toggling can be
// verified deterministically without modifying the host OS registry.
var readSystemProxyFn = readWindowsProxyRegistry

// DetectSystemProxy reads the Windows Internet Settings system proxy from HKCU
// dynamically on each call using pure stdlib Win32 calls (no third-party dependencies).
// Returns "" if system proxy is disabled, unset, or bypassed for targetHost.
func DetectSystemProxy(scheme, targetHost string) string {
	if isLoopbackHost(targetHost) {
		return ""
	}
	enabled, server, override := readSystemProxyFn()
	if !enabled || server == "" {
		return ""
	}
	if targetHost != "" && matchesWindowsProxyOverride(targetHost, override) {
		return ""
	}
	return selectWindowsProxyServer(scheme, server)
}

func readWindowsProxyRegistry() (enabled bool, server, override string) {
	subKey, err := syscall.UTF16PtrFromString(`Software\Microsoft\Windows\CurrentVersion\Internet Settings`)
	if err != nil {
		return false, "", ""
	}
	var hKey uintptr
	r1, _, _ := procRegOpenKeyExW.Call(
		hkeyCurrentUser,
		uintptr(unsafe.Pointer(subKey)),
		0,
		keyQueryValue,
		uintptr(unsafe.Pointer(&hKey)),
	)
	if r1 != 0 {
		return false, "", ""
	}
	defer procRegCloseKey.Call(hKey)

	if v, ok := regQueryDWORD(hKey, "ProxyEnable"); ok && v != 0 {
		enabled = true
	}
	if !enabled {
		return false, "", ""
	}
	server, _ = regQueryString(hKey, "ProxyServer")
	override, _ = regQueryString(hKey, "ProxyOverride")
	return enabled, strings.TrimSpace(server), strings.TrimSpace(override)
}

func regQueryDWORD(hKey uintptr, name string) (uint32, bool) {
	valName, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return 0, false
	}
	var typ uint32
	var data uint32
	size := uint32(unsafe.Sizeof(data))
	r1, _, _ := procRegQueryValueEx.Call(
		hKey,
		uintptr(unsafe.Pointer(valName)),
		0,
		uintptr(unsafe.Pointer(&typ)),
		uintptr(unsafe.Pointer(&data)),
		uintptr(unsafe.Pointer(&size)),
	)
	if r1 != 0 || typ != regDword {
		return 0, false
	}
	return data, true
}

func regQueryString(hKey uintptr, name string) (string, bool) {
	valName, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return "", false
	}
	var typ uint32
	var size uint32
	r1, _, _ := procRegQueryValueEx.Call(
		hKey,
		uintptr(unsafe.Pointer(valName)),
		0,
		uintptr(unsafe.Pointer(&typ)),
		0,
		uintptr(unsafe.Pointer(&size)),
	)
	if r1 != 0 || size == 0 || (typ != regSZ && typ != regExpandSZ) {
		return "", false
	}
	buf := make([]uint16, (size+1)/2)
	r1, _, _ = procRegQueryValueEx.Call(
		hKey,
		uintptr(unsafe.Pointer(valName)),
		0,
		uintptr(unsafe.Pointer(&typ)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&size)),
	)
	if r1 != 0 {
		return "", false
	}
	return syscall.UTF16ToString(buf), true
}

func selectWindowsProxyServer(scheme, server string) string {
	server = strings.TrimSpace(server)
	if server == "" {
		return ""
	}
	// Per-protocol format: "http=127.0.0.1:7890;https=127.0.0.1:7890;socks=127.0.0.1:7891"
	if strings.Contains(server, "=") {
		m := make(map[string]string)
		for _, part := range strings.Split(server, ";") {
			part = strings.TrimSpace(part)
			if k, v, ok := strings.Cut(part, "="); ok {
				k = strings.ToLower(strings.TrimSpace(k))
				v = strings.TrimSpace(v)
				if k != "" && v != "" {
					m[k] = v
				}
			}
		}
		scheme = strings.ToLower(strings.TrimSpace(scheme))
		if v := m[scheme]; v != "" {
			return normalizeProxyURL(v, "http")
		}
		if v := m["https"]; v != "" {
			return normalizeProxyURL(v, "http")
		}
		if v := m["http"]; v != "" {
			return normalizeProxyURL(v, "http")
		}
		if v := m["socks5"]; v != "" {
			return normalizeProxyURL(v, "socks5")
		}
		if v := m["socks"]; v != "" {
			return normalizeProxyURL(v, "socks5")
		}
		return ""
	}
	return normalizeProxyURL(server, "http")
}

func normalizeProxyURL(raw, defaultScheme string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.Contains(raw, "://") {
		return raw
	}
	return defaultScheme + "://" + raw
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.Trim(strings.TrimSpace(host), "[]"))
	if h == "" {
		return false
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

func matchesWindowsProxyOverride(targetHost, override string) bool {
	if override == "" {
		return false
	}
	h := strings.ToLower(strings.Trim(strings.TrimSpace(targetHost), "[]"))
	for _, raw := range strings.Split(override, ";") {
		p := strings.ToLower(strings.TrimSpace(raw))
		if p == "" {
			continue
		}
		if p == "<local>" {
			if !strings.Contains(h, ".") {
				return true
			}
			continue
		}
		if wildcardMatch(p, h) {
			return true
		}
	}
	return false
}

func wildcardMatch(pattern, s string) bool {
	if pattern == "*" || pattern == s {
		return true
	}
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return false
	}
	if parts[0] != "" && !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	last := parts[len(parts)-1]
	if last != "" && !strings.HasSuffix(s, last) {
		return false
	}
	s = s[:len(s)-len(last)]
	for _, mid := range parts[1 : len(parts)-1] {
		if mid == "" {
			continue
		}
		idx := strings.Index(s, mid)
		if idx < 0 {
			return false
		}
		s = s[idx+len(mid):]
	}
	return true
}
