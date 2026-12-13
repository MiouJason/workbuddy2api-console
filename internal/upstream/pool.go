package upstream

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	DefaultTransportIdleTTL = 10 * time.Minute
	DefaultSweepInterval    = 1 * time.Minute
	DefaultIdleConnTimeout  = 90 * time.Second
)

// HeaderPair represents a single HTTP header with its exact wire-case key.
type HeaderPair struct {
	Key   string
	Value string
}

type poolKey struct {
	accountUID string
	proxyURL   string
}

type poolEntry struct {
	transport *http.Transport
	lastUsed  atomic.Int64 // UnixNano
}

// ClientPool maintains isolated HTTP/1.1 keep-alive transports keyed by
// (accountUID, proxyURL). Two distinct accountUIDs never share TCP/TLS
// connections.
type ClientPool struct {
	mu         sync.RWMutex
	entries    map[poolKey]*poolEntry
	idleTTL    time.Duration
	sweepEvery time.Duration
	lastSweep  atomic.Int64 // UnixNano
	nowFunc    func() time.Time
	tlsConfig  *tls.Config
}

// NewClientPool creates a ClientPool with default 10-minute idle transport eviction.
func NewClientPool() *ClientPool {
	return &ClientPool{
		entries:    make(map[poolKey]*poolEntry),
		idleTTL:    DefaultTransportIdleTTL,
		sweepEvery: DefaultSweepInterval,
		nowFunc:    time.Now,
	}
}

func (p *ClientPool) now() time.Time {
	if p.nowFunc != nil {
		return p.nowFunc()
	}
	return time.Now()
}

// StartSweeper optionally runs a background goroutine that periodically evicts
// transports unused longer than idleTTL until ctx is canceled.
func (p *ClientPool) StartSweeper(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = p.sweepEvery
	}
	if interval <= 0 {
		interval = DefaultSweepInterval
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				p.Sweep()
			}
		}
	}()
}

// Sweep evicts and closes idle connections for transports unused for > idleTTL.
func (p *ClientPool) Sweep() int {
	now := p.now()
	cutoff := now.Add(-p.idleTTL).UnixNano()
	p.lastSweep.Store(now.UnixNano())

	var evicted []*http.Transport
	p.mu.Lock()
	for k, e := range p.entries {
		if e.lastUsed.Load() < cutoff {
			evicted = append(evicted, e.transport)
			delete(p.entries, k)
		}
	}
	p.mu.Unlock()

	for _, tr := range evicted {
		tr.CloseIdleConnections()
	}
	return len(evicted)
}

// Close closes idle connections on all pooled transports and clears the pool.
func (p *ClientPool) Close() {
	p.mu.Lock()
	entries := p.entries
	p.entries = make(map[poolKey]*poolEntry)
	p.mu.Unlock()

	for _, e := range entries {
		e.transport.CloseIdleConnections()
	}
}

// Size returns the number of currently active (accountUID, proxyURL) transports.
func (p *ClientPool) Size() int {
	p.mu.RLock()
	n := len(p.entries)
	p.mu.RUnlock()
	return n
}

func (p *ClientPool) maybeLazySweep(nowNano int64) {
	interval := p.sweepEvery
	if interval <= 0 {
		interval = DefaultSweepInterval
	}
	last := p.lastSweep.Load()
	if last != 0 && nowNano-last < int64(interval) {
		return
	}
	if p.lastSweep.CompareAndSwap(last, nowNano) {
		go p.Sweep()
	}
}

func (p *ClientPool) getOrCreateTransport(accountUID, proxyURL string) (*http.Transport, error) {
	normProxy := strings.TrimSpace(proxyURL)
	key := poolKey{accountUID: accountUID, proxyURL: normProxy}
	nowNano := p.now().UnixNano()
	p.maybeLazySweep(nowNano)

	p.mu.RLock()
	entry := p.entries[key]
	if entry != nil {
		entry.lastUsed.Store(nowNano)
		tr := entry.transport
		p.mu.RUnlock()
		return tr, nil
	}
	p.mu.RUnlock()

	tr, err := p.buildTransport(normProxy)
	if err != nil {
		return nil, err
	}

	p.mu.Lock()
	if existing := p.entries[key]; existing != nil {
		existing.lastUsed.Store(nowNano)
		p.mu.Unlock()
		tr.CloseIdleConnections()
		return existing.transport, nil
	}
	entry = &poolEntry{transport: tr}
	entry.lastUsed.Store(nowNano)
	p.entries[key] = entry
	p.mu.Unlock()

	return tr, nil
}

func (p *ClientPool) buildTransport(proxyURL string) (*http.Transport, error) {
	baseDialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}

	var tlsCfg *tls.Config
	if p.tlsConfig != nil {
		tlsCfg = p.tlsConfig.Clone()
	}

	tr := &http.Transport{
		DialContext:           baseDialer.DialContext,
		MaxIdleConns:          4,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       DefaultIdleConnTimeout,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DisableCompression:    true,
		ForceAttemptHTTP2:     false,
		// Explicitly disable HTTP/2 ALPN so requests stay HTTP/1.1 keep-alive
		// and preserve exact wire header casing over HTTPS as well as HTTP.
		TLSNextProto:    make(map[string]func(authority string, c *tls.Conn) http.RoundTripper),
		TLSClientConfig: tlsCfg,
	}

	useUTLS := UTLSEnabled()
	profile := UTLSProfile()

	if proxyURL == "" {
		if useUTLS {
			tr.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				return dialUTLS(ctx, baseDialer.DialContext, network, addr, tlsCfg, profile)
			}
		}
		return tr, nil
	}

	socksDialer, isSOCKS, err := ParseSOCKS5URL(proxyURL)
	if err != nil {
		return nil, err
	}
	if isSOCKS {
		socksDialer.Dialer = baseDialer
		tr.DialContext = socksDialer.DialContext
		tr.Proxy = nil
		if useUTLS {
			tr.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				return dialUTLS(ctx, socksDialer.DialContext, network, addr, tlsCfg, profile)
			}
		}
		return tr, nil
	}

	parsedProxy, err := parseHTTPProxyURL(proxyURL)
	if err != nil {
		return nil, err
	}
	if useUTLS {
		// Route plain http:// through http.Transport Proxy, and route https://
		// via explicit HTTP CONNECT + uTLS so Go never bypasses DialTLSContext.
		tr.Proxy = func(req *http.Request) (*url.URL, error) {
			if req != nil && req.URL != nil && strings.EqualFold(req.URL.Scheme, "https") {
				return nil, nil
			}
			return parsedProxy, nil
		}
		tr.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialUTLS(ctx, func(c context.Context, _, target string) (net.Conn, error) {
				return dialHTTPConnect(c, baseDialer, parsedProxy, target)
			}, network, addr, tlsCfg, profile)
		}
		return tr, nil
	}
	tr.Proxy = http.ProxyURL(parsedProxy)
	return tr, nil
}

func parseHTTPProxyURL(raw string) (*url.URL, error) {
	s := strings.TrimSpace(raw)
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("invalid proxy URL: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q", u.Scheme)
	}
	if u.Hostname() == "" {
		return nil, fmt.Errorf("proxy URL missing host")
	}
	return u, nil
}

type cancelOnCloseBody struct {
	io.ReadCloser
	cancel context.CancelFunc
	once   sync.Once
}

func (b *cancelOnCloseBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(b.cancel)
	return err
}

// Do executes an HTTP/1.1 request through the isolated transport for
// (accountUID, proxyURL), preserving the exact header key casing specified in
// exactHeaders. When headerTimeout > 0, it bounds the wait for response headers
// without terminating streaming response body reads once headers arrive.
func (p *ClientPool) Do(
	ctx context.Context,
	accountUID string,
	proxyURL string,
	method string,
	rawURL string,
	body []byte,
	exactHeaders []HeaderPair,
	headerTimeout time.Duration,
) (*http.Response, error) {
	tr, err := p.getOrCreateTransport(accountUID, proxyURL)
	if err != nil {
		return nil, err
	}

	reqCtx := ctx
	var cancelReq context.CancelFunc
	var headerTimer *time.Timer
	var timedOut atomic.Bool

	if headerTimeout > 0 {
		reqCtx, cancelReq = context.WithCancel(ctx)
		headerTimer = time.AfterFunc(headerTimeout, func() {
			timedOut.Store(true)
			cancelReq()
		})
	}

	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(reqCtx, method, rawURL, bodyReader)
	if err != nil {
		if headerTimer != nil {
			headerTimer.Stop()
		}
		if cancelReq != nil {
			cancelReq()
		}
		return nil, err
	}

	if len(body) > 0 {
		req.ContentLength = int64(len(body))
		bodyCopy := body
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(bodyCopy)), nil
		}
	} else if method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch {
		req.ContentLength = 0
		req.Body = http.NoBody
	}

	applyExactHeaders(req, exactHeaders)

	resp, err := tr.RoundTrip(req)
	if headerTimer != nil {
		headerTimer.Stop()
	}
	if err != nil {
		if cancelReq != nil {
			cancelReq()
		}
		if timedOut.Load() && ctx.Err() == nil {
			return nil, fmt.Errorf("upstream response header timeout after %s: %w", headerTimeout, context.DeadlineExceeded)
		}
		return nil, err
	}

	if cancelReq != nil && resp.Body != nil {
		resp.Body = &cancelOnCloseBody{
			ReadCloser: resp.Body,
			cancel:     cancelReq,
		}
	} else if cancelReq != nil {
		cancelReq()
	}

	return resp, nil
}

func applyExactHeaders(req *http.Request, pairs []HeaderPair) {
	hasCanonicalUA := false
	hasAnyUA := false
	hasAcceptEnc := false
	hasConn := false

	for _, pair := range pairs {
		if pair.Key == "" {
			continue
		}
		if strings.EqualFold(pair.Key, "host") {
			req.Host = pair.Value
			continue
		}
		if strings.EqualFold(pair.Key, "content-length") {
			// req.ContentLength emits Content-Length without duplicates.
			continue
		}
		if strings.EqualFold(pair.Key, "user-agent") {
			hasAnyUA = true
			if pair.Key == "User-Agent" {
				hasCanonicalUA = true
			}
		}
		if strings.EqualFold(pair.Key, "accept-encoding") {
			hasAcceptEnc = true
		}
		if strings.EqualFold(pair.Key, "connection") {
			hasConn = true
		}
		req.Header[pair.Key] = append(req.Header[pair.Key], pair.Value)
	}

	if !hasAcceptEnc {
		req.Header["Accept-Encoding"] = []string{"identity"}
	}
	if !hasConn {
		req.Header["Connection"] = []string{"keep-alive"}
	}

	// Suppress net/http's automatic "User-Agent: Go-http-client/1.1" whenever
	// the caller supplied a non-canonical casing (e.g. "user-agent").
	if hasAnyUA && !hasCanonicalUA {
		req.Header["User-Agent"] = nil
	}
}

// EgressExitLabel returns a safe log label ("host:port" with credentials
// stripped, or "direct" when proxyURL is empty).
func EgressExitLabel(proxyURL string) string {
	s := strings.TrimSpace(proxyURL)
	if s == "" {
		return "direct"
	}
	if d, isSOCKS, err := ParseSOCKS5URL(s); isSOCKS && err == nil && d != nil {
		return d.ProxyAddr
	}
	candidate := s
	if !strings.Contains(candidate, "://") {
		candidate = "http://" + candidate
	}
	if u, err := url.Parse(candidate); err == nil {
		host := u.Hostname()
		if host != "" {
			if port := u.Port(); port != "" {
				return net.JoinHostPort(host, port)
			}
			return host
		}
	}
	if idx := strings.Index(candidate, "://"); idx >= 0 {
		rest := strings.TrimRight(strings.TrimSpace(candidate[idx+3:]), "/")
		if atIdx := strings.LastIndex(rest, "@"); atIdx >= 0 {
			rest = rest[atIdx+1:]
		}
		if rest != "" {
			return rest
		}
	}
	return "direct"
}
