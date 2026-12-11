package proxy

import "testing"

func TestNormalizeURL(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{in: "", want: ""},
		{in: "   ", want: ""},
		{in: "  socks5://u:p@127.0.0.1:1080  ", want: "socks5://u:p@127.0.0.1:1080"},
		{in: "127.0.0.1:8080", want: "http://127.0.0.1:8080"},
		{in: "http://u:p@proxy.example:3128", want: "http://u:p@proxy.example:3128"},
		{in: "https://proxy.example:3128", want: "https://proxy.example:3128"},
		{in: "socks5h://proxy.example:1080", want: "socks5h://proxy.example:1080"},
		{in: "ftp://proxy.example:21", wantErr: true},
		{in: "socks5://", wantErr: true},
		{in: "socks5://u:p@proxy.example:1080 extra", wantErr: true},
		{in: "socks5://u:p@proxy.example:1080\r\nX-Injected: 1", wantErr: true},
	}
	for _, c := range cases {
		got, err := NormalizeURL(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("NormalizeURL(%q) = %q, want an error", c.in, got)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("NormalizeURL(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
}

func TestMaskURL(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"socks5://alice:s3cret@127.0.0.1:1080", "socks5://alice:***@127.0.0.1:1080"},
		{"http://127.0.0.1:8080", "http://127.0.0.1:8080"},
		{"http://alice@proxy.example:3128", "http://alice@proxy.example:3128"},
		{"not a url", "***"},
	}
	for _, c := range cases {
		if got := MaskURL(c.in); got != c.want {
			t.Errorf("MaskURL(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
