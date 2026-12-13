package config

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"
)

func TestStoreSnapshotDefaultsAndCache(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir, "env-secret-1", "cn")

	snap1 := store.Snapshot()
	if snap1.DefaultRealm != "cn" {
		t.Fatalf("DefaultRealm = %q, want cn", snap1.DefaultRealm)
	}
	if snap1.HeaderTimeoutSec != DefaultHeaderTimeoutSec {
		t.Fatalf("HeaderTimeoutSec = %d, want %d", snap1.HeaderTimeoutSec, DefaultHeaderTimeoutSec)
	}
	if snap1.IdleTimeoutSec != DefaultIdleTimeoutSec {
		t.Fatalf("IdleTimeoutSec = %d, want %d", snap1.IdleTimeoutSec, DefaultIdleTimeoutSec)
	}
	if snap1.MaxPayloadBytes != DefaultMaxPayloadBytes {
		t.Fatalf("MaxPayloadBytes = %d, want %d", snap1.MaxPayloadBytes, DefaultMaxPayloadBytes)
	}
	if snap1.RestrictionHoldSec != DefaultRestrictionHoldSec {
		t.Fatalf("RestrictionHoldSec = %d, want %d", snap1.RestrictionHoldSec, DefaultRestrictionHoldSec)
	}
	if snap1.IdentityPrivateData != "auto" {
		t.Fatalf("IdentityPrivateData = %q, want auto", snap1.IdentityPrivateData)
	}
	if snap1.PromptMode != "passthrough" {
		t.Fatalf("PromptMode = %q, want passthrough", snap1.PromptMode)
	}
	if snap1.EnvAPIKey != "env-secret-1" {
		t.Fatalf("EnvAPIKey = %q, want env-secret-1", snap1.EnvAPIKey)
	}

	// Second Snapshot with no disk changes must return cached pointer.
	snap2 := store.Snapshot()
	if snap1 != snap2 {
		t.Fatalf("expected cached *Settings pointer on unchanged files")
	}

	// Write settings.json -> Snapshot must reload.
	settingsFile := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(settingsFile, []byte(`{"account_max_concurrent": 3}`), 0o600); err != nil {
		t.Fatal(err)
	}
	snap3 := store.Snapshot()
	if snap3 == snap2 {
		t.Fatalf("expected new *Settings pointer after writing settings.json")
	}
	if snap3.AccountMaxConcurrent != 3 {
		t.Fatalf("AccountMaxConcurrent = %d, want 3", snap3.AccountMaxConcurrent)
	}

	// Calling again without changes hits cache again.
	snap4 := store.Snapshot()
	if snap4 != snap3 {
		t.Fatalf("expected cached *Settings pointer after reload")
	}

	// Updating settings.json with different size/mtime triggers another reload.
	future := time.Now().Add(2 * time.Second)
	if err := os.WriteFile(settingsFile, []byte(`{"account_max_concurrent": 5, "egress_backoff_enabled": true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(settingsFile, future, future)

	snap5 := store.Snapshot()
	if snap5 == snap4 {
		t.Fatalf("expected reload after settings.json update")
	}
	if snap5.AccountMaxConcurrent != 5 || !snap5.EgressBackoffEnabled {
		t.Fatalf("unexpected reloaded values: %+v", snap5)
	}
}

func TestDeterministicMissingKeyID(t *testing.T) {
	dir := t.TempDir()
	keySecret := "sk-deterministic-test-key"
	raw := `{
		"api_keys": [
			{"name": "Alpha", "key": "` + keySecret + `", "realm": "CN"},
			{"id": "dup", "name": "First", "key": "sk-dup-1"},
			{"id": "dup", "name": "Second", "key": "sk-dup-2"},
			{"id": "dup-secret", "name": "IgnoredDupSecret", "key": "` + keySecret + `"}
		]
	}`
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	sum := sha256.Sum256([]byte(keySecret))
	wantID := hex.EncodeToString(sum[:])[:12]

	s1 := NewStore(dir, "", "intl").Snapshot()
	s2 := NewStore(dir, "", "intl").Snapshot()

	if len(s1.APIKeys) != 3 {
		t.Fatalf("len(APIKeys) = %d, want 3 (duplicate secret skipped)", len(s1.APIKeys))
	}
	if s1.APIKeys[0].ID != wantID {
		t.Fatalf("derived ID = %q, want %q", s1.APIKeys[0].ID, wantID)
	}
	if s1.APIKeys[0].ID != s2.APIKeys[0].ID {
		t.Fatalf("derived ID not stable across reloads: %q vs %q", s1.APIKeys[0].ID, s2.APIKeys[0].ID)
	}
	if s1.APIKeys[0].Realm != "cn" {
		t.Fatalf("Realm = %q, want cn", s1.APIKeys[0].Realm)
	}
	if s1.APIKeys[1].ID != "dup" || s1.APIKeys[2].ID != "dup-2" {
		t.Fatalf("deduped IDs = [%q, %q], want [dup, dup-2]", s1.APIKeys[1].ID, s1.APIKeys[2].ID)
	}
}

func TestAuthRequiredAndMatchAPIKey(t *testing.T) {
	// 1. Neither panel keys nor env key.
	sEmpty := &Settings{}
	if sEmpty.AuthRequired() {
		t.Fatalf("expected AuthRequired=false with no keys")
	}
	if _, ok := sEmpty.MatchAPIKey("anything"); ok {
		t.Fatalf("expected no match on empty settings")
	}

	// 2. Env key only.
	sEnv := &Settings{EnvAPIKey: "launcher-secret"}
	if !sEnv.AuthRequired() {
		t.Fatalf("expected AuthRequired=true with EnvAPIKey")
	}
	entry, ok := sEnv.MatchAPIKey("  launcher-secret  ")
	if !ok || entry == nil {
		t.Fatalf("expected EnvAPIKey match")
	}
	if entry.ID != "launcher" || entry.Name != "启动参数" || entry.Key != "launcher-secret" || !entry.Enabled {
		t.Fatalf("unexpected launcher entry: %+v", entry)
	}
	if _, ok := sEnv.MatchAPIKey("wrong"); ok {
		t.Fatalf("wrong key must not match")
	}

	// 3. Panel has active enabled non-deleted keys -> EnvAPIKey must NOT match!
	sPanel := &Settings{
		EnvAPIKey: "launcher-secret",
		APIKeys: []APIKeyEntry{
			{ID: "k-del", Name: "Deleted", Key: "sk-del", Enabled: true, DeletedAt: "2026/01/01 00:00"},
			{ID: "k-dis", Name: "Disabled", Key: "sk-dis", Enabled: false},
			{ID: "k-live", Name: "Live", Key: "sk-live", Realm: "cn", Models: []string{"claude-*"}, AllowedAccounts: []string{"u1"}, Enabled: true, ConcurrencyLimit: 2},
		},
	}
	if !sPanel.AuthRequired() {
		t.Fatalf("expected AuthRequired=true with active panel key")
	}
	if _, ok := sPanel.MatchAPIKey("launcher-secret"); ok {
		t.Fatalf("EnvAPIKey must not match when panel has active keys")
	}
	if _, ok := sPanel.MatchAPIKey("sk-del"); ok {
		t.Fatalf("deleted key must never match even if Enabled=true")
	}
	if _, ok := sPanel.MatchAPIKey("sk-dis"); ok {
		t.Fatalf("disabled key must not match")
	}
	matched, ok := sPanel.MatchAPIKey("sk-live")
	if !ok || matched.ID != "k-live" || matched.Realm != "cn" || matched.ConcurrencyLimit != 2 {
		t.Fatalf("unexpected matched panel key: %+v, ok=%v", matched, ok)
	}
	// Mutating returned entry must not mutate Settings.
	matched.Models[0] = "mutated"
	if sPanel.APIKeys[2].Models[0] != "claude-*" {
		t.Fatalf("MatchAPIKey returned shared slice")
	}

	// 4. Panel has ONLY disabled/deleted keys -> falls back to EnvAPIKey.
	sFallback := &Settings{
		EnvAPIKey: "launcher-secret",
		APIKeys: []APIKeyEntry{
			{ID: "k-del", Key: "sk-del", Enabled: false, DeletedAt: "2026/01/01"},
			{ID: "k-dis", Key: "sk-dis", Enabled: false},
		},
	}
	if !sFallback.AuthRequired() {
		t.Fatalf("expected AuthRequired=true via EnvAPIKey fallback")
	}
	if m, ok := sFallback.MatchAPIKey("launcher-secret"); !ok || m.ID != "launcher" {
		t.Fatalf("expected launcher fallback when no panel keys are enabled, got %+v, %v", m, ok)
	}

	// 5. AuthDisabled turns AuthRequired off.
	sDisabled := &Settings{
		AuthDisabled: true,
		EnvAPIKey:    "launcher-secret",
		APIKeys:      []APIKeyEntry{{ID: "k1", Key: "sk-1", Enabled: true}},
	}
	if sDisabled.AuthRequired() {
		t.Fatalf("expected AuthRequired=false when AuthDisabled=true")
	}
}

func TestLegacySingleAPIKey(t *testing.T) {
	dir := t.TempDir()
	raw := `{"api_key_set": true, "api_key": "sk-legacy-123"}`
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	snap := NewStore(dir, "env-ignored", "intl").Snapshot()
	if len(snap.APIKeys) != 1 || snap.APIKeys[0].ID != "legacy" {
		t.Fatalf("unexpected legacy keys: %+v", snap.APIKeys)
	}
	m, ok := snap.MatchAPIKey("sk-legacy-123")
	if !ok || m.ID != "legacy" {
		t.Fatalf("expected legacy key match, got %+v, %v", m, ok)
	}
	if _, ok := snap.MatchAPIKey("env-ignored"); ok {
		t.Fatalf("env key should not match when legacy panel key is active")
	}
}

func TestNormalizeProxyURL(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"   ", ""},
		{"http://", ""},
		{"http://1.2.3.4:8080", "http://1.2.3.4:8080"},
		{"HTTPS://proxy.example.com:8443", "https://proxy.example.com:8443"},
		{"socks5://127.0.0.1:1080", "socks5://127.0.0.1:1080"},
		{"socks5h://alice:pw@127.0.0.1:1080", "socks5h://alice:pw@127.0.0.1:1080"},
		{"1.2.3.4:8080:user:pass", "http://user:pass@1.2.3.4:8080"},
		{"socks5://1.2.3.4:1080:user:pass", "socks5://user:pass@1.2.3.4:1080"},
		{"socks5h://1.2.3.4:1080:user:pass", "socks5h://user:pass@1.2.3.4:1080"},
		{"http://1.2.3.4:8080:user:pass", "http://user:pass@1.2.3.4:8080"},
		{"user:pass@1.2.3.4:8080", "http://user:pass@1.2.3.4:8080"},
		{"1.2.3.4:8080", "http://1.2.3.4:8080"},
		{"socks://127.0.0.1:1080", "socks5://127.0.0.1:1080"},
		{"socks://1.2.3.4:1080:user:pa:ss", "socks5://user:pa:ss@1.2.3.4:1080"},
		{"socks5://[::1]:1080:user:pass", "socks5://user:pass@[::1]:1080"},
		{"socks5://127.0.0.1:1080/", "socks5://127.0.0.1:1080"},
	}
	for _, tc := range tests {
		if got := NormalizeProxyURL(tc.in); got != tc.want {
			t.Errorf("NormalizeProxyURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if got := NormalizeProxyURLWithDefaultScheme("1.2.3.4:1080:u:p", "socks5"); got != "socks5://u:p@1.2.3.4:1080" {
		t.Errorf("NormalizeProxyURLWithDefaultScheme socks5 = %q", got)
	}
	if got := NormalizeProxyURLWithDefaultScheme("http://1.2.3.4:8080", "socks5"); got != "http://1.2.3.4:8080" {
		t.Errorf("NormalizeProxyURLWithDefaultScheme explicit http = %q", got)
	}
}

func TestResolveProxy(t *testing.T) {
	s := &Settings{
		ProxySlots: map[string]ProxySlot{
			"slot-1": {ID: "slot-1", Name: "US", URL: "socks5://1.2.3.4:1080", Enabled: true},
			"slot-2": {ID: "slot-2", Name: "Off", URL: "http://9.9.9.9:8080", Enabled: false},
		},
	}

	if got := s.ResolveProxy("slot-1", "10.0.0.1:8080"); got != "socks5://1.2.3.4:1080" {
		t.Fatalf("enabled slot = %q, want socks5://1.2.3.4:1080", got)
	}
	if got := s.ResolveProxy("slot-2", "10.0.0.1:8080"); got != "" {
		t.Fatalf("disabled slot = %q, want empty", got)
	}
	if got := s.ResolveProxy("slot-missing", "10.0.0.1:8080"); got != "" {
		t.Fatalf("missing slot = %q, want empty", got)
	}
	if got := s.ResolveProxy("", "10.0.0.1:8080:u:p"); got != "http://u:p@10.0.0.1:8080" {
		t.Fatalf("empty slotID legacy fallback = %q, want http://u:p@10.0.0.1:8080", got)
	}
	if got := s.ResolveProxy("", ""); got != "" {
		t.Fatalf("empty slotID and empty legacy = %q, want empty", got)
	}
}

func TestSettingsFullLoadAndEnvOverrides(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "device.tok")
	if err := os.WriteFile(tokenFile, []byte("  file-device-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	promptFile := filepath.Join(dir, "custom.txt")
	if err := os.WriteFile(promptFile, []byte("prompt from file"), 0o600); err != nil {
		t.Fatal(err)
	}

	settingsJSON := `{
		"api_keys": [
			{
				"id": "k1",
				"name": "Key1",
				"key": "sk-1",
				"realm": "intl",
				"models": "GPT-5, claude-*\nGPT-5",
				"accounts": ["u1", "u2", "u1"],
				"max_concurrency": 4
			}
		],
		"proxy_slots": [
			{"id": "slot-2", "name": "Two", "url": "1.1.1.1:8080:a:b", "enabled": true},
			{"name": "Auto", "url": "socks5://2.2.2.2:1080", "enabled": false}
		],
		"model_aliases": [
			{"from": "Sonnet", "to": "claude-sonnet-4"},
			{"alias": "same", "target": "SAME"}
		],
		"account_max_concurrent": 2,
		"egress_backoff_enabled": true,
		"max_payload_mb": 32,
		"identity_versions": {"cli": "2.200.0", "unknown": "9.9.9"},
		"identity": {"private_data": "false"},
		"affinity_stable_key_enabled": true,
		"realm_fallback_enabled": true,
		"restriction_hold_seconds": 0,
		"upstream": {
			"header_timeout_seconds": 45,
			"idle_timeout_seconds": 90,
			"device_token_file": "` + filepath.ToSlash(tokenFile) + `"
		},
		"prompt": {
			"mode": "append",
			"file": "` + filepath.ToSlash(promptFile) + `"
		}
	}`
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(settingsJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "active_realm.json"), []byte(`{"realm": "cn"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("WB_MAX_PAYLOAD_BYTES", "1048576")
	t.Setenv("WB_DEVICE_TOKEN", "")
	snap := NewStore(dir, "", "intl").Snapshot()

	if snap.DefaultRealm != "cn" {
		t.Fatalf("DefaultRealm = %q, want cn from active_realm.json", snap.DefaultRealm)
	}
	if len(snap.APIKeys) != 1 {
		t.Fatalf("len(APIKeys) = %d, want 1", len(snap.APIKeys))
	}
	k := snap.APIKeys[0]
	if !reflect.DeepEqual(k.Models, []string{"gpt-5", "claude-*"}) {
		t.Fatalf("Models = %#v", k.Models)
	}
	if !reflect.DeepEqual(k.AllowedAccounts, []string{"u1", "u2"}) {
		t.Fatalf("AllowedAccounts = %#v", k.AllowedAccounts)
	}
	if k.ConcurrencyLimit != 4 {
		t.Fatalf("ConcurrencyLimit = %d, want 4", k.ConcurrencyLimit)
	}
	if snap.ProxySlots["slot-2"].URL != "http://a:b@1.1.1.1:8080" || !snap.ProxySlots["slot-2"].Enabled {
		t.Fatalf("slot-2 = %+v", snap.ProxySlots["slot-2"])
	}
	if snap.ProxySlots["slot-3"].URL != "socks5://2.2.2.2:1080" || snap.ProxySlots["slot-3"].Enabled {
		t.Fatalf("slot-3 = %+v", snap.ProxySlots["slot-3"])
	}
	if !reflect.DeepEqual(snap.ModelAliases, map[string]string{"sonnet": "claude-sonnet-4"}) {
		t.Fatalf("ModelAliases = %#v", snap.ModelAliases)
	}
	if snap.AccountMaxConcurrent != 2 || !snap.EgressBackoffEnabled || !snap.AffinityStableKey || !snap.CrossRealmFallback {
		t.Fatalf("bool/concurrency flags mismatch: %+v", snap)
	}
	// max_payload_mb in settings.json overrides WB_MAX_PAYLOAD_BYTES (matching wb_proxy.py).
	if snap.MaxPayloadBytes != 32*1024*1024 {
		t.Fatalf("MaxPayloadBytes = %d, want 32MB", snap.MaxPayloadBytes)
	}
	if !reflect.DeepEqual(snap.IdentityVersions, map[string]string{"cli": "2.200.0"}) {
		t.Fatalf("IdentityVersions = %#v", snap.IdentityVersions)
	}
	if snap.IdentityPrivateData != "false" {
		t.Fatalf("IdentityPrivateData = %q, want false", snap.IdentityPrivateData)
	}
	if snap.RestrictionHoldSec != 0 {
		t.Fatalf("RestrictionHoldSec = %d, want 0", snap.RestrictionHoldSec)
	}
	if snap.HeaderTimeoutSec != 45 || snap.IdleTimeoutSec != 90 {
		t.Fatalf("timeouts = (%d, %d), want (45, 90)", snap.HeaderTimeoutSec, snap.IdleTimeoutSec)
	}
	if snap.DeviceToken != "file-device-token" {
		t.Fatalf("DeviceToken = %q, want file-device-token", snap.DeviceToken)
	}
	if snap.PromptMode != "append" || snap.CustomPrompt != "prompt from file" {
		t.Fatalf("prompt = (%q, %q)", snap.PromptMode, snap.CustomPrompt)
	}

	// WB_DEVICE_TOKEN env var overrides settings file.
	t.Setenv("WB_DEVICE_TOKEN", "env-dt-override")
	snapEnv := NewStore(dir, "", "intl").Snapshot()
	if snapEnv.DeviceToken != "env-dt-override" {
		t.Fatalf("DeviceToken with env = %q, want env-dt-override", snapEnv.DeviceToken)
	}

	// When max_payload_mb is absent, WB_MAX_PAYLOAD_BYTES applies.
	dir2 := t.TempDir()
	t.Setenv("WB_MAX_PAYLOAD_BYTES", "2097152")
	t.Setenv("WB_RESTRICTION_HOLD_SECONDS", "600")
	snap2 := NewStore(dir2, "", "intl").Snapshot()
	if snap2.MaxPayloadBytes != 2097152 {
		t.Fatalf("MaxPayloadBytes from env = %d, want 2097152", snap2.MaxPayloadBytes)
	}
	if snap2.RestrictionHoldSec != 600 {
		t.Fatalf("RestrictionHoldSec from env = %d, want 600", snap2.RestrictionHoldSec)
	}
}

func TestStoreConcurrentSnapshot(t *testing.T) {
	dir := t.TempDir()
	settingsFile := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(settingsFile, []byte(`{"account_max_concurrent": 1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	store := NewStore(dir, "env-k", "intl")

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				snap := store.Snapshot()
				if snap == nil {
					t.Errorf("nil snapshot")
					return
				}
				_ = snap.AuthRequired()
			}
		}()
	}
	wg.Wait()
}
