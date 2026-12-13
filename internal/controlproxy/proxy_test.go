package controlproxy

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNewValidation(t *testing.T) {
	invalid := []string{
		"",
		"   ",
		"127.0.0.1:17863",
		"ftp://127.0.0.1:17863",
		"http://",
		"://bad",
	}
	for _, raw := range invalid {
		if _, err := New(raw); err == nil {
			t.Errorf("New(%q): expected error, got nil", raw)
		}
	}
}

func TestNewTransportConfiguration(t *testing.T) {
	p, err := New("http://127.0.0.1:17863")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if p.FlushInterval != -1 {
		t.Fatalf("FlushInterval = %v, want -1", p.FlushInterval)
	}
	tr, ok := p.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", p.Transport)
	}
	if tr.MaxIdleConns != 64 {
		t.Errorf("MaxIdleConns = %d, want 64", tr.MaxIdleConns)
	}
	if tr.MaxIdleConnsPerHost != 64 {
		t.Errorf("MaxIdleConnsPerHost = %d, want 64", tr.MaxIdleConnsPerHost)
	}
	if tr.IdleConnTimeout != 90*time.Second {
		t.Errorf("IdleConnTimeout = %v, want 90s", tr.IdleConnTimeout)
	}
	if !tr.DisableCompression {
		t.Errorf("DisableCompression = false, want true")
	}
}

func TestProxyPreservesHeadersCookiesAndGzipETag(t *testing.T) {
	var gzipPayload bytes.Buffer
	gz := gzip.NewWriter(&gzipPayload)
	_, _ = gz.Write([]byte("<html><body>Dashboard</body></html>"))
	_ = gz.Close()
	rawGzip := gzipPayload.Bytes()

	type capturedReq struct {
		Host       string
		Path       string
		RawQuery   string
		Cookie     string
		Auth       string
		Custom     string
		XFF        string
		XRealIP    string
		XProto     string
	}
	gotCh := make(chan capturedReq, 1)

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCh <- capturedReq{
			Host:     r.Host,
			Path:     r.URL.Path,
			RawQuery: r.URL.RawQuery,
			Cookie:   r.Header.Get("Cookie"),
			Auth:     r.Header.Get("Authorization"),
			Custom:   r.Header.Get("X-Client-Header"),
			XFF:      r.Header.Get("X-Forwarded-For"),
			XRealIP:  r.Header.Get("X-Real-IP"),
			XProto:   r.Header.Get("X-Forwarded-Proto"),
		}
		w.Header().Add("Set-Cookie", "wb_session=xyz; Path=/; HttpOnly")
		w.Header().Set("ETag", `"dash-v1"`)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(rawGzip)
	}))
	defer backend.Close()

	proxy, err := New(backend.URL)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "http://panel.example.com:8080/dashboard?tab=accounts", nil)
	req.RemoteAddr = "203.0.113.10:54321"
	req.Header.Set("Cookie", "wb_session=abc; theme=dark")
	req.Header.Set("Authorization", "Bearer secret-admin-token")
	req.Header.Set("X-Client-Header", "keep-me")
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("X-Forwarded-For", "198.51.100.7")
	req.Header.Set("X-Forwarded-Proto", "https")

	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)

	resp := rec.Result()
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("ETag"); got != `"dash-v1"` {
		t.Errorf("ETag = %q, want %q", got, `"dash-v1"`)
	}
	if got := resp.Header.Get("Content-Encoding"); got != "gzip" {
		t.Errorf("Content-Encoding = %q, want gzip", got)
	}
	if got := resp.Header.Get("Set-Cookie"); !strings.Contains(got, "wb_session=xyz") {
		t.Errorf("Set-Cookie = %q, want wb_session=xyz", got)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if !bytes.Equal(body, rawGzip) {
		t.Fatalf("expected raw gzip bytes untouched (len=%d), got len=%d", len(rawGzip), len(body))
	}

	got := <-gotCh
	if got.Host != "panel.example.com:8080" {
		t.Errorf("Host = %q, want panel.example.com:8080", got.Host)
	}
	if got.Path != "/dashboard" || got.RawQuery != "tab=accounts" {
		t.Errorf("path/query = %q?%q, want /dashboard?tab=accounts", got.Path, got.RawQuery)
	}
	if got.Cookie != "wb_session=abc; theme=dark" {
		t.Errorf("Cookie = %q, want preserved", got.Cookie)
	}
	if got.Auth != "Bearer secret-admin-token" {
		t.Errorf("Authorization = %q, want preserved", got.Auth)
	}
	if got.Custom != "keep-me" {
		t.Errorf("X-Client-Header = %q, want keep-me", got.Custom)
	}
	if got.XFF != "198.51.100.7, 203.0.113.10" {
		t.Errorf("X-Forwarded-For = %q, want %q", got.XFF, "198.51.100.7, 203.0.113.10")
	}
	if got.XRealIP != "203.0.113.10" {
		t.Errorf("X-Real-IP = %q, want 203.0.113.10", got.XRealIP)
	}
	if got.XProto != "https" {
		t.Errorf("X-Forwarded-Proto = %q, want https", got.XProto)
	}
}

func TestProxyDefaultForwardedHeaders(t *testing.T) {
	gotXFF := make(chan string, 1)
	gotRealIP := make(chan string, 1)
	gotProto := make(chan string, 1)

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotXFF <- r.Header.Get("X-Forwarded-For")
		gotRealIP <- r.Header.Get("X-Real-IP")
		gotProto <- r.Header.Get("X-Forwarded-Proto")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer backend.Close()

	proxy, err := New(backend.URL)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "http://localhost:17862/health", nil)
	req.RemoteAddr = "10.0.0.42:9999"
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)

	if xff := <-gotXFF; xff != "10.0.0.42" {
		t.Errorf("X-Forwarded-For = %q, want 10.0.0.42", xff)
	}
	if ip := <-gotRealIP; ip != "10.0.0.42" {
		t.Errorf("X-Real-IP = %q, want 10.0.0.42", ip)
	}
	if proto := <-gotProto; proto != "http" {
		t.Errorf("X-Forwarded-Proto = %q, want http", proto)
	}
}

func TestProxySSEStreamingZeroBuffering(t *testing.T) {
	// event1Received is closed by the HTTP client only AFTER it has read event 1
	// from the live SSE stream; backend blocks before sending event 2 until then.
	// If the reverse proxy buffered SSE output, this handshake would time out.
	event1Received := make(chan struct{})

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/logs" {
			http.NotFound(w, r)
			return
		}
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "no flusher", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)

		_, _ = io.WriteString(w, "data: log-line-1\n\n")
		flusher.Flush()

		select {
		case <-event1Received:
		case <-time.After(3 * time.Second):
			return
		}

		_, _ = io.WriteString(w, "data: log-line-2\n\n")
		flusher.Flush()
	}))
	defer backend.Close()

	proxy, err := New(backend.URL)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	frontend := httptest.NewServer(proxy)
	defer frontend.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(frontend.URL + "/logs")
	if err != nil {
		t.Fatalf("GET /logs: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}

	reader := bufio.NewReader(resp.Body)

	line1, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read event 1: %v", err)
	}
	if strings.TrimSpace(line1) != "data: log-line-1" {
		t.Fatalf("event 1 = %q, want %q", strings.TrimSpace(line1), "data: log-line-1")
	}
	// Consume blank SSE separator line.
	if _, err := reader.ReadString('\n'); err != nil {
		t.Fatalf("read event 1 separator: %v", err)
	}

	// Signal backend that event 1 arrived in real time before stream closed.
	close(event1Received)

	line2, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read event 2: %v", err)
	}
	if strings.TrimSpace(line2) != "data: log-line-2" {
		t.Fatalf("event 2 = %q, want %q", strings.TrimSpace(line2), "data: log-line-2")
	}
}

func TestProxyUnreachableReturnsJSON502(t *testing.T) {
	// Bind an ephemeral TCP port and immediately close it so connections are refused.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	proxy, err := New("http://" + addr)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "http://localhost:17862/api/accounts", nil)
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)

	resp := rec.Result()
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}

	var payload map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode 502 JSON: %v", err)
	}
	errObj, ok := payload["error"].(map[string]any)
	if !ok {
		t.Fatalf("expected error object in payload, got %#v", payload)
	}
	if errObj["code"] != float64(http.StatusBadGateway) {
		t.Errorf("error.code = %#v, want 502", errObj["code"])
	}
	if msg, _ := errObj["message"].(string); !strings.Contains(msg, "control plane unreachable") {
		t.Errorf("error.message = %q, want control plane unreachable", msg)
	}
}
