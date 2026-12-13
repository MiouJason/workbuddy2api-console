package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api-go/internal/account"
)

func writeTestAccountFile(t *testing.T, dir, uid string) {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"uid":         uid,
		"realm":       "cn",
		"enabled":     true,
		"accessToken": "tok-" + uid,
		"product":     "workbuddy",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, uid+".json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestContentRescue403ExhaustedDoesNotCoolPoolOrDegradeGlobal(t *testing.T) {
	var hits atomic.Int32
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code":11128,"msg":"unapproved channel"}`))
	}))
	defer upstreamSrv.Close()

	dir := t.TempDir()
	usageDir := t.TempDir()
	writeTestAccountFile(t, dir, "acct-1")
	writeTestAccountFile(t, dir, "acct-2")
	writeTestAccountFile(t, dir, "acct-3")

	gw, err := NewGateway(Options{
		AccountsDir:  dir,
		UsageDir:     usageDir,
		DefaultRealm: "cn",
		DisableSched: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	gw.upstreamBaseFn = func(realm, product string) (string, string) {
		return upstreamSrv.URL, "copilot.tencent.com"
	}

	payload := []byte(`{"model":"deepseek-v4.1-flash","stream":false,"messages":[{"role":"system","content":"sys"},{"role":"user","content":"hi"}]}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}
	// Original + 3 rescue stages = 4 attempts total on the SAME account; never rotates across pool.
	if got := hits.Load(); got != 4 {
		t.Fatalf("upstream hits = %d, want 4 (1 original + 3 rescue stages)", got)
	}
	// Zero accounts should be cooled or restricted!
	now := float64(time.Now().Unix())
	for _, uid := range []string{"acct-1", "acct-2", "acct-3"} {
		a := gw.pool.Get(uid)
		if a == nil || !a.Ready("deepseek-v4.1-flash", now) {
			t.Fatalf("account %s was wrongly cooled/restricted after 11-128 content rescue exhaustion", uid)
		}
		if a.ViewSnapshot().RestrictedUntil > 0 {
			t.Fatalf("account %s RestrictedUntil = %v, want 0", uid, a.ViewSnapshot().RestrictedUntil)
		}
	}
	// Global prompt mode must NEVER be degraded by a single client's 11-128 rescue.
	if gw.isPromptDegraded() {
		t.Fatal("single request rescue must not trigger global prompt degradation")
	}
}

func TestAccountRestricted403StillCoolsSingleAccountAndRotates(t *testing.T) {
	var hits atomic.Int32
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"code":11140,"msg":"account has been restricted"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer upstreamSrv.Close()

	dir := t.TempDir()
	usageDir := t.TempDir()
	writeTestAccountFile(t, dir, "acct-a")
	writeTestAccountFile(t, dir, "acct-b")

	gw, err := NewGateway(Options{
		AccountsDir:  dir,
		UsageDir:     usageDir,
		DefaultRealm: "cn",
		DisableSched: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	gw.upstreamBaseFn = func(realm, product string) (string, string) {
		return upstreamSrv.URL, "copilot.tencent.com"
	}

	payload := []byte(`{"model":"deepseek-v4.1-flash","stream":false,"messages":[{"role":"user","content":"hi"}]}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 after rotating away from 11140 account (body=%s)", rec.Code, rec.Body.String())
	}
	now := float64(time.Now().Unix())
	readyCnt := gw.pool.CountReady("cn", "deepseek-v4.1-flash", nil)
	if readyCnt != 1 {
		t.Fatalf("expected exactly 1 healthy account remaining (1 cooled 24h), got %d", readyCnt)
	}
	_ = account.DefaultMaxConcurrency
	_ = now
}


func TestAnthropicPrefixedRoutes(t *testing.T) {
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"ANTH_OK\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer upstreamSrv.Close()

	dir := t.TempDir()
	usageDir := t.TempDir()
	writeTestAccountFile(t, dir, "acct-1")
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"enable_anthropic_messages":true}`), 0o644); err != nil {
		t.Fatal(err)
	}

	gw, err := NewGateway(Options{
		AccountsDir:  dir,
		UsageDir:     usageDir,
		DefaultRealm: "cn",
		DisableSched: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	gw.upstreamBaseFn = func(realm, product string) (string, string) {
		return upstreamSrv.URL, "copilot.tencent.com"
	}

	for _, route := range []string{"/anthropic/v1/messages", "/anthropic/messages", "/v1/messages"} {
		payload := []byte(`{"model":"deepseek-v4.1-flash","max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`)
		req := httptest.NewRequest(http.MethodPost, route, bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST %s status = %d, want 200 (body=%s)", route, rec.Code, rec.Body.String())
		}
	}

	ctReq := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages/count_tokens", bytes.NewReader([]byte(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hello"}]}`)))
	ctRec := httptest.NewRecorder()
	gw.ServeHTTP(ctRec, ctReq)
	if ctRec.Code != http.StatusOK {
		t.Fatalf("POST /anthropic/v1/messages/count_tokens status = %d, want 200 (body=%s)", ctRec.Code, ctRec.Body.String())
	}
}
