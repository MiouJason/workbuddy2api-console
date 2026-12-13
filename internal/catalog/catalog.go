package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultContextTokens = 1000000
	defaultCatalogRealm  = "intl"
)

var (
	virtualAliasModels = map[string]bool{
		"default-model":  true,
		"fast-model":     true,
		"balanced-model": true,
		"primary-model":  true,
		"deep-model":     true,
		"auto":           true,
	}

	nonChatExact = map[string]bool{
		"lite":           true,
		"wb-lite":        true,
		"quick-answer":   true,
		"hy-image-3.5":   true,
		"kling-video-v3": true,
	}

	nonChatPrefixes = []string{"codewise-", "completion-", "default-"}
	mediaTags       = map[string]bool{
		"image": true, "video": true, "audio": true, "speech": true,
		"tts": true, "asr": true, "music": true, "embedding": true, "rerank": true,
	}
	nonChatSuffixes = []string{"-image-alpha", "-image-alpha-edit", "-taco-completion"}
	// v2.3.6: keep "-sg" variants visible alongside base models so users can see
	// and explicitly pick both free deepseek-v4.1-flash and paid -sg; only hide "-x".
	variantSuffixes = []string{"-x"}

	freeUserTypes = map[string]bool{
		"free":               true,
		"personal_free_user": true,
		"personal-free-user": true,
	}
)

type realmCache struct {
	ids            []string
	meta           map[string]map[string]any
	tiers          map[string]string
	tierIngestedAt int64
	updatedAt      time.Time
	source         string // "remote"
}

// Manager holds per-realm live /v3/config model catalogs merged with the static fallback catalog.
type Manager struct {
	accountsDir string
	nowFn       func() time.Time

	mu     sync.RWMutex
	realms map[string]*realmCache
}

// NewManager creates a catalog Manager backed by accountsDir.
// RemoteFetchEnabled reports whether automatic upstream /v3/config catalog
// fetches are enabled (v2.3.10 PR #61: WB_PROXY_CATALOG_REMOTE=0/false/no/off disables).
func RemoteFetchEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("WB_PROXY_CATALOG_REMOTE")))
	return v != "0" && v != "false" && v != "no" && v != "off"
}

func NewManager(accountsDir string) *Manager {
	m := &Manager{
		accountsDir: accountsDir,
		nowFn:       time.Now,
		realms:      make(map[string]*realmCache),
	}
	m.loadArchivedRealms()
	return m
}

func (m *Manager) archivePath(realm string) string {
	if m.accountsDir == "" {
		return ""
	}
	return filepath.Join(m.accountsDir, "catalog", fmt.Sprintf("product-config-%s.json", realm))
}

func (m *Manager) loadArchivedRealms() {
	for _, r := range []string{"cn", "intl"} {
		archPath := m.archivePath(r)
		if archPath == "" {
			continue
		}
		raw, err := os.ReadFile(archPath)
		if err != nil || len(raw) == 0 {
			continue
		}
		var payload map[string]any
		if json.Unmarshal(raw, &payload) != nil || payload == nil {
			continue
		}
		ids, meta, ok := parseRemoteCatalog(payload)
		if !ok || len(ids) == 0 {
			continue
		}
		tiers, hasTiers := parseModelTiers(payload)
		var modTime time.Time
		if st, serr := os.Stat(archPath); serr == nil {
			modTime = st.ModTime()
		} else {
			modTime = m.nowFn()
		}
		rc := &realmCache{
			ids:       ids,
			meta:      meta,
			updatedAt: modTime,
			source:    "archive",
		}
		if hasTiers {
			rc.tiers = tiers
			rc.tierIngestedAt = modTime.Unix()
		}
		m.realms[r] = rc
	}
}

func normalizeRealm(realm string) string {
	switch strings.ToLower(strings.TrimSpace(realm)) {
	case "cn":
		return "cn"
	case "intl":
		return "intl"
	case "all":
		return "all"
	default:
		return defaultCatalogRealm
	}
}

// IsChatModel reports whether mid is an advertizable chat model (excluding virtual aliases,
// internal helper models, IDE completion models, and pure media generation models).
func IsChatModel(mid string) bool {
	if mid == "" {
		return false
	}
	if virtualAliasModels[mid] || nonChatExact[mid] {
		return false
	}
	for _, p := range nonChatPrefixes {
		if strings.HasPrefix(mid, p) {
			return false
		}
	}
	for _, s := range nonChatSuffixes {
		if strings.HasSuffix(mid, s) {
			return false
		}
	}
	return true
}

func deepCopyValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = deepCopyValue(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = deepCopyValue(val)
		}
		return out
	case []string:
		out := make([]string, len(x))
		copy(out, x)
		return out
	case []int:
		out := make([]int, len(x))
		copy(out, x)
		return out
	default:
		return v
	}
}

func deepCopyMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = deepCopyValue(v)
	}
	return out
}

func strVal(v any) string {
	s, _ := v.(string)
	return s
}

func boolVal(v any) bool {
	b, _ := v.(bool)
	return b
}

func intVal(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return int(n)
		}
		if f, err := x.Float64(); err == nil {
			return int(f)
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(x)); err == nil {
			return n
		}
	}
	return 0
}

func isFreeCredits(credits string) bool {
	c := strings.ToLower(strings.TrimSpace(credits))
	return c == "x0.00" || c == "x0" || c == "0" || c == "0.00"
}

func mergeReasoning(base, live map[string]any) map[string]any {
	out := deepCopyMap(base)
	for k, v := range live {
		out[k] = deepCopyValue(v)
	}
	if efforts, ok := out["supportedEfforts"]; ok && hasNonEmptySlice(efforts) {
		if eff := strings.TrimSpace(strVal(out["effort"])); eff != "" {
			if strings.TrimSpace(strVal(out["defaultEffort"])) == "" {
				out["defaultEffort"] = eff
			}
			delete(out, "effort")
		}
	}
	return out
}

func hasNonEmptySlice(v any) bool {
	switch s := v.(type) {
	case []any:
		return len(s) > 0
	case []string:
		return len(s) > 0
	}
	return false
}

func stringSliceVal(v any) []string {
	switch s := v.(type) {
	case []string:
		out := make([]string, len(s))
		copy(out, s)
		return out
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if str, ok := item.(string); ok {
				out = append(out, str)
			}
		}
		return out
	}
	return nil
}

func intSliceVal(v any) []int {
	switch s := v.(type) {
	case []int:
		out := make([]int, len(s))
		copy(out, s)
		return out
	case []any:
		out := make([]int, 0, len(s))
		for _, item := range s {
			if n := intVal(item); n > 0 {
				out = append(out, n)
			}
		}
		return out
	}
	return nil
}

// parseRemoteCatalog extracts (modelIDs, metaByID) from a /v3/config JSON document,
// matching wb_proxy.parse_remote_catalog.
func parseRemoteCatalog(payload map[string]any) ([]string, map[string]map[string]any, bool) {
	if payload == nil {
		return nil, nil, false
	}

	roots := []map[string]any{payload}
	if data, ok := payload["data"].(map[string]any); ok {
		roots = append(roots, data)
	}

	var cliLists, otherLists [][]string
	extractAgent := func(name string, entry any) {
		m, ok := entry.(map[string]any)
		if !ok {
			return
		}
		modelsRaw, ok := m["models"].([]any)
		if !ok || len(modelsRaw) == 0 {
			return
		}
		if _, ok := modelsRaw[0].(string); !ok {
			return
		}
		ids := make([]string, 0, len(modelsRaw))
		for _, item := range modelsRaw {
			if s, ok := item.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					ids = append(ids, trimmed)
				}
			}
		}
		if len(ids) == 0 {
			return
		}
		if strings.EqualFold(strings.TrimSpace(name), "cli") {
			cliLists = append(cliLists, ids)
		} else {
			otherLists = append(otherLists, ids)
		}
	}

	for _, root := range roots {
		switch agents := root["agents"].(type) {
		case map[string]any:
			for name, entry := range agents {
				extractAgent(name, entry)
			}
		case []any:
			for _, entry := range agents {
				name := ""
				if m, ok := entry.(map[string]any); ok {
					name = strVal(m["name"])
				}
				extractAgent(name, entry)
			}
		}
	}

	pool := cliLists
	if len(pool) == 0 {
		pool = otherLists
	}
	var best []string
	for _, list := range pool {
		if len(list) > len(best) {
			best = list
		}
	}

	seen := make(map[string]bool, len(best))
	ids := make([]string, 0, len(best))
	for _, mid := range best {
		if !seen[mid] {
			seen[mid] = true
			ids = append(ids, mid)
		}
	}
	if len(ids) == 0 {
		return nil, nil, false
	}

	meta := make(map[string]map[string]any)
	var walk func(node any)
	walk = func(node any) {
		switch x := node.(type) {
		case map[string]any:
			if modelsRaw, ok := x["models"].([]any); ok && len(modelsRaw) > 0 {
				if first, ok := modelsRaw[0].(map[string]any); ok && strings.TrimSpace(strVal(first["id"])) != "" {
					for _, rawItem := range modelsRaw {
						item, ok := rawItem.(map[string]any)
						if !ok {
							continue
						}
						mid := strings.TrimSpace(strVal(item["id"]))
						if mid != "" {
							if _, exists := meta[mid]; !exists {
								meta[mid] = deepCopyMap(item)
							}
						}
					}
				}
			}
			for _, val := range x {
				walk(val)
			}
		case []any:
			for _, val := range x {
				walk(val)
			}
		}
	}
	walk(payload)

	return ids, meta, true
}

func parseModelTiers(payload map[string]any) (map[string]string, bool) {
	if payload == nil {
		return nil, false
	}
	root := payload
	if data, ok := payload["data"].(map[string]any); ok {
		root = data
	}
	entries, ok := root["modelTiers"].([]any)
	if !ok {
		return nil, false
	}

	isPriorityOnly := func(entry map[string]any) bool {
		if strings.EqualFold(strings.TrimSpace(strVal(entry["accessMode"])), "exclusive") {
			return false
		}
		var labels []string
		switch b := entry["badge"].(type) {
		case map[string]any:
			labels = []string{strVal(b["label"]), strVal(b["labelEn"])}
		case string:
			labels = []string{b}
		}
		for _, raw := range labels {
			text := strings.TrimSpace(raw)
			if text == "" {
				continue
			}
			if strings.Contains(text, "订阅优先") {
				return true
			}
			lower := strings.ToLower(text)
			if lower == "priority" || lower == "subscription priority" {
				return true
			}
		}
		return false
	}

	out := make(map[string]string)
	for _, raw := range entries {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if enabled, exists := entry["enabled"]; exists {
			if b, ok := enabled.(bool); ok && !b {
				continue
			}
		}
		if isPriorityOnly(entry) {
			continue
		}
		rawTier := strings.TrimSpace(strVal(entry["requiredUserType"]))
		if rawTier == "" {
			rawTier = strings.TrimSpace(strVal(entry["tier"]))
		}
		if rawTier == "" {
			continue
		}
		tier := "standard"
		if freeUserTypes[strings.ToLower(rawTier)] {
			tier = "free"
		}
		for _, mid := range stringSliceVal(entry["modelIds"]) {
			mid = strings.TrimSpace(mid)
			if mid != "" {
				out[mid] = tier
			}
		}
	}
	return out, true
}

func snapshotCredits() map[string]string {
	out := make(map[string]string, len(staticIntlRaw)+len(staticCNRaw))
	for _, list := range [][]map[string]any{staticIntlRaw, staticCNRaw} {
		for _, item := range list {
			mid := strings.TrimSpace(strVal(item["id"]))
			if mid == "" {
				continue
			}
			if _, exists := out[mid]; !exists {
				out[mid] = strings.ToLower(strings.TrimSpace(strVal(item["credits"])))
			}
		}
	}
	return out
}

func curateRemoteCatalog(ids []string, meta map[string]map[string]any) []string {
	credits := snapshotCredits()
	for mid, item := range meta {
		if item != nil {
			credits[mid] = strings.ToLower(strings.TrimSpace(strVal(item["credits"])))
		}
	}
	listed := make(map[string]bool, len(ids))
	for _, mid := range ids {
		listed[mid] = true
	}

	variantBase := func(mid string) string {
		for _, suffix := range variantSuffixes {
			if strings.HasSuffix(mid, suffix) && mid != suffix {
				return strings.TrimSuffix(mid, suffix)
			}
		}
		return ""
	}

	out := make([]string, 0, len(ids))
	for _, mid := range ids {
		if !IsChatModel(mid) || hasMediaTag(meta[mid]) {
			continue
		}
		if base := variantBase(mid); base != "" && listed[base] {
			continue
		}
		if strings.HasSuffix(mid, "-f") {
			base := strings.TrimSuffix(mid, "-f")
			if listed[base] && isFreeCredits(credits[base]) && !isFreeCredits(credits[mid]) {
				continue
			}
		} else if listed[mid+"-f"] && isFreeCredits(credits[mid+"-f"]) && !isFreeCredits(credits[mid]) {
			continue
		}
		out = append(out, mid)
	}
	return out
}

type mergedEntry struct {
	id   string
	meta map[string]any
}

func mergeCatalog(primary []mergedEntry, realm string, extras bool) []mergedEntry {
	var sourceStatic []map[string]any
	switch realm {
	case "cn":
		sourceStatic = staticCNRaw
	case "all":
		sourceStatic = make([]map[string]any, 0, len(staticIntlRaw)+len(staticCNRaw))
		sourceStatic = append(sourceStatic, staticIntlRaw...)
		sourceStatic = append(sourceStatic, staticCNRaw...)
	default:
		sourceStatic = staticIntlRaw
	}

	primaryIDs := make(map[string]bool, len(primary))
	for _, p := range primary {
		primaryIDs[p.id] = true
	}

	merged := make(map[string]map[string]any, len(sourceStatic)+len(primary))
	for _, item := range sourceStatic {
		mid := strings.TrimSpace(strVal(item["id"]))
		if mid == "hy4-preview-f" && primaryIDs["hy4-preview"] && !primaryIDs["hy4-preview-f"] {
			continue
		}
		if mid != "" && IsChatModel(mid) {
			if _, exists := merged[mid]; !exists {
				merged[mid] = deepCopyMap(item)
			}
		}
	}

	for _, p := range primary {
		if !IsChatModel(p.id) {
			continue
		}
		if len(p.meta) > 0 {
			base := merged[p.id]
			if base == nil {
				base = map[string]any{}
			}
			var baseReasoning map[string]any
			if br, ok := base["reasoning"].(map[string]any); ok {
				baseReasoning = br
			}
			for k, v := range p.meta {
				base[k] = deepCopyValue(v)
			}
			if liveReasoning, ok := p.meta["reasoning"].(map[string]any); ok {
				base["reasoning"] = mergeReasoning(baseReasoning, liveReasoning)
			}
			merged[p.id] = base
		} else if _, exists := merged[p.id]; !exists {
			merged[p.id] = map[string]any{}
		}
	}

	var order []string
	switch realm {
	case "cn":
		order = append(order, CNUIOrder...)
	case "all":
		order = append(order, IntlUIOrder...)
		inIntl := make(map[string]bool, len(IntlUIOrder))
		for _, m := range IntlUIOrder {
			inIntl[m] = true
		}
		for _, m := range CNUIOrder {
			if !inIntl[m] {
				order = append(order, m)
			}
		}
	default:
		order = append(order, IntlUIOrder...)
	}

	if len(primaryIDs) > 0 {
		for i, m := range order {
			if m == "hy4-preview-f" && primaryIDs["hy4-preview"] && !primaryIDs["hy4-preview-f"] {
				order[i] = "hy4-preview"
			}
		}
	}

	out := make([]mergedEntry, 0, len(order)+len(primary))
	seen := make(map[string]bool, len(order)+len(primary))
	for _, mid := range order {
		if meta, ok := merged[mid]; ok && !seen[mid] {
			seen[mid] = true
			out = append(out, mergedEntry{id: mid, meta: meta})
		}
	}

	if extras {
		for _, p := range primary {
			if meta, ok := merged[p.id]; ok && !seen[p.id] {
				if strings.TrimSpace(strVal(meta["credits"])) == "" {
					continue
				}
				seen[p.id] = true
				out = append(out, mergedEntry{id: p.id, meta: meta})
			}
		}
	}
	return out
}

func lookupLimits(mid string, remoteCtx, remoteOut int) (ctxVal int, outVal int) {
	fb, hasFB := contextFallback[strings.ToLower(strings.TrimSpace(mid))]
	if remoteCtx > 0 {
		ctxVal = remoteCtx
	} else if hasFB && fb[0] > 0 {
		ctxVal = fb[0]
	} else {
		ctxVal = defaultContextTokens
	}

	if remoteOut > 0 {
		outVal = remoteOut
	} else if hasFB && fb[1] > 0 {
		outVal = fb[1]
	}
	return ctxVal, outVal
}

func buildModelEntry(mid string, meta map[string]any, source string, created int64, tiers map[string]string, tierAt int64) map[string]any {
	if meta == nil {
		meta = map[string]any{}
	}
	item := map[string]any{
		"id":       mid,
		"object":   "model",
		"created":  created,
		"owned_by": "workbuddy",
		"source":   source,
	}

	if name := strings.TrimSpace(strVal(meta["name"])); name != "" {
		item["name"] = name
	}
	desc := strings.TrimSpace(strVal(meta["descriptionEn"]))
	if desc == "" {
		desc = strings.TrimSpace(strVal(meta["descriptionZh"]))
	}
	if desc != "" {
		item["description"] = desc
	}

	vision := boolVal(meta["supportsImages"]) && !boolVal(meta["disabledMultimodal"])
	if mid == "glm-5.3-flash" {
		// Issue #315: upstream declares multimodal, actual backend is text-only.
		vision = false
		item["vision_note"] = "上游宣告多模态但实际通道不支持读图，已修正为纯文本"
	}
	tools := boolVal(meta["supportsToolCall"])
	thinks := boolVal(meta["supportsReasoning"])

	inputs := []string{"text"}
	if vision {
		inputs = append(inputs, "image")
	}

	item["capabilities"] = map[string]any{
		"vision":     vision,
		"tool_calls": tools,
		"reasoning":  thinks,
	}
	item["supports_vision"] = vision
	item["supports_images"] = vision
	item["supports_tool_calls"] = tools
	item["supports_reasoning"] = thinks
	item["vision"] = vision
	item["multimodal"] = vision
	item["abilities"] = map[string]any{
		"vision":        vision,
		"functionCall":  tools,
		"function_call": tools,
		"reasoning":     thinks,
	}
	item["input_modalities"] = inputs
	item["output_modalities"] = []string{"text"}
	item["modalities"] = map[string]any{
		"input":  inputs,
		"output": []string{"text"},
	}
	item["architecture"] = map[string]any{
		"input_modalities":  inputs,
		"output_modalities": []string{"text"},
		"modality":          strings.Join(inputs, "+") + "->text",
	}

	ctxVal, outVal := lookupLimits(mid, intVal(meta["maxInputTokens"]), intVal(meta["maxOutputTokens"]))
	item["context_length"] = ctxVal
	item["max_input_tokens"] = ctxVal
	if outVal > 0 {
		item["max_output_tokens"] = outVal
		item["max_completion_tokens"] = outVal
	}

	if cw, ok := meta["contextWindow"].(map[string]any); ok {
		if lengths := intSliceVal(cw["supportedLengths"]); len(lengths) > 0 {
			item["context_windows"] = lengths
		}
	}

	if reasoning, ok := meta["reasoning"].(map[string]any); ok {
		if efforts := stringSliceVal(reasoning["supportedEfforts"]); len(efforts) > 0 {
			item["reasoning_efforts"] = efforts
		}
		if eff := strings.TrimSpace(strVal(reasoning["effort"])); eff != "" {
			item["reasoning_fixed_effort"] = eff
		}
		if defEff := strings.TrimSpace(strVal(reasoning["defaultEffort"])); defEff != "" {
			item["reasoning_default_effort"] = defEff
		}
		if canDisable, exists := reasoning["canDisableThinking"]; exists && canDisable != nil {
			item["reasoning_can_disable"] = boolVal(canDisable)
		}
	}
	if onlyR, exists := meta["onlyReasoning"]; exists && onlyR != nil {
		item["always_reasoning"] = boolVal(onlyR)
	}

	if credits := strings.TrimSpace(strVal(meta["credits"])); credits != "" {
		item["credits"] = credits
	}
	if vendor := strings.TrimSpace(strVal(meta["vendor"])); vendor != "" {
		item["vendor"] = vendor
	}
	if temp, exists := meta["temperature"]; exists && temp != nil {
		item["temperature"] = temp
	}
	if topP, exists := meta["top_p"]; exists && topP != nil {
		item["top_p"] = topP
	}
	if boolVal(meta["isDefault"]) {
		item["is_default"] = true
	}

	rawTags := stringSliceVal(meta["tags"])
	if len(rawTags) > 0 {
		filtered := make([]string, 0, len(rawTags))
		for _, t := range rawTags {
			if !strings.HasPrefix(t, "badge:") {
				filtered = append(filtered, t)
			}
		}
		if len(filtered) > 0 {
			item["tags"] = filtered
		}
	}

	if tiers != nil && tiers[mid] == "standard" {
		item["entitlement"] = map[string]any{
			"source":   "catalog",
			"required": "standard",
			"at":       tierAt,
		}
	}

	return item
}

func (m *Manager) modelsForRealmWithMeta(realm string) (models []map[string]any, source string, updatedAt int64) {
	r := normalizeRealm(realm)
	now := m.nowFn().Unix()

	m.mu.RLock()
	var primary []mergedEntry
	var extras bool
	var tiers map[string]string
	var tierAt int64

	if r == "all" {
		intl := m.realms["intl"]
		cn := m.realms["cn"]
		seen := make(map[string]bool)
		tiers = make(map[string]string)
		for _, rc := range []*realmCache{intl, cn} {
			if rc == nil {
				continue
			}
			source = rc.source
			extras = true
			if ts := rc.updatedAt.Unix(); ts > updatedAt {
				updatedAt = ts
			}
			for _, mid := range curateRemoteCatalog(rc.ids, rc.meta) {
				if !seen[mid] {
					seen[mid] = true
					primary = append(primary, mergedEntry{id: mid, meta: rc.meta[mid]})
				}
			}
			for k, v := range rc.tiers {
				if _, exists := tiers[k]; !exists {
					tiers[k] = v
				}
			}
			if rc.tierIngestedAt > tierAt {
				tierAt = rc.tierIngestedAt
			}
		}
	} else if rc := m.realms[r]; rc != nil {
		source = rc.source
		extras = true
		updatedAt = rc.updatedAt.Unix()
		for _, mid := range curateRemoteCatalog(rc.ids, rc.meta) {
			primary = append(primary, mergedEntry{id: mid, meta: rc.meta[mid]})
		}
		if len(rc.tiers) > 0 {
			tiers = make(map[string]string, len(rc.tiers))
			for k, v := range rc.tiers {
				tiers[k] = v
			}
			tierAt = rc.tierIngestedAt
		}
	}
	m.mu.RUnlock()

	if source == "" {
		source = "static"
	}

	entries := mergeCatalog(primary, r, extras)
	models = make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		models = append(models, buildModelEntry(e.id, e.meta, source, now, tiers, tierAt))
	}
	return models, source, updatedAt
}

// ModelsForRealm returns the normalized model list for realm ("cn", "intl", or "all"),
// merging cached live /v3/config metadata with static metadata, or falling back to
// static models annotated with source: "static".
func (m *Manager) ModelsForRealm(realm string) []map[string]any {
	models, _, _ := m.modelsForRealmWithMeta(realm)
	return models
}

// RefreshFromUpstream fetches /v3/config for realm using the caller-supplied per-account
// isolated doer function, parses and validates the catalog, updates the in-memory cache,
// and returns the count of merged models advertised for that realm.
func (m *Manager) RefreshFromUpstream(
	ctx context.Context,
	realm string,
	rawURL string,
	doer func(ctx context.Context, url string) ([]byte, error),
) (int, error) {
	r := strings.ToLower(strings.TrimSpace(realm))
	if r != "cn" && r != "intl" {
		return 0, fmt.Errorf("invalid realm %q: must be cn or intl", realm)
	}
	if strings.TrimSpace(rawURL) == "" {
		return 0, errors.New("rawURL is required")
	}
	if doer == nil {
		return 0, errors.New("doer function is required")
	}

	raw, err := doer(ctx, rawURL)
	if err != nil {
		return 0, fmt.Errorf("fetch %s catalog: %w", r, err)
	}
	if len(raw) == 0 {
		return 0, fmt.Errorf("empty catalog response for %s", r)
	}

	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return 0, fmt.Errorf("decode %s catalog JSON: %w", r, err)
	}

	ids, meta, ok := parseRemoteCatalog(payload)
	if !ok {
		return 0, fmt.Errorf("upstream %s /v3/config returned empty model list", r)
	}

	now := m.nowFn()
	tiers, hasTiers := parseModelTiers(payload)

	m.mu.Lock()
	prev := m.realms[r]
	next := &realmCache{
		ids:       ids,
		meta:      meta,
		updatedAt: now,
		source:    "remote",
	}
	if hasTiers {
		next.tiers = tiers
		next.tierIngestedAt = now.Unix()
	} else if prev != nil {
		// Preserve previously ingested tiers when a payload omits modelTiers.
		next.tiers = prev.tiers
		next.tierIngestedAt = prev.tierIngestedAt
	}
	m.realms[r] = next
	m.mu.Unlock()
	if archPath := m.archivePath(r); archPath != "" {
		if os.MkdirAll(filepath.Dir(archPath), 0o755) == nil {
			_ = os.WriteFile(archPath, raw, 0o600)
		}
	}

	models := m.ModelsForRealm(r)
	return len(models), nil
}

func modelAllowedByPatterns(modelID string, patterns []string) bool {
	if len(patterns) == 0 {
		return true
	}
	name := strings.ToLower(strings.TrimSpace(modelID))
	if name == "" {
		return false
	}
	for _, raw := range patterns {
		pat := strings.ToLower(strings.TrimSpace(raw))
		if pat == "" {
			continue
		}
		if pat == name {
			return true
		}
		if matched, err := path.Match(pat, name); err == nil && matched {
			return true
		}
	}
	return false
}

// HandleV1Models serves GET /v1/models returning OpenAI-compatible {"object":"list","data":[...]}
// plus realm, source, updated_at, and dashboard.html's catalog metadata block.
func (m *Manager) HandleV1Models(
	w http.ResponseWriter,
	r *http.Request,
	realm string,
	keyAllowedModels []string,
	filterByKey bool,
) {
	effectiveRealm := strings.TrimSpace(realm)
	if effectiveRealm == "" && r != nil {
		if q := strings.TrimSpace(r.URL.Query().Get("realm")); q != "" {
			effectiveRealm = q
		} else if h := strings.TrimSpace(r.Header.Get("X-Realm")); h != "" {
			effectiveRealm = h
		}
	}
	effectiveRealm = normalizeRealm(effectiveRealm)

	models, source, updatedAt := m.modelsForRealmWithMeta(effectiveRealm)

	if filterByKey && len(keyAllowedModels) > 0 {
		filtered := make([]map[string]any, 0, len(models))
		for _, item := range models {
			if modelAllowedByPatterns(strVal(item["id"]), keyAllowedModels) {
				filtered = append(filtered, item)
			}
		}
		models = filtered
	}

	// dashboard.html's renderModelsSourceLine recognises "remote" vs "bundled".
	catalogSource := source
	if catalogSource == "static" {
		catalogSource = "bundled"
	}
	fetchedAt := updatedAt
	if fetchedAt == 0 {
		fetchedAt = m.nowFn().Unix()
	}

	payload := map[string]any{
		"object":     "list",
		"data":       models,
		"realm":      effectiveRealm,
		"source":     source,
		"updated_at": updatedAt,
		"catalog": map[string]any{
			"source":     catalogSource,
			"fetched_at": fetchedAt,
			"file_mtime": nil,
		},
	}

	body, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, `{"error":{"message":"marshal failed"}}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// HasLiveModel reports whether realm's live remote /v3/config catalog currently
// advertises modelID (and whether its live credits multiplier is free).
// Used by adaptive IntlModelAlias (v2.3.6): when intl advertises free base
// deepseek-v4.1-flash, send it directly without remapping to paid -sg.
func (m *Manager) HasLiveModel(realm, modelID string) (present bool, isFree bool) {
	if m == nil || modelID == "" {
		return false, false
	}
	r := normalizeRealm(realm)
	m.mu.RLock()
	defer m.mu.RUnlock()
	rc := m.realms[r]
	if rc == nil || rc.source != "remote" {
		return false, false
	}
	for _, id := range rc.ids {
		if strings.EqualFold(id, modelID) {
			cred := ""
			if meta := rc.meta[id]; meta != nil {
				cred = strVal(meta["credits"])
			}
			return true, isFreeCredits(cred)
		}
	}
	return false, false
}


func hasMediaTag(item map[string]any) bool {
	if item == nil {
		return false
	}
	checkSlice := func(v any) bool {
		arr, ok := v.([]any)
		if !ok {
			return false
		}
		for _, el := range arr {
			if mediaTags[strings.ToLower(strings.TrimSpace(strVal(el)))] {
				return true
			}
		}
		return false
	}
	if checkSlice(item["tags"]) || checkSlice(item["capabilities"]) {
		return true
	}
	return false
}
