package media

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/vilk/robin2api/internal/wire"
)

const (
	// DefaultMaxImages is the default per-request image cap (configurable up to 256).
	DefaultMaxImages = 24
	// MaxImagesHardLimit is the protocol ceiling for attachments per turn.
	MaxImagesHardLimit = 256
	// MaxSingleImageBytes caps a single image at 20 MiB.
	MaxSingleImageBytes = 20 * 1024 * 1024
	// MaxTotalImageBytes caps combined images per request at 64 MiB.
	MaxTotalImageBytes = 64 * 1024 * 1024
)

// ImageInput holds either inline decoded image bytes or a remote URL awaiting download.
type ImageInput struct {
	Data      []byte
	MimeType  string
	RemoteURL string
}

// DetectMimeType validates static PNG, JPEG, or WebP magic headers.
func DetectMimeType(data []byte) (string, bool) {
	if len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}) {
		return "image/png", true
	}
	if len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff {
		return "image/jpeg", true
	}
	if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return "image/webp", true
	}
	return "", false
}

// ParseImageReference parses either a data:image/(png|jpeg|webp);base64,... URI or an https:// URL.
func ParseImageReference(raw string) (*ImageInput, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("media: empty image url")
	}
	if strings.HasPrefix(strings.ToLower(s), "data:") {
		comma := strings.IndexByte(s, ',')
		if comma < 0 {
			return nil, errors.New("media: malformed data URI")
		}
		meta := strings.ToLower(s[5:comma])
		if !strings.HasSuffix(meta, ";base64") {
			return nil, errors.New("media: data URI must be base64 encoded")
		}
		declaredMime := strings.TrimSuffix(meta, ";base64")
		switch declaredMime {
		case "image/png", "image/jpeg", "image/webp":
		default:
			return nil, fmt.Errorf("media: unsupported image mime %q", declaredMime)
		}
		b64 := strings.TrimSpace(s[comma+1:])
		if len(b64) == 0 || len(b64) > (MaxSingleImageBytes*4/3)+16 {
			return nil, errors.New("media: base64 image exceeds size limit")
		}
		decoded, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, errors.New("media: invalid base64 payload")
		}
		if len(decoded) == 0 || len(decoded) > MaxSingleImageBytes {
			return nil, errors.New("media: decoded image exceeds limit")
		}
		actualMime, ok := DetectMimeType(decoded)
		if !ok || actualMime != declaredMime {
			return nil, errors.New("media: image header does not match declared mime type")
		}
		return &ImageInput{Data: decoded, MimeType: actualMime}, nil
	}

	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil {
		return nil, errors.New("media: invalid remote image URL")
	}
	return &ImageInput{RemoteURL: u.String()}, nil
}

var nonPublicPrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),   // CGNAT (RFC 6598)
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF Protocol Assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // TEST-NET-1
	netip.MustParsePrefix("198.18.0.0/15"),   // Benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // TEST-NET-2
	netip.MustParsePrefix("203.0.113.0/24"),  // TEST-NET-3
	netip.MustParsePrefix("240.0.0.0/4"),     // Reserved
	netip.MustParsePrefix("100::/64"),        // IPv6 Discard-Only
	netip.MustParsePrefix("2001::/32"),       // Teredo
	netip.MustParsePrefix("2001:2::/48"),     // IPv6 Benchmarking
	netip.MustParsePrefix("2001:db8::/32"),   // IPv6 Documentation
	netip.MustParsePrefix("64:ff9b::/96"),    // NAT64 well-known
	netip.MustParsePrefix("64:ff9b:1::/48"),  // NAT64 local-use
}

// IsPublicIP checks that ip is a globally routable unicast address (SSRF guard).
func IsPublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() || ip.IsInterfaceLocalMulticast() {
		return false
	}
	if ip4 := ip.To4(); ip4 != nil {
		if ip4[0] == 0 || ip4[0] >= 224 {
			return false
		}
	}
	if addr, ok := netip.AddrFromSlice(ip); ok {
		addr = addr.Unmap()
		for _, pfx := range nonPublicPrefixes {
			if pfx.Contains(addr) {
				return false
			}
		}
	}
	return true
}

// DownloadRemoteImages resolves and fetches any remote URLs in inputs with SSRF protection and size caps.
func DownloadRemoteImages(ctx context.Context, inputs []*ImageInput, timeout time.Duration) error {
	if len(inputs) == 0 {
		return nil
	}
	if timeout <= 0 || timeout > 3*time.Minute {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	usedBytes := 0
	for _, img := range inputs {
		usedBytes += len(img.Data)
	}
	if usedBytes > MaxTotalImageBytes {
		return errors.New("media: total images exceed 64 MiB limit")
	}

	dialer := &net.Dialer{Timeout: 10 * time.Second}
	tr := &http.Transport{
		DialContext: func(dctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIPAddr(dctx, host)
			if err != nil || len(ips) == 0 {
				return nil, errors.New("media: DNS lookup failed for image host")
			}
			for _, ip := range ips {
				if !IsPublicIP(ip.IP) {
					return nil, errors.New("media: blocked non-public image address")
				}
			}
			return dialer.DialContext(dctx, network, net.JoinHostPort(ips[0].IP.String(), port))
		},
	}
	defer tr.CloseIdleConnections()

	client := &http.Client{
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return errors.New("media: too many image redirects")
			}
			prev := via[len(via)-1].URL
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return errors.New("media: blocked non-http(s) image redirect")
			}
			if prev.Scheme == "https" && req.URL.Scheme != "https" {
				return errors.New("media: blocked https-to-http redirect")
			}
			if req.URL.User != nil {
				return errors.New("media: redirect contains userinfo")
			}
			return nil
		},
	}

	for _, img := range inputs {
		if img.RemoteURL == "" {
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, img.RemoteURL, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "image/png, image/jpeg, image/webp")
		req.Header.Set("Accept-Encoding", "identity")
		req.Header.Set("User-Agent", wire.UserAgent)

		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("media: image download failed: %w", err)
		}
		remain := min(MaxSingleImageBytes, MaxTotalImageBytes-usedBytes)
		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			return fmt.Errorf("media: remote image HTTP %d", resp.StatusCode)
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, int64(remain)+1))
		_ = resp.Body.Close()
		if err != nil {
			return fmt.Errorf("media: read remote image failed: %w", err)
		}
		if len(data) == 0 || len(data) > remain {
			return errors.New("media: remote image exceeds byte budget")
		}
		mimeType, ok := DetectMimeType(data)
		if !ok {
			return errors.New("media: unsupported remote image format")
		}
		img.Data = data
		img.MimeType = mimeType
		img.RemoteURL = ""
		usedBytes += len(data)
	}
	return nil
}
