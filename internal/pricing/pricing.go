package pricing

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultOpenRouterURL is the public OpenRouter models catalog endpoint.
	DefaultOpenRouterURL = "https://openrouter.ai/api/v1/models"
	// DefaultUSDCNY is the default USD -> CNY exchange rate.
	DefaultUSDCNY = 7.25
	// DefaultRefreshMinutes matches wb_pricing.DEFAULT_REFRESH_MINUTES.
	DefaultRefreshMinutes = 5.0
	// DefaultTokenUnit is the token denominator (per 1M tokens).
	DefaultTokenUnit = 1_000_000.0

	maxPricingLogs    = 40
	openRouterMaxBody = 64 * 1024 * 1024 // 64 MiB safety cap
)

var (
	orIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._:-]+$`)
	weekdayKeys = map[string]string{
		"monday": "mon", "tuesday": "tue", "wednesday": "wed", "thursday": "thu",
		"friday": "fri", "saturday": "sat", "sunday": "sun",
		"mon": "mon", "tue": "tue", "wed": "wed", "thu": "thu",
		"fri": "fri", "sat": "sat", "sun": "sun",
	}
	weekdayOrder = []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"}
	weekdayCN    = map[string]string{
		"mon": "周一", "tue": "周二", "wed": "周三", "thu": "周四",
		"fri": "周五", "sat": "周六", "sun": "周日",
	}
	// variantSuffixes mirrors wb_pricing.VARIANT_SUFFIXES.
	variantSuffixes = []struct {
		suffix  string
		enabled bool
	}{
		{"-lkeap", true},
		{"-taiji", true},
		{"-volc", true},
		{"-sg", true},
		{"-f", false},
		{"-dev", false},
		{"-x", false},
	}
	// builtinOverrides mirrors wb_pricing.OVERRIDES.
	builtinOverrides = map[string]string{
		"hy4-preview-f":        "tencent/hy4-preview",
		"hy4-preview-dev":      "tencent/hy4-preview",
		"hy4-preview-x":        "tencent/hy4-preview",
		"hy3-x":                "tencent/hy3",
		"kimi-k3-1":            "moonshotai/kimi-k3",
		"kimi-k2.7":            "moonshotai/kimi-k2.7-code",
		"glm-5.0-turbo":        "z-ai/glm-5-turbo",
		"deepseek-v3-1":        "deepseek/deepseek-chat-v3.1",
		"deepseek-v3-1-volc":   "deepseek/deepseek-chat-v3.1",
		"deepseek-v3-2-volc":   "deepseek/deepseek-v3.2",
		"deepseek-v3-0324":     "deepseek/deepseek-chat-v3-0324",
		"hunyuan-2.0-instruct": "tencent/hunyuan-a13b-instruct",
		"hunyuan-chat":         "tencent/hunyuan-a13b-instruct",
	}
	virtualAliases = map[string]bool{
		"default-model":   true,
		"fast-model":      true,
		"reasoning-model": true,
		"coding-model":    true,
		"vision-model":    true,
	}
)

// ModelPrice describes the per-1M-token USD rates for a model.
type ModelPrice struct {
	PromptPerM     float64
	CompletionPerM float64
	CachedPerM     float64
	Source         string
	OpenRouterID   string
}

type flatRates struct {
	InputCacheHit  *float64 `json:"input_cache_hit"`
	InputCacheMiss *float64 `json:"input_cache_miss"`
	Output         *float64 `json:"output"`
}

type rateBand struct {
	Flat            flatRates `json:"flat"`
	MinPromptTokens *int64    `json:"min_prompt_tokens,omitempty"`
	Days            []string  `json:"days,omitempty"`
	Start           *int      `json:"start,omitempty"`
	End             *int      `json:"end,omitempty"`
}

type policyRecord struct {
	ID            string     `json:"id"`
	Model         string     `json:"model"`
	OpenRouterID  string     `json:"or_id"`
	Currency      string     `json:"currency"`
	Unit          float64    `json:"unit"`
	USDCNY        float64    `json:"usd_cny"`
	Flat          flatRates  `json:"flat"`
	Bands         []rateBand `json:"bands"`
	Via           string     `json:"via"`
	InheritedFrom string     `json:"inherited_from,omitempty"`
	OverrideFrom  string     `json:"override_from,omitempty"`
	FirstSeen     float64    `json:"first_seen"`
	Source        string     `json:"-"`
}

type timelineEntry struct {
	At       float64           `json:"at"`
	Policies map[string]string `json:"policies"`
}

type openRouterPricing struct {
	Prompt         string           `json:"prompt"`
	Completion     string           `json:"completion"`
	InputCacheRead string           `json:"input_cache_read"`
	Overrides      []map[string]any `json:"overrides"`
}

// RowCost holds the computed CNY cost and optional hover details for a single usage row.
type RowCost struct {
	CNY           float64
	Known         bool
	Disabled      bool
	Band          *int
	Source        string
	SourceAt      *float64
	Backfilled    bool
	Rates         map[string]any
	Unit          float64
	Currency      string
	USDCNY        float64
	OpenRouterID  string
	Via           string
	InheritedFrom string
	OverrideFrom  string
	BandNote      string
	ViaDerived    bool
}

// Engine manages WorkBuddy model pricing, OpenRouter refreshes, historical
// policy lookups, and manual mappings. All methods are safe for concurrent use.
type Engine struct {
	usageDir    string
	accountsDir string

	mu              sync.RWMutex
	httpClient      *http.Client
	openRouterURL   string
	usdCNY          float64
	masterEnabled   bool
	variantInherit  bool
	intervalMinutes float64

	builtins        map[string]*policyRecord
	policies        map[string]*policyRecord // policy_id -> policyRecord
	timeline        []timelineEntry          // sorted ascending by At
	currentAssign   map[string]string        // model -> policy_id
	currentAt       float64
	models          map[string]ModelPrice    // active effective prices
	modelPolicies   map[string]*policyRecord // active effective full policy per model
	manualOverrides map[string]string        // runtime + settings overrides
	markups         map[string]float64       // optional pricing-markup.json
	orCatalog       map[string]openRouterPricing
	orByNorm        map[string][]string

	lastRun    float64
	nextRun    float64
	lastError  string
	lastModels int
	lastExtra  int
	logs       []string
}

// NewEngine initializes a pricing Engine, loading built-in model prices,
// optional settings.json mappings/toggles, pricing-overrides.json,
// pricing-markup.json, pricing-policies.jsonl, and pricing-timeline.jsonl.
func NewEngine(usageDir, accountsDir string) *Engine {
	if accountsDir == "" && usageDir != "" {
		accountsDir = filepath.Join(filepath.Dir(filepath.Clean(usageDir)), "accounts")
	}
	e := &Engine{
		usageDir:        usageDir,
		accountsDir:     accountsDir,
		httpClient:      &http.Client{Timeout: 45 * time.Second},
		openRouterURL:   DefaultOpenRouterURL,
		usdCNY:          DefaultUSDCNY,
		masterEnabled:   true,
		variantInherit:  true,
		intervalMinutes: DefaultRefreshMinutes,
		builtins:        make(map[string]*policyRecord),
		policies:        make(map[string]*policyRecord),
		currentAssign:   make(map[string]string),
		models:          make(map[string]ModelPrice),
		modelPolicies:   make(map[string]*policyRecord),
		manualOverrides: make(map[string]string),
		markups:         make(map[string]float64),
		orCatalog:       make(map[string]openRouterPricing),
		orByNorm:        make(map[string][]string),
	}
	e.loadBuiltins()
	e.loadSettings()
	e.loadOverridesFile()
	e.loadMarkupFile()
	e.loadPoliciesAndTimeline()
	e.rebuildEffectiveModelsLocked()
	return e
}

// SetHTTPClient overrides the HTTP client used by RefreshFromOpenRouter.
func (e *Engine) SetHTTPClient(client *http.Client) {
	if client == nil {
		return
	}
	e.mu.Lock()
	e.httpClient = client
	e.mu.Unlock()
}

// SetOpenRouterURL overrides the OpenRouter API endpoint (primarily for tests).
func (e *Engine) SetOpenRouterURL(rawURL string) {
	e.mu.Lock()
	e.openRouterURL = strings.TrimSpace(rawURL)
	e.mu.Unlock()
}

// USDCNY returns the current USD-to-CNY conversion rate.
func (e *Engine) USDCNY() float64 {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.usdCNY > 0 {
		return e.usdCNY
	}
	return DefaultUSDCNY
}

// SetUSDCNY updates the USD-to-CNY conversion rate.
func (e *Engine) SetUSDCNY(rate float64) {
	if rate <= 0 || math.IsNaN(rate) || math.IsInf(rate, 0) {
		return
	}
	e.mu.Lock()
	e.usdCNY = rate
	e.mu.Unlock()
}

// Enabled reports whether the pricing master switch is on.
func (e *Engine) Enabled() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.masterEnabled
}

// SetEnabled sets the pricing master switch.
func (e *Engine) SetEnabled(on bool) {
	e.mu.Lock()
	e.masterEnabled = on
	e.mu.Unlock()
}

// GetPrice returns the currently active ModelPrice for a model, if known.
func (e *Engine) GetPrice(model string) (ModelPrice, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	mp, ok := e.lookupModelPriceLocked(model)
	return mp, ok
}

// CurrentPolicyID returns the active policy ID for a model (empty if none).
func (e *Engine) CurrentPolicyID(model string) string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if !e.masterEnabled {
		return ""
	}
	return e.currentAssign[model]
}

// CostCNY computes the estimated equivalent cost in CNY for the given model and
// token counts using the active pricing table.
func (e *Engine) CostCNY(model string, promptTok, compTok, cachedTok int64) (cny float64, known bool) {
	rc := e.CostForRow(model, "", 0, promptTok, compTok, cachedTok, false)
	return rc.CNY, rc.Known
}

// CostForRow computes the estimated CNY cost for a usage row, honoring
// historical policy references (`cost_policy`), conditional bands (prompt
// length or UTC time-of-day), markups, and optional hover breakdown details.
func (e *Engine) CostForRow(model, costPolicy string, at float64, promptTok, compTok, cachedTok int64, withDetails bool) RowCost {
	e.mu.RLock()
	defer e.mu.RUnlock()

	if !e.masterEnabled {
		return RowCost{
			Known:    false,
			Disabled: true,
			Source:   "builtin",
		}
	}
	model = strings.TrimSpace(model)
	if model == "" || costPolicy == "codearts:unpriced" || costPolicy == "media" {
		src := costPolicy
		if src == "" {
			src = "builtin"
		}
		return RowCost{
			Known:  false,
			Source: src,
		}
	}

	var (
		pol        *policyRecord
		source     string
		sourceAt   *float64
		backfilled bool
	)

	if costPolicy != "" {
		if p, ok := e.policies[costPolicy]; ok {
			pol = p
			source = p.ID
			if p.FirstSeen > 0 {
				fs := p.FirstSeen
				sourceAt = &fs
			}
		}
	}
	if pol == nil && costPolicy == "" && at > 0 && len(e.timeline) > 0 {
		if pid, bf := e.policyRefAtLocked(at, model); pid != "" {
			if p, ok := e.policies[pid]; ok {
				pol = p
				source = p.ID
				backfilled = bf
				if p.FirstSeen > 0 {
					fs := p.FirstSeen
					sourceAt = &fs
				}
			}
		}
	}
	if pol == nil {
		if p, ok := e.lookupPolicyLocked(model); ok {
			pol = p
			if p.ID != "" && p.Source != "builtin" {
				source = p.ID
				if p.FirstSeen > 0 {
					fs := p.FirstSeen
					sourceAt = &fs
				}
			} else {
				source = "builtin"
			}
		}
	}
	if pol == nil {
		return RowCost{
			Known:  false,
			Source: "builtin",
		}
	}

	rate, bandIdx := selectBand(pol, at, promptTok)
	miss := pickRate(rate.InputCacheMiss, nil)
	hit := pickRate(rate.InputCacheHit, rate.InputCacheMiss)
	outRate := pickRate(rate.Output, nil)

	prompt := float64(maxInt64(0, promptTok))
	cached := float64(maxInt64(0, cachedTok))
	if cached > prompt {
		cached = prompt
	}
	uncached := prompt - cached
	output := float64(maxInt64(0, compTok))

	unit := pol.Unit
	if unit <= 0 {
		unit = DefaultTokenUnit
	}
	currency := pol.Currency
	if currency == "" {
		currency = "USD"
	}
	usdCNY := pol.USDCNY
	if usdCNY <= 0 {
		usdCNY = e.usdCNY
	}
	if usdCNY <= 0 {
		usdCNY = DefaultUSDCNY
	}
	factor := 1.0
	if strings.EqualFold(currency, "USD") {
		factor = usdCNY
	}

	cny := (uncached*miss + cached*hit + output*outRate) / unit * factor
	if markup := e.markups[model]; markup > 0 && markup != 1.0 {
		cny *= markup
	}

	res := RowCost{
		CNY:        cny,
		Known:      true,
		Band:       bandIdx,
		Source:     source,
		SourceAt:   sourceAt,
		Backfilled: backfilled,
	}

	if withDetails {
		via, inherited, overrideFrom, derived := e.matchSourceLocked(pol, model)
		ratesMap := map[string]any{
			"input_cache_hit":  nilOrFloat(rate.InputCacheHit),
			"input_cache_miss": nilOrFloat(rate.InputCacheMiss),
			"output":           nilOrFloat(rate.Output),
		}
		res.Rates = ratesMap
		res.Unit = unit
		res.Currency = currency
		res.USDCNY = usdCNY
		res.OpenRouterID = pol.OpenRouterID
		res.Via = via
		res.InheritedFrom = inherited
		res.OverrideFrom = overrideFrom
		res.ViaDerived = derived
		if bandIdx != nil {
			res.BandNote = formatBandNote(pol, *bandIdx)
		}
	}
	return res
}

// RefreshFromOpenRouter fetches https://openrouter.ai/api/v1/models, resolves
// WorkBuddy models (including overrides and variant suffix stripping), updates
// in-memory prices & policies, and persists newly discovered policies to disk.
func (e *Engine) RefreshFromOpenRouter(ctx context.Context) error {
	e.mu.RLock()
	if !e.masterEnabled {
		e.mu.RUnlock()
		return errors.New("pricing is disabled")
	}
	endpoint := e.openRouterURL
	client := e.httpClient
	e.mu.RUnlock()

	if endpoint == "" {
		endpoint = DefaultOpenRouterURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return e.recordRefreshErr(err)
	}
	req.Header.Set("User-Agent", "workbuddy2api-hub-pricing/1.0")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return e.recordRefreshErr(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return e.recordRefreshErr(fmt.Errorf("openrouter returned HTTP %d", resp.StatusCode))
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, openRouterMaxBody))
	if err != nil {
		return e.recordRefreshErr(err)
	}

	var payload struct {
		Data []struct {
			ID      string            `json:"id"`
			Pricing openRouterPricing `json:"pricing"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return e.recordRefreshErr(fmt.Errorf("decode openrouter payload: %w", err))
	}

	orModels := make(map[string]openRouterPricing, len(payload.Data))
	for _, item := range payload.Data {
		id := strings.TrimSpace(item.ID)
		if id != "" {
			orModels[id] = item.Pricing
		}
	}
	if len(orModels) == 0 {
		return e.recordRefreshErr(errors.New("openrouter returned empty model list"))
	}

	byNorm := indexOpenRouter(orModels)
	now := float64(time.Now().UnixNano()) / 1e9

	e.mu.Lock()
	defer e.mu.Unlock()

	e.orCatalog = orModels
	e.orByNorm = byNorm

	candidates := e.candidateModelIDsLocked()
	newAssign := make(map[string]string, len(candidates))
	addedPolicies := make([]*policyRecord, 0)
	overriddenCount := 0
	unpricedCount := 0

	for _, hubID := range candidates {
		ref, via, inherited, overrideFrom := e.resolveOpenRouterLocked(hubID, orModels, byNorm)
		if ref == "" {
			unpricedCount++
			continue
		}
		if via == "override" || via == "variant" {
			overriddenCount++
		}
		orp := orModels[ref]
		flat := ratesFromOpenRouter(orp)
		bands := bandsFromOpenRouter(orp)
		pid := computePolicyID(hubID, flat, bands, e.usdCNY)
		pol, exists := e.policies[pid]
		if !exists {
			pol = &policyRecord{
				ID:            pid,
				Model:         hubID,
				OpenRouterID:  ref,
				Currency:      "USD",
				Unit:          DefaultTokenUnit,
				USDCNY:        e.usdCNY,
				Flat:          flat,
				Bands:         bands,
				Via:           via,
				InheritedFrom: inherited,
				OverrideFrom:  overrideFrom,
				FirstSeen:     now,
				Source:        "openrouter",
			}
			e.policies[pid] = pol
			addedPolicies = append(addedPolicies, pol)
		}
		newAssign[hubID] = pid
	}

	if len(newAssign) == 0 {
		err := errors.New("fetched openrouter catalog but matched 0 models")
		e.lastError = err.Error()
		e.appendLogLocked(err.Error())
		return err
	}

	assignChanged := !mapsEqual(e.currentAssign, newAssign)
	e.currentAssign = newAssign
	e.currentAt = now
	e.lastRun = now
	e.lastError = ""
	e.lastModels = len(newAssign)
	if e.intervalMinutes > 0 {
		e.nextRun = now + e.intervalMinutes*60.0
	}
	if assignChanged || len(e.timeline) == 0 {
		e.timeline = append(e.timeline, timelineEntry{
			At:       now,
			Policies: cloneStringMap(newAssign),
		})
	}
	e.rebuildEffectiveModelsLocked()

	// Best-effort persistence to pricing-policies.jsonl & pricing-timeline.jsonl.
	if e.usageDir != "" {
		if len(addedPolicies) > 0 {
			_ = appendJSONL(filepath.Join(e.usageDir, "pricing-policies.jsonl"), addedPolicies)
		}
		if assignChanged || len(e.timeline) == 1 {
			_ = appendJSONL(filepath.Join(e.usageDir, "pricing-timeline.jsonl"), []timelineEntry{{
				At:       now,
				Policies: newAssign,
			}})
		}
	}

	e.appendLogLocked(fmt.Sprintf("已取价：%d 个模型（新增策略 %d，人工覆盖 %d，未定价 %d）",
		len(newAssign), len(addedPolicies), overriddenCount, unpricedCount))
	return nil
}

// SetMapping persists a manual hub-model -> OpenRouter ID mapping (empty
// openrouterID clears the mapping). Matches POST /pricing/mapping.
func (e *Engine) SetMapping(model, openrouterID string) error {
	_, err := e.SetMappingResult(model, openrouterID)
	return err
}

// SetMappingResult persists a manual mapping and returns the exact JSON object
// expected by dashboard.html's savePricingMapping handler.
func (e *Engine) SetMappingResult(model, openrouterID string) (map[string]any, error) {
	model = strings.TrimSpace(model)
	openrouterID = strings.TrimSpace(openrouterID)
	if model == "" {
		return nil, errors.New("model is required")
	}
	if openrouterID != "" && !orIDPattern.MatchString(openrouterID) {
		return nil, errors.New("or_id must look like 'vendor/model'")
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	if !e.masterEnabled {
		return map[string]any{
			"ok":  false,
			"msg": "价估算已关闭，请先启用",
		}, nil
	}

	if openrouterID == "" {
		delete(e.manualOverrides, model)
	} else {
		e.manualOverrides[model] = openrouterID
	}

	if e.usageDir != "" {
		if err := writeJSONAtomic(filepath.Join(e.usageDir, "pricing-overrides.json"), e.manualOverrides); err != nil {
			return nil, fmt.Errorf("persist pricing overrides: %w", err)
		}
	}

	known := false
	now := float64(time.Now().UnixNano()) / 1e9
	if openrouterID != "" {
		if orp, ok := e.orCatalog[openrouterID]; ok {
			known = true
			flat := ratesFromOpenRouter(orp)
			bands := bandsFromOpenRouter(orp)
			pid := computePolicyID(model, flat, bands, e.usdCNY)
			pol, exists := e.policies[pid]
			if !exists {
				pol = &policyRecord{
					ID:           pid,
					Model:        model,
					OpenRouterID: openrouterID,
					Currency:     "USD",
					Unit:         DefaultTokenUnit,
					USDCNY:       e.usdCNY,
					Flat:         flat,
					Bands:        bands,
					Via:          "override",
					OverrideFrom: model,
					FirstSeen:    now,
					Source:       "openrouter",
				}
				e.policies[pid] = pol
				if e.usageDir != "" {
					_ = appendJSONL(filepath.Join(e.usageDir, "pricing-policies.jsonl"), []*policyRecord{pol})
				}
			}
			e.currentAssign[model] = pid
			e.currentAt = now
		} else {
			// Also check if another known builtin/policy already uses this OpenRouterID
			// so offline mapping immediately yields a sensible price when available.
			if existing := e.findPolicyByOpenRouterIDLocked(openrouterID); existing != nil {
				known = true
				cloned := *existing
				cloned.Model = model
				cloned.Via = "override"
				cloned.OverrideFrom = model
				cloned.InheritedFrom = ""
				cloned.ID = computePolicyID(model, cloned.Flat, cloned.Bands, cloned.USDCNY)
				cloned.FirstSeen = now
				e.policies[cloned.ID] = &cloned
				e.currentAssign[model] = cloned.ID
				e.currentAt = now
			}
		}
	} else {
		// Clearing an override: re-resolve if we have a cached catalog, else drop stale override assignment.
		if len(e.orCatalog) > 0 {
			if ref, via, inherited, overrideFrom := e.resolveOpenRouterLocked(model, e.orCatalog, e.orByNorm); ref != "" {
				orp := e.orCatalog[ref]
				flat := ratesFromOpenRouter(orp)
				bands := bandsFromOpenRouter(orp)
				pid := computePolicyID(model, flat, bands, e.usdCNY)
				if _, exists := e.policies[pid]; !exists {
					e.policies[pid] = &policyRecord{
						ID:            pid,
						Model:         model,
						OpenRouterID:  ref,
						Currency:      "USD",
						Unit:          DefaultTokenUnit,
						USDCNY:        e.usdCNY,
						Flat:          flat,
						Bands:         bands,
						Via:           via,
						InheritedFrom: inherited,
						OverrideFrom:  overrideFrom,
						FirstSeen:     now,
						Source:        "openrouter",
					}
				}
				e.currentAssign[model] = pid
			} else {
				delete(e.currentAssign, model)
			}
		} else {
			delete(e.currentAssign, model)
		}
	}

	e.rebuildEffectiveModelsLocked()

	var msg string
	if openrouterID == "" {
		msg = fmt.Sprintf("已删除 %s 的手填映射，下次取价起按自动匹配", model)
	} else if known {
		msg = fmt.Sprintf("已记录 %s → %s，正在重新取价", model, openrouterID)
	} else {
		msg = fmt.Sprintf("已记录 %s → %s；本次快照里还没看到该条目，取价后仍可能显示未定价", model, openrouterID)
	}
	e.appendLogLocked(fmt.Sprintf("面板手填映射：%s → %s", model, orFallback(openrouterID, "(清除)")))

	return map[string]any{
		"ok":    true,
		"model": model,
		"or_id": openrouterID,
		"known": known,
		"msg":   msg,
	}, nil
}

// StatusView returns the exact JSON payload expected by GET /pricing and
// dashboard.html's loadPricingStatus / renderPricingGaps functions.
func (e *Engine) StatusView() map[string]any {
	e.mu.RLock()
	defer e.mu.RUnlock()

	current := make(map[string]any, len(e.modelPolicies))
	modelNames := make([]string, 0, len(e.modelPolicies))
	for m := range e.modelPolicies {
		modelNames = append(modelNames, m)
	}
	sort.Strings(modelNames)

	for _, m := range modelNames {
		pol := e.modelPolicies[m]
		via := pol.Via
		if via == "" {
			via = "direct"
		}
		var inh any
		if pol.InheritedFrom != "" {
			inh = pol.InheritedFrom
		}
		var label any
		if pol.FirstSeen > 0 {
			label = formatLocalMinute(pol.FirstSeen)
		}
		id := pol.ID
		if id == "" {
			id = "builtin"
		}
		mp := e.models[m]
		current[m] = map[string]any{
			"id":               id,
			"label":            label,
			"via":              via,
			"inherited_from":   inh,
			"or_id":            pol.OpenRouterID,
			"prompt_per_m":     mp.PromptPerM,
			"completion_per_m": mp.CompletionPerM,
			"cached_per_m":     mp.CachedPerM,
		}
	}

	gaps, gapSummary := e.buildGapReportLocked()
	logsCopy := make([]string, len(e.logs))
	copy(logsCopy, e.logs)

	var lastRun, nextRun, currentAt any
	var lastRunLabel, nextRunLabel, currentAtLabel any
	if e.lastRun > 0 {
		lastRun = e.lastRun
		lastRunLabel = formatLocalMinute(e.lastRun)
	}
	if e.nextRun > 0 {
		nextRun = e.nextRun
		nextRunLabel = formatLocalMinute(e.nextRun)
	}
	if e.currentAt > 0 {
		currentAt = e.currentAt
		currentAtLabel = formatLocalMinute(e.currentAt)
	}
	var lastErr any
	if e.lastError != "" {
		lastErr = e.lastError
	}

	overridesFile := ""
	policiesFile := ""
	timelineFile := ""
	if e.usageDir != "" {
		overridesFile = filepath.Join(e.usageDir, "pricing-overrides.json")
		policiesFile = filepath.Join(e.usageDir, "pricing-policies.jsonl")
		timelineFile = filepath.Join(e.usageDir, "pricing-timeline.jsonl")
	}

	return map[string]any{
		"interval_minutes": e.intervalMinutes,
		"enabled":          e.masterEnabled && e.intervalMinutes > 0,
		"master_enabled":   e.masterEnabled,
		"running":          true,
		"last_run":         lastRun,
		"last_run_label":   lastRunLabel,
		"next_run":         nextRun,
		"next_run_label":   nextRunLabel,
		"last_error":       lastErr,
		"last_models":      e.lastModels,
		"last_extra":       e.lastExtra,
		"policies":         len(e.policies),
		"models":           len(current),
		"usd_cny":          e.usdCNY,
		"current_at":       currentAt,
		"current_at_label": currentAtLabel,
		"current":          current,
		"gaps":             gaps,
		"gap_summary":      gapSummary,
		"variant_inherit":  e.variantInherit,
		"overrides_file":   overridesFile,
		"policies_file":    policiesFile,
		"timeline":         timelineFile,
		"logs":             logsCopy,
	}
}

// ---- internal loading & resolution helpers ---------------------------------

func (e *Engine) recordRefreshErr(err error) error {
	e.mu.Lock()
	e.lastError = err.Error()
	e.appendLogLocked("抓取失败，继续用上一版价格：" + err.Error())
	e.mu.Unlock()
	return err
}

func (e *Engine) appendLogLocked(msg string) {
	line := fmt.Sprintf("[%s] %s", time.Now().Format("2006-01-02 15:04:05"), msg)
	e.logs = append(e.logs, line)
	if len(e.logs) > maxPricingLogs {
		e.logs = e.logs[len(e.logs)-maxPricingLogs:]
	}
}

func (e *Engine) loadSettings() {
	if e.accountsDir == "" {
		return
	}
	raw, err := os.ReadFile(filepath.Join(e.accountsDir, "settings.json"))
	if err != nil {
		return
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return
	}
	if v, ok := doc["pricing_enabled"].(bool); ok {
		e.masterEnabled = v
	}
	if v, ok := doc["pricing_variant_inherit"].(bool); ok {
		e.variantInherit = v
	}
	if v, ok := asFloat(doc["pricing_refresh_minutes"]); ok && v >= 0 {
		e.intervalMinutes = v
	}
	if v, ok := asFloat(doc["usd_cny"]); ok && v > 0 {
		e.usdCNY = v
	}
	for _, field := range []string{"pricing_mapping", "pricing_overrides"} {
		if m, ok := doc[field].(map[string]any); ok {
			for k, val := range m {
				ks := strings.TrimSpace(k)
				vs := strings.TrimSpace(fmt.Sprint(val))
				if ks != "" && vs != "" && val != nil {
					e.manualOverrides[ks] = vs
				}
			}
		}
	}
}

func (e *Engine) loadOverridesFile() {
	if e.usageDir == "" {
		return
	}
	raw, err := os.ReadFile(filepath.Join(e.usageDir, "pricing-overrides.json"))
	if err != nil {
		return
	}
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err != nil {
		return
	}
	for k, v := range m {
		ks, vs := strings.TrimSpace(k), strings.TrimSpace(v)
		if ks != "" && vs != "" {
			e.manualOverrides[ks] = vs
		}
	}
}

func (e *Engine) loadMarkupFile() {
	if e.usageDir == "" {
		return
	}
	raw, err := os.ReadFile(filepath.Join(e.usageDir, "pricing-markup.json"))
	if err != nil {
		return
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return
	}
	for k, v := range m {
		ks := strings.TrimSpace(k)
		if f, ok := asFloat(v); ok && ks != "" && f > 0 {
			e.markups[ks] = f
		}
	}
}

func (e *Engine) loadPoliciesAndTimeline() {
	if e.usageDir == "" {
		return
	}
	// Load pricing-policies.jsonl
	if f, err := os.Open(filepath.Join(e.usageDir, "pricing-policies.jsonl")); err == nil {
		defer f.Close()
		reader := bufio.NewReaderSize(f, 64*1024)
		for {
			line, err := reader.ReadBytes('\n')
			trimmed := strings.TrimSpace(string(line))
			if trimmed != "" {
				var rec policyRecord
				if json.Unmarshal([]byte(trimmed), &rec) == nil && rec.ID != "" {
					if rec.Unit <= 0 {
						rec.Unit = DefaultTokenUnit
					}
					if rec.Currency == "" {
						rec.Currency = "USD"
					}
					rec.Source = "policy"
					cp := rec
					e.policies[rec.ID] = &cp
				}
			}
			if err != nil {
				break
			}
		}
	}

	// Load pricing-timeline.jsonl
	if f, err := os.Open(filepath.Join(e.usageDir, "pricing-timeline.jsonl")); err == nil {
		defer f.Close()
		reader := bufio.NewReaderSize(f, 64*1024)
		for {
			line, err := reader.ReadBytes('\n')
			trimmed := strings.TrimSpace(string(line))
			if trimmed != "" {
				var te timelineEntry
				if json.Unmarshal([]byte(trimmed), &te) == nil && len(te.Policies) > 0 {
					e.timeline = append(e.timeline, te)
				}
			}
			if err != nil {
				break
			}
		}
	}

	if len(e.timeline) > 0 {
		sort.Slice(e.timeline, func(i, j int) bool {
			return e.timeline[i].At < e.timeline[j].At
		})
		last := e.timeline[len(e.timeline)-1]
		e.currentAt = last.At
		e.currentAssign = cloneStringMap(last.Policies)
	} else if len(e.policies) > 0 {
		// No timeline file: pick the newest policy per model.
		latestByModel := make(map[string]*policyRecord)
		for _, pol := range e.policies {
			if pol.Model == "" {
				continue
			}
			prev := latestByModel[pol.Model]
			if prev == nil || pol.FirstSeen >= prev.FirstSeen {
				latestByModel[pol.Model] = pol
			}
		}
		for m, pol := range latestByModel {
			e.currentAssign[m] = pol.ID
			if pol.FirstSeen > e.currentAt {
				e.currentAt = pol.FirstSeen
			}
		}
	}
}

func (e *Engine) rebuildEffectiveModelsLocked() {
	e.models = make(map[string]ModelPrice, len(e.builtins)+len(e.currentAssign))
	e.modelPolicies = make(map[string]*policyRecord, len(e.builtins)+len(e.currentAssign))

	// Layer 1: Built-in defaults
	for m, pol := range e.builtins {
		e.modelPolicies[m] = pol
		e.models[m] = policyToModelPrice(pol)
	}

	// Layer 2: Active policies from pricing-policies.jsonl / OpenRouter refresh
	for m, pid := range e.currentAssign {
		if pol, ok := e.policies[pid]; ok {
			e.modelPolicies[m] = pol
			e.models[m] = policyToModelPrice(pol)
		}
	}

	// Layer 3: Manual overrides that reference an already-known OpenRouter ID
	for m, orID := range e.manualOverrides {
		if cur, ok := e.modelPolicies[m]; ok && cur.OpenRouterID == orID {
			continue
		}
		if existing := e.findPolicyByOpenRouterIDLocked(orID); existing != nil {
			cloned := *existing
			cloned.Model = m
			cloned.Via = "override"
			cloned.OverrideFrom = m
			cloned.InheritedFrom = ""
			e.modelPolicies[m] = &cloned
			e.models[m] = policyToModelPrice(&cloned)
		}
	}
}

func (e *Engine) findPolicyByOpenRouterIDLocked(orID string) *policyRecord {
	var best *policyRecord
	for _, pol := range e.policies {
		if pol.OpenRouterID == orID {
			if best == nil || pol.FirstSeen > best.FirstSeen {
				best = pol
			}
		}
	}
	if best != nil {
		return best
	}
	for _, pol := range e.builtins {
		if pol.OpenRouterID == orID {
			return pol
		}
	}
	return nil
}

func (e *Engine) lookupPolicyLocked(model string) (*policyRecord, bool) {
	if pol, ok := e.modelPolicies[model]; ok {
		return pol, true
	}
	if e.variantInherit {
		for _, base := range variantBases(model) {
			if pol, ok := e.modelPolicies[base]; ok {
				cp := *pol
				cp.Model = model
				cp.Via = "variant"
				cp.InheritedFrom = base
				return &cp, true
			}
		}
	}
	return nil, false
}

func (e *Engine) lookupModelPriceLocked(model string) (ModelPrice, bool) {
	if mp, ok := e.models[model]; ok {
		return mp, true
	}
	if e.variantInherit {
		for _, base := range variantBases(model) {
			if mp, ok := e.models[base]; ok {
				return mp, true
			}
		}
	}
	return ModelPrice{}, false
}

func (e *Engine) policyRefAtLocked(at float64, model string) (string, bool) {
	if len(e.timeline) == 0 {
		return "", false
	}
	// Binary search for the latest timeline entry with entry.At <= at.
	idx := sort.Search(len(e.timeline), func(i int) bool {
		return e.timeline[i].At > at
	}) - 1
	if idx >= 0 {
		if pid := e.timeline[idx].Policies[model]; pid != "" {
			return pid, false
		}
	}
	// Backfill: earliest timeline entry that knows this model.
	for i := maxInt(0, idx+1); i < len(e.timeline); i++ {
		if pid := e.timeline[i].Policies[model]; pid != "" {
			return pid, true
		}
	}
	return "", false
}

func (e *Engine) matchSourceLocked(pol *policyRecord, model string) (via, inherited, overrideFrom string, derived bool) {
	if pol.Via == "variant" || pol.Via == "override" || pol.Via == "direct" {
		return pol.Via, pol.InheritedFrom, pol.OverrideFrom, false
	}
	mapping := e.manualOverrides[model]
	if mapping == "" {
		mapping = builtinOverrides[model]
	}
	if mapping != "" && mapping == pol.OpenRouterID {
		return "override", "", model, true
	}
	return "direct", "", "", false
}

func (e *Engine) candidateModelIDsLocked() []string {
	seen := make(map[string]bool, len(e.builtins)+len(e.manualOverrides)+len(e.currentAssign))
	out := make([]string, 0, len(e.builtins)+len(e.manualOverrides))
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	for id := range e.builtins {
		add(id)
	}
	for id := range builtinOverrides {
		add(id)
	}
	for id := range e.manualOverrides {
		add(id)
	}
	for id := range e.currentAssign {
		add(id)
	}
	sort.Strings(out)
	return out
}

func (e *Engine) resolveOnceLocked(hubID string, orModels map[string]openRouterPricing, byNorm map[string][]string) (ref string, overridden bool) {
	if r := e.manualOverrides[hubID]; r != "" {
		if _, ok := orModels[r]; ok {
			return r, true
		}
	}
	if r := builtinOverrides[hubID]; r != "" {
		if _, ok := orModels[r]; ok {
			return r, true
		}
	}
	if auto := autoMatchOpenRouter(hubID, byNorm); auto != "" {
		return auto, false
	}
	return "", false
}

func (e *Engine) resolveOpenRouterLocked(hubID string, orModels map[string]openRouterPricing, byNorm map[string][]string) (ref, via, inherited, overrideFrom string) {
	if r, ov := e.resolveOnceLocked(hubID, orModels, byNorm); r != "" {
		if ov {
			return r, "override", "", hubID
		}
		return r, "direct", "", ""
	}
	if !e.variantInherit {
		return "", "", "", ""
	}
	for _, base := range variantBases(hubID) {
		if r, _ := e.resolveOnceLocked(base, orModels, byNorm); r != "" {
			return r, "variant", base, ""
		}
	}
	return "", "", "", ""
}

func (e *Engine) buildGapReportLocked() ([]map[string]any, map[string]any) {
	items := make([]map[string]any, 0)
	orMissing, variantUnmatched, aliases := 0, 0, 0
	for _, mid := range e.candidateModelIDsLocked() {
		if _, ok := e.modelPolicies[mid]; ok {
			continue
		}
		if len(e.orCatalog) > 0 {
			if ref, _, _, _ := e.resolveOpenRouterLocked(mid, e.orCatalog, e.orByNorm); ref != "" {
				continue
			}
		}
		var reason string
		if virtualAliases[mid] {
			reason = "alias"
			aliases++
		} else if len(variantBases(mid)) > 0 {
			reason = "variant_unmatched"
			variantUnmatched++
		} else {
			reason = "or_missing"
			orMissing++
		}
		item := map[string]any{
			"model":  mid,
			"reason": reason,
		}
		if reason != "alias" {
			item["candidates"] = suggestMatches(mid, e.orCatalog, 3)
		}
		items = append(items, item)
	}
	summary := map[string]any{
		"total":             orMissing + variantUnmatched,
		"or_missing":        orMissing,
		"variant_unmatched": variantUnmatched,
		"aliases":           aliases,
		"variants_enabled":  e.variantInherit,
	}
	return items, summary
}

// ---- pure math / parsing helpers -------------------------------------------

func normalizeModelName(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func variantBases(hubID string) []string {
	name := strings.TrimSpace(hubID)
	var out []string
	for _, s := range variantSuffixes {
		if !s.enabled || !strings.HasSuffix(name, s.suffix) {
			continue
		}
		base := strings.TrimSpace(strings.TrimSuffix(name, s.suffix))
		if base != "" {
			out = append(out, base)
		}
	}
	return out
}

func indexOpenRouter(orModels map[string]openRouterPricing) map[string][]string {
	byNorm := make(map[string][]string, len(orModels))
	for mid := range orModels {
		if strings.Contains(mid, ":") {
			continue
		}
		tail := mid
		if idx := strings.LastIndex(mid, "/"); idx >= 0 {
			tail = mid[idx+1:]
		}
		key := normalizeModelName(tail)
		byNorm[key] = append(byNorm[key], mid)
	}
	for k := range byNorm {
		sort.Strings(byNorm[k])
	}
	return byNorm
}

func autoMatchOpenRouter(hubID string, byNorm map[string][]string) string {
	tail := hubID
	if idx := strings.LastIndex(hubID, "/"); idx >= 0 {
		tail = hubID[idx+1:]
	}
	cands := byNorm[normalizeModelName(tail)]
	if len(cands) == 1 {
		return cands[0]
	}
	return ""
}

func perMillion(raw string) *float64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	r := math.Round(v*1_000_000*1e6) / 1e6
	return &r
}

func ratesFromOpenRouter(orp openRouterPricing) flatRates {
	return flatRates{
		InputCacheHit:  perMillion(orp.InputCacheRead),
		InputCacheMiss: perMillion(orp.Prompt),
		Output:         perMillion(orp.Completion),
	}
}

func bandsFromOpenRouter(orp openRouterPricing) []rateBand {
	if len(orp.Overrides) == 0 {
		return nil
	}
	var out []rateBand
	for _, item := range orp.Overrides {
		if item == nil {
			continue
		}
		band := rateBand{
			Flat: flatRates{
				InputCacheHit:  perMillionAny(item["input_cache_read"]),
				InputCacheMiss: perMillionAny(item["prompt"]),
				Output:         perMillionAny(item["completion"]),
			},
		}
		if thr, ok := asFloat(item["min_prompt_tokens"]); ok {
			t := int64(thr)
			band.MinPromptTokens = &t
			out = append(out, band)
			continue
		}
		hasUTC := false
		for k := range item {
			if strings.HasPrefix(k, "utc_") {
				hasUTC = true
				break
			}
		}
		if !hasUTC {
			continue
		}
		if rawDays, ok := item["utc_days"].([]any); ok {
			var picked []string
			for _, d := range rawDays {
				if short, ok := weekdayKeys[strings.ToLower(strings.TrimSpace(fmt.Sprint(d)))]; ok {
					picked = append(picked, short)
				}
			}
			band.Days = picked
		}
		startVal := 0
		if v, ok := asFloat(item["utc_start"]); ok {
			startVal = int(v)
		}
		endVal := 2400
		if v, ok := asFloat(item["utc_end"]); ok && int(v) != 0 {
			endVal = int(v)
		}
		band.Start = &startVal
		band.End = &endVal
		out = append(out, band)
	}
	return out
}

func perMillionAny(v any) *float64 {
	if v == nil {
		return nil
	}
	return perMillion(fmt.Sprint(v))
}

func selectBand(pol *policyRecord, epochSec float64, promptTok int64) (flatRates, *int) {
	if len(pol.Bands) == 0 {
		return pol.Flat, nil
	}
	var day string
	hhmm := -1
	if epochSec > 0 {
		t := time.Unix(int64(epochSec), 0).UTC()
		// Go Weekday: Sunday=0, Monday=1..Saturday=6 -> map to mon=0..sun=6
		wd := (int(t.Weekday()) + 6) % 7
		day = weekdayOrder[wd]
		hhmm = t.Hour()*100 + t.Minute()
	}
	chosen := -1
	for i := range pol.Bands {
		if bandApplies(&pol.Bands[i], promptTok, day, hhmm) {
			chosen = i
		}
	}
	if chosen >= 0 {
		idx := chosen
		return pol.Bands[chosen].Flat, &idx
	}
	return pol.Flat, nil
}

func bandApplies(b *rateBand, promptTok int64, day string, hhmm int) bool {
	if b.MinPromptTokens != nil {
		return promptTok >= *b.MinPromptTokens
	}
	if hhmm < 0 {
		return false
	}
	if len(b.Days) > 0 {
		found := false
		for _, d := range b.Days {
			if d == day {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	start := 0
	if b.Start != nil {
		start = *b.Start
	}
	end := 2400
	if b.End != nil && *b.End != 0 {
		end = *b.End
	}
	if start <= end {
		return hhmm >= start && hhmm < end
	}
	// Overnight wrap (e.g. 1500..0100)
	return hhmm >= start || hhmm < end
}

func formatBandNote(pol *policyRecord, idx int) string {
	if idx < 0 || idx >= len(pol.Bands) {
		return ""
	}
	b := pol.Bands[idx]
	if b.MinPromptTokens != nil {
		return fmt.Sprintf("输入 ≥ %d tokens", *b.MinPromptTokens)
	}
	start := 0
	if b.Start != nil {
		start = *b.Start
	}
	end := 2400
	if b.End != nil && *b.End != 0 {
		end = *b.End
	}
	win := fmt.Sprintf("%02d:%02d–%02d:%02d UTC", start/100, start%100, end/100, end%100)
	if len(b.Days) > 0 {
		cnDays := make([]string, 0, len(b.Days))
		for _, d := range b.Days {
			if cn, ok := weekdayCN[d]; ok {
				cnDays = append(cnDays, cn)
			} else {
				cnDays = append(cnDays, d)
			}
		}
		return fmt.Sprintf("每周 %s %s", strings.Join(cnDays, "/"), win)
	}
	return "每天 " + win
}

func pickRate(primary, fallback *float64) float64 {
	if primary != nil {
		return *primary
	}
	if fallback != nil {
		return *fallback
	}
	return 0
}

func policyToModelPrice(pol *policyRecord) ModelPrice {
	miss := pickRate(pol.Flat.InputCacheMiss, nil)
	hit := pickRate(pol.Flat.InputCacheHit, pol.Flat.InputCacheMiss)
	out := pickRate(pol.Flat.Output, nil)
	src := pol.Source
	if src == "" {
		src = "openrouter"
	}
	return ModelPrice{
		PromptPerM:     miss,
		CompletionPerM: out,
		CachedPerM:     hit,
		Source:         src,
		OpenRouterID:   pol.OpenRouterID,
	}
}

func computePolicyID(model string, flat flatRates, bands []rateBand, usdCNY float64) string {
	payload := map[string]any{
		"model":   model,
		"flat":    flat,
		"bands":   bands,
		"usd_cny": math.Round(usdCNY*1e6) / 1e6,
	}
	if len(bands) == 0 {
		payload["bands"] = nil
	}
	raw, _ := json.Marshal(payload)
	sum := sha1.Sum(raw)
	return hex.EncodeToString(sum[:])[:12]
}

func suggestMatches(hubID string, orModels map[string]openRouterPricing, limit int) []string {
	if len(orModels) == 0 || limit <= 0 {
		return []string{}
	}
	target := normalizeModelName(hubID)
	if target == "" {
		return []string{}
	}
	type scored struct {
		id    string
		score float64
	}
	var cands []scored
	for mid := range orModels {
		if strings.Contains(mid, ":") {
			continue
		}
		tail := mid
		if idx := strings.LastIndex(mid, "/"); idx >= 0 {
			tail = mid[idx+1:]
		}
		norm := normalizeModelName(tail)
		if norm == "" {
			continue
		}
		score := bigramSimilarity(target, norm)
		if score >= 0.45 {
			cands = append(cands, scored{id: mid, score: score})
		}
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].score != cands[j].score {
			return cands[i].score > cands[j].score
		}
		return cands[i].id < cands[j].id
	})
	if len(cands) > limit {
		cands = cands[:limit]
	}
	out := make([]string, len(cands))
	for i, c := range cands {
		out[i] = c.id
	}
	return out
}

func bigramSimilarity(a, b string) float64 {
	if a == b {
		return 1.0
	}
	if len(a) < 2 || len(b) < 2 {
		return 0
	}
	counts := make(map[string]int, len(a)-1)
	for i := 0; i < len(a)-1; i++ {
		counts[a[i:i+2]]++
	}
	inter := 0
	for i := 0; i < len(b)-1; i++ {
		bg := b[i : i+2]
		if counts[bg] > 0 {
			inter++
			counts[bg]--
		}
	}
	return 2.0 * float64(inter) / float64((len(a)-1)+(len(b)-1))
}

func asFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, !math.IsNaN(n) && !math.IsInf(n, 0)
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	case string:
		s := strings.TrimSpace(n)
		if s == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	default:
		return 0, false
	}
}

func nilOrFloat(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func fptr(v float64) *float64 { return &v }
func i64ptr(v int64) *int64   { return &v }
func iptr(v int) *int         { return &v }

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func orFallback(s, fb string) string {
	if s != "" {
		return s
	}
	return fb
}

func formatLocalMinute(epoch float64) string {
	return time.Unix(int64(epoch), 0).Local().Format("2006-01-02 15:04")
}

func cloneStringMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func appendJSONL[T any](path string, items []T) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	for _, item := range items {
		raw, err := json.Marshal(item)
		if err != nil {
			return err
		}
		if _, err := f.Write(append(raw, '\n')); err != nil {
			return err
		}
	}
	return nil
}

func writeJSONAtomic(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ---- built-in defaults (matching wb_pricing.py snapshot) -------------------

func (e *Engine) loadBuiltins() {
	addFlat := func(model, orID string, hit, miss, out float64, via, inherited string, bands ...rateBand) {
		var hitPtr *float64
		if hit >= 0 {
			hitPtr = fptr(hit)
		}
		e.builtins[model] = &policyRecord{
			Model:         model,
			OpenRouterID:  orID,
			Currency:      "USD",
			Unit:          DefaultTokenUnit,
			USDCNY:        0, // use engine's live usdCNY
			Flat:          flatRates{InputCacheHit: hitPtr, InputCacheMiss: fptr(miss), Output: fptr(out)},
			Bands:         bands,
			Via:           via,
			InheritedFrom: inherited,
			Source:        "builtin",
		}
	}

	// Common WorkBuddy models from wb_pricing.py inline snapshot
	addFlat("deepseek-v4.1-flash", "deepseek/deepseek-v4.1-flash", 0.006, 0.045, 0.5, "direct", "")
	addFlat("deepseek-v4.1-flash-sg", "deepseek/deepseek-v4.1-flash", 0.006, 0.045, 0.5, "variant", "deepseek-v4.1-flash")
	addFlat("deepseek-v4-flash", "deepseek/deepseek-v4-flash", 0.0182, 0.091, 0.182, "direct", "")
	addFlat("deepseek-v4-pro", "deepseek/deepseek-v4-pro", 0.135, 1.6, 3.2, "direct", "")
	addFlat("deepseek-v3-2-volc", "deepseek/deepseek-v3.2", 0.13, 0.26, 0.38, "override", "")
	addFlat("deepseek-v3-1", "deepseek/deepseek-chat-v3.1", 0.13, 0.25, 0.95, "override", "")
	addFlat("deepseek-v3-1-volc", "deepseek/deepseek-chat-v3.1", 0.13, 0.25, 0.95, "override", "")
	addFlat("deepseek-v3-1-lkeap", "deepseek/deepseek-chat-v3.1", 0.13, 0.25, 0.95, "variant", "deepseek-v3-1")
	addFlat("deepseek-v3-0324", "deepseek/deepseek-chat-v3-0324", 0.11, 0.29, 1.14, "override", "")
	addFlat("deepseek-v3-0324-lkeap", "deepseek/deepseek-chat-v3-0324", 0.11, 0.29, 1.14, "variant", "deepseek-v3-0324")
	addFlat("deepseek-r1-0528", "deepseek/deepseek-r1-0528", 0.35, 0.5, 2.15, "direct", "")
	addFlat("deepseek-r1-0528-lkeap", "deepseek/deepseek-r1-0528", 0.35, 0.5, 2.15, "variant", "deepseek-r1-0528")

	addFlat("gpt-6-astra", "openai/gpt-6-astra", 1.0, 10.0, 50.0, "direct", "",
		rateBand{Flat: flatRates{fptr(2.0), fptr(20.0), fptr(75.0)}, MinPromptTokens: i64ptr(272000)})
	addFlat("gpt-6-sol", "openai/gpt-6-sol", 0.2, 2.0, 10.0, "direct", "",
		rateBand{Flat: flatRates{fptr(0.4), fptr(4.0), fptr(15.0)}, MinPromptTokens: i64ptr(272000)})
	addFlat("gpt-6-luna", "openai/gpt-6-luna", 0.01, 0.1, 0.5, "direct", "",
		rateBand{Flat: flatRates{fptr(0.02), fptr(0.2), fptr(0.75)}, MinPromptTokens: i64ptr(272000)})
	addFlat("gpt-6.1-sol", "openai/gpt-6.1-sol", 0.1, 2.0, 10.0, "direct", "")
	addFlat("gpt-5.6-sol", "openai/gpt-5.6-sol", 0.4, 4.0, 20.0, "direct", "",
		rateBand{Flat: flatRates{fptr(0.8), fptr(8.0), fptr(30.0)}, MinPromptTokens: i64ptr(272000)})
	addFlat("gpt-5.6-terra", "openai/gpt-5.6-terra", 0.2, 2.0, 12.0, "direct", "",
		rateBand{Flat: flatRates{fptr(0.4), fptr(4.0), fptr(18.0)}, MinPromptTokens: i64ptr(272000)})
	addFlat("gpt-5.6-luna", "openai/gpt-5.6-luna", 0.02, 0.2, 1.2, "direct", "",
		rateBand{Flat: flatRates{fptr(0.04), fptr(0.4), fptr(1.8)}, MinPromptTokens: i64ptr(272000)})

	hy4Bands := []rateBand{
		{Flat: flatRates{fptr(0.042), fptr(0.834), fptr(2.501)}, Start: iptr(0), End: iptr(1600)},
		{Flat: flatRates{fptr(0.0378), fptr(0.7506), fptr(2.2509)}, Start: iptr(1600), End: iptr(2400)},
	}
	addFlat("hy4-preview", "tencent/hy4-preview", 0.042, 0.834, 2.501, "direct", "", hy4Bands...)
	addFlat("hy4-preview-f", "tencent/hy4-preview", 0.042, 0.834, 2.501, "override", "", hy4Bands...)
	addFlat("hy4-preview-dev", "tencent/hy4-preview", 0.042, 0.834, 2.501, "override", "", hy4Bands...)
	addFlat("hy4-preview-x", "tencent/hy4-preview", 0.042, 0.834, 2.501, "override", "", hy4Bands...)

	hy3Bands := []rateBand{
		{Flat: flatRates{fptr(0.033), fptr(0.132), fptr(0.528)}, Start: iptr(0), End: iptr(1600)},
		{Flat: flatRates{fptr(0.020625), fptr(0.0825), fptr(0.33)}, Start: iptr(1600), End: iptr(2400)},
	}
	addFlat("hy3", "tencent/hy3", 0.033, 0.132, 0.528, "direct", "", hy3Bands...)
	addFlat("hy3-x", "tencent/hy3", 0.033, 0.132, 0.528, "override", "", hy3Bands...)

	addFlat("glm-5.3", "z-ai/glm-5.3", 0.076, 0.08, 3.6, "direct", "")
	addFlat("glm-5.3-flash", "z-ai/glm-5.3-flash", 0.0285, 0.0285, 0.0923, "direct", "")
	addFlat("glm-5.2", "z-ai/glm-5.2", 0.005, 0.006, 6.8, "direct", "")
	addFlat("glm-5.1", "z-ai/glm-5.1", 0.26, 1.4, 4.4, "direct", "")
	addFlat("glm-5.0-turbo", "z-ai/glm-5-turbo", 0.24, 1.2, 4.0, "override", "")
	addFlat("glm-5v-turbo", "z-ai/glm-5v-turbo", 0.24, 1.2, 4.0, "direct", "")
	addFlat("glm-4.6", "z-ai/glm-4.6", 0.1, 0.5, 2.0, "direct", "")
	addFlat("glm-4.6v", "z-ai/glm-4.6v", 0.055, 0.3, 0.9, "direct", "")

	addFlat("minimax-m3.1-flash", "minimax/minimax-m3.1-flash", 0.015, 0.15, 0.6, "direct", "",
		rateBand{Flat: flatRates{fptr(0.0075), fptr(0.075), fptr(0.3)}, Start: iptr(1500), End: iptr(100)},
		rateBand{Flat: flatRates{fptr(0.015), fptr(0.15), fptr(0.6)}, Start: iptr(100), End: iptr(1500)})
	addFlat("minimax-m3", "minimax/minimax-m3", 0.06, 0.3, 1.2, "direct", "")
	addFlat("minimax-m2.7", "minimax/minimax-m2.7", 0.06, 0.3, 1.2, "direct", "")
	addFlat("minimax-m2.5", "minimax/minimax-m2.5", 0.03, 0.27, 0.95, "direct", "")

	addFlat("kimi-k3.1-pro", "moonshotai/kimi-k3.1-pro", 0.2, 2.0, 10.0, "direct", "")
	addFlat("kimi-k3", "moonshotai/kimi-k3", 0.182, 0.192, 15.0, "direct", "")
	addFlat("kimi-k3-1", "moonshotai/kimi-k3", 0.182, 0.192, 15.0, "override", "")
	addFlat("kimi-k2.7", "moonshotai/kimi-k2.7-code", 0.15, 0.6, 3.5, "override", "")
	addFlat("kimi-k2.6", "moonshotai/kimi-k2.6", 0.15, 0.65, 3.41, "direct", "")
	addFlat("kimi-k2.5", "moonshotai/kimi-k2.5", 0.15, 0.5, 2.5, "direct", "")
	addFlat("kimi-k2-thinking", "moonshotai/kimi-k2-thinking", 0.15, 0.6, 2.5, "direct", "")

	addFlat("grok-4.7", "x-ai/grok-4.7", 0.5, 2.0, 6.0, "direct", "",
		rateBand{Flat: flatRates{fptr(1.0), fptr(4.0), fptr(12.0)}, MinPromptTokens: i64ptr(200000)})
	addFlat("gemini-3.8-flash", "google/gemini-3.8-flash", 0.0825, 0.825, 4.125, "direct", "")

	addFlat("hunyuan-2.0-instruct", "tencent/hunyuan-a13b-instruct", -1, 0.14, 0.57, "override", "")
	addFlat("hunyuan-chat", "tencent/hunyuan-a13b-instruct", -1, 0.14, 0.57, "override", "")
}
