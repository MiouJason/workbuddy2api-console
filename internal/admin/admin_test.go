package admin

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"workbuddy2api-go/internal/account"
	"workbuddy2api-go/internal/catalog"
	"workbuddy2api-go/internal/config"
	"workbuddy2api-go/internal/identity"
	"workbuddy2api-go/internal/logbus"
	"workbuddy2api-go/internal/panel"
)

func makeTestJWT(sub, iss string, exp int64) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payloadBytes, _ := json.Marshal(map[string]any{
		"sub": sub,
		"iss": iss,
		"exp": exp,
	})
	payload := base64.RawURLEncoding.EncodeToString(payloadBytes)
	return header + "." + payload + ".sig"
}

func decodeBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	dec := json.NewDecoder(bytes.NewReader(rec.Body.Bytes()))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("failed to decode response body %q: %v", rec.Body.String(), err)
	}
	return out
}

func doJSONReq(t *testing.T, handler http.HandlerFunc, method, target string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var rbody *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request body: %v", err)
		}
		rbody = bytes.NewReader(b)
	} else {
		rbody = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, target, rbody)
	req.RemoteAddr = "127.0.0.1:54321"
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}

func TestSettingsGetSaveRevealAndPreserveUnknownKeys(t *testing.T) {
	dir := t.TempDir()
	// Pre-populate settings.json with an unknown key that must survive saves.
	seed := map[string]any{
		"custom_future_field": map[string]any{"nested": "keep-me"},
		"default_realm":       "intl",
	}
	if err := writeJSONMapAtomic(dir, filepath.Join(dir, "settings.json"), seed); err != nil {
		t.Fatalf("seed settings.json: %v", err)
	}

	store := config.NewStore(dir, "", "intl")
	pool, err := account.NewPool(dir, nil)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	auth := panel.NewAuth(dir)
	bus := logbus.NewBus()
	changedCount := 0
	h := NewSettingsHandler(dir, store, pool, func() { changedCount++ }, WithPanelAuth(auth), WithLogBus(bus))

	// 1. GET /settings defaults
	rec := doJSONReq(t, h.HandleGetSettings, http.MethodGet, "/settings", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /settings status=%d body=%s", rec.Code, rec.Body.String())
	}
	got := decodeBody(t, rec)
	if got["default_realm"] != "intl" {
		t.Fatalf("expected default_realm=intl, got %v", got["default_realm"])
	}
	if got["ui_language"] != "zh" {
		t.Fatalf("expected ui_language=zh, got %v", got["ui_language"])
	}
	if got["pricing_enabled"] != true {
		t.Fatalf("expected pricing_enabled=true, got %v", got["pricing_enabled"])
	}
	if got["enable_anthropic_messages"] != false {
		t.Fatalf("expected enable_anthropic_messages=false, got %v", got["enable_anthropic_messages"])
	}

	// 2. POST /settings/save with API keys (empty IDs must receive deterministic sha256[:12] IDs)
	secret1 := "sk-workbuddy-alpha-123456"
	secret2 := "sk-workbuddy-beta-789012"
	expectedID1 := deterministicKeyID(secret1)
	expectedID2 := deterministicKeyID(secret2)

	savePayload := map[string]any{
		"api_keys": []any{
			map[string]any{"name": "Alpha", "key": secret1, "realm": "intl", "models": []string{"glm-5*"}, "concurrency_limit": 2},
			map[string]any{"name": "Beta", "key": secret2, "realm": "cn", "enabled": true},
		},
		"deleted_api_key_ids":        []string{},
		"ui_language":                "en",
		"account_max_concurrent":     3,
		"egress_backoff_enabled":     true,
		"affinity_stable_key_enabled": true,
		"realm_fallback_enabled":     true,
		"restriction_hold_seconds":   900,
		"max_payload_mb":             32,
		"enable_anthropic_messages":  true,
		"filter_models_by_key":       true,
		"models_only_available":      true,
		"auto_switch_product":        true,
		"log_db_enabled":             true,
		"update_check_enabled":       true,
		"keep_backups":               2,
		"accounts_collapsed":         true,
		"accounts_separate_tab":      true,
		"section_max_height":         800,
		"hidden_pages":               []string{"logs", "settings", "tasks"}, // "settings" must be dropped
		"model_aliases":              map[string]any{"fast": "deepseek-v4.1-flash"},
		"upstream":                   map[string]any{"header_timeout_seconds": 180},
		"prompt":                     map[string]any{"mode": "append", "text": "Be concise."},
		"media":                      map[string]any{"enabled": true, "realm": "cn", "video_concurrency": 4},
		"limits": map[string]any{
			"reserve_credits":   map[string]any{"global": 50, "cn": 10},
			"daily_token_limit": map[string]any{"global": 100000},
		},
	}
	rec = doJSONReq(t, h.HandleSaveSettings, http.MethodPost, "/settings/save", savePayload)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /settings/save status=%d body=%s", rec.Code, rec.Body.String())
	}
	if changedCount != 1 {
		t.Fatalf("expected onSettingsChanged called once, got %d", changedCount)
	}
	savedResp := decodeBody(t, rec)
	if savedResp["ui_language"] != "en" {
		t.Fatalf("expected ui_language=en, got %v", savedResp["ui_language"])
	}
	hp, _ := savedResp["hidden_pages"].([]any)
	for _, p := range hp {
		if p == "settings" {
			t.Fatalf("hidden_pages must never contain 'settings': %v", hp)
		}
	}

	// Verify unknown key survived on disk!
	onDisk, err := readJSONMapFile(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatalf("read settings.json: %v", err)
	}
	if custom, ok := onDisk["custom_future_field"].(map[string]any); !ok || custom["nested"] != "keep-me" {
		t.Fatalf("unknown key lost on save: %v", onDisk["custom_future_field"])
	}

	// Verify deterministic API key IDs and masking in GET /settings
	rec = doJSONReq(t, h.HandleGetSettings, http.MethodGet, "/settings", nil)
	view := decodeBody(t, rec)
	apiKeys, _ := view["api_keys"].([]any)
	if len(apiKeys) != 2 {
		t.Fatalf("expected 2 api_keys, got %d", len(apiKeys))
	}
	k0 := apiKeys[0].(map[string]any)
	k1 := apiKeys[1].(map[string]any)
	if k0["id"] != expectedID1 || k1["id"] != expectedID2 {
		t.Fatalf("expected deterministic IDs %s/%s, got %v/%v", expectedID1, expectedID2, k0["id"], k1["id"])
	}
	if strings.Contains(asString(k0["masked"]), secret1) {
		t.Fatalf("secret leaked in masked field: %v", k0["masked"])
	}

	// 3. Test reveal without auth -> 401
	rec = doJSONReq(t, h.HandleRevealKey, http.MethodGet, "/settings/reveal?id="+expectedID1, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without panel session, got %d", rec.Code)
	}

	// Reveal with valid panel session token (GET)
	tok, err := auth.CreateSessionToken()
	if err != nil {
		t.Fatalf("CreateSessionToken: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/settings/reveal?id="+expectedID1, nil)
	req.Header.Set("X-Panel-Token", tok)
	rec = httptest.NewRecorder()
	h.HandleRevealKey(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /settings/reveal status=%d body=%s", rec.Code, rec.Body.String())
	}
	rev := decodeBody(t, rec)
	if rev["key"] != secret1 {
		t.Fatalf("expected revealed key %q, got %v", secret1, rev["key"])
	}

	// Reveal via POST with panel_password
	rec = doJSONReq(t, h.HandleRevealKey, http.MethodPost, "/settings/reveal", map[string]any{
		"id":             expectedID2,
		"panel_password": panel.DefaultPanelPassword,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /settings/reveal status=%d body=%s", rec.Code, rec.Body.String())
	}
	rev2 := decodeBody(t, rec)
	if rev2["key"] != secret2 {
		t.Fatalf("expected revealed key %q, got %v", secret2, rev2["key"])
	}

	// 4. Test upsert with blank key (preserves existing secret & ID) + soft delete via delete_ids
	rec = doJSONReq(t, h.HandleSaveSettings, http.MethodPost, "/settings/save", map[string]any{
		"api_keys": []any{
			map[string]any{"id": expectedID1, "name": "Alpha Renamed", "key": ""},
		},
		"delete_ids": []string{expectedID2},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("upsert/delete status=%d body=%s", rec.Code, rec.Body.String())
	}
	afterDel := decodeBody(t, rec)
	liveKeys := afterDel["api_keys"].([]any)
	delKeys := afterDel["deleted_api_keys"].([]any)
	if len(liveKeys) != 1 || liveKeys[0].(map[string]any)["id"] != expectedID1 {
		t.Fatalf("expected 1 live key (%s), got %v", expectedID1, liveKeys)
	}
	if len(delKeys) != 1 || delKeys[0].(map[string]any)["id"] != expectedID2 {
		t.Fatalf("expected 1 soft-deleted key (%s), got %v", expectedID2, delKeys)
	}
	// Soft-deleted key must not reveal
	rec = doJSONReq(t, h.HandleRevealKey, http.MethodPost, "/settings/reveal", map[string]any{
		"id":             expectedID2,
		"panel_password": panel.DefaultPanelPassword,
	})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 revealing deleted key, got %d", rec.Code)
	}
}

func TestRestrictionHoldResetAndRealmSwitch(t *testing.T) {
	dir := t.TempDir()
	// Create two accounts so pool can trigger a 2-account restriction wave hold.
	for _, uid := range []string{"user-rest-1", "user-rest-2"} {
		accDoc := map[string]any{
			"uid":         uid,
			"realm":       "intl",
			"accessToken": makeTestJWT(uid, "https://www.workbuddy.ai", time.Now().Add(24*time.Hour).Unix()),
			"enabled":     true,
		}
		if err := writeJSONMapAtomic(dir, filepath.Join(dir, uid+".json"), accDoc); err != nil {
			t.Fatalf("write account: %v", err)
		}
	}
	store := config.NewStore(dir, "", "intl")
	pool, err := account.NewPool(dir, nil)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	h := NewSettingsHandler(dir, store, pool, nil)

	// Trigger 403 cooldown on one account: only that account cools 30m, realm hold stays 0.
	pool.NoteRestricted("user-rest-1", "11140 unusual activity", 1800)
	if pool.RestrictionHoldRemaining("intl") != 0 {
		t.Fatalf("expected no realm-wide restriction hold, got %v", pool.RestrictionHoldRemaining("intl"))
	}
	if pool.Get("user-rest-1").Ready("gpt-5", float64(time.Now().Unix())) {
		t.Fatalf("expected user-rest-1 cooled for 30m")
	}
	if !pool.Get("user-rest-2").Ready("gpt-5", float64(time.Now().Unix())) {
		t.Fatalf("expected user-rest-2 unaffected by user-rest-1 403")
	}

	// Verify GET /settings reports empty restriction_holds.
	rec := doJSONReq(t, h.HandleGetSettings, http.MethodGet, "/settings", nil)
	view := decodeBody(t, rec)
	holds, _ := view["restriction_holds"].(map[string]any)
	if len(holds) != 0 {
		t.Fatalf("expected empty restriction_holds, got %v", holds)
	}

	// Reset restriction hold via POST /settings/restriction/reset.
	rec = doJSONReq(t, h.HandleResetRestriction, http.MethodPost, "/settings/restriction/reset", map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatalf("reset status=%d body=%s", rec.Code, rec.Body.String())
	}
	if pool.RestrictionHoldRemaining("intl") != 0 {
		t.Fatalf("expected restriction hold cleared, still %v", pool.RestrictionHoldRemaining("intl"))
	}

	// Realm GET & POST switching
	rec = doJSONReq(t, h.HandleRealm, http.MethodGet, "/realm", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /realm status=%d", rec.Code)
	}
	rView := decodeBody(t, rec)
	if rView["current"] != "intl" {
		t.Fatalf("expected current=intl, got %v", rView["current"])
	}

	// Switch to cn
	rec = doJSONReq(t, h.HandleRealm, http.MethodPost, "/realm", map[string]any{"realm": "cn"})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /realm cn status=%d body=%s", rec.Code, rec.Body.String())
	}
	if store.Snapshot().DefaultRealm != "cn" {
		t.Fatalf("expected store DefaultRealm=cn, got %s", store.Snapshot().DefaultRealm)
	}

	// Reject codearts gracefully
	rec = doJSONReq(t, h.HandleRealm, http.MethodPost, "/realm", map[string]any{"realm": "codearts"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for codearts realm, got %d", rec.Code)
	}
}

func TestAccountsCRUDPhoneMaskImportExport(t *testing.T) {
	dir := t.TempDir()
	exp := time.Now().Add(48 * time.Hour).Unix()
	jwt1 := makeTestJWT("uid-alice-001", "https://www.workbuddy.ai", exp)
	jwt2 := makeTestJWT("uid-bob-002", "https://copilot.tencent.com", exp)

	acc1 := map[string]any{
		"uid":          "uid-alice-001",
		"realm":        "intl",
		"nickname":     "13812345678",
		"note":         "contact 13900001111",
		"accessToken":  jwt1,
		"refreshToken": "rt-alice",
		"expiresAt":    exp,
		"enabled":      true,
		"tasksEnabled": true,
		"product":      "workbuddy",
		"weight":       5,
		"credits":      map[string]any{"remain": 120.5},
		"lastCheckin":  "2026-11-19",
	}
	if err := writeJSONMapAtomic(dir, filepath.Join(dir, "uid-alice-001.json"), acc1); err != nil {
		t.Fatalf("write acc1: %v", err)
	}

	store := config.NewStore(dir, "", "intl")
	pool, err := account.NewPool(dir, func(slotID, legacy string) string {
		return store.Snapshot().ResolveProxy(slotID, legacy)
	})
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	crud := NewAccountsCRUD(dir, pool, store, nil).WithLogBus(logbus.NewBus())

	// 1. GET /accounts?realm=all -> verify phone masking + machineId + credits
	rec := doJSONReq(t, crud.HandleListAccounts, http.MethodGet, "/accounts?realm=all", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /accounts status=%d body=%s", rec.Code, rec.Body.String())
	}
	listResp := decodeBody(t, rec)
	accs := listResp["accounts"].([]any)
	if len(accs) != 1 {
		t.Fatalf("expected 1 account, got %d", len(accs))
	}
	a0 := accs[0].(map[string]any)
	if a0["nickname"] != "138****5678" {
		t.Fatalf("expected masked phone nickname 138****5678, got %v", a0["nickname"])
	}
	if a0["note"] != "contact 139****1111" {
		t.Fatalf("expected masked phone in note, got %v", a0["note"])
	}
	if a0["machineId"] != identity.DeriveID("uid-alice-001", "machine") {
		t.Fatalf("unexpected machineId: %v", a0["machineId"])
	}
	if a0["ready"] != true {
		t.Fatalf("expected ready=true, got %v", a0["ready"])
	}
	if a0["lastCheckin"] != "2026-11-19" {
		t.Fatalf("expected lastCheckin preserved, got %v", a0["lastCheckin"])
	}

	// 2. POST /accounts/set -> update weight, note, disabledModels, product, enabled
	rec = doJSONReq(t, crud.HandleSetAccount, http.MethodPost, "/accounts/set", map[string]any{
		"uid":            "uid-alice-001",
		"weight":         10,
		"note":           "vip",
		"disabledModels": []string{"claude-opus-4"},
		"product":        "cli",
		"proxy":          "127.0.0.1:7890",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /accounts/set status=%d body=%s", rec.Code, rec.Body.String())
	}
	setResp := decodeBody(t, rec)
	updated := setResp["account"].(map[string]any)
	if updated["product"] != "cli" || updated["note"] != "vip" {
		t.Fatalf("unexpected updated account: %v", updated)
	}
	if updated["proxy"] != "http://127.0.0.1:7890" {
		t.Fatalf("expected normalized proxy, got %v", updated["proxy"])
	}

	// 3. POST /accounts/import (dryRun then real import)
	importDoc := map[string]any{
		"accounts": []any{
			map[string]any{
				"uid":         "uid-bob-002",
				"nickname":    "18699998888",
				"accessToken": jwt2,
				"realm":       "cn",
			},
			map[string]any{
				"uid":         "uid-alice-001",
				"accessToken": jwt1,
			},
		},
		"dryRun":    true,
		"overwrite": false,
	}
	rec = doJSONReq(t, crud.HandleImportAccounts, http.MethodPost, "/accounts/import", importDoc)
	if rec.Code != http.StatusOK {
		t.Fatalf("dryRun import status=%d body=%s", rec.Code, rec.Body.String())
	}
	dryRes := decodeBody(t, rec)["result"].(map[string]any)
	if len(dryRes["added"].([]any)) != 1 || len(dryRes["skipped"].([]any)) != 1 {
		t.Fatalf("unexpected dryRun result: %v", dryRes)
	}
	// Pool must still have only 1 account after dryRun.
	if pool.TotalAccounts("") != 1 {
		t.Fatalf("dryRun modified pool: total=%d", pool.TotalAccounts(""))
	}

	// Real import
	importDoc["dryRun"] = false
	rec = doJSONReq(t, crud.HandleImportAccounts, http.MethodPost, "/accounts/import", importDoc)
	if rec.Code != http.StatusOK {
		t.Fatalf("real import status=%d body=%s", rec.Code, rec.Body.String())
	}
	if pool.TotalAccounts("") != 2 {
		t.Fatalf("expected 2 accounts after import, got %d", pool.TotalAccounts(""))
	}

	// 4. POST /accounts/set-all (disable cn only)
	rec = doJSONReq(t, crud.HandleSetAll, http.MethodPost, "/accounts/set-all", map[string]any{
		"enabled": false,
		"realm":   "cn",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("set-all status=%d body=%s", rec.Code, rec.Body.String())
	}
	if pool.Get("uid-bob-002").ViewSnapshot().Enabled {
		t.Fatalf("expected cn account disabled")
	}
	if !pool.Get("uid-alice-001").ViewSnapshot().Enabled {
		t.Fatalf("expected intl account still enabled")
	}

	// 5. POST /accounts/product (bulk switch all to vscode)
	rec = doJSONReq(t, crud.HandleSetProduct, http.MethodPost, "/accounts/product", map[string]any{
		"product": "vscode",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("set-product status=%d body=%s", rec.Code, rec.Body.String())
	}
	if pool.Get("uid-alice-001").ViewSnapshot().Product != "vscode" ||
		pool.Get("uid-bob-002").ViewSnapshot().Product != "vscode" {
		t.Fatalf("expected all accounts switched to vscode")
	}

	// 6. GET /accounts/export (verify phone masking and secrets toggle)
	rec = doJSONReq(t, crud.HandleExportAccounts, http.MethodGet, "/accounts/export?secrets=0", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("export status=%d body=%s", rec.Code, rec.Body.String())
	}
	expDoc := decodeBody(t, rec)
	expAccs := expDoc["accounts"].([]any)
	if len(expAccs) != 2 {
		t.Fatalf("expected 2 exported accounts, got %d", len(expAccs))
	}
	for _, rawRow := range expAccs {
		row := rawRow.(map[string]any)
		if _, hasTok := row["accessToken"]; hasTok {
			t.Fatalf("secrets=0 should omit accessToken")
		}
		if row["uid"] == "uid-bob-002" && row["nickname"] != "186****8888" {
			t.Fatalf("expected masked phone in export, got %v", row["nickname"])
		}
	}

	// 7. POST /accounts/delete
	rec = doJSONReq(t, crud.HandleDeleteAccount, http.MethodPost, "/accounts/delete", map[string]any{
		"uid": "uid-bob-002",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", rec.Code, rec.Body.String())
	}
	if pool.Get("uid-bob-002") != nil {
		t.Fatalf("expected uid-bob-002 removed from pool")
	}
	if _, err := os.Stat(filepath.Join(dir, "uid-bob-002.json")); !os.IsNotExist(err) {
		t.Fatalf("expected uid-bob-002.json removed from disk")
	}
}

func TestMiscAgentsUpdatesConsoleAndCodeartsStubs(t *testing.T) {
	dir := t.TempDir()
	store := config.NewStore(dir, "", "intl")
	cat := catalog.NewManager(dir)
	bus := logbus.NewBus()
	m := NewMiscHandler(dir, store, cat, bus)

	// Agents available (loopback -> true, proxied -> false)
	rec := doJSONReq(t, m.HandleAgentsAvailable, http.MethodGet, "/agents/available", nil)
	if rec.Code != http.StatusOK || decodeBody(t, rec)["enabled"] != true {
		t.Fatalf("expected loopback agents/available enabled=true, got %d %s", rec.Code, rec.Body.String())
	}
	reqRemote := httptest.NewRequest(http.MethodGet, "/agents/available", nil)
	reqRemote.RemoteAddr = "10.0.0.5:1234"
	recRemote := httptest.NewRecorder()
	m.HandleAgentsAvailable(recRemote, reqRemote)
	if decodeBody(t, recRemote)["enabled"] != false {
		t.Fatalf("expected remote agents/available enabled=false")
	}

	// Agents model selection GET/POST
	rec = doJSONReq(t, m.HandleAgentsModelSelection, http.MethodGet, "/agents/model-selection", nil)
	if decodeBody(t, rec)["configured"] != false {
		t.Fatalf("expected unconfigured initially")
	}
	rec = doJSONReq(t, m.HandleAgentsModelSelection, http.MethodPost, "/agents/model-selection", map[string]any{
		"models": []string{"claude-sonnet-4", "glm-5", "claude-sonnet-4"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /agents/model-selection status=%d body=%s", rec.Code, rec.Body.String())
	}
	sel := decodeBody(t, rec)["selected_models"].([]any)
	if len(sel) != 2 {
		t.Fatalf("expected deduplicated 2 models, got %v", sel)
	}

	// GET /agents overview
	rec = doJSONReq(t, m.HandleAgentsOverview, http.MethodGet, "/agents", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /agents status=%d body=%s", rec.Code, rec.Body.String())
	}
	ov := decodeBody(t, rec)
	if ov["models_configured"] != true {
		t.Fatalf("expected models_configured=true, got %v", ov["models_configured"])
	}

	// Updates endpoints
	rec = doJSONReq(t, m.HandleGetUpdates, http.MethodGet, "/updates", nil)
	if rec.Code != http.StatusOK || decodeBody(t, rec)["current_version"] != GatewayVersion {
		t.Fatalf("unexpected /updates: %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSONReq(t, m.HandleGetUpdateBackups, http.MethodGet, "/updates/backups", nil)
	if rec.Code != http.StatusOK || decodeBody(t, rec)["rollback_enabled"] != false {
		t.Fatalf("unexpected /updates/backups: %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSONReq(t, m.HandleCheckUpdates, http.MethodPost, "/updates/check", map[string]any{})
	if rec.Code != http.StatusOK || decodeBody(t, rec)["ok"] != true {
		t.Fatalf("unexpected /updates/check: %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSONReq(t, m.HandleInstallUpdate, http.MethodPost, "/updates/install", map[string]any{})
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on /updates/install, got %d", rec.Code)
	}
	rec = doJSONReq(t, m.HandleRollbackUpdate, http.MethodPost, "/updates/rollback", map[string]any{"version": "1.0.0"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on /updates/rollback, got %d", rec.Code)
	}

	// Console endpoints
	rec = doJSONReq(t, m.HandleConsoleState, http.MethodGet, "/console/state", nil)
	if rec.Code != http.StatusOK || decodeBody(t, rec)["mode"] != "web" {
		t.Fatalf("unexpected /console/state: %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSONReq(t, m.HandleConsoleToggle, http.MethodPost, "/console/toggle", map[string]any{})
	if rec.Code != http.StatusOK || decodeBody(t, rec)["url"] != "/dashboard?tab=logs" {
		t.Fatalf("unexpected /console/toggle: %d %s", rec.Code, rec.Body.String())
	}

	// CodeArts disabled stub
	rec = doJSONReq(t, m.HandleCodeartsStub, http.MethodGet, "/codearts/overview", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected /codearts/overview: %d", rec.Code)
	}
	ca := decodeBody(t, rec)
	if ca["configured"] != false || ca["message"] != "CodeArts disabled in Go build" {
		t.Fatalf("unexpected codearts stub payload: %v", ca)
	}
}

func TestHandleAssignSlotsCyclicRoundRobin(t *testing.T) {
	dir := t.TempDir()
	// 3 enabled slots + 1 disabled slot
	settingsDoc := map[string]any{
		"proxy_slots": []map[string]any{
			{"id": "slot-1", "url": "http://127.0.0.1:10001", "enabled": true},
			{"id": "slot-2", "url": "http://127.0.0.1:10002", "enabled": true},
			{"id": "slot-3", "url": "http://127.0.0.1:10003", "enabled": true},
			{"id": "slot-4", "url": "http://127.0.0.1:10004", "enabled": false},
		},
	}
	if err := writeJSONMapAtomic(dir, filepath.Join(dir, "settings.json"), settingsDoc); err != nil {
		t.Fatal(err)
	}
	// 7 enabled CN accounts (a1 already bound to slot-1, a2..a7 unbound)
	for i := 1; i <= 7; i++ {
		uid := fmt.Sprintf("a%d", i)
		doc := map[string]any{
			"uid":         uid,
			"realm":       "cn",
			"enabled":     true,
			"accessToken": "tok-" + uid,
		}
		if i == 1 {
			doc["proxySlot"] = "slot-1"
		}
		if err := writeJSONMapAtomic(dir, filepath.Join(dir, uid+".json"), doc); err != nil {
			t.Fatal(err)
		}
	}
	store := config.NewStore(dir, "", "cn")
	pool, err := account.NewPool(dir, func(slotID, legacy string) string {
		return store.Snapshot().ResolveProxy(slotID, legacy)
	})
	if err != nil {
		t.Fatal(err)
	}
	crud := NewAccountsCRUD(dir, pool, store, nil)

	// Incremental assign: fills slot-2, slot-3 (completing round 1), then wraps slot-1, slot-2, slot-3 (round 2), then slot-1 (round 3)
	rec := doJSONReq(t, crud.HandleAssignSlots, http.MethodPost, "/accounts/assign-slots", map[string]any{"realm": "cn"})
	if rec.Code != http.StatusOK {
		t.Fatalf("assign-slots status=%d body=%s", rec.Code, rec.Body.String())
	}
	want := map[string]string{
		"a1": "slot-1",
		"a2": "slot-2",
		"a3": "slot-3",
		"a4": "slot-1",
		"a5": "slot-2",
		"a6": "slot-3",
		"a7": "slot-1",
	}
	for uid, wantSlot := range want {
		got := pool.Get(uid).Snapshot().ProxySlot
		if got != wantSlot {
			t.Fatalf("incremental uid=%s got %q want %q", uid, got, wantSlot)
		}
	}

	// Rebalance=true reassigns all 7 cleanly from slot-1 -> slot-2 -> slot-3 -> slot-1 ...
	rec2 := doJSONReq(t, crud.HandleAssignSlots, http.MethodPost, "/accounts/assign-slots", map[string]any{"realm": "cn", "rebalance": true})
	if rec2.Code != http.StatusOK {
		t.Fatalf("rebalance status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	for uid, wantSlot := range want {
		got := pool.Get(uid).Snapshot().ProxySlot
		if got != wantSlot {
			t.Fatalf("rebalance uid=%s got %q want %q", uid, got, wantSlot)
		}
	}
}

func TestHandleImportFileJSONAndZip(t *testing.T) {
	dir := t.TempDir()
	settingsDoc := map[string]any{
		"proxy_slots": []map[string]any{
			{"id": "slot-1", "url": "http://127.0.0.1:10001", "enabled": true},
			{"id": "slot-2", "url": "http://127.0.0.1:10002", "enabled": true},
		},
	}
	if err := writeJSONMapAtomic(dir, filepath.Join(dir, "settings.json"), settingsDoc); err != nil {
		t.Fatal(err)
	}
	store := config.NewStore(dir, "", "cn")
	pool, err := account.NewPool(dir, func(slotID, legacy string) string {
		return store.Snapshot().ResolveProxy(slotID, legacy)
	})
	if err != nil {
		t.Fatal(err)
	}
	crud := NewAccountsCRUD(dir, pool, store, nil)

	expSec := time.Now().Add(48 * time.Hour).Unix()
	makeSnakeJSON := func(uid, nick string) []byte {
		tok := makeTestJWT(uid, "https://copilot.tencent.com", expSec)
		b, _ := json.Marshal([]map[string]any{{
			"uid":           uid,
			"nickname":      nick,
			"access_token":  tok,
			"refresh_token": "rt-" + uid,
			"token_type":    "Bearer",
			"expires_at":    expSec * 1000, // milliseconds, matching user's 62.rar / 20.rar format
			"domain":        "www.codebuddy.cn",
		}})
		return b
	}

	postMultipart := func(fileName string, content []byte, dryRun, autoProxy string) *httptest.ResponseRecorder {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fw, err := mw.CreateFormFile("files", fileName)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fw.Write(content)
		_ = mw.WriteField("dryRun", dryRun)
		_ = mw.WriteField("autoAssignProxy", autoProxy)
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/accounts/import/file", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rec := httptest.NewRecorder()
		crud.HandleImportFile(rec, req)
		return rec
	}

	// 1. Direct .json file (single-element snake_case array with ms expires_at)
	rec := postMultipart("165xxxx0001_u1.json", makeSnakeJSON("imp-u1", "165****0001"), "0", "1")
	if rec.Code != http.StatusOK {
		t.Fatalf("json import status=%d body=%s", rec.Code, rec.Body.String())
	}
	acc1 := pool.Get("imp-u1")
	if acc1 == nil {
		t.Fatalf("imp-u1 not loaded into pool")
	}
	snap1 := acc1.Snapshot()
	if snap1.Realm != "cn" || snap1.ProxySlot != "slot-1" {
		t.Fatalf("unexpected imp-u1 snapshot: realm=%q slot=%q", snap1.Realm, snap1.ProxySlot)
	}
	if int64(acc1.ViewSnapshot().ExpiresAt) != expSec {
		t.Fatalf("expires_at ms not converted to seconds: got %.0f want %d", acc1.ViewSnapshot().ExpiresAt, expSec)
	}

	// 2. .zip archive with 2 nested JSONs + __MACOSX junk + dryRun then commit
	var zbuf bytes.Buffer
	zw := zip.NewWriter(&zbuf)
	for _, item := range []struct {
		name string
		data []byte
	}{
		{"sub/u2.json", makeSnakeJSON("imp-u2", "165****0002")},
		{"sub/u3.json", makeSnakeJSON("imp-u3", "165****0003")},
		{"__MACOSX/._u2.json", []byte("garbage")},
	} {
		w, _ := zw.Create(item.name)
		_, _ = w.Write(item.data)
	}
	_ = zw.Close()

	recDry := postMultipart("batch.zip", zbuf.Bytes(), "1", "1")
	if recDry.Code != http.StatusOK {
		t.Fatalf("zip dryRun status=%d body=%s", recDry.Code, recDry.Body.String())
	}
	if pool.Get("imp-u2") != nil {
		t.Fatalf("dryRun must not write imp-u2 to disk")
	}

	recZip := postMultipart("batch.zip", zbuf.Bytes(), "0", "1")
	if recZip.Code != http.StatusOK {
		t.Fatalf("zip commit status=%d body=%s", recZip.Code, recZip.Body.String())
	}
	if pool.Get("imp-u2") == nil || pool.Get("imp-u3") == nil {
		t.Fatalf("expected imp-u2 and imp-u3 loaded after zip import")
	}
	// Cyclic proxy slots: imp-u1 -> slot-1, imp-u2 -> slot-2, imp-u3 -> slot-1
	if pool.Get("imp-u2").Snapshot().ProxySlot != "slot-2" || pool.Get("imp-u3").Snapshot().ProxySlot != "slot-1" {
		t.Fatalf("unexpected cyclic proxy slots: u2=%q u3=%q",
			pool.Get("imp-u2").Snapshot().ProxySlot, pool.Get("imp-u3").Snapshot().ProxySlot)
	}
}

func TestHandleCleanupDead(t *testing.T) {
	dir := t.TempDir()
	_ = writeJSONMapAtomic(dir, filepath.Join(dir, "alive.json"), map[string]any{
		"uid": "alive", "realm": "cn", "enabled": true, "accessToken": "tok-alive",
	})
	_ = writeJSONMapAtomic(dir, filepath.Join(dir, "dead.json"), map[string]any{
		"uid": "dead", "realm": "cn", "enabled": false, "tokenExpired": true, "accessToken": "tok-dead",
	})
	store := config.NewStore(dir, "", "cn")
	pool, err := account.NewPool(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	crud := NewAccountsCRUD(dir, pool, store, nil)

	recDry := doJSONReq(t, crud.HandleCleanupDead, http.MethodPost, "/accounts/cleanup-dead", map[string]any{
		"scope": "revoked", "action": "delete", "realm": "cn", "dryRun": true,
	})
	if recDry.Code != http.StatusOK || fmt.Sprint(decodeBody(t, recDry)["count"]) != "1" {
		t.Fatalf("unexpected dryRun: %d %s", recDry.Code, recDry.Body.String())
	}
	if pool.Get("dead") == nil {
		t.Fatalf("dryRun must not delete dead account")
	}

	recDel := doJSONReq(t, crud.HandleCleanupDead, http.MethodPost, "/accounts/cleanup-dead", map[string]any{
		"scope": "revoked", "action": "delete", "realm": "cn", "dryRun": false,
	})
	if recDel.Code != http.StatusOK || fmt.Sprint(decodeBody(t, recDel)["count"]) != "1" {
		t.Fatalf("unexpected delete: %d %s", recDel.Code, recDel.Body.String())
	}
	if pool.Get("dead") != nil || pool.Get("alive") == nil {
		t.Fatalf("expected dead deleted and alive kept")
	}
}

func TestHandleBatchDelete(t *testing.T) {
	dir := t.TempDir()
	for _, uid := range []string{"u1", "u2", "u3"} {
		_ = writeJSONMapAtomic(dir, filepath.Join(dir, uid+".json"), map[string]any{
			"uid": uid, "realm": "cn", "enabled": true, "accessToken": "tok-" + uid,
		})
	}
	store := config.NewStore(dir, "", "cn")
	pool, err := account.NewPool(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	crud := NewAccountsCRUD(dir, pool, store, nil)
	rec := doJSONReq(t, crud.HandleBatchDelete, http.MethodPost, "/accounts/batch-delete", map[string]any{
		"uids": []string{"u1", "u3"},
	})
	if rec.Code != http.StatusOK || fmt.Sprint(decodeBody(t, rec)["deleted"]) != "2" {
		t.Fatalf("unexpected batch-delete response: %d %s", rec.Code, rec.Body.String())
	}
	if pool.Get("u1") != nil || pool.Get("u3") != nil || pool.Get("u2") == nil {
		t.Fatalf("expected u1 & u3 removed and u2 remaining")
	}
}
