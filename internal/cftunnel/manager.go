package cftunnel

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vilk/robin2api/internal/logging"
	"github.com/vilk/robin2api/internal/proxy"
)

const (
	ModeQuick = "quick"
	ModeNamed = "named"

	edgeSRVService  = "v2-origintunneld"
	edgeSRVProto    = "tcp"
	edgeSRVDomain   = "argotunnel.com"
	edgeH2ServerSNI = "h2.cftunnel.com"
)

var defaultEdgeFallbacks = []string{
	"region1.v2.argotunnel.com:7844",
	"region2.v2.argotunnel.com:7844",
}

type tunnelCtxKey struct{}

// WithTunnelRequest marks an HTTP request as arriving through the built-in Cloudflare Tunnel.
func WithTunnelRequest(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), tunnelCtxKey{}, true))
}

// IsTunnelRequest reports whether r arrived through the built-in Cloudflare Tunnel.
func IsTunnelRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	v, _ := r.Context().Value(tunnelCtxKey{}).(bool)
	return v
}

// IsAllowedPublicPath checks whether a path is permitted over a public tunnel when admin access is disabled.
func IsAllowedPublicPath(rawPath string) bool {
	if rawPath == "" {
		return false
	}
	clean := path.Clean("/" + rawPath)
	if clean == "/healthz" || clean == "/mcp" {
		return true
	}
	return clean == "/v1" || strings.HasPrefix(clean, "/v1/")
}

// WrapHandler enforces public tunnel access isolation:
// requests arriving via Cloudflare Tunnel are restricted to /v1/*, /mcp, and /healthz
// unless allowAdmin() returns true.
func WrapHandler(next http.Handler, allowAdmin func() bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if IsTunnelRequest(r) {
			if allowAdmin == nil || !allowAdmin() {
				if !IsAllowedPublicPath(r.URL.Path) {
					w.Header().Set("Content-Type", "application/json; charset=utf-8")
					w.WriteHeader(http.StatusForbidden)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"error": map[string]any{
							"code":    "ROBIN_TUNNEL_ADMIN_FORBIDDEN",
							"message": "公网隧道默认禁止访问管理台，仅放行 /v1/*、/mcp 与 /healthz",
						},
					})
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// Config configures the built-in Cloudflare Tunnel manager.
type Config struct {
	Enabled    bool   `json:"enabled"`
	Mode       string `json:"mode"`        // "quick" | "named"
	Token      string `json:"token"`       // Named Tunnel token (Base64 or CLI command)
	AllowAdmin bool   `json:"allow_admin"` // Default false
}

// Status is the sanitized runtime snapshot exposed to the Admin API and Web Console.
type Status struct {
	Running      bool   `json:"running"`
	State        string `json:"state"` // stopped | starting | connected | reconnecting | error
	Mode         string `json:"mode"`
	PublicURL    string `json:"public_url,omitempty"`
	EdgeLocation string `json:"edge_location,omitempty"`
	EdgeAddr     string `json:"edge_addr,omitempty"`
	TunnelID     string `json:"tunnel_id,omitempty"`
	AllowAdmin   bool   `json:"allow_admin"`
	HasToken     bool   `json:"has_token"`
	TokenMasked  string `json:"token_masked,omitempty"`
	LastError    string `json:"last_error,omitempty"`
	ConnectedAt  string `json:"connected_at,omitempty"`
	Reconnects   int    `json:"reconnects"`
}

// ManagerOptions configures Manager dependencies.
type ManagerOptions struct {
	Dialer        *proxy.Dialer
	Handler       http.Handler
	Logger        *logging.Logger
	Version       string
	LocalOrigin   string
	QuickAPIURL   string
	EdgeDialer    func(ctx context.Context, addr string) (net.Conn, error) // optional override for tests
	EdgeDiscovery func(ctx context.Context) []string                       // optional override for tests
}

// Manager coordinates the built-in Cloudflare Tunnel lifecycle, reconnects, and status reporting.
type Manager struct {
	opts ManagerOptions

	mu         sync.RWMutex
	cfg        Config
	status     Status
	cancel     context.CancelFunc
	runDone    chan struct{}
	sessionSeq uint64
}

// NewManager creates a stopped Cloudflare Tunnel manager.
func NewManager(opts ManagerOptions) *Manager {
	if strings.TrimSpace(opts.Version) == "" {
		opts.Version = "1.4.0"
	}
	if strings.TrimSpace(opts.QuickAPIURL) == "" {
		opts.QuickAPIURL = DefaultQuickTunnelAPI
	}
	return &Manager{
		opts: opts,
		cfg: Config{
			Mode: ModeQuick,
		},
		status: Status{
			State: "stopped",
			Mode:  ModeQuick,
		},
	}
}

// SetHandler updates the HTTP handler targeted by incoming tunnel requests.
func (m *Manager) SetHandler(h http.Handler) {
	m.mu.Lock()
	m.opts.Handler = h
	m.mu.Unlock()
}

// SetLocalOrigin updates the local origin URL advertised in local config metadata.
func (m *Manager) SetLocalOrigin(origin string) {
	m.mu.Lock()
	m.opts.LocalOrigin = origin
	m.mu.Unlock()
}

// AllowAdmin reports whether public tunnel requests are currently allowed to access the admin console.
func (m *Manager) AllowAdmin() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfg.AllowAdmin
}

// UpdateAllowAdmin updates the AllowAdmin policy live without restarting the tunnel.
func (m *Manager) UpdateAllowAdmin(allow bool) {
	m.mu.Lock()
	m.cfg.AllowAdmin = allow
	m.status.AllowAdmin = allow
	m.mu.Unlock()
}

// SyncConfig updates stored config metadata (for display when stopped).
func (m *Manager) SyncConfig(cfg Config) {
	mode := NormalizeMode(cfg.Mode)
	m.mu.Lock()
	m.cfg.Mode = mode
	m.cfg.Token = strings.TrimSpace(cfg.Token)
	m.cfg.AllowAdmin = cfg.AllowAdmin
	m.status.Mode = mode
	m.status.AllowAdmin = cfg.AllowAdmin
	m.status.HasToken = m.cfg.Token != ""
	m.status.TokenMasked = RedactToken(m.cfg.Token)
	m.mu.Unlock()
}

// NormalizeMode normalizes mode string to "quick" or "named".
func NormalizeMode(mode string) string {
	if strings.EqualFold(strings.TrimSpace(mode), ModeNamed) {
		return ModeNamed
	}
	return ModeQuick
}

// Status returns a safe snapshot of current tunnel state (never includes raw secrets).
func (m *Manager) Status() Status {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.status
}

// Start stops any existing tunnel session and starts a new one using cfg.
func (m *Manager) Start(cfg Config) error {
	mode := NormalizeMode(cfg.Mode)
	cfg.Mode = mode
	cfg.Token = strings.TrimSpace(cfg.Token)

	var preParsed *Credentials
	if mode == ModeNamed {
		creds, err := ParseToken(cfg.Token)
		if err != nil {
			return err
		}
		preParsed = creds
	}

	m.Stop()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	m.mu.Lock()
	m.sessionSeq++
	seq := m.sessionSeq
	m.cfg = cfg
	m.cfg.Enabled = true
	m.cancel = cancel
	m.runDone = done
	m.status = Status{
		Running:     true,
		State:       "starting",
		Mode:        mode,
		AllowAdmin:  cfg.AllowAdmin,
		HasToken:    cfg.Token != "",
		TokenMasked: RedactToken(cfg.Token),
	}
	if preParsed != nil {
		m.status.TunnelID = preParsed.TunnelIDStr
	}
	m.mu.Unlock()

	go func() {
		defer close(done)
		m.runLoop(ctx, seq, cfg, preParsed)
	}()
	return nil
}

// Stop gracefully stops the active tunnel session and waits for all goroutines to exit.
func (m *Manager) Stop() {
	m.mu.Lock()
	cancel := m.cancel
	done := m.runDone
	m.cancel = nil
	m.runDone = nil
	m.cfg.Enabled = false
	m.status.Running = false
	m.status.State = "stopped"
	m.status.PublicURL = ""
	m.status.EdgeLocation = ""
	m.status.EdgeAddr = ""
	m.status.ConnectedAt = ""
	m.status.LastError = ""
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

// Shutdown stops the tunnel during server shutdown.
func (m *Manager) Shutdown() {
	m.Stop()
}

func (m *Manager) isCurrentSession(seq uint64) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.sessionSeq == seq
}

func (m *Manager) updateStatus(seq uint64, fn func(st *Status)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sessionSeq != seq {
		return
	}
	fn(&m.status)
}

func (m *Manager) runLoop(ctx context.Context, seq uint64, cfg Config, namedCreds *Credentials) {
	clientID := NewRandomUUID()
	var creds *Credentials
	if namedCreds != nil {
		c := *namedCreds
		creds = &c
	}

	backoff := time.Second
	const maxBackoff = 15 * time.Second
	var attempt uint8

	for {
		if ctx.Err() != nil {
			return
		}

		// Quick Tunnel: provision ephemeral credentials if not yet provisioned.
		if cfg.Mode == ModeQuick && creds == nil {
			m.logInfo("正在向 Cloudflare 申请临时公网域名 (Quick Tunnel)...")
			provCtx, provCancel := context.WithTimeout(ctx, 20*time.Second)
			var httpCli *http.Client
			if m.opts.Dialer != nil {
				httpCli = m.opts.Dialer.NewHTTPClient(20*time.Second, nil)
			} else {
				httpCli = &http.Client{Timeout: 20 * time.Second}
			}
			c, err := ProvisionQuickTunnel(provCtx, httpCli, m.opts.QuickAPIURL, "Robin2API/"+m.opts.Version)
			provCancel()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				m.logWarn("申请临时域名失败: %v（%s 后重试）", err, backoff)
				m.updateStatus(seq, func(st *Status) {
					st.State = "reconnecting"
					st.LastError = err.Error()
					st.Reconnects++
				})
				if !sleepContext(ctx, backoff) {
					return
				}
				backoff = nextBackoff(backoff, maxBackoff)
				continue
			}
			creds = c
			pubURL := "https://" + creds.Hostname
			m.logInfo("已分配临时公网域名: %s (tunnel=%s)", pubURL, creds.TunnelIDStr)
			m.updateStatus(seq, func(st *Status) {
				st.TunnelID = creds.TunnelIDStr
				st.PublicURL = pubURL
				st.LastError = ""
			})
		}

		// Discover edge endpoints.
		addrs := m.discoverEdges(ctx)
		edgeAddr := addrs[int(attempt)%len(addrs)]

		m.logInfo("正在连接 Cloudflare 边缘节点 %s (mode=%s)...", edgeAddr, cfg.Mode)
		dialCtx, dialCancel := context.WithTimeout(ctx, 15*time.Second)
		edgeConn, err := m.dialEdge(dialCtx, edgeAddr)
		dialCancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			m.logWarn("连接边缘节点 %s 失败: %v（%s 后重试）", edgeAddr, err, backoff)
			m.updateStatus(seq, func(st *Status) {
				st.State = "reconnecting"
				st.EdgeAddr = edgeAddr
				st.LastError = err.Error()
				st.Reconnects++
			})
			attempt++
			if !sleepContext(ctx, backoff) {
				return
			}
			backoff = nextBackoff(backoff, maxBackoff)
			continue
		}

		connectedAt := time.Time{}
		m.mu.RLock()
		handler := m.opts.Handler
		localOrigin := m.opts.LocalOrigin
		m.mu.RUnlock()

		h2c := newH2EdgeConn(edgeConn, h2ServerCallbacks{
			creds:       *creds,
			clientID:    clientID,
			connIndex:   0,
			attemptNum:  attempt,
			version:     "robin2api-" + m.opts.Version,
			handler:     handler,
			localOrigin: localOrigin,
			onConnected: func(det *ConnectionDetails) {
				connectedAt = time.Now()
				backoff = time.Second
				m.logInfo("Cloudflare Tunnel 已就绪！节点=%s (%s), 模式=%s", det.LocationName, edgeAddr, cfg.Mode)
				m.updateStatus(seq, func(st *Status) {
					st.State = "connected"
					st.EdgeLocation = det.LocationName
					st.EdgeAddr = edgeAddr
					st.LastError = ""
					st.ConnectedAt = connectedAt.Format("2006-01-02 15:04:05")
				})
			},
			onHostname: func(host string) {
				host = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(host), "https://"), "http://")
				if host == "" {
					return
				}
				pubURL := "https://" + host
				m.logInfo("检测到 Named Tunnel 公网域名: %s", pubURL)
				m.updateStatus(seq, func(st *Status) {
					st.PublicURL = pubURL
				})
			},
			onLog: func(level, format string, args ...any) {
				switch level {
				case "error":
					m.logError(format, args...)
				case "warn":
					m.logWarn(format, args...)
				default:
					m.logInfo(format, args...)
				}
			},
		})

		serveErr := h2c.Serve(ctx)
		if ctx.Err() != nil {
			return
		}

		// If connection was rejected permanently (e.g. invalid Named Token or expired Quick Tunnel).
		var connErr *ConnectionError
		if errors.As(serveErr, &connErr) && !connErr.ShouldRetry {
			if cfg.Mode == ModeQuick {
				// Quick Tunnel may have been GC'd by Cloudflare after disconnect; reprovision a fresh one.
				creds = nil
			} else {
				m.logError("Named Tunnel 凭据被拒绝，停止重连: %v", connErr)
				m.updateStatus(seq, func(st *Status) {
					st.Running = false
					st.State = "error"
					st.LastError = connErr.Error()
				})
				return
			}
		}

		if !connectedAt.IsZero() && time.Since(connectedAt) > 30*time.Second {
			backoff = time.Second
			attempt = 0
		} else {
			attempt++
		}

		errMsg := ""
		if serveErr != nil {
			errMsg = serveErr.Error()
		}
		m.logWarn("边缘连接断开: %s（%s 后自动重连）", errMsg, backoff)
		m.updateStatus(seq, func(st *Status) {
			st.State = "reconnecting"
			st.LastError = errMsg
			st.Reconnects++
		})
		if !sleepContext(ctx, backoff) {
			return
		}
		backoff = nextBackoff(backoff, maxBackoff)
	}
}

func (m *Manager) discoverEdges(ctx context.Context) []string {
	if m.opts.EdgeDiscovery != nil {
		if list := m.opts.EdgeDiscovery(ctx); len(list) > 0 {
			return list
		}
	}
	out := make([]string, 0, 6)
	seen := make(map[string]bool)
	add := func(addr string) {
		if addr != "" && !seen[addr] {
			seen[addr] = true
			out = append(out, addr)
		}
	}

	// Query DNS SRV _v2-origintunneld._tcp.argotunnel.com with a bounded timeout.
	srvCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	_, srvs, err := net.DefaultResolver.LookupSRV(srvCtx, edgeSRVService, edgeSRVProto, edgeSRVDomain)
	cancel()
	if err == nil {
		for _, srv := range srvs {
			host := strings.TrimSuffix(strings.TrimSpace(srv.Target), ".")
			port := srv.Port
			if port == 0 {
				port = 7844
			}
			if host != "" {
				add(net.JoinHostPort(host, strconv.Itoa(int(port))))
			}
		}
	}
	for _, fb := range defaultEdgeFallbacks {
		add(fb)
	}
	return out
}

func (m *Manager) dialEdge(ctx context.Context, addr string) (net.Conn, error) {
	if m.opts.EdgeDialer != nil {
		return m.opts.EdgeDialer(ctx, addr)
	}
	var rawConn net.Conn
	var err error
	if m.opts.Dialer != nil {
		rawConn, err = m.opts.Dialer.DialContext(ctx, "tcp", addr)
	} else {
		rawConn, err = (&net.Dialer{Timeout: 12 * time.Second}).DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return nil, err
	}
	tlsCfg := &tls.Config{
		ServerName: edgeH2ServerSNI,
		RootCAs:    getEdgeRootCAPool(),
		MinVersion: tls.VersionTLS12,
	}
	// Wrap the transport with RFC 8446 2-record ClientHello splitting so proxy TLS sniffers
	// (e.g. v2rayNG / Clash / Xray TUN) do not rewrite the target to unresolvable "h2.cftunnel.com",
	// while Cloudflare edge reassembles the ClientHello natively and full x509 chain validation stays intact.
	tlsConn := tls.Client(newClientHelloSplitConn(rawConn), tlsCfg)
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		_ = rawConn.Close()
		// Fallback to direct TCP if proxy rejects non-443 CONNECT port 7844.
		if m.opts.Dialer != nil {
			directRaw, derr := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp", addr)
			if derr == nil {
				directTLS := tls.Client(newClientHelloSplitConn(directRaw), tlsCfg)
				if herr := directTLS.HandshakeContext(ctx); herr == nil {
					return directTLS, nil
				}
				_ = directRaw.Close()
			}
		}
		return nil, fmt.Errorf("tls handshake (%s): %w", edgeH2ServerSNI, err)
	}
	return tlsConn, nil
}

// clientHelloSplitConn splits the initial TLS Handshake (ClientHello) record into two valid
// RFC 8446 TLS records (5-byte fragment + remainder). This prevents proxy TLS sniffers from
// extracting the non-public SNI ("h2.cftunnel.com") and overriding the real edge destination,
// while remaining 100% standards-compliant for Cloudflare edge TLS termination.
type clientHelloSplitConn struct {
	net.Conn
	splitDone bool
}

func newClientHelloSplitConn(c net.Conn) net.Conn {
	return &clientHelloSplitConn{Conn: c}
}

func (c *clientHelloSplitConn) Write(p []byte) (int, error) {
	if !c.splitDone {
		c.splitDone = true
		const splitAt = 5
		if len(p) > 5+splitAt && p[0] == 0x16 {
			recLen := int(p[3])<<8 | int(p[4])
			if 5+recLen == len(p) {
				verHi, verLo := p[1], p[2]
				part1 := p[5 : 5+splitAt]
				part2 := p[5+splitAt:]
				rec1 := make([]byte, 5+len(part1))
				rec1[0] = 0x16
				rec1[1] = verHi
				rec1[2] = verLo
				rec1[3] = byte(len(part1) >> 8)
				rec1[4] = byte(len(part1))
				copy(rec1[5:], part1)

				rec2 := make([]byte, 5+len(part2))
				rec2[0] = 0x16
				rec2[1] = verHi
				rec2[2] = verLo
				rec2[3] = byte(len(part2) >> 8)
				rec2[4] = byte(len(part2))
				copy(rec2[5:], part2)

				if _, err := c.Conn.Write(rec1); err != nil {
					return 0, err
				}
				if _, err := c.Conn.Write(rec2); err != nil {
					return 0, err
				}
				return len(p), nil
			}
		}
	}
	return c.Conn.Write(p)
}

func nextBackoff(cur, max time.Duration) time.Duration {
	next := cur * 2
	if next > max {
		return max
	}
	return next
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (m *Manager) logInfo(format string, args ...any) {
	if m.opts.Logger != nil {
		m.opts.Logger.Info("Tunnel", format, args...)
	}
}

func (m *Manager) logWarn(format string, args ...any) {
	if m.opts.Logger != nil {
		m.opts.Logger.Warn("Tunnel", format, args...)
	}
}

func (m *Manager) logError(format string, args ...any) {
	if m.opts.Logger != nil {
		m.opts.Logger.Error("Tunnel", format, args...)
	}
}
