package config

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DefaultHeaderTimeoutSec   = 120
	DefaultIdleTimeoutSec     = 300
	DefaultMaxPayloadBytes    = int64(16 * 1024 * 1024)
	DefaultRestrictionHoldSec = 1800

	maxAccountConcurrent  = 200
	maxPayloadMBMin       = 1
	maxPayloadMBMax       = 256
	keyAccountsMax        = 200
	keyAccountMaxLen      = 128
	deviceTokenMaxBytes   = 1024
	promptFileMaxBytes    = 64 * 1024
	identityVersionMaxLen = 64
)

var (
	slotIDRe          = regexp.MustCompile(`^slot-(\d+)$`)
	identityVersionRe = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._-]{0,63}$`)
	splitListRe       = regexp.MustCompile(`[,;\n]`)

	validRealms = map[string]bool{
		"":         true,
		"intl":     true,
		"cn":       true,
		"codearts": true,
	}

	identityVersionKeys = []string{
		"desktop_intl",
		"desktop_cn",
		"desktop_cli",
		"vscode_product",
		"vscode_ide",
		"cli",
		"sdk",
		"node",
	}
)

// APIKeyEntry represents a normalized panel or launcher API key entry.
type APIKeyEntry struct {
	ID               string
	Name             string
	Key              string
	Realm            string
	Models           []string
	AllowedAccounts  []string
	Enabled          bool
	ConcurrencyLimit int
	DeletedAt        string
}

// ProxySlot represents a named reusable outbound proxy configuration.
type ProxySlot struct {
	ID      string
	Name    string
	URL     string
	Enabled bool
}

// Settings is an immutable snapshot of gateway runtime settings parsed from
// accounts/settings.json and environment overrides.
type Settings struct {
	DefaultRealm         string
	APIKeys              []APIKeyEntry
	EnvAPIKey            string
	AuthDisabled         bool
	ProxySlots           map[string]ProxySlot
	ModelAliases         map[string]string
	AccountMaxConcurrent int
	EgressBackoffEnabled bool
	HeaderTimeoutSec     int
	IdleTimeoutSec       int
	MaxPayloadBytes      int64
	IdentityVersions     map[string]string
	IdentityPrivateData  string
	AffinityStableKey    bool
	CrossRealmFallback   bool
	RestrictionHoldSec   int
	PromptMode               string
	CustomPrompt             string
	DeviceToken              string
	RemainingPriorityEnabled bool
	ExpiringWindowDays       int
	CheckinDelayMinSec       float64
	CheckinDelayMaxSec       float64
	CheckinJitterMinutes     int
	ModelReasoningEfforts    map[string]ModelReasoningEffortRule
	ImageFormatPolicy        string
	ReserveCredits           int
	CreditsRefreshMinutes    float64
	CreditsRefreshAfterChat  bool
	SettingsParseError       string
}

// ModelReasoningEffortRule configures default or forced reasoning_effort per model (v2.5.1).
type ModelReasoningEffortRule struct {
	Effort string `json:"effort"`
	Force  bool   `json:"force"`
}

type fileFingerprint struct {
	exists    bool
	mtimeNano int64
	size      int64
}

// Store caches parsed Settings from accounts/settings.json keyed by (mtime, size).
type Store struct {
	accountsDir  string
	envAPIKey    string
	defaultRealm string

	mu           sync.RWMutex
	loaded       bool
	settingsStat   fileFingerprint
	realmStat      fileFingerprint
	corruptBacked  fileFingerprint
	cached         *Settings
}

// ParseError returns any JSON parse error observed while loading settings.json.
func (s *Store) ParseError() string {
	if s == nil {
		return ""
	}
	return s.Snapshot().SettingsParseError
}

// NewStore creates a Store backed by accountsDir/settings.json.
func NewStore(accountsDir, envAPIKey, defaultRealm string) *Store {
	realm := strings.ToLower(strings.TrimSpace(defaultRealm))
	if realm != "intl" && realm != "cn" && realm != "codearts" {
		realm = "intl"
	}
	return &Store{
		accountsDir:  accountsDir,
		envAPIKey:    strings.TrimSpace(envAPIKey),
		defaultRealm: realm,
	}
}

func statFingerprint(path string) fileFingerprint {
	if path == "" {
		return fileFingerprint{}
	}
	info, err := os.Stat(path)
	if err != nil {
		return fileFingerprint{}
	}
	return fileFingerprint{
		exists:    true,
		mtimeNano: info.ModTime().UnixNano(),
		size:      info.Size(),
	}
}

// Invalidate clears the cached snapshot so the next Snapshot() call reloads from disk.
func (s *Store) Invalidate() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.loaded = false
	s.cached = nil
	s.settingsStat = fileFingerprint{}
	s.realmStat = fileFingerprint{}
	s.mu.Unlock()
}

// Snapshot returns an immutable *Settings snapshot, reloading only when
// accounts/settings.json (or accounts/active_realm.json) changes (mtime, size).
func (s *Store) Snapshot() *Settings {
	var settingsPath, realmPath string
	if s.accountsDir != "" {
		settingsPath = filepath.Join(s.accountsDir, "settings.json")
		realmPath = filepath.Join(s.accountsDir, "active_realm.json")
	}

	curSettings := statFingerprint(settingsPath)
	curRealm := statFingerprint(realmPath)

	s.mu.RLock()
	if s.loaded && s.settingsStat == curSettings && s.realmStat == curRealm && s.cached != nil {
		snap := s.cached
		s.mu.RUnlock()
		return snap
	}
	s.mu.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	// Re-check under write lock in case another goroutine already reloaded.
	curSettings = statFingerprint(settingsPath)
	curRealm = statFingerprint(realmPath)
	if s.loaded && s.settingsStat == curSettings && s.realmStat == curRealm && s.cached != nil {
		return s.cached
	}

	snap := s.load(settingsPath, realmPath)
	s.settingsStat = curSettings
	s.realmStat = curRealm
	s.cached = snap
	s.loaded = true
	return snap
}

func (s *Store) load(settingsPath, realmPath string) *Settings {
	cfg := &Settings{
		DefaultRealm:        s.defaultRealm,
		EnvAPIKey:           s.envAPIKey,
		ProxySlots:          make(map[string]ProxySlot),
		ModelAliases:        make(map[string]string),
		HeaderTimeoutSec:    DefaultHeaderTimeoutSec,
		IdleTimeoutSec:      DefaultIdleTimeoutSec,
		MaxPayloadBytes:     envMaxPayloadBytes(),
		IdentityVersions:    make(map[string]string),
		IdentityPrivateData: "auto",
		RestrictionHoldSec:       envRestrictionHoldSec(),
		PromptMode:               "passthrough",
		RemainingPriorityEnabled: true,
		ExpiringWindowDays:       7,
		CheckinDelayMinSec:       3.0,
		CheckinDelayMaxSec:       8.0,
		CheckinJitterMinutes:     0,
		ModelReasoningEfforts:    make(map[string]ModelReasoningEffortRule),
		ImageFormatPolicy:        resolveImageFormatPolicy(""),
		ReserveCredits:           0,
		CreditsRefreshMinutes:    5.0,
		CreditsRefreshAfterChat:  true,
	}

	var raw map[string]json.RawMessage
	if settingsPath != "" {
		if data, err := os.ReadFile(settingsPath); err == nil {
			trimmed := bytes.TrimSpace(bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF}))
			if len(trimmed) > 0 {
				if uerr := json.Unmarshal(trimmed, &raw); uerr != nil || raw == nil {
					if uerr != nil {
						cfg.SettingsParseError = uerr.Error()
					} else {
						cfg.SettingsParseError = "settings.json top-level value must be a JSON object"
					}
					raw = nil
					s.backupCorruptLocked(settingsPath, data)
				}
			}
		}
	}

	if raw != nil {
		if r := parseString(raw["default_realm"]); r != "" {
			rl := strings.ToLower(strings.TrimSpace(r))
			if rl == "intl" || rl == "cn" || rl == "codearts" {
				cfg.DefaultRealm = rl
			}
		}

		cfg.AuthDisabled = parseStrictBool(raw["auth_disabled"])
		cfg.APIKeys = parseAPIKeys(raw)
		cfg.ProxySlots = parseProxySlots(raw["proxy_slots"])
		cfg.ModelAliases = parseModelAliases(raw["model_aliases"])

		if n, ok := parseStrictInt(raw["account_max_concurrent"]); ok && n >= 0 && n <= maxAccountConcurrent {
			cfg.AccountMaxConcurrent = n
		}

		cfg.EgressBackoffEnabled = parseStrictBool(raw["egress_backoff_enabled"])
		cfg.AffinityStableKey = parseStrictBool(raw["affinity_stable_key_enabled"])
		cfg.CrossRealmFallback = parseStrictBool(raw["realm_fallback_enabled"])

		if mb, ok := parseStrictInt(raw["max_payload_mb"]); ok && mb >= maxPayloadMBMin && mb <= maxPayloadMBMax {
			cfg.MaxPayloadBytes = int64(mb) * 1024 * 1024
		}

		if hold, ok := parseNonNegNumberAsInt(raw["restriction_hold_seconds"]); ok {
			cfg.RestrictionHoldSec = hold
		}

		cfg.IdentityVersions = parseIdentityVersions(raw["identity_versions"])
		cfg.IdentityPrivateData = parseIdentityPrivateData(raw["identity"])

		parseUpstreamConfig(raw["upstream"], cfg)
		parsePromptConfig(raw["prompt"], cfg)
		parseCheckinAndV26Config(raw, cfg)

		if _, exists := raw["remaining_priority_enabled"]; exists {
			cfg.RemainingPriorityEnabled = parseStrictBool(raw["remaining_priority_enabled"])
		}
		if days, ok := parseStrictInt(raw["expiring_window_days"]); ok && days >= 0 && days <= 365 {
			cfg.ExpiringWindowDays = days
		}
	}

	// active_realm.json takes precedence for DefaultRealm if present and valid.
	if realmPath != "" {
		if data, err := os.ReadFile(realmPath); err == nil {
			var ar struct {
				Realm string `json:"realm"`
			}
			if json.Unmarshal(data, &ar) == nil {
				rl := strings.ToLower(strings.TrimSpace(ar.Realm))
				if rl == "intl" || rl == "cn" || rl == "codearts" {
					cfg.DefaultRealm = rl
				}
			}
		}
	}

	// WB_DEVICE_TOKEN env var takes precedence over settings.json upstream device token.
	if envDT := strings.TrimSpace(os.Getenv("WB_DEVICE_TOKEN")); envDT != "" {
		cfg.DeviceToken = envDT
	}

	return cfg
}

// AuthRequired reports whether incoming /v1 requests must present an API key.
func (s *Settings) AuthRequired() bool {
	if s == nil || s.AuthDisabled {
		return false
	}
	for _, entry := range s.APIKeys {
		if entry.Enabled && entry.DeletedAt == "" && entry.Key != "" {
			return true
		}
	}
	return strings.TrimSpace(s.EnvAPIKey) != ""
}

// MatchAPIKey validates a supplied API key in constant time.
// If the panel defines any enabled, non-deleted keys, only those are matched;
// otherwise EnvAPIKey is matched and returned as ID "launcher", Name "启动参数".
func (s *Settings) MatchAPIKey(supplied string) (*APIKeyEntry, bool) {
	if s == nil {
		return nil, false
	}
	supplied = strings.TrimSpace(supplied)
	if supplied == "" {
		return nil, false
	}

	hasPanelActive := false
	for _, entry := range s.APIKeys {
		if entry.Enabled && entry.DeletedAt == "" && entry.Key != "" {
			hasPanelActive = true
			if constantTimeEqual(supplied, entry.Key) {
				cp := cloneAPIKeyEntry(entry)
				return &cp, true
			}
		}
	}
	if hasPanelActive {
		return nil, false
	}

	envKey := strings.TrimSpace(s.EnvAPIKey)
	if envKey != "" && constantTimeEqual(supplied, envKey) {
		return &APIKeyEntry{
			ID:      "launcher",
			Name:    "启动参数",
			Key:     envKey,
			Enabled: true,
		}, true
	}
	return nil, false
}

// ResolveProxy resolves the effective proxy URL for an account.
// If slotID is non-empty, looks up the enabled slot in ProxySlots and returns
// its normalized URL, or "" if missing/disabled. If slotID is empty, falls back
// to NormalizeProxyURL(legacyProxy).
func (s *Settings) ResolveProxy(slotID, legacyProxy string) string {
	slotID = strings.TrimSpace(slotID)
	if slotID != "" {
		if s == nil {
			return ""
		}
		if slot, ok := s.ProxySlots[slotID]; ok && slot.Enabled {
			return NormalizeProxyURL(slot.URL)
		}
		return ""
	}
	return NormalizeProxyURL(legacyProxy)
}

// NormalizeProxyURL normalizes user/vendor proxy input into scheme://[user:pass@]host:port.
// Supports:
//   - http://, https://, socks5://, socks5h://, socks:// (normalized to socks5://)
//   - host:port:user:pass and scheme://host:port:user:pass (including passwords with ':')
//   - [ipv6]:port:user:pass and scheme://[ipv6]:port:user:pass
//   - user:pass@host:port
//   - host:port
func NormalizeProxyURL(raw string) string {
	return NormalizeProxyURLWithDefaultScheme(raw, "http")
}

// NormalizeProxyURLWithDefaultScheme normalizes a proxy string, using
// defaultScheme (e.g. "http" or "socks5") when no explicit scheme is provided.
func NormalizeProxyURLWithDefaultScheme(raw, defaultScheme string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	scheme := strings.ToLower(strings.TrimSpace(defaultScheme))
	if scheme == "" {
		scheme = "http"
	} else if scheme == "socks" {
		scheme = "socks5"
	}
	if idx := strings.Index(s, "://"); idx >= 0 {
		sc := strings.ToLower(strings.TrimSpace(s[:idx]))
		if sc == "socks" {
			sc = "socks5"
		}
		if sc != "" {
			scheme = sc
		}
		s = strings.TrimSpace(s[idx+3:])
	}
	s = strings.TrimRight(s, "/")
	if s == "" {
		return ""
	}
	if !strings.Contains(s, "@") {
		if strings.HasPrefix(s, "[") {
			if closeIdx := strings.Index(s, "]"); closeIdx > 0 {
				host := s[:closeIdx+1]
				rest := strings.TrimPrefix(s[closeIdx+1:], ":")
				parts := strings.SplitN(rest, ":", 3)
				if len(parts) == 3 && isASCIIDigits(parts[0]) && parts[1] != "" {
					port, user, pass := parts[0], parts[1], parts[2]
					return fmt.Sprintf("%s://%s:%s@%s:%s", scheme, user, pass, host, port)
				}
			}
		} else {
			parts := strings.SplitN(s, ":", 4)
			if len(parts) == 4 && parts[0] != "" && isASCIIDigits(parts[1]) && parts[2] != "" {
				host, port, user, pass := parts[0], parts[1], parts[2], parts[3]
				return fmt.Sprintf("%s://%s:%s@%s:%s", scheme, user, pass, host, port)
			}
		}
	}
	return fmt.Sprintf("%s://%s", scheme, s)
}

func constantTimeEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func cloneAPIKeyEntry(e APIKeyEntry) APIKeyEntry {
	cp := e
	if len(e.Models) > 0 {
		cp.Models = append([]string(nil), e.Models...)
	}
	if len(e.AllowedAccounts) > 0 {
		cp.AllowedAccounts = append([]string(nil), e.AllowedAccounts...)
	}
	return cp
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func deterministicKeyID(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])[:12]
}

func uniqueKeyID(candidate string, used map[string]bool) string {
	candidate = strings.TrimSpace(candidate)
	if candidate != "" && !used[candidate] {
		return candidate
	}
	if candidate != "" {
		for suffix := 2; ; suffix++ {
			alt := fmt.Sprintf("%s-%d", candidate, suffix)
			if !used[alt] {
				return alt
			}
		}
	}
	for suffix := 1; ; suffix++ {
		alt := deterministicKeyID(fmt.Sprintf("empty:%d", suffix))
		if !used[alt] {
			return alt
		}
	}
}

func parseAPIKeys(raw map[string]json.RawMessage) []APIKeyEntry {
	if rawList, exists := raw["api_keys"]; exists {
		var items []json.RawMessage
		if json.Unmarshal(rawList, &items) == nil {
			out := make([]APIKeyEntry, 0, len(items))
			seenKeys := make(map[string]bool)
			seenIDs := make(map[string]bool)
			for _, item := range items {
				entry, ok := cleanKeyEntry(item)
				if !ok {
					continue
				}
				if entry.Key != "" {
					if seenKeys[entry.Key] {
						continue
					}
					seenKeys[entry.Key] = true
				}
				entry.ID = uniqueKeyID(entry.ID, seenIDs)
				seenIDs[entry.ID] = true
				out = append(out, entry)
			}
			return out
		}
	}

	// Legacy single-key fallback: api_key_set + api_key.
	if parseStrictBool(raw["api_key_set"]) {
		legacy := strings.TrimSpace(parseString(raw["api_key"]))
		if legacy != "" {
			return []APIKeyEntry{
				{
					ID:      "legacy",
					Name:    "默认（跟随面板切换）",
					Key:     legacy,
					Enabled: true,
				},
			}
		}
	}
	return nil
}

func cleanKeyEntry(raw json.RawMessage) (APIKeyEntry, bool) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return APIKeyEntry{}, false
	}

	key := strings.TrimSpace(parseString(obj["key"]))
	deletedAt := strings.TrimSpace(parseString(obj["deleted_at"]))
	if key == "" && deletedAt == "" {
		return APIKeyEntry{}, false
	}

	realm := strings.ToLower(strings.TrimSpace(parseString(obj["realm"])))
	if !validRealms[realm] {
		realm = ""
	}

	name := strings.TrimSpace(parseString(obj["name"]))
	if name == "" {
		name = "未命名"
	}

	id := strings.TrimSpace(parseString(obj["id"]))
	if id == "" {
		if key != "" {
			id = deterministicKeyID(key)
		} else {
			id = deterministicKeyID(name + "|" + deletedAt)
		}
	}

	concurrency := 0
	if n, ok := parseLooseInt(obj["concurrency_limit"]); ok {
		concurrency = n
	} else if n, ok := parseLooseInt(obj["max_concurrency"]); ok {
		concurrency = n
	}
	if concurrency < 0 {
		concurrency = 0
	}

	enabled := true
	if deletedAt != "" {
		enabled = false
	} else if rawEnabled, ok := obj["enabled"]; ok {
		var b bool
		if json.Unmarshal(rawEnabled, &b) == nil && !b {
			enabled = false
		}
	}

	accountsRaw := obj["accounts"]
	if len(accountsRaw) == 0 {
		accountsRaw = obj["allowed_accounts"]
	}

	return APIKeyEntry{
		ID:               id,
		Name:             name,
		Key:              key,
		Realm:            realm,
		Models:           cleanModelPatterns(obj["models"]),
		AllowedAccounts:  cleanAccountRefs(accountsRaw),
		Enabled:          enabled,
		ConcurrencyLimit: concurrency,
		DeletedAt:        deletedAt,
	}, true
}

func cleanModelPatterns(raw json.RawMessage) []string {
	items := parseStringSliceOrDelimited(raw)
	if len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		p := strings.ToLower(strings.TrimSpace(item))
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

func cleanAccountRefs(raw json.RawMessage) []string {
	items := parseStringSliceOrDelimited(raw)
	if len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		ref := strings.TrimSpace(item)
		if ref == "" || len(ref) > keyAccountMaxLen || seen[ref] {
			continue
		}
		seen[ref] = true
		out = append(out, ref)
		if len(out) >= keyAccountsMax {
			break
		}
	}
	return out
}

func parseStringSliceOrDelimited(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return splitListRe.Split(s, -1)
	}
	var list []any
	if json.Unmarshal(raw, &list) == nil {
		out := make([]string, 0, len(list))
		for _, v := range list {
			if v == nil {
				continue
			}
			out = append(out, fmt.Sprint(v))
		}
		return out
	}
	return nil
}

func parseProxySlots(raw json.RawMessage) map[string]ProxySlot {
	slots := make(map[string]ProxySlot)
	if len(raw) == 0 {
		return slots
	}
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return slots
	}

	ordered := make([]ProxySlot, 0, len(items))
	seenURLs := make(map[string]bool, len(items))
	for _, item := range items {
		if item == nil {
			continue
		}
		url := NormalizeProxyURL(parseString(item["url"]))
		if url == "" || seenURLs[url] {
			continue
		}
		seenURLs[url] = true

		id := strings.TrimSpace(parseString(item["id"]))
		if id == "" {
			id = nextSlotID(ordered)
		}

		enabled := true
		if rawEnabled, ok := item["enabled"]; ok {
			var b bool
			if json.Unmarshal(rawEnabled, &b) == nil && !b {
				enabled = false
			}
		}

		slot := ProxySlot{
			ID:      id,
			Name:    strings.TrimSpace(parseString(item["name"])),
			URL:     url,
			Enabled: enabled,
		}
		ordered = append(ordered, slot)
		slots[slot.ID] = slot
	}
	return slots
}

func nextSlotID(existing []ProxySlot) string {
	highest := 0
	for _, slot := range existing {
		m := slotIDRe.FindStringSubmatch(slot.ID)
		if len(m) == 2 {
			if n, err := strconv.Atoi(m[1]); err == nil && n > highest {
				highest = n
			}
		}
	}
	return fmt.Sprintf("slot-%d", highest+1)
}

func parseModelAliases(raw json.RawMessage) map[string]string {
	out := make(map[string]string)
	if len(raw) == 0 {
		return out
	}

	var obj map[string]any
	if json.Unmarshal(raw, &obj) == nil && obj != nil {
		for k, v := range obj {
			addAlias(out, k, v)
		}
		return out
	}

	var list []map[string]any
	if json.Unmarshal(raw, &list) == nil {
		for _, item := range list {
			if item == nil {
				continue
			}
			src := firstNonEmptyAny(item["from"], item["alias"], item["name"])
			dst := firstNonEmptyAny(item["to"], item["target"], item["model"])
			addAlias(out, src, dst)
		}
	}
	return out
}

func firstNonEmptyAny(vals ...any) string {
	for _, v := range vals {
		if v == nil {
			continue
		}
		s := strings.TrimSpace(fmt.Sprint(v))
		if s != "" {
			return s
		}
	}
	return ""
}

func addAlias(out map[string]string, source string, target any) {
	if target == nil {
		return
	}
	alias := strings.ToLower(strings.TrimSpace(source))
	model := strings.TrimSpace(fmt.Sprint(target))
	if alias != "" && model != "" && alias != strings.ToLower(model) {
		out[alias] = model
	}
}

func parseIdentityVersions(raw json.RawMessage) map[string]string {
	out := make(map[string]string)
	if len(raw) == 0 {
		return out
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return out
	}
	for _, k := range identityVersionKeys {
		v := strings.TrimSpace(parseString(obj[k]))
		if v == "" {
			continue
		}
		if len(v) > identityVersionMaxLen || !identityVersionRe.MatchString(v) {
			return make(map[string]string)
		}
		out[k] = v
	}
	return out
}

func parseIdentityPrivateData(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "auto"
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return "auto"
	}
	v := strings.ToLower(strings.TrimSpace(parseString(obj["private_data"])))
	if v == "true" || v == "false" || v == "auto" {
		return v
	}
	return "auto"
}

func parseUpstreamConfig(raw json.RawMessage, cfg *Settings) {
	if len(raw) == 0 {
		return
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return
	}
	if n, ok := parseStrictInt(obj["header_timeout_seconds"]); ok && n >= 1 {
		cfg.HeaderTimeoutSec = n
	}
	if n, ok := parseStrictInt(obj["idle_timeout_seconds"]); ok && n >= 1 {
		cfg.IdleTimeoutSec = n
	}
	if literal := strings.TrimSpace(parseString(obj["device_token"])); literal != "" {
		cfg.DeviceToken = literal
	} else if path := strings.TrimSpace(parseString(obj["device_token_file"])); path != "" {
		if info, err := os.Stat(path); err == nil && info.Size() <= deviceTokenMaxBytes {
			if data, err := os.ReadFile(path); err == nil {
				cfg.DeviceToken = strings.TrimSpace(string(data))
			}
		}
	}
}

func parsePromptConfig(raw json.RawMessage, cfg *Settings) {
	if len(raw) == 0 {
		return
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return
	}
	mode := strings.ToLower(strings.TrimSpace(parseString(obj["mode"])))
	if mode == "passthrough" || mode == "custom" || mode == "append" {
		cfg.PromptMode = mode
	}
	text := parseString(obj["text"])
	if strings.TrimSpace(text) != "" {
		cfg.CustomPrompt = text
		return
	}
	if path := strings.TrimSpace(parseString(obj["file"])); path != "" {
		if info, err := os.Stat(path); err == nil && info.Size() <= promptFileMaxBytes {
			if data, err := os.ReadFile(path); err == nil {
				cfg.CustomPrompt = string(data)
			}
		}
	}
}

func envMaxPayloadBytes() int64 {
	raw := strings.TrimSpace(os.Getenv("WB_MAX_PAYLOAD_BYTES"))
	if raw == "" {
		return DefaultMaxPayloadBytes
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
		return n
	}
	return DefaultMaxPayloadBytes
}

func envRestrictionHoldSec() int {
	raw := strings.TrimSpace(os.Getenv("WB_RESTRICTION_HOLD_SECONDS"))
	if raw == "" {
		return DefaultRestrictionHoldSec
	}
	if f, err := strconv.ParseFloat(raw, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
		if f < 0 {
			return 0
		}
		return int(f)
	}
	return DefaultRestrictionHoldSec
}

func parseString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return ""
}

func parseStrictBool(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		return b
	}
	return false
}

func parseStrictInt(raw json.RawMessage) (int, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var n int
	if json.Unmarshal(raw, &n) == nil {
		return n, true
	}
	return 0, false
}

func parseLooseInt(raw json.RawMessage) (int, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		return 0, false
	}
	var n int
	if json.Unmarshal(raw, &n) == nil {
		return n, true
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if parsed, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
			return parsed, true
		}
	}
	return 0, false
}

func parseNonNegNumberAsInt(raw json.RawMessage) (int, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		return 0, false
	}
	var f float64
	if json.Unmarshal(raw, &f) == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 0 {
		return int(f), true
	}
	return 0, false
}


func resolveImageFormatPolicy(settingVal string) string {
	raw := strings.TrimSpace(os.Getenv("IMAGE_FORMAT_POLICY"))
	if raw == "" {
		raw = strings.TrimSpace(settingVal)
	}
	switch strings.ToLower(raw) {
	case "off", "png", "jpeg", "auto":
		return strings.ToLower(raw)
	default:
		return "auto"
	}
}

func parseCheckinAndV26Config(raw map[string]json.RawMessage, cfg *Settings) {
	if v, ok := parseNonNegFloat(raw["checkin_delay_min"]); ok {
		if v > 60 {
			v = 60
		}
		cfg.CheckinDelayMinSec = v
	}
	if v, ok := parseNonNegFloat(raw["checkin_delay_max"]); ok {
		if v > 60 {
			v = 60
		}
		cfg.CheckinDelayMaxSec = v
	}
	if cfg.CheckinDelayMaxSec < cfg.CheckinDelayMinSec {
		cfg.CheckinDelayMaxSec = cfg.CheckinDelayMinSec
	}
	if jm, ok := parseNonNegNumberAsInt(raw["checkin_jitter_minutes"]); ok {
		if jm > 55 {
			jm = 55
		}
		cfg.CheckinJitterMinutes = jm
	}
	cfg.ImageFormatPolicy = resolveImageFormatPolicy(parseString(raw["image_format_policy"]))
	if cm, ok := parseNonNegFloat(raw["credits_refresh_minutes"]); ok {
		if cm > 43200 {
			cm = 43200
		}
		cfg.CreditsRefreshMinutes = cm
	} else if ch, ok := parseNonNegFloat(raw["credits_refresh_hours"]); ok {
		cm := ch * 60.0
		if cm > 43200 {
			cm = 43200
		}
		cfg.CreditsRefreshMinutes = cm
	}
	if acRaw, exists := raw["credits_refresh_after_chat"]; exists {
		trimmed := strings.TrimSpace(string(acRaw))
		if trimmed != "" && trimmed != "null" {
			cfg.CreditsRefreshAfterChat = parseStrictBool(acRaw)
		}
	}
	if rc, ok := parseNonNegNumberAsInt(raw["reserve_credits"]); ok {
		cfg.ReserveCredits = rc
	} else if limRaw, exists := raw["limits"]; exists && len(limRaw) > 0 {
		var lim map[string]json.RawMessage
		if err := json.Unmarshal(limRaw, &lim); err == nil && lim != nil {
			if rc, ok := parseNonNegNumberAsInt(lim["reserve_credits"]); ok {
				cfg.ReserveCredits = rc
			}
		}
	}
	if mreRaw, exists := raw["model_reasoning_efforts"]; exists && len(mreRaw) > 0 {
		var m map[string]any
		if err := json.Unmarshal(mreRaw, &m); err == nil && m != nil {
			for k, val := range m {
				modelKey := strings.ToLower(strings.TrimSpace(k))
				if modelKey == "" {
					continue
				}
				switch rv := val.(type) {
				case string:
					if eff := normalizeEffortValue(rv); eff != "" {
						cfg.ModelReasoningEfforts[modelKey] = ModelReasoningEffortRule{Effort: eff}
					}
				case map[string]any:
					s, _ := rv["effort"].(string)
					if eff := normalizeEffortValue(s); eff != "" {
						force, _ := rv["force"].(bool)
						cfg.ModelReasoningEfforts[modelKey] = ModelReasoningEffortRule{Effort: eff, Force: force}
					}
				}
			}
		}
	}
}

func parseNonNegFloat(raw json.RawMessage) (float64, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 0 {
		return f, true
	}
	return 0, false
}

func normalizeEffortValue(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "none", "minimal", "low", "medium", "high", "xhigh", "max":
		return strings.ToLower(strings.TrimSpace(v))
	default:
		return ""
	}
}


func (s *Store) backupCorruptLocked(settingsPath string, data []byte) {
	fp := statFingerprint(settingsPath)
	if !fp.exists || fp == s.corruptBacked {
		return
	}
	s.corruptBacked = fp
	stamp := time.Now().Format("20060102-150405")
	bakPath := fmt.Sprintf("%s.corrupt-%s", settingsPath, stamp)
	_ = os.WriteFile(bakPath, data, 0o600)
}
