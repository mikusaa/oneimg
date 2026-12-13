package services

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func withFakeImportHTTP(t *testing.T, rt http.RoundTripper, idleTimeout time.Duration, minRate int64) {
	t.Helper()
	origRT := remoteImportRoundTripper
	origIdle := remoteImportIdleTimeout
	origRate := remoteImportMinRate
	origTotal := remoteImportTotalTimeout
	remoteImportRoundTripper = rt
	remoteImportIdleTimeout = idleTimeout
	remoteImportMinRate = minRate
	remoteImportTotalTimeout = 5 * time.Second
	t.Cleanup(func() {
		remoteImportRoundTripper = origRT
		remoteImportIdleTimeout = origIdle
		remoteImportMinRate = origRate
		remoteImportTotalTimeout = origTotal
	})
}

func testPNGPayload(t *testing.T, width, height int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, width, height))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestIsPublicIPRejectsAllNonPublicRanges(t *testing.T) {
	tests := []struct {
		ip   string
		want bool
	}{
		// Public IPv4
		{"1.1.1.1", true},
		{"8.8.8.8", true},
		{"93.184.216.34", true},
		{"198.20.0.1", true}, // outside 198.18.0.0/15
		{"100.63.255.255", true},
		{"100.128.0.1", true},
		// Public IPv6
		{"2606:4700:4700::1111", true},
		{"2001:4860:4860::8888", true},
		// IPv4-mapped public IPv6
		{"::ffff:8.8.8.8", true},
		// 6to4 embedding public IPv4 (8.8.8.8 -> 0808:0808)
		{"2002:0808:0808::1", true},
		{"2002:0101:0101::1", true},

		// IPv4 non-public
		{"0.0.0.0", false},
		{"0.1.2.3", false},
		{"10.0.0.1", false},
		{"100.64.0.1", false},
		{"100.127.255.254", false},
		{"127.0.0.1", false},
		{"127.255.255.254", false},
		{"169.254.169.254", false},
		{"172.16.0.1", false},
		{"172.31.255.254", false},
		{"192.0.0.1", false},
		{"192.0.2.1", false},
		{"192.168.1.1", false},
		{"198.18.0.1", false},
		{"198.19.255.254", false},
		{"198.51.100.1", false},
		{"203.0.113.1", false},
		{"224.0.0.1", false},
		{"239.255.255.250", false},
		{"240.0.0.1", false},
		{"255.255.255.255", false},

		// IPv6 non-public
		{"::", false},
		{"::1", false},
		{"::127.0.0.1", false}, // deprecated IPv4-compatible
		{"::ffff:127.0.0.1", false},
		{"::ffff:10.0.0.1", false},
		{"::ffff:100.64.0.1", false},
		{"::ffff:169.254.169.254", false},
		{"::ffff:198.18.0.1", false},
		{"::ffff:0:127.0.0.1", false}, // IPv4-translated
		{"64:ff9b::8.8.8.8", false},   // NAT64 well-known
		{"64:ff9b::127.0.0.1", false},
		{"64:ff9b:1::1", false},      // NAT64 local-use
		{"2002:7f00:0001::1", false}, // 6to4 -> 127.0.0.1
		{"2002:0a00:0001::1", false}, // 6to4 -> 10.0.0.1
		{"2002:a9fe:a9fe::1", false}, // 6to4 -> 169.254.169.254
		{"2002:6440:0001::1", false}, // 6to4 -> 100.64.0.1
		{"2002:c612:0001::1", false}, // 6to4 -> 198.18.0.1
		{"2001:db8::1", false},       // documentation
		{"100::1", false},            // discard
		{"fc00::1", false},           // unique local
		{"fd12:3456::1", false},      // unique local
		{"fe80::1", false},           // link-local
		{"ff02::1", false},           // multicast
	}

	if isPublicIP(nil) {
		t.Fatal("nil IP must not be public")
	}
	if isPublicIP(net.IP{1, 2, 3}) {
		t.Fatal("invalid IP slice must not be public")
	}
	for _, tc := range tests {
		ip := net.ParseIP(tc.ip)
		if ip == nil {
			t.Fatalf("failed to parse test IP %q", tc.ip)
		}
		if got := isPublicIP(ip); got != tc.want {
			t.Errorf("isPublicIP(%q) = %v, want %v", tc.ip, got, tc.want)
		}
	}
}

func TestValidateRemoteURLRejectsSSRFLiterals(t *testing.T) {
	ssrfURLs := []string{
		"http://127.0.0.1/a.png",
		"http://100.64.0.1/a.png",
		"http://198.18.0.1/a.png",
		"http://192.0.0.1/a.png",
		"http://240.0.0.1/a.png",
		"http://[::ffff:127.0.0.1]/a.png",
		"http://[64:ff9b::8.8.8.8]/a.png",
		"http://[64:ff9b:1::1]/a.png",
		"http://[2002:7f00:0001::1]/a.png",
		"http://[2001:db8::1]/a.png",
		"http://[100::1]/a.png",
		"http://[fe80::1%25en0]/a.png",
	}
	for _, raw := range ssrfURLs {
		if _, err := validateRemoteURL(raw); !errors.Is(err, ErrImportSSRF) {
			t.Errorf("validateRemoteURL(%q) = %v, want ErrImportSSRF", raw, err)
		}
	}
	for _, raw := range []string{"ftp://8.8.8.8/a.png", "http://user:pass@8.8.8.8/a.png", "not-a-url"} {
		if _, err := validateRemoteURL(raw); !errors.Is(err, ErrImportURLInvalid) {
			t.Errorf("validateRemoteURL(%q) = %v, want ErrImportURLInvalid", raw, err)
		}
	}
	for _, raw := range []string{"https://8.8.8.8/a.png", "https://[2002:0808:0808::1]/a.png", "https://example.com/a.png"} {
		if _, err := validateRemoteURL(raw); err != nil {
			t.Errorf("validateRemoteURL(%q) unexpected error: %v", raw, err)
		}
	}
}

func TestImportLimiterEnforcesGlobalAndPerUserCaps(t *testing.T) {
	limiter := NewImportLimiter(4, 2)

	r1a, err := limiter.Acquire(1)
	if err != nil {
		t.Fatalf("user 1 slot 1: %v", err)
	}
	r1b, err := limiter.Acquire(1)
	if err != nil {
		t.Fatalf("user 1 slot 2: %v", err)
	}
	if _, err := limiter.Acquire(1); !errors.Is(err, ErrImportBusy) {
		t.Fatalf("user 1 slot 3 = %v, want ErrImportBusy", err)
	}

	r2a, err := limiter.Acquire(2)
	if err != nil {
		t.Fatalf("user 2 slot 1: %v", err)
	}
	r2b, err := limiter.Acquire(2)
	if err != nil {
		t.Fatalf("user 2 slot 2: %v", err)
	}
	// Global cap (4) reached; user 3 must be rejected.
	if _, err := limiter.Acquire(3); !errors.Is(err, ErrImportBusy) {
		t.Fatalf("user 3 when global full = %v, want ErrImportBusy", err)
	}

	// Releasing twice must be idempotent and only free one slot.
	r1a()
	r1a()
	r3a, err := limiter.Acquire(3)
	if err != nil {
		t.Fatalf("user 3 after release: %v", err)
	}
	if _, err := limiter.Acquire(4); !errors.Is(err, ErrImportBusy) {
		t.Fatalf("user 4 should fail because double-release must not underflow: %v", err)
	}

	r1b()
	r2a()
	r2b()
	r3a()

	limiter.mu.Lock()
	inFlight, users := limiter.inFlight, len(limiter.perUser)
	limiter.mu.Unlock()
	if inFlight != 0 || users != 0 {
		t.Fatalf("limiter not drained cleanly: inFlight=%d perUser=%d", inFlight, users)
	}

	// Concurrent acquire/release race check.
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		userID := (i % 4) + 1
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				if rel, err := limiter.Acquire(userID); err == nil {
					time.Sleep(time.Millisecond)
					rel()
				}
			}
		}()
	}
	wg.Wait()
	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	if limiter.inFlight != 0 || len(limiter.perUser) != 0 {
		t.Fatalf("post-race state leaked: inFlight=%d perUser=%d", limiter.inFlight, len(limiter.perUser))
	}
}

func TestRemoteImportTransportConfigAndReuse(t *testing.T) {
	if remoteImportTransport == nil {
		t.Fatal("remoteImportTransport is nil")
	}
	if remoteImportTransport.Proxy != nil {
		t.Fatal("remoteImportTransport.Proxy must be nil")
	}
	if !remoteImportTransport.DisableCompression {
		t.Fatal("remoteImportTransport.DisableCompression must be true")
	}
	if remoteImportTransport.MaxIdleConns <= 0 || remoteImportTransport.IdleConnTimeout <= 0 ||
		remoteImportTransport.TLSHandshakeTimeout <= 0 || remoteImportTransport.ResponseHeaderTimeout <= 0 {
		t.Fatalf("remoteImportTransport timeouts/pooling not configured: %+v", remoteImportTransport)
	}
}

func TestDownloadRemoteImageSpoolsToDiskAndCleansUp(t *testing.T) {
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	payload := testPNGPayload(t, 64, 64)
	withFakeImportHTTP(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			Header:        http.Header{"Content-Type": {"image/png"}},
			ContentLength: int64(len(payload)),
			Body:          io.NopCloser(bytes.NewReader(payload)),
			Request:       r,
		}, nil
	}), time.Second, 1024)

	header, cleanup, err := DownloadRemoteImage(context.Background(), "https://8.8.8.8/pic.png", int64(len(payload)+1024))
	if err != nil {
		t.Fatalf("DownloadRemoteImage() error = %v", err)
	}
	matches, _ := filepath.Glob(filepath.Join(temp, "multipart-*"))
	if len(matches) != 1 {
		cleanup()
		t.Fatalf("expected 1 spooled multipart file in TMPDIR, got %v", matches)
	}
	f, err := header.Open()
	if err != nil {
		cleanup()
		t.Fatalf("header.Open() error = %v", err)
	}
	got, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil || !bytes.Equal(got, payload) {
		cleanup()
		t.Fatalf("downloaded bytes mismatch: err=%v len=%d want=%d", err, len(got), len(payload))
	}
	cleanup()
	cleanup() // idempotent
	matches, _ = filepath.Glob(filepath.Join(temp, "multipart-*"))
	if len(matches) != 0 {
		t.Fatalf("multipart temp file not cleaned up: %v", matches)
	}
}

type stallingBody struct {
	ctx   context.Context
	first []byte
	sent  bool
}

func (b *stallingBody) Read(p []byte) (int, error) {
	if !b.sent && len(b.first) > 0 {
		b.sent = true
		n := copy(p, b.first)
		return n, nil
	}
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (b *stallingBody) Close() error { return nil }

func TestDownloadRemoteImageAbortsOnIdleTimeout(t *testing.T) {
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	prefix := make([]byte, 600)
	copy(prefix, testPNGPayload(t, 16, 16))
	withFakeImportHTTP(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			Header:        http.Header{"Content-Type": {"image/png"}},
			ContentLength: -1,
			Body:          &stallingBody{ctx: r.Context(), first: prefix},
			Request:       r,
		}, nil
	}), 60*time.Millisecond, 4096)

	start := time.Now()
	_, _, err := DownloadRemoteImage(context.Background(), "https://8.8.8.8/stall.png", 1<<20)
	elapsed := time.Since(start)
	if !errors.Is(err, ErrImportTimeout) {
		t.Fatalf("DownloadRemoteImage() err = %v, want ErrImportTimeout", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("idle timeout took too long: %s", elapsed)
	}
	matches, _ := filepath.Glob(filepath.Join(temp, "multipart-*"))
	if len(matches) != 0 {
		t.Fatalf("temp file leaked after idle timeout: %v", matches)
	}
}

type trickleBody struct {
	ctx     context.Context
	initial []byte
	sent    bool
	delay   time.Duration
}

func (b *trickleBody) Read(p []byte) (int, error) {
	if !b.sent && len(b.initial) > 0 {
		b.sent = true
		n := copy(p, b.initial)
		return n, nil
	}
	timer := time.NewTimer(b.delay)
	defer timer.Stop()
	select {
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	case <-timer.C:
		p[0] = 0
		return 1, nil
	}
}

func (b *trickleBody) Close() error { return nil }

func TestDownloadRemoteImageAbortsOnSlowTrickle(t *testing.T) {
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	prefix := make([]byte, 512)
	copy(prefix, testPNGPayload(t, 8, 8))
	// Sends 1 byte every 15ms (66 B/s), well below 64 KiB/s minRate, without ever hitting single-read 80ms idle timeout.
	withFakeImportHTTP(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			Header:        http.Header{"Content-Type": {"image/png"}},
			ContentLength: -1,
			Body:          &trickleBody{ctx: r.Context(), initial: prefix, delay: 15 * time.Millisecond},
			Request:       r,
		}, nil
	}), 80*time.Millisecond, 64<<10)

	start := time.Now()
	_, _, err := DownloadRemoteImage(context.Background(), "https://8.8.8.8/trickle.png", 1<<20)
	elapsed := time.Since(start)
	if !errors.Is(err, ErrImportTimeout) {
		t.Fatalf("DownloadRemoteImage() err = %v, want ErrImportTimeout", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("trickle timeout took too long: %s", elapsed)
	}
	matches, _ := filepath.Glob(filepath.Join(temp, "multipart-*"))
	if len(matches) != 0 {
		t.Fatalf("temp file leaked after trickle timeout: %v", matches)
	}
}

type countingBody struct {
	data  []byte
	off   int
	reads *atomic.Int64
}

func (b *countingBody) Read(p []byte) (int, error) {
	if b.off >= len(b.data) {
		return 0, io.EOF
	}
	n := copy(p, b.data[b.off:])
	b.off += n
	b.reads.Add(int64(n))
	return n, nil
}

func (b *countingBody) Close() error { return nil }

func TestDownloadRemoteImageRejectsOversizedChunkedAndNonImageEarly(t *testing.T) {
	t.Run("oversized chunked", func(t *testing.T) {
		temp := t.TempDir()
		t.Setenv("TMPDIR", temp)
		payload := make([]byte, 2048)
		copy(payload, testPNGPayload(t, 4, 4))
		withFakeImportHTTP(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: -1,
				Body:          io.NopCloser(bytes.NewReader(payload)),
				Request:       r,
			}, nil
		}), time.Second, 1024)

		if _, _, err := DownloadRemoteImage(context.Background(), "https://8.8.8.8/big.png", 1024); !errors.Is(err, ErrImportTooLarge) {
			t.Fatalf("DownloadRemoteImage() err = %v, want ErrImportTooLarge", err)
		}
		matches, _ := filepath.Glob(filepath.Join(temp, "multipart-*"))
		if len(matches) != 0 {
			t.Fatalf("temp file leaked after ErrImportTooLarge: %v", matches)
		}
	})

	t.Run("non-image aborts after sniff", func(t *testing.T) {
		temp := t.TempDir()
		t.Setenv("TMPDIR", temp)
		html := bytes.Repeat([]byte("<html>not an image</html>"), 4000)
		var readBytes atomic.Int64
		withFakeImportHTTP(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(html)),
				Body:          &countingBody{data: html, reads: &readBytes},
				Request:       r,
			}, nil
		}), time.Second, 1024)

		if _, _, err := DownloadRemoteImage(context.Background(), "https://8.8.8.8/page.html", int64(len(html))); !errors.Is(err, ErrImportNotImage) {
			t.Fatalf("DownloadRemoteImage() err = %v, want ErrImportNotImage", err)
		}
		if readBytes.Load() > 512 {
			t.Fatalf("non-image body read %d bytes, expected <= 512", readBytes.Load())
		}
		matches, _ := filepath.Glob(filepath.Join(temp, "multipart-*"))
		if len(matches) != 0 {
			t.Fatalf("temp file created for non-image: %v", matches)
		}
	})
}
