package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"workbuddy2api-go/internal/account"
	"workbuddy2api-go/internal/config"
	"workbuddy2api-go/internal/panel"
)

func TestV260LiveUsageTrackerRPMTPM(t *testing.T) {
	now := int64(1700000100)
	tr := &liveUsageTracker{nowSec: func() int64 { return now }}
	tr.Record(1200)
	tr.Record(800)
	now += 30
	tr.Record(500)
	snap := tr.Snapshot(3, 1000)
	if snap["rpm"].(int64) != 3 || snap["tpm"].(int64) != 2500 || snap["active_chats"].(int64) != 3 {
		t.Fatalf("unexpected live snapshot at +30s: %#v", snap)
	}
	// Advance +35s (65s after first two records): first bucket expires, +30s bucket stays
	now += 35
	snap2 := tr.Snapshot(1, 1000)
	if snap2["rpm"].(int64) != 1 || snap2["tpm"].(int64) != 500 {
		t.Fatalf("expected expired buckets evicted, got %#v", snap2)
	}
}

func TestV2310SettingsBOMAndCorruptProtection(t *testing.T) {
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "settings.json")

	// 1. UTF-8 BOM file must parse cleanly
	bomContent := append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{"default_realm":"cn","checkin_delay_min":2.5,"image_format_policy":"jpeg"}`)...)
	if err := os.WriteFile(settingsPath, bomContent, 0o600); err != nil {
		t.Fatal(err)
	}
	store := config.NewStore(dir, "", "intl")
	st := store.Snapshot()
	if st.SettingsParseError != "" || st.DefaultRealm != "cn" || st.CheckinDelayMinSec != 2.5 || st.ImageFormatPolicy != "jpeg" {
		t.Fatalf("BOM settings parsed wrong: %+v", st)
	}

	// 2. Corrupt settings.json must NOT fall back to default "admin" password and must create .corrupt-* backup
	if err := os.WriteFile(settingsPath, []byte(`{corrupt json`), 0o600); err != nil {
		t.Fatal(err)
	}
	store.Invalidate()
	st2 := store.Snapshot()
	if st2.SettingsParseError == "" {
		t.Fatalf("expected non-empty SettingsParseError on corrupt settings.json")
	}
	auth := panel.NewAuth(dir)
	if auth.PasswordIsDefault() {
		t.Fatalf("PasswordIsDefault must return false when settings.json is corrupt")
	}
	if auth.VerifyPassword("admin") {
		t.Fatalf("VerifyPassword must reject default admin when settings.json is corrupt")
	}
	matches, _ := filepath.Glob(settingsPath + ".corrupt-*")
	if len(matches) != 1 {
		t.Fatalf("expected exactly 1 .corrupt-* backup, got %v", matches)
	}
}

func TestV241PoolBusyReturns429(t *testing.T) {
	dir := t.TempDir()
	accJSON := `{"uid":"u1","realm":"cn","enabled":true,"accessToken":"tok1","maxConcurrency":1}`
	if err := os.WriteFile(filepath.Join(dir, "u1.json"), []byte(accJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	pool, err := account.NewPool(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Saturate the single concurrency slot on u1
	acc := pool.Get("u1")
	acc.Inflight.Store(1)

	busy, mc, _ := pool.DiagnoseUnavailable("cn", "deepseek-v4.1-flash", nil, 0)
	if busy != 1 || mc != 0 {
		t.Fatalf("DiagnoseUnavailable = (%d, %d), want (1, 0)", busy, mc)
	}

	gw, err := NewGateway(Options{
		DisableSched: true,
		AccountsDir: dir,
		UsageDir:    t.TempDir(),
		DefaultRealm: "cn",
		EnvAPIKey:      "k1",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	gw.pool.Get("u1").Inflight.Store(1)

	body := `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(body))
	req.Header.Set("Authorization", "Bearer k1")
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 pool_busy, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatalf("expected Retry-After header on 429 pool_busy")
	}
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	errObj, _ := resp["error"].(map[string]any)
	if errObj["code"] != "pool_busy" {
		t.Fatalf("expected error.code=pool_busy, got %v", errObj["code"])
	}
}

func TestV252Stateless500DoesNotChargeAccount(t *testing.T) {
	dir := t.TempDir()
	accJSON := `{"uid":"u500","realm":"cn","enabled":true,"accessToken":"tok1","refreshToken":"rt1","maxConcurrency":5}`
	if err := os.WriteFile(filepath.Join(dir, "u500.json"), []byte(accJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	// Fake upstream returning stateless HTTP 500 (no numeric business error code)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`internal gateway error`))
	}))
	defer srv.Close()

	gw, err := NewGateway(Options{
		DisableSched: true,
		AccountsDir:  dir,
		UsageDir:     t.TempDir(),
		DefaultRealm: "cn",
		EnvAPIKey:       "k1",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	gw.refresh500Delay = 5 * time.Second
	gw.upstreamBaseFn = func(realm, product string) (string, string) {
		return srv.URL, strings.TrimPrefix(srv.URL, "http://")
	}

	body := `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(body))
	req.Header.Set("Authorization", "Bearer k1")
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	acc := gw.pool.Get("u500")
	snap := acc.ViewSnapshot()
	if snap.Fails != 0 {
		t.Fatalf("stateless HTTP 500 must NOT charge account fails, got fails=%d", snap.Fails)
	}
	if snap.BreakerUntil > 0 || snap.CooldownUntil > 0 {
		t.Fatalf("stateless HTTP 500 must NOT cool down account, got breaker=%v cooldown=%v", snap.BreakerUntil, snap.CooldownUntil)
	}
}
