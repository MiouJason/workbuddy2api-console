package proxyintel

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api-go/internal/account"
	"workbuddy2api-go/internal/upstream"
)

// startMockHTTPProxy starts a local HTTP forward proxy that forwards plain HTTP
// requests to their target URL and returns the proxy URL.
func startMockHTTPProxy(t *testing.T, onReq func(*http.Request)) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if onReq != nil {
			onReq(r)
		}
		targetURL := r.RequestURI
		if !strings.HasPrefix(targetURL, "http://") && !strings.HasPrefix(targetURL, "https://") {
			targetURL = "http://" + r.Host + r.RequestURI
		}
		req, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// startMockSOCKS5Proxy starts a minimal RFC 1928 / RFC 1929 SOCKS5 proxy server
// supporting no-auth and optional username/password auth.
func startMockSOCKS5Proxy(t *testing.T, wantUser, wantPass string) (addr string, hits *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var count atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go handleSOCKS5Conn(conn, wantUser, wantPass, &count)
		}
	}()
	return ln.Addr().String(), &count
}

func handleSOCKS5Conn(c net.Conn, wantUser, wantPass string, hits *atomic.Int32) {
	defer func() { _ = c.Close() }()
	var hdr [2]byte
	if _, err := io.ReadFull(c, hdr[:]); err != nil || hdr[0] != 0x05 {
		return
	}
	methods := make([]byte, hdr[1])
	if _, err := io.ReadFull(c, methods); err != nil {
		return
	}
	requireAuth := wantUser != "" || wantPass != ""
	if requireAuth {
		_, _ = c.Write([]byte{0x05, 0x02})
		var verLen [2]byte
		if _, err := io.ReadFull(c, verLen[:]); err != nil || verLen[0] != 0x01 {
			return
		}
		uBuf := make([]byte, verLen[1])
		if _, err := io.ReadFull(c, uBuf); err != nil {
			return
		}
		var pLen [1]byte
		if _, err := io.ReadFull(c, pLen[:]); err != nil {
			return
		}
		pBuf := make([]byte, pLen[0])
		if _, err := io.ReadFull(c, pBuf); err != nil {
			return
		}
		if string(uBuf) != wantUser || string(pBuf) != wantPass {
			_, _ = c.Write([]byte{0x01, 0x01})
			return
		}
		_, _ = c.Write([]byte{0x01, 0x00})
	} else {
		_, _ = c.Write([]byte{0x05, 0x00})
	}

	var reqHdr [4]byte
	if _, err := io.ReadFull(c, reqHdr[:]); err != nil || reqHdr[0] != 0x05 || reqHdr[1] != 0x01 {
		return
	}
	var targetHost string
	switch reqHdr[3] {
	case 0x01:
		var ip [4]byte
		if _, err := io.ReadFull(c, ip[:]); err != nil {
			return
		}
		targetHost = net.IP(ip[:]).String()
	case 0x03:
		var dLen [1]byte
		if _, err := io.ReadFull(c, dLen[:]); err != nil {
			return
		}
		dBuf := make([]byte, dLen[0])
		if _, err := io.ReadFull(c, dBuf); err != nil {
			return
		}
		targetHost = string(dBuf)
	case 0x04:
		var ip [16]byte
		if _, err := io.ReadFull(c, ip[:]); err != nil {
			return
		}
		targetHost = net.IP(ip[:]).String()
	default:
		return
	}
	var portBuf [2]byte
	if _, err := io.ReadFull(c, portBuf[:]); err != nil {
		return
	}
	port := binary.BigEndian.Uint16(portBuf[:])
	target := net.JoinHostPort(targetHost, strconv.Itoa(int(port)))

	remote, err := net.DialTimeout("tcp", target, 3*time.Second)
	if err != nil {
		_, _ = c.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	defer func() { _ = remote.Close() }()
	hits.Add(1)
	_, _ = c.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})

	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(remote, c)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(c, remote)
		done <- struct{}{}
	}()
	<-done
}

func TestProbeExitHTTPAndFallback(t *testing.T) {
	primaryFail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
	}))
	defer primaryFail.Close()

	fallbackOK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("203.0.113.42\n"))
	}))
	defer fallbackOK.Close()

	var proxyHits atomic.Int32
	proxyURL := startMockHTTPProxy(t, func(*http.Request) {
		proxyHits.Add(1)
	})

	prober := NewProber(ProberOptions{
		Clients:       upstream.NewClientPool(),
		ExitEndpoints: []string{primaryFail.URL + "/?format=json", fallbackOK.URL + "/ip"},
	})

	ip, latencyMS, err := prober.ProbeExit(context.Background(), proxyURL, 5*time.Second)
	if err != nil {
		t.Fatalf("ProbeExit failed: %v", err)
	}
	if ip != "203.0.113.42" {
		t.Fatalf("exit IP = %q, want 203.0.113.42", ip)
	}
	if latencyMS < 0 {
		t.Fatalf("unexpected negative latency: %d", latencyMS)
	}
	if proxyHits.Load() < 2 {
		t.Fatalf("expected both primary and fallback requests through proxy, got %d hits", proxyHits.Load())
	}
}

func TestProbeExitSOCKS5AndSOCKS5h(t *testing.T) {
	ipifySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ip":"198.51.100.77"}`))
	}))
	defer ipifySrv.Close()

	socksAddr, hits := startMockSOCKS5Proxy(t, "alice", "secret")

	prober := NewProber(ProberOptions{
		Clients:       upstream.NewClientPool(),
		ExitEndpoints: []string{ipifySrv.URL + "/?format=json"},
	})

	for _, scheme := range []string{"socks5", "socks5h"} {
		proxyURL := fmt.Sprintf("%s://alice:secret@%s", scheme, socksAddr)
		ip, _, err := prober.ProbeExit(context.Background(), proxyURL, 5*time.Second)
		if err != nil {
			t.Fatalf("%s ProbeExit failed: %v", scheme, err)
		}
		if ip != "198.51.100.77" {
			t.Fatalf("%s exit IP = %q, want 198.51.100.77", scheme, ip)
		}
	}
	if hits.Load() < 2 {
		t.Fatalf("expected SOCKS5 tunnel hits >= 2, got %d", hits.Load())
	}
}

func TestProbeIntelGeoSuccessAndGracefulFallback(t *testing.T) {
	ipifySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ip":"8.8.8.8"}`))
	}))
	defer ipifySrv.Close()

	proxyURL := startMockHTTPProxy(t, nil)

	// 1) Geo lookup succeeds (residential vs datacenter classification)
	geoOK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":      "success",
			"country":     "美国",
			"countryCode": "us",
			"isp":         "Comcast Cable",
			"as":          "AS7922 Comcast",
			"hosting":     false,
		})
	}))
	defer geoOK.Close()

	proberOK := NewProber(ProberOptions{
		Clients:        upstream.NewClientPool(),
		ExitEndpoints:  []string{ipifySrv.URL},
		GeoEndpointFmt: geoOK.URL + "/json/%s",
	})
	res := proberOK.ProbeIntel(context.Background(), proxyURL, 5*time.Second)
	if !res.OK || !res.IntelOK {
		t.Fatalf("expected OK=true IntelOK=true, got %+v", res)
	}
	if res.IP != "8.8.8.8" || res.ExitIP != "8.8.8.8" {
		t.Fatalf("unexpected ip fields: %+v", res)
	}
	if res.Country != "美国" || res.CountryCode != "US" || res.IPType != IPTypeResidential {
		t.Fatalf("unexpected geo fields: %+v", res)
	}
	if res.ISP != "Comcast Cable" || res.ASN != "AS7922 Comcast" {
		t.Fatalf("unexpected isp/asn: %+v", res)
	}

	// 2) Geo lookup fails (HTTP 429) -> proxy OK remains true, IntelOK is false
	geoFail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "rate limited", http.StatusTooManyRequests)
	}))
	defer geoFail.Close()

	proberDegraded := NewProber(ProberOptions{
		Clients:        upstream.NewClientPool(),
		ExitEndpoints:  []string{ipifySrv.URL},
		GeoEndpointFmt: geoFail.URL + "/json/%s",
	})
	res2 := proberDegraded.ProbeIntel(context.Background(), proxyURL, 5*time.Second)
	if !res2.OK {
		t.Fatalf("proxy connectivity OK should remain true when geo lookup fails: %+v", res2)
	}
	if res2.IntelOK {
		t.Fatalf("expected IntelOK=false when geo lookup fails: %+v", res2)
	}
	if res2.IP != "8.8.8.8" || res2.Country != "" {
		t.Fatalf("unexpected degraded result: %+v", res2)
	}
}

func TestDiscoverSlotsConcurrent(t *testing.T) {
	ipifySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ip":"1.2.3.4"}`))
	}))
	defer ipifySrv.Close()

	geoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":      "success",
			"country":     "日本",
			"countryCode": "JP",
			"isp":         "NTT",
			"as":          "AS4713 NTT",
			"hosting":     true,
		})
	}))
	defer geoSrv.Close()

	// Start one real mock HTTP proxy and scan a small range around its port.
	proxyURL := startMockHTTPProxy(t, nil)
	hostPort := strings.TrimPrefix(proxyURL, "http://")
	host, portStr, err := net.SplitHostPort(hostPort)
	if err != nil {
		t.Fatal(err)
	}
	openPort, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}

	prober := NewProber(ProberOptions{
		Clients:         upstream.NewClientPool(),
		ExitEndpoints:   []string{ipifySrv.URL},
		GeoEndpointFmt:  geoSrv.URL + "/json/%s",
		DiscoverWorkers: 5,
		DiscoverTimeout: 1 * time.Second,
	})

	candidates := prober.DiscoverSlots(context.Background(), host, openPort, openPort+1)
	if len(candidates) != 2 {
		t.Fatalf("expected 2 candidates, got %d", len(candidates))
	}
	if !candidates[0].Reachable || !candidates[0].OK || candidates[0].IP != "1.2.3.4" || candidates[0].IPType != IPTypeDatacenter {
		t.Fatalf("expected open port candidate reachable with datacenter geo, got %+v", candidates[0])
	}
	if candidates[0].URL != fmt.Sprintf("http://%s:%d", host, openPort) {
		t.Fatalf("unexpected candidate URL: %q", candidates[0].URL)
	}
}

func TestSlotHandlerSaveViewTestAndDiscover(t *testing.T) {
	dir := t.TempDir()
	// Seed an account bound to slot-1 so BuildSlotViews counts bound=1.
	acctData := `{"uid":"u-bound-1","realm":"cn","enabled":true,"accessToken":"tok-1","proxySlot":"slot-1"}`
	if err := os.WriteFile(filepath.Join(dir, "acct1.json"), []byte(acctData), 0o600); err != nil {
		t.Fatal(err)
	}
	// Preserve unrelated settings.json keys on save.
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"default_realm":"cn"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	pool, err := account.NewPool(dir, nil)
	if err != nil {
		t.Fatal(err)
	}

	ipifySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ip":"45.77.12.34"}`))
	}))
	defer ipifySrv.Close()

	var geoDown atomic.Bool
	geoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if geoDown.Load() {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":      "success",
			"country":     "新加坡",
			"countryCode": "SG",
			"isp":         "Vultr",
			"as":          "AS20473",
			"hosting":     true,
		})
	}))
	defer geoSrv.Close()

	proxyURL := startMockHTTPProxy(t, nil)

	prober := NewProber(ProberOptions{
		Clients:        upstream.NewClientPool(),
		ExitEndpoints:  []string{ipifySrv.URL},
		GeoEndpointFmt: geoSrv.URL + "/json/%s",
	})
	handler := NewHandler(HandlerOptions{
		AccountsDir:  dir,
		Pool:         pool,
		Prober:       prober,
		ProbeTimeout: 5 * time.Second,
	})

	// 1) POST /proxy/slots/save creates slot-1
	saveReq := httptest.NewRequest(http.MethodPost, "/proxy/slots/save", strings.NewReader(
		fmt.Sprintf(`{"slots":[{"url":%q,"enabled":true}]}`, proxyURL),
	))
	saveRec := httptest.NewRecorder()
	handler.ServeHTTP(saveRec, saveReq)
	if saveRec.Code != http.StatusOK {
		t.Fatalf("save status=%d body=%s", saveRec.Code, saveRec.Body.String())
	}
	var saveResp struct {
		Slots []SlotView `json:"slots"`
	}
	if err := json.Unmarshal(saveRec.Body.Bytes(), &saveResp); err != nil {
		t.Fatal(err)
	}
	if len(saveResp.Slots) != 1 || saveResp.Slots[0].ID != "slot-1" || saveResp.Slots[0].Bound != 1 {
		t.Fatalf("unexpected save response: %+v", saveResp.Slots)
	}
	if saveResp.Slots[0].Label != "slot-1" {
		t.Fatalf("before probe, auto label should fall back to slot-1, got %q", saveResp.Slots[0].Label)
	}

	// 2) POST /proxy/slots/test probes exit + geo and persists onto slot-1
	testReq := httptest.NewRequest(http.MethodPost, "/proxy/slots/test", strings.NewReader(`{"id":"slot-1"}`))
	testRec := httptest.NewRecorder()
	handler.ServeHTTP(testRec, testReq)
	if testRec.Code != http.StatusOK {
		t.Fatalf("test status=%d body=%s", testRec.Code, testRec.Body.String())
	}
	var testResp map[string]any
	_ = json.Unmarshal(testRec.Body.Bytes(), &testResp)
	if testResp["ok"] != true || testResp["ip"] != "45.77.12.34" || testResp["country_code"] != "SG" {
		t.Fatalf("unexpected test response: %+v", testResp)
	}

	// 3) GET /proxy/slots reflects auto label "新加坡 机房" and bound=1
	getReq := httptest.NewRequest(http.MethodGet, "/proxy/slots", nil)
	getRec := httptest.NewRecorder()
	handler.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /proxy/slots status=%d", getRec.Code)
	}
	var getResp struct {
		Slots []SlotView `json:"slots"`
	}
	_ = json.Unmarshal(getRec.Body.Bytes(), &getResp)
	if len(getResp.Slots) != 1 || getResp.Slots[0].Label != "新加坡 机房" || getResp.Slots[0].Bound != 1 {
		t.Fatalf("unexpected GET /proxy/slots: %+v", getResp.Slots)
	}

	// 4) Subsequent test while geo service is down keeps previously stored country/isp
	geoDown.Store(true)
	testReq2 := httptest.NewRequest(http.MethodPost, "/proxy/slots/test", strings.NewReader(`{"id":"slot-1"}`))
	testRec2 := httptest.NewRecorder()
	handler.ServeHTTP(testRec2, testReq2)
	if testRec2.Code != http.StatusOK {
		t.Fatalf("test2 status=%d", testRec2.Code)
	}
	slotAfter := handler.store.Find("slot-1")
	if slotAfter == nil || slotAfter.Country != "新加坡" || slotAfter.IPType != IPTypeDatacenter {
		t.Fatalf("geo blip must not wipe stored exit info: %+v", slotAfter)
	}

	// 5) Verify unrelated key in settings.json was preserved
	rawSettings, _ := os.ReadFile(filepath.Join(dir, "settings.json"))
	if !strings.Contains(string(rawSettings), `"default_realm": "cn"`) {
		t.Fatalf("unrelated settings.json keys were lost: %s", string(rawSettings))
	}

	// 6) POST /proxy/discover with scheme=socks5 probes SOCKS5 port
	socksAddr, _ := startMockSOCKS5Proxy(t, "u", "p")
	host, portStr, _ := net.SplitHostPort(socksAddr)
	port, _ := strconv.Atoi(portStr)
	discReq := httptest.NewRequest(http.MethodPost, "/proxy/discover", strings.NewReader(
		fmt.Sprintf(`{"host":%q,"port_start":%d,"port_end":%d,"scheme":"socks5"}`, host, port, port),
	))
	discRec := httptest.NewRecorder()
	handler.ServeHTTP(discRec, discReq)
	if discRec.Code != http.StatusOK {
		t.Fatalf("discover socks5 status=%d body=%s", discRec.Code, discRec.Body.String())
	}
	var discResp struct {
		Candidates []Candidate `json:"candidates"`
	}
	if err := json.Unmarshal(discRec.Body.Bytes(), &discResp); err != nil {
		t.Fatal(err)
	}
	if len(discResp.Candidates) != 1 || discResp.Candidates[0].URL != "socks5://"+socksAddr {
		t.Fatalf("unexpected socks5 discover candidates: %+v", discResp.Candidates)
	}
}
