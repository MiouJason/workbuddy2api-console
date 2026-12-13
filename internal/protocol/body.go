package protocol

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// DefaultSystemPrompt is prepended when a chat request does not start with a system message.
const DefaultSystemPrompt = "You are a helpful assistant."

// PromptFingerprint is a privacy-safe hash summary of an outgoing chat prompt.
type PromptFingerprint struct {
	MsgsSHA   string `json:"msgs_sha"`
	NMsgs     int    `json:"n_msgs"`
	SystemSHA string `json:"system_sha,omitempty"`
	PrefixSHA string `json:"prefix_sha,omitempty"`
}

var (
	toolNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

	schemaTypeMap = map[string]string{
		"str":   "string",
		"text":  "string",
		"int":   "integer",
		"bool":  "boolean",
		"dict":  "object",
		"list":  "array",
		"float": "number",
	}

	schemaValidTypes = map[string]bool{
		"string":  true,
		"number":  true,
		"integer": true,
		"boolean": true,
		"array":   true,
		"object":  true,
		"null":    true,
	}

	schemaNullMetaKeys = map[string]bool{
		"description": true,
		"title":       true,
		"format":      true,
		"pattern":     true,
		"items":       true,
		"default":     true,
	}

	cliBodyDropFields = map[string]bool{
		"metadata":             true,
		"conversation_id":      true,
		"previous_response_id": true,
	}

	jsonBufPool = sync.Pool{
		New: func() any {
			return bytes.NewBuffer(make([]byte, 0, 4096))
		},
	}
)

const (
	cliCacheRetention = "long"
	maxPooledBufCap   = 1 << 20 // 1 MiB
)

func getJSONBuffer() *bytes.Buffer {
	buf := jsonBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	return buf
}

func putJSONBuffer(buf *bytes.Buffer) {
	if buf.Cap() <= maxPooledBufCap {
		buf.Reset()
		jsonBufPool.Put(buf)
	}
}

func sha256JSONHex(v any, prefixLen int) (string, error) {
	buf := getJSONBuffer()
	defer putJSONBuffer(buf)
	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	b := buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	sum := sha256.Sum256(b)
	h := hex.EncodeToString(sum[:])
	if prefixLen > 0 && prefixLen < len(h) {
		return h[:prefixLen], nil
	}
	return h, nil
}

func stringFromAny(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case fmt.Stringer:
		return x.String()
	default:
		return fmt.Sprint(x)
	}
}

func toInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case int32:
		return int(x), true
	case float64:
		return int(x), true
	case float32:
		return int(x), true
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return int(i), true
		}
		if f, err := x.Float64(); err == nil {
			return int(f), true
		}
		return 0, false
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0, false
		}
		if i, err := strconv.Atoi(s); err == nil {
			return i, true
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return int(f), true
		}
		return 0, false
	default:
		return 0, false
	}
}

func shallowCopyMap(m map[string]any) map[string]any {
	cp := make(map[string]any, len(m))
	for k, v := range m {
		cp[k] = v
	}
	return cp
}

// ExtractSessionKey extracts a client-supplied conversation/session identifier
// from HTTP headers or the request JSON payload.
func ExtractSessionKey(headers http.Header, payload map[string]any) string {
	if headers != nil {
		for _, h := range []string{
			"X-Conversation-Id",
			"Conversation-Id",
			"X-Session-Id",
			"Session-Id",
		} {
			if v := strings.TrimSpace(headers.Get(h)); v != "" {
				return v
			}
		}
	}
	if payload != nil {
		for _, k := range []string{"conversation_id", "session_id"} {
			if raw, ok := payload[k]; ok && raw != nil {
				if v := strings.TrimSpace(stringFromAny(raw)); v != "" {
					return v
				}
			}
		}
		if meta, ok := payload["metadata"].(map[string]any); ok && meta != nil {
			if raw, ok := meta["conversation_id"]; ok && raw != nil {
				if v := strings.TrimSpace(stringFromAny(raw)); v != "" {
					return v
				}
			}
		}
	}
	return ""
}

// AffinityRoute derives a deterministic prefix-based session key and optional pool page
// for long conversations, matching Python's affinity_route(messages).
func AffinityRoute(messages []any, stableKey bool, maxMsgs, pageSize int) (sessionKey string, pageIdx, pageSizeOut int, hasPage bool) {
	if len(messages) == 0 {
		return "", 0, 0, false
	}
	headLen := 2
	if stableKey && len(messages) > 2 {
		headLen = 3
	}
	if headLen > len(messages) {
		headLen = len(messages)
	}
	digest, err := sha256JSONHex(messages[:headLen], 16)
	if err != nil {
		return "", 0, 0, false
	}
	key := "pfx-" + digest
	if maxMsgs > 0 && len(messages) > maxMsgs {
		if pageSize > 1 {
			v, err := strconv.ParseUint(digest[:8], 16, 64)
			if err != nil {
				return key, 0, 0, false
			}
			return key, int(v % uint64(pageSize)), pageSize, true
		}
		if pageSize == 1 {
			return key, 0, 0, false
		}
		return "", 0, 0, false
	}
	return key, 0, 0, false
}

// PromptFingerprintOf computes a privacy-safe fingerprint for messages.
func PromptFingerprintOf(messages []any) PromptFingerprint {
	msgs := messages
	if msgs == nil {
		msgs = []any{}
	}
	msgsSHA, err := sha256JSONHex(msgs, 12)
	if err != nil {
		return PromptFingerprint{}
	}
	fp := PromptFingerprint{
		MsgsSHA: msgsSHA,
		NMsgs:   len(msgs),
	}
	if len(msgs) > 0 {
		if first, ok := msgs[0].(map[string]any); ok {
			if role, _ := first["role"].(string); role == "system" {
				if s, err := sha256JSONHex(first, 12); err == nil {
					fp.SystemSHA = s
				}
			}
		}
		if len(msgs) > 1 {
			if p, err := sha256JSONHex(msgs[:len(msgs)-1], 12); err == nil {
				fp.PrefixSHA = p
			}
		}
	}
	return fp
}

// BackfillReasoningContent ensures every assistant message in a DeepSeek thinking
// conversation carries both `reasoning_content` (string) and non-empty `reasoning`.
func BackfillReasoningContent(messages []any, model string, thinkingEnabled bool) []any {
	if model == "" || !strings.HasPrefix(strings.ToLower(model), "deepseek") {
		return messages
	}
	hasTrace := false
	for _, m := range messages {
		mm, ok := m.(map[string]any)
		if !ok {
			continue
		}
		if r, ok := mm["reasoning"].(string); ok && r != "" {
			hasTrace = true
			break
		}
		if _, exists := mm["reasoning_content"]; exists {
			hasTrace = true
			break
		}
	}
	if !thinkingEnabled && !hasTrace {
		return messages
	}
	out := make([]any, len(messages))
	for i, m := range messages {
		mm, ok := m.(map[string]any)
		if !ok || mm["role"] != "assistant" {
			out[i] = m
			continue
		}
		item := shallowCopyMap(mm)
		rc, ok := item["reasoning_content"].(string)
		if !ok {
			if legacy, ok := item["reasoning"].(string); ok {
				rc = legacy
			} else {
				rc = ""
			}
			item["reasoning_content"] = rc
		}
		existing, ok := item["reasoning"].(string)
		if !ok || existing == "" {
			if rc != "" {
				item["reasoning"] = rc
			} else {
				item["reasoning"] = " "
			}
		}
		out[i] = item
	}
	return out
}

func isEmptyContent(v any) bool {
	if v == nil {
		return true
	}
	switch x := v.(type) {
	case string:
		return x == ""
	case []any:
		return len(x) == 0
	default:
		return false
	}
}

func mergeReasoningContent(dst, src map[string]any) {
	rc, ok := src["reasoning_content"].(string)
	if !ok || rc == "" {
		return
	}
	if prev, ok := dst["reasoning_content"].(string); ok && prev != "" {
		dst["reasoning_content"] = prev + "\n" + rc
	} else {
		dst["reasoning_content"] = rc
	}
}

func mergeAssistantContent(prevContent, nextContent any) any {
	if isEmptyContent(nextContent) {
		return nil
	}
	if isEmptyContent(prevContent) {
		return nextContent
	}
	ps, pIsStr := prevContent.(string)
	ns, nIsStr := nextContent.(string)
	if pIsStr && nIsStr {
		return ps + "\n" + ns
	}
	pl, pIsList := prevContent.([]any)
	nl, nIsList := nextContent.([]any)
	if pIsList && nIsList {
		out := make([]any, 0, len(pl)+len(nl))
		out = append(out, pl...)
		out = append(out, nl...)
		return out
	}
	if pIsStr && nIsList {
		out := make([]any, 0, 1+len(nl))
		out = append(out, map[string]any{"type": "text", "text": ps})
		out = append(out, nl...)
		return out
	}
	if pIsList && nIsStr {
		out := make([]any, 0, len(pl)+1)
		out = append(out, pl...)
		out = append(out, map[string]any{"type": "text", "text": ns})
		return out
	}
	return nil
}

// MergeAdjacentToolCalls merges back-to-back assistant tool_calls messages into one,
// preserving commentary text content when Codex replays split one parallel batch
// (v2.1.4 PR#3 fix for upstream 400 / code 11148).
func MergeAdjacentToolCalls(messages []any) ([]any, bool) {
	if len(messages) < 2 {
		return messages, false
	}
	out := make([]any, 0, len(messages))
	changed := false
	for _, m := range messages {
		mm, ok := m.(map[string]any)
		if !ok {
			out = append(out, m)
			continue
		}
		if mm["role"] == "assistant" && len(out) > 0 {
			if prev, ok := out[len(out)-1].(map[string]any); ok && prev["role"] == "assistant" {
				tcs, hasTCs := mm["tool_calls"].([]any)
				prevCalls, prevHasCalls := prev["tool_calls"].([]any)
				// Form 1: trailing message declares tool_calls (content allowed & merged).
				if hasTCs && len(tcs) > 0 && prevHasCalls && len(prevCalls) > 0 {
					merged := shallowCopyMap(prev)
					combined := make([]any, 0, len(prevCalls)+len(tcs))
					combined = append(combined, prevCalls...)
					combined = append(combined, tcs...)
					merged["tool_calls"] = combined
					if mc := mergeAssistantContent(prev["content"], mm["content"]); mc != nil {
						merged["content"] = mc
					}
					mergeReasoningContent(merged, mm)
					out[len(out)-1] = merged
					changed = true
					continue
				}
				// Form 2: plain assistant string content folds into preceding content-less tool_calls assistant.
				_, hasTCKey := mm["tool_calls"]
				if !hasTCKey {
					if contentStr, ok := mm["content"].(string); ok && contentStr != "" &&
						prevHasCalls && len(prevCalls) > 0 && isEmptyContent(prev["content"]) {
						merged := shallowCopyMap(prev)
						merged["content"] = contentStr
						mergeReasoningContent(merged, mm)
						out[len(out)-1] = merged
						changed = true
						continue
					}
				}
			}
		}
		out = append(out, m)
	}
	if !changed {
		return messages, false
	}
	return out, true
}

// ReorderEarlyToolResults deduplicates repeated role:"tool" results for the same
// tool_call_id (keeping the first, v2.2.3 Issue #26) and moves tool results that
// precede or were separated from their declaring assistant tool_call batch directly
// behind that assistant message (fixing upstream 400 / code 11148).
func ReorderEarlyToolResults(messages []any) ([]any, bool) {
	if len(messages) < 2 {
		return messages, false
	}
	// Step 1 (v2.2.3): deduplicate repeated role:"tool" results with identical tool_call_id.
	seenToolID := make(map[string]bool)
	deduped := make([]any, 0, len(messages))
	changed := false
	for _, m := range messages {
		if mm, ok := m.(map[string]any); ok && mm["role"] == "tool" {
			if cid, _ := mm["tool_call_id"].(string); cid != "" {
				if seenToolID[cid] {
					changed = true
					continue
				}
				seenToolID[cid] = true
			}
		}
		deduped = append(deduped, m)
	}
	messages = deduped

	callPos := make(map[string]int)
	for idx, m := range messages {
		mm, ok := m.(map[string]any)
		if !ok || mm["role"] != "assistant" {
			continue
		}
		calls, ok := mm["tool_calls"].([]any)
		if !ok {
			continue
		}
		for _, c := range calls {
			if cm, ok := c.(map[string]any); ok {
				if cid, ok := cm["id"].(string); ok && cid != "" {
					if _, exists := callPos[cid]; !exists {
						callPos[cid] = idx
					}
				}
			}
		}
	}
	type earlyItem struct {
		idx int
		msg map[string]any
	}
	var early []earlyItem
	moving := make(map[int]bool)
	for idx, m := range messages {
		mm, ok := m.(map[string]any)
		if !ok || mm["role"] != "tool" {
			continue
		}
		cid, _ := mm["tool_call_id"].(string)
		if cid == "" {
			continue
		}
		if decl, ok := callPos[cid]; ok {
			if decl > idx {
				early = append(early, earlyItem{idx: idx, msg: mm})
				moving[idx] = true
			} else if idx > decl+1 {
				// Also relocate results separated from their declaring assistant batch
				// by stray developer/system/user/orphan messages (v2.2.3 Issue #26).
				separated := false
				for mid := decl + 1; mid < idx; mid++ {
					if midMsg, ok := messages[mid].(map[string]any); !ok || midMsg["role"] != "tool" {
						separated = true
						break
					}
				}
				if separated {
					early = append(early, earlyItem{idx: idx, msg: mm})
					moving[idx] = true
				}
			}
		}
	}
	if len(early) == 0 {
		return messages, changed
	}
	changed = true
	out := make([]any, 0, len(messages))
	for idx, m := range messages {
		if !moving[idx] {
			out = append(out, m)
		}
	}
	for _, item := range early {
		cid, _ := item.msg["tool_call_id"].(string)
		inserted := false
		for at, cand := range out {
			cm, ok := cand.(map[string]any)
			if !ok || cm["role"] != "assistant" {
				continue
			}
			calls, ok := cm["tool_calls"].([]any)
			if !ok {
				continue
			}
			found := false
			for _, c := range calls {
				if cMap, ok := c.(map[string]any); ok && cMap["id"] == cid {
					found = true
					break
				}
			}
			if !found {
				continue
			}
			end := at + 1
			for end < len(out) {
				if nxt, ok := out[end].(map[string]any); ok && nxt["role"] == "tool" {
					end++
					continue
				}
				break
			}
			out = append(out, nil)
			copy(out[end+1:], out[end:])
			out[end] = item.msg
			inserted = true
			break
		}
		if !inserted {
			return messages, false
		}
	}
	return out, true
}

// RepackToolResultBlocks moves messages interleaved between an assistant tool_calls
// batch and its corresponding role:"tool" results behind the result block.
func RepackToolResultBlocks(messages []any) ([]any, bool) {
	if len(messages) < 3 {
		return messages, false
	}
	out := make([]any, 0, len(messages))
	changed := false
	i := 0
	for i < len(messages) {
		m := messages[i]
		mm, ok := m.(map[string]any)
		if !ok || mm["role"] != "assistant" {
			out = append(out, m)
			i++
			continue
		}
		calls, ok := mm["tool_calls"].([]any)
		if !ok || len(calls) == 0 {
			out = append(out, m)
			i++
			continue
		}
		want := make(map[string]bool, len(calls))
		for _, tc := range calls {
			if tcm, ok := tc.(map[string]any); ok {
				if tid, ok := tcm["id"].(string); ok && tid != "" {
					want[tid] = true
				}
			}
		}
		out = append(out, m)
		i++
		var results []any
		var between []any
		for i < len(messages) {
			nxt, ok := messages[i].(map[string]any)
			if !ok {
				break
			}
			role, _ := nxt["role"].(string)
			if role == "tool" {
				tid, _ := nxt["tool_call_id"].(string)
				if tid == "" || !want[tid] {
					break
				}
				results = append(results, nxt)
				i++
				continue
			}
			if role == "assistant" {
				break
			}
			between = append(between, nxt)
			i++
		}
		if len(results) > 0 {
			out = append(out, results...)
			out = append(out, between...)
			if len(between) > 0 {
				changed = true
			}
		} else {
			out = append(out, between...)
		}
	}
	if !changed {
		return messages, false
	}
	return out, true
}

// CleanupOrphanToolCalls removes assistant tool_calls lacking a matching tool result
// and tool results lacking a matching assistant tool_call.
func CleanupOrphanToolCalls(messages []any) ([]any, bool) {
	if len(messages) == 0 {
		return messages, false
	}
	callIDs := make(map[string]bool)
	resultIDs := make(map[string]bool)
	for _, m := range messages {
		mm, ok := m.(map[string]any)
		if !ok {
			continue
		}
		role, _ := mm["role"].(string)
		switch role {
		case "tool":
			if tid, ok := mm["tool_call_id"].(string); ok && tid != "" {
				resultIDs[tid] = true
			}
		case "assistant":
			if calls, ok := mm["tool_calls"].([]any); ok {
				for _, tc := range calls {
					if tcm, ok := tc.(map[string]any); ok {
						if tid, ok := tcm["id"].(string); ok && tid != "" {
							callIDs[tid] = true
						}
					}
				}
			}
		}
	}
	if len(callIDs) == 0 && len(resultIDs) == 0 {
		return messages, false
	}
	keep := make(map[string]bool)
	for id := range callIDs {
		if resultIDs[id] {
			keep[id] = true
		}
	}
	changed := false
	out := make([]any, 0, len(messages))
	for _, m := range messages {
		mm, ok := m.(map[string]any)
		if !ok {
			out = append(out, m)
			continue
		}
		role, _ := mm["role"].(string)
		if role == "tool" {
			tid, _ := mm["tool_call_id"].(string)
			if tid == "" || !keep[tid] {
				changed = true
				continue
			}
			out = append(out, m)
			continue
		}
		if role == "assistant" {
			if calls, ok := mm["tool_calls"].([]any); ok && len(calls) > 0 {
				kept := make([]any, 0, len(calls))
				for _, tc := range calls {
					if tcm, ok := tc.(map[string]any); ok {
						if tid, ok := tcm["id"].(string); ok && keep[tid] {
							kept = append(kept, tc)
						}
					}
				}
				if len(kept) != len(calls) {
					changed = true
					cp := shallowCopyMap(mm)
					if len(kept) > 0 {
						cp["tool_calls"] = kept
					} else {
						delete(cp, "tool_calls")
					}
					out = append(out, cp)
					continue
				}
			}
		}
		out = append(out, m)
	}
	if !changed {
		return messages, false
	}
	return out, true
}

// TranslateMaxCompletionTokens maps `max_completion_tokens` onto `max_tokens`
// when `max_tokens` is not already set.
func TranslateMaxCompletionTokens(obj map[string]any) {
	alias, exists := obj["max_completion_tokens"]
	delete(obj, "max_completion_tokens")
	if !exists || alias == nil {
		return
	}
	if _, hasMax := obj["max_tokens"]; hasMax {
		return
	}
	if val, ok := toInt(alias); ok && val > 0 {
		obj["max_tokens"] = val
	}
}

// NormalizeToolChoice converts object-form `tool_choice` into the string form
// expected by the upstream Go struct (avoiding code 11101).
func NormalizeToolChoice(obj map[string]any) {
	tc, exists := obj["tool_choice"]
	if !exists {
		return
	}
	switch v := tc.(type) {
	case string:
		if strings.EqualFold(strings.TrimSpace(v), "none") {
			obj["tool_choice"] = "none"
		}
	case map[string]any:
		typ := strings.ToLower(strings.TrimSpace(stringFromAny(v["type"])))
		switch typ {
		case "none":
			obj["tool_choice"] = "none"
		case "auto", "required":
			obj["tool_choice"] = typ
		case "function":
			name := ""
			if fn, ok := v["function"].(map[string]any); ok {
				name = strings.TrimSpace(stringFromAny(fn["name"]))
			}
			if name == "" {
				name = strings.TrimSpace(stringFromAny(v["name"]))
			}
			if name != "" {
				obj["tool_choice"] = name
			} else {
				obj["tool_choice"] = "auto"
			}
		default:
			delete(obj, "tool_choice")
		}
	default:
		delete(obj, "tool_choice")
	}
}

func deepNormalizeSchema(s map[string]any) map[string]any {
	if s == nil {
		return nil
	}
	// 1. Strip null metadata fields.
	for k, v := range s {
		if v == nil && schemaNullMetaKeys[k] {
			delete(s, k)
		}
	}
	// 2. Normalize type declarations.
	if typ, exists := s["type"]; exists {
		switch t := typ.(type) {
		case string:
			low := strings.ToLower(strings.TrimSpace(t))
			if mapped, ok := schemaTypeMap[low]; ok {
				s["type"] = mapped
			} else if !schemaValidTypes[low] {
				if _, hasProps := s["properties"]; hasProps {
					s["type"] = "object"
				} else if _, hasItems := s["items"]; hasItems {
					s["type"] = "array"
				} else {
					delete(s, "type")
				}
			} else {
				s["type"] = low
			}
		case []any:
			normTypes := make([]any, 0, len(t))
			for _, item := range t {
				if item == nil {
					continue
				}
				low := strings.ToLower(stringFromAny(item))
				if low == "" {
					continue
				}
				if mapped, ok := schemaTypeMap[low]; ok {
					normTypes = append(normTypes, mapped)
				} else {
					normTypes = append(normTypes, low)
				}
			}
			s["type"] = normTypes
		}
	}
	// 3. Ensure object types always have a properties dictionary.
	_, hasProps := s["properties"]
	if s["type"] == "object" || (hasProps && s["type"] == nil) {
		if s["type"] == nil {
			s["type"] = "object"
		}
		if _, ok := s["properties"].(map[string]any); !ok {
			s["properties"] = map[string]any{}
		}
	}
	// 4. Clean required list.
	if req, exists := s["required"]; exists {
		switch r := req.(type) {
		case []any:
			cleaned := make([]any, 0, len(r))
			for _, x := range r {
				if x == nil {
					continue
				}
				str := stringFromAny(x)
				if strings.TrimSpace(str) != "" {
					cleaned = append(cleaned, str)
				}
			}
			if len(cleaned) > 0 {
				s["required"] = cleaned
			} else {
				delete(s, "required")
			}
		case []string:
			cleaned := make([]any, 0, len(r))
			for _, x := range r {
				if strings.TrimSpace(x) != "" {
					cleaned = append(cleaned, x)
				}
			}
			if len(cleaned) > 0 {
				s["required"] = cleaned
			} else {
				delete(s, "required")
			}
		case string:
			if trimmed := strings.TrimSpace(r); trimmed != "" {
				s["required"] = []any{trimmed}
			} else {
				delete(s, "required")
			}
		default:
			delete(s, "required")
		}
	}
	// 5. Handle array items.
	if items, exists := s["items"]; exists {
		switch it := items.(type) {
		case []any:
			var firstDict map[string]any
			for _, elem := range it {
				if em, ok := elem.(map[string]any); ok {
					firstDict = shallowCopyMap(em)
					break
				}
			}
			if firstDict != nil {
				s["items"] = deepNormalizeSchema(firstDict)
			} else {
				s["items"] = map[string]any{"type": "string"}
			}
		case map[string]any:
			s["items"] = deepNormalizeSchema(shallowCopyMap(it))
		case nil:
			delete(s, "items")
		}
	}
	// 6. Recursively normalize properties.
	if props, ok := s["properties"].(map[string]any); ok {
		propsCopy := make(map[string]any, len(props))
		for k, v := range props {
			if pm, ok := v.(map[string]any); ok {
				propsCopy[k] = deepNormalizeSchema(shallowCopyMap(pm))
			} else {
				propsCopy[k] = v
			}
		}
		s["properties"] = propsCopy
	}
	// 7. Recursively normalize $defs / definitions.
	for _, defKey := range []string{"$defs", "definitions"} {
		if defs, ok := s[defKey].(map[string]any); ok {
			defsCopy := make(map[string]any, len(defs))
			for k, v := range defs {
				if dm, ok := v.(map[string]any); ok {
					defsCopy[k] = deepNormalizeSchema(shallowCopyMap(dm))
				} else {
					defsCopy[k] = v
				}
			}
			s[defKey] = defsCopy
		}
	}
	// 8. Recursively normalize composition keywords.
	for _, combKey := range []string{"anyOf", "oneOf", "allOf"} {
		if subs, ok := s[combKey].([]any); ok {
			subsCopy := make([]any, len(subs))
			for i, sub := range subs {
				if sm, ok := sub.(map[string]any); ok {
					subsCopy[i] = deepNormalizeSchema(shallowCopyMap(sm))
				} else {
					subsCopy[i] = sub
				}
			}
			s[combKey] = subsCopy
		}
	}
	return s
}

func normalizeToolParameters(fn map[string]any) {
	if fn == nil {
		return
	}
	params, ok := fn["parameters"].(map[string]any)
	if !ok || params == nil {
		fn["parameters"] = map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		}
		return
	}
	p := shallowCopyMap(params)
	if p["type"] != "object" {
		p["type"] = "object"
	}
	if _, ok := p["properties"].(map[string]any); !ok {
		p["properties"] = map[string]any{}
	}
	deepNormalizeSchema(p)
	fn["parameters"] = p
}

// NormalizeTools converts legacy `functions`, normalizes tool parameter schemas,
// and filters out entries whose names violate upstream's `^[A-Za-z0-9_-]{1,64}$` rule.
func NormalizeTools(obj map[string]any) {
	if funcsRaw, hasFuncs := obj["functions"]; hasFuncs {
		if _, hasTools := obj["tools"]; !hasTools {
			delete(obj, "functions")
			if funcs, ok := funcsRaw.([]any); ok {
				wrapped := make([]any, 0, len(funcs))
				for _, f := range funcs {
					if fm, ok := f.(map[string]any); ok {
						wrapped = append(wrapped, map[string]any{
							"type":     "function",
							"function": fm,
						})
					}
				}
				obj["tools"] = wrapped
			}
		}
	}
	tools, ok := obj["tools"].([]any)
	if !ok || len(tools) == 0 {
		delete(obj, "tools")
		return
	}
	norm := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		tm, ok := t.(map[string]any)
		if !ok {
			continue
		}
		_, hasName := tm["name"]
		_, hasFn := tm["function"]
		if hasName && !hasFn {
			fn := map[string]any{
				"name":        stringFromAny(tm["name"]),
				"description": stringFromAny(tm["description"]),
				"parameters":  tm["parameters"],
			}
			if strict, ok := tm["strict"]; ok {
				fn["strict"] = strict
			}
			normalizeToolParameters(fn)
			norm = append(norm, map[string]any{
				"type":     "function",
				"function": fn,
			})
		} else {
			item := shallowCopyMap(tm)
			if item["type"] != "function" {
				item["type"] = "function"
			}
			if fn, ok := item["function"].(map[string]any); ok {
				fnCopy := shallowCopyMap(fn)
				normalizeToolParameters(fnCopy)
				item["function"] = fnCopy
			}
			norm = append(norm, item)
		}
	}
	valid := make([]any, 0, len(norm))
	seen := make(map[string]bool, len(norm))
	for _, item := range norm {
		fn, ok := item["function"].(map[string]any)
		if !ok {
			continue
		}
		name := strings.TrimSpace(stringFromAny(fn["name"]))
		if !toolNameRe.MatchString(name) || seen[name] {
			continue
		}
		seen[name] = true
		valid = append(valid, item)
	}
	if len(valid) > 0 {
		obj["tools"] = valid
	} else {
		delete(obj, "tools")
	}
}

// NormalizeStop ensures `stop` is always a non-empty string array (avoiding code 11101)
// or removed when empty/null/invalid.
func NormalizeStop(obj map[string]any) {
	val, exists := obj["stop"]
	if !exists {
		return
	}
	var out []any
	switch v := val.(type) {
	case string:
		if v != "" {
			out = []any{v}
		}
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
	case []string:
		for _, s := range v {
			if s != "" {
				out = append(out, s)
			}
		}
	}
	if len(out) > 0 {
		obj["stop"] = out
	} else {
		delete(obj, "stop")
	}
}

func applyPromptMode(messages []any, mode, customPrompt string) []any {
	m := strings.ToLower(strings.TrimSpace(mode))
	if strings.TrimSpace(customPrompt) == "" {
		return messages
	}
	switch m {
	case "replace", "custom":
		kept := make([]any, 0, len(messages)+1)
		kept = append(kept, map[string]any{
			"role":    "system",
			"content": customPrompt,
		})
		for _, item := range messages {
			if mm, ok := item.(map[string]any); ok {
				role, _ := mm["role"].(string)
				if role == "system" || role == "developer" {
					continue
				}
			}
			kept = append(kept, item)
		}
		return kept
	case "append":
		insertAt := 0
		for _, item := range messages {
			mm, ok := item.(map[string]any)
			if !ok {
				break
			}
			role, _ := mm["role"].(string)
			if role != "system" && role != "developer" {
				break
			}
			insertAt++
		}
		out := make([]any, 0, len(messages)+1)
		out = append(out, messages[:insertAt]...)
		out = append(out, map[string]any{
			"role":    "system",
			"content": customPrompt,
		})
		out = append(out, messages[insertAt:]...)
		return out
	default:
		return messages
	}
}

var defaultModelMaxOutputTokens = map[string]int{
	"balanced-model":          32000,
	"deepseek-r1-0528":        8192,
	"deepseek-r1-0528-lkeap":  16000,
	"deepseek-v3-0324":        8192,
	"deepseek-v3-0324-lkeap":  16000,
	"deepseek-v3-1":           32000,
	"deepseek-v3-1-lkeap":     32000,
	"deepseek-v3-1-volc":      32000,
	"deepseek-v3-2-volc":      32000,
	"deepseek-v4-flash":       50000,
	"deepseek-v4-pro":         50000,
	"deepseek-v4.1-flash":     128000,
	"deepseek-v4.1-flash-sg":  128000,
	"default-1.1":             8192,
	"default-1.2":             24000,
	"default-model":           24000,
	"fast-model":              32000,
	"gemini-3.8-flash":        65536,
	"glm-4.6":                 32000,
	"glm-4.6v":                32000,
	"glm-5.0-turbo":           48000,
	"glm-5.1":                 48000,
	"glm-5.2":                 48000,
	"glm-5.3":                 48000,
	"glm-5.3-flash":           32000,
	"glm-5v-turbo":            64000,
	"gpt-5.6-luna":            128000,
	"gpt-5.6-sol":             128000,
	"gpt-5.6-terra":           128000,
	"gpt-6-astra":             128000,
	"gpt-6-luna":              128000,
	"gpt-6-sol":               128000,
	"gpt-6.1-sol":             128000,
	"grok-4.7":                128000,
	"hunyuan-2.0-instruct":    16000,
	"hunyuan-chat":            8192,
	"hy3":                     64000,
	"hy3-x":                   64000,
	"hy4-preview":             64000,
	"hy4-preview-dev":         64000,
	"hy4-preview-f":           64000,
	"hy4-preview-x":           64000,
	"kimi-k2-instruct-taiji":  8192,
	"kimi-k2-thinking":        32000,
	"kimi-k2.5":               32000,
	"kimi-k2.6":               32000,
	"kimi-k2.7":               32000,
	"kimi-k2.8-preview":       32000,
	"kimi-k3":                 32000,
	"kimi-k3-1":               32000,
	"kimi-k3.1-pro":           32000,
	"kimi-k3.1-pro-highspeed": 32000,
	"minimax-m2.5":            48000,
	"minimax-m2.7":            48000,
	"minimax-m3":              128000,
	"minimax-m3.1-flash":      128000,
	"primary-model":           72000,
}

func defaultMaxOutputTokens(model string) int {
	if model == "" {
		return 0
	}
	if v, ok := defaultModelMaxOutputTokens[model]; ok {
		return v
	}
	return defaultModelMaxOutputTokens[strings.ToLower(model)]
}

func resolveAlias(model string, aliases map[string]string) string {
	if len(aliases) == 0 || model == "" {
		return model
	}
	if mapped, ok := aliases[model]; ok && strings.TrimSpace(mapped) != "" {
		return strings.TrimSpace(mapped)
	}
	low := strings.ToLower(strings.TrimSpace(model))
	for k, v := range aliases {
		if strings.ToLower(strings.TrimSpace(k)) == low && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return model
}

// IntlModelAlias rewrites legacy international model IDs (e.g. deepseek-v4.1-flash
// -> deepseek-v4.1-flash-sg) unless disabled via WB_INTL_MODEL_ALIAS=0.
// For live-catalog adaptive routing (v2.3.6), call IntlModelAliasAdaptive.
func IntlModelAlias(model, realm string) string {
	return IntlModelAliasAdaptive(model, realm, false)
}

// IntlModelAliasAdaptive implements v2.3.6 adaptive intl aliasing:
// - WB_INTL_MODEL_ALIAS=0/false/off -> always keep base model
// - WB_INTL_MODEL_ALIAS=1/true/on   -> always remap deepseek-v4.1-flash -> -sg
// - default ("auto")                -> keep base model when intl live /v3/config
//   advertises it directly (liveBasePresent == true); otherwise remap to -sg.
func IntlModelAliasAdaptive(model, realm string, liveBasePresent bool) string {
	if realm != "intl" || model == "" {
		return model
	}
	raw := strings.ToLower(strings.TrimSpace(os.Getenv("WB_INTL_MODEL_ALIAS")))
	switch raw {
	case "0", "false", "no", "off":
		return model
	case "1", "true", "yes", "on":
		if strings.EqualFold(strings.TrimSpace(model), "deepseek-v4.1-flash") {
			return "deepseek-v4.1-flash-sg"
		}
		return model
	default:
		if strings.EqualFold(strings.TrimSpace(model), "deepseek-v4.1-flash") && !liveBasePresent {
			return "deepseek-v4.1-flash-sg"
		}
		return model
	}
}

// BuildUpstreamBody prepares an incoming OpenAI Chat Completions payload for the WorkBuddy upstream.
func BuildUpstreamBody(payload map[string]any, aliases map[string]string, promptMode, customPrompt string) (body map[string]any, model string, effort string) {
	if payload == nil {
		payload = map[string]any{}
	}
	model = resolveAlias(strings.TrimSpace(stringFromAny(payload["model"])), aliases)

	var thinkingType string
	if thinking, ok := payload["thinking"].(map[string]any); ok && thinking != nil {
		thinkingType = strings.ToLower(strings.TrimSpace(stringFromAny(thinking["type"])))
	}
	effort = strings.TrimSpace(stringFromAny(payload["reasoning_effort"]))
	if effort == "" {
		effort = strings.TrimSpace(stringFromAny(payload["reasoningEffort"]))
	}

	isDeepSeek := strings.HasPrefix(strings.ToLower(model), "deepseek")
	thinkingEnabled := false
	if isDeepSeek {
		if thinkingType == "enabled" {
			thinkingEnabled = true
		} else if thinkingType != "disabled" && !strings.EqualFold(effort, "none") {
			thinkingEnabled = true
		}
	}

	var rawMsgs []any
	if ms, ok := payload["messages"].([]any); ok {
		rawMsgs = ms
	}
	messages := NormalizeRoles(rawMsgs)
	messages = applyPromptMode(messages, promptMode, customPrompt)
	messages = SanitizeMessages(messages)
	messages = BackfillReasoningContent(messages, model, thinkingEnabled)

	needsSystem := true
	if len(messages) > 0 {
		if first, ok := messages[0].(map[string]any); ok {
			if role, _ := first["role"].(string); role == "system" {
				needsSystem = false
			}
		}
	}
	if needsSystem {
		withSys := make([]any, 0, len(messages)+1)
		withSys = append(withSys, map[string]any{
			"role":    "system",
			"content": DefaultSystemPrompt,
		})
		withSys = append(withSys, messages...)
		messages = withSys
	}

	body = make(map[string]any, len(payload)+4)
	for k, v := range payload {
		if strings.HasPrefix(k, "_") {
			continue
		}
		body[k] = v
	}
	body["model"] = model

	if tools, hasTools := body["tools"]; hasTools {
		body["tools"] = SanitizeTools(tools)
	}

	repaired, _ := MergeAdjacentToolCalls(messages)
	repaired, _ = ReorderEarlyToolResults(repaired)
	repaired, _ = RepackToolResultBlocks(repaired)
	repaired, _ = CleanupOrphanToolCalls(repaired)
	body["messages"] = repaired

	TranslateMaxCompletionTokens(body)
	if mtRaw, hasMT := body["max_tokens"]; hasMT && strings.HasPrefix(strings.ToLower(model), "gpt-") {
		if mt, ok := toInt(mtRaw); ok && mt < 16 {
			body["max_tokens"] = 16
		}
	}

	NormalizeToolChoice(body)
	NormalizeTools(body)
	NormalizeStop(body)

	if _, hasMT := body["max_tokens"]; !hasMT {
		if defMT := defaultMaxOutputTokens(model); defMT > 0 {
			body["max_tokens"] = defMT
		}
	}

	if isDeepSeek {
		optedOut := thinkingType == "disabled"
		if !optedOut && !strings.EqualFold(effort, "none") {
			if _, hasThinking := body["thinking"]; !hasThinking {
				body["thinking"] = map[string]any{"type": "enabled"}
			}
			if effort == "" {
				effort = "high"
				body["reasoning_effort"] = effort
			}
		}
	}

	// Explicit-effort models (e.g. glm-5.1): upstream returns 400 / 11150 if
	// reasoning_effort is omitted or disabled.
	if strings.EqualFold(model, "glm-5.1") {
		if thinkingType == "disabled" {
			delete(body, "thinking")
		}
		if effort == "" || strings.EqualFold(effort, "none") || strings.EqualFold(effort, "off") || strings.EqualFold(effort, "disabled") {
			effort = "medium"
			body["reasoning_effort"] = effort
		}
	}

	body["stream"] = true
	if so, ok := body["stream_options"].(map[string]any); ok && so != nil {
		soCopy := shallowCopyMap(so)
		soCopy["include_usage"] = true
		body["stream_options"] = soCopy
	} else {
		body["stream_options"] = map[string]any{"include_usage": true}
	}

	return body, model, effort
}

// EncodeCompactJSON serializes body as compact JSON (no HTML escaping, no extra whitespace)
// using a pooled bytes.Buffer. When cliIdentity is true, CLI-dropped fields are removed and
// cache_retention="long" is added on a shallow copy without mutating body.
func EncodeCompactJSON(body map[string]any, cliIdentity bool) ([]byte, error) {
	target := body
	if cliIdentity {
		cp := make(map[string]any, len(body)+1)
		for k, v := range body {
			if cliBodyDropFields[k] {
				continue
			}
			cp[k] = v
		}
		cp["cache_retention"] = cliCacheRetention
		target = cp
	}

	buf := getJSONBuffer()
	defer putJSONBuffer(buf)

	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(target); err != nil {
		return nil, err
	}
	b := buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	out := make([]byte, len(b))
	copy(out, b)
	return out, nil
}


// ReasoningEffortRule mirrors config.ModelReasoningEffortRule (v2.5.1):
// default or forced reasoning_effort override for a specific model.
type ReasoningEffortRule struct {
	Effort string
	Force  bool
}

// ApplyModelReasoningEffort applies per-model default/forced reasoning_effort
// rules (v2.5.1 PR #93). Returns payload unchanged when no rule applies so
// unconfigured requests stay byte-for-byte identical.
func ApplyModelReasoningEffort(payload map[string]any, aliases map[string]string, rules map[string]ReasoningEffortRule) map[string]any {
	if payload == nil || len(rules) == 0 {
		return payload
	}
	modelRaw := strings.TrimSpace(stringFromAny(payload["model"]))
	resolved := resolveAlias(modelRaw, aliases)
	rule, ok := rules[strings.ToLower(resolved)]
	if !ok {
		rule, ok = rules[strings.ToLower(modelRaw)]
	}
	if !ok || strings.TrimSpace(rule.Effort) == "" {
		return payload
	}
	eff := strings.ToLower(strings.TrimSpace(rule.Effort))
	existing := strings.TrimSpace(stringFromAny(payload["reasoning_effort"]))
	if existing == "" {
		existing = strings.TrimSpace(stringFromAny(payload["reasoningEffort"]))
	}
	var thinkingType string
	if th, ok := payload["thinking"].(map[string]any); ok && th != nil {
		thinkingType = strings.ToLower(strings.TrimSpace(stringFromAny(th["type"])))
	}
	if !rule.Force && (existing != "" || thinkingType == "disabled") {
		return payload
	}
	cp := shallowCopyMap(payload)
	delete(cp, "reasoningEffort")
	cp["reasoning_effort"] = eff
	if eff == "none" {
		cp["thinking"] = map[string]any{"type": "disabled"}
	} else if rule.Force && thinkingType == "disabled" {
		cp["thinking"] = map[string]any{"type": "enabled"}
	}
	return cp
}
