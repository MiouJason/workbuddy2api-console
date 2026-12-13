package billing

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"workbuddy2api-go/internal/account"
	"workbuddy2api-go/internal/config"
	"workbuddy2api-go/internal/identity"
	"workbuddy2api-go/internal/upstream"
)

func headerMap(pairs []upstream.HeaderPair) map[string]string {
	m := make(map[string]string, len(pairs))
	for _, p := range pairs {
		m[p.Key] = p.Value
	}
	return m
}

func makeTestJWT(uid, iss string, exp int64) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	claims, _ := json.Marshal(map[string]any{"sub": uid, "iss": iss, "exp": exp})
	pay := base64.RawURLEncoding.EncodeToString(claims)
	return hdr + "." + pay + ".sig"
}

func writeAccountJSON(t *testing.T, dir, uid string, obj map[string]any) string {
	t.Helper()
	b, err := json.MarshalIndent(obj, "", "  ")
	if err != nil {
		t.Fatalf("marshal account: %v", err)
	}
	p := filepath.Join(dir, uid+".json")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatalf("write account: %v", err)
	}
	return p
}

func TestBuildBillingHeadersParity(t *testing.T) {
	cnSnap := account.AccountSnapshot{
		UID:         "uid-cn-001",
		Realm:       "cn",
		Product:     "workbuddy",
		Domain:      "copilot.tencent.com",
		AccessToken: "tok-cn",
	}
	cnHdrs := headerMap(BuildBillingHeaders(cnSnap, "dev-tok-123", nil))

	if cnHdrs["Content-Type"] != "application/json" {
		t.Fatalf("unexpected Content-Type: %q", cnHdrs["Content-Type"])
	}
	if cnHdrs["Accept"] != "application/json, text/plain, */*" {
		t.Fatalf("unexpected Accept: %q", cnHdrs["Accept"])
	}
	if cnHdrs["X-Requested-With"] != "XMLHttpRequest" {
		t.Fatalf("unexpected X-Requested-With: %q", cnHdrs["X-Requested-With"])
	}
	if cnHdrs["User-Agent"] != "WorkBuddy/5.11.3" {
		t.Fatalf("unexpected CN User-Agent: %q", cnHdrs["User-Agent"])
	}
	if cnHdrs["Origin"] != "https://www.codebuddy.cn" || cnHdrs["Referer"] != "https://www.codebuddy.cn/" {
		t.Fatalf("unexpected CN Origin/Referer: %q / %q", cnHdrs["Origin"], cnHdrs["Referer"])
	}
	if cnHdrs["Authorization"] != "Bearer tok-cn" {
		t.Fatalf("unexpected Authorization: %q", cnHdrs["Authorization"])
	}
	if cnHdrs["X-User-Id"] != "uid-cn-001" {
		t.Fatalf("unexpected X-User-Id: %q", cnHdrs["X-User-Id"])
	}
	if cnHdrs["X-Domain"] != "copilot.tencent.com" {
		t.Fatalf("unexpected X-Domain: %q", cnHdrs["X-Domain"])
	}
	if cnHdrs["X-CodeBuddy-Request"] != "1" {
		t.Fatalf("unexpected X-CodeBuddy-Request: %q", cnHdrs["X-CodeBuddy-Request"])
	}
	if cnHdrs["Accept-Language"] != "zh-CN" {
		t.Fatalf("unexpected Accept-Language: %q", cnHdrs["Accept-Language"])
	}
	if len(cnHdrs["X-Request-ID"]) != 32 {
		t.Fatalf("expected 32-hex X-Request-ID, got %q", cnHdrs["X-Request-ID"])
	}
	if cnHdrs["X-Machine-ID"] != identity.DeriveID("uid-cn-001", "machine") {
		t.Fatalf("X-Machine-ID mismatch: got %q", cnHdrs["X-Machine-ID"])
	}
	if cnHdrs["X-Session-ID"] != identity.SessionID("uid-cn-001") {
		t.Fatalf("X-Session-ID mismatch: got %q", cnHdrs["X-Session-ID"])
	}
	if cnHdrs["X-No-Enterprise-Id"] != "1" {
		t.Fatalf("expected X-No-Enterprise-Id=1, got %q", cnHdrs["X-No-Enterprise-Id"])
	}
	if cnHdrs["X-Product"] != "SaaS" {
		t.Fatalf("expected X-Product=SaaS for CN, got %q", cnHdrs["X-Product"])
	}
	if cnHdrs["X-Device-Token"] != "dev-tok-123" {
		t.Fatalf("expected X-Device-Token=dev-tok-123, got %q", cnHdrs["X-Device-Token"])
	}
	if _, hasAPIKey := cnHdrs["X-API-Key"]; hasAPIKey {
		t.Fatalf("unexpected X-API-Key for OAuth account")
	}

	// Enterprise + Static API key + CLI identity (no X-Device-Token, has X-API-Key & X-Enterprise-Id/X-Tenant-Id)
	cliKeySnap := account.AccountSnapshot{
		UID:          "apikey-abc",
		Realm:        "intl",
		Product:      "cli",
		AccessToken:  "ck_secret_token",
		EnterpriseID: "ent-42",
		IsAPIKey:     true,
	}
	cliHdrs := headerMap(BuildBillingHeaders(cliKeySnap, "dev-tok-ignored", map[string]string{"desktop_intl": "5.9.0"}))
	if cliHdrs["User-Agent"] != "WorkBuddy/5.9.0" {
		t.Fatalf("version override failed: %q", cliHdrs["User-Agent"])
	}
	if cliHdrs["Accept-Language"] != "en-US" {
		t.Fatalf("expected en-US for intl, got %q", cliHdrs["Accept-Language"])
	}
	if cliHdrs["X-API-Key"] != "ck_secret_token" {
		t.Fatalf("expected X-API-Key for static key, got %q", cliHdrs["X-API-Key"])
	}
	if cliHdrs["X-Enterprise-Id"] != "ent-42" || cliHdrs["X-Tenant-Id"] != "ent-42" {
		t.Fatalf("expected enterprise headers, got %q / %q", cliHdrs["X-Enterprise-Id"], cliHdrs["X-Tenant-Id"])
	}
	if _, hasNoEnt := cliHdrs["X-No-Enterprise-Id"]; hasNoEnt {
		t.Fatalf("unexpected X-No-Enterprise-Id when enterpriseId is set")
	}
	if _, hasProd := cliHdrs["X-Product"]; hasProd {
		t.Fatalf("unexpected X-Product for intl")
	}
	if _, hasDT := cliHdrs["X-Device-Token"]; hasDT {
		t.Fatalf("CLI identity must never send X-Device-Token")
	}
}

func TestDesktopFingerprintParity(t *testing.T) {
	fp := DesktopFingerprint("user-xyz", "Alice")
	if fp["machineId"] != identity.DeriveID("user-xyz", "machine") {
		t.Fatalf("machineId mismatch: %v", fp["machineId"])
	}
	if fp["sessionId"] != identity.SessionID("user-xyz") {
		t.Fatalf("sessionId mismatch: %v", fp["sessionId"])
	}
	if fp["userId"] != "user-xyz" || fp["username"] != "Alice" || fp["userNickname"] != "Alice" {
		t.Fatalf("user fields mismatch: %+v", fp)
	}
	if fp["ideName"] != "WorkBuddy" || fp["ideVersion"] != "5.11.3" || fp["os"] != "win32" {
		t.Fatalf("ide/os fields mismatch: %+v", fp)
	}
}

func TestNoCrossAccountConnectionSharing(t *testing.T) {
	var mu sync.Mutex
	addrsByUID := make(map[string]map[string]bool)
	machineByUID := make(map[string]string)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uid := r.Header.Get("X-User-Id")
		mu.Lock()
		if addrsByUID[uid] == nil {
			addrsByUID[uid] = make(map[string]bool)
		}
		addrsByUID[uid][r.RemoteAddr] = true
		machineByUID[uid] = r.Header.Get("X-Machine-ID")
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"data":{"Response":{"Data":{"Accounts":[]}}}}`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	writeAccountJSON(t, dir, "acct-A", map[string]any{
		"uid": "acct-A", "realm": "intl", "accessToken": "tok-A", "enabled": true,
	})
	writeAccountJSON(t, dir, "acct-B", map[string]any{
		"uid": "acct-B", "realm": "intl", "accessToken": "tok-B", "enabled": true,
	})

	pool, err := account.NewPool(dir, nil)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	cp := upstream.NewClientPool()
	defer cp.Close()

	bc := NewClient(cp, pool, nil, dir)
	bc.SetEndpointOverrides(
		func(string) string { return srv.URL },
		func(string, string) (string, string) { return srv.URL, "www.workbuddy.ai" },
		func(string) string { return srv.URL },
	)

	for i := 0; i < 2; i++ {
		if _, err := bc.FetchCredits(context.Background(), "acct-A"); err != nil {
			t.Fatalf("FetchCredits A: %v", err)
		}
		if _, err := bc.FetchCredits(context.Background(), "acct-B"); err != nil {
			t.Fatalf("FetchCredits B: %v", err)
		}
	}

	if cp.Size() < 2 {
		t.Fatalf("expected isolated transports for 2 accounts, got size=%d", cp.Size())
	}
	for addr := range addrsByUID["acct-A"] {
		if addrsByUID["acct-B"][addr] {
			t.Fatalf("accounts A and B shared TCP connection %s!", addr)
		}
	}
	if machineByUID["acct-A"] == machineByUID["acct-B"] {
		t.Fatalf("accounts A and B received identical X-Machine-ID: %s", machineByUID["acct-A"])
	}
}

func TestFetchCreditsDetailGrantsAndAtomicPersistence(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case ResourceSummaryPath:
			_, _ = w.Write([]byte(`{"code":0,"data":{"IsPaidUser":true,"SubscriptionPackageName":"Pro","Packages":[{"PackageCode":"pkg-free"}]}}`))
		case ResourceFreePackagesPath:
			_, _ = w.Write([]byte(`{"code":0,"data":{"Accounts":[{"AccountId":"a1","PackageName":"Free Monthly","PackageCode":"pkg-free","CycleCapacitySizePrecise":500,"CycleCapacityRemainPrecise":320.5,"CycleCapacityUsedPrecise":179.5,"CycleEndTime":"2026-12-30 00:00:00","InUsage":true,"AccountAttributes":[{"Key":"grantReason","Value":"官方活动发放"}]}]}}`))
		case ResourcePaidPackagesPath:
			_, _ = w.Write([]byte(`{"code":0,"data":{"Accounts":[]}}`))
		case CheckinStatusPath:
			_, _ = w.Write([]byte(`{"code":0,"data":{"today_checked_in":true,"streak_days":5,"daily_credit":20,"today_credit":20,"active":true}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	acctPath := writeAccountJSON(t, dir, "cn-u1", map[string]any{
		"uid":          "cn-u1",
		"nickname":     "Tester",
		"realm":        "cn",
		"accessToken":  "tok-cn",
		"enabled":      true,
		"customOpaque": "keep-me-intact",
	})

	pool, err := account.NewPool(dir, nil)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	cp := upstream.NewClientPool()
	defer cp.Close()

	bc := NewClient(cp, pool, nil, dir)
	bc.SetEndpointOverrides(
		func(string) string { return srv.URL },
		func(string, string) (string, string) { return srv.URL, "copilot.tencent.com" },
		func(string) string { return srv.URL },
	)

	credits, err := bc.FetchCredits(context.Background(), "cn-u1")
	if err != nil {
		t.Fatalf("FetchCredits: %v", err)
	}
	if floatFromAny(credits["remain"]) != 320.5 || floatFromAny(credits["size"]) != 500 {
		t.Fatalf("unexpected credits totals: %+v", credits)
	}
	if !boolFromAny(credits["is_paid_user"]) {
		t.Fatalf("expected is_paid_user=true")
	}

	// Verify atomic persistence preserved unknown field `customOpaque`.
	rawBytes, err := os.ReadFile(acctPath)
	if err != nil {
		t.Fatalf("read persisted account: %v", err)
	}
	var persisted map[string]any
	if err := json.Unmarshal(rawBytes, &persisted); err != nil {
		t.Fatalf("unmarshal persisted account: %v", err)
	}
	if persisted["customOpaque"] != "keep-me-intact" {
		t.Fatalf("unknown field clobbered: %v", persisted["customOpaque"])
	}
	if persisted["credits"] == nil {
		t.Fatalf("credits not persisted to disk")
	}

	detail, err := bc.FetchCreditsDetail(context.Background(), "cn-u1")
	if err != nil || !boolFromAny(detail["ok"]) {
		t.Fatalf("FetchCreditsDetail failed: %+v err=%v", detail, err)
	}

	grants, err := bc.FetchCreditsGrants(context.Background(), "")
	if err != nil || !boolFromAny(grants["ok"]) {
		t.Fatalf("FetchCreditsGrants failed: %+v err=%v", grants, err)
	}
	rows, _ := grants["rows"].([]map[string]any)
	if len(rows) != 1 || rows[0]["grant_reason"] != "官方活动发放" {
		t.Fatalf("unexpected grants rows: %+v", rows)
	}
}

func TestSyncProfileAndUIDMismatchGuard(t *testing.T) {
	mode := "ok"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != ProfilePath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if mode == "ok" {
			_, _ = w.Write([]byte(`{"uid":"u-prof","nickname":"NewNick","phoneNumber":"13800138000"}`))
		} else {
			_, _ = w.Write([]byte(`{"uid":"other-user","nickname":"Wrong"}`))
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	writeAccountJSON(t, dir, "u-prof", map[string]any{
		"uid": "u-prof", "nickname": "OldNick", "realm": "cn", "accessToken": "tok", "enabled": true,
	})
	pool, _ := account.NewPool(dir, nil)
	cp := upstream.NewClientPool()
	defer cp.Close()
	bc := NewClient(cp, pool, nil, dir)
	bc.SetEndpointOverrides(nil, nil, func(string) string { return srv.URL })

	nick, err := bc.SyncProfile(context.Background(), "u-prof")
	if err != nil || nick != "NewNick" {
		t.Fatalf("SyncProfile got (%q, %v)", nick, err)
	}
	rawDoc, _, _ := bc.ReadAccountFile("u-prof")
	if rawDoc["nickname"] != "NewNick" {
		t.Fatalf("nickname not persisted: %v", rawDoc["nickname"])
	}
	if _, leaked := rawDoc["phoneNumber"]; leaked {
		t.Fatalf("phoneNumber must never be persisted")
	}

	mode = "mismatch"
	if _, err := bc.SyncProfile(context.Background(), "u-prof"); err == nil || !strings.Contains(err.Error(), "mismatch") {
		t.Fatalf("expected uid mismatch error, got %v", err)
	}
}

func TestTestAccountAndRestrictionGovernance(t *testing.T) {
	statusToReturn := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != identity.ChatPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("X-IDE-Name") != "WorkBuddy" || r.Header.Get("X-Conversation-ID") == "" {
			t.Errorf("missing expected chat identity headers: %+v", r.Header)
		}
		if statusToReturn == http.StatusForbidden {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"code":11140,"msg":"request illegal"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"pong"}}]}`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	writeAccountJSON(t, dir, "u-test", map[string]any{
		"uid": "u-test", "realm": "intl", "accessToken": "tok", "enabled": true,
	})
	pool, _ := account.NewPool(dir, nil)
	cp := upstream.NewClientPool()
	defer cp.Close()
	bc := NewClient(cp, pool, nil, dir)
	bc.SetEndpointOverrides(nil, func(string, string) (string, string) { return srv.URL, "www.workbuddy.ai" }, nil)

	res := bc.TestAccount(context.Background(), "u-test", "deepseek-v4.1-flash")
	if !boolFromAny(res["ok"]) || res["reply"] != "pong" {
		t.Fatalf("TestAccount expected ok/pong, got %+v", res)
	}

	statusToReturn = http.StatusForbidden
	res2 := bc.TestAccount(context.Background(), "u-test", "deepseek-v4.1-flash")
	if boolFromAny(res2["ok"]) || !boolFromAny(res2["restricted"]) {
		t.Fatalf("expected restricted failure, got %+v", res2)
	}
	if pool.Get("u-test").Ready("deepseek-v4.1-flash", float64(time.Now().Unix())) {
		t.Fatalf("restricted account should not be Ready")
	}
}

func TestProbeAPIKeyAccount(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != EnterpriseUsagePathV2 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		key := r.Header.Get("X-API-Key")
		if key == "ck_goodkey.1234" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0,"data":{"credit":10,"limitNum":1000,"cycleEndTime":"2026-12-31 00:00:00"}}`))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"code":401,"msg":"bad key"}`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	pool, _ := account.NewPool(dir, nil)
	cp := upstream.NewClientPool()
	defer cp.Close()
	bc := NewClient(cp, pool, nil, dir)
	bc.SetEndpointOverrides(func(string) string { return srv.URL }, nil, nil)

	// Bad key must NOT persist.
	if _, err := bc.ProbeAPIKeyAccount(context.Background(), "ck_badkey.999", "cn", "note", ""); err == nil {
		t.Fatalf("expected bad key probe to fail")
	}
	if pool.TotalAccounts("") != 0 {
		t.Fatalf("bad key should not have been saved")
	}

	// Good key validates, persists, and reloads pool.
	acc, err := bc.ProbeAPIKeyAccount(context.Background(), "ck_goodkey.1234", "cn", "my-key", "")
	if err != nil {
		t.Fatalf("ProbeAPIKeyAccount good key failed: %v", err)
	}
	if acc.UID != "apikey-goodkey" || !acc.IsAPIKey() {
		t.Fatalf("unexpected api key account: %+v", acc)
	}
	if pool.Get("apikey-goodkey") == nil {
		t.Fatalf("pool did not reload new api key account")
	}
}

func TestOAuthLoginLifecycle(t *testing.T) {
	var mu sync.Mutex
	pollCalls := 0
	testUID := "oauth-user-777"
	testJWT := makeTestJWT(testUID, "https://www.workbuddy.ai", time.Now().Add(48*time.Hour).Unix())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case AuthStatePath:
			_, _ = w.Write([]byte(`{"code":0,"data":{"state":"st-123","authUrl":"https://login.example/st-123"}}`))
		case AuthTokenPath:
			mu.Lock()
			pollCalls++
			n := pollCalls
			mu.Unlock()
			if n == 1 {
				_, _ = w.Write([]byte(fmt.Sprintf(`{"code":%d,"msg":"waiting"}`, LoginPendingCode)))
				return
			}
			_, _ = w.Write([]byte(fmt.Sprintf(`{"code":0,"data":{"accessToken":%q,"refreshToken":"rt-999","domain":"www.workbuddy.ai"}}`, testJWT)))
		case LoginAccountPath:
			_, _ = w.Write([]byte(`{"code":0,"data":{"nickname":"OAuthNick"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	pool, _ := account.NewPool(dir, nil)
	cp := upstream.NewClientPool()
	defer cp.Close()

	settings := &config.Settings{
		ProxySlots: map[string]config.ProxySlot{
			"slot-1": {ID: "slot-1", Name: "s1", URL: "", Enabled: false},
		},
	}
	bc := NewClient(cp, pool, func() *config.Settings { return settings }, dir)
	bc.SetEndpointOverrides(nil, func(string, string) (string, string) { return srv.URL, "www.workbuddy.ai" }, nil)

	started, err := bc.StartLogin(context.Background(), "intl", "CLI", "")
	if err != nil {
		t.Fatalf("StartLogin: %v", err)
	}
	if started["state"] != "st-123" || started["authUrl"] != "https://login.example/st-123" {
		t.Fatalf("unexpected StartLogin result: %+v", started)
	}

	// 1st poll -> pending
	p1, err := bc.PollLogin(context.Background(), "st-123")
	if err != nil || p1["status"] != "pending" {
		t.Fatalf("expected pending on first poll, got %+v err=%v", p1, err)
	}

	// 2nd poll via HandleCallback -> ok, saved atomically, pool reloaded
	p2, err := bc.HandleCallback(context.Background(), "st-123")
	if err != nil || p2["status"] != "ok" {
		t.Fatalf("expected ok on callback, got %+v err=%v", p2, err)
	}
	if pool.Get(testUID) == nil {
		t.Fatalf("pool did not reload newly logged-in account %s", testUID)
	}
	rawDoc, _, err := bc.ReadAccountFile(testUID)
	if err != nil || rawDoc["nickname"] != "OAuthNick" || rawDoc["refreshToken"] != "rt-999" {
		t.Fatalf("persisted oauth account mismatch: %+v err=%v", rawDoc, err)
	}

	// Start another and cancel it
	_, err = bc.StartLogin(context.Background(), "cn", "CLI", "")
	if err != nil {
		t.Fatalf("second StartLogin: %v", err)
	}
	if !bc.CancelLogin("st-123") {
		t.Fatalf("CancelLogin expected true")
	}
	if bc.CancelLogin("st-123") {
		t.Fatalf("second CancelLogin expected false")
	}

	// Abandoned logins older than LoginTTL are pruned on StartLogin/CancelLogin
	bc.loginMu.Lock()
	bc.logins["stale-1"] = &loginSession{Created: time.Now().Add(-LoginTTL - time.Minute)}
	bc.loginMu.Unlock()
	bc.CancelLogin("non-existent")
	bc.loginMu.Lock()
	_, staleStillPresent := bc.logins["stale-1"]
	bc.loginMu.Unlock()
	if staleStillPresent {
		t.Fatalf("expected stale login session to be pruned")
	}
}

func TestPickLoginProxyCyclicWrapAround(t *testing.T) {
	dir := t.TempDir()
	// 2 enabled slots already have 1 account each -> auto login must wrap back to slot-1, then slot-2!
	for i, slotID := range []string{"slot-1", "slot-2"} {
		uid := fmt.Sprintf("u%d", i+1)
		b, _ := json.Marshal(map[string]any{
			"uid": uid, "realm": "cn", "enabled": true, "accessToken": "tok", "proxySlot": slotID,
		})
		if err := os.WriteFile(filepath.Join(dir, uid+".json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pool, err := account.NewPool(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	settings := &config.Settings{
		ProxySlots: map[string]config.ProxySlot{
			"slot-1": {ID: "slot-1", URL: "http://127.0.0.1:17901", Enabled: true},
			"slot-2": {ID: "slot-2", URL: "http://127.0.0.1:17902", Enabled: true},
		},
	}
	bc := NewClient(upstream.NewClientPool(), pool, func() *config.Settings { return settings }, dir)

	s1, u1 := bc.pickLoginProxy(LoginSlotAuto)
	s2, u2 := bc.pickLoginProxy(LoginSlotAuto)
	if s1 != "slot-1" || u1 == "" {
		t.Fatalf("first wrap-around pick got (%q, %q), want slot-1", s1, u1)
	}
	if s2 != "slot-2" || u2 == "" {
		t.Fatalf("second wrap-around pick got (%q, %q), want slot-2", s2, u2)
	}
}
