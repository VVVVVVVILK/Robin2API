package media

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/vilk/robin2api/internal/wire"
)

const (
	// DefaultUploadOrigin is Google's resumable storage upload endpoint for Robin media.
	DefaultUploadOrigin = "https://push.clients6.google.com"
	uploadPushID        = "feeds/mcudyrk2a4khkz"
	uploadTenantID      = "bard-storage"
)

// BlobCache is a RAM-only LRU cache mapping (scope, mime, sha256) -> BlobID.
// Raw image bytes are never retained in memory.
type BlobCache struct {
	mu      sync.Mutex
	max     int
	ttl     time.Duration
	ll      *list.List
	entries map[string]*list.Element
	now     func() time.Time
}

type blobEntry struct {
	key       string
	ref       wire.ImageBlobRef
	expiresAt time.Time
}

// NewBlobCache constructs a bounded LRU blob ID cache.
func NewBlobCache(maxEntries int, ttl time.Duration) *BlobCache {
	if maxEntries <= 0 {
		maxEntries = 2048
	}
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	return &BlobCache{
		max:     maxEntries,
		ttl:     ttl,
		ll:      list.New(),
		entries: make(map[string]*list.Element, maxEntries),
		now:     time.Now,
	}
}

// Key computes the scoped cache key for an account/token, mime type, and image payload.
func (c *BlobCache) Key(scope, mimeType string, data []byte) string {
	sum := sha256.Sum256(data)
	return scope + "\x00" + mimeType + "\x00" + hex.EncodeToString(sum[:])
}

// Get retrieves an unexpired cached blob reference.
func (c *BlobCache) Get(key string) (wire.ImageBlobRef, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[key]
	if !ok {
		return wire.ImageBlobRef{}, false
	}
	ent := elem.Value.(*blobEntry)
	if !ent.expiresAt.After(c.now()) {
		c.ll.Remove(elem)
		delete(c.entries, key)
		return wire.ImageBlobRef{}, false
	}
	c.ll.MoveToFront(elem)
	return ent.ref, true
}

// Put stores a blob reference under key with LRU eviction.
func (c *BlobCache) Put(key string, ref wire.ImageBlobRef) {
	if key == "" || ref.BlobID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		ent := elem.Value.(*blobEntry)
		ent.ref = ref
		ent.expiresAt = c.now().Add(c.ttl)
		c.ll.MoveToFront(elem)
		return
	}
	for c.ll.Len() >= c.max {
		back := c.ll.Back()
		if back == nil {
			break
		}
		ent := back.Value.(*blobEntry)
		c.ll.Remove(back)
		delete(c.entries, ent.key)
	}
	elem := c.ll.PushFront(&blobEntry{
		key:       key,
		ref:       ref,
		expiresAt: c.now().Add(c.ttl),
	})
	c.entries[key] = elem
}

// DeleteScope evicts all cached blobs belonging to the given account prefix.
func (c *BlobCache) DeleteScope(accountPrefix string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	prefix := accountPrefix + ":"
	for k, elem := range c.entries {
		if strings.HasPrefix(k, prefix) {
			c.ll.Remove(elem)
			delete(c.entries, k)
		}
	}
}

// Uploader handles Google resumable image uploads over HTTP/2.
type Uploader struct {
	Client *http.Client
	Origin string
	Cache  *BlobCache
}

// UploadBatch uploads all images concurrently (bounded) and returns ordered ImageBlobRefs.
func (u *Uploader) UploadBatch(ctx context.Context, accountScope, accessToken string, images []*ImageInput) ([]wire.ImageBlobRef, error) {
	if len(images) == 0 {
		return nil, nil
	}
	if accessToken == "" || strings.ContainsAny(accessToken, " \t\r\n") {
		return nil, errors.New("media: access token required for upload")
	}
	origin := u.Origin
	if origin == "" {
		origin = DefaultUploadOrigin
	}
	originURL, err := url.Parse(origin)
	if err != nil {
		return nil, err
	}

	results := make([]wire.ImageBlobRef, len(images))
	type job struct {
		index int
		key   string
		img   *ImageInput
	}
	var pending []job
	for i, img := range images {
		if len(img.Data) == 0 || img.MimeType == "" {
			return nil, errors.New("media: unhydrated image input")
		}
		var cacheKey string
		if u.Cache != nil && accountScope != "" {
			cacheKey = u.Cache.Key(accountScope, img.MimeType, img.Data)
			if ref, ok := u.Cache.Get(cacheKey); ok {
				results[i] = ref
				continue
			}
		}
		pending = append(pending, job{index: i, key: cacheKey, img: img})
	}
	if len(pending) == 0 {
		return results, nil
	}

	sem := make(chan struct{}, 4)
	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)
	batchCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	for _, j := range pending {
		wg.Add(1)
		go func(j job) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-batchCtx.Done():
				return
			}
			ref, err := u.uploadOne(batchCtx, originURL, accessToken, j.img)
			if err != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = err
					cancel()
				}
				errMu.Unlock()
				return
			}
			results[j.index] = ref
			if u.Cache != nil && j.key != "" {
				u.Cache.Put(j.key, ref)
			}
		}(j)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	return results, nil
}

func (u *Uploader) uploadOne(ctx context.Context, originURL *url.URL, accessToken string, img *ImageInput) (wire.ImageBlobRef, error) {
	startURL := strings.TrimRight(originURL.String(), "/") + "/upload/"
	req1, err := http.NewRequestWithContext(ctx, http.MethodPost, startURL, nil)
	if err != nil {
		return wire.ImageBlobRef{}, err
	}
	req1.Header.Set("Authorization", "Bearer "+accessToken)
	req1.Header.Set("Push-Id", uploadPushID)
	req1.Header.Set("X-Tenant-Id", uploadTenantID)
	req1.Header.Set("X-Goog-Upload-Protocol", "resumable")
	req1.Header.Set("X-Goog-Upload-Command", "start")
	req1.Header.Set("X-Goog-Upload-Content-Type", img.MimeType)
	req1.Header.Set("X-Goog-Upload-Content-Length", strconv.Itoa(len(img.Data)))
	req1.Header.Set("User-Agent", wire.UserAgent)

	resp1, err := u.Client.Do(req1)
	if err != nil {
		return wire.ImageBlobRef{}, fmt.Errorf("media: upload start failed: %w", err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp1.Body, 8192))
	_ = resp1.Body.Close()

	if resp1.StatusCode != http.StatusOK {
		return wire.ImageBlobRef{}, fmt.Errorf("media: upload start rejected (HTTP %d)", resp1.StatusCode)
	}
	if !strings.EqualFold(resp1.Header.Get("X-Goog-Upload-Status"), "active") {
		return wire.ImageBlobRef{}, errors.New("media: upload start status not active")
	}
	locRaw := resp1.Header.Get("X-Goog-Upload-Url")
	locURL, err := url.Parse(locRaw)
	if err != nil || locURL.Scheme != originURL.Scheme || locURL.Host != originURL.Host || !strings.HasPrefix(locURL.Path, "/upload/") {
		return wire.ImageBlobRef{}, errors.New("media: upload location host mismatch")
	}

	req2, err := http.NewRequestWithContext(ctx, http.MethodPut, locURL.String(), bytes.NewReader(img.Data))
	if err != nil {
		return wire.ImageBlobRef{}, err
	}
	req2.ContentLength = int64(len(img.Data))
	req2.Header.Set("X-Goog-Upload-Protocol", "resumable")
	req2.Header.Set("X-Goog-Upload-Command", "upload, finalize")
	req2.Header.Set("X-Goog-Upload-Offset", "0")
	req2.Header.Set("User-Agent", wire.UserAgent)

	resp2, err := u.Client.Do(req2)
	if err != nil {
		return wire.ImageBlobRef{}, fmt.Errorf("media: upload finalize failed: %w", err)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp2.Body, 4097))
	_ = resp2.Body.Close()
	if readErr != nil {
		return wire.ImageBlobRef{}, fmt.Errorf("media: upload finalize read failed: %w", readErr)
	}
	if resp2.StatusCode != http.StatusOK || !strings.EqualFold(resp2.Header.Get("X-Goog-Upload-Status"), "final") {
		return wire.ImageBlobRef{}, fmt.Errorf("media: upload finalize rejected (HTTP %d)", resp2.StatusCode)
	}
	blobID := string(body)
	if blobID == "" || len(blobID) > 4096 || !utf8.ValidString(blobID) || strings.ContainsAny(blobID, " \t\r\n") {
		return wire.ImageBlobRef{}, errors.New("media: invalid blob id returned by upload")
	}
	return wire.ImageBlobRef{BlobID: blobID, MimeType: img.MimeType}, nil
}
