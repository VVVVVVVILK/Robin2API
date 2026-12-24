package proxy

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestResolveProxyAndNoProxy(t *testing.T) {
	d := NewDialer("")
	env := map[string]string{
		"HTTPS_PROXY": "http://user:pass@127.0.0.1:8080",
		"NO_PROXY":    "localhost, .internal.local:443",
	}
	getenv := func(k string) string { return env[k] }

	u, err := d.ResolveProxy("https", "robinfrontend-pa.googleapis.com", "443", getenv)
	if err != nil || u == nil || u.Host != "127.0.0.1:8080" {
		t.Fatalf("expected proxy 127.0.0.1:8080, got %v (err=%v)", u, err)
	}
	u, err = d.ResolveProxy("https", "api.internal.local", "443", getenv)
	if err != nil || u != nil {
		t.Fatalf("expected NO_PROXY bypass, got %v (err=%v)", u, err)
	}
	u, err = d.ResolveProxy("https", "localhost", "8787", getenv)
	if err != nil || u != nil {
		t.Fatalf("expected localhost bypass, got %v (err=%v)", u, err)
	}
}

func TestHTTPConnectTunnelAndGracefulClose(t *testing.T) {
	// Target echo server
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen echo: %v", err)
	}
	defer echoLn.Close()
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	// Mock HTTP CONNECT proxy requiring Basic auth
	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen proxy: %v", err)
	}
	defer proxyLn.Close()
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:secret"))
	go func() {
		for {
			c, err := proxyLn.Accept()
			if err != nil {
				return
			}
			go func(client net.Conn) {
				defer client.Close()
				br := bufio.NewReader(client)
				req, err := http.ReadRequest(br)
				if err != nil || req.Method != http.MethodConnect {
					return
				}
				if req.Header.Get("Proxy-Authorization") != wantAuth {
					_, _ = io.WriteString(client, "HTTP/1.1 407 Proxy Auth Required\r\n\r\n")
					return
				}
				up, err := net.Dial("tcp", req.Host)
				if err != nil {
					_, _ = io.WriteString(client, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
					return
				}
				defer up.Close()
				_, _ = io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n")
				go io.Copy(up, br)
				_, _ = io.Copy(client, up)
			}(c)
		}
	}()

	d := NewDialer("http://alice:secret@" + proxyLn.Addr().String())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, err := d.DialContext(ctx, "tcp", echoLn.Addr().String())
	if err != nil {
		t.Fatalf("DialContext via HTTP CONNECT failed: %v", err)
	}
	if d.ActiveCount() != 1 {
		t.Fatalf("expected 1 active conn, got %d", d.ActiveCount())
	}
	msg := "hello-through-connect"
	if _, err := io.WriteString(conn, msg); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(buf) != msg {
		t.Fatalf("got %q, want %q", string(buf), msg)
	}

	d.CloseAll()
	if d.ActiveCount() != 0 {
		t.Fatalf("expected 0 active conns after CloseAll, got %d", d.ActiveCount())
	}
}

func TestSOCKS5TunnelWithAuth(t *testing.T) {
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen echo: %v", err)
	}
	defer echoLn.Close()
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	socksLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen socks5: %v", err)
	}
	defer socksLn.Close()
	go func() {
		for {
			c, err := socksLn.Accept()
			if err != nil {
				return
			}
			go func(client net.Conn) {
				defer client.Close()
				var hdr [2]byte
				if _, err := io.ReadFull(client, hdr[:]); err != nil {
					return
				}
				methods := make([]byte, hdr[1])
				if _, err := io.ReadFull(client, methods); err != nil {
					return
				}
				// Select user/pass auth (0x02)
				_, _ = client.Write([]byte{0x05, 0x02})
				var ah [2]byte
				if _, err := io.ReadFull(client, ah[:]); err != nil {
					return
				}
				user := make([]byte, ah[1])
				_, _ = io.ReadFull(client, user)
				var pl [1]byte
				_, _ = io.ReadFull(client, pl[:])
				pass := make([]byte, pl[0])
				_, _ = io.ReadFull(client, pass)
				if string(user) != "vilk" || string(pass) != "pass123" {
					_, _ = client.Write([]byte{0x01, 0x01})
					return
				}
				_, _ = client.Write([]byte{0x01, 0x00})

				var reqHdr [4]byte
				if _, err := io.ReadFull(client, reqHdr[:]); err != nil {
					return
				}
				var host string
				switch reqHdr[3] {
				case 0x01:
					var ip [4]byte
					_, _ = io.ReadFull(client, ip[:])
					host = net.IP(ip[:]).String()
				case 0x03:
					var dl [1]byte
					_, _ = io.ReadFull(client, dl[:])
					dom := make([]byte, dl[0])
					_, _ = io.ReadFull(client, dom)
					host = string(dom)
				}
				var pb [2]byte
				_, _ = io.ReadFull(client, pb[:])
				port := binary.BigEndian.Uint16(pb[:])
				up, err := net.Dial("tcp", net.JoinHostPort(host, strings.TrimSpace(strconvItoa(int(port)))))
				if err != nil {
					_, _ = client.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
					return
				}
				defer up.Close()
				_, _ = client.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})
				go io.Copy(up, client)
				_, _ = io.Copy(client, up)
			}(c)
		}
	}()

	d := NewDialer("socks5://vilk:pass123@" + socksLn.Addr().String())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := d.DialContext(ctx, "tcp", echoLn.Addr().String())
	if err != nil {
		t.Fatalf("DialContext via SOCKS5 failed: %v", err)
	}
	defer conn.Close()
	msg := "socks5-ok"
	_, _ = io.WriteString(conn, msg)
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(conn, got); err != nil || string(got) != msg {
		t.Fatalf("socks5 echo mismatch: %q (err=%v)", string(got), err)
	}
}

func strconvItoa(v int) string {
	if v == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b[i:])
}

func TestRedactProxyURLAndActiveProxySummary(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"http://127.0.0.1:7890", "http://127.0.0.1:7890"},
		{"http://alice:s3cr3t@127.0.0.1:7890", "http://alice:%2A%2A%2A@127.0.0.1:7890"},
		{"socks5://tokenonly@127.0.0.1:1080", "socks5://%2A%2A%2A@127.0.0.1:1080"},
		{"bob:pw@proxy.local:8080", "bob:%2A%2A%2A@proxy.local:8080"},
	}
	for _, tc := range cases {
		got := RedactProxyURL(tc.in)
		if strings.Contains(got, "s3cr3t") || strings.Contains(got, "tokenonly") || strings.Contains(got, ":pw@") {
			t.Fatalf("RedactProxyURL(%q) leaked secret: %q", tc.in, got)
		}
		if got != tc.want {
			t.Fatalf("RedactProxyURL(%q)=%q, want %q", tc.in, got, tc.want)
		}
	}
	d := NewDialer("http://ops:topsecret@127.0.0.1:7890")
	sum := d.ActiveProxySummary()
	if strings.Contains(sum, "topsecret") {
		t.Fatalf("ActiveProxySummary leaked password: %q", sum)
	}
	if !strings.Contains(sum, "127.0.0.1:7890") {
		t.Fatalf("ActiveProxySummary missing host: %q", sum)
	}
}
