package upstream

import (
	"bufio"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestUTLSDirectHTTPSAndHTTP11ALPN(t *testing.T) {
	t.Setenv("WB_UTLS", "1")
	t.Setenv("WB_UTLS_PROFILE", "chrome")

	var negotiatedProto string
	var gotHeader string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil {
			negotiatedProto = r.TLS.NegotiatedProtocol
		}
		gotHeader = r.Header.Get("X-IDE-Version")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("utls-ok"))
	}))
	defer srv.Close()

	pool := NewClientPool()
	pool.tlsConfig = &tls.Config{InsecureSkipVerify: true}
	defer pool.Close()

	resp, err := pool.Do(context.Background(), "acct-utls-1", "", http.MethodGet, srv.URL+"/ping", nil, []HeaderPair{
		{Key: "X-IDE-Version", Value: "5.8.3"},
	}, 10*time.Second)
	if err != nil {
		t.Fatalf("uTLS direct HTTPS failed: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "utls-ok" {
		t.Fatalf("unexpected response: %d %q", resp.StatusCode, string(body))
	}
	if resp.ProtoMajor != 1 || resp.ProtoMinor != 1 {
		t.Fatalf("expected HTTP/1.1 over uTLS, got %s", resp.Proto)
	}
	if negotiatedProto != "" && negotiatedProto != "http/1.1" {
		t.Fatalf("expected ALPN http/1.1, got %q", negotiatedProto)
	}
	if gotHeader != "5.8.3" {
		t.Fatalf("expected X-IDE-Version 5.8.3, got %q", gotHeader)
	}
}

func TestUTLSOverHTTPConnectProxy(t *testing.T) {
	t.Setenv("WB_UTLS", "1")
	t.Setenv("WB_UTLS_PROFILE", "chrome")

	upstreamSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("via-connect-utls"))
	}))
	defer upstreamSrv.Close()

	// Minimal local HTTP CONNECT tunnel proxy
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var sawConnectAuth string
	go func() {
		for {
			clientConn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				br := bufio.NewReader(c)
				req, err := http.ReadRequest(br)
				if err != nil || req.Method != http.MethodConnect {
					return
				}
				sawConnectAuth = req.Header.Get("Proxy-Authorization")
				targetConn, err := net.DialTimeout("tcp", req.Host, 5*time.Second)
				if err != nil {
					_, _ = c.Write([]byte("HTTP/1.1 502 Bad Gateway\r\n\r\n"))
					return
				}
				defer targetConn.Close()
				_, _ = c.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
				go func() { _, _ = io.Copy(targetConn, br) }()
				_, _ = io.Copy(c, targetConn)
			}(clientConn)
		}
	}()

	pool := NewClientPool()
	pool.tlsConfig = &tls.Config{InsecureSkipVerify: true}
	defer pool.Close()

	proxyURL := "http://u1:p1@" + ln.Addr().String()
	resp, err := pool.Do(context.Background(), "acct-utls-proxy", proxyURL, http.MethodGet, upstreamSrv.URL+"/test", nil, nil, 10*time.Second)
	if err != nil {
		t.Fatalf("uTLS over HTTP CONNECT failed: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "via-connect-utls" {
		t.Fatalf("unexpected body: %q", string(body))
	}
	if !strings.HasPrefix(sawConnectAuth, "Basic ") {
		t.Fatalf("expected Basic Proxy-Authorization, got %q", sawConnectAuth)
	}
}
