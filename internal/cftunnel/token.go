package cftunnel

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const (
	DefaultQuickTunnelAPI = "https://api.trycloudflare.com/tunnel"
	maxProvisionRespBytes = 1 << 20 // 1 MiB
)

// Credentials holds the parsed tunnel identity and secret required for Cloudflare Tunnel registration.
type Credentials struct {
	AccountTag   string
	TunnelID     [16]byte
	TunnelIDStr  string
	TunnelSecret []byte
	Endpoint     string
	Hostname     string
}

type rawTunnelToken struct {
	AccountTag   string `json:"a"`
	TunnelID     string `json:"t"`
	TunnelSecret []byte `json:"s"`
	Endpoint     string `json:"e,omitempty"`
}

// ExtractToken extracts the Base64 token payload from either a raw token string
// or a full CLI command such as "cloudflared service install <token>" or "--token <token>".
func ExtractToken(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// Strip surrounding single or double quotes.
	s = strings.Trim(s, "\"'")
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	for i, f := range fields {
		clean := strings.Trim(f, "\"'")
		if strings.HasPrefix(clean, "--token=") {
			return strings.Trim(strings.TrimPrefix(clean, "--token="), "\"'")
		}
		if (clean == "--token" || clean == "-token") && i+1 < len(fields) {
			return strings.Trim(fields[i+1], "\"'")
		}
	}
	// For "cloudflared service install <token>" or similar command forms, take the last token-like field.
	if len(fields) > 1 {
		last := strings.Trim(fields[len(fields)-1], "\"'")
		if len(last) >= 24 {
			return last
		}
	}
	return strings.Trim(fields[0], "\"'")
}

// ParseToken decodes and validates a Cloudflare Named Tunnel token (raw Base64 or install command).
func ParseToken(raw string) (*Credentials, error) {
	tok := ExtractToken(raw)
	if tok == "" {
		return nil, errors.New("cftunnel: empty tunnel token")
	}
	var decoded []byte
	var err error
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		if decoded, err = enc.DecodeString(tok); err == nil {
			break
		}
	}
	if err != nil {
		return nil, fmt.Errorf("cftunnel: invalid base64 tunnel token: %w", err)
	}
	var payload rawTunnelToken
	if err := json.Unmarshal(decoded, &payload); err != nil {
		return nil, fmt.Errorf("cftunnel: invalid tunnel token JSON: %w", err)
	}
	payload.AccountTag = strings.TrimSpace(payload.AccountTag)
	payload.TunnelID = strings.TrimSpace(payload.TunnelID)
	payload.Endpoint = strings.ToLower(strings.TrimSpace(payload.Endpoint))
	if payload.AccountTag == "" {
		return nil, errors.New("cftunnel: tunnel token missing account tag (a)")
	}
	if len(payload.TunnelSecret) == 0 {
		return nil, errors.New("cftunnel: tunnel token missing secret (s)")
	}
	uid, err := ParseUUID(payload.TunnelID)
	if err != nil {
		return nil, fmt.Errorf("cftunnel: invalid tunnel id (t): %w", err)
	}
	return &Credentials{
		AccountTag:   payload.AccountTag,
		TunnelID:     uid,
		TunnelIDStr:  FormatUUID(uid),
		TunnelSecret: append([]byte(nil), payload.TunnelSecret...),
		Endpoint:     payload.Endpoint,
	}, nil
}

// RedactToken masks a Named Tunnel token for safe logging and UI display.
func RedactToken(raw string) string {
	tok := ExtractToken(raw)
	if tok == "" {
		return ""
	}
	if len(tok) <= 12 {
		return "***"
	}
	return tok[:6] + "..." + tok[len(tok)-4:]
}

// ParseUUID parses a canonical 36-char or compact 32-char hex UUID string into 16 bytes.
func ParseUUID(s string) ([16]byte, error) {
	var out [16]byte
	clean := strings.ReplaceAll(strings.TrimSpace(s), "-", "")
	if len(clean) != 32 {
		return out, fmt.Errorf("invalid UUID length %d", len(s))
	}
	raw, err := hex.DecodeString(clean)
	if err != nil {
		return out, fmt.Errorf("invalid UUID hex: %w", err)
	}
	copy(out[:], raw)
	return out, nil
}

// FormatUUID formats a 16-byte UUID in canonical xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx form.
func FormatUUID(u [16]byte) string {
	var buf [36]byte
	hex.Encode(buf[0:8], u[0:4])
	buf[8] = '-'
	hex.Encode(buf[9:13], u[4:6])
	buf[13] = '-'
	hex.Encode(buf[14:18], u[6:8])
	buf[18] = '-'
	hex.Encode(buf[19:23], u[8:10])
	buf[23] = '-'
	hex.Encode(buf[24:36], u[10:16])
	return string(buf[:])
}

// NewRandomUUID generates a random RFC 4122 version 4 UUID using crypto/rand.
func NewRandomUUID() [16]byte {
	var u [16]byte
	_, _ = rand.Read(u[:])
	u[6] = (u[6] & 0x0f) | 0x40
	u[8] = (u[8] & 0x3f) | 0x80
	return u
}

type quickTunnelResp struct {
	Success bool `json:"success"`
	Result  struct {
		ID         string `json:"id"`
		Name       string `json:"name"`
		Hostname   string `json:"hostname"`
		AccountTag string `json:"account_tag"`
		Secret     []byte `json:"secret"`
	} `json:"result"`
	Errors []struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"errors"`
}

// ProvisionQuickTunnel requests an ephemeral trycloudflare.com tunnel credential from Cloudflare.
func ProvisionQuickTunnel(ctx context.Context, client *http.Client, apiURL, userAgent string) (*Credentials, error) {
	if strings.TrimSpace(apiURL) == "" {
		apiURL = DefaultQuickTunnelAPI
	}
	if client == nil {
		client = http.DefaultClient
	}
	if strings.TrimSpace(userAgent) == "" {
		userAgent = "Robin2API/1.4.0"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, nil)
	if err != nil {
		return nil, fmt.Errorf("cftunnel: build quick tunnel request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cftunnel: request quick tunnel: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProvisionRespBytes+1))
	if err != nil {
		return nil, fmt.Errorf("cftunnel: read quick tunnel response: %w", err)
	}
	if len(body) > maxProvisionRespBytes {
		return nil, errors.New("cftunnel: quick tunnel response exceeds 1 MiB limit")
	}

	var qr quickTunnelResp
	if err := json.Unmarshal(body, &qr); err != nil {
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("cftunnel: quick tunnel API HTTP %d", resp.StatusCode)
		}
		return nil, fmt.Errorf("cftunnel: decode quick tunnel JSON: %w", err)
	}
	if len(qr.Errors) > 0 {
		parts := make([]string, 0, len(qr.Errors))
		for _, e := range qr.Errors {
			parts = append(parts, fmt.Sprintf("[%d] %s", e.Code, e.Message))
		}
		return nil, fmt.Errorf("cftunnel: quick tunnel API error (HTTP %d): %s", resp.StatusCode, strings.Join(parts, "; "))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || !qr.Success {
		return nil, fmt.Errorf("cftunnel: quick tunnel provisioning failed (HTTP %d)", resp.StatusCode)
	}
	uid, err := ParseUUID(qr.Result.ID)
	if err != nil {
		return nil, fmt.Errorf("cftunnel: invalid quick tunnel ID: %w", err)
	}
	if strings.TrimSpace(qr.Result.AccountTag) == "" || len(qr.Result.Secret) == 0 || strings.TrimSpace(qr.Result.Hostname) == "" {
		return nil, errors.New("cftunnel: quick tunnel response missing required fields")
	}
	host := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(qr.Result.Hostname), "https://"), "http://")
	host = strings.TrimRight(host, "/")
	return &Credentials{
		AccountTag:   strings.TrimSpace(qr.Result.AccountTag),
		TunnelID:     uid,
		TunnelIDStr:  FormatUUID(uid),
		TunnelSecret: append([]byte(nil), qr.Result.Secret...),
		Hostname:     host,
	}, nil
}
