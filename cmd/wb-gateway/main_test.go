package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func seedTestEnv(t *testing.T, accounts []map[string]any, settings map[string]any) (string, string) {
	t.Helper()
	root := t.TempDir()
	acctDir := filepath.Join(root, "accounts")
	usageDir := filepath.Join(root, "usage")
	if err := os.MkdirAll(acctDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(usageDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, a := range accounts {
		uid := a["uid"].(string)
		b, _ := json.Marshal(a)
		if err := os.WriteFile(filepath.Join(acctDir, uid+".json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if settings != nil {
		b, _ := json.Marshal(settings)
		if err := os.WriteFile(filepath.Join(acctDir, "settings.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return acctDir, usageDir
}

func TestEndToEndStreamNonStreamRotationAndControlProxy(t *testing.T) {
	var upstreamHits atomic.Int64
	var sawGzip atomic.Bool
	var sawDeepSeekThinking atomic.Bool
	var sawSanitized atomic.Bool

	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := upstreamHits.Add(1)
		if r.URL.Path != "/v2/chat/completions" {
			http.Error(w, "unexpected path", http.StatusNotFound)
			return
		}
		// Force first account to 429 on hit #1 to verify seamless rotation.
		if r.Header.Get("X-User-Id") == "acct-fail-429" && n == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"code":6004,"msg":"rate limit exceeded, usage will reset at 2099-01-01 00:00:00"}`))
			return
		}

		var bodyReader io.Reader = r.Body
		if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
			sawGzip.Store(true)
			gz, err := gzip.NewReader(r.Body)
			if err != nil {
				http.Error(w, "bad gzip", http.StatusBadRequest)
				return
			}
			defer gz.Close()
			bodyReader = gz
		}
		raw, _ := io.ReadAll(bodyReader)
		var reqObj map[string]any
		if err := json.Unmarshal(raw, &reqObj); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if _, ok := reqObj["thinking"]; ok {
			sawDeepSeekThinking.Store(true)
		}
		if !strings.Contains(string(raw), "DeepSeek Harness") {
			sawSanitized.Store(true)
		}

		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		flusher, _ := w.(http.Flusher)
		chunks := []string{
			`data: {"id":"up-1","object":"chat.completion.chunk","created":1700000000,"model":"deepseek-v4.1-flash","choices":[{"index":0,"delta":{"role":"assistant","content":"Hello "},"finish_reason":""}]}`,
			`data: {"id":"up-2","object":"chat.completion.chunk","created":1700000000,"model":"deepseek-v4.1-flash","choices":[{"index":0,"delta":{"content":"Go!","extra_fields":null},"finish_reason":"stop"}],"usage":{"prompt_tokens":1000,"completion_tokens":20,"total_tokens":1020,"prompt_tokens_details":{"cached_tokens":900},"credit":0.12}}`,
			`data: [DONE]`,
		}
		for _, c := range chunks {
			_, _ = fmt.Fprintf(w, "%s\n\n", c)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer upstreamSrv.Close()

	controlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Control-Plane", "python")
		_, _ = fmt.Fprintf(w, "control:%s", r.URL.Path)
	}))
	defer controlSrv.Close()

	acctDir, usageDir := seedTestEnv(t, []map[string]any{
		{
			"uid": "acct-fail-429", "realm": "cn", "enabled": true,
			"accessToken": "tok-1", "product": "cli", "weight": 5,
		},
		{
			"uid": "acct-good-cli", "realm": "cn", "enabled": true,
			"accessToken": "tok-2", "product": "cli", "weight": 1,
		},
	}, map[string]any{
		"api_keys": []map[string]any{
			{"name": "default", "key": "sk-secret", "realm": "cn", "enabled": true},
		},
	})

	gw, err := NewGateway(Options{
		AccountsDir:     acctDir,
		UsageDir:        usageDir,
		DefaultRealm:    "cn",
		ControlPlaneURL: controlSrv.URL,
		MaxChatSlots:    100,
		Logger:          log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatalf("NewGateway: %v", err)
	}
	gw.upstreamBaseFn = func(realm, product string) (string, string) {
		return upstreamSrv.URL, "copilot.tencent.com"
	}

	gwSrv := httptest.NewServer(gw)
	defer gwSrv.Close()

	// 1. Unauthorized request fails with 401.
	reqBad, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`))
	respBad, err := http.DefaultClient.Do(reqBad)
	if err != nil {
		t.Fatal(err)
	}
	respBad.Body.Close()
	if respBad.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", respBad.StatusCode)
	}

	// 2. Streaming request rotates past 429 acct-fail-429 onto acct-good-cli and streams SSE cleanly.
	chatPayload := `{"model":"deepseek-v4.1-flash","stream":true,"messages":[{"role":"system","content":"You are an AI agent powered by DeepSeek Harness."},{"role":"user","content":"ping"}]}`
	reqStream, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/chat/completions", strings.NewReader(chatPayload))
	reqStream.Header.Set("Authorization", "Bearer sk-secret")
	reqStream.Header.Set("Content-Type", "application/json")
	respStream, err := http.DefaultClient.Do(reqStream)
	if err != nil {
		t.Fatal(err)
	}
	streamBytes, _ := io.ReadAll(respStream.Body)
	respStream.Body.Close()
	if respStream.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 stream, got %d: %s", respStream.StatusCode, string(streamBytes))
	}
	streamText := string(streamBytes)
	if !strings.Contains(streamText, "Hello ") || !strings.Contains(streamText, "Go!") || !strings.Contains(streamText, "[DONE]") {
		t.Fatalf("unexpected SSE stream body: %s", streamText)
	}
	if !sawGzip.Load() || !sawDeepSeekThinking.Load() || !sawSanitized.Load() {
		t.Fatalf("expected gzip=%v thinking=%v sanitized=%v", sawGzip.Load(), sawDeepSeekThinking.Load(), sawSanitized.Load())
	}

	// 3. Non-stream request returns standard chat.completion JSON.
	nonStreamPayload := `{"model":"deepseek-v4.1-flash","stream":false,"messages":[{"role":"user","content":"ping"}]}`
	reqNS, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/chat/completions", strings.NewReader(nonStreamPayload))
	reqNS.Header.Set("Authorization", "Bearer sk-secret")
	respNS, err := http.DefaultClient.Do(reqNS)
	if err != nil {
		t.Fatal(err)
	}
	var nsObj map[string]any
	_ = json.NewDecoder(respNS.Body).Decode(&nsObj)
	respNS.Body.Close()
	if respNS.StatusCode != http.StatusOK || nsObj["object"] != "chat.completion" {
		t.Fatalf("unexpected non-stream response (%d): %v", respNS.StatusCode, nsObj)
	}

	// 4. Control plane fallback route (/custom-control) transparently proxied when ControlPlaneURL is set.
	respDash, err := http.Get(gwSrv.URL + "/custom-control")
	if err != nil {
		t.Fatal(err)
	}
	dashBody, _ := io.ReadAll(respDash.Body)
	respDash.Body.Close()
	if respDash.Header.Get("X-Control-Plane") != "python" || string(dashBody) != "control:/custom-control" {
		t.Fatalf("expected control proxy passthrough, got hdr=%q body=%q", respDash.Header.Get("X-Control-Plane"), string(dashBody))
	}

	// 5. Health endpoint served locally by Go.
	respHealth, err := http.Get(gwSrv.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	var health map[string]any
	_ = json.NewDecoder(respHealth.Body).Decode(&health)
	respHealth.Body.Close()
	if health["ok"] != true || health["engine"] != gatewayVersion {
		t.Fatalf("unexpected /health: %v", health)
	}

	// 6. Close gateway and verify async usage.jsonl recorded deterministic key ID and both rows.
	gw.Close()
	usageBytes, err := os.ReadFile(filepath.Join(usageDir, "usage.jsonl"))
	if err != nil {
		t.Fatalf("read usage.jsonl: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(usageBytes)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 usage rows, got %d: %s", len(lines), string(usageBytes))
	}
	var r0, r1 map[string]any
	_ = json.Unmarshal([]byte(lines[0]), &r0)
	_ = json.Unmarshal([]byte(lines[1]), &r1)
	if r0["key"] == "" || r0["key"] != r1["key"] {
		t.Fatalf("expected stable deterministic key ID across rows, got %v vs %v", r0["key"], r1["key"])
	}
}

func TestHighConcurrency100Burst(t *testing.T) {
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"u1\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":\"deepseek-v4.1-flash\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":2,\"total_tokens\":102}}\n\ndata: [DONE]\n\n")
	}))
	defer upstreamSrv.Close()

	var accts []map[string]any
	for i := 0; i < 20; i++ {
		accts = append(accts, map[string]any{
			"uid": fmt.Sprintf("acct-%02d", i), "realm": "cn", "enabled": true,
			"accessToken": fmt.Sprintf("tok-%02d", i), "product": "workbuddy",
		})
	}
	acctDir, usageDir := seedTestEnv(t, accts, nil)
	gw, err := NewGateway(Options{
		AccountsDir:  acctDir,
		UsageDir:     usageDir,
		DefaultRealm: "cn",
		MaxChatSlots: 1000,
		Logger:       log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	gw.upstreamBaseFn = func(realm, product string) (string, string) {
		return upstreamSrv.URL, "copilot.tencent.com"
	}
	gwSrv := httptest.NewServer(gw)
	defer gwSrv.Close()
	defer gw.Close()

	const conc = 100
	var wg sync.WaitGroup
	var okCount atomic.Int64
	payload := []byte(`{"model":"deepseek-v4.1-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	start := time.Now()
	for i := 0; i < conc; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/chat/completions", bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Session-Id", fmt.Sprintf("sess-%d", idx%10))
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return
			}
			_, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				okCount.Add(1)
			}
		}(i)
	}
	wg.Wait()
	elapsed := time.Since(start)
	if okCount.Load() != conc {
		t.Fatalf("expected %d/%d OK, got %d", conc, conc, okCount.Load())
	}
	if gw.inflight.Load() != 0 {
		t.Fatalf("expected 0 inflight after burst, got %d", gw.inflight.Load())
	}
	t.Logf("100 concurrent streaming requests completed in %v", elapsed)
}

func TestStandaloneSchemeBFullRoutes(t *testing.T) {
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v3/config" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"models":[{"id":"hunyuan-image-alpha","name":"Hunyuan Image","tags":["text-to-image"]}]}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"u1\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":\"deepseek-v4.1-flash\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello standalone\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":50,\"completion_tokens\":4,\"total_tokens\":54}}\n\ndata: [DONE]\n\n")
	}))
	defer upstreamSrv.Close()

	acctDir, usageDir := seedTestEnv(t, []map[string]any{
		{
			"uid": "standalone-acct-1", "realm": "cn", "enabled": true,
			"accessToken": "tok-1", "product": "workbuddy", "nickname": "13812345678",
		},
	}, map[string]any{
		"enable_anthropic_messages": true,
		"api_keys": []map[string]any{
			{"name": "default", "key": "sk-standalone", "realm": "cn", "enabled": true},
		},
	})
	dashFile := filepath.Join(t.TempDir(), "dashboard.html")
	_ = os.WriteFile(dashFile, []byte(`<html data-ui-language="__WB_UI_LANGUAGE__"><body>OK</body></html>`), 0o644)

	gw, err := NewGateway(Options{
		AccountsDir:   acctDir,
		UsageDir:      usageDir,
		DashboardPath: dashFile,
		DefaultRealm:  "cn",
		DisableSched:  true,
		Logger:        log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatalf("NewGateway: %v", err)
	}
	gw.upstreamBaseFn = func(realm, product string) (string, string) {
		return upstreamSrv.URL, "copilot.tencent.com"
	}
	srv := httptest.NewServer(gw)
	defer srv.Close()
	defer gw.Close()

	// 1. Dashboard served natively with language substitution + ETag 304.
	rDash, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	bDash, _ := io.ReadAll(rDash.Body)
	rDash.Body.Close()
	if rDash.StatusCode != http.StatusOK || !strings.Contains(string(bDash), `data-ui-language="zh"`) {
		t.Fatalf("unexpected dashboard: %d %s", rDash.StatusCode, string(bDash))
	}
	etag := rDash.Header.Get("ETag")
	req304, _ := http.NewRequest(http.MethodGet, srv.URL+"/", nil)
	req304.Header.Set("If-None-Match", etag)
	r304, _ := http.DefaultClient.Do(req304)
	r304.Body.Close()
	if r304.StatusCode != http.StatusNotModified {
		t.Fatalf("expected 304, got %d", r304.StatusCode)
	}

	// 2. Panel login (default "admin") -> session cookie.
	rLogin, err := http.Post(srv.URL+"/panel/login", "application/json", strings.NewReader(`{"password":"admin"}`))
	if err != nil {
		t.Fatal(err)
	}
	cookies := rLogin.Cookies()
	rLogin.Body.Close()
	if rLogin.StatusCode != http.StatusOK || len(cookies) == 0 {
		t.Fatalf("panel login failed: status=%d cookies=%d", rLogin.StatusCode, len(cookies))
	}

	// 3. Responses API (Codex) & Anthropic Messages API (Claude) + count_tokens.
	doPost := func(path, body string) (*http.Response, []byte) {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer sk-standalone")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, b
	}

	rResp, bResp := doPost("/v1/responses", `{"model":"deepseek-v4.1-flash","stream":false,"input":"hello"}`)
	if rResp.StatusCode != http.StatusOK || !strings.Contains(string(bResp), "hello standalone") {
		t.Fatalf("responses failed: %d %s", rResp.StatusCode, string(bResp))
	}

	rMsg, bMsg := doPost("/v1/messages", `{"model":"deepseek-v4.1-flash","max_tokens":64,"stream":false,"messages":[{"role":"user","content":"hello"}]}`)
	if rMsg.StatusCode != http.StatusOK || !strings.Contains(string(bMsg), "hello standalone") {
		t.Fatalf("messages failed: %d %s", rMsg.StatusCode, string(bMsg))
	}

	rCnt, bCnt := doPost("/v1/messages/count_tokens", `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hello world 你好"}]}`)
	if rCnt.StatusCode != http.StatusOK || !strings.Contains(string(bCnt), "input_tokens") {
		t.Fatalf("count_tokens failed: %d %s", rCnt.StatusCode, string(bCnt))
	}

	// 4. All standalone panel/dashboard GET routes work cleanly with panel cookie (zero Python!).
	getRoutes := []string{
		"/health", "/panel/status", "/v1/models", "/accounts", "/settings", "/realm",
		"/usage", "/usage/recent", "/usage/analytics?range=today", "/usage/timeseries?range=today",
		"/usage/perf", "/usage/by-account", "/usage/remaining",
		"/pricing", "/scheduler", "/proxy/slots", "/logs", "/tasks", "/activity/history",
		"/v1/media/models", "/v1/media/tasks", "/agents/available", "/updates", "/codearts/overview",
	}
	for _, route := range getRoutes {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+route, nil)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", route, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s expected 200, got %d: %s", route, resp.StatusCode, string(body))
		}
		// Verify phone masking on /accounts
		if route == "/accounts" && strings.Contains(string(body), "13812345678") {
			t.Fatalf("phone number leaked unmasked in /accounts response")
		}
	}
}
