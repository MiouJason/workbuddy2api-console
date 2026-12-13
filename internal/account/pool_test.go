package account

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func makeTestJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	raw, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal jwt claims: %v", err)
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	return hdr + "." + payload + ".sig"
}

func writeJSONFile(t *testing.T, dir, name string, payload any) string {
	t.Helper()
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		t.Fatalf("marshal %s: %v", name, err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return p
}

func TestPoolLoadAndAccountParsing(t *testing.T) {
	dir := t.TempDir()
	now := float64(time.Now().Unix())

	jwtTok := makeTestJWT(t, map[string]any{
		"sub":          "uid-oauth-1",
		"iss":          "https://www.workbuddy.ai/auth",
		"exp":          int64(now) + 3600,
		"enterpriseId": "ent-42",
	})

	writeJSONFile(t, dir, "uid-oauth-1.json", map[string]any{
		"uid":            "uid-oauth-1",
		"enabled":        true,
		"nickname":       map[string]any{"$wbEncrypted": "abc"},
		"note":           "primary",
		"platform":       "CLI",
		"product":        "cli",
		"accessToken":    jwtTok,
		"refreshToken":   "rt-1",
		"apiKey":         false,
		"proxySlot":      "slot-a",
		"proxy":          "http://legacy:8080",
		"weight":         3,
		"disabledModels": []string{"Model-A", "model-a", "Model-B"},
		"modelCaps": map[string]any{
			"cap-num":   now + 600,
			"cap-until": map[string]any{"until": now + 900},
			"cap-reset": map[string]any{"at": now - 10, "reset": now + 1200},
			"cap-old":   now - 50,
		},
		"tier": map[string]any{"paid": true, "package": "Pro"},
	})

	writeJSONFile(t, dir, "apikey.json", map[string]any{
		"uid":         "uid-key-1",
		"enabled":     true,
		"accessToken": "ck_abc123.secretpart",
		"source":      "api_key",
		"proxy":       "socks5://127.0.0.1:1080",
	})

	// Files that MUST be ignored
	writeJSONFile(t, dir, "settings.json", map[string]any{"uid": "bad-settings", "accessToken": "x"})
	writeJSONFile(t, dir, "codearts_123.json", map[string]any{"uid": "bad-codearts", "accessToken": "x"})
	writeJSONFile(t, dir, "model.json", map[string]any{"gpt-5": []string{"a"}})
	if err := os.WriteFile(filepath.Join(dir, "temp.json.tmp"), []byte(`{"uid":"bad-tmp","accessToken":"x"}`), 0600); err != nil {
		t.Fatal(err)
	}

	resolver := func(slotID, legacyProxy string) string {
		if slotID == "slot-a" {
			return "socks5h://u:p@slot-a.example:1080"
		}
		return legacyProxy
	}

	pool, err := NewPool(dir, resolver)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}

	if got := pool.TotalAccounts(""); got != 2 {
		t.Fatalf("TotalAccounts(\"\") = %d, want 2", got)
	}
	if got := pool.TotalAccounts("intl"); got != 1 {
		t.Fatalf("TotalAccounts(intl) = %d, want 1", got)
	}
	if got := pool.TotalAccounts("cn"); got != 1 {
		t.Fatalf("TotalAccounts(cn) = %d, want 1", got)
	}

	oauthAcc := pool.Get("uid-oauth-1")
	if oauthAcc == nil {
		t.Fatal("missing uid-oauth-1")
	}
	if oauthAcc.IsAPIKey() {
		t.Error("uid-oauth-1 should not be APIKey")
	}
	if !oauthAcc.IsCLIIdentity() {
		t.Error("uid-oauth-1 should be CLI identity")
	}
	if oauthAcc.Nickname != "" {
		t.Errorf("encrypted nickname should be dropped, got %q", oauthAcc.Nickname)
	}
	if oauthAcc.EnterpriseID != "ent-42" {
		t.Errorf("EnterpriseID = %q, want ent-42", oauthAcc.EnterpriseID)
	}
	if oauthAcc.Proxy != "socks5h://u:p@slot-a.example:1080" {
		t.Errorf("Proxy = %q, want resolved slot-a", oauthAcc.Proxy)
	}
	if !oauthAcc.Ready("gpt-5", now) {
		t.Error("expected Ready(gpt-5) == true")
	}
	if oauthAcc.Ready("model-a", now) {
		t.Error("expected disabled model-a to be not ready")
	}
	if oauthAcc.Ready("MODEL-B", now) {
		t.Error("expected disabled MODEL-B (case-insensitive) to be not ready")
	}
	if oauthAcc.Ready("cap-num", now) {
		t.Error("expected cap-num to be not ready")
	}
	if oauthAcc.Ready("cap-until", now) {
		t.Error("expected cap-until to be not ready")
	}
	if oauthAcc.Ready("cap-reset", now) {
		t.Error("expected cap-reset to be not ready")
	}
	if !oauthAcc.Ready("cap-old", now) {
		t.Error("expected expired cap-old to be ready")
	}

	keyAcc := pool.Get("uid-key-1")
	if keyAcc == nil {
		t.Fatal("missing uid-key-1")
	}
	if !keyAcc.IsAPIKey() {
		t.Error("uid-key-1 should be APIKey")
	}
	if keyAcc.Realm != "cn" {
		t.Errorf("API key realm = %q, want cn", keyAcc.Realm)
	}
	if keyAcc.Proxy != "socks5://127.0.0.1:1080" {
		t.Errorf("API key proxy = %q, want legacy socks5", keyAcc.Proxy)
	}
}

func TestSessionAffinityLifecycle(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	aff := NewSessionAffinity(100*time.Second, 3, 3)
	aff.nowFunc = func() time.Time { return now }

	aff.Bind("s1", "u1")
	aff.Bind("s1", "u2")
	aff.Bind("s1", "u3")
	aff.Bind("s1", "u4") // caps at history 3 -> [u4, u3, u2]

	got := aff.Recent("s1")
	if strings.Join(got, ",") != "u4,u3,u2" {
		t.Fatalf("Recent = %v, want [u4 u3 u2]", got)
	}

	// Dedup moves u2 to front -> [u2, u4, u3]
	aff.Bind("s1", "u2")
	got = aff.Recent("s1")
	if strings.Join(got, ",") != "u2,u4,u3" {
		t.Fatalf("Recent after re-bind = %v, want [u2 u4 u3]", got)
	}

	// Demote specific uid u4 -> [u2, u3]
	aff.Demote("s1", "u4")
	if strings.Join(aff.Recent("s1"), ",") != "u2,u3" {
		t.Fatalf("Recent after demote u4 = %v", aff.Recent("s1"))
	}

	// Demote front entry -> [u3]
	aff.Demote("s1", "")
	if strings.Join(aff.Recent("s1"), ",") != "u3" {
		t.Fatalf("Recent after front demote = %v", aff.Recent("s1"))
	}

	// Sliding TTL on Get
	now = now.Add(80 * time.Second)
	if uid := aff.Get("s1"); uid != "u3" {
		t.Fatalf("Get = %q, want u3", uid)
	}
	now = now.Add(80 * time.Second) // 160s total, 80s since slide -> still alive
	if uid := aff.Get("s1"); uid != "u3" {
		t.Fatalf("Get after slide = %q, want u3", uid)
	}
	now = now.Add(101 * time.Second) // expired
	if uid := aff.Get("s1"); uid != "" {
		t.Fatalf("Get after expiry = %q, want empty", uid)
	}

	aff.Bind("s2", "u9")
	aff.Unbind("s2")
	if len(aff.Recent("s2")) != 0 {
		t.Fatal("expected s2 unbound")
	}
}

func TestPickForSessionAffinityWeightPageAndConcurrencyCap(t *testing.T) {
	dir := t.TempDir()
	for _, spec := range []struct {
		uid    string
		weight int
	}{
		{"a1", 1},
		{"a2", 1},
		{"a3", 1},
		{"a4", 1},
	} {
		writeJSONFile(t, dir, spec.uid+".json", map[string]any{
			"uid":         spec.uid,
			"realm":       "intl",
			"enabled":     true,
			"accessToken": "tok-" + spec.uid,
			"weight":      spec.weight,
		})
	}

	pool, err := NewPool(dir, nil)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Session affinity sticks to same account and falls back when excluded.
	first := pool.PickForSession("intl", "sess-1", "gpt-5", nil, nil, nil, 0)
	if first == nil {
		t.Fatal("first pick nil")
	}
	pool.ReleaseSlot(first.UID)
	second := pool.PickForSession("intl", "sess-1", "gpt-5", nil, nil, nil, 0)
	if second == nil || second.UID != first.UID {
		t.Fatalf("expected affinity sticky %s, got %v", first.UID, second)
	}
	pool.ReleaseSlot(second.UID)
	// Exclude first -> picks another and binds it as front while keeping first as fallback
	third := pool.PickForSession("intl", "sess-1", "gpt-5", map[string]bool{first.UID: true}, nil, nil, 0)
	if third == nil || third.UID == first.UID {
		t.Fatalf("expected fallback account != %s, got %v", first.UID, third)
	}
	pool.ReleaseSlot(third.UID)
	// Demote third -> falls back to warm first
	pool.AffinityDemote("sess-1", third.UID)
	fourth := pool.PickForSession("intl", "sess-1", "gpt-5", nil, nil, nil, 0)
	if fourth == nil || fourth.UID != first.UID {
		t.Fatalf("expected demote fallback to %s, got %v", first.UID, fourth)
	}
	pool.ReleaseSlot(fourth.UID)

	// 2. PageSpec deterministic slicing (page 0 of size 2 => ranks 0, 2 => a1, a3)
	seenPage := map[string]bool{}
	for i := 0; i < 6; i++ {
		acc := pool.PickForSession("intl", "sess-paged", "gpt-5", nil, &PageSpec{Index: 0, Size: 2}, nil, 0)
		if acc == nil {
			t.Fatal("page pick returned nil")
		}
		seenPage[acc.UID] = true
		pool.ReleaseSlot(acc.UID)
	}
	if !seenPage["a1"] || !seenPage["a3"] || seenPage["a2"] || seenPage["a4"] {
		t.Fatalf("unexpected page 0/2 picks: %v", seenPage)
	}

	// 3. Concurrency cap stress test (maxPerAccount=2 across 4 accounts => max 8 active)
	var maxObserved [4]int64
	var acquiredCount atomic.Int64
	var wg sync.WaitGroup
	const workers = 40
	const capPerAcc = 2

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				acc := pool.PickForSession("intl", "", "gpt-5", nil, nil, nil, capPerAcc)
				if acc == nil {
					time.Sleep(time.Millisecond)
					continue
				}
				acquiredCount.Add(1)
				cur := acc.Inflight.Load()
				if cur > capPerAcc {
					t.Errorf("account %s exceeded maxPerAccount: inflight=%d > %d", acc.UID, cur, capPerAcc)
				}
				idx := int(acc.UID[1] - '1')
				for {
					prev := atomic.LoadInt64(&maxObserved[idx])
					if cur <= prev || atomic.CompareAndSwapInt64(&maxObserved[idx], prev, cur) {
						break
					}
				}
				time.Sleep(500 * time.Microsecond)
				pool.ReleaseSlot(acc.UID)
			}
		}(i)
	}
	wg.Wait()

	if acquiredCount.Load() == 0 {
		t.Fatal("expected successful acquisitions under cap")
	}
	for _, a := range pool.ListSnapshot() {
		if a.Inflight.Load() != 0 {
			t.Errorf("account %s leaked inflight=%d", a.UID, a.Inflight.Load())
		}
	}
	// ReleaseSlot never goes below 0
	pool.ReleaseSlot("a1")
	if pool.Get("a1").Inflight.Load() != 0 {
		t.Fatal("ReleaseSlot went below 0")
	}
}

func TestPriorityWeightsSmoothRoundRobin(t *testing.T) {
	dir := t.TempDir()
	writeJSONFile(t, dir, "hi1.json", map[string]any{"uid": "hi1", "realm": "intl", "enabled": true, "accessToken": "t1", "weight": 6})
	writeJSONFile(t, dir, "hi2.json", map[string]any{"uid": "hi2", "realm": "intl", "enabled": true, "accessToken": "t2", "weight": 3})
	writeJSONFile(t, dir, "reg.json", map[string]any{"uid": "reg", "realm": "intl", "enabled": true, "accessToken": "t3", "weight": 1})

	pool, err := NewPool(dir, nil)
	if err != nil {
		t.Fatal(err)
	}

	counts := map[string]int{}
	for i := 0; i < 9; i++ {
		acc := pool.PickForSession("intl", "", "gpt-5", nil, nil, nil, 0)
		if acc == nil {
			t.Fatal("nil pick")
		}
		counts[acc.UID]++
	}
	if counts["hi1"] != 6 || counts["hi2"] != 3 || counts["reg"] != 0 {
		t.Fatalf("weighted tier counts = %v, want hi1=6 hi2=3 reg=0", counts)
	}

	// Exclude high-weight accounts -> falls back to regular tier
	acc := pool.PickForSession("intl", "", "gpt-5", map[string]bool{"hi1": true, "hi2": true}, nil, nil, 0)
	if acc == nil || acc.UID != "reg" {
		t.Fatalf("expected fallback to reg, got %v", acc)
	}
}

func TestThrottleGovernanceAndPersistence(t *testing.T) {
	dir := t.TempDir()
	accPath := writeJSONFile(t, dir, "u1.json", map[string]any{
		"uid":          "u1",
		"realm":        "intl",
		"enabled":      true,
		"accessToken":  "tok-u1",
		"customKeepMe": "preserve-this-value",
	})

	pool, err := NewPool(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	nowTime := time.Date(2026, 5, 10, 10, 0, 0, 0, time.Local)
	pool.nowFunc = func() time.Time { return nowTime }
	now := float64(nowTime.Unix())

	// 1. NoteFailure circuit breaker: 1, 2 -> ready; 3 -> 30m; 4 -> 1h; 5 -> 2h; 6 -> 4h; 7 -> 6h
	pool.NoteFailure("u1", "err1")
	pool.NoteFailure("u1", "err2")
	if !pool.Get("u1").Ready("m1", now) {
		t.Fatal("account should still be ready after 2 fails")
	}
	expectedBreaker := []float64{1800, 3600, 7200, 14400, 21600, 21600}
	for i, wantSec := range expectedBreaker {
		pool.NoteFailure("u1", "hard err")
		acc := pool.Get("u1")
		gotSec := acc.BreakerUntil - now
		if gotSec != wantSec {
			t.Fatalf("fail #%d breaker = %.0fs, want %.0fs", i+3, gotSec, wantSec)
		}
		if acc.Ready("m1", now) {
			t.Fatalf("account should not be ready when breaker active")
		}
	}

	// NoteSuccess resets everything
	pool.NoteSuccess("u1", "m1")
	if !pool.Get("u1").Ready("m1", now) || pool.Get("u1").Fails != 0 {
		t.Fatal("NoteSuccess did not reset account")
	}

	// 2. NoteAccountSoftRate ladder: 600s -> 1200s -> 2400s -> 4800s -> 7200s
	wantSoft := []time.Duration{
		600 * time.Second,
		1200 * time.Second,
		2400 * time.Second,
		4800 * time.Second,
		7200 * time.Second,
		7200 * time.Second,
	}
	for i, want := range wantSoft {
		got := pool.NoteAccountSoftRate("u1", "429")
		if got != want {
			t.Fatalf("soft rate #%d = %v, want %v", i+1, got, want)
		}
	}
	pool.NoteSuccess("u1", "")

	// 3. NoteModelRateLimit unscoped ladder (60s -> 120s -> 240s -> 480s -> 600s)
	wantUnscoped := []float64{60, 120, 240, 480, 600, 600}
	for i, wantSec := range wantUnscoped {
		pool.NoteModelRateLimit("u1", "gpt-5", "freq limit", 0, false)
		got := pool.Get("u1").ModelCooldowns["gpt-5"] - now
		if got != wantSec {
			t.Fatalf("unscoped #%d = %.0fs, want %.0fs", i+1, got, wantSec)
		}
		// Other models stay ready
		if !pool.Get("u1").Ready("other-model", now) {
			t.Fatal("model rate limit should not block other models")
		}
	}

	// Scoped cap persists modelCaps to disk preserving unknown fields
	capReset := now + 3600
	pool.NoteModelRateLimit("u1", "hy3", "6004 cap", capReset, true)
	rawBytes, err := os.ReadFile(accPath)
	if err != nil {
		t.Fatal(err)
	}
	var disk map[string]any
	if err := json.Unmarshal(rawBytes, &disk); err != nil {
		t.Fatal(err)
	}
	if disk["customKeepMe"] != "preserve-this-value" {
		t.Fatalf("unknown field lost on modelCaps persist: %v", disk["customKeepMe"])
	}
	caps, _ := disk["modelCaps"].(map[string]any)
	if caps == nil || caps["hy3"] == nil {
		t.Fatalf("modelCaps.hy3 not persisted: %v", disk["modelCaps"])
	}

	// 4. NoteBalanceCooled parks until next local 04:00 (tomorrow 04:00 since now is 10:00)
	pool.NoteSuccess("u1", "hy3")
	pool.NoteBalanceCooled("u1", "HTTP 402")
	expected4AM := float64(time.Date(2026, 5, 11, 4, 0, 0, 0, time.Local).Unix())
	if pool.Get("u1").BalanceUntil != expected4AM {
		t.Fatalf("BalanceUntil = %.0f, want %.0f", pool.Get("u1").BalanceUntil, expected4AM)
	}
	if pool.Get("u1").Ready("gpt-5", now) {
		t.Fatal("account should be parked after NoteBalanceCooled")
	}

	// 5. NoteRestricted cools ONLY the 403 account for 24h (86400s), persists
	//    restrictedUntil, and NEVER freezes other accounts or the realm.
	writeJSONFile(t, dir, "u2.json", map[string]any{
		"uid": "u2", "realm": "intl", "enabled": true, "accessToken": "tok-2",
	})
	_ = pool.Reload()
	pool.NoteSuccess("u1", "")
	pool.NoteRestricted("u1", "code 11140", 1800)
	if got := pool.Get("u1").RestrictedUntil; got != now+86400 {
		t.Fatalf("RestrictedUntil = %.0f, want %.0f", got, now+86400)
	}
	if pool.Get("u1").Ready("gpt-5", now) {
		t.Fatal("u1 should be cooling for 24h after 403")
	}
	if !pool.Get("u2").Ready("gpt-5", now) {
		t.Fatal("u2 should remain ready and NOT be frozen")
	}
	// Even after a second account hits 403, realm-wide hold must stay 0.
	pool.NoteRestricted("u2", "code 11140", 1800)
	if rem := pool.RestrictionHoldRemaining("intl"); rem != 0 {
		t.Fatalf("RestrictionHoldRemaining = %v, want 0 (cross-account hold disabled)", rem)
	}
	if rem := pool.RestrictionHoldRemaining("cn"); rem != 0 {
		t.Fatalf("RestrictionHoldRemaining(cn) = %v, want 0", rem)
	}
	rawBytes, _ = os.ReadFile(accPath)
	disk = nil
	_ = json.Unmarshal(rawBytes, &disk)
	if disk["customKeepMe"] != "preserve-this-value" {
		t.Fatal("unknown field lost on restrictedUntil persist")
	}
	if v, ok := disk["restrictedUntil"].(float64); !ok || v != now+86400 {
		t.Fatalf("disk restrictedUntil = %v, want %.0f", disk["restrictedUntil"], now+86400)
	}
}

func TestReloadPreservesRuntimeStateAndWatcher(t *testing.T) {
	dir := t.TempDir()
	accPath := writeJSONFile(t, dir, "u1.json", map[string]any{
		"uid":          "u1",
		"realm":        "intl",
		"enabled":      true,
		"accessToken":  "tok-old",
		"refreshToken": "rt-old",
		"expiresAt":    1000,
	})

	pool, err := NewPool(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	acc := pool.Get("u1")
	acc.Inflight.Store(2)
	pool.NoteFailure("u1", "f1")

	// Simulate in-memory refreshed token without changing disk mtime
	acc.mu.Lock()
	acc.AccessToken = "tok-refreshed-in-mem"
	acc.ExpiresAt = 5000
	acc.mu.Unlock()

	if err := pool.Reload(); err != nil {
		t.Fatal(err)
	}
	if pool.Get("u1") != acc {
		t.Fatal("Reload replaced *Account pointer for existing UID")
	}
	if acc.Inflight.Load() != 2 || acc.Fails != 1 {
		t.Fatalf("runtime state lost on Reload: inflight=%d fails=%d", acc.Inflight.Load(), acc.Fails)
	}
	if acc.AccessTokenValue() != "tok-refreshed-in-mem" {
		t.Fatalf("Reload overwrote newer in-memory token when disk mtime unchanged: %q", acc.AccessTokenValue())
	}

	// Update file on disk with newer mtime and add second account via watcher
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool.StartWatcher(ctx, 20*time.Millisecond)

	future := time.Now().Add(2 * time.Second)
	writeJSONFile(t, dir, "u1.json", map[string]any{
		"uid":          "u1",
		"realm":        "intl",
		"enabled":      true,
		"accessToken":  "tok-disk-updated",
		"refreshToken": "rt-new",
		"expiresAt":    9000,
	})
	_ = os.Chtimes(accPath, future, future)

	writeJSONFile(t, dir, "u2.json", map[string]any{
		"uid":         "u2",
		"realm":       "cn",
		"enabled":     true,
		"accessToken": "tok-u2",
	})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if pool.Get("u2") != nil && pool.Get("u1").AccessTokenValue() == "tok-disk-updated" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if pool.Get("u2") == nil {
		t.Fatal("watcher did not pick up added u2.json")
	}
	if got := pool.Get("u1").AccessTokenValue(); got != "tok-disk-updated" {
		t.Fatalf("watcher did not update modified u1 token, got %q", got)
	}
}

func TestRefreshTokenSingleflightAndAtomicPreserveUnknownFields(t *testing.T) {
	dir := t.TempDir()
	newExp := int64(time.Now().Unix()) + 7200
	newJWT := makeTestJWT(t, map[string]any{"sub": "u1", "exp": newExp})

	accPath := writeJSONFile(t, dir, "u1.json", map[string]any{
		"uid":          "u1",
		"realm":        "cn",
		"domain":       "copilot.tencent.com",
		"enabled":      true,
		"accessToken":  "old-token",
		"refreshToken": "old-rt",
		"enterpriseId": "ent-99",
		"expiresAt":    100,
		"proxy":        "socks5://127.0.0.1:1080",
		"unknownMeta":  map[string]any{"nested": 123, "tag": "keep-me"},
	})

	pool, err := NewPool(dir, nil)
	if err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	gate := make(chan struct{})
	var capturedHeaders http.Header
	var capturedProxy string
	var capturedURL string
	var capMu sync.Mutex

	doer := func(req *http.Request, proxyURL string) (*http.Response, error) {
		calls.Add(1)
		capMu.Lock()
		capturedHeaders = req.Header.Clone()
		capturedProxy = proxyURL
		capturedURL = req.URL.String()
		capMu.Unlock()

		<-gate
		respBody := `{"code":0,"data":{"data":{"accessToken":"` + newJWT + `","refreshToken":"new-rt"}}}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(respBody)),
		}, nil
	}

	const concurrent = 10
	var wg sync.WaitGroup
	results := make([]bool, concurrent)
	errs := make([]error, concurrent)

	for i := 0; i < concurrent; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = pool.RefreshToken(context.Background(), "u1", doer)
		}(i)
	}

	// Wait briefly until first request enters doer, then release all
	time.Sleep(30 * time.Millisecond)
	close(gate)
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Fatalf("expected singleflight to invoke doer 1 time, got %d", got)
	}
	for i := 0; i < concurrent; i++ {
		if !results[i] || errs[i] != nil {
			t.Fatalf("goroutine %d got (%v, %v), want (true, nil)", i, results[i], errs[i])
		}
	}

	// Verify exact refresh headers from wb_accounts.py lines 2144-2159
	if capturedURL != "https://copilot.tencent.com/v2/plugin/auth/token/refresh" {
		t.Errorf("URL = %q", capturedURL)
	}
	if capturedProxy != "socks5://127.0.0.1:1080" {
		t.Errorf("proxy = %q", capturedProxy)
	}
	wantHeaders := map[string]string{
		"Content-Type":          "application/json",
		"Accept":                "application/json, text/plain, */*",
		"X-Requested-With":      "XMLHttpRequest",
		"User-Agent":            DefaultCNBillingUA,
		"Origin":                "https://www.codebuddy.cn",
		"Referer":               "https://www.codebuddy.cn/",
		"X-Refresh-Token":       "old-rt",
		"X-Auth-Refresh-Source": "workbuddy",
		"X-User-Id":             "u1",
		"X-Domain":              "copilot.tencent.com",
		"X-CodeBuddy-Request":   "1",
		"Accept-Language":       "zh-CN",
		"X-Enterprise-Id":       "ent-99",
	}
	for k, want := range wantHeaders {
		vals := capturedHeaders[k]
		if len(vals) == 0 || vals[0] != want {
			t.Errorf("header %q = %v, want %q", k, vals, want)
		}
	}

	// Verify in-memory update
	acc := pool.Get("u1")
	if acc.AccessTokenValue() != newJWT {
		t.Fatalf("AccessToken not updated")
	}
	if acc.RefreshToken != "new-rt" {
		t.Fatalf("RefreshToken = %q, want new-rt", acc.RefreshToken)
	}
	if int64(acc.ExpiresAt) != newExp {
		t.Fatalf("ExpiresAt = %.0f, want %d", acc.ExpiresAt, newExp)
	}

	// Verify atomic disk write preserved unknown fields
	raw, err := os.ReadFile(accPath)
	if err != nil {
		t.Fatal(err)
	}
	var disk map[string]any
	if err := json.Unmarshal(raw, &disk); err != nil {
		t.Fatal(err)
	}
	if disk["accessToken"] != newJWT || disk["refreshToken"] != "new-rt" {
		t.Fatalf("disk tokens not updated")
	}
	meta, ok := disk["unknownMeta"].(map[string]any)
	if !ok || meta["tag"] != "keep-me" {
		t.Fatalf("unknownMeta not preserved on disk: %v", disk["unknownMeta"])
	}
}

func TestRefreshToken401AndAPIKey(t *testing.T) {
	dir := t.TempDir()
	writeJSONFile(t, dir, "u1.json", map[string]any{
		"uid":          "u1",
		"realm":        "intl",
		"enabled":      true,
		"accessToken":  "tok",
		"refreshToken": "rt",
	})
	writeJSONFile(t, dir, "k1.json", map[string]any{
		"uid":         "k1",
		"enabled":     true,
		"accessToken": "pt_12345.abc",
	})

	pool, err := NewPool(dir, nil)
	if err != nil {
		t.Fatal(err)
	}

	// API key cannot refresh and must NOT be marked TokenExpired
	ok, err := pool.RefreshToken(context.Background(), "k1", func(req *http.Request, proxyURL string) (*http.Response, error) {
		t.Fatal("doer must not be called for API key")
		return nil, nil
	})
	if ok || err != nil {
		t.Fatalf("API key refresh = (%v, %v), want (false, nil)", ok, err)
	}
	if pool.Get("k1").TokenExpired {
		t.Fatal("API key must not be marked TokenExpired")
	}

	// OAuth 401 marks TokenExpired
	ok, err = pool.RefreshToken(context.Background(), "u1", func(req *http.Request, proxyURL string) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Body:       io.NopCloser(strings.NewReader(`{"code":401,"msg":"Unauthorized"}`)),
		}, nil
	})
	if ok || err == nil {
		t.Fatalf("401 refresh = (%v, %v), want (false, error)", ok, err)
	}
	if !pool.Get("u1").TokenExpired {
		t.Fatal("expected TokenExpired == true after 401")
	}
}

func TestRefreshToken12153PermanentRevocationPersisted(t *testing.T) {
	dir := t.TempDir()
	accPath := writeJSONFile(t, dir, "u-rev.json", map[string]any{
		"uid":          "u-rev",
		"realm":        "cn",
		"enabled":      true,
		"tasksEnabled": true,
		"accessToken":  "old-tok",
		"refreshToken": "old-rt",
	})
	pool, err := NewPool(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	ok, err := pool.RefreshToken(context.Background(), "u-rev", func(req *http.Request, proxyURL string) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Body:       io.NopCloser(strings.NewReader(`{"code":12153,"msg":"12153:refresh token failed:idsvc token: invalid_grant: refresh token revoked (http 401)"}`)),
			Header:     make(http.Header),
		}, nil
	})
	if ok || err == nil {
		t.Fatalf("expected revocation failure, got ok=%v err=%v", ok, err)
	}
	acc := pool.Get("u-rev")
	if acc.Enabled || !acc.TokenExpired {
		t.Fatalf("expected u-rev disabled & tokenExpired in memory, got enabled=%v expired=%v", acc.Enabled, acc.TokenExpired)
	}
	pool2, err := NewPool(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	acc2 := pool2.Get("u-rev")
	if acc2.Enabled || !acc2.TokenExpired {
		t.Fatalf("expected u-rev to stay isolated after restart, got enabled=%v expired=%v", acc2.Enabled, acc2.TokenExpired)
	}
	rawBytes, _ := os.ReadFile(accPath)
	var disk map[string]any
	_ = json.Unmarshal(rawBytes, &disk)
	if disk["enabled"] != false || disk["tokenExpired"] != true {
		t.Fatalf("expected persisted enabled=false & tokenExpired=true on disk, got %v", disk)
	}
}

func TestPerAccountMaxConcurrencyAndTotalCapacity(t *testing.T) {
	dir := t.TempDir()
	// a1 defaults to 10, a2 explicitly 25, a3 disabled (must not count toward TotalCapacity)
	writeJSONFile(t, dir, "a1.json", map[string]any{"uid": "a1", "realm": "cn", "enabled": true, "accessToken": "t1"})
	writeJSONFile(t, dir, "a2.json", map[string]any{"uid": "a2", "realm": "cn", "enabled": true, "accessToken": "t2", "maxConcurrency": 25})
	writeJSONFile(t, dir, "a3.json", map[string]any{"uid": "a3", "realm": "cn", "enabled": false, "accessToken": "t3", "maxConcurrency": 10})

	pool, err := NewPool(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := pool.Get("a1").MaxConcurrencyValue(); got != 10 {
		t.Fatalf("a1 default maxConcurrency = %d, want 10", got)
	}
	if got := pool.Get("a2").MaxConcurrencyValue(); got != 25 {
		t.Fatalf("a2 custom maxConcurrency = %d, want 25", got)
	}
	if got := pool.TotalCapacity("cn", 0); got != 35 {
		t.Fatalf("TotalCapacity(cn, 0) = %d, want 35 (10 + 25)", got)
	}
	// Global cap overrides if smaller
	if got := pool.TotalCapacity("cn", 5); got != 10 {
		t.Fatalf("TotalCapacity(cn, 5) = %d, want 10 (5 + 5)", got)
	}
}

func TestPoolReloadCacheAndCooldownPruning(t *testing.T) {
	dir := t.TempDir()
	now := float64(time.Now().Unix())
	accPath := writeJSONFile(t, dir, "u1.json", map[string]any{
		"uid":         "u1",
		"realm":       "cn",
		"enabled":     true,
		"accessToken": "tok-1",
		"proxySlot":   "slot-1",
		"credits":     map[string]any{"remain": 88.5, "size": 100.0},
	})

	slotURL := "socks5://1.2.3.4:1080"
	pool, err := NewPool(dir, func(slotID, legacy string) string {
		if slotID == "slot-1" {
			return slotURL
		}
		return legacy
	})
	if err != nil {
		t.Fatal(err)
	}

	acc := pool.Get("u1")
	snap := acc.ViewSnapshot()
	if snap.CreditsRemain == nil || *snap.CreditsRemain != 88.5 || snap.CreditsSize == nil || *snap.CreditsSize != 100.0 {
		t.Fatalf("unexpected cached credits: remain=%v size=%v", snap.CreditsRemain, snap.CreditsSize)
	}

	// Unchanged file on Reload still refreshes dynamic proxy slot URL
	slotURL = "socks5://5.6.7.8:1080"
	if err := pool.Reload(); err != nil {
		t.Fatal(err)
	}
	if got := pool.Get("u1").Snapshot().Proxy; got != "socks5://5.6.7.8:1080" {
		t.Fatalf("proxy not refreshed on unchanged file reload: %q", got)
	}

	// PatchFile updates cached extras immediately and invalidates stat cache for Reload
	if err := acc.PatchFile(func(raw map[string]any) {
		raw["credits"] = map[string]any{"remain": 42.0, "size": 100.0}
		raw["note"] = "updated-note"
	}); err != nil {
		t.Fatal(err)
	}
	snap = acc.ViewSnapshot()
	if snap.CreditsRemain == nil || *snap.CreditsRemain != 42.0 {
		t.Fatalf("expected immediate cached credits 42.0 after PatchFile, got %v", snap.CreditsRemain)
	}
	if err := pool.Reload(); err != nil {
		t.Fatal(err)
	}
	if got := pool.Get("u1").ViewSnapshot().Note; got != "updated-note" {
		t.Fatalf("expected updated note after Reload, got %q", got)
	}
	_ = accPath

	// NoteModelRateLimit prunes expired model cooldown entries
	acc.mu.Lock()
	acc.ModelCooldowns["expired-model"] = now - 60
	acc.mu.Unlock()
	pool.NoteModelRateLimit("u1", "fresh-model", "429", now+120, false)
	acc.mu.RLock()
	_, hasExpired := acc.ModelCooldowns["expired-model"]
	_, hasFresh := acc.ModelCooldowns["fresh-model"]
	acc.mu.RUnlock()
	if hasExpired || !hasFresh {
		t.Fatalf("expected expired-model pruned and fresh-model kept (hasExpired=%v hasFresh=%v)", hasExpired, hasFresh)
	}
}
