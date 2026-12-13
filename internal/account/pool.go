package account

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	SoftRateBase            = 600.0   // 10m
	SoftRateMax             = 7200.0  // 2h
	SoftRateUnverifiedBase  = 60.0    // 1m
	SoftRateUnverifiedMax   = 600.0   // 10m
	BreakerThreshold        = 3       // consecutive hard failures before breaker trips
	BreakerCooldownBase     = 1800.0  // 30m
	BreakerCooldownMax      = 21600.0 // 6h
	DefaultFailWindow       = 600.0   // 10m streak decay window
	RestrictedDurationSec   = 86400.0 // 24h single-account 403 cooldown (no cross-account freeze)
	DefaultMaxConcurrency   = 10      // default per-account concurrency capacity
	DefaultWatcherInterval  = 3 * time.Second
)

var nonAccountFiles = map[string]bool{
	"settings.json":      true,
	"active_realm.json":  true,
	"model_windows.json": true,
	"quota_scan.json":    true,
	"model.json":         true,
}

var cnRealmMarkers = []string{"copilot.tencent.com", "codebuddy.cn", "workbuddy.cn"}
var intlRealmMarkers = []string{"workbuddy.ai", "codebuddy.ai"}

// PageSpec selects a deterministic slice of a realm's account pool.
type PageSpec struct {
	Index int
	Size  int
}

// Account represents one upstream credential (OAuth or static API key) plus its
// runtime health/throttling state.
type Account struct {
	// Persisted fields matching accounts/*.json
	UID             string             `json:"uid"`
	Realm           string             `json:"realm"`
	Enabled         bool               `json:"enabled"`
	TasksEnabled    bool               `json:"tasksEnabled"`
	Nickname        string             `json:"nickname"`
	Note            string             `json:"note"`
	Platform        string             `json:"platform"`
	Product         string             `json:"product"`
	Domain          string             `json:"domain"`
	AccessToken     string             `json:"accessToken"`
	RefreshToken    string             `json:"refreshToken"`
	APIKey          string             `json:"apiKey"`
	APIKeyFlag      bool               `json:"-"`
	EnterpriseID    string             `json:"enterpriseId"`
	ProxySlot       string             `json:"proxySlot"`
	ProxyLegacy     string             `json:"proxy"`
	Weight          int                `json:"weight"`
	MaxConcurrency         int                `json:"maxConcurrency"`
	ReserveCreditsOverride *int               `json:"reserveCreditsOverride,omitempty"`
	ExpiresAt              float64            `json:"expiresAt"`
	RestrictedUntil float64            `json:"restrictedUntil"`
	DisabledModels  []string           `json:"disabledModels"`
	ModelCaps       map[string]float64 `json:"modelCaps"`
	Source          string             `json:"source"`
	Tier            any                `json:"tier"`

	// Runtime fields (protected by mu, except Inflight which is atomic)
	Path            string             `json:"-"`
	Proxy           string             `json:"-"`
	TokenExpired    bool               `json:"-"`
	CooldownUntil   float64            `json:"-"`
	BalanceUntil    float64            `json:"-"`
	BreakerUntil    float64            `json:"-"`
	ModelCooldowns  map[string]float64 `json:"-"`
	Fails           int                `json:"-"`
	SoftStreak      int                `json:"-"`
	UnscopedStreak  int                `json:"-"`
	LastFailAt      float64            `json:"-"`
	LastSoftAt      float64            `json:"-"`
	LastError       string             `json:"-"`
	LastErrorDetail string             `json:"-"`
	LastAuthError   string             `json:"-"`
	LastAuthErrorAt float64            `json:"-"`
	Inflight        atomic.Int64       `json:"-"`

	mu                 sync.RWMutex
	saveMu             sync.Mutex
	disabledSet        map[string]bool
	fileModTime        time.Time
	fileSize           int64
	creditsRaw         map[string]any
	creditsRemain      *float64
	creditsSize        *float64
	lastCheckin        any
	lastDailyChat      any
	lastActivityReport any
	addedAt            any
	modelCapsRaw       map[string]any
}

// IsAPIKey reports whether this account uses a static API key rather than OAuth.
func (a *Account) IsAPIKey() bool {
	if a == nil {
		return false
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.isAPIKeyLocked()
}

func (a *Account) isAPIKeyLocked() bool {
	if a.APIKeyFlag || a.APIKey != "" {
		return true
	}
	src := strings.ToLower(strings.TrimSpace(a.Source))
	if src == "api_key" || src == "api-key" {
		return true
	}
	return isAPIKeyToken(a.AccessToken)
}

func isAPIKeyToken(token string) bool {
	return strings.HasPrefix(token, "ck_") || strings.HasPrefix(token, "pt_")
}

// IsCLIIdentity reports whether this account uses the CodeBuddy CLI outbound identity.
func (a *Account) IsCLIIdentity() bool {
	if a == nil {
		return false
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	return strings.EqualFold(a.Product, "cli")
}

// Ready reports whether this account can serve `model` at epoch `now` (seconds)
// without a global reserve_credits floor (per-account ReserveCreditsOverride still applies).
func (a *Account) Ready(model string, now float64) bool {
	return a.ReadyWithReserve(model, now, 0)
}

// ReadyWithReserve reports whether this account can serve `model` at epoch `now`
// taking both per-account ReserveCreditsOverride and globalReserve into account.
func (a *Account) ReadyWithReserve(model string, now float64, globalReserve int) bool {
	if a == nil {
		return false
	}
	a.mu.RLock()
	defer a.mu.RUnlock()

	if !a.Enabled || a.TokenExpired || a.AccessToken == "" {
		return false
	}
	if a.RestrictedUntil > now {
		return false
	}
	if a.CooldownUntil > now || a.BalanceUntil > now || a.BreakerUntil > now {
		return false
	}
	effReserve := globalReserve
	if a.ReserveCreditsOverride != nil {
		effReserve = *a.ReserveCreditsOverride
	}
	if effReserve > 0 && a.creditsRemain != nil && *a.creditsRemain <= float64(effReserve) {
		return false
	}
	if model != "" {
		norm := strings.ToLower(strings.TrimSpace(model))
		if a.disabledSet[norm] {
			return false
		}
		if a.ModelCooldowns != nil {
			if until := a.ModelCooldowns[model]; until > now {
				return false
			}
			if norm != model {
				if until := a.ModelCooldowns[norm]; until > now {
					return false
				}
			}
		}
		if a.ModelCaps != nil {
			if until := a.ModelCaps[model]; until > now {
				return false
			}
			if norm != model {
				if until := a.ModelCaps[norm]; until > now {
					return false
				}
			}
		}
	}
	return true
}

// AccessTokenValue returns the current access token safely.
func (a *Account) AccessTokenValue() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.AccessToken
}

// ProxyValue returns the current resolved proxy URL safely.
func (a *Account) ProxyValue() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.Proxy
}

// WeightValue returns the account's scheduling weight safely.
func (a *Account) WeightValue() int {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.Weight <= 0 {
		return 1
	}
	return a.Weight
}

// MaxConcurrencyValue returns the account's configured per-account concurrency
// capacity (defaulting to DefaultMaxConcurrency = 10 when unset or <= 0).
func (a *Account) MaxConcurrencyValue() int {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.MaxConcurrency <= 0 {
		return DefaultMaxConcurrency
	}
	return a.MaxConcurrency
}

// RealmValue returns the account's realm safely.
func (a *Account) RealmValue() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.Realm
}

// ViewSnapshot is a race-free point-in-time copy of all account fields needed for
// panel/admin rendering and export without exposing internal locks.
type ViewSnapshot struct {
	UID             string
	Realm           string
	Enabled         bool
	TasksEnabled    bool
	Nickname        string
	Note            string
	Platform        string
	Product         string
	Domain          string
	AccessToken     string
	RefreshToken    string
	APIKey          string
	EnterpriseID    string
	ProxySlot       string
	ProxyLegacy     string
	Proxy           string
	Weight          int
	MaxConcurrency         int
	ReserveCreditsOverride *int
	ExpiresAt              float64
	RestrictedUntil float64
	DisabledModels  []string
	ModelCaps       map[string]float64
	ModelCooldowns  map[string]float64
	Source          string
	Tier            any
	Path            string
	TokenExpired    bool
	CooldownUntil   float64
	BalanceUntil    float64
	BreakerUntil    float64
	Fails           int
	SoftStreak      int
	UnscopedStreak  int
	LastFailAt      float64
	LastError       string
	LastErrorDetail string
	LastAuthError   string
	LastAuthErrorAt float64
	Inflight           int64
	IsAPIKey           bool
	Credits            map[string]any
	CreditsRemain      *float64
	CreditsSize        *float64
	LastCheckin        any
	LastDailyChat      any
	LastActivityReport any
	AddedAt            any
	ModelCapsRaw       map[string]any
}

// ViewSnapshot returns a thread-safe full snapshot of an account's persisted and runtime state.
// UpdateTimestampField immediately updates one of the cached activity timestamp
// fields (lastCheckin / lastDailyChat / lastActivityReport) in memory so callers
// reading ViewSnapshot see the new value without waiting for a full disk Reload.
func (a *Account) UpdateTimestampField(field, stamp string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch field {
	case "lastCheckin":
		a.lastCheckin = stamp
	case "lastDailyChat":
		a.lastDailyChat = stamp
	case "lastActivityReport":
		a.lastActivityReport = stamp
	}
}

// UpdateCreditsSnapshot immediately updates the in-memory credits cache so
// GET /accounts reflects freshly fetched credits right away without a full disk scan.
func (a *Account) UpdateCreditsSnapshot(credits map[string]any) {
	if credits == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.creditsRaw = credits
	if credits["remain"] != nil {
		v := floatField(credits, "remain")
		a.creditsRemain = &v
	}
	if credits["size"] != nil {
		v := floatField(credits, "size")
		a.creditsSize = &v
	}
}

func (a *Account) ViewSnapshot() ViewSnapshot {
	a.mu.RLock()
	defer a.mu.RUnlock()

	var disabled []string
	if len(a.DisabledModels) > 0 {
		disabled = append([]string(nil), a.DisabledModels...)
	}
	var caps map[string]float64
	if len(a.ModelCaps) > 0 {
		caps = make(map[string]float64, len(a.ModelCaps))
		for k, v := range a.ModelCaps {
			caps[k] = v
		}
	}
	var cooldowns map[string]float64
	if len(a.ModelCooldowns) > 0 {
		cooldowns = make(map[string]float64, len(a.ModelCooldowns))
		for k, v := range a.ModelCooldowns {
			cooldowns[k] = v
		}
	}
	var remPtr, szPtr *float64
	if a.creditsRemain != nil {
		v := *a.creditsRemain
		remPtr = &v
	}
	if a.creditsSize != nil {
		v := *a.creditsSize
		szPtr = &v
	}
	var capsRaw map[string]any
	if len(a.modelCapsRaw) > 0 {
		capsRaw = make(map[string]any, len(a.modelCapsRaw))
		for k, v := range a.modelCapsRaw {
			capsRaw[k] = v
		}
	}
	return ViewSnapshot{
		UID:                a.UID,
		Realm:              a.Realm,
		Enabled:            a.Enabled,
		TasksEnabled:       a.TasksEnabled,
		Nickname:           a.Nickname,
		Note:               a.Note,
		Platform:           a.Platform,
		Product:            a.Product,
		Domain:             a.Domain,
		AccessToken:        a.AccessToken,
		RefreshToken:       a.RefreshToken,
		APIKey:             a.APIKey,
		EnterpriseID:       a.EnterpriseID,
		ProxySlot:          a.ProxySlot,
		ProxyLegacy:        a.ProxyLegacy,
		Proxy:              a.Proxy,
		Weight:             a.Weight,
		MaxConcurrency:         a.MaxConcurrency,
		ReserveCreditsOverride: copyIntPtr(a.ReserveCreditsOverride),
		ExpiresAt:              a.ExpiresAt,
		RestrictedUntil:    a.RestrictedUntil,
		DisabledModels:     disabled,
		ModelCaps:          caps,
		ModelCooldowns:     cooldowns,
		Source:             a.Source,
		Tier:               a.Tier,
		Path:               a.Path,
		TokenExpired:       a.TokenExpired,
		CooldownUntil:      a.CooldownUntil,
		BalanceUntil:       a.BalanceUntil,
		BreakerUntil:       a.BreakerUntil,
		Fails:              a.Fails,
		SoftStreak:         a.SoftStreak,
		UnscopedStreak:     a.UnscopedStreak,
		LastFailAt:         a.LastFailAt,
		LastError:          a.LastError,
		LastErrorDetail:    a.LastErrorDetail,
		LastAuthError:      a.LastAuthError,
		LastAuthErrorAt:    a.LastAuthErrorAt,
		Inflight:           a.Inflight.Load(),
		IsAPIKey:           a.isAPIKeyLocked(),
		Credits:            a.creditsRaw,
		CreditsRemain:      remPtr,
		CreditsSize:        szPtr,
		LastCheckin:        a.lastCheckin,
		LastDailyChat:      a.lastDailyChat,
		LastActivityReport: a.lastActivityReport,
		AddedAt:            a.addedAt,
		ModelCapsRaw:       capsRaw,
	}
}

// ClearError resets transient runtime error/cooldown state when re-enabling an account.
func (a *Account) ClearError() {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.LastError = ""
	a.LastErrorDetail = ""
	a.CooldownUntil = 0
	a.BreakerUntil = 0
	a.Fails = 0
	a.SoftStreak = 0
	a.UnscopedStreak = 0
	a.mu.Unlock()
}

// PatchFile atomically patches this account's JSON file on disk while preserving
// unknown keys (credits, lastCheckin, lastDailyChat, etc.).
func (a *Account) PatchFile(patch func(raw map[string]any)) error {
	if a == nil {
		return nil
	}
	a.mu.RLock()
	path := a.Path
	a.mu.RUnlock()
	if path == "" {
		return fmt.Errorf("account %s has no file path", a.UID)
	}
	return a.patchDiskJSON(path, patch)
}

// AccountSnapshot is a race-free point-in-time copy of an account's dispatch metadata.
type AccountSnapshot struct {
	UID          string
	Realm        string
	Product      string
	Domain       string
	AccessToken  string
	EnterpriseID string
	ProxySlot    string
	Proxy        string
	IsAPIKey     bool
}

// Snapshot returns a thread-safe copy of the account's dispatch fields.
func (a *Account) Snapshot() AccountSnapshot {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return AccountSnapshot{
		UID:          a.UID,
		Realm:        a.Realm,
		Product:      a.Product,
		Domain:       a.Domain,
		AccessToken:  a.AccessToken,
		EnterpriseID: a.EnterpriseID,
		ProxySlot:    a.ProxySlot,
		Proxy:        a.Proxy,
		IsAPIKey:     a.isAPIKeyLocked(),
	}
}

// Pool manages all loaded accounts, session affinity, concurrency slots,
// failure/rate-limit governance, hot reload, and deduplicated token refresh.
type Pool struct {
	dir          string
	resolveProxy func(slotID, legacyProxy string) string
	failWindow   float64
	nowFunc      func() time.Time

	accounts atomic.Pointer[[]*Account]

	mu    sync.RWMutex
	byUID map[string]*Account

	affinity *SessionAffinity

	cursorsMu sync.Mutex
	cursors   map[string]*atomic.Uint64

	weightedMu       sync.Mutex
	manualWeights    map[string]int
	expiringWeights  map[string]int
	expiring         ExpiringTracker
	expiringConfigFn func() (bool, float64)
	reserveConfigFn  func() int

	restrictMu     sync.Mutex
	restrictHold   map[string]float64
	restrictEvents map[string]map[string]float64

	refreshMu      sync.Mutex
	refreshFlights map[string]*refreshFlight
}

// NewPool creates an account pool from accountsDir and performs the initial load.
func NewPool(accountsDir string, resolveProxy func(slotID, legacyProxy string) string) (*Pool, error) {
	p := &Pool{
		dir:            accountsDir,
		resolveProxy:   resolveProxy,
		failWindow:     DefaultFailWindow,
		nowFunc:        time.Now,
		byUID:          make(map[string]*Account),
		affinity:       NewSessionAffinity(DefaultAffinityTTL, DefaultAffinityMaxEntries, DefaultAffinityHistory),
		cursors:         make(map[string]*atomic.Uint64),
		manualWeights:   make(map[string]int),
		expiringWeights: make(map[string]int),
		restrictHold:   make(map[string]float64),
		restrictEvents: make(map[string]map[string]float64),
		refreshFlights: make(map[string]*refreshFlight),
	}
	empty := make([]*Account, 0)
	p.accounts.Store(&empty)

	if err := p.Reload(); err != nil {
		return p, err
	}
	return p, nil
}

func (p *Pool) nowTime() time.Time {
	if p.nowFunc != nil {
		return p.nowFunc()
	}
	return time.Now()
}

// SetReserveConfigFunc registers a provider returning the global reserve_credits threshold.
func (p *Pool) SetReserveConfigFunc(fn func() int) {
	p.mu.Lock()
	p.reserveConfigFn = fn
	p.mu.Unlock()
}

func (p *Pool) globalReserve() int {
	p.mu.RLock()
	fn := p.reserveConfigFn
	p.mu.RUnlock()
	if fn != nil {
		if v := fn(); v > 0 {
			return v
		}
	}
	return 0
}

func (p *Pool) nowEpoch() float64 {
	return float64(p.nowTime().UnixNano()) / 1e9
}

func (p *Pool) resolveAccountProxy(slotID, legacyProxy string) string {
	if p.resolveProxy != nil {
		return strings.TrimSpace(p.resolveProxy(slotID, legacyProxy))
	}
	return strings.TrimSpace(legacyProxy)
}

func shouldSkipAccountFile(name string) bool {
	if !strings.HasSuffix(name, ".json") {
		return true
	}
	if nonAccountFiles[name] {
		return true
	}
	if strings.HasPrefix(name, "codearts_") {
		return true
	}
	if strings.Contains(name, ".tmp") {
		return true
	}
	return false
}

// Reload scans accountsDir and updates the pool in-place while preserving
// runtime cooldown, inflight, and token state for existing UIDs.
func (p *Pool) Reload() error {
	if p.dir == "" {
		return nil
	}
	entries, err := os.ReadDir(p.dir)
	if err != nil {
		if os.IsNotExist(err) {
			p.mu.Lock()
			p.byUID = make(map[string]*Account)
			empty := make([]*Account, 0)
			p.accounts.Store(&empty)
			p.mu.Unlock()
			return nil
		}
		return err
	}

	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name() < entries[j].Name()
	})

	p.mu.RLock()
	cachedByPath := make(map[string]*Account, len(p.byUID))
	for _, acc := range p.byUID {
		acc.mu.RLock()
		ap := acc.Path
		acc.mu.RUnlock()
		if ap != "" {
			cachedByPath[ap] = acc
		}
	}
	p.mu.RUnlock()

	parsedList := make([]*Account, 0, len(entries))
	reusedSet := make(map[*Account]bool, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if shouldSkipAccountFile(name) {
			continue
		}
		fullPath := filepath.Join(p.dir, name)
		info, statErr := entry.Info()
		if statErr != nil {
			continue
		}
		if cached := cachedByPath[fullPath]; cached != nil {
			cached.mu.Lock()
			unchanged := info.Size() == cached.fileSize && info.ModTime().Equal(cached.fileModTime) && cached.fileSize > 0
			if unchanged {
				cached.Proxy = p.resolveAccountProxy(cached.ProxySlot, cached.ProxyLegacy)
			}
			cached.mu.Unlock()
			if unchanged {
				reusedSet[cached] = true
				parsedList = append(parsedList, cached)
				continue
			}
		}
		rawBytes, readErr := os.ReadFile(fullPath)
		if readErr != nil {
			continue
		}
		acc, parseErr := parseAccountJSON(rawBytes, fullPath, info.ModTime(), info.Size())
		if parseErr != nil || acc == nil || acc.UID == "" {
			continue
		}
		acc.Proxy = p.resolveAccountProxy(acc.ProxySlot, acc.ProxyLegacy)
		parsedList = append(parsedList, acc)
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	newByUID := make(map[string]*Account, len(parsedList))
	newSlice := make([]*Account, 0, len(parsedList))

	for _, diskAcc := range parsedList {
		if _, dup := newByUID[diskAcc.UID]; dup {
			continue
		}
		if reusedSet[diskAcc] {
			newByUID[diskAcc.UID] = diskAcc
			newSlice = append(newSlice, diskAcc)
			continue
		}
		if existing, ok := p.byUID[diskAcc.UID]; ok {
			mergeAccountFromDisk(existing, diskAcc)
			newByUID[existing.UID] = existing
			newSlice = append(newSlice, existing)
		} else {
			newByUID[diskAcc.UID] = diskAcc
			newSlice = append(newSlice, diskAcc)
		}
	}

	sort.Slice(newSlice, func(i, j int) bool {
		return newSlice[i].UID < newSlice[j].UID
	})

	p.byUID = newByUID
	p.accounts.Store(&newSlice)
	return nil
}

func mergeAccountFromDisk(dst, src *Account) {
	dst.mu.Lock()
	defer dst.mu.Unlock()

	mtimeChanged := !src.fileModTime.Equal(dst.fileModTime)

	dst.Realm = src.Realm
	dst.Enabled = src.Enabled
	dst.TasksEnabled = src.TasksEnabled
	dst.Nickname = src.Nickname
	dst.Note = src.Note
	dst.Platform = src.Platform
	dst.Product = src.Product
	dst.Domain = src.Domain
	dst.EnterpriseID = src.EnterpriseID
	dst.ProxySlot = src.ProxySlot
	dst.ProxyLegacy = src.ProxyLegacy
	dst.Proxy = src.Proxy
	dst.Weight = src.Weight
	dst.MaxConcurrency = src.MaxConcurrency
	dst.ReserveCreditsOverride = copyIntPtr(src.ReserveCreditsOverride)
	if src.LastAuthError != "" || mtimeChanged {
		dst.LastAuthError = src.LastAuthError
		dst.LastAuthErrorAt = src.LastAuthErrorAt
	}
	dst.DisabledModels = src.DisabledModels
	dst.disabledSet = src.disabledSet
	dst.Source = src.Source
	dst.Tier = src.Tier
	dst.APIKey = src.APIKey
	dst.APIKeyFlag = src.APIKeyFlag
	dst.Path = src.Path

	// Only update token state if the file mtime changed or disk carries a newer expiresAt.
	if mtimeChanged || src.ExpiresAt > dst.ExpiresAt {
		tokenChanged := src.AccessToken != dst.AccessToken && src.AccessToken != ""
		if src.AccessToken != "" || mtimeChanged {
			dst.AccessToken = src.AccessToken
		}
		if src.RefreshToken != "" || mtimeChanged {
			dst.RefreshToken = src.RefreshToken
		}
		if src.ExpiresAt > 0 || mtimeChanged {
			dst.ExpiresAt = src.ExpiresAt
		}
		if tokenChanged {
			dst.TokenExpired = false
		} else if dst.AccessToken == "" {
			dst.TokenExpired = true
		}
	}

	// Preserve runtime restriction if longer; honor manual clearing only when file mtime changed and disk is 0.
	if mtimeChanged {
		if src.RestrictedUntil == 0 {
			dst.RestrictedUntil = 0
		} else if src.RestrictedUntil > dst.RestrictedUntil {
			dst.RestrictedUntil = src.RestrictedUntil
		}
	} else if src.RestrictedUntil > dst.RestrictedUntil {
		dst.RestrictedUntil = src.RestrictedUntil
	}

	if len(src.ModelCaps) > 0 {
		if dst.ModelCaps == nil {
			dst.ModelCaps = make(map[string]float64, len(src.ModelCaps))
		}
		for m, until := range src.ModelCaps {
			if until > dst.ModelCaps[m] {
				dst.ModelCaps[m] = until
			}
		}
	}

	dst.fileModTime = src.fileModTime
	dst.fileSize = src.fileSize
	dst.creditsRaw = src.creditsRaw
	dst.creditsRemain = src.creditsRemain
	dst.creditsSize = src.creditsSize
	dst.lastCheckin = src.lastCheckin
	dst.lastDailyChat = src.lastDailyChat
	dst.lastActivityReport = src.lastActivityReport
	dst.addedAt = src.addedAt
	dst.modelCapsRaw = src.modelCapsRaw
}

// StartWatcher periodically rescans accountsDir until ctx is canceled.
func (p *Pool) StartWatcher(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = DefaultWatcherInterval
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = p.Reload()
			}
		}
	}()
}

// Get returns the account with the given UID, or nil if not found.
func (p *Pool) Get(uid string) *Account {
	if uid == "" {
		return nil
	}
	p.mu.RLock()
	acc := p.byUID[uid]
	p.mu.RUnlock()
	return acc
}

// ListSnapshot returns a shallow copy of the current account slice.
func (p *Pool) ListSnapshot() []*Account {
	ptr := p.accounts.Load()
	if ptr == nil || len(*ptr) == 0 {
		return nil
	}
	src := *ptr
	out := make([]*Account, len(src))
	copy(out, src)
	return out
}

// TotalAccounts returns the number of loaded accounts in realm (or all realms if realm == "").
func (p *Pool) TotalAccounts(realm string) int {
	ptr := p.accounts.Load()
	if ptr == nil {
		return 0
	}
	if realm == "" {
		return len(*ptr)
	}
	n := 0
	for _, a := range *ptr {
		if a.RealmValue() == realm {
			n++
		}
	}
	return n
}

// DiagnoseUnavailable inspects why no account was picked for (realm, model):
//   - busyCount: ready accounts currently saturated at their concurrency ceiling
//   - modelCooldownCount: accounts healthy overall but blocked by model cooldown/cap
//   - earliestReset: earliest unix epoch when a model-cooled account recovers
func (p *Pool) DiagnoseUnavailable(realm, model string, allowed map[string]bool, maxPerAccount int) (busyCount, modelCooldownCount int, earliestReset float64) {
	ptr := p.accounts.Load()
	if ptr == nil {
		return 0, 0, 0
	}
	now := p.nowEpoch()
	norm := strings.ToLower(strings.TrimSpace(model))
	for _, a := range *ptr {
		if realm != "" && a.RealmValue() != realm {
			continue
		}
		if allowed != nil && !allowed[a.UID] {
			continue
		}
		if a.ReadyWithReserve(model, now, p.globalReserve()) {
			if eff := effectiveAccountCapacity(a, maxPerAccount); eff > 0 && a.Inflight.Load() >= int64(eff) {
				busyCount++
			}
			continue
		}
		if model != "" && a.ReadyWithReserve("", now, p.globalReserve()) {
			a.mu.RLock()
			disabled := a.disabledSet[norm]
			var until float64
			if a.ModelCooldowns != nil {
				if u := a.ModelCooldowns[model]; u > until {
					until = u
				}
				if norm != model {
					if u := a.ModelCooldowns[norm]; u > until {
						until = u
					}
				}
			}
			if a.ModelCaps != nil {
				if u := a.ModelCaps[model]; u > until {
					until = u
				}
				if norm != model {
					if u := a.ModelCaps[norm]; u > until {
						until = u
					}
				}
			}
			a.mu.RUnlock()
			if !disabled && until > now {
				modelCooldownCount++
				if earliestReset == 0 || until < earliestReset {
					earliestReset = until
				}
			}
		}
	}
	return busyCount, modelCooldownCount, earliestReset
}

// CountReady returns how many accounts in realm (and allowed set, if non-nil) can
// currently serve model.
func (p *Pool) CountReady(realm, model string, allowed map[string]bool) int {
	ptr := p.accounts.Load()
	if ptr == nil {
		return 0
	}
	now := p.nowEpoch()
	n := 0
	for _, a := range *ptr {
		if realm != "" && a.RealmValue() != realm {
			continue
		}
		if allowed != nil && !allowed[a.UID] {
			continue
		}
		if a.ReadyWithReserve(model, now, p.globalReserve()) {
			n++
		}
	}
	return n
}

// TotalCapacity returns the sum of effective concurrency capacities across all
// currently schedulable (ready) accounts in realm. When globalMaxPerAccount > 0,
// each account's effective capacity is min(account.MaxConcurrencyValue(), globalMaxPerAccount).
func (p *Pool) TotalCapacity(realm string, globalMaxPerAccount int) int {
	ptr := p.accounts.Load()
	if ptr == nil {
		return 0
	}
	now := p.nowEpoch()
	total := 0
	for _, a := range *ptr {
		if realm != "" && a.RealmValue() != realm {
			continue
		}
		if !a.ReadyWithReserve("", now, p.globalReserve()) {
			continue
		}
		total += effectiveAccountCapacity(a, globalMaxPerAccount)
	}
	return total
}

func effectiveAccountCapacity(acc *Account, globalMaxPerAccount int) int {
	capVal := acc.MaxConcurrencyValue()
	if globalMaxPerAccount > 0 && globalMaxPerAccount < capVal {
		return globalMaxPerAccount
	}
	return capVal
}

// AffinityDemote drops uid from sessionKey's warm history.
func (p *Pool) AffinityDemote(sessionKey, uid string) {
	p.affinity.Demote(sessionKey, uid)
}

// ReleaseSlot safely decrements an account's Inflight counter without going below 0.
func (p *Pool) ReleaseSlot(uid string) {
	acc := p.Get(uid)
	if acc == nil {
		return
	}
	for {
		cur := acc.Inflight.Load()
		if cur <= 0 {
			return
		}
		if acc.Inflight.CompareAndSwap(cur, cur-1) {
			return
		}
	}
}

func tryAcquireSlot(acc *Account, maxPerAccount int) bool {
	eff := effectiveAccountCapacity(acc, maxPerAccount)
	if eff <= 0 {
		acc.Inflight.Add(1)
		return true
	}
	limit := int64(eff)
	for {
		cur := acc.Inflight.Load()
		if cur >= limit {
			return false
		}
		if acc.Inflight.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

// PickForSession chooses an account for one turn of a conversation, respecting
// session affinity, page slicing, allowed/excluded sets, manual priority weights,
// smooth round-robin, and per-account max concurrency.
func (p *Pool) PickForSession(realm, sessionKey, model string, exclude map[string]bool, page *PageSpec, allowed map[string]bool, maxPerAccount int) *Account {
	now := p.nowEpoch()

	if sessionKey != "" && page == nil {
		for _, uid := range p.affinity.Recent(sessionKey) {
			if exclude != nil && exclude[uid] {
				continue
			}
			if allowed != nil && !allowed[uid] {
				continue
			}
			acc := p.Get(uid)
			if acc == nil {
				continue
			}
			if realm != "" && acc.RealmValue() != realm {
				continue
			}
			if !acc.ReadyWithReserve(model, now, p.globalReserve()) {
				continue
			}
			if tryAcquireSlot(acc, maxPerAccount) {
				p.affinity.Bind(sessionKey, uid)
				return acc
			}
		}
	}

	acc := p.pick(realm, model, exclude, page, allowed, maxPerAccount, now)
	if acc == nil && page != nil {
		// Page had no usable account; fall back to full realm pool.
		acc = p.pick(realm, model, exclude, nil, allowed, maxPerAccount, now)
	}
	if acc != nil && sessionKey != "" && page == nil {
		p.affinity.Bind(sessionKey, acc.UID)
	}
	return acc
}

func (p *Pool) pick(realm, model string, exclude map[string]bool, page *PageSpec, allowed map[string]bool, maxPerAccount int, now float64) *Account {
	ptr := p.accounts.Load()
	if ptr == nil || len(*ptr) == 0 {
		return nil
	}
	all := *ptr

	snapshot := make([]*Account, 0, len(all))
	for _, a := range all {
		if realm != "" && a.RealmValue() != realm {
			continue
		}
		if allowed != nil && !allowed[a.UID] {
			continue
		}
		snapshot = append(snapshot, a)
	}
	if len(snapshot) == 0 {
		return nil
	}
	if page != nil {
		snapshot = pageSlice(snapshot, *page)
		if len(snapshot) == 0 {
			return nil
		}
	}

	// Tier 1: priority accounts with Weight > 1 via nginx smooth weighted round-robin.
	if acc := p.pickWeightedTier(snapshot, model, exclude, maxPerAccount, now); acc != nil {
		p.expiring.record(acc.UID, now)
		return acc
	}

	// Tier 1.5 (v2.3.5): real-time expiring-credits priority via smooth weighted
	// round-robin + 60s share cap so soon-to-expire credits are burned evenly
	// across all expiring accounts without overloading any single account.
	if acc := p.pickExpiringTier(snapshot, model, exclude, maxPerAccount, now); acc != nil {
		return acc
	}

	// Tier 2: regular round-robin using an atomic cursor per (realm, page).
	cursorKey := realm
	if page != nil {
		cursorKey = fmt.Sprintf("%s#p%d/%d", realm, page.Index, page.Size)
	}
	acc := p.rotatePick(snapshot, model, exclude, cursorKey, maxPerAccount, now)
	if acc != nil {
		p.expiring.record(acc.UID, now)
	}
	return acc
}

func (p *Pool) pickWeightedTier(snapshot []*Account, model string, exclude map[string]bool, maxPerAccount int, now float64) *Account {
	type weightedCandidate struct {
		acc    *Account
		weight int
	}

	var rejected map[string]bool
	for {
		var ready []weightedCandidate
		for _, acc := range snapshot {
			if exclude != nil && exclude[acc.UID] {
				continue
			}
			if rejected != nil && rejected[acc.UID] {
				continue
			}
			w := acc.WeightValue()
			if w <= 1 {
				continue
			}
			if eff := effectiveAccountCapacity(acc, maxPerAccount); eff > 0 && acc.Inflight.Load() >= int64(eff) {
				continue
			}
			if !acc.ReadyWithReserve(model, now, p.globalReserve()) {
				continue
			}
			ready = append(ready, weightedCandidate{acc: acc, weight: w})
		}
		if len(ready) == 0 {
			return nil
		}

		// Nginx smooth weighted round-robin over ready high-weight accounts.
		p.weightedMu.Lock()
		inSet := make(map[string]bool, len(ready))
		for _, c := range ready {
			inSet[c.acc.UID] = true
		}
		for k := range p.manualWeights {
			if !inSet[k] {
				delete(p.manualWeights, k)
			}
		}
		totalWeight := 0
		var chosen *Account
		chosenScore := 0
		for _, c := range ready {
			score := p.manualWeights[c.acc.UID] + c.weight
			p.manualWeights[c.acc.UID] = score
			totalWeight += c.weight
			if chosen == nil || score > chosenScore {
				chosen = c.acc
				chosenScore = score
			}
		}
		if chosen != nil {
			p.manualWeights[chosen.UID] -= totalWeight
		}
		p.weightedMu.Unlock()

		if chosen == nil {
			return nil
		}
		if tryAcquireSlot(chosen, maxPerAccount) {
			return chosen
		}
		if rejected == nil {
			rejected = make(map[string]bool, 4)
		}
		rejected[chosen.UID] = true
	}
}

// SetExpiringConfigFunc wires runtime panel settings (remaining_priority_enabled,
// expiring_window_days) into Tier 1.5 scheduling. Environment variables
// WB_EXPIRING_PRIORITY / WB_EXPIRING_WINDOW_DAYS still take precedence when set.
func (p *Pool) SetExpiringConfigFunc(fn func() (bool, float64)) {
	p.mu.Lock()
	p.expiringConfigFn = fn
	p.mu.Unlock()
}

func (p *Pool) effectiveExpiringPolicy() (bool, float64) {
	enabled := true
	winDays := defaultExpiringWindowDays
	p.mu.RLock()
	fn := p.expiringConfigFn
	p.mu.RUnlock()
	if fn != nil {
		enabled, winDays = fn()
	}
	if envEn, ok := expiringPriorityEnvOverride(); ok {
		enabled = envEn
	}
	if envWin, ok := parseExpiringEnvFloatOpt("WB_EXPIRING_WINDOW_DAYS"); ok {
		winDays = envWin
	}
	return enabled, winDays
}

func (p *Pool) pickExpiringTier(snapshot []*Account, model string, exclude map[string]bool, maxPerAccount int, now float64) *Account {
	enabled, winDays := p.effectiveExpiringPolicy()
	if !enabled || winDays <= 0 {
		return nil
	}
	shareCap := parseExpiringEnvFloat("WB_EXPIRING_SHARE_CAP", defaultExpiringShareCap)

	type expCand struct {
		acc    *Account
		weight int
		remSec float64
	}

	var rejected map[string]bool
	for {
		var ready []expCand
		for _, acc := range snapshot {
			if exclude != nil && exclude[acc.UID] {
				continue
			}
			if rejected != nil && rejected[acc.UID] {
				continue
			}
			if eff := effectiveAccountCapacity(acc, maxPerAccount); eff > 0 && acc.Inflight.Load() >= int64(eff) {
				continue
			}
			if !acc.ReadyWithReserve(model, now, p.globalReserve()) {
				continue
			}
			w := acc.ExpiringBoostWeightWithWindow(now, winDays)
			if w <= 0 {
				continue
			}
			if p.expiring.overShareCap(acc.UID, now, shareCap) {
				continue
			}
			rem, _ := acc.ExpiringSeconds(now)
			ready = append(ready, expCand{acc: acc, weight: w, remSec: rem})
		}
		if len(ready) == 0 {
			return nil
		}

		// Nginx smooth weighted round-robin across all eligible expiring accounts
		// so same-tier expiring accounts share traffic evenly instead of hammering one UID.
		p.weightedMu.Lock()
		if p.expiringWeights == nil {
			p.expiringWeights = make(map[string]int, len(ready))
		}
		inSet := make(map[string]bool, len(ready))
		for _, c := range ready {
			inSet[c.acc.UID] = true
		}
		for k := range p.expiringWeights {
			if !inSet[k] {
				delete(p.expiringWeights, k)
			}
		}
		totalWeight := 0
		var chosen *Account
		chosenScore := 0
		chosenRem := 0.0
		for _, c := range ready {
			score := p.expiringWeights[c.acc.UID] + c.weight
			p.expiringWeights[c.acc.UID] = score
			totalWeight += c.weight
			if chosen == nil || score > chosenScore || (score == chosenScore && c.remSec < chosenRem) {
				chosen = c.acc
				chosenScore = score
				chosenRem = c.remSec
			}
		}
		if chosen != nil {
			p.expiringWeights[chosen.UID] -= totalWeight
		}
		p.weightedMu.Unlock()

		if chosen == nil {
			return nil
		}
		if tryAcquireSlot(chosen, maxPerAccount) {
			p.expiring.record(chosen.UID, now)
			return chosen
		}
		if rejected == nil {
			rejected = make(map[string]bool, 4)
		}
		rejected[chosen.UID] = true
	}
}

func (p *Pool) cursorFor(key string) *atomic.Uint64 {
	p.cursorsMu.Lock()
	c, ok := p.cursors[key]
	if !ok {
		c = &atomic.Uint64{}
		p.cursors[key] = c
	}
	p.cursorsMu.Unlock()
	return c
}

func (p *Pool) rotatePick(group []*Account, model string, exclude map[string]bool, cursorKey string, maxPerAccount int, now float64) *Account {
	total := len(group)
	if total == 0 {
		return nil
	}
	cursor := p.cursorFor(cursorKey)
	start := int((cursor.Add(1) - 1) % uint64(total))
	for offset := 0; offset < total; offset++ {
		idx := (start + offset) % total
		acc := group[idx]
		if exclude != nil && exclude[acc.UID] {
			continue
		}
		if !acc.ReadyWithReserve(model, now, p.globalReserve()) {
			continue
		}
		if tryAcquireSlot(acc, maxPerAccount) {
			return acc
		}
	}
	return nil
}

func pageSlice(snapshot []*Account, page PageSpec) []*Account {
	if page.Size <= 1 || page.Size >= len(snapshot) {
		return snapshot
	}
	// snapshot is already sorted by UID from Reload(); ensure deterministic order.
	target := page.Index % page.Size
	if target < 0 {
		target += page.Size
	}
	out := make([]*Account, 0, (len(snapshot)/page.Size)+1)
	for rank, acc := range snapshot {
		if rank%page.Size == target {
			out = append(out, acc)
		}
	}
	return out
}

// NoteSuccess clears account-level penalties and optional model cooldown after a served request.
func (p *Pool) NoteSuccess(uid, model string) {
	acc := p.Get(uid)
	if acc == nil {
		return
	}
	acc.mu.Lock()
	if model != "" && acc.ModelCooldowns != nil {
		delete(acc.ModelCooldowns, model)
		delete(acc.ModelCooldowns, strings.ToLower(strings.TrimSpace(model)))
	}
	acc.Fails = 0
	acc.SoftStreak = 0
	acc.UnscopedStreak = 0
	acc.LastFailAt = 0
	acc.LastSoftAt = 0
	acc.CooldownUntil = 0
	acc.BalanceUntil = 0
	acc.BreakerUntil = 0
	acc.RestrictedUntil = 0
	acc.LastError = ""
	acc.LastErrorDetail = ""
	acc.TokenExpired = false
	acc.mu.Unlock()
}

// NoteFailure records a hard upstream/transport failure. 3 consecutive failures
// within the fail window trip a circuit breaker: 30m -> 1h -> 2h -> 4h -> 6h max.
func (p *Pool) NoteFailure(uid, msg string) {
	acc := p.Get(uid)
	if acc == nil {
		return
	}
	now := p.nowEpoch()
	acc.mu.Lock()
	acc.LastError = truncateStr(msg, 200)
	if p.failWindow > 0 && acc.LastFailAt > 0 && now-acc.LastFailAt > p.failWindow {
		acc.Fails = 0
	}
	acc.LastFailAt = now
	acc.Fails++
	if acc.Fails >= BreakerThreshold {
		wait := exponentialBackoff(acc.Fails, BreakerCooldownBase, BreakerCooldownMax, BreakerThreshold)
		until := now + wait
		if until > acc.BreakerUntil {
			acc.BreakerUntil = until
		}
		if until > acc.CooldownUntil {
			acc.CooldownUntil = until
		}
	}
	acc.mu.Unlock()
}

// NoteModelRateLimit records a model-scoped rate limit (429 / 6004).
// If resetAt > now, cooldown lasts until resetAt; otherwise uses the unscoped
// soft-rate ladder (60s -> 120s -> 240s -> 480s -> 600s max).
// When isCap && resetAt > 0, persists modelCaps atomically to disk.
func (p *Pool) NoteModelRateLimit(uid, model, detail string, resetAt float64, isCap bool) {
	acc := p.Get(uid)
	if acc == nil {
		return
	}
	now := p.nowEpoch()

	var persistPath string
	shouldPersist := false

	acc.mu.Lock()
	if detail != "" {
		acc.LastError = truncateStr(detail, 200)
		acc.LastErrorDetail = truncateStr(detail, 2000)
	} else {
		acc.LastError = "HTTP 429 (model rate limited)"
	}

	var until float64
	if resetAt > now {
		until = resetAt
	} else {
		if p.failWindow > 0 && acc.LastSoftAt > 0 && now-acc.LastSoftAt > p.failWindow {
			acc.SoftStreak = 0
			acc.UnscopedStreak = 0
		}
		acc.LastSoftAt = now
		acc.UnscopedStreak++
		wait := exponentialBackoff(acc.UnscopedStreak, SoftRateUnverifiedBase, SoftRateUnverifiedMax, 1)
		until = now + wait
	}

	if model != "" {
		if acc.ModelCooldowns == nil {
			acc.ModelCooldowns = make(map[string]float64)
		}
		for m, u := range acc.ModelCooldowns {
			if u <= now {
				delete(acc.ModelCooldowns, m)
			}
		}
		if until > acc.ModelCooldowns[model] {
			acc.ModelCooldowns[model] = until
		}
		if isCap && resetAt > 0 {
			if acc.ModelCaps == nil {
				acc.ModelCaps = make(map[string]float64)
			}
			if acc.ModelCaps[model] != resetAt {
				acc.ModelCaps[model] = resetAt
				persistPath = acc.Path
				shouldPersist = persistPath != ""
			}
		}
	}
	acc.mu.Unlock()

	if shouldPersist {
		_ = acc.patchDiskJSON(persistPath, func(raw map[string]any) {
			caps, _ := raw["modelCaps"].(map[string]any)
			if caps == nil {
				caps = make(map[string]any)
			}
			caps[model] = map[string]any{
				"at":    now,
				"reset": resetAt,
			}
			raw["modelCaps"] = caps
		})
	}
}

// NoteAccountSoftRate records a verified account-level 429 with exponential
// backoff: 600s -> 1200s -> 2400s -> 4800s -> 7200s (2h max).
func (p *Pool) NoteAccountSoftRate(uid, detail string) time.Duration {
	acc := p.Get(uid)
	if acc == nil {
		return 0
	}
	now := p.nowEpoch()
	acc.mu.Lock()
	if p.failWindow > 0 && acc.LastSoftAt > 0 && now-acc.LastSoftAt > p.failWindow {
		acc.SoftStreak = 0
		acc.UnscopedStreak = 0
	}
	acc.LastSoftAt = now
	acc.SoftStreak++
	waitSec := exponentialBackoff(acc.SoftStreak, SoftRateBase, SoftRateMax, 1)
	if detail != "" {
		acc.LastError = truncateStr(detail, 200)
		acc.LastErrorDetail = truncateStr(detail, 2000)
	} else {
		acc.LastError = "HTTP 429 (account rate limited)"
	}
	until := now + waitSec
	if until > acc.CooldownUntil {
		acc.CooldownUntil = until
	}
	acc.mu.Unlock()
	return time.Duration(waitSec * float64(time.Second))
}

// NoteBalanceCooled parks an out-of-credits account (HTTP 402) until the next
// local 04:00 reset wall clock.
func (p *Pool) NoteBalanceCooled(uid, detail string) {
	acc := p.Get(uid)
	if acc == nil {
		return
	}
	until := nextLocal4AM(p.nowTime())
	acc.mu.Lock()
	if detail != "" {
		acc.LastError = truncateStr(detail, 200)
		acc.LastErrorDetail = truncateStr(detail, 2000)
	} else {
		acc.LastError = "insufficient credits"
	}
	if until > acc.BalanceUntil {
		acc.BalanceUntil = until
	}
	if until > acc.CooldownUntil {
		acc.CooldownUntil = until
	}
	acc.mu.Unlock()
}

// NoteRestricted cools down ONLY the single account that received HTTP 403 for
// 24 hours (RestrictedDurationSec = 86400s) and persists restrictedUntil to
// disk. Other accounts in the realm are NEVER frozen (cross-account hold removed).
func (p *Pool) NoteRestricted(uid, detail string, _ int) {
	acc := p.Get(uid)
	if acc == nil {
		return
	}
	now := p.nowEpoch()
	target := now + RestrictedDurationSec

	acc.mu.Lock()
	acc.LastError = "HTTP 403 (cooled 24h)"
	if detail != "" {
		acc.LastErrorDetail = truncateStr(detail, 2000)
	}
	if acc.RestrictedUntil < target {
		acc.RestrictedUntil = target
	}
	if acc.CooldownUntil < target {
		acc.CooldownUntil = target
	}
	restrictedUntil := acc.RestrictedUntil
	persistPath := acc.Path
	acc.mu.Unlock()

	if persistPath != "" {
		_ = acc.patchDiskJSON(persistPath, func(raw map[string]any) {
			raw["restrictedUntil"] = restrictedUntil
		})
	}
}

// RestrictionHoldRemaining always returns 0 because realm-wide cross-account
// restriction holds are disabled; only the 403 account itself cools down 30m.
func (p *Pool) RestrictionHoldRemaining(_ string) time.Duration {
	return 0
}

// AllRestrictionHolds always returns an empty map (cross-account hold disabled).
func (p *Pool) AllRestrictionHolds() map[string]int {
	return map[string]int{}
}

// ResetRestrictionHolds clears active restriction holds for a specific realm,
// or all realms when realm is empty.
func (p *Pool) ResetRestrictionHolds(realm string) {
	if p == nil {
		return
	}
	p.restrictMu.Lock()
	if realm == "" {
		clear(p.restrictHold)
		clear(p.restrictEvents)
	} else {
		delete(p.restrictHold, realm)
		delete(p.restrictEvents, realm)
	}
	p.restrictMu.Unlock()
}

// ClampRestrictionHolds caps any active restriction holds to at most maxSec seconds
// from now (or clears all holds if maxSec <= 0).
func (p *Pool) ClampRestrictionHolds(maxSec int) {
	if p == nil {
		return
	}
	now := p.nowEpoch()
	p.restrictMu.Lock()
	if maxSec <= 0 {
		clear(p.restrictHold)
	} else {
		limit := now + float64(maxSec)
		for realm, until := range p.restrictHold {
			if until > limit {
				p.restrictHold[realm] = limit
			}
		}
	}
	p.restrictMu.Unlock()
}

func exponentialBackoff(count int, base, capVal float64, offset int) float64 {
	step := count - offset
	if step < 0 {
		step = 0
	}
	if step > 20 {
		step = 20
	}
	val := base * math.Exp2(float64(step))
	if val > capVal {
		return capVal
	}
	return val
}

func nextLocal4AM(now time.Time) float64 {
	loc := now.Location()
	y, m, d := now.Date()
	t := time.Date(y, m, d, 4, 0, 0, 0, loc)
	if !t.After(now) {
		t = time.Date(y, m, d+1, 4, 0, 0, 0, loc)
	}
	return float64(t.Unix())
}

func truncateStr(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}

var atomicTmpSeq atomic.Uint64

// patchDiskJSON reads path as a generic JSON object, applies patch in-place
// preserving all unknown fields, and writes back atomically via temp file + rename.
func (a *Account) patchDiskJSON(path string, patch func(raw map[string]any)) error {
	if path == "" {
		return nil
	}
	a.saveMu.Lock()
	defer a.saveMu.Unlock()

	raw := make(map[string]any)
	mode := os.FileMode(0600)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
		if data, readErr := os.ReadFile(path); readErr == nil && len(bytes.TrimSpace(data)) > 0 {
			dec := json.NewDecoder(bytes.NewReader(data))
			dec.UseNumber()
			_ = dec.Decode(&raw)
		}
	}

	patch(raw)

	encoded, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	tmpPath := fmt.Sprintf("%s.%d.%d.tmp", path, os.Getpid(), atomicTmpSeq.Add(1))
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(encoded); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	a.mu.Lock()
	// Invalidate cached stat fingerprint so the next Pool.Reload() re-parses
	// any patched fields (product, note, proxy, enabled, etc.) from disk,
	// while still updating cached extras immediately in memory.
	a.fileModTime = time.Time{}
	a.fileSize = 0
	a.applyRawExtrasLocked(raw)
	a.mu.Unlock()
	return nil
}

func (a *Account) applyRawExtrasLocked(raw map[string]any) {
	if raw == nil {
		return
	}
	if c, ok := raw["credits"].(map[string]any); ok {
		a.creditsRaw = c
		if rem, ok := floatFieldOK(c, "remain"); ok {
			a.creditsRemain = &rem
		} else {
			a.creditsRemain = nil
		}
		if sz, ok := floatFieldOK(c, "size"); ok {
			a.creditsSize = &sz
		} else {
			a.creditsSize = nil
		}
	} else if _, has := raw["credits"]; has {
		a.creditsRaw = nil
		a.creditsRemain = nil
		a.creditsSize = nil
	}
	a.lastCheckin = raw["lastCheckin"]
	a.lastDailyChat = raw["lastDailyChat"]
	a.lastActivityReport = raw["lastActivityReport"]
	a.addedAt = raw["addedAt"]
	if caps, ok := raw["modelCaps"].(map[string]any); ok {
		a.modelCapsRaw = caps
	} else {
		a.modelCapsRaw = nil
	}
}

func floatFieldOK(m map[string]any, key string) (float64, bool) {
	v, ok := m[key]
	if !ok || v == nil {
		return 0, false
	}
	switch tv := v.(type) {
	case json.Number:
		f, err := tv.Float64()
		return f, err == nil
	case float64:
		return tv, true
	case int64:
		return float64(tv), true
	case int:
		return float64(tv), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(tv), 64)
		return f, err == nil
	}
	return 0, false
}

// --- JSON parsing helpers matching wb_accounts.py ---

func parseAccountJSON(data []byte, path string, modTime time.Time, size int64) (*Account, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var raw map[string]any
	if err := dec.Decode(&raw); err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, nil
	}

	token := strField(raw, "accessToken")
	source := strField(raw, "source")
	apiKeyStr := ""
	apiKeyFlag := false
	if v, ok := raw["apiKey"]; ok && v != nil {
		switch tv := v.(type) {
		case bool:
			apiKeyFlag = tv
		case string:
			apiKeyStr = strings.TrimSpace(tv)
			if apiKeyStr != "" {
				apiKeyFlag = true
				if token == "" {
					token = apiKeyStr
				}
			}
		}
	}
	isKey := apiKeyFlag || strings.EqualFold(source, "api_key") || strings.EqualFold(source, "api-key") || isAPIKeyToken(token)

	uid := strings.TrimSpace(strField(raw, "uid"))
	if uid == "" && isKey {
		if derived := apiKeyID(token); derived != "" {
			uid = "apikey-" + derived
		}
	}
	if uid == "" {
		uid = jwtUID(token)
	}
	if uid == "" {
		return nil, nil
	}

	// Encrypted CN desktop nicknames are objects or contain "$wbEncrypted".
	nickname := ""
	if rawNick, ok := raw["nickname"].(string); ok && !strings.Contains(rawNick, "$wbEncrypted") {
		nickname = strings.TrimSpace(rawNick)
	}

	domain := strings.TrimSpace(strField(raw, "domain"))
	realm := strings.TrimSpace(strField(raw, "realm"))
	if isKey {
		realm = "cn"
	} else if realm == "" {
		realm = detectRealmFromToken(token, domain)
	}
	if domain == "" {
		domain = defaultDomainForRealm(realm)
	}

	platform := strings.TrimSpace(strField(raw, "platform"))
	if platform == "" {
		platform = "CLI"
	}

	product := normalizeProduct(strField(raw, "product"))

	enterpriseID := strings.TrimSpace(strField(raw, "enterpriseId"))
	if enterpriseID == "" {
		enterpriseID = jwtEnterpriseID(token)
	}

	refreshToken := strings.TrimSpace(strField(raw, "refreshToken"))

	var expiresAt float64
	if !isKey {
		expiresAt = normalizeEpoch(raw["expiresAt"])
		if expiresAt == 0 {
			expiresAt = jwtExp(token)
		}
	}

	if source == "" {
		if isKey {
			source = "api-key"
		} else {
			source = "oauth"
		}
	}

	enabled := true
	if v, ok := raw["enabled"]; ok && v != nil {
		if b, ok := v.(bool); ok {
			enabled = b
		}
	}
	tasksEnabled := enabled
	if v, ok := raw["tasksEnabled"]; ok && v != nil {
		if b, ok := v.(bool); ok {
			tasksEnabled = b
		}
	}

	weight := 1
	if w := int(floatField(raw, "weight")); w >= 1 {
		if w > 100 {
			w = 100
		}
		weight = w
	}

	maxConc := DefaultMaxConcurrency
	if mc := int(floatField(raw, "maxConcurrency")); mc >= 1 {
		if mc > 200 {
			mc = 200
		}
		maxConc = mc
	}

	var reserveOverride *int
	if v, exists := raw["reserveCreditsOverride"]; exists && v != nil {
		if n, ok := parseNonNegIntAny(v); ok {
			reserveOverride = &n
		}
	}
	lastAuthErr := strings.TrimSpace(strField(raw, "lastAuthError"))
	lastAuthErrAt := floatField(raw, "lastAuthErrorAt")

	note := ""
	if rawNote, ok := raw["note"].(string); ok {
		note = truncateStr(strings.TrimSpace(rawNote), 200)
	}

	disabledModels, disabledSet := parseDisabledModels(raw["disabledModels"])

	restrictedUntil := floatField(raw, "restrictedUntil")
	if restrictedUntil < 0 {
		restrictedUntil = 0
	}

	modelCaps := parseModelCaps(raw["modelCaps"])

	diskExpiredFlag, _ := raw["tokenExpired"].(bool)
	tokenExpiredDisk := diskExpiredFlag || floatField(raw, "revokedAt") > 0
	revokedReason := strings.TrimSpace(strField(raw, "revokedReason"))

	acc := &Account{
		UID:             uid,
		Realm:           realm,
		Enabled:         enabled,
		TasksEnabled:    tasksEnabled,
		Nickname:        nickname,
		Note:            note,
		Platform:        platform,
		Product:         product,
		Domain:          domain,
		AccessToken:     token,
		RefreshToken:    refreshToken,
		APIKey:          apiKeyStr,
		APIKeyFlag:      apiKeyFlag,
		EnterpriseID:    enterpriseID,
		ProxySlot:       strings.TrimSpace(strField(raw, "proxySlot")),
		ProxyLegacy:     strings.TrimSpace(strField(raw, "proxy")),
		Weight:          weight,
		MaxConcurrency:         maxConc,
		ReserveCreditsOverride: reserveOverride,
		ExpiresAt:              expiresAt,
		LastAuthError:          lastAuthErr,
		LastAuthErrorAt:        lastAuthErrAt,
		RestrictedUntil: restrictedUntil,
		DisabledModels:  disabledModels,
		ModelCaps:       modelCaps,
		Source:          source,
		Tier:            raw["tier"],
		Path:            path,
		TokenExpired:    token == "" || tokenExpiredDisk,
		ModelCooldowns:  make(map[string]float64),
		disabledSet:     disabledSet,
		fileModTime:     modTime,
		fileSize:        size,
	}
	if tokenExpiredDisk {
		if revokedReason != "" {
			acc.LastError = "凭证已撤销 (" + revokedReason + ")"
		} else {
			acc.LastError = "凭证已失效，请重新登录"
		}
	}
	acc.applyRawExtrasLocked(raw)

	// Restore active modelCaps into runtime ModelCooldowns so they block immediately.
	now := float64(time.Now().Unix())
	for mid, until := range modelCaps {
		if until > now {
			acc.ModelCooldowns[mid] = until
		}
	}

	return acc, nil
}

func parseDisabledModels(v any) ([]string, map[string]bool) {
	items, ok := v.([]any)
	if !ok || len(items) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(items))
	seen := make(map[string]bool, len(items))
	for _, it := range items {
		s, ok := it.(string)
		if !ok {
			continue
		}
		m := strings.ToLower(strings.TrimSpace(s))
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		out = append(out, m)
	}
	return out, seen
}

func parseModelCaps(v any) map[string]float64 {
	m, ok := v.(map[string]any)
	if !ok || len(m) == 0 {
		return make(map[string]float64)
	}
	out := make(map[string]float64, len(m))
	for model, entry := range m {
		if model == "" || entry == nil {
			continue
		}
		switch tv := entry.(type) {
		case json.Number:
			if f, err := tv.Float64(); err == nil && f > 0 {
				out[model] = f
			}
		case float64:
			if tv > 0 {
				out[model] = tv
			}
		case map[string]any:
			until := floatField(tv, "reset")
			if until <= 0 {
				until = floatField(tv, "until")
			}
			if until > 0 {
				out[model] = until
			}
		}
	}
	return out
}

func strField(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func floatField(m map[string]any, key string) float64 {
	v, ok := m[key]
	if !ok || v == nil {
		return 0
	}
	switch tv := v.(type) {
	case json.Number:
		f, _ := tv.Float64()
		return f
	case float64:
		return tv
	case int64:
		return float64(tv)
	case int:
		return float64(tv)
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(tv), 64)
		return f
	}
	return 0
}

func normalizeEpoch(v any) float64 {
	if v == nil {
		return 0
	}
	var num float64
	switch tv := v.(type) {
	case json.Number:
		f, err := tv.Float64()
		if err != nil {
			return 0
		}
		num = f
	case float64:
		num = tv
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(tv), 64)
		if err != nil {
			return 0
		}
		num = f
	default:
		return 0
	}
	if num > 1e11 {
		num /= 1000.0
	}
	return math.Trunc(num)
}

func normalizeProduct(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "vscode", "vsc":
		return "vscode"
	case "cli":
		return "cli"
	default:
		return "workbuddy"
	}
}

func apiKeyID(token string) string {
	text := token
	for _, prefix := range []string{"ck_", "pt_"} {
		if strings.HasPrefix(text, prefix) {
			text = strings.TrimPrefix(text, prefix)
			break
		}
	}
	if idx := strings.IndexByte(text, '.'); idx >= 0 {
		text = text[:idx]
	}
	var b strings.Builder
	for i := 0; i < len(text); i++ {
		c := text[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func jwtClaims(token string) map[string]any {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return nil
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	var claims map[string]any
	if err := dec.Decode(&claims); err != nil {
		return nil
	}
	return claims
}

func jwtExp(token string) float64 {
	claims := jwtClaims(token)
	if claims == nil {
		return 0
	}
	return normalizeEpoch(claims["exp"])
}

func jwtUID(token string) string {
	claims := jwtClaims(token)
	if claims == nil {
		return ""
	}
	return strings.TrimSpace(strField(claims, "sub"))
}

func jwtIssuer(token string) string {
	claims := jwtClaims(token)
	if claims == nil {
		return ""
	}
	return strings.TrimSpace(strField(claims, "iss"))
}

func jwtEnterpriseID(token string) string {
	claims := jwtClaims(token)
	if claims == nil {
		return ""
	}
	for _, k := range []string{"enterpriseId", "enterprise_id"} {
		if s := strings.TrimSpace(strField(claims, k)); s != "" {
			return s
		}
	}
	return ""
}

func detectRealmFromToken(token, domain string) string {
	iss := strings.ToLower(jwtIssuer(token))
	for _, m := range cnRealmMarkers {
		if strings.Contains(iss, m) {
			return "cn"
		}
	}
	for _, m := range intlRealmMarkers {
		if strings.Contains(iss, m) {
			return "intl"
		}
	}
	dom := strings.ToLower(domain)
	for _, m := range cnRealmMarkers {
		if strings.Contains(dom, m) {
			return "cn"
		}
	}
	for _, m := range intlRealmMarkers {
		if strings.Contains(dom, m) {
			return "intl"
		}
	}
	return "intl"
}

func defaultDomainForRealm(realm string) string {
	if realm == "cn" {
		return "copilot.tencent.com"
	}
	return "www.workbuddy.ai"
}


func copyIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func parseNonNegIntAny(v any) (int, bool) {
	switch x := v.(type) {
	case float64:
		if x >= 0 {
			return int(x), true
		}
	case int:
		if x >= 0 {
			return x, true
		}
	case int64:
		if x >= 0 {
			return int(x), true
		}
	case json.Number:
		if i, err := x.Int64(); err == nil && i >= 0 {
			return int(i), true
		}
		if f, err := x.Float64(); err == nil && f >= 0 {
			return int(f), true
		}
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0, false
		}
		if i, err := strconv.Atoi(s); err == nil && i >= 0 {
			return i, true
		}
	}
	return 0, false
}

// EffectiveReserveCredits returns the effective reserve threshold for this account:
// explicit per-account ReserveCreditsOverride (including 0 = drain to zero) wins
// over globalReserve (v2.4.2).
func (a *Account) EffectiveReserveCredits(globalReserve int) int {
	if a == nil {
		return 0
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.ReserveCreditsOverride != nil {
		return *a.ReserveCreditsOverride
	}
	if globalReserve > 0 {
		return globalReserve
	}
	return 0
}

// IsReserveBlocked reports whether the account's known remaining credits are at
// or below its effective reserve threshold.
func (a *Account) IsReserveBlocked(globalReserve int) bool {
	if a == nil {
		return false
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	res := globalReserve
	if a.ReserveCreditsOverride != nil {
		res = *a.ReserveCreditsOverride
	}
	if res <= 0 || a.creditsRemain == nil {
		return false
	}
	return *a.creditsRemain <= float64(res)
}
