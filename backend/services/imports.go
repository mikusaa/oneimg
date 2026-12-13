package services

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/netip"
	"net/textproto"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	DefaultImportGlobalLimit  = 4
	DefaultImportPerUserLimit = 2

	defaultImportTotalTimeout = 60 * time.Second
	defaultImportIdleTimeout  = 10 * time.Second
	defaultImportMinRate      = 4 << 10 // 4 KiB/s sustained minimum after idle window
)

var (
	ErrImportURLInvalid = errors.New("remote image URL is invalid")
	ErrImportSSRF       = errors.New("remote address is not public")
	ErrImportTooLarge   = errors.New("remote image exceeds size limit")
	ErrImportNotImage   = errors.New("remote response is not an image")
	ErrImportBusy       = errors.New("remote import concurrency limit reached")
	ErrImportTimeout    = errors.New("remote image download timed out")
)

var (
	remoteImportDialer    = &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	remoteImportTransport = &http.Transport{
		Proxy:                 nil,
		DialContext:           dialPublicAddr,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
		DisableCompression:    true,
	}
	remoteImportRoundTripper http.RoundTripper = remoteImportTransport
	remoteImportTotalTimeout                   = defaultImportTotalTimeout
	remoteImportIdleTimeout                    = defaultImportIdleTimeout
	remoteImportMinRate      int64             = defaultImportMinRate
)

var (
	prefix6to4        = netip.MustParsePrefix("2002::/16")
	nonPublicPrefixes = []netip.Prefix{
		// IPv4 non-public ranges
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("127.0.0.0/8"),
		netip.MustParsePrefix("169.254.0.0/16"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("198.51.100.0/24"),
		netip.MustParsePrefix("203.0.113.0/24"),
		netip.MustParsePrefix("224.0.0.0/4"),
		netip.MustParsePrefix("240.0.0.0/4"),
		// IPv6 non-public ranges
		netip.MustParsePrefix("::/128"),
		netip.MustParsePrefix("::1/128"),
		netip.MustParsePrefix("::/96"),
		netip.MustParsePrefix("::ffff:0:0:0/96"),
		netip.MustParsePrefix("64:ff9b::/96"),
		netip.MustParsePrefix("64:ff9b:1::/48"),
		netip.MustParsePrefix("100::/64"),
		netip.MustParsePrefix("2001:db8::/32"),
		netip.MustParsePrefix("fc00::/7"),
		netip.MustParsePrefix("fe80::/10"),
		netip.MustParsePrefix("ff00::/8"),
	}
)

type ImportLimiter struct {
	mu           sync.Mutex
	globalLimit  int
	perUserLimit int
	inFlight     int
	perUser      map[int]int
}

func NewImportLimiter(globalLimit, perUserLimit int) *ImportLimiter {
	if globalLimit <= 0 {
		globalLimit = DefaultImportGlobalLimit
	}
	if perUserLimit <= 0 {
		perUserLimit = DefaultImportPerUserLimit
	}
	return &ImportLimiter{
		globalLimit:  globalLimit,
		perUserLimit: perUserLimit,
		perUser:      make(map[int]int),
	}
}

func (l *ImportLimiter) Acquire(userID int) (func(), error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inFlight >= l.globalLimit || l.perUser[userID] >= l.perUserLimit {
		return nil, ErrImportBusy
	}
	l.inFlight++
	l.perUser[userID]++
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.inFlight--
			if l.perUser[userID] <= 1 {
				delete(l.perUser, userID)
			} else {
				l.perUser[userID]--
			}
		})
	}, nil
}

func dialPublicAddr(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(ips) == 0 {
		return nil, ErrImportURLInvalid
	}
	for _, item := range ips {
		if !isPublicIP(item.IP) {
			return nil, ErrImportSSRF
		}
	}
	return remoteImportDialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
}

type importBodyReader struct {
	r           io.Reader
	idleTimeout time.Duration
	minRate     int64
	startedAt   time.Time
	totalRead   int64
	cancel      context.CancelFunc
	timedOut    atomic.Bool
}

func newImportBodyReader(r io.Reader, idleTimeout time.Duration, minRate int64, cancel context.CancelFunc) *importBodyReader {
	return &importBodyReader{
		r:           r,
		idleTimeout: idleTimeout,
		minRate:     minRate,
		startedAt:   time.Now(),
		cancel:      cancel,
	}
}

func (ir *importBodyReader) Read(p []byte) (int, error) {
	if ir.idleTimeout <= 0 {
		return ir.r.Read(p)
	}
	timer := time.AfterFunc(ir.idleTimeout, func() {
		ir.timedOut.Store(true)
		ir.cancel()
	})
	n, err := ir.r.Read(p)
	timer.Stop()
	ir.totalRead += int64(n)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return n, io.EOF
		}
		if ir.timedOut.Load() {
			return n, ErrImportTimeout
		}
		return n, err
	}
	if ir.timedOut.Load() {
		return n, ErrImportTimeout
	}
	if ir.minRate > 0 {
		if elapsed := time.Since(ir.startedAt); elapsed >= ir.idleTimeout {
			if float64(ir.totalRead) < elapsed.Seconds()*float64(ir.minRate) {
				ir.cancel()
				return n, ErrImportTimeout
			}
		}
	}
	return n, nil
}

func DownloadRemoteImage(ctx context.Context, rawURL string, maximum int64) (*multipart.FileHeader, func(), error) {
	parsed, err := validateRemoteURL(rawURL)
	if err != nil {
		return nil, nil, err
	}
	downloadCtx, cancel := context.WithTimeout(ctx, remoteImportTotalTimeout)
	defer cancel()

	client := &http.Client{
		Transport: remoteImportRoundTripper,
		CheckRedirect: func(request *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			_, err := validateRemoteURL(request.URL.String())
			return err
		},
	}
	request, err := http.NewRequestWithContext(downloadCtx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return nil, nil, errors.Join(ErrImportURLInvalid, err)
	}
	request.Header.Set("Accept", "image/*")
	request.Header.Set("User-Agent", "OneImg/1.0")
	if host := strings.ToLower(request.URL.Hostname()); host == "pximg.net" || strings.HasSuffix(host, ".pximg.net") {
		request.Header.Set("Referer", "https://www.pixiv.net/")
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, nil, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, nil, fmt.Errorf("remote status %d", response.StatusCode)
	}
	if response.ContentLength > maximum {
		return nil, nil, ErrImportTooLarge
	}

	bodyReader := newImportBodyReader(response.Body, remoteImportIdleTimeout, remoteImportMinRate, cancel)
	limited := io.LimitReader(bodyReader, maximum+1)

	var sniffBuf [512]byte
	n, readErr := io.ReadFull(limited, sniffBuf[:])
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return nil, nil, readErr
	}
	if int64(n) > maximum {
		return nil, nil, ErrImportTooLarge
	}
	head := sniffBuf[:n]
	contentType := http.DetectContentType(head)
	if !strings.HasPrefix(contentType, "image/") {
		return nil, nil, ErrImportNotImage
	}
	name := filepath.Base(parsed.Path)
	if name == "" || name == "." || name == "/" {
		name = "imported-image"
	}
	name = strings.ReplaceAll(strings.ReplaceAll(name, "\r", ""), "\n", "")

	var remaining io.Reader
	if readErr == nil {
		remaining = limited
	}
	return spoolMultipartHeader(head, remaining, maximum, name, contentType)
}

func validateRemoteURL(rawURL string) (*url.URL, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Host == "" || parsed.User != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, ErrImportURLInvalid
	}
	host := parsed.Hostname()
	if host == "" {
		return nil, ErrImportURLInvalid
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if !isPublicAddr(addr.WithZone("")) {
			return nil, ErrImportSSRF
		}
	}
	return parsed, nil
}

func isPublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	return isPublicAddr(addr)
}

func isPublicAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.WithZone("").Unmap()
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsUnspecified() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() || addr.IsInterfaceLocalMulticast() || !addr.IsGlobalUnicast() {
		return false
	}
	if prefix6to4.Contains(addr) {
		raw := addr.As16()
		embedded := netip.AddrFrom4([4]byte{raw[2], raw[3], raw[4], raw[5]})
		return isPublicAddr(embedded)
	}
	for _, prefix := range nonPublicPrefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

func spoolMultipartHeader(head []byte, remaining io.Reader, maximum int64, name, contentType string) (*multipart.FileHeader, func(), error) {
	pr, pw := io.Pipe()
	writer := multipart.NewWriter(pw)
	boundary := writer.Boundary()

	var writeErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		header := textproto.MIMEHeader{
			"Content-Disposition": {fmt.Sprintf(`form-data; name="images"; filename="%s"`, strings.ReplaceAll(name, `"`, ""))},
			"Content-Type":        {contentType},
		}
		part, err := writer.CreatePart(header)
		if err != nil {
			writeErr = err
			_ = pw.CloseWithError(err)
			return
		}
		total := int64(len(head))
		if _, err := part.Write(head); err != nil {
			writeErr = err
			_ = pw.CloseWithError(err)
			return
		}
		if remaining != nil {
			copied, err := io.Copy(part, remaining)
			if err != nil {
				writeErr = err
				_ = pw.CloseWithError(err)
				return
			}
			total += copied
			if total > maximum {
				writeErr = ErrImportTooLarge
				_ = pw.CloseWithError(ErrImportTooLarge)
				return
			}
		}
		if err := writer.Close(); err != nil {
			writeErr = err
			_ = pw.CloseWithError(err)
			return
		}
		_ = pw.Close()
	}()

	form, err := multipart.NewReader(pr, boundary).ReadForm(0)
	if err != nil {
		_ = pr.CloseWithError(err)
		<-done
		if writeErr != nil {
			return nil, nil, writeErr
		}
		return nil, nil, err
	}
	<-done
	if writeErr != nil {
		_ = form.RemoveAll()
		return nil, nil, writeErr
	}
	files := form.File["images"]
	if len(files) != 1 {
		_ = form.RemoveAll()
		return nil, nil, errors.New("could not construct image upload")
	}
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			_ = form.RemoveAll()
		})
	}
	return files[0], cleanup, nil
}
