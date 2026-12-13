package admin

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"workbuddy2api-go/internal/account"
	"workbuddy2api-go/internal/config"
	"workbuddy2api-go/internal/logbus"
	"workbuddy2api-go/internal/panel"
)

const (
	// GatewayVersion is reported in /settings and /updates responses.
	GatewayVersion = "wb-gateway-go/2.6.0"

	defaultPricingRefreshMinutes   = 5.0
	maxPricingRefreshMinutes       = float64(24 * 30 * 60)
	defaultCreditsRefreshMinutes   = 5.0
	maxCreditsRefreshMinutes       = float64(24 * 30 * 60)
	defaultCreditsRefreshHours     = 12.0
	maxCreditsRefreshHours         = float64(24 * 30)
	defaultSectionMaxHeight        = 640
	maxSectionMaxHeight            = 4000
	defaultKeepBackups             = 1
	maxKeepBackups                 = 3
	maxHiddenPages                 = 32
	defaultLogDBMaxDays            = 7
	maxLogDBMaxRows                = 100_000_000
	maxLogDBMaxDays                = 36500
	maxLogDBMaxBytes               = 100 * 1024 * 1024 * 1024
	defaultDailyChatWebTimeout     = 120
	maxDailyChatWebTimeout         = 3600
	defaultDailyChatWebBackoff     = 5
	maxDailyChatWebBackoff         = 60
	defaultDailyChatWebConcurrency = 1
	maxDailyChatWebConcurrency     = 10
	defaultDailyChatBudget         = 600
	maxDailyChatBudget             = 7200
	maxDailyChatModels             = 8
	maxDailyChatWebPrompts         = 500
	maxDailyChatWebPromptLen       = 200
	maxAccountConcurrent           = 200
	maxRestrictionHoldSeconds      = 86400 * 7
	maxPromptTextBytes             = 64 * 1024
	maxAdminBodyBytes              = 8 * 1024 * 1024
	defaultUsageHourKeep           = 48
	defaultUsageDayKeep            = 32
	maxUsageHourKeep               = 24 * 14
	maxUsageDayKeep                = 366
	maxQuotaScanModels             = 200
	maxKeyAccounts                 = 200
	maxKeyAccountLen               = 128
	maxIdentityVersionLen          = 64
	defaultDailyChatTimesMax       = 24
)

var (
	pageKeyRe         = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	identityVersionRe = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._-]{0,63}$`)
	modelIDRe         = regexp.MustCompile(`^[A-Za-z0-9._:/-]+$`)
	listSplitRe       = regexp.MustCompile(`[,;\n]`)
	timeSplitRe       = regexp.MustCompile("[,，\\s]+")

	limitKeys = []string{
		"reserve_credits",
		"daily_token_limit",
		"daily_credit_limit",
		"model_daily_token_limit",
		"expiring_window_days",
	}
	limitDefaults = map[string]int{
		"expiring_window_days": 7,
	}
	scheduleKeys         = []string{"checkin", "travel", "keepalive", "cat"}
	defaultScheduleHours = map[string][]int{
		"checkin":   {9, 21},
		"travel":    {9, 21},
		"keepalive": {22},
		"cat":       {1},
	}
	autoSwitchProductsList = []string{"workbuddy", "vscode", "cli"}
	identityVersionKeys    = []string{
		"desktop_intl", "desktop_cn", "desktop_cli",
		"vscode_product", "vscode_ide", "cli", "sdk", "node",
	}
	identityVersionDefaults = map[string]string{
		"desktop_intl":   "5.11.7",
		"desktop_cn":     "5.11.3",
		"desktop_cli":    "2.176.0",
		"vscode_product": "4.12.39997873",
		"vscode_ide":     "1.119.0",
		"cli":            "2.168.2",
		"sdk":            "6.25.0",
		"node":           "v22.21.1",
	}
	mediaLimits = map[string]int{
		"image_max_per_minute":  60,
		"video_max_seconds":     60,
		"daily_credits_per_key": 100000,
		"video_concurrency":     8,
	}
	mediaMinimums = map[string]int{
		"image_max_per_minute":  1,
		"video_max_seconds":     1,
		"daily_credits_per_key": 0,
		"video_concurrency":     1,
	}
	mediaRealms     = []string{"cn", "intl"}
	mediaIdentities = []string{"desktop", "cli"}
)

// SettingsHandler serves /settings, /settings/save, /settings/reveal,
// /settings/restriction/reset, and /realm.
type SettingsHandler struct {
	accountsDir       string
	usageDir          string
	store             *config.Store
	pool              *account.Pool
	panelAuth         *panel.Auth
	logBus            *logbus.Bus
	onSettingsChanged func()

	mu sync.Mutex
}

// SettingsOption configures optional collaborators on SettingsHandler.
type SettingsOption func(*SettingsHandler)

// WithPanelAuth wires *panel.Auth for password verification (e.g. identity_versions / reveal).
func WithPanelAuth(auth *panel.Auth) SettingsOption {
	return func(h *SettingsHandler) { h.panelAuth = auth }
}

// WithLogBus attaches a *logbus.Bus for admin audit logging.
func WithLogBus(bus *logbus.Bus) SettingsOption {
	return func(h *SettingsHandler) { h.logBus = bus }
}

// WithUsageDir sets the usage directory reported in /settings.
func WithUsageDir(dir string) SettingsOption {
	return func(h *SettingsHandler) { h.usageDir = dir }
}

// NewSettingsHandler constructs a SettingsHandler backed by accountsDir/settings.json.
func NewSettingsHandler(
	accountsDir string,
	store *config.Store,
	pool *account.Pool,
	onSettingsChanged func(),
	opts ...SettingsOption,
) *SettingsHandler {
	h := &SettingsHandler{
		accountsDir:       accountsDir,
		usageDir:          filepath.Join(filepath.Dir(accountsDir), "usage"),
		store:             store,
		pool:              pool,
		onSettingsChanged: onSettingsChanged,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	return h
}

func (h *SettingsHandler) settingsPath() string {
	return filepath.Join(h.accountsDir, "settings.json")
}

func (h *SettingsHandler) activeRealmPath() string {
	return filepath.Join(h.accountsDir, "active_realm.json")
}

func (h *SettingsHandler) logf(level, tag, format string, args ...any) {
	if h.logBus != nil {
		h.logBus.Logf(level, tag, format, args...)
	}
}

func (h *SettingsHandler) notifyChanged() {
	if h.store != nil {
		h.store.Invalidate()
	}
	if h.onSettingsChanged != nil {
		h.onSettingsChanged()
	}
}

func (h *SettingsHandler) readRawSettings() (map[string]any, error) {
	return readJSONMapFile(h.settingsPath())
}

func (h *SettingsHandler) writeRawSettings(data map[string]any) error {
	return writeJSONMapAtomic(h.accountsDir, h.settingsPath(), data)
}

// HandleGetSettings serves GET /settings with the full panel-visible configuration view.
func (h *SettingsHandler) HandleGetSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	view := h.buildSettingsView()
	writeJSON(w, http.StatusOK, view)
}

func (h *SettingsHandler) buildSettingsView() map[string]any {
	raw, parseErr := h.readRawSettings()
	settingsParseErr := ""
	if parseErr != nil {
		settingsParseErr = parseErr.Error()
		raw = map[string]any{}
	}
	if raw == nil {
		raw = map[string]any{}
	}

	var snap *config.Settings
	if h.store != nil {
		snap = h.store.Snapshot()
	}

	defaultRealm := "intl"
	envKey := ""
	authRequired := false
	maxPayloadBytesEff := config.DefaultMaxPayloadBytes
	if snap != nil {
		defaultRealm = snap.DefaultRealm
		envKey = snap.EnvAPIKey
		authRequired = snap.AuthRequired()
		maxPayloadBytesEff = snap.MaxPayloadBytes
	} else {
		if r := strings.ToLower(strings.TrimSpace(asString(raw["default_realm"]))); r == "intl" || r == "cn" {
			defaultRealm = r
		}
		if ar, err := readJSONMapFile(h.activeRealmPath()); err == nil {
			if r := strings.ToLower(strings.TrimSpace(asString(ar["realm"]))); r == "intl" || r == "cn" {
				defaultRealm = r
			}
		}
	}
	if defaultRealm == "codearts" {
		defaultRealm = "intl"
	}

	// API keys: active + soft-deleted history.
	allKeys := loadNormalizedAPIKeys(raw, true)
	activeKeys := make([]map[string]any, 0, len(allKeys))
	deletedKeys := make([]map[string]any, 0)
	for _, entry := range allKeys {
		if entry.DeletedAt != "" {
			deletedKeys = append(deletedKeys, map[string]any{
				"id":         entry.ID,
				"name":       entry.Name,
				"realm":      entry.Realm,
				"created_at": entry.CreatedAt,
				"deleted_at": entry.DeletedAt,
			})
			continue
		}
		activeKeys = append(activeKeys, map[string]any{
			"id":                entry.ID,
			"name":              entry.Name,
			"realm":             entry.Realm,
			"models":            nonNilStrings(entry.Models),
			"accounts":          nonNilStrings(entry.Accounts),
			"concurrency_limit": entry.ConcurrencyLimit,
			"enabled":           entry.Enabled,
			"masked":            maskSecret(entry.Key),
			"source":            entry.Source,
			"created_at":        entry.CreatedAt,
		})
	}
	if len(activeKeys) == 0 && envKey != "" {
		activeKeys = append(activeKeys, map[string]any{
			"id":                "launcher",
			"name":              "启动参数",
			"realm":             "",
			"models":            []string{},
			"accounts":          []string{},
			"concurrency_limit": 0,
			"enabled":           true,
			"masked":            maskSecret(envKey),
			"source":            "launcher",
			"created_at":        "",
		})
	}

	legacyKey := envKey
	apiKeySetByPanel := false
	if asBool(raw["api_key_set"]) {
		legacyKey = strings.TrimSpace(asString(raw["api_key"]))
		apiKeySetByPanel = true
	}

	pwdDefault := true
	if h.panelAuth != nil {
		pwdDefault = h.panelAuth.PasswordIsDefault()
	} else {
		if strings.TrimSpace(asString(raw["panel_password_hash"])) != "" && !asBool(raw["panel_password_default"]) {
			pwdDefault = false
		}
	}

	limits := extractLimits(raw)
	schedHours := extractScheduleHours(raw)
	dcTimes := extractDailyChatTimes(raw)
	dcEffective := dcTimes
	dcRandom := false
	if len(dcEffective) == 0 {
		dcEffective = h.dailyChatRandomTimes(raw)
		dcRandom = true
	}
	scheduleObj := map[string]any{
		"checkin":              schedHours["checkin"],
		"travel":               schedHours["travel"],
		"keepalive":            schedHours["keepalive"],
		"cat":                  schedHours["cat"],
		"daily_chat":           dcTimes,
		"daily_chat_effective": dcEffective,
		"daily_chat_random":    dcRandom,
	}

	inflight := map[string]int64{}
	holds := map[string]int{}
	if h.pool != nil {
		for _, a := range h.pool.ListSnapshot() {
			if n := a.Inflight.Load(); n > 0 {
				inflight[a.UID] = n
			}
		}
		holds = h.pool.AllRestrictionHolds()
	}

	maxPayloadMB := extractMaxPayloadMB(raw)
	if maxPayloadMB != nil {
		maxPayloadBytesEff = int64(*maxPayloadMB) * 1024 * 1024
	}

	idVersions := extractIdentityVersions(raw)
	idPrivateData := extractIdentityPrivateData(raw)

	modelAliases := extractModelAliases(raw)
	enableAnthropic := asStrictBool(raw["enable_anthropic_messages"])
	modelsOnlyAvail := asStrictBool(raw["models_only_available"])
	filterModelsByKey := asStrictBool(raw["filter_models_by_key"])
	restrictionHoldSec := extractRestrictionHoldSeconds(raw)

	return map[string]any{
		"default_realm":              defaultRealm,
		"panel_password_is_default":  pwdDefault,
		"api_key_set":                legacyKey != "" || len(activeKeys) > 0,
		"api_key_set_by_panel":       apiKeySetByPanel,
		"api_key_masked":             maskSecret(legacyKey),
		"auth_required":              authRequired,
		"auth_disabled":              asStrictBool(raw["auth_disabled"]),
		"api_keys":                   activeKeys,
		"deleted_api_keys":           deletedKeys,
		"model_aliases":              modelAliases,
		"limits":                     limits,
		"reserve_credits":            limitGlobalInt(limits, "reserve_credits"),
		"daily_token_limit":          limitGlobalInt(limits, "daily_token_limit"),
		"daily_credit_limit":         limitGlobalInt(limits, "daily_credit_limit"),
		"model_daily_token_limit":    limitGlobalInt(limits, "model_daily_token_limit"),
		"pricing_refresh_minutes":    extractPricingRefreshMinutes(raw),
		"credits_refresh_minutes":    extractCreditsRefreshMinutes(raw),
		"credits_refresh_hours":      extractCreditsRefreshHours(raw),
		"credits_refresh_after_chat": asBoolDefaultTrue(raw["credits_refresh_after_chat"]),
		"section_max_height":         extractSectionMaxHeight(raw),
		"schedule":                   scheduleObj,
		"ui_language":                extractUILanguage(raw),
		"pricing_variant_inherit":    asBoolDefaultTrue(raw["pricing_variant_inherit"]),
		"pricing_enabled":            asBoolDefaultTrue(raw["pricing_enabled"]),
		"auto_switch_product":        asStrictBool(raw["auto_switch_product"]),
		"auto_switch_products":       extractAutoSwitchProducts(raw),
		"free_model_credit_fallback": asStrictBool(raw["free_model_credit_fallback"]),
		"enable_anthropic_messages":  enableAnthropic,
		"anthropic_messages_enabled": enableAnthropic,
		"filter_models_by_key":       filterModelsByKey,
		"reasoning_effort_map":       asBoolDefaultTrue(raw["reasoning_effort_map"]),
		"models_only_available":      modelsOnlyAvail,
		"model_list_available_only":  modelsOnlyAvail,
		"identity_versions":          idVersions,
		"identity": map[string]any{
			"private_data": idPrivateData,
			"versions":     idVersions,
		},
		"identity_version_defaults": copyStringMap(identityVersionDefaults),
		"codearts": map[string]any{
			"enabled":               false,
			"configured":            false,
			"credits_auto_claim":    false,
			"max_concurrent":        1,
			"timeout_seconds":       30,
			"stream_timeout_seconds": 600,
			"models_ttl_seconds":    300,
			"accounts":              0,
			"healthy":               0,
			"message":               "CodeArts disabled in Go build",
		},
		"daily_activity":                     asBoolDefaultTrue(raw["daily_activity"]),
		"daily_chat":                         dcTimes,
		"daily_chat_web":                     asBoolDefaultTrue(raw["daily_chat_web"]),
		"daily_chat_web_timeout":             extractIntInRange(raw["daily_chat_web_timeout"], 1, maxDailyChatWebTimeout, defaultDailyChatWebTimeout),
		"daily_chat_web_timeout_default":     defaultDailyChatWebTimeout,
		"daily_chat_web_timeout_max":         maxDailyChatWebTimeout,
		"daily_chat_web_retry_backoff":       extractIntInRange(raw["daily_chat_web_retry_backoff"], 0, maxDailyChatWebBackoff, defaultDailyChatWebBackoff),
		"daily_chat_web_retry_backoff_default": defaultDailyChatWebBackoff,
		"daily_chat_web_retry_backoff_max":   maxDailyChatWebBackoff,
		"daily_chat_web_random_prompt":       asStrictBool(raw["daily_chat_web_random_prompt"]),
		"daily_chat_web_prompts":             extractWebPrompts(raw["daily_chat_web_prompts"]),
		"daily_chat_web_builtin_prompts":     []string{},
		"daily_chat_web_prompts_max":         maxDailyChatWebPrompts,
		"daily_chat_web_concurrency":         extractIntInRange(raw["daily_chat_web_concurrency"], 1, maxDailyChatWebConcurrency, defaultDailyChatWebConcurrency),
		"daily_chat_models":                  extractDailyChatModels(raw),
		"daily_chat_models_max":              maxDailyChatModels,
		"daily_chat_budget":                  extractIntInRange(raw["daily_chat_budget"], 0, maxDailyChatBudget, defaultDailyChatBudget),
		"daily_chat_budget_default":          defaultDailyChatBudget,
		"daily_chat_budget_max":              maxDailyChatBudget,
		"daily_chat_startup_catchup":         asBoolDefaultTrue(raw["daily_chat_startup_catchup"]),
		"daily_chat_web_fallback_activity":   asStrictBool(raw["daily_chat_web_fallback_activity"]),
		"local_web_tools":                    asStrictBool(raw["local_web_tools"]),
		"remaining_priority_enabled":         asStrictBool(raw["remaining_priority_enabled"]),
		"egress_backoff_enabled":             asStrictBool(raw["egress_backoff_enabled"]),
		"restriction_hold_seconds":           restrictionHoldSec,
		"restriction_holds":                  holds,
		"restriction_hold":                   holds,
		"realm_fallback_enabled":             asStrictBool(raw["realm_fallback_enabled"]),
		"account_max_concurrent":             extractIntInRange(raw["account_max_concurrent"], 0, maxAccountConcurrent, 0),
		"account_max_concurrent_max":         maxAccountConcurrent,
		"account_inflight":                   inflight,
		"affinity_stable_key_enabled":        asStrictBool(raw["affinity_stable_key_enabled"]),
		"media":                              extractMediaConfig(raw),
		"media_limits":                       copyIntMap(mediaLimits),
		"media_minimums":                     copyIntMap(mediaMinimums),
		"media_realms":                       append([]string(nil), mediaRealms...),
		"media_identities":                   append([]string(nil), mediaIdentities...),
		"log_db_enabled":                     asStrictBool(raw["log_db_enabled"]),
		"log_db_max_rows":                    extractNullableCap(raw, "log_db_max_rows", nil, maxLogDBMaxRows),
		"log_db_max_days":                    extractNullableCap(raw, "log_db_max_days", intPtr(defaultLogDBMaxDays), maxLogDBMaxDays),
		"log_db_max_bytes":                   extractNullableCap(raw, "log_db_max_bytes", nil, maxLogDBMaxBytes),
		"accounts_collapsed":                 asStrictBool(raw["accounts_collapsed"]),
		"accounts_separate_tab":              asStrictBool(raw["accounts_separate_tab"]),
		"key_before_hidden":                  asStrictBool(raw["key_before_hidden"]),
		"hidden_pages":                       cleanPageKeys(raw["hidden_pages"]),
		"update_check_enabled":               asStrictBool(raw["update_check_enabled"]),
		"keep_backups":                       extractKeepBackups(raw),
		"keep_backups_max":                   maxKeepBackups,
		"upstream":                           extractUpstreamConfig(raw),
		"max_payload_mb":                     maxPayloadMB,
		"max_payload_bytes_effective":        maxPayloadBytesEff,
		"usage":                              extractUsageConfig(raw),
		"prompt":                             extractPromptConfig(raw),
		"window_probe":                       asBoolDefaultTrue(raw["window_probe"]),
		"checkin_delay_min":                  extractCheckinDelay(raw, "checkin_delay_min", 3.0),
		"checkin_delay_max":                  extractCheckinDelay(raw, "checkin_delay_max", 8.0),
		"checkin_jitter_minutes":             extractCheckinJitter(raw),
		"image_format_policy":                extractImageFormatPolicy(raw),
		"model_reasoning_efforts":            extractModelReasoningEfforts(raw),
		"quota_scan_models":                  cleanQuotaScanModels(raw["quota_scan_models"]),
		"quota_scan_interval_hours":          6,
		"quota_scans":                        []any{},
		"accounts_dir":                       h.accountsDir,
		"usage_dir":                          h.usageDir,
		"settings_file":                      h.settingsPath(),
		"project":                            "RelayPop · Pure Go Standalone",
		"version":                            GatewayVersion,
		"settings_parse_error":               settingsParseErr,
	}
}

// HandleSaveSettings serves POST /settings/save, atomically merging updated settings
// into accounts/settings.json while preserving unknown keys.
func (h *SettingsHandler) HandleSaveSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	payload, err := readJSONObjectBody(r, maxAdminBodyBytes)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body", "invalid_request_error")
		return
	}

	h.mu.Lock()
	data, err := h.readRawSettings()
	if err != nil {
		h.mu.Unlock()
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("read settings failed: %v", err), "server_error")
		return
	}

	reply := map[string]any{}

	// 1. API keys (supports upsert via deleted_api_key_ids / delete_ids or full replace).
	if rawKeysVal, hasKeys := payload["api_keys"]; hasKeys {
		rawList, ok := rawKeysVal.([]any)
		if !ok {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "api_keys must be a list", "invalid_request_error")
			return
		}
		var deleteIDs []string
		upsert := false
		if v, exists := payload["deleted_api_key_ids"]; exists && v != nil {
			list, ok := v.([]any)
			if !ok {
				h.mu.Unlock()
				writeError(w, http.StatusBadRequest, "deleted_api_key_ids must be a list", "invalid_request_error")
				return
			}
			upsert = true
			for _, item := range list {
				if id := strings.TrimSpace(fmt.Sprint(item)); id != "" {
					deleteIDs = append(deleteIDs, id)
				}
			}
		} else if v, exists := payload["delete_ids"]; exists && v != nil {
			list, ok := v.([]any)
			if !ok {
				h.mu.Unlock()
				writeError(w, http.StatusBadRequest, "delete_ids must be a list", "invalid_request_error")
				return
			}
			upsert = true
			for _, item := range list {
				if id := strings.TrimSpace(fmt.Sprint(item)); id != "" {
					deleteIDs = append(deleteIDs, id)
				}
			}
		}

		savedKeys, liveCount, errMsg := mergeAPIKeys(data, rawList, upsert, deleteIDs)
		if errMsg != "" {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, errMsg, "invalid_request_error")
			return
		}
		data["api_keys"] = savedKeys
		delete(data, "api_key")
		delete(data, "api_key_set")
		reply["api_keys_saved"] = liveCount
	}

	// Legacy single api_key field.
	if newKeyRaw, hasKey := payload["api_key"]; hasKey && newKeyRaw != nil {
		newKey := strings.TrimSpace(asString(newKeyRaw))
		if newKey != "" && len(newKey) < 4 {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "api key must be at least 4 characters", "invalid_request_error")
			return
		}
		data["api_key"] = newKey
		data["api_key_set"] = true
		reply["api_key_set"] = newKey != ""
	}

	if v, ok := payload["auth_disabled"]; ok {
		b := asBool(v)
		data["auth_disabled"] = b
		reply["auth_disabled"] = b
	}

	// Default realm change (also updates active_realm.json).
	var realmToPersist string
	if v, ok := payload["default_realm"]; ok {
		realm := strings.ToLower(strings.TrimSpace(asString(v)))
		if realm == "codearts" {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "codearts realm is disabled in Go build", "invalid_request_error")
			return
		}
		if realm != "intl" && realm != "cn" {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "default_realm must be intl or cn", "invalid_request_error")
			return
		}
		data["default_realm"] = realm
		realmToPersist = realm
		reply["default_realm"] = realm
	}

	// Model aliases.
	if v, ok := payload["model_aliases"]; ok {
		aliases, okMap := parseModelAliasesInput(v)
		if !okMap {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "model_aliases must be an object or list", "invalid_request_error")
			return
		}
		data["model_aliases"] = aliases
		reply["model_aliases"] = aliases
	}

	// Limits (grouped `limits` object and/or flat top-level keys).
	if errMsg := applyLimitsPatch(data, payload, reply); errMsg != "" {
		h.mu.Unlock()
		writeError(w, http.StatusBadRequest, errMsg, "invalid_request_error")
		return
	}

	// Strict boolean switches.
	strictBools := []struct {
		payloadKey string
		storeKey   string
		replyKey   string
	}{
		{"pricing_enabled", "pricing_enabled", "pricing_enabled"},
		{"pricing_variant_inherit", "pricing_variant_inherit", "pricing_variant_inherit"},
		{"enable_anthropic_messages", "enable_anthropic_messages", "enable_anthropic_messages"},
		{"anthropic_messages_enabled", "enable_anthropic_messages", "enable_anthropic_messages"},
		{"filter_models_by_key", "filter_models_by_key", "filter_models_by_key"},
		{"reasoning_effort_map", "reasoning_effort_map", "reasoning_effort_map"},
		{"models_only_available", "models_only_available", "models_only_available"},
		{"model_list_available_only", "models_only_available", "models_only_available"},
		{"free_model_credit_fallback", "free_model_credit_fallback", "free_model_credit_fallback"},
		{"auto_switch_product", "auto_switch_product", "auto_switch_product"},
		{"daily_activity", "daily_activity", "daily_activity"},
		{"daily_chat_web", "daily_chat_web", "daily_chat_web"},
		{"daily_chat_web_random_prompt", "daily_chat_web_random_prompt", "daily_chat_web_random_prompt"},
		{"daily_chat_startup_catchup", "daily_chat_startup_catchup", "daily_chat_startup_catchup"},
		{"daily_chat_web_fallback_activity", "daily_chat_web_fallback_activity", "daily_chat_web_fallback_activity"},
		{"local_web_tools", "local_web_tools", "local_web_tools"},
		{"remaining_priority_enabled", "remaining_priority_enabled", "remaining_priority_enabled"},
		{"egress_backoff_enabled", "egress_backoff_enabled", "egress_backoff_enabled"},
		{"realm_fallback_enabled", "realm_fallback_enabled", "realm_fallback_enabled"},
		{"affinity_stable_key_enabled", "affinity_stable_key_enabled", "affinity_stable_key_enabled"},
		{"log_db_enabled", "log_db_enabled", "log_db_enabled"},
		{"accounts_collapsed", "accounts_collapsed", "accounts_collapsed"},
		{"accounts_separate_tab", "accounts_separate_tab", "accounts_separate_tab"},
		{"key_before_hidden", "key_before_hidden", "key_before_hidden"},
		{"update_check_enabled", "update_check_enabled", "update_check_enabled"},
		{"window_probe", "window_probe", "window_probe"},
	}
	for _, sb := range strictBools {
		if rawVal, exists := payload[sb.payloadKey]; exists {
			b, ok := rawVal.(bool)
			if !ok {
				h.mu.Unlock()
				writeError(w, http.StatusBadRequest, fmt.Sprintf("%s must be true or false", sb.payloadKey), "invalid_request_error")
				return
			}
			data[sb.storeKey] = b
			reply[sb.replyKey] = b
		}
	}

	if rawVal, exists := payload["checkin_delay_min"]; exists {
		num, ok := parseStrictFloat(rawVal)
		if !ok || num < 0 || num > 60 {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "checkin_delay_min must be a number between 0 and 60", "invalid_request_error")
			return
		}
		data["checkin_delay_min"] = num
		reply["checkin_delay_min"] = num
	}
	if rawVal, exists := payload["checkin_delay_max"]; exists {
		num, ok := parseStrictFloat(rawVal)
		if !ok || num < 0 || num > 60 {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "checkin_delay_max must be a number between 0 and 60", "invalid_request_error")
			return
		}
		data["checkin_delay_max"] = num
		reply["checkin_delay_max"] = num
	}
	if rawVal, exists := payload["checkin_jitter_minutes"]; exists {
		n, ok := parseStrictInt64(rawVal)
		if !ok || n < 0 || n > 55 {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "checkin_jitter_minutes must be an integer between 0 and 55", "invalid_request_error")
			return
		}
		data["checkin_jitter_minutes"] = int(n)
		reply["checkin_jitter_minutes"] = int(n)
	}
	if rawVal, exists := payload["image_format_policy"]; exists {
		pol := strings.ToLower(strings.TrimSpace(asString(rawVal)))
		if pol != "off" && pol != "png" && pol != "jpeg" && pol != "auto" {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "image_format_policy must be one of off, png, jpeg, auto", "invalid_request_error")
			return
		}
		data["image_format_policy"] = pol
		reply["image_format_policy"] = pol
	}
	if rawVal, exists := payload["reserve_credits"]; exists {
		n, ok := parseStrictInt64(rawVal)
		if !ok || n < 0 || n > 1000000 {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "reserve_credits must be a non-negative integer", "invalid_request_error")
			return
		}
		data["reserve_credits"] = int(n)
		lim, _ := data["limits"].(map[string]any)
		if lim == nil {
			lim = map[string]any{}
		}
		lim["reserve_credits"] = int(n)
		data["limits"] = lim
		reply["reserve_credits"] = int(n)
	}
	if rawVal, exists := payload["model_reasoning_efforts"]; exists {
		cleaned, errMsg := cleanModelReasoningEfforts(rawVal)
		if errMsg != "" {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, errMsg, "invalid_request_error")
			return
		}
		data["model_reasoning_efforts"] = cleaned
		reply["model_reasoning_efforts"] = cleaned
	}

	// pricing_refresh_minutes / legacy pricing_refresh_hours.
	if _, hasMin := payload["pricing_refresh_minutes"]; hasMin {
		num, ok := parseStrictFloat(payload["pricing_refresh_minutes"])
		if !ok {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "pricing_refresh_minutes must be a number", "invalid_request_error")
			return
		}
		if num < 0 {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "pricing_refresh_minutes cannot be negative", "invalid_request_error")
			return
		}
		if num > maxPricingRefreshMinutes {
			num = maxPricingRefreshMinutes
		}
		data["pricing_refresh_minutes"] = num
		delete(data, "pricing_refresh_hours")
		reply["pricing_refresh_minutes"] = num
	} else if _, hasHr := payload["pricing_refresh_hours"]; hasHr {
		num, ok := parseStrictFloat(payload["pricing_refresh_hours"])
		if !ok {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "pricing_refresh_hours must be a number", "invalid_request_error")
			return
		}
		minutes := num * 60.0
		if minutes < 0 {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "pricing_refresh_minutes cannot be negative", "invalid_request_error")
			return
		}
		if minutes > maxPricingRefreshMinutes {
			minutes = maxPricingRefreshMinutes
		}
		data["pricing_refresh_minutes"] = minutes
		delete(data, "pricing_refresh_hours")
		reply["pricing_refresh_minutes"] = minutes
	}

	if v, ok := payload["credits_refresh_minutes"]; ok {
		num, okNum := parseStrictFloat(v)
		if !okNum {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "credits_refresh_minutes must be a number", "invalid_request_error")
			return
		}
		if num < 0 {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "credits_refresh_minutes cannot be negative", "invalid_request_error")
			return
		}
		if num > maxCreditsRefreshMinutes {
			num = maxCreditsRefreshMinutes
		}
		num = math.Round(num*100) / 100
		data["credits_refresh_minutes"] = num
		delete(data, "credits_refresh_hours")
		reply["credits_refresh_minutes"] = num
		reply["credits_refresh_hours"] = math.Round((num/60.0)*10000) / 10000
	} else if v, ok := payload["credits_refresh_hours"]; ok {
		num, okNum := parseStrictFloat(v)
		if !okNum {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "credits_refresh_hours must be a number", "invalid_request_error")
			return
		}
		if num < 0 {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "credits_refresh_hours cannot be negative", "invalid_request_error")
			return
		}
		if num > maxCreditsRefreshHours {
			num = maxCreditsRefreshHours
		}
		mins := math.Round(math.Min(num*60.0, maxCreditsRefreshMinutes)*100) / 100
		data["credits_refresh_hours"] = num
		data["credits_refresh_minutes"] = mins
		reply["credits_refresh_hours"] = num
		reply["credits_refresh_minutes"] = mins
	}

	if v, ok := payload["credits_refresh_after_chat"]; ok {
		b := asStrictBool(v)
		data["credits_refresh_after_chat"] = b
		reply["credits_refresh_after_chat"] = b
	}

	if v, ok := payload["section_max_height"]; ok {
		n, okInt := parseStrictWholeInt(v)
		if !okInt {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "section_max_height must be a whole number", "invalid_request_error")
			return
		}
		if n < 0 {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "section_max_height cannot be negative", "invalid_request_error")
			return
		}
		if n > maxSectionMaxHeight {
			n = maxSectionMaxHeight
		}
		data["section_max_height"] = n
		reply["section_max_height"] = n
	}

	if v, ok := payload["schedule"]; ok {
		if errMsg := applySchedulePatch(data, v, reply); errMsg != "" {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, errMsg, "invalid_request_error")
			return
		}
	}

	if v, ok := payload["ui_language"]; ok {
		s, okStr := v.(string)
		if !okStr || (s != "zh" && s != "zh-Hant" && s != "en") {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "ui_language must be zh, zh-Hant or en", "invalid_request_error")
			return
		}
		data["ui_language"] = s
		reply["ui_language"] = s
	}

	if v, ok := payload["auto_switch_products"]; ok {
		list, okList := v.([]any)
		if !okList {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "auto_switch_products must be a list of product ids", "invalid_request_error")
			return
		}
		clean := make([]string, 0, len(list))
		seen := map[string]bool{}
		for _, item := range list {
			s, okStr := item.(string)
			if !okStr || (s != "workbuddy" && s != "vscode" && s != "cli") {
				h.mu.Unlock()
				writeError(w, http.StatusBadRequest, fmt.Sprintf("unknown auto-switch product: %v", item), "invalid_request_error")
				return
			}
			if !seen[s] {
				seen[s] = true
				clean = append(clean, s)
			}
		}
		data["auto_switch_products"] = clean
		reply["auto_switch_products"] = clean
	}

	if v, ok := payload["identity"]; ok {
		obj, okObj := v.(map[string]any)
		if !okObj {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "identity must be an object", "invalid_request_error")
			return
		}
		if pdRaw, hasPD := obj["private_data"]; hasPD {
			pd := strings.ToLower(strings.TrimSpace(asString(pdRaw)))
			if pd == "" {
				pd = "auto"
			}
			if pd != "auto" && pd != "true" && pd != "false" {
				h.mu.Unlock()
				writeError(w, http.StatusBadRequest, "identity.private_data must be auto, true or false", "invalid_request_error")
				return
			}
			curID, _ := data["identity"].(map[string]any)
			if curID == nil {
				curID = map[string]any{}
			}
			curID["private_data"] = pd
			data["identity"] = curID
			reply["identity_private_data"] = pd
		}
	}

	if v, ok := payload["identity_versions"]; ok {
		if h.panelAuth != nil {
			pwd := asString(payload["panel_password"])
			if !h.panelAuth.VerifyPassword(pwd) {
				h.mu.Unlock()
				writeError(w, http.StatusUnauthorized, "invalid panel password", "invalid_request_error")
				return
			}
		}
		obj, okObj := v.(map[string]any)
		if !okObj {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "identity_versions must be an object", "invalid_request_error")
			return
		}
		clean, errMsg := cleanIdentityVersionsStrict(obj)
		if errMsg != "" {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, errMsg, "invalid_request_error")
			return
		}
		if len(clean) > 0 {
			data["identity_versions"] = clean
		} else {
			delete(data, "identity_versions")
		}
		reply["identity_versions"] = clean
	}

	if v, ok := payload["daily_chat_web_timeout"]; ok {
		n, okInt := parseStrictWholeInt(v)
		if !okInt || n < 1 || n > maxDailyChatWebTimeout {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, fmt.Sprintf("daily_chat_web_timeout must be an integer between 1 and %d", maxDailyChatWebTimeout), "invalid_request_error")
			return
		}
		data["daily_chat_web_timeout"] = n
		reply["daily_chat_web_timeout"] = n
	}

	if v, ok := payload["daily_chat_web_retry_backoff"]; ok {
		n, okInt := parseStrictWholeInt(v)
		if !okInt || n < 0 || n > maxDailyChatWebBackoff {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, fmt.Sprintf("daily_chat_web_retry_backoff must be an integer between 0 and %d", maxDailyChatWebBackoff), "invalid_request_error")
			return
		}
		data["daily_chat_web_retry_backoff"] = n
		reply["daily_chat_web_retry_backoff"] = n
	}

	if v, ok := payload["daily_chat_web_prompts"]; ok {
		switch v.(type) {
		case []any, string:
			cleaned := extractWebPrompts(v)
			data["daily_chat_web_prompts"] = cleaned
			reply["daily_chat_web_prompts"] = cleaned
		default:
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "daily_chat_web_prompts must be a list or newline string", "invalid_request_error")
			return
		}
	}

	if v, ok := payload["daily_chat_web_concurrency"]; ok {
		n, okInt := parseStrictWholeInt(v)
		if !okInt || n < 1 || n > maxDailyChatWebConcurrency {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, fmt.Sprintf("daily_chat_web_concurrency must be an integer between 1 and %d", maxDailyChatWebConcurrency), "invalid_request_error")
			return
		}
		data["daily_chat_web_concurrency"] = n
		reply["daily_chat_web_concurrency"] = n
	}

	if v, ok := payload["daily_chat_models"]; ok {
		models, errMsg := validateDailyChatModels(v)
		if errMsg != "" {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, errMsg, "invalid_request_error")
			return
		}
		if len(models) > 0 {
			data["daily_chat_models"] = models
		} else {
			delete(data, "daily_chat_models")
		}
		reply["daily_chat_models"] = models
	}

	if v, ok := payload["daily_chat_budget"]; ok {
		n, okInt := parseStrictWholeInt(v)
		if !okInt || n < 0 || n > maxDailyChatBudget {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, fmt.Sprintf("daily_chat_budget must be an integer between 0 and %d", maxDailyChatBudget), "invalid_request_error")
			return
		}
		data["daily_chat_budget"] = n
		reply["daily_chat_budget"] = n
	}

	if v, ok := payload["restriction_hold_seconds"]; ok {
		f, okNum := parseStrictFloat(v)
		if !okNum || f < 0 || f > maxRestrictionHoldSeconds {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "restriction_hold_seconds must be a non-negative number", "invalid_request_error")
			return
		}
		var stored any
		if math.Trunc(f) == f {
			stored = int(f)
		} else {
			stored = math.Round(f*10) / 10
		}
		data["restriction_hold_seconds"] = stored
		if h.pool != nil {
			h.pool.ClampRestrictionHolds(int(f))
		}
		reply["restriction_hold_seconds"] = stored
	}

	if v, ok := payload["account_max_concurrent"]; ok {
		n, okInt := parseStrictWholeInt(v)
		if !okInt {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "account_max_concurrent must be a whole number", "invalid_request_error")
			return
		}
		if n < 0 || n > maxAccountConcurrent {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, fmt.Sprintf("account_max_concurrent must be between 0 and %d", maxAccountConcurrent), "invalid_request_error")
			return
		}
		data["account_max_concurrent"] = n
		reply["account_max_concurrent"] = n
	}

	for _, capDef := range []struct {
		key string
		max int64
	}{
		{"log_db_max_rows", maxLogDBMaxRows},
		{"log_db_max_days", maxLogDBMaxDays},
		{"log_db_max_bytes", maxLogDBMaxBytes},
	} {
		if v, exists := payload[capDef.key]; exists {
			stored := parseClearableCap(v, capDef.max)
			data[capDef.key] = stored
			reply[capDef.key] = stored
		}
	}

	if v, ok := payload["hidden_pages"]; ok {
		list, okList := v.([]any)
		if !okList {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "hidden_pages must be a list of page keys", "invalid_request_error")
			return
		}
		for _, item := range list {
			if _, okStr := item.(string); !okStr {
				h.mu.Unlock()
				writeError(w, http.StatusBadRequest, "hidden_pages must be a list of page keys", "invalid_request_error")
				return
			}
		}
		cleaned := cleanPageKeys(list)
		data["hidden_pages"] = cleaned
		reply["hidden_pages"] = cleaned
	}

	if v, ok := payload["keep_backups"]; ok {
		n, okInt := parseStrictWholeInt(v)
		if !okInt {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "keep_backups must be an integer 0-3", "invalid_request_error")
			return
		}
		if n < 0 {
			n = 0
		}
		if n > maxKeepBackups {
			n = maxKeepBackups
		}
		data["keep_backups"] = n
		reply["keep_backups"] = n
		reply["pruned_backups"] = 0
	}

	if v, ok := payload["max_payload_mb"]; ok {
		n, okInt := parseStrictWholeInt(v)
		if !okInt || n < 1 || n > 256 {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "max_payload_mb must be an integer between 1 and 256", "invalid_request_error")
			return
		}
		data["max_payload_mb"] = n
		reply["max_payload_mb"] = n
	}

	if v, ok := payload["upstream"]; ok {
		obj, okObj := v.(map[string]any)
		if !okObj {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "upstream must be an object", "invalid_request_error")
			return
		}
		patch, errMsg := validateUpstreamPatch(obj)
		if errMsg != "" {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, errMsg, "invalid_request_error")
			return
		}
		data["upstream"] = deepMergeMaps(asMap(data["upstream"]), patch)
		reply["upstream"] = extractUpstreamConfig(data)
	}

	if v, ok := payload["usage"]; ok {
		obj, okObj := v.(map[string]any)
		if !okObj {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "usage must be an object", "invalid_request_error")
			return
		}
		patch, errMsg := validateUsagePatch(obj)
		if errMsg != "" {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, errMsg, "invalid_request_error")
			return
		}
		data["usage"] = deepMergeMaps(asMap(data["usage"]), patch)
		reply["usage"] = extractUsageConfig(data)
	}

	if v, ok := payload["prompt"]; ok {
		obj, okObj := v.(map[string]any)
		if !okObj {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "prompt must be an object", "invalid_request_error")
			return
		}
		patch, errMsg := validatePromptPatch(obj)
		if errMsg != "" {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, errMsg, "invalid_request_error")
			return
		}
		merged := extractPromptConfig(data)
		for k, pv := range patch {
			merged[k] = pv
		}
		data["prompt"] = merged
		reply["prompt"] = merged
	}

	if v, ok := payload["quota_scan_models"]; ok {
		if v != nil {
			list, okList := v.([]any)
			if !okList {
				h.mu.Unlock()
				writeError(w, http.StatusBadRequest, "quota_scan_models must be a list of model ids", "invalid_request_error")
				return
			}
			for _, item := range list {
				if item != nil {
					if _, okStr := item.(string); !okStr {
						h.mu.Unlock()
						writeError(w, http.StatusBadRequest, "quota_scan_models holds a non-string entry", "invalid_request_error")
						return
					}
				}
			}
			if len(list) > maxQuotaScanModels {
				h.mu.Unlock()
				writeError(w, http.StatusBadRequest, fmt.Sprintf("quota_scan_models cannot hold more than %d models", maxQuotaScanModels), "invalid_request_error")
				return
			}
		}
		cleaned := cleanQuotaScanModels(v)
		data["quota_scan_models"] = cleaned
		reply["quota_scan_models_saved"] = len(cleaned)
	}

	if v, ok := payload["media"]; ok {
		obj, okObj := v.(map[string]any)
		if !okObj {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, "media must be an object", "invalid_request_error")
			return
		}
		patch, errMsg := validateMediaPatch(obj)
		if errMsg != "" {
			h.mu.Unlock()
			writeError(w, http.StatusBadRequest, errMsg, "invalid_request_error")
			return
		}
		data["media"] = deepMergeMaps(asMap(data["media"]), patch)
		reply["media"] = extractMediaConfig(data)
	}

	if _, ok := payload["codearts"]; ok {
		reply["warning"] = "CodeArts is disabled in Go build"
	}

	if err := h.writeRawSettings(data); err != nil {
		h.mu.Unlock()
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("failed to save settings: %v", err), "server_error")
		return
	}

	if realmToPersist != "" {
		_ = h.persistActiveRealm(realmToPersist)
	}
	h.mu.Unlock()

	h.notifyChanged()
	h.logf("INFO", "settings", "panel settings saved")

	view := h.buildSettingsView()
	for k, v := range view {
		if _, exists := reply[k]; !exists {
			reply[k] = v
		}
	}
	reply["ok"] = true
	writeJSON(w, http.StatusOK, reply)
}

// HandleRevealKey serves GET /settings/reveal?id=... and POST /settings/reveal
// returning the raw API key secret for the requested key ID.
func (h *SettingsHandler) HandleRevealKey(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodGet && r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}

	wanted := strings.TrimSpace(r.URL.Query().Get("id"))
	var providedPassword string
	if r.Method == http.MethodPost {
		body, err := readJSONObjectBody(r, 64*1024)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON body", "invalid_request_error")
			return
		}
		if wanted == "" {
			wanted = strings.TrimSpace(asString(body["id"]))
		}
		providedPassword = asString(body["panel_password"])
		if providedPassword == "" {
			providedPassword = asString(body["password"])
		}
	}

	if h.panelAuth != nil {
		authed := h.panelAuth.IsPanelOK(r)
		if !authed && providedPassword != "" {
			authed = h.panelAuth.VerifyPassword(providedPassword)
		}
		if !authed {
			writeError(w, http.StatusUnauthorized, "panel password required", "invalid_request_error")
			return
		}
	}

	if wanted == "" {
		writeError(w, http.StatusBadRequest, "id is required", "invalid_request_error")
		return
	}

	raw, _ := h.readRawSettings()
	for _, entry := range loadNormalizedAPIKeys(raw, false) {
		if entry.ID == wanted {
			writeJSON(w, http.StatusOK, map[string]any{
				"id":  wanted,
				"key": entry.Key,
			})
			return
		}
	}

	if wanted == "launcher" && h.store != nil {
		if envKey := strings.TrimSpace(h.store.Snapshot().EnvAPIKey); envKey != "" {
			writeJSON(w, http.StatusOK, map[string]any{
				"id":  wanted,
				"key": envKey,
			})
			return
		}
	}

	writeError(w, http.StatusNotFound, "no such key", "invalid_request_error")
}

// HandleResetRestriction serves POST /settings/restriction/reset, immediately clearing
// any active realm-level restriction holds.
func (h *SettingsHandler) HandleResetRestriction(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	var realm string
	if body, err := readJSONObjectBody(r, 64*1024); err == nil {
		realm = strings.ToLower(strings.TrimSpace(asString(body["realm"])))
	}
	if h.pool != nil {
		h.pool.ResetRestrictionHolds(realm)
	}
	h.logf("INFO", "settings", "restriction hold cleared (realm=%s)", valueOr(realm, "all"))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                true,
		"message":           "风控连坐暂停已立即解除 / Restriction hold cleared",
		"restriction_holds": map[string]int{},
	})
}

// HandleRealm serves GET /realm and POST /realm (and /realm/switch).
func (h *SettingsHandler) HandleRealm(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "", http.MethodGet:
		current := h.currentRealm()
		writeJSON(w, http.StatusOK, map[string]any{
			"current": current,
			"options": []string{"intl", "cn"},
		})
	case http.MethodPost:
		payload, err := readJSONObjectBody(r, 64*1024)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON body", "invalid_request_error")
			return
		}
		target := strings.ToLower(strings.TrimSpace(asString(payload["realm"])))
		if target == "codearts" {
			writeError(w, http.StatusBadRequest, "codearts realm is not configured; CodeArts is disabled in Go build", "invalid_request_error")
			return
		}
		if target != "intl" && target != "cn" {
			writeError(w, http.StatusBadRequest, "realm must be intl or cn", "invalid_request_error")
			return
		}

		h.mu.Lock()
		persistErr := h.persistActiveRealm(target)
		// Keep default_realm in settings.json aligned if settings.json exists or already has it.
		if data, err := h.readRawSettings(); err == nil {
			if _, has := data["default_realm"]; has {
				data["default_realm"] = target
				_ = h.writeRawSettings(data)
			}
		}
		h.mu.Unlock()

		if persistErr != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("failed to persist active realm: %v", persistErr), "server_error")
			return
		}
		h.notifyChanged()
		h.logf("INFO", "settings", "switched active realm to %s", target)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":        true,
			"current":   target,
			"persisted": true,
		})
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
	}
}

func (h *SettingsHandler) currentRealm() string {
	if h.store != nil {
		r := h.store.Snapshot().DefaultRealm
		if r == "intl" || r == "cn" {
			return r
		}
	}
	if ar, err := readJSONMapFile(h.activeRealmPath()); err == nil {
		if r := strings.ToLower(strings.TrimSpace(asString(ar["realm"]))); r == "intl" || r == "cn" {
			return r
		}
	}
	if raw, err := h.readRawSettings(); err == nil {
		if r := strings.ToLower(strings.TrimSpace(asString(raw["default_realm"]))); r == "intl" || r == "cn" {
			return r
		}
	}
	return "intl"
}

func (h *SettingsHandler) persistActiveRealm(realm string) error {
	now := time.Now()
	doc := map[string]any{
		"realm":       realm,
		"updated_at":  float64(now.UnixNano()) / 1e9,
		"updated_iso": now.Format("2006-01-02 15:04:05"),
	}
	return writeJSONMapAtomic(h.accountsDir, h.activeRealmPath(), doc)
}

func (h *SettingsHandler) dailyChatRandomTimes(raw map[string]any) []string {
	today := time.Now().Format("2006-01-02")
	if stored, ok := raw["daily_chat_random"].(map[string]any); ok {
		if asString(stored["date"]) == today {
			if times := normalizeClockTimes(stored["times"]); len(times) == 2 {
				return times
			}
		}
	}
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	hour := 6 + rng.Intn(6)     // 06..11
	minute := 5 + rng.Intn(51)  // 05..55
	times := []string{
		fmt.Sprintf("%02d:%02d", hour, minute),
		fmt.Sprintf("%02d:%02d", (hour+12)%24, minute),
	}
	return times
}

// --- API key helpers ---

type storedAPIKey struct {
	ID               string
	Name             string
	Key              string
	Realm            string
	Models           []string
	Accounts         []string
	ConcurrencyLimit int
	Enabled          bool
	CreatedAt        string
	DeletedAt        string
	Source           string
}

func deterministicKeyID(secret string) string {
	sum := sha256.Sum256([]byte(secret))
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

func maskSecret(raw string) string {
	if len(raw) > 8 {
		return raw[:4] + "******" + raw[len(raw)-4:]
	}
	return strings.Repeat("*", len(raw))
}

func loadNormalizedAPIKeys(raw map[string]any, includeDeleted bool) []storedAPIKey {
	if rawList, ok := raw["api_keys"].([]any); ok {
		out := make([]storedAPIKey, 0, len(rawList))
		seenKeys := map[string]bool{}
		seenIDs := map[string]bool{}
		for _, item := range rawList {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			entry, valid := cleanStoredAPIKey(m)
			if !valid {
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
			if !includeDeleted && entry.DeletedAt != "" {
				continue
			}
			out = append(out, entry)
		}
		return out
	}

	if asBool(raw["api_key_set"]) {
		legacy := strings.TrimSpace(asString(raw["api_key"]))
		if legacy != "" {
			return []storedAPIKey{
				{
					ID:      "legacy",
					Name:    "默认（跟随面板切换）",
					Key:     legacy,
					Enabled: true,
					Source:  "panel",
				},
			}
		}
	}
	return nil
}

func cleanStoredAPIKey(m map[string]any) (storedAPIKey, bool) {
	key := strings.TrimSpace(asString(m["key"]))
	deletedAt := strings.TrimSpace(asString(m["deleted_at"]))
	if key == "" && deletedAt == "" {
		return storedAPIKey{}, false
	}
	realm := strings.ToLower(strings.TrimSpace(asString(m["realm"])))
	if realm != "" && realm != "intl" && realm != "cn" && realm != "codearts" {
		realm = ""
	}
	name := strings.TrimSpace(asString(m["name"]))
	if name == "" {
		name = "未命名"
	}
	id := strings.TrimSpace(asString(m["id"]))
	if id == "" {
		if key != "" {
			id = deterministicKeyID(key)
		} else {
			id = deterministicKeyID(name + "|" + deletedAt)
		}
	}
	conc := asLooseInt(m["concurrency_limit"])
	if conc == 0 {
		conc = asLooseInt(m["max_concurrency"])
	}
	if conc < 0 {
		conc = 0
	}
	enabled := true
	if deletedAt != "" {
		enabled = false
	} else if ev, exists := m["enabled"]; exists {
		if b, ok := ev.(bool); ok && !b {
			enabled = false
		}
	}
	createdAt := strings.TrimSpace(asString(m["created_at"]))
	if createdAt == "" && deletedAt == "" {
		createdAt = time.Now().Format("2006/01/02 15:04")
	}
	accountsRaw := m["accounts"]
	if accountsRaw == nil {
		accountsRaw = m["allowed_accounts"]
	}
	return storedAPIKey{
		ID:               id,
		Name:             name,
		Key:              key,
		Realm:            realm,
		Models:           cleanModelPatterns(m["models"]),
		Accounts:         cleanAccountRefs(accountsRaw),
		ConcurrencyLimit: conc,
		Enabled:          enabled,
		CreatedAt:        createdAt,
		DeletedAt:        deletedAt,
		Source:           "panel",
	}, true
}

func (k storedAPIKey) toMap() map[string]any {
	return map[string]any{
		"id":                k.ID,
		"name":              k.Name,
		"key":               k.Key,
		"realm":             k.Realm,
		"models":            nonNilStrings(k.Models),
		"accounts":          nonNilStrings(k.Accounts),
		"concurrency_limit": k.ConcurrencyLimit,
		"enabled":           k.Enabled,
		"created_at":        k.CreatedAt,
		"deleted_at":        k.DeletedAt,
	}
}

func (k storedAPIKey) retiredMap(nowStr string) map[string]any {
	delAt := k.DeletedAt
	if delAt == "" {
		delAt = nowStr
	}
	return map[string]any{
		"id":                k.ID,
		"name":              k.Name,
		"key":               "",
		"realm":             k.Realm,
		"models":            nonNilStrings(k.Models),
		"accounts":          nonNilStrings(k.Accounts),
		"concurrency_limit": 0,
		"enabled":           false,
		"created_at":        k.CreatedAt,
		"deleted_at":        delAt,
	}
}

func mergeAPIKeys(data map[string]any, rawList []any, upsert bool, deleteIDs []string) ([]map[string]any, int, string) {
	previous := loadNormalizedAPIKeys(data, true)
	existingByID := make(map[string]storedAPIKey, len(previous))
	liveSecretToID := make(map[string]string, len(previous))
	for _, old := range previous {
		existingByID[old.ID] = old
		if old.Key != "" && old.DeletedAt == "" {
			if _, exists := liveSecretToID[old.Key]; !exists {
				liveSecretToID[old.Key] = old.ID
			}
		}
	}

	dropSet := make(map[string]bool, len(deleteIDs))
	for _, id := range deleteIDs {
		dropSet[id] = true
	}

	nowStr := time.Now().Format("2006/01/02 15:04")
	cleaned := make([]map[string]any, 0, len(rawList)+len(previous))
	seenSecrets := map[string]bool{}
	seenIDs := map[string]bool{}
	liveCount := 0

	for _, rawItem := range rawList {
		item, ok := rawItem.(map[string]any)
		if !ok {
			return nil, 0, "each api key must be an object"
		}
		entryID := strings.TrimSpace(asString(item["id"]))
		stored, hasStored := existingByID[entryID]
		if hasStored && stored.DeletedAt != "" {
			hasStored = false
		}

		value := strings.TrimSpace(asString(item["key"]))
		if value == "" && hasStored {
			value = stored.Key
		}
		if value != "" && len(value) < 4 {
			return nil, 0, "api key must be at least 4 characters"
		}
		if value == "" {
			return nil, 0, "a key entry is empty - fill it in or remove the row"
		}

		var realm string
		if _, has := item["realm"]; has {
			realm = strings.ToLower(strings.TrimSpace(asString(item["realm"])))
		} else if hasStored {
			realm = stored.Realm
		}
		if realm == "codearts" {
			return nil, 0, "codearts realm is not configured; CodeArts is disabled in Go build"
		}
		if realm != "" && realm != "intl" && realm != "cn" {
			return nil, 0, "realm must be intl, cn or empty"
		}

		var models []string
		if mv, has := item["models"]; has {
			models = cleanModelPatterns(mv)
		} else if hasStored {
			models = stored.Models
		}

		var accounts []string
		if av, has := item["accounts"]; has {
			accounts = cleanAccountRefs(av)
		} else if av, has := item["allowed_accounts"]; has {
			accounts = cleanAccountRefs(av)
		} else if hasStored {
			accounts = stored.Accounts
		}

		var name string
		if nv, has := item["name"]; has {
			name = strings.TrimSpace(asString(nv))
		} else if hasStored {
			name = stored.Name
		}
		if name == "" {
			name = "未命名"
		}

		enabled := true
		if ev, has := item["enabled"]; has {
			if b, ok := ev.(bool); ok && !b {
				enabled = false
			}
		} else if hasStored {
			enabled = stored.Enabled
		}

		conc := 0
		if cv, has := item["concurrency_limit"]; has {
			conc = asLooseInt(cv)
		} else if cv, has := item["max_concurrency"]; has {
			conc = asLooseInt(cv)
		} else if hasStored {
			conc = stored.ConcurrencyLimit
		}
		if conc < 0 {
			conc = 0
		}

		createdAt := strings.TrimSpace(asString(item["created_at"]))
		if createdAt == "" && hasStored {
			createdAt = stored.CreatedAt
		}
		if createdAt == "" {
			createdAt = nowStr
		}

		if seenSecrets[value] {
			continue
		}
		seenSecrets[value] = true

		// Deterministic stable ID when empty; adopt existing live secret ID on upsert.
		if upsert && entryID == "" {
			if prevID, found := liveSecretToID[value]; found {
				entryID = prevID
			}
		}
		if entryID == "" {
			entryID = deterministicKeyID(value)
		}
		entryID = uniqueKeyID(entryID, seenIDs)
		seenIDs[entryID] = true

		entry := storedAPIKey{
			ID:               entryID,
			Name:             name,
			Key:              value,
			Realm:            realm,
			Models:           models,
			Accounts:         accounts,
			ConcurrencyLimit: conc,
			Enabled:          enabled,
			CreatedAt:        createdAt,
		}
		cleaned = append(cleaned, entry.toMap())
		liveCount++
	}

	// Preserve unmentioned live keys (in upsert mode) and retire deleted/omitted keys.
	for _, old := range previous {
		if seenIDs[old.ID] {
			continue
		}
		seenIDs[old.ID] = true
		if old.DeletedAt != "" {
			cleaned = append(cleaned, old.retiredMap(nowStr))
			continue
		}
		if upsert && !dropSet[old.ID] {
			if old.Key != "" && seenSecrets[old.Key] {
				cleaned = append(cleaned, old.retiredMap(nowStr))
				continue
			}
			if old.Key != "" {
				seenSecrets[old.Key] = true
			}
			cleaned = append(cleaned, old.toMap())
			liveCount++
			continue
		}
		cleaned = append(cleaned, old.retiredMap(nowStr))
	}

	return cleaned, liveCount, ""
}

// --- Settings extractors & validators ---

func extractLimits(raw map[string]any) map[string]any {
	out := make(map[string]any, len(limitKeys))
	storedLimits, _ := raw["limits"].(map[string]any)

	for _, key := range limitKeys {
		defGlobal := limitDefaults[key]
		entry := map[string]any{
			"global": defGlobal,
			"intl":   nil,
			"cn":     nil,
		}
		if storedLimits != nil {
			if sub, ok := storedLimits[key].(map[string]any); ok {
				if gv, has := sub["global"]; has && gv != nil {
					if n, okInt := parseLooseNonNegInt(gv); okInt {
						entry["global"] = n
					} else {
						entry["global"] = 0
					}
				}
				for _, scope := range []string{"intl", "cn"} {
					if ov, has := sub[scope]; has && ov != nil && ov != "" {
						if n, okInt := parseLooseNonNegInt(ov); okInt {
							entry[scope] = n
						}
					}
				}
				out[key] = entry
				continue
			}
		}
		if flat, has := raw[key]; has && flat != nil {
			if n, okInt := parseLooseNonNegInt(flat); okInt {
				entry["global"] = n
			}
		}
		out[key] = entry
	}
	return out
}

func limitGlobalInt(limits map[string]any, key string) int {
	if entry, ok := limits[key].(map[string]any); ok {
		if n, ok := entry["global"].(int); ok {
			return n
		}
	}
	return 0
}

func applyLimitsPatch(data map[string]any, payload map[string]any, reply map[string]any) string {
	var limitsPayload map[string]any
	if rawLim, exists := payload["limits"]; exists && rawLim != nil {
		m, ok := rawLim.(map[string]any)
		if !ok {
			return "limits must be an object"
		}
		limitsPayload = m
	}

	limits := extractLimits(data)
	touched := false

	for _, key := range limitKeys {
		var scopes map[string]any
		if limitsPayload != nil {
			if grouped, ok := limitsPayload[key].(map[string]any); ok {
				scopes = grouped
			}
		}
		if scopes == nil {
			if flat, exists := payload[key]; exists {
				scopes = map[string]any{"global": flat}
			}
		}
		if scopes == nil {
			continue
		}

		entry := limits[key].(map[string]any)
		for _, scope := range []string{"global", "intl", "cn"} {
			rawVal, exists := scopes[scope]
			if !exists {
				continue
			}
			if scope == "global" {
				n, okInt := parseStrictWholeInt(rawVal)
				if !okInt {
					return fmt.Sprintf("%s must be a whole number", key)
				}
				if n < 0 {
					return fmt.Sprintf("%s cannot be negative", key)
				}
				entry["global"] = n
			} else {
				if rawVal == nil || rawVal == "" {
					entry[scope] = nil
				} else {
					n, okInt := parseStrictWholeInt(rawVal)
					if !okInt {
						return fmt.Sprintf("%s must be a whole number", key)
					}
					if n < 0 {
						return fmt.Sprintf("%s cannot be negative", key)
					}
					entry[scope] = n
				}
			}
			touched = true
		}
		limits[key] = entry
		reply[key] = entry["global"]
	}

	if touched || limitsPayload != nil {
		data["limits"] = limits
		for _, key := range limitKeys {
			delete(data, key)
		}
		if limitsPayload != nil {
			reply["limits"] = limits
		}
	}
	return ""
}

func extractPricingRefreshMinutes(raw map[string]any) float64 {
	if v, has := raw["pricing_refresh_minutes"]; has && v != nil {
		if f, ok := parseLooseFloat(v); ok {
			if f <= 0 {
				return 0.0
			}
			return math.Min(f, maxPricingRefreshMinutes)
		}
		return defaultPricingRefreshMinutes
	}
	if v, has := raw["pricing_refresh_hours"]; has && v != nil {
		if f, ok := parseLooseFloat(v); ok {
			return math.Max(0.0, math.Min(f*60.0, maxPricingRefreshMinutes))
		}
	}
	return defaultPricingRefreshMinutes
}

func extractCreditsRefreshMinutes(raw map[string]any) float64 {
	if v, has := raw["credits_refresh_minutes"]; has && v != nil {
		if f, ok := parseLooseFloat(v); ok && f >= 0 {
			return math.Min(f, maxCreditsRefreshMinutes)
		}
	}
	if v, has := raw["credits_refresh_hours"]; has && v != nil {
		if f, ok := parseLooseFloat(v); ok && f >= 0 {
			return math.Min(f*60.0, maxCreditsRefreshMinutes)
		}
	}
	return defaultCreditsRefreshMinutes
}

func extractCreditsRefreshHours(raw map[string]any) float64 {
	if v, has := raw["credits_refresh_minutes"]; has && v != nil {
		if f, ok := parseLooseFloat(v); ok && f >= 0 {
			mins := math.Min(f, maxCreditsRefreshMinutes)
			return math.Round((mins/60.0)*10000) / 10000
		}
	}
	if v, has := raw["credits_refresh_hours"]; has && v != nil {
		if f, ok := parseLooseFloat(v); ok && f >= 0 {
			return math.Min(f, maxCreditsRefreshHours)
		}
	}
	return math.Round((defaultCreditsRefreshMinutes/60.0)*10000) / 10000
}

func extractSectionMaxHeight(raw map[string]any) int {
	v, has := raw["section_max_height"]
	if !has || v == nil {
		return defaultSectionMaxHeight
	}
	n, ok := parseStrictWholeInt(v)
	if !ok || n < 0 {
		return defaultSectionMaxHeight
	}
	if n > maxSectionMaxHeight {
		return maxSectionMaxHeight
	}
	return n
}

func extractKeepBackups(raw map[string]any) int {
	v, has := raw["keep_backups"]
	if !has || v == nil {
		return defaultKeepBackups
	}
	n, ok := parseStrictWholeInt(v)
	if !ok {
		return defaultKeepBackups
	}
	if n < 0 {
		return 0
	}
	if n > maxKeepBackups {
		return maxKeepBackups
	}
	return n
}

func extractUILanguage(raw map[string]any) string {
	s := asString(raw["ui_language"])
	if s == "zh" || s == "zh-Hant" || s == "en" {
		return s
	}
	return "zh"
}

func extractAutoSwitchProducts(raw map[string]any) []string {
	list, ok := raw["auto_switch_products"].([]any)
	if !ok {
		return append([]string(nil), autoSwitchProductsList...)
	}
	out := make([]string, 0, len(list))
	seen := map[string]bool{}
	for _, item := range list {
		s, ok := item.(string)
		if ok && (s == "workbuddy" || s == "vscode" || s == "cli") && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func extractIdentityVersions(raw map[string]any) map[string]string {
	out := map[string]string{}
	obj, ok := raw["identity_versions"].(map[string]any)
	if !ok {
		return out
	}
	for _, k := range identityVersionKeys {
		v := strings.TrimSpace(asString(obj[k]))
		if v == "" {
			continue
		}
		if len(v) > maxIdentityVersionLen || !identityVersionRe.MatchString(v) {
			return map[string]string{}
		}
		out[k] = v
	}
	return out
}

func cleanIdentityVersionsStrict(obj map[string]any) (map[string]string, string) {
	out := map[string]string{}
	for _, k := range identityVersionKeys {
		v := strings.TrimSpace(asString(obj[k]))
		if v == "" {
			continue
		}
		if len(v) > maxIdentityVersionLen || !identityVersionRe.MatchString(v) {
			return nil, fmt.Sprintf("identity_versions.%s must be a version string", k)
		}
		out[k] = v
	}
	return out, ""
}

func extractIdentityPrivateData(raw map[string]any) string {
	obj, ok := raw["identity"].(map[string]any)
	if !ok {
		return "auto"
	}
	v := strings.ToLower(strings.TrimSpace(asString(obj["private_data"])))
	if v == "auto" || v == "true" || v == "false" {
		return v
	}
	return "auto"
}

func extractRestrictionHoldSeconds(raw map[string]any) int {
	if v, has := raw["restriction_hold_seconds"]; has && v != nil {
		if f, ok := parseStrictFloat(v); ok && f >= 0 {
			return int(f)
		}
	}
	if envVal := strings.TrimSpace(os.Getenv("WB_RESTRICTION_HOLD_SECONDS")); envVal != "" {
		if f, err := strconv.ParseFloat(envVal, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			if f < 0 {
				return 0
			}
			return int(f)
		}
	}
	return config.DefaultRestrictionHoldSec
}

func extractMaxPayloadMB(raw map[string]any) *int {
	v, has := raw["max_payload_mb"]
	if !has || v == nil {
		return nil
	}
	n, ok := parseStrictWholeInt(v)
	if !ok || n < 1 || n > 256 {
		return nil
	}
	return &n
}

func extractUpstreamConfig(raw map[string]any) map[string]any {
	stored, _ := raw["upstream"].(map[string]any)
	out := map[string]any{
		"header_timeout_seconds": config.DefaultHeaderTimeoutSec,
		"idle_timeout_seconds":   config.DefaultIdleTimeoutSec,
		"device_token":           "",
		"device_token_file":      "",
	}
	if stored == nil {
		return out
	}
	if n, ok := parseStrictWholeInt(stored["header_timeout_seconds"]); ok && n >= 1 {
		out["header_timeout_seconds"] = n
	}
	if n, ok := parseStrictWholeInt(stored["idle_timeout_seconds"]); ok && n >= 1 {
		out["idle_timeout_seconds"] = n
	}
	if s, ok := stored["device_token"].(string); ok {
		out["device_token"] = strings.TrimSpace(s)
	}
	if s, ok := stored["device_token_file"].(string); ok {
		out["device_token_file"] = strings.TrimSpace(s)
	}
	return out
}

func validateUpstreamPatch(obj map[string]any) (map[string]any, string) {
	out := map[string]any{}
	for k, v := range obj {
		switch k {
		case "header_timeout_seconds", "idle_timeout_seconds":
			n, ok := parseStrictWholeInt(v)
			if !ok {
				return nil, fmt.Sprintf("%s must be a whole number of seconds", k)
			}
			if n < 1 {
				return nil, fmt.Sprintf("%s cannot be less than 1", k)
			}
			out[k] = n
		case "device_token", "device_token_file":
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Sprintf("%s must be a string", k)
			}
			out[k] = strings.TrimSpace(s)
		default:
			return nil, fmt.Sprintf("unknown upstream setting %q", k)
		}
	}
	return out, ""
}

func extractUsageConfig(raw map[string]any) map[string]any {
	stored, _ := raw["usage"].(map[string]any)
	out := map[string]any{
		"hour_keep_hours": defaultUsageHourKeep,
		"day_keep_days":   defaultUsageDayKeep,
	}
	if stored == nil {
		return out
	}
	if n, ok := parseStrictWholeInt(stored["hour_keep_hours"]); ok && n >= 1 && n <= maxUsageHourKeep {
		out["hour_keep_hours"] = n
	}
	if n, ok := parseStrictWholeInt(stored["day_keep_days"]); ok && n >= 1 && n <= maxUsageDayKeep {
		out["day_keep_days"] = n
	}
	return out
}

func validateUsagePatch(obj map[string]any) (map[string]any, string) {
	out := map[string]any{}
	limits := map[string]int{
		"hour_keep_hours": maxUsageHourKeep,
		"day_keep_days":   maxUsageDayKeep,
	}
	for k, v := range obj {
		maxVal, known := limits[k]
		if !known {
			return nil, fmt.Sprintf("unknown usage setting %q", k)
		}
		n, ok := parseStrictWholeInt(v)
		if !ok {
			return nil, fmt.Sprintf("%s must be a whole number", k)
		}
		if n < 1 {
			return nil, fmt.Sprintf("%s cannot be less than 1", k)
		}
		if n > maxVal {
			return nil, fmt.Sprintf("%s cannot be more than %d", k, maxVal)
		}
		out[k] = n
	}
	return out, ""
}

func extractPromptConfig(raw map[string]any) map[string]any {
	stored, _ := raw["prompt"].(map[string]any)
	mode := "passthrough"
	file := ""
	text := ""
	if stored != nil {
		m := strings.ToLower(strings.TrimSpace(asString(stored["mode"])))
		if m == "passthrough" || m == "custom" || m == "append" {
			mode = m
		}
		if s, ok := stored["file"].(string); ok {
			file = strings.TrimSpace(s)
		}
		if s, ok := stored["text"].(string); ok {
			text = s
		}
	}
	return map[string]any{
		"mode": mode,
		"file": file,
		"text": text,
	}
}

func validatePromptPatch(obj map[string]any) (map[string]any, string) {
	out := map[string]any{}
	for k, v := range obj {
		switch k {
		case "mode":
			s, ok := v.(string)
			if !ok {
				return nil, "prompt mode must be a string"
			}
			m := strings.ToLower(strings.TrimSpace(s))
			if m != "passthrough" && m != "custom" && m != "append" {
				return nil, "prompt mode must be passthrough, custom or append"
			}
			out["mode"] = m
		case "file":
			s, ok := v.(string)
			if !ok {
				return nil, "prompt file must be a string"
			}
			out["file"] = strings.TrimSpace(s)
		case "text":
			s, ok := v.(string)
			if !ok {
				return nil, "prompt text must be a string"
			}
			if len(s) > maxPromptTextBytes {
				return nil, fmt.Sprintf("prompt text cannot be more than %d bytes", maxPromptTextBytes)
			}
			out["text"] = s
		default:
			return nil, fmt.Sprintf("unknown prompt setting %q", k)
		}
	}
	return out, ""
}

func extractMediaConfig(raw map[string]any) map[string]any {
	stored, _ := raw["media"].(map[string]any)
	out := map[string]any{
		"enabled":               false,
		"realm":                 "cn",
		"identity":              "desktop",
		"image_max_per_minute":  6,
		"video_max_seconds":     15,
		"daily_credits_per_key": 0,
		"video_concurrency":     3,
	}
	if stored != nil {
		if b, ok := stored["enabled"].(bool); ok {
			out["enabled"] = b
		}
		if r := asString(stored["realm"]); r == "cn" || r == "intl" {
			out["realm"] = r
		}
		if id := asString(stored["identity"]); id == "desktop" || id == "cli" {
			out["identity"] = id
		}
		for _, k := range []string{"image_max_per_minute", "video_max_seconds", "daily_credits_per_key", "video_concurrency"} {
			if n, ok := parseStrictWholeInt(stored[k]); ok && n >= mediaMinimums[k] && n <= mediaLimits[k] {
				out[k] = n
			}
		}
	}
	if strings.TrimSpace(os.Getenv("WB_MEDIA_ENABLED")) == "1" {
		out["enabled"] = true
	}
	return out
}

func validateMediaPatch(obj map[string]any) (map[string]any, string) {
	out := map[string]any{}
	for k, v := range obj {
		switch k {
		case "enabled":
			b, ok := v.(bool)
			if !ok {
				return nil, "enabled must be true or false"
			}
			out[k] = b
		case "realm":
			s, ok := v.(string)
			if !ok || (s != "cn" && s != "intl") {
				return nil, "realm must be one of cn, intl"
			}
			out[k] = s
		case "identity":
			s, ok := v.(string)
			if !ok || (s != "desktop" && s != "cli") {
				return nil, "identity must be one of desktop, cli"
			}
			out[k] = s
		case "image_max_per_minute", "video_max_seconds", "daily_credits_per_key", "video_concurrency":
			n, ok := parseStrictWholeInt(v)
			if !ok {
				return nil, fmt.Sprintf("%s must be a whole number", k)
			}
			if n < mediaMinimums[k] {
				return nil, fmt.Sprintf("%s cannot be less than %d", k, mediaMinimums[k])
			}
			if n > mediaLimits[k] {
				return nil, fmt.Sprintf("%s cannot be more than %d", k, mediaLimits[k])
			}
			out[k] = n
		default:
			return nil, fmt.Sprintf("unknown media setting %q", k)
		}
	}
	return out, ""
}

func extractScheduleHours(raw map[string]any) map[string][]int {
	sched, _ := raw["schedule"].(map[string]any)
	out := make(map[string][]int, len(scheduleKeys))
	for _, k := range scheduleKeys {
		var hours []int
		if sched != nil {
			hours = normalizeHours(sched[k])
		}
		if len(hours) == 0 {
			hours = append([]int(nil), defaultScheduleHours[k]...)
		}
		out[k] = hours
	}
	return out
}

func extractDailyChatTimes(raw map[string]any) []string {
	sched, _ := raw["schedule"].(map[string]any)
	if sched == nil {
		return []string{}
	}
	times := normalizeClockTimes(sched["daily_chat"])
	if len(times) == 0 {
		return []string{}
	}
	return times
}

func applySchedulePatch(data map[string]any, rawSched any, reply map[string]any) string {
	obj, ok := rawSched.(map[string]any)
	if !ok {
		return "schedule must be an object"
	}
	cur, _ := data["schedule"].(map[string]any)
	merged := map[string]any{}
	for k, v := range cur {
		merged[k] = v
	}

	if dcVal, hasDC := obj["daily_chat"]; hasDC {
		isEmpty := false
		switch tv := dcVal.(type) {
		case nil:
			isEmpty = true
		case string:
			isEmpty = strings.TrimSpace(tv) == ""
		case []any:
			isEmpty = len(tv) == 0
		}
		if isEmpty {
			delete(merged, "daily_chat")
		} else {
			times := normalizeClockTimes(dcVal)
			if len(times) == 0 {
				return "schedule.daily_chat must be HH:MM times"
			}
			merged["daily_chat"] = times
		}
	}

	for _, key := range scheduleKeys {
		if hv, has := obj[key]; has {
			hours := normalizeHours(hv)
			if len(hours) == 0 {
				return fmt.Sprintf("schedule.%s must contain hours 0-23", key)
			}
			merged[key] = hours
		} else if _, exists := merged[key]; !exists {
			merged[key] = append([]int(nil), defaultScheduleHours[key]...)
		}
	}

	data["schedule"] = merged
	hoursOut := extractScheduleHours(data)
	reply["schedule"] = map[string]any{
		"checkin":    hoursOut["checkin"],
		"travel":     hoursOut["travel"],
		"keepalive":  hoursOut["keepalive"],
		"cat":        hoursOut["cat"],
		"daily_chat": extractDailyChatTimes(data),
	}
	return ""
}

func normalizeHours(v any) []int {
	var raw []string
	switch tv := v.(type) {
	case string:
		raw = strings.Split(tv, ",")
	case []any:
		for _, item := range tv {
			if _, isBool := item.(bool); isBool {
				continue
			}
			raw = append(raw, fmt.Sprint(item))
		}
	case []int:
		for _, item := range tv {
			raw = append(raw, strconv.Itoa(item))
		}
	default:
		return nil
	}
	set := map[int]bool{}
	for _, s := range raw {
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err == nil && n >= 0 && n <= 23 {
			set[n] = true
		}
	}
	if len(set) == 0 {
		return nil
	}
	out := make([]int, 0, len(set))
	for h := range set {
		out = append(out, h)
	}
	sort.Ints(out)
	return out
}

func normalizeClockTimes(v any) []string {
	var raw []string
	switch tv := v.(type) {
	case string:
		s := strings.TrimSpace(tv)
		if s == "" {
			return nil
		}
		raw = timeSplitRe.Split(s, -1)
	case []any:
		for _, item := range tv {
			raw = append(raw, fmt.Sprint(item))
		}
	case []string:
		raw = tv
	default:
		return nil
	}
	set := map[string]bool{}
	for _, item := range raw {
		text := strings.ReplaceAll(strings.TrimSpace(item), "：", ":")
		if text == "" {
			continue
		}
		parts := strings.Split(text, ":")
		if len(parts) != 2 {
			continue
		}
		h, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
		m, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
		if err1 == nil && err2 == nil && h >= 0 && h <= 23 && m >= 0 && m <= 59 {
			set[fmt.Sprintf("%02d:%02d", h, m)] = true
		}
	}
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for t := range set {
		out = append(out, t)
	}
	sort.Strings(out)
	if len(out) > defaultDailyChatTimesMax {
		out = out[:defaultDailyChatTimesMax]
	}
	return out
}

func extractModelAliases(raw map[string]any) map[string]string {
	aliases, ok := parseModelAliasesInput(raw["model_aliases"])
	if !ok {
		return map[string]string{}
	}
	return aliases
}

func parseModelAliasesInput(v any) (map[string]string, bool) {
	out := map[string]string{}
	if v == nil {
		return out, true
	}
	switch tv := v.(type) {
	case map[string]any:
		for src, dst := range tv {
			addAliasPair(out, src, dst)
		}
		return out, true
	case map[string]string:
		for src, dst := range tv {
			addAliasPair(out, src, dst)
		}
		return out, true
	case []any:
		for _, item := range tv {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			src := firstNonEmpty(asString(m["from"]), asString(m["alias"]), asString(m["name"]))
			dst := firstNonEmpty(asString(m["to"]), asString(m["target"]), asString(m["model"]))
			addAliasPair(out, src, dst)
		}
		return out, true
	default:
		return nil, false
	}
}

func addAliasPair(out map[string]string, src string, dst any) {
	if dst == nil {
		return
	}
	alias := strings.ToLower(strings.TrimSpace(src))
	model := strings.TrimSpace(fmt.Sprint(dst))
	if alias != "" && model != "" && alias != strings.ToLower(model) {
		out[alias] = model
	}
}

func extractWebPrompts(v any) []string {
	var raw []string
	switch tv := v.(type) {
	case string:
		s := strings.ReplaceAll(strings.ReplaceAll(tv, "\r\n", "\n"), "\r", "\n")
		raw = strings.Split(s, "\n")
	case []any:
		for _, item := range tv {
			raw = append(raw, fmt.Sprint(item))
		}
	case []string:
		raw = tv
	default:
		return []string{}
	}
	out := make([]string, 0, len(raw))
	seen := map[string]bool{}
	for _, line := range raw {
		p := strings.TrimSpace(line)
		if p == "" || len(p) > maxDailyChatWebPromptLen || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
		if len(out) >= maxDailyChatWebPrompts {
			break
		}
	}
	return out
}

func extractDailyChatModels(raw map[string]any) []string {
	if list, ok := raw["daily_chat_models"].([]any); ok {
		return cleanDailyChatModels(list)
	}
	var candidates []string
	if pref := strings.TrimSpace(asString(raw["daily_chat_model"])); pref != "" {
		candidates = append(candidates, pref)
	}
	if asStrictBool(raw["daily_chat_web_fallback"]) {
		switch fb := raw["daily_chat_web_fallback_models"].(type) {
		case string:
			for _, p := range strings.Split(strings.ReplaceAll(fb, "，", ","), ",") {
				candidates = append(candidates, p)
			}
		case []any:
			for _, item := range fb {
				candidates = append(candidates, fmt.Sprint(item))
			}
		}
	}
	if len(candidates) == 0 {
		return []string{}
	}
	asAny := make([]any, len(candidates))
	for i, c := range candidates {
		asAny[i] = c
	}
	return cleanDailyChatModels(asAny)
}

func cleanDailyChatModels(items []any) []string {
	out := make([]string, 0, len(items))
	seen := map[string]bool{}
	for _, item := range items {
		m := strings.TrimSpace(fmt.Sprint(item))
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		out = append(out, m)
		if len(out) >= maxDailyChatModels {
			break
		}
	}
	return out
}

func validateDailyChatModels(v any) ([]string, string) {
	var list []string
	switch tv := v.(type) {
	case string:
		for _, part := range regexp.MustCompile(`[,\n]`).Split(tv, -1) {
			if p := strings.TrimSpace(part); p != "" {
				list = append(list, p)
			}
		}
	case []any:
		for _, item := range tv {
			s, ok := item.(string)
			if !ok || len(s) > 64 || (s != "" && !modelIDRe.MatchString(s)) {
				return nil, "daily_chat_models entries must be model ids"
			}
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				list = append(list, trimmed)
			}
		}
	default:
		return nil, "daily_chat_models must be a list or comma string"
	}
	if len(list) > maxDailyChatModels {
		return nil, fmt.Sprintf("daily_chat_models cannot hold more than %d models", maxDailyChatModels)
	}
	out := make([]string, 0, len(list))
	seen := map[string]bool{}
	for _, m := range list {
		if len(m) > 64 || !modelIDRe.MatchString(m) {
			return nil, "daily_chat_models entries must be model ids"
		}
		if !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	return out, ""
}

func cleanPageKeys(v any) []string {
	list, ok := v.([]any)
	if !ok {
		if sl, ok := v.([]string); ok {
			list = make([]any, len(sl))
			for i, s := range sl {
				list[i] = s
			}
		} else {
			return []string{}
		}
	}
	out := make([]string, 0, len(list))
	seen := map[string]bool{}
	for _, item := range list {
		s, ok := item.(string)
		if !ok {
			continue
		}
		k := strings.TrimSpace(s)
		if !pageKeyRe.MatchString(k) || k == "settings" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, k)
		if len(out) >= maxHiddenPages {
			break
		}
	}
	return out
}

func cleanQuotaScanModels(v any) []string {
	var raw []string
	switch tv := v.(type) {
	case string:
		raw = listSplitRe.Split(tv, -1)
	case []any:
		for _, item := range tv {
			if item != nil {
				raw = append(raw, fmt.Sprint(item))
			}
		}
	case []string:
		raw = tv
	default:
		return []string{}
	}
	out := make([]string, 0, len(raw))
	seen := map[string]bool{}
	for _, item := range raw {
		m := strings.TrimSpace(item)
		if m != "" && !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	return out
}

func cleanModelPatterns(v any) []string {
	var raw []string
	switch tv := v.(type) {
	case string:
		raw = listSplitRe.Split(tv, -1)
	case []any:
		for _, item := range tv {
			if item != nil {
				raw = append(raw, fmt.Sprint(item))
			}
		}
	case []string:
		raw = tv
	default:
		return []string{}
	}
	out := make([]string, 0, len(raw))
	seen := map[string]bool{}
	for _, item := range raw {
		p := strings.ToLower(strings.TrimSpace(item))
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

func cleanAccountRefs(v any) []string {
	var raw []string
	switch tv := v.(type) {
	case string:
		raw = listSplitRe.Split(tv, -1)
	case []any:
		for _, item := range tv {
			if item != nil {
				raw = append(raw, fmt.Sprint(item))
			}
		}
	case []string:
		raw = tv
	default:
		return []string{}
	}
	out := make([]string, 0, len(raw))
	seen := map[string]bool{}
	for _, item := range raw {
		ref := strings.TrimSpace(item)
		if ref == "" || len(ref) > maxKeyAccountLen || seen[ref] {
			continue
		}
		seen[ref] = true
		out = append(out, ref)
		if len(out) >= maxKeyAccounts {
			break
		}
	}
	return out
}

func extractNullableCap(raw map[string]any, key string, defaultVal *int, hardMax int64) any {
	val, exists := raw[key]
	if !exists {
		if defaultVal == nil {
			return nil
		}
		return *defaultVal
	}
	if val == nil {
		return nil
	}
	n, ok := parseStrictInt64(val)
	if !ok || n <= 0 {
		if defaultVal == nil {
			return nil
		}
		return *defaultVal
	}
	if n > hardMax {
		n = hardMax
	}
	return n
}

func parseClearableCap(val any, hardMax int64) any {
	if val == nil || val == "" {
		return nil
	}
	if _, isBool := val.(bool); isBool {
		return nil
	}
	n, ok := parseLooseInt64(val)
	if !ok || n <= 0 {
		return nil
	}
	if n > hardMax {
		n = hardMax
	}
	return n
}

// --- Shared JSON, file, and primitive helpers ---

func readJSONMapFile(path string) (map[string]any, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]any{}, nil
		}
		return nil, err
	}
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("settings file corrupt (%s): %w", filepath.Base(path), err)
	}
	if m == nil {
		return nil, fmt.Errorf("settings file corrupt (%s): top-level JSON value must be an object", filepath.Base(path))
	}
	return m, nil
}

func writeJSONMapAtomic(dir, targetPath string, data map[string]any) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(data); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, filepath.Base(targetPath)+".*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(buf.Bytes()); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if prev, rerr := os.ReadFile(targetPath); rerr == nil && len(bytes.TrimSpace(prev)) > 0 {
		_ = os.WriteFile(targetPath+".bak", prev, 0o600)
	}
	if err := os.Rename(tmpName, targetPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func readJSONBodyAny(r *http.Request, maxBytes int64) (any, error) {
	if r == nil || r.Body == nil {
		return map[string]any{}, nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, errors.New("body too large")
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out any
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	if out == nil {
		return map[string]any{}, nil
	}
	return out, nil
}

func readJSONObjectBody(r *http.Request, maxBytes int64) (map[string]any, error) {
	val, err := readJSONBodyAny(r, maxBytes)
	if err != nil {
		return nil, err
	}
	m, ok := val.(map[string]any)
	if !ok {
		return nil, errors.New("expected JSON object")
	}
	return m, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		http.Error(w, `{"error":{"message":"marshal failed"}}`, http.StatusInternalServerError)
		return
	}
	body := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func writeError(w http.ResponseWriter, status int, msg, errType string) {
	if errType == "" {
		errType = "invalid_request_error"
	}
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    errType,
		},
	})
}

func deepMergeMaps(base, patch map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(patch))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range patch {
		if pv, okP := v.(map[string]any); okP {
			if bv, okB := out[k].(map[string]any); okB {
				out[k] = deepMergeMaps(bv, pv)
				continue
			}
		}
		out[k] = v
	}
	return out
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func asBool(v any) bool {
	b, _ := v.(bool)
	return b
}

func asStrictBool(v any) bool {
	b, ok := v.(bool)
	return ok && b
}

func asBoolDefaultTrue(v any) bool {
	if v == nil {
		return true
	}
	b, ok := v.(bool)
	if !ok {
		return false
	}
	return b
}

func asLooseInt(v any) int {
	n, ok := parseLooseInt64(v)
	if !ok {
		return 0
	}
	return int(n)
}

func parseStrictWholeInt(v any) (int, bool) {
	n, ok := parseStrictInt64(v)
	if !ok {
		return 0, false
	}
	return int(n), true
}

func parseStrictInt64(v any) (int64, bool) {
	switch tv := v.(type) {
	case int:
		return int64(tv), true
	case int64:
		return tv, true
	case json.Number:
		if n, err := tv.Int64(); err == nil {
			return n, true
		}
		if f, err := tv.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f {
			if f >= math.MinInt64 && f <= math.MaxInt64 {
				return int64(f), true
			}
		}
	case float64:
		if !math.IsNaN(tv) && !math.IsInf(tv, 0) && math.Trunc(tv) == tv {
			return int64(tv), true
		}
	}
	return 0, false
}

func parseLooseInt64(v any) (int64, bool) {
	if n, ok := parseStrictInt64(v); ok {
		return n, true
	}
	if s, ok := v.(string); ok {
		s = strings.TrimSpace(s)
		if s == "" {
			return 0, false
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n, true
		}
	}
	return 0, false
}

func parseLooseNonNegInt(v any) (int, bool) {
	n, ok := parseLooseInt64(v)
	if !ok || n < 0 {
		return 0, false
	}
	return int(n), true
}

func parseStrictFloat(v any) (float64, bool) {
	switch tv := v.(type) {
	case int:
		return float64(tv), true
	case int64:
		return float64(tv), true
	case float64:
		if !math.IsNaN(tv) && !math.IsInf(tv, 0) {
			return tv, true
		}
	case json.Number:
		if f, err := tv.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return f, true
		}
	}
	return 0, false
}

func parseLooseFloat(v any) (float64, bool) {
	if f, ok := parseStrictFloat(v); ok {
		return f, true
	}
	if s, ok := v.(string); ok {
		if f, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return f, true
		}
	}
	return 0, false
}

func extractIntInRange(v any, minVal, maxVal, fallback int) int {
	n, ok := parseStrictWholeInt(v)
	if !ok || n < minVal || n > maxVal {
		return fallback
	}
	return n
}

func nonNilStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func copyStringMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func copyIntMap(in map[string]int) map[string]int {
	out := make(map[string]int, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func intPtr(v int) *int {
	return &v
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func valueOr(s, fallback string) string {
	if strings.TrimSpace(s) != "" {
		return s
	}
	return fallback
}


func extractCheckinDelay(raw map[string]any, key string, def float64) float64 {
	if v, ok := parseStrictFloat(raw[key]); ok && v >= 0 && v <= 60 {
		return v
	}
	return def
}

func extractCheckinJitter(raw map[string]any) int {
	if n, ok := parseStrictInt64(raw["checkin_jitter_minutes"]); ok && n >= 0 && n <= 55 {
		return int(n)
	}
	return 0
}

func extractImageFormatPolicy(raw map[string]any) string {
	pol := strings.ToLower(strings.TrimSpace(os.Getenv("IMAGE_FORMAT_POLICY")))
	if pol == "" {
		pol = strings.ToLower(strings.TrimSpace(asString(raw["image_format_policy"])))
	}
	switch pol {
	case "off", "png", "jpeg", "auto":
		return pol
	default:
		return "auto"
	}
}

func extractReserveCredits(raw map[string]any) int {
	if n, ok := parseStrictInt64(raw["reserve_credits"]); ok && n >= 0 {
		return int(n)
	}
	if lim, ok := raw["limits"].(map[string]any); ok && lim != nil {
		if n, ok := parseStrictInt64(lim["reserve_credits"]); ok && n >= 0 {
			return int(n)
		}
	}
	return 0
}

func extractModelReasoningEfforts(raw map[string]any) map[string]any {
	cleaned, _ := cleanModelReasoningEfforts(raw["model_reasoning_efforts"])
	if cleaned == nil {
		return map[string]any{}
	}
	return cleaned
}

func cleanModelReasoningEfforts(raw any) (map[string]any, string) {
	if raw == nil {
		return map[string]any{}, ""
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, "model_reasoning_efforts must be an object"
	}
	validEfforts := map[string]bool{
		"none": true, "minimal": true, "low": true, "medium": true, "high": true, "xhigh": true, "max": true,
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		mk := strings.TrimSpace(k)
		if mk == "" {
			continue
		}
		switch rv := v.(type) {
		case nil:
			continue
		case string:
			eff := strings.ToLower(strings.TrimSpace(rv))
			if eff == "" {
				continue
			}
			if !validEfforts[eff] {
				return nil, fmt.Sprintf("invalid reasoning effort %q for model %q", eff, mk)
			}
			out[mk] = map[string]any{"effort": eff, "force": false}
		case map[string]any:
			eff := strings.ToLower(strings.TrimSpace(asString(rv["effort"])))
			if eff == "" {
				continue
			}
			if !validEfforts[eff] {
				return nil, fmt.Sprintf("invalid reasoning effort %q for model %q", eff, mk)
			}
			force, _ := rv["force"].(bool)
			out[mk] = map[string]any{"effort": eff, "force": force}
		default:
			return nil, fmt.Sprintf("invalid rule for model %q", mk)
		}
	}
	return out, ""
}
