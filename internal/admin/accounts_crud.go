package admin

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"workbuddy2api-go/internal/account"
	"workbuddy2api-go/internal/config"
	"workbuddy2api-go/internal/identity"
	"workbuddy2api-go/internal/logbus"
)

const (
	exportFormat  = "workbuddy-accounts"
	exportVersion = 1
)

var (
	safeUIDRe = regexp.MustCompile(`[^A-Za-z0-9_-]`)
	cnMarkers = []string{"copilot.tencent.com", "codebuddy.cn", "workbuddy.cn"}
	inMarkers = []string{"workbuddy.ai", "codebuddy.ai"}
)

// AccountsCRUD serves account listing, mutation, product switching, deletion,
// export, and import endpoints for dashboard.html.
type AccountsCRUD struct {
	accountsDir string
	pool        *account.Pool
	store       *config.Store
	maskPhone   func(string) string
	logBus      *logbus.Bus
}

// NewAccountsCRUD constructs an AccountsCRUD handler. If maskPhone is nil,
// logbus.MaskPhones is used by default.
func NewAccountsCRUD(
	accountsDir string,
	pool *account.Pool,
	store *config.Store,
	maskPhone func(string) string,
) *AccountsCRUD {
	if maskPhone == nil {
		maskPhone = logbus.MaskPhones
	}
	return &AccountsCRUD{
		accountsDir: accountsDir,
		pool:        pool,
		store:       store,
		maskPhone:   maskPhone,
	}
}

// WithLogBus attaches an optional logbus.Bus for account operation logs.
func (c *AccountsCRUD) WithLogBus(bus *logbus.Bus) *AccountsCRUD {
	c.logBus = bus
	return c
}

func (c *AccountsCRUD) logf(level, tag, format string, args ...any) {
	if c.logBus != nil {
		c.logBus.Logf(level, tag, format, args...)
	}
}

func (c *AccountsCRUD) maskText(s string) string {
	if s == "" || c.maskPhone == nil {
		return s
	}
	return c.maskPhone(s)
}

func (c *AccountsCRUD) defaultRealm() string {
	if c.store != nil {
		if r := c.store.Snapshot().DefaultRealm; r == "intl" || r == "cn" {
			return r
		}
	}
	return "intl"
}

// AccountView builds the JSON object expected by dashboard.html's renderAccounts().
// Nickname is phone-masked via maskPhone, cached disk metadata (credits, lastCheckin,
// lastDailyChat, lastActivityReport, addedAt) is surfaced cleanly from Pool's snapshot,
// and machineId/sessionId are derived deterministically via identity.DeriveID.
func (c *AccountsCRUD) AccountView(a *account.Account) map[string]any {
	if a == nil {
		return nil
	}
	snap := a.ViewSnapshot()
	now := float64(time.Now().Unix())

	nick := strings.TrimSpace(snap.Nickname)
	if nick == "" {
		if len(snap.UID) >= 8 {
			nick = snap.UID[:8]
		} else if snap.UID != "" {
			nick = snap.UID
		} else {
			nick = "?"
		}
	}
	nick = c.maskText(nick)

	exp := snap.ExpiresAt
	isExpired := snap.TokenExpired || snap.AccessToken == "" || (!snap.IsAPIKey && exp > 0 && exp <= now)

	var expiresIn any
	var daysLeft any
	if isExpired {
		expiresIn = "expired"
		daysLeft = 0.0
	} else if exp > 0 {
		delta := exp - now
		expiresIn = humanDelta(delta)
		daysLeft = math.Round((delta/86400.0)*10) / 10
	}

	deadline := math.Max(snap.CooldownUntil, math.Max(snap.BalanceUntil, snap.BreakerUntil))
	inCooldown := deadline > now
	var cooldownFor any
	if inCooldown {
		rem := math.Round(deadline - now)
		if rem > 0 {
			cooldownFor = int64(rem)
		}
	}

	var restrictedFor any
	if snap.RestrictedUntil > now {
		rem := math.Round(snap.RestrictedUntil - now)
		if rem > 0 {
			restrictedFor = int64(rem)
		}
	}

	var breakerFor any
	if snap.BreakerUntil > now {
		rem := math.Round(snap.BreakerUntil - now)
		if rem > 0 {
			breakerFor = int64(rem)
		}
	}

	var lastFailFor any
	if snap.LastFailAt > 0 {
		lastFailFor = int64(math.Round(math.Max(0, now-snap.LastFailAt)))
	}

	activeModelCooldowns := map[string]int64{}
	for mid, until := range snap.ModelCooldowns {
		if until > now {
			activeModelCooldowns[mid] = int64(math.Round(until - now))
		}
	}

	modelCapsOut := map[string]any{}
	for k, v := range snap.ModelCapsRaw {
		modelCapsOut[k] = v
	}
	for mid, until := range snap.ModelCaps {
		if _, exists := modelCapsOut[mid]; !exists && until > 0 {
			modelCapsOut[mid] = until
		}
	}

	var creditsVal any
	if snap.Credits != nil {
		creditsVal = snap.Credits
	}
	lastCheckin := snap.LastCheckin
	lastDailyChat := snap.LastDailyChat
	lastActivityReport := snap.LastActivityReport
	addedAt := snap.AddedAt

	var lastErrDetail any
	if snap.LastErrorDetail != "" {
		lastErrDetail = c.maskText(snap.LastErrorDetail)
	}

	weight := snap.Weight
	if weight <= 0 {
		weight = 1
	}
	maxConc := snap.MaxConcurrency
	if maxConc <= 0 {
		maxConc = account.DefaultMaxConcurrency
	}

	var fileName any
	if snap.Path != "" {
		fileName = filepath.Base(snap.Path)
	}

	usesEnterprise := snap.IsAPIKey || snap.EnterpriseID != ""
	globalReserve := 0
	if c.store != nil {
		globalReserve = c.store.Snapshot().ReserveCredits
	}
	effReserve := a.EffectiveReserveCredits(globalReserve)
	reserveBlocked := a.IsReserveBlocked(globalReserve)
	var reserveOverrideVal any
	if snap.ReserveCreditsOverride != nil {
		reserveOverrideVal = *snap.ReserveCreditsOverride
	}
	ready := a.Ready("", now) && !reserveBlocked

	expSec, hasExp := a.ExpiringSeconds(now)
	var expiringSeconds any
	if hasExp {
		expiringSeconds = int64(expSec)
	}
	return map[string]any{
		"uid":                snap.UID,
		"expiringSeconds":    expiringSeconds,
		"nickname":           nick,
		"domain":             snap.Domain,
		"realm":              snap.Realm,
		"platform":           snap.Platform,
		"product":            snap.Product,
		"enterpriseId":       snap.EnterpriseID,
		"enabled":            snap.Enabled,
		"tasksEnabled":       snap.TasksEnabled,
		"weight":             weight,
		"maxConcurrency":     maxConc,
		"inflight":           snap.Inflight,
		"note":               c.maskText(snap.Note),
		"disabledModels":     nonNilStrings(snap.DisabledModels),
		"modelCaps":          modelCapsOut,
		"source":             snap.Source,
		"apiKey":             snap.IsAPIKey,
		"isApiKey":           snap.IsAPIKey,
		"credentialMask":     credentialMask(snap.IsAPIKey, snap.AccessToken),
		"proxySlot":          snap.ProxySlot,
		"proxy":              snap.Proxy,
		"expiresAt":          exp,
		"expiresIn":          expiresIn,
		"daysLeft":           daysLeft,
		"ready":              ready,
		"tokenExpired":       isExpired,
		"needRelogin":        isExpired,
		"hasRefreshToken":    snap.RefreshToken != "",
		"lastError":          c.maskText(snap.LastError),
		"lastErrorDetail":    lastErrDetail,
		"inCooldown":         inCooldown,
		"cooldownUntil":      snap.CooldownUntil,
		"cooldownFor":        cooldownFor,
		"restrictedUntil":    snap.RestrictedUntil,
		"restrictedFor":      restrictedFor,
		"modelCooldowns":     activeModelCooldowns,
		"softStreak":         snap.SoftStreak,
		"unscopedStreak":     snap.UnscopedStreak,
		"breakerFor":         breakerFor,
		"degradeFor":         nil,
		"fails":              snap.Fails,
		"failWindow":         int(account.DefaultFailWindow),
		"lastFailFor":        lastFailFor,
		"addedAt":            addedAt,
		"file":               fileName,
		"credits":            creditsVal,
		"tier":               snap.Tier,
		"reserveCredits":         effReserve,
		"reserveCreditsOverride": reserveOverrideVal,
		"reserveBlocked":         reserveBlocked,
		"lastAuthError":          c.maskText(snap.LastAuthError),
		"lastAuthErrorAt":        snap.LastAuthErrorAt,
		"dailyTokenLimit":    0,
		"dailyTokensToday":   nil,
		"dailyLimitBlocked":  false,
		"dailyCreditLimit":   0,
		"dailyCreditsToday":  nil,
		"creditLimitReached": false,
		"modelDailyTokenLimit": 0,
		"modelDailyTokens":   nil,
		"lastCheckin":        lastCheckin,
		"lastDailyChat":      lastDailyChat,
		"lastActivityReport": lastActivityReport,
		"canCheckin":         snap.Realm == "cn" && !usesEnterprise,
		"canDailyChat":       snap.Realm == "intl",
		"canReportActivity":  (snap.Realm == "cn" || snap.Realm == "intl") && !usesEnterprise,
		"machineId":          identity.DeriveID(snap.UID, "machine"),
		"sessionId":          identity.SessionID(snap.UID),
	}
}

func (c *AccountsCRUD) listAccountViews(realm string) []map[string]any {
	if c.pool == nil {
		return []map[string]any{}
	}
	all := c.pool.ListSnapshot()
	out := make([]map[string]any, 0, len(all))
	filterRealm := strings.ToLower(strings.TrimSpace(realm))
	for _, a := range all {
		if filterRealm != "" && filterRealm != "all" && a.RealmValue() != filterRealm {
			continue
		}
		out = append(out, c.AccountView(a))
	}
	return out
}

// HandleListAccounts serves GET /accounts?realm=...(&compact=1).
// When compact=1, verbose per-account credits.packages arrays are stripped to keep
// list responses ~10x smaller for fast panel rendering over WAN links.
func (c *AccountsCRUD) HandleListAccounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	realm := strings.TrimSpace(r.URL.Query().Get("realm"))
	if realm == "" {
		realm = c.defaultRealm()
	}
	compact := r.URL.Query().Get("compact") == "1"
	usable := 0
	if c.pool != nil {
		usable = c.pool.CountReady("", "", nil)
	}
	views := c.listAccountViews(realm)
	if compact {
		for _, v := range views {
			if cred, ok := v["credits"].(map[string]any); ok && cred != nil {
				slim := make(map[string]any, 6)
				for _, k := range []string{"remain", "size", "used", "checkin", "updated_at", "is_paid_user"} {
					if val, exists := cred[k]; exists {
						slim[k] = val
					}
				}
				v["credits"] = slim
			}
			delete(v, "lastErrorDetail")
			delete(v, "tier")
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"accounts": views,
		"storage":  c.accountsDir,
		"usable":   usable,
	})
}

// HandleSetAccount serves POST /accounts/set, atomically patching an account's
// persisted fields on disk and reloading the pool.
func (c *AccountsCRUD) HandleSetAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	if c.pool == nil {
		writeError(w, http.StatusServiceUnavailable, "account pool unavailable", "server_error")
		return
	}
	payload, err := readJSONObjectBody(r, 1024*1024)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body", "invalid_request_error")
		return
	}
	uid := strings.TrimSpace(asString(payload["uid"]))
	if uid == "" {
		writeError(w, http.StatusBadRequest, "uid required", "invalid_request_error")
		return
	}

	acc := c.pool.Get(uid)
	if acc == nil {
		writeError(w, http.StatusNotFound, "no such account", "invalid_request_error")
		return
	}

	// Validate inputs up-front before touching disk.
	var (
		hasProxySlot      bool
		proxySlotVal      string
		hasProxy          bool
		proxyVal          string
		hasEnabled        bool
		enabledVal        bool
		hasTasksEnabled   bool
		tasksEnabledVal   bool
		hasWeight         bool
		weightVal         int
		hasMaxConc        bool
		maxConcVal        int
		hasNote           bool
		noteVal           string
		hasDisabledModels bool
		disabledModelsVal []string
		hasProduct        bool
		productVal        string
		hasReserveOv      bool
		reserveOvVal      *int
	)

	if v, ok := payload["proxySlot"]; ok {
		hasProxySlot = true
		proxySlotVal = strings.TrimSpace(asString(v))
	}
	if v, ok := payload["proxy"]; ok {
		hasProxy = true
		proxyVal = config.NormalizeProxyURL(asString(v))
	}
	if v, ok := payload["enabled"]; ok {
		hasEnabled = true
		enabledVal = asBool(v)
	}
	if v, ok := payload["tasksEnabled"]; ok {
		hasTasksEnabled = true
		tasksEnabledVal = asBool(v)
	}
	if v, ok := payload["weight"]; ok {
		n, okInt := parseLooseInt64(v)
		if !okInt {
			writeError(w, http.StatusBadRequest, "weight must be an integer between 1 and 100", "invalid_request_error")
			return
		}
		if n < 1 || n > 100 {
			writeError(w, http.StatusBadRequest, "weight out of range (1-100)", "invalid_request_error")
			return
		}
		hasWeight = true
		weightVal = int(n)
	}
	if v, ok := payload["maxConcurrency"]; ok {
		n, okInt := parseLooseInt64(v)
		if !okInt {
			writeError(w, http.StatusBadRequest, "maxConcurrency must be an integer between 1 and 200", "invalid_request_error")
			return
		}
		if n < 1 || n > 200 {
			writeError(w, http.StatusBadRequest, "maxConcurrency out of range (1-200)", "invalid_request_error")
			return
		}
		hasMaxConc = true
		maxConcVal = int(n)
	}
	if v, ok := payload["note"]; ok {
		hasNote = true
		s := strings.TrimSpace(asString(v))
		if len(s) > 200 {
			s = s[:200]
		}
		noteVal = s
	}
	if v, ok := payload["disabledModels"]; ok {
		hasDisabledModels = true
		disabledModelsVal = cleanModelPatterns(v)
	}
	if v, ok := payload["product"]; ok {
		p := strings.ToLower(strings.TrimSpace(asString(v)))
		if p != "workbuddy" && p != "vscode" && p != "cli" {
			writeError(w, http.StatusBadRequest, "product must be 'workbuddy', 'vscode', or 'cli'", "invalid_request_error")
			return
		}
		hasProduct = true
		productVal = p
	}
	if v, ok := payload["reserveCreditsOverride"]; ok {
		hasReserveOv = true
		if v == nil || strings.TrimSpace(asString(v)) == "" {
			reserveOvVal = nil
		} else {
			n, okInt := parseLooseInt64(v)
			if !okInt || n < 0 || n > 1000000 {
				writeError(w, http.StatusBadRequest, "reserveCreditsOverride must be null or a non-negative integer", "invalid_request_error")
				return
			}
			iv := int(n)
			reserveOvVal = &iv
		}
	}

	if !hasProxySlot && !hasProxy && !hasEnabled && !hasTasksEnabled && !hasWeight && !hasMaxConc && !hasNote && !hasDisabledModels && !hasProduct && !hasReserveOv {
		writeError(w, http.StatusBadRequest,
			"nothing to update: pass 'enabled', 'tasksEnabled', 'proxy', 'proxySlot', 'weight', 'maxConcurrency', 'note', 'disabledModels', 'product' or 'reserveCreditsOverride'",
			"invalid_request_error")
		return
	}

	err = acc.PatchFile(func(raw map[string]any) {
		if hasProxySlot {
			raw["proxySlot"] = proxySlotVal
		}
		if hasProxy {
			raw["proxy"] = proxyVal
		}
		if hasEnabled {
			raw["enabled"] = enabledVal
			if !hasTasksEnabled {
				raw["tasksEnabled"] = enabledVal
			}
		}
		if hasTasksEnabled {
			raw["tasksEnabled"] = tasksEnabledVal
		}
		if hasWeight {
			raw["weight"] = weightVal
		}
		if hasMaxConc {
			raw["maxConcurrency"] = maxConcVal
		}
		if hasNote {
			raw["note"] = noteVal
		}
		if hasDisabledModels {
			raw["disabledModels"] = nonNilStrings(disabledModelsVal)
		}
		if hasProduct {
			raw["product"] = productVal
		}
		if hasReserveOv {
			if reserveOvVal == nil {
				delete(raw, "reserveCreditsOverride")
			} else {
				raw["reserveCreditsOverride"] = *reserveOvVal
			}
		}
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("failed to update account: %v", err), "server_error")
		return
	}
	if hasEnabled && enabledVal {
		acc.ClearError()
	}
	if err := c.pool.Reload(); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("failed to reload pool: %v", err), "server_error")
		return
	}

	updated := c.pool.Get(uid)
	c.logf("INFO", "accounts", "account %s updated", shortUID(uid))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"account": c.AccountView(updated),
	})
}

// HandleBatchDelete serves POST /accounts/batch-delete, removing multiple
// account files by UID in a single atomic pass with one pool reload.
func (c *AccountsCRUD) HandleBatchDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	if c.pool == nil {
		writeError(w, http.StatusServiceUnavailable, "account pool unavailable", "server_error")
		return
	}
	payload, err := readJSONObjectBody(r, 1024*1024)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body", "invalid_request_error")
		return
	}
	rawUIDs, _ := payload["uids"].([]any)
	if len(rawUIDs) == 0 {
		writeError(w, http.StatusBadRequest, "uids must be a non-empty array", "invalid_request_error")
		return
	}
	want := make(map[string]struct{}, len(rawUIDs))
	for _, item := range rawUIDs {
		if u := strings.TrimSpace(asString(item)); u != "" {
			want[u] = struct{}{}
		}
	}
	if len(want) == 0 {
		writeError(w, http.StatusBadRequest, "uids must contain valid strings", "invalid_request_error")
		return
	}

	deleted := 0
	for _, acc := range c.pool.ListSnapshot() {
		vs := acc.ViewSnapshot()
		if _, ok := want[vs.UID]; !ok {
			continue
		}
		if vs.Path != "" {
			if err := os.Remove(vs.Path); err == nil || os.IsNotExist(err) {
				deleted++
			}
		}
	}
	if deleted > 0 {
		_ = c.pool.Reload()
		c.logf("INFO", "accounts", "batch-delete: requested=%d deleted=%d", len(want), deleted)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"requested": len(want),
		"deleted":   deleted,
	})
}

// HandleCleanupDead serves POST /accounts/cleanup-dead, allowing one-click
// batch disable or deletion of revoked (12153/tokenExpired), 403-restricted,
// or locally disabled accounts (with optional dryRun preview).
func (c *AccountsCRUD) HandleCleanupDead(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	if c.pool == nil {
		writeError(w, http.StatusServiceUnavailable, "account pool unavailable", "server_error")
		return
	}
	payload, err := readJSONObjectBody(r, 64*1024)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body", "invalid_request_error")
		return
	}
	action := strings.ToLower(strings.TrimSpace(asString(payload["action"])))
	if action == "" {
		action = "disable"
	}
	if action != "disable" && action != "delete" {
		writeError(w, http.StatusBadRequest, "action must be 'disable' or 'delete'", "invalid_request_error")
		return
	}
	scope := strings.ToLower(strings.TrimSpace(asString(payload["scope"])))
	if scope == "" {
		scope = "revoked"
	}
	if scope != "revoked" && scope != "restricted" && scope != "disabled" {
		writeError(w, http.StatusBadRequest, "scope must be 'revoked', 'restricted', or 'disabled'", "invalid_request_error")
		return
	}
	realm := strings.ToLower(strings.TrimSpace(asString(payload["realm"])))
	dryRun := asBool(payload["dryRun"])
	now := float64(time.Now().Unix())

	matched := make([]*account.Account, 0)
	uids := make([]string, 0)
	for _, acc := range c.pool.ListSnapshot() {
		vs := acc.ViewSnapshot()
		if realm != "" && realm != "all" && vs.Realm != realm {
			continue
		}
		hit := false
		switch scope {
		case "revoked":
			hit = vs.TokenExpired
		case "restricted":
			hit = vs.RestrictedUntil > now
		case "disabled":
			hit = !vs.Enabled
		}
		if hit {
			matched = append(matched, acc)
			uids = append(uids, vs.UID)
		}
	}

	affected := 0
	if !dryRun && len(matched) > 0 {
		for _, acc := range matched {
			if action == "delete" {
				p := acc.ViewSnapshot().Path
				if p != "" {
					if err := os.Remove(p); err == nil || os.IsNotExist(err) {
						affected++
					}
				}
			} else {
				if err := acc.PatchFile(func(raw map[string]any) {
					raw["enabled"] = false
					raw["tasksEnabled"] = false
				}); err == nil {
					affected++
				}
			}
		}
		_ = c.pool.Reload()
		c.logf("INFO", "accounts", "cleanup-dead: action=%s scope=%s realm=%s affected=%d",
			action, scope, valueOr(realm, "all"), affected)
	} else if dryRun {
		affected = len(matched)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"dryRun":   dryRun,
		"action":   action,
		"scope":    scope,
		"count":    affected,
		"uids":     uids,
		"accounts": c.listAccountViews("all"),
	})
}

// HandleSetAll serves POST /accounts/set-all, enabling or disabling all accounts
// (optionally filtered by realm).
func (c *AccountsCRUD) HandleSetAll(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	if c.pool == nil {
		writeError(w, http.StatusServiceUnavailable, "account pool unavailable", "server_error")
		return
	}
	payload, err := readJSONObjectBody(r, 64*1024)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body", "invalid_request_error")
		return
	}
	enabled := asBool(payload["enabled"])
	realm := strings.ToLower(strings.TrimSpace(asString(payload["realm"])))

	for _, acc := range c.pool.ListSnapshot() {
		if realm != "" && realm != "all" && acc.RealmValue() != realm {
			continue
		}
		_ = acc.PatchFile(func(raw map[string]any) {
			raw["enabled"] = enabled
			raw["tasksEnabled"] = enabled
		})
		if enabled {
			acc.ClearError()
		}
	}
	_ = c.pool.Reload()
	c.logf("INFO", "accounts", "bulk set-all enabled=%v realm=%s", enabled, valueOr(realm, "all"))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"accounts": c.listAccountViews("all"),
	})
}

// HandleAssignSlots serves POST /accounts/assign-slots, distributing enabled
// accounts across enabled proxy slots in strict cyclic round-robin order
// (slot-1 -> slot-2 -> ... -> slot-N -> slot-1 -> ...).
//
// When rebalance is false (default), already-bound accounts keep their slots
// and unbound accounts fill the least-loaded enabled slots in configured order,
// wrapping back to the first slot after each full pass. When rebalance is true,
// every enabled account in scope is reassigned cleanly from slot[0] looping.
func (c *AccountsCRUD) HandleAssignSlots(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	if c.pool == nil {
		writeError(w, http.StatusServiceUnavailable, "account pool unavailable", "server_error")
		return
	}
	payload, err := readJSONObjectBody(r, 64*1024)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body", "invalid_request_error")
		return
	}
	realm := strings.ToLower(strings.TrimSpace(asString(payload["realm"])))
	rebalance := asBool(payload["rebalance"])

	slots := c.orderedEnabledProxySlots()
	if len(slots) == 0 {
		writeError(w, http.StatusBadRequest, "没有启用的代理槽，请先在「设置 → 账号代理槽」添加并保存", "invalid_request_error")
		return
	}
	enabledSet := make(map[string]bool, len(slots))
	for _, s := range slots {
		enabledSet[s.ID] = true
	}

	all := c.pool.ListSnapshot()
	var targets []*account.Account
	for _, acc := range all {
		vs := acc.ViewSnapshot()
		if !vs.Enabled {
			continue
		}
		if realm != "" && realm != "all" && vs.Realm != realm {
			continue
		}
		targets = append(targets, acc)
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].UID < targets[j].UID })

	counts := make(map[string]int, len(slots))
	var toAssign []*account.Account
	if rebalance {
		toAssign = targets
	} else {
		for _, acc := range targets {
			cur := acc.Snapshot().ProxySlot
			if cur != "" && enabledSet[cur] {
				counts[cur]++
			} else {
				toAssign = append(toAssign, acc)
			}
		}
	}

	assigned := 0
	for i, acc := range toAssign {
		var chosen config.ProxySlot
		if rebalance {
			chosen = slots[i%len(slots)]
		} else {
			chosen = slots[0]
			minC := counts[chosen.ID]
			for _, s := range slots[1:] {
				if counts[s.ID] < minC {
					minC = counts[s.ID]
					chosen = s
				}
			}
		}
		counts[chosen.ID]++
		if err := acc.PatchFile(func(raw map[string]any) {
			raw["proxySlot"] = chosen.ID
			raw["proxy"] = ""
		}); err == nil {
			assigned++
		}
	}

	if assigned > 0 {
		_ = c.pool.Reload()
		c.logf("INFO", "accounts", "cyclic proxy assign: assigned=%d/%d slots=%d rebalance=%v realm=%s",
			assigned, len(targets), len(slots), rebalance, valueOr(realm, "all"))
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"assigned":      assigned,
		"total_enabled": len(targets),
		"slots":         len(slots),
		"rebalance":     rebalance,
		"distribution":  counts,
	})
}

func (c *AccountsCRUD) orderedEnabledProxySlots() []config.ProxySlot {
	var raw map[string]any
	if b, err := os.ReadFile(filepath.Join(c.accountsDir, "settings.json")); err == nil {
		_ = json.Unmarshal(b, &raw)
	}
	var out []config.ProxySlot
	if list, ok := raw["proxy_slots"].([]any); ok {
		seen := make(map[string]bool)
		for _, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			id := strings.TrimSpace(asString(m["id"]))
			url := config.NormalizeProxyURL(asString(m["url"]))
			enabled := true
			if v, exists := m["enabled"]; exists {
				if b, ok := v.(bool); ok {
					enabled = b
				}
			}
			if id == "" || url == "" || !enabled || seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, config.ProxySlot{ID: id, Name: strings.TrimSpace(asString(m["name"])), URL: url, Enabled: true})
		}
		if len(out) > 0 {
			return out
		}
	}
	if c.store == nil {
		return nil
	}
	st := c.store.Snapshot()
	for _, s := range st.ProxySlots {
		if s.Enabled && s.URL != "" {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		ni, oki := parseSlotNum(out[i].ID)
		nj, okj := parseSlotNum(out[j].ID)
		if oki && okj && ni != nj {
			return ni < nj
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func parseSlotNum(id string) (int, bool) {
	if !strings.HasPrefix(id, "slot-") {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimPrefix(id, "slot-"))
	return n, err == nil
}

// HandleSetProduct serves POST /accounts/product, switching one account, a realm,
// or all accounts to workbuddy / vscode / cli.
func (c *AccountsCRUD) HandleSetProduct(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	if c.pool == nil {
		writeError(w, http.StatusServiceUnavailable, "account pool unavailable", "server_error")
		return
	}
	payload, err := readJSONObjectBody(r, 64*1024)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body", "invalid_request_error")
		return
	}
	target := strings.ToLower(strings.TrimSpace(asString(payload["product"])))
	if target != "workbuddy" && target != "vscode" && target != "cli" {
		writeError(w, http.StatusBadRequest, "product must be 'workbuddy', 'vscode', or 'cli'", "invalid_request_error")
		return
	}
	uid := strings.TrimSpace(asString(payload["uid"]))
	realm := strings.ToLower(strings.TrimSpace(asString(payload["realm"])))

	var targets []*account.Account
	if uid != "" {
		if a := c.pool.Get(uid); a != nil {
			targets = []*account.Account{a}
		}
	} else {
		for _, a := range c.pool.ListSnapshot() {
			if realm != "" && realm != "all" && a.RealmValue() != realm {
				continue
			}
			targets = append(targets, a)
		}
	}

	changed := make([]string, 0, len(targets))
	for _, acc := range targets {
		snap := acc.ViewSnapshot()
		if snap.Product == target {
			continue
		}
		if err := acc.PatchFile(func(raw map[string]any) {
			raw["product"] = target
		}); err != nil {
			c.logf("WARN", "accounts", "product save failed for %s: %v", shortUID(snap.UID), err)
			continue
		}
		changed = append(changed, shortUID(snap.UID))
	}
	if len(changed) > 0 {
		_ = c.pool.Reload()
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"product":  target,
		"changed":  changed,
		"accounts": c.listAccountViews("all"),
	})
}

// HandleDeleteAccount serves POST /accounts/delete.
func (c *AccountsCRUD) HandleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	if c.pool == nil {
		writeError(w, http.StatusServiceUnavailable, "account pool unavailable", "server_error")
		return
	}
	payload, err := readJSONObjectBody(r, 64*1024)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body", "invalid_request_error")
		return
	}
	uid := strings.TrimSpace(asString(payload["uid"]))
	if uid == "" {
		writeError(w, http.StatusBadRequest, "uid required", "invalid_request_error")
		return
	}

	deleted := false
	if acc := c.pool.Get(uid); acc != nil {
		snap := acc.ViewSnapshot()
		if snap.Path != "" {
			if removeErr := os.Remove(snap.Path); removeErr == nil || os.IsNotExist(removeErr) {
				deleted = true
			}
		}
	}
	_ = c.pool.Reload()
	if deleted {
		c.logf("INFO", "accounts", "account %s deleted", shortUID(uid))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"deleted":  deleted,
		"accounts": c.listAccountViews("all"),
	})
}

// HandleExportAccounts serves GET /accounts/export and POST /accounts/export.
func (c *AccountsCRUD) HandleExportAccounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodGet && r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}

	q := r.URL.Query()
	realm := strings.ToLower(strings.TrimSpace(q.Get("realm")))
	includeSecrets := !isFalseQuery(q.Get("secrets"))
	download := isTrueQuery(q.Get("download"))

	var uids []string
	for _, rawUID := range q["uid"] {
		for _, part := range strings.Split(rawUID, ",") {
			if p := strings.TrimSpace(part); p != "" {
				uids = append(uids, p)
			}
		}
	}

	if r.Method == http.MethodPost {
		if body, err := readJSONObjectBody(r, 256*1024); err == nil {
			if rVal := strings.ToLower(strings.TrimSpace(asString(body["realm"]))); rVal != "" {
				realm = rVal
			}
			if sv, has := body["secrets"]; has {
				includeSecrets = asBool(sv)
			}
			if dv, has := body["download"]; has {
				download = asBool(dv)
			}
			if u := strings.TrimSpace(asString(body["uid"])); u != "" {
				uids = append(uids, u)
			}
			if list, ok := body["uids"].([]any); ok {
				for _, item := range list {
					if u := strings.TrimSpace(fmt.Sprint(item)); u != "" {
						uids = append(uids, u)
					}
				}
			}
		}
	}

	if realm != "intl" && realm != "cn" {
		realm = ""
	}

	var all []*account.Account
	if c.pool != nil {
		all = c.pool.ListSnapshot()
	}

	var wanted map[string]bool
	if len(uids) > 0 {
		known := make(map[string]bool, len(all))
		for _, a := range all {
			known[a.UID] = true
		}
		var missing []string
		wanted = make(map[string]bool, len(uids))
		for _, u := range uids {
			wanted[u] = true
			if !known[u] {
				missing = append(missing, u)
			}
		}
		if len(missing) > 0 {
			if len(missing) > 5 {
				missing = missing[:5]
			}
			writeError(w, http.StatusNotFound, "no such account: "+strings.Join(missing, ", "), "invalid_request_error")
			return
		}
	}

	rows := make([]map[string]any, 0, len(all))
	for _, a := range all {
		snap := a.ViewSnapshot()
		if realm != "" && snap.Realm != realm {
			continue
		}
		if wanted != nil && !wanted[snap.UID] {
			continue
		}
		row := c.exportRow(snap, includeSecrets)
		rows = append(rows, row)
	}

	doc := map[string]any{
		"format":     exportFormat,
		"version":    exportVersion,
		"exportedAt": time.Now().Format("2006-01-02 15:04:05"),
		"count":      len(rows),
		"accounts":   rows,
	}

	if download {
		stamp := time.Now().Format("20060102-150405")
		label := ""
		if len(uids) == 1 {
			label = shortUID(uids[0]) + "-"
		} else if realm != "" {
			label = realm + "-"
		}
		filename := fmt.Sprintf("workbuddy-accounts-%s%s.json", label, stamp)
		encoded, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			writeError(w, http.StatusInternalServerError, "export encode failed", "server_error")
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
		w.Header().Set("Content-Length", strconv.Itoa(len(encoded)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(encoded)
		return
	}

	writeJSON(w, http.StatusOK, doc)
}

func (c *AccountsCRUD) exportRow(snap account.ViewSnapshot, includeSecrets bool) map[string]any {
	row := map[string]any{
		"uid":            snap.UID,
		"nickname":       c.maskText(snap.Nickname),
		"domain":         snap.Domain,
		"realm":          snap.Realm,
		"platform":       snap.Platform,
		"product":        snap.Product,
		"enterpriseId":   snap.EnterpriseID,
		"enabled":        snap.Enabled,
		"tasksEnabled":   snap.TasksEnabled,
		"weight":         maxInt(1, snap.Weight),
		"maxConcurrency": maxInt(1, snap.MaxConcurrency),
		"note":           c.maskText(snap.Note),
		"disabledModels": nonNilStrings(snap.DisabledModels),
		"proxySlot":      snap.ProxySlot,
		"proxy":          snap.ProxyLegacy,
		"expiresAt":      snap.ExpiresAt,
		"source":         snap.Source,
	}
	if snap.IsAPIKey {
		row["apiKey"] = true
	}
	if includeSecrets {
		row["accessToken"] = snap.AccessToken
		row["refreshToken"] = snap.RefreshToken
	}
	return row
}

// HandleImportAccounts serves POST /accounts/import supporting:
//   - {"data": ..., "overwrite": bool, "dryRun": bool, "realm": "intl"|"cn"}
//   - {"accounts": [...], "overwrite": bool, "dryRun": bool}
//   - bare JSON array [...]
//   - single account object {"accessToken": ...} or desktop {"account": {...}, "auth": {...}}
func (c *AccountsCRUD) HandleImportAccounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	if c.pool == nil {
		writeError(w, http.StatusServiceUnavailable, "account pool unavailable", "server_error")
		return
	}
	rawBody, err := readJSONBodyAny(r, maxAdminBodyBytes)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body", "invalid_request_error")
		return
	}

	var (
		blob        any
		dryRun      bool
		overwrite   bool
		forcedRealm string
	)

	switch tv := rawBody.(type) {
	case []any:
		blob = tv
	case map[string]any:
		if dataField, has := tv["data"]; has {
			blob = dataField
		} else {
			blob = tv
		}
		dryRun = asBool(tv["dryRun"])
		overwrite = asBool(tv["overwrite"])
		forcedRealm = strings.ToLower(strings.TrimSpace(asString(tv["realm"])))
	default:
		writeError(w, http.StatusBadRequest, "the document must be a JSON object or array", "invalid_request_error")
		return
	}

	if forcedRealm != "" && forcedRealm != "intl" && forcedRealm != "cn" {
		writeError(w, http.StatusBadRequest, "realm must be intl or cn", "invalid_request_error")
		return
	}

	rows, problem := coerceAccountRows(blob)
	if problem != "" {
		writeError(w, http.StatusBadRequest, "cannot read the document: "+problem, "invalid_request_error")
		return
	}

	existing := make(map[string]*account.Account)
	for _, a := range c.pool.ListSnapshot() {
		existing[a.UID] = a
	}

	added := make([]string, 0)
	updated := make([]string, 0)
	skipped := make([]map[string]any, 0)
	invalid := make([]map[string]any, 0)
	seen := make(map[string]bool, len(rows))

	for idx, row := range rows {
		norm, normErr := normalizeImportRow(row, forcedRealm)
		if normErr != nil {
			invalid = append(invalid, map[string]any{
				"index":  idx + 1,
				"reason": normErr.Error(),
			})
			continue
		}
		uid := asString(norm["uid"])
		if seen[uid] {
			skipped = append(skipped, map[string]any{
				"uid":    uid,
				"reason": "duplicate inside the document",
			})
			continue
		}
		seen[uid] = true

		prev, exists := existing[uid]
		if exists && !overwrite {
			skipped = append(skipped, map[string]any{
				"uid":    uid,
				"reason": "already exists",
			})
			continue
		}

		if dryRun {
			if exists {
				updated = append(updated, uid)
			} else {
				added = append(added, uid)
			}
			continue
		}

		if err := c.writeImportedAccount(uid, norm, prev); err != nil {
			invalid = append(invalid, map[string]any{
				"index":  idx + 1,
				"reason": err.Error(),
			})
			continue
		}
		if exists {
			updated = append(updated, uid)
		} else {
			added = append(added, uid)
		}
	}

	if !dryRun && (len(added) > 0 || len(updated) > 0) {
		if err := c.pool.Reload(); err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("reload after import failed: %v", err), "server_error")
			return
		}
		c.logf("INFO", "accounts", "account import: %d added, %d updated, %d skipped, %d invalid",
			len(added), len(updated), len(skipped), len(invalid))
	}

	result := map[string]any{
		"added":   added,
		"updated": updated,
		"skipped": skipped,
		"invalid": invalid,
	}
	resp := map[string]any{
		"ok":       true,
		"count":    len(rows),
		"result":   result,
		"accounts": c.listAccountViews("all"),
	}
	if dryRun {
		resp["dryRun"] = true
	}
	writeJSON(w, http.StatusOK, resp)
}

func (c *AccountsCRUD) writeImportedAccount(uid string, doc map[string]any, existing *account.Account) error {
	targetPath := ""
	if existing != nil {
		snap := existing.ViewSnapshot()
		targetPath = snap.Path
		if prevDisk, err := readJSONMapFile(targetPath); err == nil {
			for _, keep := range []string{"addedAt", "credits", "tier", "lastCheckin", "lastDailyChat", "proxySlot", "proxy"} {
				if _, hasNew := doc[keep]; !hasNew {
					if v, hasOld := prevDisk[keep]; hasOld && v != nil && v != "" {
						doc[keep] = v
					}
				}
			}
		}
	}
	if targetPath == "" {
		safeName := strings.Trim(safeUIDRe.ReplaceAllString(uid, "_"), "_ ")
		if safeName == "" {
			return fmt.Errorf("invalid uid %q", uid)
		}
		absDir, err := filepath.Abs(c.accountsDir)
		if err != nil {
			return err
		}
		candidate := filepath.Join(absDir, safeName+".json")
		if filepath.Dir(candidate) != absDir {
			return fmt.Errorf("invalid path for uid %q", uid)
		}
		targetPath = candidate
		if _, has := doc["addedAt"]; !has {
			doc["addedAt"] = time.Now().Format("2006-01-02 15:04:05")
		}
	}
	return writeJSONMapAtomic(c.accountsDir, targetPath, doc)
}

// --- Import / Export normalization helpers ---

func coerceAccountRows(blob any) ([]map[string]any, string) {
	var rawRows []any
	switch tv := blob.(type) {
	case []any:
		rawRows = tv
	case map[string]any:
		if list, ok := tv["accounts"].([]any); ok {
			rawRows = list
		} else {
			looksLike := asString(tv["accessToken"]) != "" ||
				asString(tv["access_token"]) != "" ||
				isMap(tv["auth"]) ||
				isMap(tv["account"])
			if !looksLike {
				return nil, "not an account document (expected an accounts array, a list, or an account object)"
			}
			rawRows = []any{tv}
		}
	default:
		return nil, "expected an object or a list of accounts"
	}

	out := make([]map[string]any, 0, len(rawRows))
	for i, item := range rawRows {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Sprintf("account #%d is not an object", i+1)
		}
		out = append(out, m)
	}
	if len(out) == 0 {
		return nil, "no accounts found in the document"
	}
	return out, ""
}

func normalizeImportRow(row map[string]any, forcedRealm string) (map[string]any, error) {
	// Support snake_case export rows (e.g. [{uid, nickname, access_token, refresh_token, expires_at, domain}]).
	if _, hasSnake := row["access_token"]; hasSnake {
		if _, hasCamel := row["accessToken"]; !hasCamel {
			merged := make(map[string]any, len(row)+6)
			for k, v := range row {
				merged[k] = v
			}
			nick := firstNonEmpty(asString(row["nickname"]), asString(row["email"]))
			merged["nickname"] = nick
			merged["accessToken"] = row["access_token"]
			if _, hasRef := merged["refreshToken"]; !hasRef {
				merged["refreshToken"] = row["refresh_token"]
			}
			if _, hasExp := merged["expiresAt"]; !hasExp {
				merged["expiresAt"] = row["expires_at"]
			}
			if strings.TrimSpace(asString(merged["source"])) == "" {
				merged["source"] = "import"
			}
			row = merged
		}
	}

	authMap, _ := row["auth"].(map[string]any)
	profileMap, _ := row["account"].(map[string]any)
	pick := func(key string) any {
		for _, layer := range []map[string]any{row, authMap, profileMap} {
			if layer == nil {
				continue
			}
			if v, ok := layer[key]; ok && v != nil && v != "" {
				return v
			}
		}
		return nil
	}

	token := strings.TrimSpace(asString(pick("accessToken")))
	if token == "" {
		return nil, fmt.Errorf("no accessToken")
	}
	isKey := strings.HasPrefix(token, "ck_") || strings.HasPrefix(token, "pt_")
	if !isKey && strings.Count(token, ".") != 2 {
		return nil, fmt.Errorf("accessToken is not a JWT")
	}

	domainRaw := strings.TrimSpace(asString(pick("domain")))
	rowRealm := strings.ToLower(strings.TrimSpace(asString(pick("realm"))))

	realm := ""
	if isKey {
		realm = "cn"
	} else if forcedRealm == "intl" || forcedRealm == "cn" {
		realm = forcedRealm
	} else if ev := detectRealmEvidence(token, domainRaw); ev != "" {
		realm = ev
	} else if rowRealm == "intl" || rowRealm == "cn" {
		realm = rowRealm
	} else {
		realm = "intl"
	}

	domain := domainRaw
	if domain == "" {
		if realm == "cn" {
			domain = "copilot.tencent.com"
		} else {
			domain = "www.workbuddy.ai"
		}
	}

	rawUID := strings.TrimSpace(asString(pick("uid")))
	if rawUID == "" {
		rawUID = jwtSub(token)
	}
	if rawUID == "" && isKey {
		if id := deriveAPIKeyUID(token); id != "" {
			rawUID = "apikey-" + id
		}
	}
	uid := strings.Trim(safeUIDRe.ReplaceAllString(rawUID, "_"), "_ ")
	if uid == "" {
		return nil, fmt.Errorf("cannot determine uid (no uid field and no sub claim)")
	}

	var exp float64
	if !isKey {
		exp = normalizeImportEpoch(pick("expiresAt"))
		if exp == 0 {
			exp = jwtExpEpoch(token)
		}
	}

	source := strings.TrimSpace(asString(pick("source")))
	if source == "" {
		if isKey {
			source = "api-key"
		} else {
			source = "import"
		}
	}

	tasksEnabled := true
	if tv := pick("tasksEnabled"); tv != nil {
		tasksEnabled = asBool(tv)
	}
	product := identity.NormalizeProduct(asString(pick("product")))
	platform := strings.TrimSpace(asString(pick("platform")))
	if platform == "" {
		platform = "CLI"
	}
	weight := 1
	if w := asLooseInt(pick("weight")); w >= 1 {
		if w > 100 {
			w = 100
		}
		weight = w
	}
	maxConc := account.DefaultMaxConcurrency
	if mc := asLooseInt(pick("maxConcurrency")); mc >= 1 {
		if mc > 200 {
			mc = 200
		}
		maxConc = mc
	}

	doc := map[string]any{
		"uid":            uid,
		"nickname":       strings.TrimSpace(asString(pick("nickname"))),
		"domain":         domain,
		"realm":          realm,
		"platform":       platform,
		"product":        product,
		"enterpriseId":   strings.TrimSpace(asString(pick("enterpriseId"))),
		"accessToken":    token,
		"refreshToken":   strings.TrimSpace(asString(pick("refreshToken"))),
		"expiresAt":      exp,
		"source":         source,
		"enabled":        true,
		"tasksEnabled":   tasksEnabled,
		"weight":         weight,
		"maxConcurrency": maxConc,
		"note":           strings.TrimSpace(asString(pick("note"))),
	}
	if isKey {
		doc["apiKey"] = true
	}
	if ps := strings.TrimSpace(asString(pick("proxySlot"))); ps != "" {
		doc["proxySlot"] = ps
	}
	if px := config.NormalizeProxyURL(asString(pick("proxy"))); px != "" {
		doc["proxy"] = px
	}
	if dm := cleanModelPatterns(pick("disabledModels")); len(dm) > 0 {
		doc["disabledModels"] = dm
	}
	return doc, nil
}

func jwtPayload(token string) map[string]any {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var claims map[string]any
	if err := dec.Decode(&claims); err != nil {
		return nil
	}
	return claims
}

func jwtSub(token string) string {
	claims := jwtPayload(token)
	if claims == nil {
		return ""
	}
	return strings.TrimSpace(asString(claims["sub"]))
}

func jwtExpEpoch(token string) float64 {
	claims := jwtPayload(token)
	if claims == nil {
		return 0
	}
	return normalizeImportEpoch(claims["exp"])
}

func detectRealmEvidence(token, domain string) string {
	if claims := jwtPayload(token); claims != nil {
		iss := strings.ToLower(asString(claims["iss"]))
		for _, m := range cnMarkers {
			if strings.Contains(iss, m) {
				return "cn"
			}
		}
		for _, m := range inMarkers {
			if strings.Contains(iss, m) {
				return "intl"
			}
		}
	}
	dom := strings.ToLower(domain)
	for _, m := range cnMarkers {
		if strings.Contains(dom, m) {
			return "cn"
		}
	}
	for _, m := range inMarkers {
		if strings.Contains(dom, m) {
			return "intl"
		}
	}
	return ""
}

func deriveAPIKeyUID(token string) string {
	s := strings.TrimPrefix(strings.TrimPrefix(token, "ck_"), "pt_")
	if idx := strings.IndexByte(s, '.'); idx >= 0 {
		s = s[:idx]
	}
	return strings.Trim(safeUIDRe.ReplaceAllString(s, ""), "_ ")
}

func normalizeImportEpoch(v any) float64 {
	if v == nil {
		return 0
	}
	f, ok := parseLooseFloat(v)
	if !ok || f <= 0 {
		return 0
	}
	if f > 1e11 {
		f /= 1000.0
	}
	return math.Trunc(f)
}

func credentialMask(isKey bool, token string) string {
	if !isKey {
		return ""
	}
	head, _, _ := strings.Cut(token, ".")
	if head == "" {
		return "***"
	}
	return head + ".***"
}

func humanDelta(seconds float64) string {
	if seconds <= 0 {
		return "expired"
	}
	totalMin := int(seconds / 60)
	if totalMin < 60 {
		return fmt.Sprintf("%dm", maxInt(1, totalMin))
	}
	hours := totalMin / 60
	if hours < 48 {
		return fmt.Sprintf("%dh", hours)
	}
	days := hours / 24
	return fmt.Sprintf("%dd", days)
}

func shortUID(uid string) string {
	if len(uid) > 8 {
		return uid[:8]
	}
	return uid
}

func isMap(v any) bool {
	_, ok := v.(map[string]any)
	return ok
}

func isTrueQuery(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes":
		return true
	}
	return false
}

func isFalseQuery(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "0", "false", "no":
		return true
	}
	return false
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
