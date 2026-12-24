package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Dialer manages outbound TCP/TLS connections with HTTP, HTTPS CONNECT, and SOCKS5 proxy support,
// NO_PROXY bypass rules, and graceful shutdown connection teardown.
type Dialer struct {
	mu           sync.Mutex
	explicitURL  string
	tlsConfig    *tls.Config
	timeout      time.Duration
	activeConns  map[net.Conn]struct{}
	transports   []*http.Transport
	lastSysProxy string
	closed       bool
}

// NewDialer constructs an outbound proxy-aware dialer.
// If explicitProxyURL is empty, environment variables HTTPS_PROXY / HTTP_PROXY / ALL_PROXY / NO_PROXY are consulted.
func NewDialer(explicitProxyURL string) *Dialer {
	return &Dialer{
		explicitURL: strings.TrimSpace(explicitProxyURL),
		timeout:     15 * time.Second,
		activeConns: make(map[net.Conn]struct{}),
	}
}

// SetExplicitProxy updates the configured proxy URL dynamically at runtime
// and flushes idle HTTP connections so the new routing takes effect immediately.
func (d *Dialer) SetExplicitProxy(raw string) {
	d.mu.Lock()
	d.explicitURL = strings.TrimSpace(raw)
	trs := append([]*http.Transport(nil), d.transports...)
	d.mu.Unlock()
	for _, tr := range trs {
		tr.CloseIdleConnections()
	}
}

func (d *Dialer) flushIdleOnProxyChange(current string) {
	d.mu.Lock()
	changed := d.lastSysProxy != current
	d.lastSysProxy = current
	var trs []*http.Transport
	if changed {
		trs = append([]*http.Transport(nil), d.transports...)
	}
	d.mu.Unlock()
	for _, tr := range trs {
		tr.CloseIdleConnections()
	}
}

// SetTLSConfig configures TLS for HTTPS proxies (useful in tests with self-signed CAs).
func (d *Dialer) SetTLSConfig(cfg *tls.Config) {
	d.mu.Lock()
	d.tlsConfig = cfg
	d.mu.Unlock()
}

// CloseAll forcibly closes all tracked outbound sockets for graceful shutdown.
func (d *Dialer) CloseAll() {
	d.mu.Lock()
	d.closed = true
	conns := make([]net.Conn, 0, len(d.activeConns))
	for c := range d.activeConns {
		conns = append(conns, c)
	}
	d.activeConns = make(map[net.Conn]struct{})
	d.mu.Unlock()

	for _, c := range conns {
		_ = c.Close()
	}
}

// ActiveCount returns the number of currently open tracked outbound connections.
func (d *Dialer) ActiveCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.activeConns)
}

type trackedConn struct {
	net.Conn
	parent *Dialer
	once   sync.Once
}

func (tc *trackedConn) Close() error {
	var err error
	tc.once.Do(func() {
		tc.parent.untrack(tc)
		err = tc.Conn.Close()
	})
	return err
}

func (d *Dialer) track(c net.Conn) (net.Conn, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		_ = c.Close()
		return nil, errors.New("proxy: dialer closed during shutdown")
	}
	tc := &trackedConn{Conn: c, parent: d}
	d.activeConns[tc] = struct{}{}
	return tc, nil
}

func (d *Dialer) untrack(c net.Conn) {
	d.mu.Lock()
	delete(d.activeConns, c)
	d.mu.Unlock()
}

// ResolveProxy determines the proxy URL for targetAddr (host:port) and scheme ("https" or "http").
// When getenv is nil, os.Getenv is consulted and, on Windows, the active system proxy is used as fallback
// for non-loopback targets if neither explicit proxy nor proxy environment variables are configured.
func (d *Dialer) ResolveProxy(scheme, targetHost, targetPort string, getenv func(string) string) (*url.URL, error) {
	useSystemProxy := getenv == nil
	if getenv == nil {
		getenv = os.Getenv
	}
	noProxy := firstNonEmpty(getenv("NO_PROXY"), getenv("no_proxy"))
	if isBypassed(targetHost, targetPort, scheme, noProxy) {
		return nil, nil
	}

	d.mu.Lock()
	raw := d.explicitURL
	d.mu.Unlock()

	if raw == "" {
		if scheme == "https" {
			raw = firstNonEmpty(
				getenv("HTTPS_PROXY"), getenv("https_proxy"),
				getenv("ALL_PROXY"), getenv("all_proxy"),
			)
		} else {
			raw = firstNonEmpty(
				getenv("HTTP_PROXY"), getenv("http_proxy"),
				getenv("ALL_PROXY"), getenv("all_proxy"),
			)
		}
	}
	if raw == "" && useSystemProxy {
		raw = DetectSystemProxy(scheme, targetHost)
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if strings.ContainsAny(raw, "\r\n\x00") {
		return nil, errors.New("proxy: invalid control character in proxy URL")
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("proxy: invalid proxy URL: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
		if u.Hostname() == "" {
			return nil, errors.New("proxy: missing proxy hostname")
		}
		return u, nil
	default:
		return nil, fmt.Errorf("proxy: unsupported proxy scheme %q", u.Scheme)
	}
}

// RedactProxyURL masks embedded userinfo credentials before logging or returning proxy URLs.
func RedactProxyURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	withScheme := s
	hadScheme := strings.Contains(s, "://")
	if !hadScheme {
		withScheme = "http://" + s
	}
	u, err := url.Parse(withScheme)
	if err != nil || u.User == nil {
		return s
	}
	user := u.User.Username()
	if _, hasPass := u.User.Password(); hasPass {
		if user != "" {
			u.User = url.UserPassword(user, "***")
		} else {
			u.User = url.User("***")
		}
	} else if user != "" {
		u.User = url.User("***")
	}
	redacted := u.String()
	if !hadScheme {
		redacted = strings.TrimPrefix(redacted, "http://")
	}
	return redacted
}

// ActiveProxySummary returns a human-readable summary of the effective outbound proxy
// (manual > environment > Windows system proxy > direct), evaluated dynamically on each call.
func (d *Dialer) ActiveProxySummary() string {
	d.mu.Lock()
	explicit := d.explicitURL
	d.mu.Unlock()
	if explicit != "" {
		return "手动代理 (" + RedactProxyURL(explicit) + ")"
	}
	if env := firstNonEmpty(
		os.Getenv("HTTPS_PROXY"), os.Getenv("https_proxy"),
		os.Getenv("HTTP_PROXY"), os.Getenv("http_proxy"),
		os.Getenv("ALL_PROXY"), os.Getenv("all_proxy"),
	); env != "" {
		return "环境变量代理 (" + RedactProxyURL(env) + ")"
	}
	if sys := DetectSystemProxy("https", "oauth2.googleapis.com"); sys != "" {
		d.flushIdleOnProxyChange(sys)
		display := strings.TrimPrefix(RedactProxyURL(sys), "http://")
		return "自动跟随系统代理 (" + display + ")"
	}
	d.flushIdleOnProxyChange("")
	return "直连"
}

// DialContext dials network/address directly or via HTTP/HTTPS CONNECT or SOCKS5 tunnel.
func (d *Dialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	scheme := "https"
	if port == "80" {
		scheme = "http"
	}
	proxyURL, err := d.ResolveProxy(scheme, host, port, nil)
	if err != nil {
		return nil, err
	}
	isLocal := host == "localhost" || (net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback())
	if proxyURL == nil {
		if !isLocal {
			d.flushIdleOnProxyChange("")
		}
		nd := &net.Dialer{Timeout: d.timeout, KeepAlive: 15 * time.Second}
		c, err := nd.DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return d.track(c)
	}
	if !isLocal {
		d.flushIdleOnProxyChange(proxyURL.String())
	}

	var conn net.Conn
	switch strings.ToLower(proxyURL.Scheme) {
	case "http", "https":
		conn, err = d.dialHTTPConnect(ctx, proxyURL, host, port)
	case "socks5", "socks5h":
		conn, err = d.dialSOCKS5(ctx, proxyURL, host, port)
	default:
		return nil, fmt.Errorf("proxy: unsupported scheme %q", proxyURL.Scheme)
	}
	if err != nil {
		return nil, err
	}
	return d.track(conn)
}

// NewHTTP2Transport returns an *http.Transport configured for native HTTP/2 over this proxy dialer.
func (d *Dialer) NewHTTP2Transport(tlsCfg *tls.Config) *http.Transport {
	protocols := new(http.Protocols)
	protocols.SetHTTP2(true)
	protocols.SetHTTP1(true)
	tr := &http.Transport{
		DialContext:           d.DialContext,
		ForceAttemptHTTP2:     true,
		Protocols:             protocols,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 0, // controlled per-request via context
		IdleConnTimeout:       60 * time.Second,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   16,
	}
	if tlsCfg != nil {
		tr.TLSClientConfig = tlsCfg.Clone()
	}
	d.mu.Lock()
	d.transports = append(d.transports, tr)
	d.mu.Unlock()
	return tr
}

// NewHTTPClient returns a standard HTTPS client traversing the same proxy dialer without auto-redirects.
func (d *Dialer) NewHTTPClient(timeout time.Duration, tlsCfg *tls.Config) *http.Client {
	return &http.Client{
		Timeout:   timeout,
		Transport: d.NewHTTP2Transport(tlsCfg),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (bc *bufferedConn) Read(p []byte) (int, error) {
	return bc.r.Read(p)
}

func (d *Dialer) dialHTTPConnect(ctx context.Context, proxyURL *url.URL, targetHost, targetPort string) (net.Conn, error) {
	pHost := proxyURL.Hostname()
	pPort := proxyURL.Port()
	if pPort == "" {
		if strings.EqualFold(proxyURL.Scheme, "https") {
			pPort = "443"
		} else {
			pPort = "80"
		}
	}
	nd := &net.Dialer{Timeout: d.timeout, KeepAlive: 15 * time.Second}
	rawConn, err := nd.DialContext(ctx, "tcp", net.JoinHostPort(pHost, pPort))
	if err != nil {
		return nil, fmt.Errorf("proxy: connect dial failed: %w", err)
	}

	conn := rawConn
	if strings.EqualFold(proxyURL.Scheme, "https") {
		d.mu.Lock()
		baseTLS := d.tlsConfig
		d.mu.Unlock()
		var cfg *tls.Config
		if baseTLS != nil {
			cfg = baseTLS.Clone()
		} else {
			cfg = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		if cfg.ServerName == "" && net.ParseIP(pHost) == nil {
			cfg.ServerName = pHost
		}
		tlsConn := tls.Client(rawConn, cfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = rawConn.Close()
			return nil, fmt.Errorf("proxy: https proxy TLS handshake failed: %w", err)
		}
		conn = tlsConn
	}

	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(d.timeout))
	}

	authority := net.JoinHostPort(targetHost, targetPort)
	var reqBuf strings.Builder
	reqBuf.WriteString("CONNECT ")
	reqBuf.WriteString(authority)
	reqBuf.WriteString(" HTTP/1.1\r\nHost: ")
	reqBuf.WriteString(authority)
	reqBuf.WriteString("\r\n")
	if proxyURL.User != nil {
		user := proxyURL.User.Username()
		pass, _ := proxyURL.User.Password()
		cred := base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
		reqBuf.WriteString("Proxy-Authorization: Basic ")
		reqBuf.WriteString(cred)
		reqBuf.WriteString("\r\n")
	}
	reqBuf.WriteString("\r\n")

	if _, err := io.WriteString(conn, reqBuf.String()); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("proxy: write CONNECT failed: %w", err)
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("proxy: read CONNECT response failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = conn.Close()
		return nil, fmt.Errorf("proxy: CONNECT rejected with HTTP %d", resp.StatusCode)
	}
	_ = conn.SetDeadline(time.Time{})
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, r: br}, nil
	}
	return conn, nil
}

func (d *Dialer) dialSOCKS5(ctx context.Context, proxyURL *url.URL, targetHost, targetPort string) (net.Conn, error) {
	pHost := proxyURL.Hostname()
	pPort := proxyURL.Port()
	if pPort == "" {
		pPort = "1080"
	}
	portNum, err := strconv.Atoi(targetPort)
	if err != nil || portNum < 1 || portNum > 65535 {
		return nil, errors.New("proxy: invalid target port for SOCKS5")
	}

	nd := &net.Dialer{Timeout: d.timeout, KeepAlive: 15 * time.Second}
	conn, err := nd.DialContext(ctx, "tcp", net.JoinHostPort(pHost, pPort))
	if err != nil {
		return nil, fmt.Errorf("proxy: socks5 dial failed: %w", err)
	}

	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(d.timeout))
	}

	hasAuth := proxyURL.User != nil
	var greet []byte
	if hasAuth {
		greet = []byte{0x05, 0x02, 0x00, 0x02}
	} else {
		greet = []byte{0x05, 0x01, 0x00}
	}
	if _, err := conn.Write(greet); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("proxy: socks5 greeting failed: %w", err)
	}
	var methodResp [2]byte
	if _, err := io.ReadFull(conn, methodResp[:]); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("proxy: socks5 method read failed: %w", err)
	}
	if methodResp[0] != 0x05 {
		_ = conn.Close()
		return nil, errors.New("proxy: invalid socks5 version")
	}
	switch methodResp[1] {
	case 0x00:
		// no auth
	case 0x02:
		if !hasAuth {
			_ = conn.Close()
			return nil, errors.New("proxy: socks5 requires authentication")
		}
		user := proxyURL.User.Username()
		pass, _ := proxyURL.User.Password()
		if len(user) > 255 || len(pass) > 255 {
			_ = conn.Close()
			return nil, errors.New("proxy: socks5 credentials too long")
		}
		authReq := make([]byte, 0, 3+len(user)+len(pass))
		authReq = append(authReq, 0x01, byte(len(user)))
		authReq = append(authReq, user...)
		authReq = append(authReq, byte(len(pass)))
		authReq = append(authReq, pass...)
		if _, err := conn.Write(authReq); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("proxy: socks5 auth write failed: %w", err)
		}
		var authResp [2]byte
		if _, err := io.ReadFull(conn, authResp[:]); err != nil || authResp[1] != 0x00 {
			_ = conn.Close()
			return nil, errors.New("proxy: socks5 authentication rejected")
		}
	default:
		_ = conn.Close()
		return nil, fmt.Errorf("proxy: socks5 unsupported auth method %d", methodResp[1])
	}

	// Build CONNECT request (RFC 1928)
	req := []byte{0x05, 0x01, 0x00}
	if ip := net.ParseIP(targetHost); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			req = append(req, 0x01)
			req = append(req, ip4...)
		} else {
			req = append(req, 0x04)
			req = append(req, ip.To16()...)
		}
	} else {
		if len(targetHost) > 255 {
			_ = conn.Close()
			return nil, errors.New("proxy: socks5 target domain too long")
		}
		req = append(req, 0x03, byte(len(targetHost)))
		req = append(req, targetHost...)
	}
	var portBytes [2]byte
	binary.BigEndian.PutUint16(portBytes[:], uint16(portNum))
	req = append(req, portBytes[:]...)

	if _, err := conn.Write(req); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("proxy: socks5 connect request failed: %w", err)
	}

	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("proxy: socks5 reply header failed: %w", err)
	}
	if hdr[0] != 0x05 || hdr[1] != 0x00 {
		_ = conn.Close()
		return nil, fmt.Errorf("proxy: socks5 connect rejected (code %d)", hdr[1])
	}
	var addrLen int
	switch hdr[3] {
	case 0x01:
		addrLen = 4
	case 0x04:
		addrLen = 16
	case 0x03:
		var lb [1]byte
		if _, err := io.ReadFull(conn, lb[:]); err != nil {
			_ = conn.Close()
			return nil, err
		}
		addrLen = int(lb[0])
	default:
		_ = conn.Close()
		return nil, errors.New("proxy: socks5 invalid reply address type")
	}
	discard := make([]byte, addrLen+2)
	if _, err := io.ReadFull(conn, discard); err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func isBypassed(host, port, scheme, noProxy string) bool {
	if strings.TrimSpace(noProxy) == "" {
		return false
	}
	h := strings.ToLower(strings.Trim(host, "[]"))
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	for _, part := range strings.Split(noProxy, ",") {
		entry := strings.ToLower(strings.TrimSpace(part))
		if entry == "" {
			continue
		}
		if entry == "*" {
			return true
		}
		eHost := entry
		ePort := ""
		if strings.HasPrefix(entry, "[") {
			if idx := strings.Index(entry, "]"); idx > 0 {
				eHost = entry[1:idx]
				if idx+1 < len(entry) && entry[idx+1] == ':' {
					ePort = entry[idx+2:]
				}
			}
		} else if idx := strings.LastIndex(entry, ":"); idx > 0 {
			if _, err := strconv.Atoi(entry[idx+1:]); err == nil {
				eHost = entry[:idx]
				ePort = entry[idx+1:]
			}
		}
		if ePort != "" && ePort != port {
			continue
		}
		eHost = strings.TrimPrefix(eHost, ".")
		if eHost == "" {
			continue
		}
		if h == eHost || strings.HasSuffix(h, "."+eHost) {
			return true
		}
	}
	return false
}
