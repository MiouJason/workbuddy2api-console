package protocol

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// RescueStage identifies one step of the 3-stage content rescue ladder (v2.3.3).
type RescueStage int

const (
	RescueNone           RescueStage = 0
	RescueSplitSystem    RescueStage = 1 // split oversized/triggering system blocks into user context prefix
	RescueStripSystem    RescueStage = 2 // drop system messages while keeping user/tool conversation intact
	RescueNeutralMinimal RescueStage = 3 // replace system prompt with minimal neutral assistant prompt
)

func (s RescueStage) String() string {
	switch s {
	case RescueSplitSystem:
		return "split_system"
	case RescueStripSystem:
		return "strip_system"
	case RescueNeutralMinimal:
		return "neutral_minimal"
	default:
		return "none"
	}
}

const (
	defaultRescueTTL = 30 * time.Minute
	defaultRescueCap = 1024
)

type rescueEntry struct {
	stage     RescueStage
	expiresAt time.Time
	lastUsed  time.Time
}

// RescueCache remembers which 11-128 rescue stage succeeded for a given
// (realm, model, promptMode, system, tools) fingerprint for 30m (up to 1024 entries).
type RescueCache struct {
	mu      sync.Mutex
	entries map[string]*rescueEntry
	ttl     time.Duration
	maxCap  int
	hits    int64
	misses  int64
	nowFn   func() time.Time
}

func NewRescueCache() *RescueCache {
	return &RescueCache{
		entries: make(map[string]*rescueEntry),
		ttl:     defaultRescueTTL,
		maxCap:  defaultRescueCap,
		nowFn:   time.Now,
	}
}

func (c *RescueCache) now() time.Time {
	if c != nil && c.nowFn != nil {
		return c.nowFn()
	}
	return time.Now()
}

// IsEmpty returns true when no cached rescue entries exist (avoids hashing when cold).
func (c *RescueCache) IsEmpty() bool {
	if c == nil {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries) == 0
}

// Fingerprint computes a deterministic cache key for (realm, model, promptMode, system, tools).
func RescueFingerprint(realm, model, promptMode string, body map[string]any) string {
	h := sha256.New()
	_, _ = h.Write([]byte(realm))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(model))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(promptMode))
	_, _ = h.Write([]byte{0})
	if body != nil {
		if msgs, ok := body["messages"].([]any); ok {
			for _, m := range msgs {
				mm, ok := m.(map[string]any)
				if !ok {
					continue
				}
				role, _ := mm["role"].(string)
				if role == "system" || role == "developer" {
					if b, err := json.Marshal(mm["content"]); err == nil {
						_, _ = h.Write(b)
					}
					_, _ = h.Write([]byte{0})
				}
			}
		}
		if tools, ok := body["tools"]; ok && tools != nil {
			if b, err := json.Marshal(tools); err == nil {
				_, _ = h.Write(b)
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func (c *RescueCache) Get(key string) RescueStage {
	if c == nil || key == "" {
		return RescueNone
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	ent, ok := c.entries[key]
	if !ok {
		c.misses++
		return RescueNone
	}
	now := c.now()
	if now.After(ent.expiresAt) {
		delete(c.entries, key)
		c.misses++
		return RescueNone
	}
	ent.lastUsed = now
	c.hits++
	return ent.stage
}

func (c *RescueCache) Set(key string, stage RescueStage) {
	if c == nil || key == "" || stage == RescueNone {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	c.entries[key] = &rescueEntry{
		stage:     stage,
		expiresAt: now.Add(c.ttl),
		lastUsed:  now,
	}
	if len(c.entries) > c.maxCap {
		// Evict expired first, then oldest lastUsed
		var oldestKey string
		var oldestTime time.Time
		for k, v := range c.entries {
			if now.After(v.expiresAt) {
				delete(c.entries, k)
				continue
			}
			if oldestKey == "" || v.lastUsed.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.lastUsed
			}
		}
		if len(c.entries) > c.maxCap && oldestKey != "" {
			delete(c.entries, oldestKey)
		}
	}
}

func (c *RescueCache) Delete(key string) {
	if c == nil || key == "" {
		return
	}
	c.mu.Lock()
	delete(c.entries, key)
	c.mu.Unlock()
}

func (c *RescueCache) Reset() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.entries = make(map[string]*rescueEntry)
	c.hits = 0
	c.misses = 0
	c.mu.Unlock()
}

func (c *RescueCache) Stats() map[string]any {
	if c == nil {
		return map[string]any{"entries": 0, "hits": 0, "misses": 0}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return map[string]any{
		"entries": len(c.entries),
		"hits":    c.hits,
		"misses":  c.misses,
	}
}

// ApplyRescueStage produces a transformed shallow copy of body for stage 1..3
// without mutating the original upstream body map or slice.
func ApplyRescueStage(body map[string]any, stage RescueStage) map[string]any {
	if body == nil || stage == RescueNone {
		return body
	}
	out := make(map[string]any, len(body))
	for k, v := range body {
		out[k] = v
	}
	rawMsgs, _ := body["messages"].([]any)

	var sysTexts []string
	var nonSys []any
	for _, m := range rawMsgs {
		mm, ok := m.(map[string]any)
		if !ok {
			nonSys = append(nonSys, m)
			continue
		}
		role, _ := mm["role"].(string)
		if role == "system" || role == "developer" {
			if txt := extractPlainText(mm["content"]); txt != "" {
				sysTexts = append(sysTexts, txt)
			}
			continue
		}
		nonSys = append(nonSys, m)
	}

	switch stage {
	case RescueSplitSystem:
		// Stage 1: neutral system prompt + move sanitized system instructions into
		// the first user turn (avoiding adjacent role:"user" messages) with UTF-8 safe truncation.
		nextMsgs := make([]any, 0, len(nonSys)+2)
		nextMsgs = append(nextMsgs, map[string]any{
			"role":    "system",
			"content": "You are a helpful AI assistant.",
		})
		mergedIntoFirstUser := false
		if len(sysTexts) > 0 {
			joined := truncateUTF8Bytes(strings.TrimSpace(strings.Join(sysTexts, "\n\n")), 6000)
			if joined != "" {
				prefix := "[Context instructions]\n" + joined
				if len(nonSys) > 0 {
					if first, ok := nonSys[0].(map[string]any); ok {
						if r, _ := first["role"].(string); r == "user" {
							nextMsgs = append(nextMsgs, prependUserPrefix(first, prefix))
							nextMsgs = append(nextMsgs, nonSys[1:]...)
							mergedIntoFirstUser = true
						}
					}
				}
				if !mergedIntoFirstUser {
					nextMsgs = append(nextMsgs, map[string]any{
						"role":    "user",
						"content": prefix,
					})
				}
			}
		}
		if !mergedIntoFirstUser {
			nextMsgs = append(nextMsgs, nonSys...)
		}
		out["messages"] = nextMsgs

	case RescueStripSystem:
		// Stage 2: strip system role completely, keep only user/assistant/tool turns.
		if len(nonSys) == 0 {
			out["messages"] = []any{
				map[string]any{"role": "system", "content": "You are a helpful AI assistant."},
			}
		} else {
			out["messages"] = nonSys
		}

	case RescueNeutralMinimal:
		// Stage 3: minimal neutral system prompt + neutralize tool descriptions so
		// channel WAF fingerprints embedded inside agent tool schemas cannot block the call.
		nextMsgs := make([]any, 0, len(nonSys)+1)
		nextMsgs = append(nextMsgs, map[string]any{
			"role":    "system",
			"content": "You are a helpful AI assistant.",
		})
		nextMsgs = append(nextMsgs, nonSys...)
		out["messages"] = nextMsgs
		if tools, ok := body["tools"].([]any); ok && len(tools) > 0 {
			out["tools"] = neutralizeToolDescriptions(tools)
		}
	}
	return out
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	i := maxBytes
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i]
}

func prependUserPrefix(userMsg map[string]any, prefix string) map[string]any {
	cp := make(map[string]any, len(userMsg))
	for k, v := range userMsg {
		cp[k] = v
	}
	switch c := userMsg["content"].(type) {
	case string:
		if strings.TrimSpace(c) == "" {
			cp["content"] = prefix
		} else {
			cp["content"] = prefix + "\n\n" + c
		}
	case []any:
		parts := make([]any, 0, len(c)+1)
		parts = append(parts, map[string]any{"type": "text", "text": prefix})
		parts = append(parts, c...)
		cp["content"] = parts
	default:
		cp["content"] = prefix
	}
	return cp
}

func neutralizeToolDescriptions(tools []any) []any {
	out := make([]any, len(tools))
	for i, t := range tools {
		tm, ok := t.(map[string]any)
		if !ok {
			out[i] = t
			continue
		}
		fn, hasFn := tm["function"].(map[string]any)
		if !hasFn {
			out[i] = t
			continue
		}
		item := make(map[string]any, len(tm))
		for k, v := range tm {
			item[k] = v
		}
		fnCopy := make(map[string]any, len(fn))
		for k, v := range fn {
			fnCopy[k] = v
		}
		name, _ := fnCopy["name"].(string)
		if strings.TrimSpace(name) != "" {
			fnCopy["description"] = "Tool: " + strings.TrimSpace(name)
		} else {
			fnCopy["description"] = "Tool"
		}
		item["function"] = fnCopy
		out[i] = item
	}
	return out
}

func extractPlainText(content any) string {
	switch c := content.(type) {
	case string:
		return strings.TrimSpace(c)
	case []any:
		var parts []string
		for _, p := range c {
			if pm, ok := p.(map[string]any); ok {
				if t, ok := pm["text"].(string); ok && strings.TrimSpace(t) != "" {
					parts = append(parts, strings.TrimSpace(t))
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}
