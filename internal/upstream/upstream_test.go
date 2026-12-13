package upstream

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestRawWireHeaderCasing verifies that exact header casing is preserved on
// the raw HTTP/1.1 TCP wire (including non-canonical mixed case, lowercase
// x-stainless-*, underscore monitor_httpSendTime, and lowercase user-agent).
func TestRawWireHeaderCasing(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	rawReqCh := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))

		reader := bufio.NewReader(conn)
		var raw bytes.Buffer
		var contentLen int
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				break
			}
			raw.WriteString(line)
			if strings.HasPrefix(strings.ToLower(line), "content-length:") {
				_, _ = fmt.Sscanf(strings.TrimSpace(line[len("content-length:"):]), "%d", &contentLen)
			}
			if line == "\r\n" {
				break
			}
		}
		if contentLen > 0 {
			body := make([]byte, contentLen)
			_, _ = io.ReadFull(reader, body)
			raw.Write(body)
		}
		rawReqCh <- raw.String()

		_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 11\r\n\r\n{\"ok\":true}"))
	}()

	pool := NewClientPool()
	defer pool.Close()

	body := []byte(`{"model":"gpt-5"}`)
	headers := []HeaderPair{
		{Key: "X-IDE-Version", Value: "5.8.4"},
		{Key: "X-User-Id", Value: "user-123"},
		{Key: "x-stainless-lang", Value: "js"},
		{Key: "monitor_httpSendTime", Value: "1700000000123"},
		{Key: "user-agent", Value: "CLI/2.168.2 CodeBuddy/2.168.2"},
		{Key: "Content-Type", Value: "application/json"},
		{Key: "Accept-Encoding", Value: "identity"},
	}

	resp, err := pool.Do(
		context.Background(),
		"acct-1",
		"",
		http.MethodPost,
		"http://"+ln.Addr().String()+"/v2/chat/completions",
		body,
		headers,
		5*time.Second,
	)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	if string(respBody) != `{"ok":true}` {
		t.Fatalf("resp body = %q", string(respBody))
	}

	rawWire := <-rawReqCh
	headerBlock := strings.SplitN(rawWire, "\r\n\r\n", 2)[0]
	for _, want := range []string{
		"POST /v2/chat/completions HTTP/1.1",
		"X-IDE-Version: 5.8.4",
		"X-User-Id: user-123",
		"x-stainless-lang: js",
		"monitor_httpSendTime: 1700000000123",
		"user-agent: CLI/2.168.2 CodeBuddy/2.168.2",
		fmt.Sprintf("Content-Length: %d", len(body)),
	} {
		if !strings.Contains(headerBlock, want) {
			t.Errorf("wire headers missing exact line %q;\nfull wire:\n%s", want, rawWire)
		}
	}
	if strings.Contains(headerBlock, "Go-http-client") {
		t.Errorf("unexpected default Go-http-client User-Agent on wire:\n%s", rawWire)
	}
	if !strings.HasSuffix(rawWire, string(body)) {
		t.Errorf("wire body mismatch:\n%s", rawWire)
	}
}

// TestPerAccountConnectionIsolation proves that two requests for the SAME
// accountUID reuse a keep-alive TCP connection, while a DIFFERENT accountUID
// NEVER shares that TCP connection.
func TestPerAccountConnectionIsolation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(r.RemoteAddr))
	}))
	defer srv.Close()

	pool := NewClientPool()
	defer pool.Close()

	doOnce := func(uid string) string {
		t.Helper()
		resp, err := pool.Do(context.Background(), uid, "", http.MethodGet, srv.URL, nil, []HeaderPair{
			{Key: "X-User-Id", Value: uid},
		}, 5*time.Second)
		if err != nil {
			t.Fatalf("Do(%s): %v", uid, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}

	addrA1 := doOnce("acct-A")
	addrA2 := doOnce("acct-A")
	addrB1 := doOnce("acct-B")

	if addrA1 != addrA2 {
		t.Errorf("same account did not reuse keep-alive connection: %s vs %s", addrA1, addrA2)
	}
	if addrA1 == addrB1 {
		t.Errorf("different accounts shared TCP connection: %s", addrA1)
	}
	if pool.Size() != 2 {
		t.Errorf("pool.Size() = %d, want 2", pool.Size())
	}
}

// mockSOCKS5Server is a minimal RFC 1928 / RFC 1929 test server that records
// handshake details and redirects connections to targetAddr.
type mockSOCKS5Server struct {
	ln         net.Listener
	requireAuth bool
	wantUser   string
	wantPass   string
	targetAddr string
	stall      bool

	mu             sync.Mutex
	lastATYP       byte
	lastTargetHost string
	lastTargetPort uint16
	authUsed       bool
}

func startMockSOCKS5(t *testing.T, targetAddr string, requireAuth bool, user, pass string, stall bool) *mockSOCKS5Server {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("socks5 listen: %v", err)
	}
	s := &mockSOCKS5Server{
		ln:          ln,
		requireAuth: requireAuth,
		wantUser:    user,
		wantPass:    pass,
		targetAddr:  targetAddr,
		stall:       stall,
	}
	go s.serve()
	t.Cleanup(func() { _ = ln.Close() })
	return s
}

func (s *mockSOCKS5Server) serve() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handle(c)
	}
}

func (s *mockSOCKS5Server) handle(c net.Conn) {
	defer c.Close()
	if s.stall {
		time.Sleep(5 * time.Second)
		return
	}

	var hdr [2]byte
	if _, err := io.ReadFull(c, hdr[:]); err != nil || hdr[0] != 0x05 {
		return
	}
	methods := make([]byte, hdr[1])
	if _, err := io.ReadFull(c, methods); err != nil {
		return
	}

	if s.requireAuth {
		offeredUserPass := false
		for _, m := range methods {
			if m == 0x02 {
				offeredUserPass = true
				break
			}
		}
		if !offeredUserPass {
			_, _ = c.Write([]byte{0x05, 0xFF})
			return
		}
		_, _ = c.Write([]byte{0x05, 0x02})

		// RFC 1929 subnegotiation
		var authHdr [2]byte
		if _, err := io.ReadFull(c, authHdr[:]); err != nil || authHdr[0] != 0x01 {
			return
		}
		uBytes := make([]byte, authHdr[1])
		if _, err := io.ReadFull(c, uBytes); err != nil {
			return
		}
		var pLen [1]byte
		if _, err := io.ReadFull(c, pLen[:]); err != nil {
			return
		}
		pBytes := make([]byte, pLen[0])
		if _, err := io.ReadFull(c, pBytes); err != nil {
			return
		}
		if string(uBytes) != s.wantUser || string(pBytes) != s.wantPass {
			_, _ = c.Write([]byte{0x01, 0x01})
			return
		}
		s.mu.Lock()
		s.authUsed = true
		s.mu.Unlock()
		_, _ = c.Write([]byte{0x01, 0x00})
	} else {
		_, _ = c.Write([]byte{0x05, 0x00})
	}

	// CONNECT request
	var reqHdr [4]byte
	if _, err := io.ReadFull(c, reqHdr[:]); err != nil || reqHdr[0] != 0x05 || reqHdr[1] != 0x01 {
		return
	}
	var host string
	switch reqHdr[3] {
	case 0x01:
		var ip [4]byte
		if _, err := io.ReadFull(c, ip[:]); err != nil {
			return
		}
		host = net.IP(ip[:]).String()
	case 0x03:
		var l [1]byte
		if _, err := io.ReadFull(c, l[:]); err != nil {
			return
		}
		dom := make([]byte, l[0])
		if _, err := io.ReadFull(c, dom); err != nil {
			return
		}
		host = string(dom)
	case 0x04:
		var ip [16]byte
		if _, err := io.ReadFull(c, ip[:]); err != nil {
			return
		}
		host = net.IP(ip[:]).String()
	default:
		_, _ = c.Write([]byte{0x05, 0x08, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	var portBuf [2]byte
	if _, err := io.ReadFull(c, portBuf[:]); err != nil {
		return
	}
	port := binary.BigEndian.Uint16(portBuf[:])

	s.mu.Lock()
	s.lastATYP = reqHdr[3]
	s.lastTargetHost = host
	s.lastTargetPort = port
	s.mu.Unlock()

	dst, err := net.DialTimeout("tcp", s.targetAddr, 3*time.Second)
	if err != nil {
		_, _ = c.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	defer dst.Close()

	_, _ = c.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _, _ = io.Copy(dst, c) }()
	go func() { defer wg.Done(); _, _ = io.Copy(c, dst) }()
	wg.Wait()
}

func TestSOCKS5NoAuthAuthAndRemoteDNS(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("proxied:" + r.Host + ":" + r.Header.Get("X-Test")))
	}))
	defer backend.Close()
	backendAddr := strings.TrimPrefix(backend.URL, "http://")

	pool := NewClientPool()
	defer pool.Close()

	// 1. No-auth SOCKS5
	noAuthSrv := startMockSOCKS5(t, backendAddr, false, "", "", false)
	resp, err := pool.Do(
		context.Background(),
		"acct-noauth",
		"socks5://"+noAuthSrv.ln.Addr().String(),
		http.MethodGet,
		backend.URL+"/ping",
		nil,
		[]HeaderPair{{Key: "X-Test", Value: "noauth"}},
		5*time.Second,
	)
	if err != nil {
		t.Fatalf("socks5 no-auth failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), ":noauth") {
		t.Fatalf("unexpected no-auth body: %q", string(body))
	}

	// 2. Username/password auth + remote DNS (socks5h://) with unresolvable hostname
	authSrv := startMockSOCKS5(t, backendAddr, true, "alice", "s3cr3t", false)
	resp, err = pool.Do(
		context.Background(),
		"acct-auth",
		"socks5h://alice:s3cr3t@"+authSrv.ln.Addr().String(),
		http.MethodGet,
		"http://upstream.internal.test:8443/v2/chat",
		nil,
		[]HeaderPair{{Key: "X-Test", Value: "remote-dns"}},
		5*time.Second,
	)
	if err != nil {
		t.Fatalf("socks5h auth failed: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "proxied:upstream.internal.test:8443:remote-dns" {
		t.Fatalf("unexpected socks5h body: %q", string(body))
	}

	authSrv.mu.Lock()
	gotATYP := authSrv.lastATYP
	gotHost := authSrv.lastTargetHost
	gotPort := authSrv.lastTargetPort
	gotAuth := authSrv.authUsed
	authSrv.mu.Unlock()

	if !gotAuth {
		t.Error("expected RFC 1929 username/password auth to be used")
	}
	if gotATYP != socks5AtypDomain {
		t.Errorf("expected ATYP=0x03 (domain), got 0x%02x", gotATYP)
	}
	if gotHost != "upstream.internal.test" || gotPort != 8443 {
		t.Errorf("SOCKS5 target = %s:%d, want upstream.internal.test:8443", gotHost, gotPort)
	}

	// 3. Wrong password must fail
	_, err = pool.Do(
		context.Background(),
		"acct-badpass",
		"socks5://alice:wrongpass@"+authSrv.ln.Addr().String(),
		http.MethodGet,
		backend.URL,
		nil,
		nil,
		5*time.Second,
	)
	if err == nil || !strings.Contains(err.Error(), "authentication failed") {
		t.Fatalf("expected auth failure error, got %v", err)
	}

	// 4. Context deadline aborts stalled SOCKS5 handshake
	stalledSrv := startMockSOCKS5(t, backendAddr, false, "", "", true)
	dialer, ok, err := ParseSOCKS5URL("socks5://" + stalledSrv.ln.Addr().String())
	if err != nil || !ok {
		t.Fatalf("ParseSOCKS5URL: ok=%v err=%v", ok, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = dialer.DialContext(ctx, "tcp", "example.com:443")
	if err == nil {
		t.Fatal("expected timeout error on stalled SOCKS5 handshake")
	}
	if time.Since(start) > 1*time.Second {
		t.Fatalf("stalled SOCKS5 handshake did not respect ctx deadline: took %v", time.Since(start))
	}
	// 5. socks:// alias and special characters (#, :, @) in password
	specialSrv := startMockSOCKS5(t, backendAddr, true, "alice", "p@ss#1:2", false)
	resp, err = pool.Do(
		context.Background(),
		"acct-special-socks",
		"socks://alice:p@ss#1:2@"+specialSrv.ln.Addr().String()+"/",
		http.MethodGet,
		backend.URL+"/ping",
		nil,
		[]HeaderPair{{Key: "X-Test", Value: "special"}},
		5*time.Second,
	)
	if err != nil {
		t.Fatalf("socks:// special password failed: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), ":special") {
		t.Fatalf("unexpected special socks body: %q", string(body))
	}
}

func TestHeaderTimeoutDoesNotKillStreamingBody(t *testing.T) {
	slowHeaderSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(250 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer slowHeaderSrv.Close()

	streamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, _ := w.(http.Flusher)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("chunk1-"))
		if flusher != nil {
			flusher.Flush()
		}
		time.Sleep(150 * time.Millisecond)
		_, _ = w.Write([]byte("chunk2"))
	}))
	defer streamSrv.Close()

	pool := NewClientPool()
	defer pool.Close()

	// Slow headers exceed 60ms headerTimeout -> error
	_, err := pool.Do(context.Background(), "u1", "", http.MethodGet, slowHeaderSrv.URL, nil, nil, 60*time.Millisecond)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded for slow headers, got %v", err)
	}

	// Fast headers + 150ms body with 60ms headerTimeout -> succeeds!
	resp, err := pool.Do(context.Background(), "u1", "", http.MethodGet, streamSrv.URL, nil, nil, 60*time.Millisecond)
	if err != nil {
		t.Fatalf("streaming request failed: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read streaming body: %v", err)
	}
	if string(body) != "chunk1-chunk2" {
		t.Fatalf("stream body = %q, want chunk1-chunk2", string(body))
	}
}

func TestSweepEvictsIdleTransports(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	now := time.Unix(1_700_000_000, 0)
	pool := NewClientPool()
	pool.nowFunc = func() time.Time { return now }
	defer pool.Close()

	resp, err := pool.Do(context.Background(), "u-idle", "", http.MethodGet, srv.URL, nil, nil, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if pool.Size() != 1 {
		t.Fatalf("Size = %d, want 1", pool.Size())
	}
	now = now.Add(11 * time.Minute)
	if evicted := pool.Sweep(); evicted != 1 {
		t.Fatalf("Sweep evicted = %d, want 1", evicted)
	}
	if pool.Size() != 0 {
		t.Fatalf("Size after sweep = %d, want 0", pool.Size())
	}
}

func TestEgressExitLabel(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", "direct"},
		{"   ", "direct"},
		{"http://user:pass@1.2.3.4:8080", "1.2.3.4:8080"},
		{"socks5h://alice:secret@proxy.example.com:1080", "proxy.example.com:1080"},
		{"socks5://[::1]:1080", "[::1]:1080"},
		{"10.0.0.1:3128", "10.0.0.1:3128"},
		{"https://user:pw@edge.example.com", "edge.example.com"},
	}
	for _, tc := range cases {
		if got := EgressExitLabel(tc.in); got != tc.want {
			t.Errorf("EgressExitLabel(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestEgressTrackerParity(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	tr := NewEgressTracker()
	tr.nowFunc = func() time.Time { return now }
	tr.jitterFunc = func(d time.Duration) time.Duration { return d }

	want := []time.Duration{
		1 * time.Second,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		15 * time.Second,
		15 * time.Second,
	}
	for i, w := range want {
		got := tr.NoteTransient("direct")
		if got != w {
			t.Fatalf("streak %d: got %v, want %v", i+1, got, w)
		}
		if tr.Streak("direct") != i+1 {
			t.Fatalf("Streak = %d, want %d", tr.Streak("direct"), i+1)
		}
	}

	// Streak resets after 60s inactivity
	now = now.Add(61 * time.Second)
	if tr.Streak("direct") != 0 {
		t.Fatalf("expected streak 0 after 61s, got %d", tr.Streak("direct"))
	}
	if got := tr.NoteTransient("direct"); got != 1*time.Second {
		t.Fatalf("expected reset to 1s, got %v", got)
	}

	// NoteSuccess clears immediately
	tr.NoteSuccess("direct")
	if tr.Streak("direct") != 0 {
		t.Fatalf("expected streak 0 after NoteSuccess, got %d", tr.Streak("direct"))
	}

	// Default jitter stays within [0.75x, 1.25x]
	trReal := NewEgressTracker()
	for i := 0; i < 50; i++ {
		trReal.Reset()
		d := trReal.NoteTransient("exit-a")
		if d < 750*time.Millisecond || d > 1250*time.Millisecond {
			t.Fatalf("jittered 1s backoff out of [0.75s, 1.25s]: %v", d)
		}
	}

	// Expired egress keys are pruned once map grows >= 64
	now = time.Unix(1_700_000_000, 0)
	trPrune := NewEgressTracker()
	trPrune.nowFunc = func() time.Time { return now }
	for i := 0; i < 70; i++ {
		trPrune.NoteTransient(fmt.Sprintf("proxy-%d:1080", i))
	}
	now = now.Add(EgressStreakReset + time.Second)
	trPrune.NoteTransient("active-proxy:1080")
	trPrune.mu.Lock()
	remaining := len(trPrune.state)
	trPrune.mu.Unlock()
	if remaining != 1 {
		t.Fatalf("expected 1 active egress state after pruning expired entries, got %d", remaining)
	}
}
