package media

import (
	"context"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

var tinyPNG = []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d}

func TestParseDataURIAndSSRFGuard(t *testing.T) {
	uri := "data:image/png;base64," + base64.StdEncoding.EncodeToString(tinyPNG)
	img, err := ParseImageReference(uri)
	if err != nil || img.MimeType != "image/png" || len(img.Data) != len(tinyPNG) {
		t.Fatalf("ParseImageReference failed: %+v, err=%v", img, err)
	}

	if IsPublicIP(net.ParseIP("127.0.0.1")) {
		t.Fatal("127.0.0.1 must not be public")
	}
	if IsPublicIP(net.ParseIP("10.0.0.1")) {
		t.Fatal("10.0.0.1 must not be public")
	}
	if IsPublicIP(net.ParseIP("100.64.0.1")) {
		t.Fatal("CGNAT 100.64.0.1 must not be public")
	}
	if !IsPublicIP(net.ParseIP("8.8.8.8")) {
		t.Fatal("8.8.8.8 must be public")
	}
	for _, blocked := range []string{
		"192.0.0.1",
		"192.0.2.1",
		"198.18.0.1",
		"198.51.100.1",
		"203.0.113.1",
		"240.0.0.1",
		"2001:db8::1",
		"64:ff9b::1",
		"64:ff9b:1::1",
		"100::1",
		"2001::1",
		"2001:2::1",
	} {
		if IsPublicIP(net.ParseIP(blocked)) {
			t.Fatalf("%s must not be public", blocked)
		}
	}
}

func TestUploaderResumableAndBlobCache(t *testing.T) {
	uploads := 0
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/upload/" {
			if r.Header.Get("X-Goog-Upload-Command") != "start" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("X-Goog-Upload-Status", "active")
			w.Header().Set("X-Goog-Upload-Url", srv.URL+"/upload/session-123")
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method == http.MethodPut && r.URL.Path == "/upload/session-123" {
			uploads++
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("X-Goog-Upload-Status", "final")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("blob_id_xyz"))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	cache := NewBlobCache(16, time.Minute)
	up := &Uploader{Client: srv.Client(), Origin: srv.URL, Cache: cache}
	batch := []*ImageInput{{Data: tinyPNG, MimeType: "image/png"}}

	refs, err := up.UploadBatch(context.Background(), "acc1:tok", "valid-token", batch)
	if err != nil || len(refs) != 1 || refs[0].BlobID != "blob_id_xyz" {
		t.Fatalf("first upload failed: %+v, err=%v", refs, err)
	}
	// Second call should hit LRU blob cache without hitting upstream again
	refs2, err := up.UploadBatch(context.Background(), "acc1:tok", "valid-token", batch)
	if err != nil || len(refs2) != 1 || refs2[0].BlobID != "blob_id_xyz" {
		t.Fatalf("cached upload failed: %+v, err=%v", refs2, err)
	}
	if uploads != 1 {
		t.Fatalf("expected exactly 1 upstream upload due to cache hit, got %d", uploads)
	}
}

func TestRemoteImageHTTPSOnlyAndSizeCaps(t *testing.T) {
	if MaxSingleImageBytes != 10*1024*1024 {
		t.Fatalf("MaxSingleImageBytes=%d, want 10 MiB", MaxSingleImageBytes)
	}
	if MaxTotalImageBytes != 24*1024*1024 {
		t.Fatalf("MaxTotalImageBytes=%d, want 24 MiB", MaxTotalImageBytes)
	}
	if _, err := ParseImageReference("http://example.com/pic.png"); err == nil {
		t.Fatal("expected plain http:// remote image URL to be rejected")
	}
	img, err := ParseImageReference("https://example.com/pic.png")
	if err != nil || img.RemoteURL != "https://example.com/pic.png" {
		t.Fatalf("expected https:// image URL accepted, got img=%+v err=%v", img, err)
	}
	// Three 9 MiB inline images exceed the 24 MiB total cap even though each is under 10 MiB.
	chunk := make([]byte, 9*1024*1024)
	inputs := []*ImageInput{
		{Data: chunk, MimeType: "image/png"},
		{Data: chunk, MimeType: "image/png"},
		{Data: chunk, MimeType: "image/png"},
	}
	if err := DownloadRemoteImages(context.Background(), inputs, time.Second); err == nil {
		t.Fatal("expected total image size over 24 MiB to fail")
	}
}
