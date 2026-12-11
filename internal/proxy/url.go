package proxy

import (
	"errors"
	"net/url"
	"strings"
)

// NormalizeURL validates a proxy URL typed by an operator and returns its trimmed form.
// Accepted schemes are the ones Dialer supports (http, https, socks5, socks5h); a missing scheme means http.
// An empty value is valid and means "no proxy".
func NormalizeURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	for _, r := range s {
		if r < 0x21 || r == 0x7f {
			return "", errors.New("proxy: control characters or spaces in proxy URL")
		}
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", errors.New("proxy: invalid proxy URL")
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return "", errors.New("proxy: scheme must be http, https or socks5")
	}
	if u.Hostname() == "" {
		return "", errors.New("proxy: missing proxy host")
	}
	return s, nil
}

// MaskURL hides the password of a proxy URL so the value can be shown in lists and logs.
// Everything else (scheme, username, host, port) is kept exactly as written.
func MaskURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	schemeAt := strings.Index(s, "://")
	if schemeAt < 0 {
		return "***"
	}
	start := schemeAt + 3
	at := strings.Index(s[start:], "@")
	if at < 0 {
		return s
	}
	at += start
	user := s[start:at]
	colon := strings.LastIndex(user, ":")
	if colon < 0 {
		return s
	}
	return s[:start] + user[:colon] + ":***" + s[at:]
}
