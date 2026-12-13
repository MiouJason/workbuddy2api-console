package protocol

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

const sseReadBufferSize = 64 * 1024

// ErrStreamIdleTimeout is returned in StreamResult.UpstreamErr when no bytes arrive
// from upstream within the configured idleTimeout.
var ErrStreamIdleTimeout = errors.New("upstream stream idle timeout")

// StreamResult reports stream metrics, usage, and terminal status.
type StreamResult struct {
	Usage         map[string]any
	FirstMS       int64
	HasFirst      bool
	Emitted       bool
	ClientAborted bool
	UpstreamErr   error
}

// ParsedToolCall represents a tool call recovered from leaked XML/DSML assistant text.
type ParsedToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// FilterAction is emitted by LeakedToolCallFilter.Feed / Flush.
// When IsCalls is true, Calls carries recovered tool calls; otherwise Text carries prose.
type FilterAction struct {
	IsCalls bool
	Text    string
	Calls   []ParsedToolCall
}

var (
	noiseKeys = []string{"extra_fields", "refusal", "reasoning_content"}

	// DSML fallback parser regexes.
	dsmlCallsRe  = regexp.MustCompile(`(?s)<[^>]*DSML[^>]*calls>(.*?)</[^>]*DSML[^>]*calls>`)
	dsmlInvokeRe = regexp.MustCompile(`(?s)<[^>]*DSML[^>]*invoke\s+name=["']([^"']+)["']>(.*?)</[^>]*invoke>`)
	dsmlParamRe  = regexp.MustCompile(`(?s)<[^>]*DSML[^>]*parameter\s+name=["']([^"']+)["'][^>]*>(.*?)</[^>]*parameter>`)

	// Hybrid / leaked XML tool-call parser regexes.
	dsmlBarsNormRe = regexp.MustCompile("(?i)(?:\uff5c+|\\|{2,})\\s*DSML\\s*(?:\uff5c+|\\|{2,})")
	leakParamRe    = regexp.MustCompile(
		`(?si)<\s*(?:\|\s*DSML\s*\|\s*)?(?P<tag>parameter|param|arg|argument)\b(?P<attrs>[^>]*)>(?P<value>.*?)</\s*(?:\|\s*DSML\s*\|\s*)?(?:parameter|param|arg|argument)\s*>`,
	)
	leakTagRe = regexp.MustCompile(
		`(?i)<\s*/?\s*(?:\|\s*DSML\s*\|\s*)?(?P<name>[A-Za-z_][A-Za-z0-9_]*)(?P<attrs>[^>]*)>`,
	)
	leakCloseRe = regexp.MustCompile(
		"(?i)<\\s*/\\s*(?:\\|+\\s*DSML\\s*\\|+\\s*|\uff5c+\\s*DSML\\s*\uff5c+\\s*)?(?P<name>[A-Za-z_][A-Za-z0-9_]*)[^>]*>",
	)
	leakNameAttrRe = regexp.MustCompile(`name\s*=\s*["']([^"']*)["']`)
	// JSON-inside-<tool_call> fallback (e.g. <tool_call>{"name":"foo","arguments":{...}}</tool_call>).
	leakJSONToolCallRe = regexp.MustCompile(`(?si)<\s*tool_call\s*>(.*?)</\s*tool_call\s*>`)

	leakWrapperTags = map[string]bool{
		"calls":          true,
		"tool_call":      true,
		"tool_calls":     true,
		"function_calls": true,
		"function_call":  true,
	}
	leakParamTags = map[string]bool{
		"parameter": true,
		"param":     true,
		"arg":       true,
		"argument":  true,
	}
	callCloseTags = map[string]bool{
		"calls":          true,
		"tool_call":      true,
		"tool_calls":     true,
		"function_calls": true,
		"function_call":  true,
		"invoke":         true,
		"run_code":       true,
		"run_shell":      true,
	}
	leakTagPrefixes = []string{
		"<run_code", "<run_shell", "<invoke", "<parameter", "<param", "<arg",
		"<argument", "<calls", "<tool_call", "<tool_calls", "<function_calls",
		"<function_call", "<think", "<thinking",
		"</run_code", "</run_shell", "</invoke", "</parameter", "</param",
		"</arg", "</argument", "</calls", "</tool_call", "</tool_calls",
		"</function_calls", "</function_call", "</think", "</thinking",
		"<|dsml|", "</|dsml|",
	}
)

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		// Fallback to timestamp entropy if crypto/rand ever fails.
		now := time.Now().UnixNano()
		for i := range b {
			b[i] = byte(now >> (uint(i%8) * 8))
		}
	}
	return hex.EncodeToString(b)
}

func newCallID() string {
	return "call_" + randomHex(12)
}

func newStreamChunkID() string {
	return "chatcmpl-wb-" + randomHex(8)
}

func decodeJSONObject(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, err
	}
	return obj, nil
}

func numberFromAny(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case int32:
		return float64(x), true
	default:
		return 0, false
	}
}

func bestCachedTokens(usage map[string]any) int {
	if usage == nil {
		return 0
	}
	promptDetails, _ := usage["prompt_tokens_details"].(map[string]any)
	inputDetails, _ := usage["input_tokens_details"].(map[string]any)
	compDetails, _ := usage["completion_tokens_details"].(map[string]any)

	candidates := []any{
		mapGet(promptDetails, "cached_tokens"),
		usage["prompt_cache_hit_tokens"],
		usage["cache_read_input_tokens"],
		usage["cached_tokens"],
		mapGet(inputDetails, "cached_tokens"),
		mapGet(compDetails, "cached_tokens"),
	}
	for _, c := range candidates {
		if f, ok := numberFromAny(c); ok && f > 0 {
			return int(f)
		}
	}
	return 0
}

func mapGet(m map[string]any, k string) any {
	if m == nil {
		return nil
	}
	return m[k]
}

// NormalizeUsageCacheAliases propagates the best positive cache-hit token count
// across all cache token alias fields. Returns true if usage was modified.
func NormalizeUsageCacheAliases(usage map[string]any) bool {
	if usage == nil {
		return false
	}
	best := bestCachedTokens(usage)
	if best <= 0 {
		return false
	}
	changed := false
	setInt := func(m map[string]any, k string, val int) {
		if cur, ok := toInt(m[k]); !ok || cur != val {
			m[k] = val
			changed = true
		}
	}
	setInt(usage, "cache_read_input_tokens", best)
	setInt(usage, "cached_tokens", best)
	setInt(usage, "prompt_cache_hit_tokens", best)

	var promptDetails map[string]any
	if pd, ok := usage["prompt_tokens_details"].(map[string]any); ok && pd != nil {
		promptDetails = shallowCopyMap(pd)
	} else {
		promptDetails = map[string]any{}
	}
	prevPD, pdOK := toInt(promptDetails["cached_tokens"])
	if !pdOK || prevPD != best {
		promptDetails["cached_tokens"] = best
		changed = true
	}
	usage["prompt_tokens_details"] = promptDetails

	if id, ok := usage["input_tokens_details"].(map[string]any); ok && id != nil {
		inputDetails := shallowCopyMap(id)
		prevID, idOK := toInt(inputDetails["cached_tokens"])
		if !idOK || prevID != best {
			inputDetails["cached_tokens"] = best
			changed = true
		}
		usage["input_tokens_details"] = inputDetails
	}
	return changed
}

func isFalsyNoise(v any) bool {
	if v == nil {
		return true
	}
	switch x := v.(type) {
	case string:
		return x == ""
	case bool:
		return !x
	case json.Number:
		f, err := x.Float64()
		return err == nil && f == 0
	case float64:
		return x == 0
	case int:
		return x == 0
	case int64:
		return x == 0
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	default:
		return false
	}
}

func isEmptyFinishReason(v any) bool {
	if v == nil {
		return true
	}
	if s, ok := v.(string); ok {
		return s == ""
	}
	return false
}

// CleanChunk strips empty noise fields that the WorkBuddy gateway pads SSE deltas with
// (empty function_call, empty tool_calls, empty extra_fields/refusal/reasoning_content),
// normalizes finish_reason:"" to null, and drops empty choice deltas.
// Returns (cleanedJSON, true) to emit, or (nil, false) to skip the chunk.
func CleanChunk(raw []byte) ([]byte, bool) {
	obj, err := decodeJSONObject(raw)
	if err != nil || obj == nil {
		return raw, true
	}
	changed := false
	if usage, ok := obj["usage"].(map[string]any); ok && usage != nil {
		if NormalizeUsageCacheAliases(usage) {
			changed = true
		}
	}
	if choices, ok := obj["choices"].([]any); ok {
		if len(choices) == 0 {
			_, hasUsage := obj["usage"].(map[string]any)
			_, hasErr := obj["error"]
			if !hasUsage && !hasErr {
				return nil, false
			}
		}
		for _, c := range choices {
			choice, ok := c.(map[string]any)
			if !ok {
				continue
			}
			if fr, ok := choice["finish_reason"].(string); ok && fr == "" {
				choice["finish_reason"] = nil
				changed = true
			}
			delta, ok := choice["delta"].(map[string]any)
			if !ok {
				continue
			}
			if fc, hasFC := delta["function_call"]; hasFC {
				fcEmpty := false
				if fc == nil {
					fcEmpty = true
				} else if fcMap, ok := fc.(map[string]any); ok {
					name, _ := fcMap["name"].(string)
					fcEmpty = name == ""
				} else {
					fcEmpty = isFalsyNoise(fc)
				}
				if fcEmpty {
					delete(delta, "function_call")
					changed = true
				}
			}
			if tc, ok := delta["tool_calls"].([]any); ok && len(tc) == 0 {
				delete(delta, "tool_calls")
				changed = true
			}
			for _, key := range noiseKeys {
				if v, exists := delta[key]; exists && isFalsyNoise(v) {
					delete(delta, key)
					changed = true
				}
			}
			if len(delta) == 0 && isEmptyFinishReason(choice["finish_reason"]) {
				return nil, false
			}
		}
	}
	if !changed {
		return raw, true
	}
	out, err := EncodeCompactJSON(obj, false)
	if err != nil {
		return raw, true
	}
	return out, true
}

func normalizeDSMLBars(text string) string {
	return dsmlBarsNormRe.ReplaceAllString(text, "|DSML|")
}

type textSpan struct {
	start int
	end   int
}

func stripSpans(text string, spans []textSpan) string {
	if len(spans) == 0 {
		return text
	}
	sorted := make([]textSpan, len(spans))
	copy(sorted, spans)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].start != sorted[j].start {
			return sorted[i].start < sorted[j].start
		}
		return sorted[i].end < sorted[j].end
	})
	var b strings.Builder
	b.Grow(len(text))
	last := 0
	for _, sp := range sorted {
		if sp.start < last {
			continue
		}
		b.WriteString(text[last:sp.start])
		last = sp.end
	}
	b.WriteString(text[last:])
	return strings.TrimSpace(b.String())
}

// ParseDSMLToolCalls parses DeepSeek DSML `<...DSML...calls>` blocks into structured calls.
func ParseDSMLToolCalls(text string) ([]ParsedToolCall, string) {
	if text == "" || !strings.Contains(text, "DSML") {
		return nil, text
	}
	match := dsmlCallsRe.FindStringSubmatchIndex(text)
	if match == nil {
		return nil, text
	}
	callsBlock := text[match[2]:match[3]]
	invMatches := dsmlInvokeRe.FindAllStringSubmatch(callsBlock, -1)
	if len(invMatches) == 0 {
		return nil, text
	}
	calls := make([]ParsedToolCall, 0, len(invMatches))
	for _, inv := range invMatches {
		funcName := inv[1]
		paramsBlock := inv[2]
		params := make(map[string]any)
		for _, pm := range dsmlParamRe.FindAllStringSubmatch(paramsBlock, -1) {
			params[pm[1]] = strings.TrimSpace(pm[2])
		}
		argsBytes, _ := marshalCompact(params)
		calls = append(calls, ParsedToolCall{
			ID:        newCallID(),
			Name:      funcName,
			Arguments: string(argsBytes),
		})
	}
	before := strings.TrimSpace(text[:match[0]])
	after := strings.TrimSpace(text[match[1]:])
	clean := strings.TrimSpace(before + " " + after)
	return calls, clean
}

func parseJSONToolCallBlocks(text string) ([]ParsedToolCall, string) {
	matches := leakJSONToolCallRe.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return nil, text
	}
	var calls []ParsedToolCall
	var spans []textSpan
	for _, m := range matches {
		inner := strings.TrimSpace(text[m[2]:m[3]])
		obj, err := decodeJSONObject([]byte(inner))
		if err != nil || obj == nil {
			continue
		}
		name := strings.TrimSpace(stringFromAny(obj["name"]))
		if name == "" {
			continue
		}
		argsRaw := obj["arguments"]
		var argsStr string
		if argsRaw == nil {
			argsStr = "{}"
		} else if s, ok := argsRaw.(string); ok {
			argsStr = s
		} else if b, err := marshalCompact(argsRaw); err == nil {
			argsStr = string(b)
		} else {
			argsStr = "{}"
		}
		calls = append(calls, ParsedToolCall{
			ID:        newCallID(),
			Name:      name,
			Arguments: argsStr,
		})
		spans = append(spans, textSpan{start: m[0], end: m[1]})
	}
	if len(calls) == 0 {
		return nil, text
	}
	return calls, stripSpans(text, spans)
}

// ParseLeakedToolCalls recovers tool calls printed into assistant text (hybrid XML,
// <function_calls>/<invoke>/<parameter>, DSML, or <tool_call>{...}</tool_call>).
func ParseLeakedToolCalls(text string) ([]ParsedToolCall, string) {
	if text == "" || !strings.Contains(text, "<") {
		return nil, text
	}
	original := text
	text = normalizeDSMLBars(text)

	type paramHit struct {
		start int
		name  string
		value string
		span  textSpan
	}
	paramMatches := leakParamRe.FindAllStringSubmatchIndex(text, -1)
	var found []paramHit
	for _, m := range paramMatches {
		attrs := text[m[4]:m[5]]
		val := strings.TrimSpace(text[m[6]:m[7]])
		attrMatch := leakNameAttrRe.FindStringSubmatch(attrs)
		if len(attrMatch) < 2 || attrMatch[1] == "" {
			continue
		}
		found = append(found, paramHit{
			start: m[0],
			name:  attrMatch[1],
			value: val,
			span:  textSpan{start: m[0], end: m[1]},
		})
	}
	if len(found) == 0 {
		if jsonCalls, clean := parseJSONToolCallBlocks(original); len(jsonCalls) > 0 {
			return jsonCalls, clean
		}
		return nil, original
	}

	type tagHit struct {
		start int
		end   int
		full  string
		name  string
		attrs string
	}
	tagMatches := leakTagRe.FindAllStringSubmatchIndex(text, -1)
	tags := make([]tagHit, 0, len(tagMatches))
	for _, tm := range tagMatches {
		tags = append(tags, tagHit{
			start: tm[0],
			end:   tm[1],
			full:  text[tm[0]:tm[1]],
			name:  text[tm[2]:tm[3]],
			attrs: text[tm[4]:tm[5]],
		})
	}

	type callAcc struct {
		name   string
		params map[string]any
		open   int
		hasOp  bool
		spans  []textSpan
	}
	var accs []*callAcc
	for _, p := range found {
		var owner *tagHit
		for i := range tags {
			t := &tags[i]
			if t.start >= p.start {
				break
			}
			if strings.HasPrefix(strings.TrimLeft(t.full, " \t\r\n"), "</") {
				continue
			}
			tname := strings.ToLower(t.name)
			if leakWrapperTags[tname] || leakParamTags[tname] {
				continue
			}
			owner = t
		}
		var name string
		if owner != nil {
			if attr := leakNameAttrRe.FindStringSubmatch(owner.attrs); len(attr) >= 2 && attr[1] != "" {
				name = strings.TrimSpace(attr[1])
			} else {
				name = strings.TrimSpace(owner.name)
			}
		}
		if name == "" {
			continue
		}
		openPos := -1
		hasOp := false
		if owner != nil {
			openPos = owner.start
			hasOp = true
		}
		if len(accs) > 0 && accs[len(accs)-1].hasOp == hasOp && accs[len(accs)-1].open == openPos {
			last := accs[len(accs)-1]
			last.params[p.name] = p.value
			last.spans = append(last.spans, p.span)
		} else {
			accs = append(accs, &callAcc{
				name:   name,
				params: map[string]any{p.name: p.value},
				open:   openPos,
				hasOp:  hasOp,
				spans:  []textSpan{p.span},
			})
		}
	}
	if len(accs) == 0 {
		return nil, original
	}

	regions := make([]textSpan, 0, len(accs))
	for _, c := range accs {
		first := c.open
		if !c.hasOp {
			first = c.spans[0].start
			for _, sp := range c.spans[1:] {
				if sp.start < first {
					first = sp.start
				}
			}
		}
		last := c.spans[0].end
		for _, sp := range c.spans[1:] {
			if sp.end > last {
				last = sp.end
			}
		}
		for {
			nxt := last
			for nxt < len(text) && (text[nxt] == ' ' || text[nxt] == '\t' || text[nxt] == '\r' || text[nxt] == '\n') {
				nxt++
			}
			loc := leakTagRe.FindStringIndex(text[nxt:])
			if loc == nil || loc[0] != 0 {
				break
			}
			matched := text[nxt : nxt+loc[1]]
			if !strings.HasPrefix(strings.TrimLeft(matched, " \t\r\n"), "</") {
				break
			}
			last = nxt + loc[1]
		}
		regions = append(regions, textSpan{start: first, end: last})
	}

	clean := stripSpans(text, regions)
	var leftover []textSpan
	for _, tm := range leakTagRe.FindAllStringSubmatchIndex(clean, -1) {
		full := clean[tm[0]:tm[1]]
		tname := strings.ToLower(clean[tm[2]:tm[3]])
		if strings.Contains(strings.ToUpper(normalizeDSMLBars(full)), "DSML") || leakWrapperTags[tname] {
			leftover = append(leftover, textSpan{start: tm[0], end: tm[1]})
		}
	}
	clean = stripSpans(clean, leftover)

	calls := make([]ParsedToolCall, len(accs))
	for i, c := range accs {
		argsBytes, _ := marshalCompact(c.params)
		calls[i] = ParsedToolCall{
			ID:        newCallID(),
			Name:      c.name,
			Arguments: string(argsBytes),
		}
	}
	return calls, clean
}

// RepairLeakedToolCalls moves leaked printed tool calls out of message["content"]
// and into message["tool_calls"] when no structured tool_calls exist yet.
func RepairLeakedToolCalls(message map[string]any) bool {
	if message == nil {
		return false
	}
	if existing, ok := message["tool_calls"].([]any); ok && len(existing) > 0 {
		return false
	}
	content, ok := message["content"].(string)
	if !ok || !strings.Contains(content, "<") {
		return false
	}
	calls, clean := ParseLeakedToolCalls(content)
	if len(calls) == 0 {
		calls, clean = ParseDSMLToolCalls(content)
	}
	if len(calls) == 0 {
		return false
	}
	message["content"] = clean
	tcs := make([]any, len(calls))
	for i, c := range calls {
		tcs[i] = map[string]any{
			"id":   c.ID,
			"type": "function",
			"function": map[string]any{
				"name":      c.Name,
				"arguments": c.Arguments,
			},
		}
	}
	message["tool_calls"] = tcs
	return true
}

func couldBeLeakedCall(tail string) bool {
	low := strings.ToLower(normalizeDSMLBars(tail))
	if loc := leakTagRe.FindStringIndex(low); loc != nil && loc[0] == 0 {
		m := low[:loc[1]]
		for _, p := range leakTagPrefixes {
			if strings.HasPrefix(m, p) {
				return true
			}
		}
	}
	if len(low) > 96 || strings.Contains(low, ">") {
		return false
	}
	for _, p := range leakTagPrefixes {
		if strings.HasPrefix(p, low) || strings.HasPrefix(low, p) {
			return true
		}
	}
	return false
}

func splitAtCallClose(text string) (prefix string, rest string, ok bool) {
	matches := leakCloseRe.FindAllStringSubmatchIndex(text, -1)
	for _, m := range matches {
		name := strings.ToLower(text[m[2]:m[3]])
		if !callCloseTags[name] {
			continue
		}
		end := m[1]
		for {
			nxt := end
			for nxt < len(text) && (text[nxt] == ' ' || text[nxt] == '\t' || text[nxt] == '\r' || text[nxt] == '\n') {
				nxt++
			}
			closing := leakCloseRe.FindStringIndex(text[nxt:])
			if closing == nil || closing[0] != 0 {
				break
			}
			end = nxt + closing[1]
		}
		return text[:end], text[end:], true
	}
	return "", text, false
}

func firstCallCandidate(text string) int {
	for i := 0; i < len(text); i++ {
		if text[i] == '<' && couldBeLeakedCall(text[i:]) {
			return i
		}
	}
	return -1
}

// LeakedToolCallFilter holds back only text that may grow into a leaked XML/DSML
// tool call, releasing ordinary prose immediately without buffering.
type LeakedToolCallFilter struct {
	buf string
}

const leakFilterMaxHold = 262144

// NewLeakedToolCallFilter creates a fresh streaming leaked tool-call filter.
func NewLeakedToolCallFilter() *LeakedToolCallFilter {
	return &LeakedToolCallFilter{}
}

func (f *LeakedToolCallFilter) releaseAll() []FilterAction {
	if f.buf == "" {
		return nil
	}
	out := f.buf
	f.buf = ""
	return []FilterAction{{Text: out}}
}

// Feed appends streamed content text and returns immediately releasable prose
// and/or complete recovered tool-call blocks.
func (f *LeakedToolCallFilter) Feed(text string) []FilterAction {
	if text == "" {
		return nil
	}
	f.buf += text
	idx := firstCallCandidate(f.buf)
	if idx < 0 {
		return f.releaseAll()
	}
	var out []FilterAction
	if idx > 0 {
		out = append(out, FilterAction{Text: f.buf[:idx]})
		f.buf = f.buf[idx:]
	}
	if len(f.buf) > leakFilterMaxHold {
		out = append(out, f.releaseAll()...)
		return out
	}
	for {
		prefix, rest, ok := splitAtCallClose(f.buf)
		if !ok {
			return out
		}
		calls, clean := ParseLeakedToolCalls(prefix)
		if len(calls) == 0 {
			calls, clean = ParseDSMLToolCalls(prefix)
		}
		if len(calls) == 0 {
			return out
		}
		f.buf = rest
		out = append(out, FilterAction{IsCalls: true, Calls: calls})
		if clean != "" {
			out = append(out, FilterAction{Text: clean})
		}
		nextIdx := firstCallCandidate(f.buf)
		if nextIdx < 0 {
			out = append(out, f.releaseAll()...)
			return out
		}
		if nextIdx > 0 {
			out = append(out, FilterAction{Text: f.buf[:nextIdx]})
			f.buf = f.buf[nextIdx:]
		}
	}
}

// Flush parses any remaining buffered text at EOF.
func (f *LeakedToolCallFilter) Flush() []FilterAction {
	if f.buf == "" {
		return nil
	}
	buf := f.buf
	f.buf = ""
	calls, clean := ParseLeakedToolCalls(buf)
	if len(calls) == 0 {
		calls, clean = ParseDSMLToolCalls(buf)
	}
	if len(calls) == 0 {
		return []FilterAction{{Text: buf}}
	}
	var out []FilterAction
	if clean != "" {
		out = append(out, FilterAction{Text: clean})
	}
	out = append(out, FilterAction{IsCalls: true, Calls: calls})
	return out
}

func stripDataPrefix(line string) string {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, ":") {
		return ""
	}
	for strings.HasPrefix(line, "data:") {
		line = strings.TrimSpace(line[5:])
	}
	if line == "" || strings.HasPrefix(line, ":") {
		return ""
	}
	return line
}

func chatChunkJSON(model string, delta map[string]any, finish any, chunkID string) []byte {
	if chunkID == "" {
		chunkID = newStreamChunkID()
	}
	obj := map[string]any{
		"id":      chunkID,
		"object":  "chat.completion.chunk",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{
			map[string]any{
				"index":         0,
				"delta":         delta,
				"finish_reason": finish,
			},
		},
	}
	b, _ := EncodeCompactJSON(obj, false)
	return b
}

func chatTextChunkJSON(model, text, chunkID string) []byte {
	return chatChunkJSON(model, map[string]any{"content": text}, nil, chunkID)
}

func chatToolCallChunksJSON(model string, calls []ParsedToolCall, chunkID string) [][]byte {
	out := make([][]byte, 0, len(calls))
	for i, c := range calls {
		out = append(out, chatChunkJSON(model, map[string]any{
			"tool_calls": []any{
				map[string]any{
					"index": i,
					"id":    c.ID,
					"type":  "function",
					"function": map[string]any{
						"name":      c.Name,
						"arguments": c.Arguments,
					},
				},
			},
		}, nil, chunkID))
	}
	return out
}

func chatFinishChunkJSON(model, reason, chunkID string) []byte {
	return chatChunkJSON(model, map[string]any{}, reason, chunkID)
}

func chatUsageChunkJSON(model string, usage map[string]any, chunkID string) []byte {
	uCopy := shallowCopyMap(usage)
	NormalizeUsageCacheAliases(uCopy)
	// v2.4.2 (PR #69): emit an empty-delta choice instead of choices:[] so strict
	// clients that require non-empty choices per SSE frame do not abort the turn.
	obj := map[string]any{
		"id":      chunkID,
		"object":  "chat.completion.chunk",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{
			map[string]any{
				"index":         0,
				"delta":         map[string]any{},
				"finish_reason": nil,
			},
		},
		"usage": uCopy,
	}
	b, _ := EncodeCompactJSON(obj, false)
	return b
}

func chatStreamErrorFrame(message string) []byte {
	return chatStreamErrorObjFrame(map[string]any{
		"message": message,
		"type":    "upstream_error",
		"param":   nil,
		"code":    "upstream_stream_error",
	})
}

func chatStreamErrorObjFrame(errMap map[string]any) []byte {
	obj := map[string]any{"error": errMap}
	b, _ := EncodeCompactJSON(obj, false)
	var out bytes.Buffer
	out.Grow(len(b) + 8)
	out.WriteString("data: ")
	out.Write(b)
	out.WriteString("\n\n")
	return out.Bytes()
}

// extractStreamError detects upstream in-stream error frames inside HTTP 200 SSE payloads:
// both OpenAI-style {"error": {...}} and WorkBuddy bare {"code": 11102/11103/11152, "msg": "..."}
// without choices, normalizing 11102/11103/11152 as invalid_request_error (v2.2.3).
func extractStreamError(obj map[string]any) (map[string]any, string, bool) {
	if obj == nil {
		return nil, "", false
	}
	if errMap, ok := obj["error"].(map[string]any); ok && len(errMap) > 0 {
		msg := strings.TrimSpace(stringFromAny(errMap["message"]))
		if msg == "" {
			msg = strings.TrimSpace(stringFromAny(errMap["msg"]))
		}
		if code, ok := toInt(errMap["code"]); ok && (code == 11102 || code == 11103 || code == 11152) {
			cp := shallowCopyMap(errMap)
			cp["type"] = "invalid_request_error"
			if msg == "" {
				msg = fmt.Sprintf("upstream error %d", code)
				cp["message"] = msg
			}
			return cp, fmt.Sprintf("upstream error %d: %s", code, msg), true
		}
		if msg == "" {
			msg = "upstream stream error"
		}
		return errMap, msg, true
	}
	// Check bare {"code": <non-zero>, "msg": "..."} frames when choices are absent/empty.
	if choices, ok := obj["choices"].([]any); ok && len(choices) > 0 {
		return nil, "", false
	}
	if rawCode, exists := obj["code"]; exists && rawCode != nil {
		if code, ok := toInt(rawCode); ok && code != 0 {
			msg := strings.TrimSpace(stringFromAny(obj["msg"]))
			if msg == "" {
				msg = strings.TrimSpace(stringFromAny(obj["message"]))
			}
			if msg == "" && !IsModelScopedErrorCode(code) {
				return nil, "", false
			}
			if msg == "" {
				msg = fmt.Sprintf("upstream error %d", code)
			}
			errType := "upstream_error"
			if code == 11102 || code == 11103 || code == 11152 {
				errType = "invalid_request_error"
			}
			errMap := map[string]any{
				"message": msg,
				"type":    errType,
				"param":   nil,
				"code":    strconv.Itoa(code),
			}
			return errMap, fmt.Sprintf("upstream error %d: %s", code, msg), true
		}
	}
	return nil, "", false
}

func usageTotalTokens(u map[string]any) int {
	if u == nil {
		return 0
	}
	if v, ok := toInt(u["total_tokens"]); ok {
		return v
	}
	return 0
}

func estimateTokens(text string) int {
	if text == "" {
		return 0
	}
	cjk := 0
	totalRunes := 0
	for _, r := range text {
		totalRunes++
		if (r >= 0x4e00 && r <= 0x9fff) || (r >= 0x3400 && r <= 0x4dbf) || unicode.Is(unicode.Han, r) {
			cjk++
		}
	}
	other := totalRunes - cjk
	otherEst := int(math.Floor(float64(other) / 3.6))
	if otherEst < 1 {
		otherEst = 1
	}
	return cjk + otherEst
}

func isTruncatedArguments(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	var v any
	return json.Unmarshal([]byte(trimmed), &v) != nil
}

type readDeadliner interface {
	SetReadDeadline(t time.Time) error
}

// streamGuard wraps an upstream io.ReadCloser with:
//   - a beforeRead callback (invoked before every blocking Read),
//   - context cancellation unblocking via context.AfterFunc,
//   - per-Read idle timeout via SetReadDeadline (if supported) + time.AfterFunc close.
type streamGuard struct {
	src         io.ReadCloser
	ctx         context.Context
	idleTimeout time.Duration
	beforeRead  func() error

	closeOnce   sync.Once
	stopCtx     func() bool
	timedOut    atomic.Bool
	ctxCanceled atomic.Bool
	writeErr    error
}

func newStreamGuard(ctx context.Context, src io.ReadCloser, idleTimeout time.Duration, beforeRead func() error) *streamGuard {
	if ctx == nil {
		ctx = context.Background()
	}
	g := &streamGuard{
		src:         src,
		ctx:         ctx,
		idleTimeout: idleTimeout,
		beforeRead:  beforeRead,
	}
	g.stopCtx = context.AfterFunc(ctx, func() {
		g.ctxCanceled.Store(true)
		g.closeSrc()
	})
	return g
}

func (g *streamGuard) closeSrc() {
	g.closeOnce.Do(func() {
		if g.src != nil {
			_ = g.src.Close()
		}
	})
}

func (g *streamGuard) cleanup() {
	if g.stopCtx != nil {
		g.stopCtx()
	}
	g.closeSrc()
}

func (g *streamGuard) Read(p []byte) (int, error) {
	if g.beforeRead != nil {
		if err := g.beforeRead(); err != nil {
			g.writeErr = err
			return 0, err
		}
	}
	if err := g.ctx.Err(); err != nil {
		g.ctxCanceled.Store(true)
		return 0, err
	}
	if g.idleTimeout > 0 {
		if dl, ok := g.src.(readDeadliner); ok {
			_ = dl.SetReadDeadline(time.Now().Add(g.idleTimeout))
		}
		timer := time.AfterFunc(g.idleTimeout, func() {
			g.timedOut.Store(true)
			g.closeSrc()
		})
		n, err := g.src.Read(p)
		timer.Stop()
		if err != nil && err != io.EOF {
			if g.timedOut.Load() {
				return n, ErrStreamIdleTimeout
			}
			if g.ctxCanceled.Load() && g.ctx.Err() != nil {
				return n, g.ctx.Err()
			}
		}
		return n, err
	}
	n, err := g.src.Read(p)
	if err != nil && err != io.EOF && g.ctxCanceled.Load() && g.ctx.Err() != nil {
		return n, g.ctx.Err()
	}
	return n, err
}

// StreamChatSSE proxies an upstream SSE stream to an HTTP ResponseWriter using a
// 64 KiB buffered reader and before-read output flushing (zero extra TTFT latency).
// It enforces consistent chatcmpl-wb-* chunk IDs, strips in-band usage to a trailing
// usage frame, filters leaked XML/DSML tool calls, and enforces idleTimeout.
func StreamChatSSE(
	ctx context.Context,
	upstreamBody io.ReadCloser,
	w http.ResponseWriter,
	flusher http.Flusher,
	model string,
	startTime time.Time,
	idleTimeout time.Duration,
) StreamResult {
	var res StreamResult

	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "close")
	h.Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(http.StatusOK)

	streamChunkID := newStreamChunkID()
	leakFilter := NewLeakedToolCallFilter()
	var lastUsage map[string]any
	var streamedText strings.Builder
	var pendingFinish string
	synthesizedCalls := false

	var outBuf bytes.Buffer
	flushOut := func() error {
		if outBuf.Len() == 0 {
			return nil
		}
		_, err := w.Write(outBuf.Bytes())
		outBuf.Reset()
		if err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}

	writeChunk := func(payload []byte) {
		if !res.HasFirst {
			res.FirstMS = time.Since(startTime).Milliseconds()
			res.HasFirst = true
		}
		res.Emitted = true
		outBuf.WriteString("data: ")
		outBuf.Write(payload)
		outBuf.WriteString("\n\n")
	}

	release := func(actions []FilterAction) {
		for _, act := range actions {
			if act.IsCalls {
				synthesizedCalls = true
				for _, payload := range chatToolCallChunksJSON(model, act.Calls, streamChunkID) {
					writeChunk(payload)
				}
			} else if act.Text != "" {
				writeChunk(chatTextChunkJSON(model, act.Text, streamChunkID))
			}
		}
	}

	guard := newStreamGuard(ctx, upstreamBody, idleTimeout, flushOut)
	defer guard.cleanup()

	br := bufio.NewReaderSize(guard, sseReadBufferSize)

	var readErr error
	var upstreamErrObj map[string]any
	var upstreamErrMsg string
	for {
		lineBytes, err := br.ReadBytes('\n')
		if len(lineBytes) > 0 {
			data := stripDataPrefix(string(lineBytes))
			if data == "[DONE]" {
				// Do not emit [DONE] yet; wait for EOF so trailing finish/usage frames run once.
			} else if data != "" {
				maybe, jerr := decodeJSONObject([]byte(data))
				if jerr == nil && maybe != nil {
					if errMap, errMsg, isErr := extractStreamError(maybe); isErr {
						upstreamErrObj = errMap
						upstreamErrMsg = errMsg
						break
					}
					if u, ok := maybe["usage"].(map[string]any); ok && len(u) > 0 {
						if lastUsage == nil || usageTotalTokens(u) >= usageTotalTokens(lastUsage) {
							lastUsage = shallowCopyMap(u)
						}
						delete(maybe, "usage")
					}
					if choices, ok := maybe["choices"].([]any); ok {
						if len(choices) == 0 {
							// v2.4.2: drop upstream empty-choices pure-usage shell frames
							// (non-empty errors were already intercepted above).
							continue
						}
						for _, c := range choices {
							ch, ok := c.(map[string]any)
							if !ok {
								continue
							}
							if delta, ok := ch["delta"].(map[string]any); ok && delta != nil {
								if rc, ok := delta["reasoning_content"].(string); ok && rc != "" {
									streamedText.WriteString(rc)
								}
								if piece, ok := delta["content"].(string); ok && piece != "" {
									streamedText.WriteString(piece)
									delete(delta, "content")
									release(leakFilter.Feed(piece))
								}
							}
							if fr, ok := ch["finish_reason"].(string); ok && fr != "" {
								pendingFinish = fr
								ch["finish_reason"] = nil
							}
						}
					}
					if idStr, ok := maybe["id"].(string); ok && idStr != "" {
						maybe["id"] = streamChunkID
					}
					encoded, encErr := EncodeCompactJSON(maybe, false)
					if encErr == nil {
						if cleaned, keep := CleanChunk(encoded); keep {
							writeChunk(cleaned)
						}
					}
				} else {
					if cleaned, keep := CleanChunk([]byte(data)); keep {
						writeChunk(cleaned)
					}
				}
			}
		}
		if err != nil {
			if err != io.EOF {
				readErr = err
			}
			break
		}
	}

	if upstreamErrObj != nil {
		res.UpstreamErr = errors.New(upstreamErrMsg)
		release(leakFilter.Flush())
		_ = flushOut()
		_, _ = w.Write(chatStreamErrorObjFrame(upstreamErrObj))
		if flusher != nil {
			flusher.Flush()
		}
		res.Usage = lastUsage
		return res
	}

	if readErr != nil {
		if guard.writeErr != nil {
			res.ClientAborted = true
			res.Usage = lastUsage
			return res
		}
		if errors.Is(readErr, context.Canceled) && !guard.timedOut.Load() {
			res.ClientAborted = true
			res.Usage = lastUsage
			return res
		}
		res.UpstreamErr = readErr
		release(leakFilter.Flush())
		_ = flushOut()
		_, _ = w.Write(chatStreamErrorFrame(fmt.Sprintf("upstream stream aborted: %v", readErr)))
		if flusher != nil {
			flusher.Flush()
		}
		res.Usage = lastUsage
		return res
	}

	release(leakFilter.Flush())
	if synthesizedCalls || pendingFinish != "" {
		reason := pendingFinish
		if synthesizedCalls {
			reason = "tool_calls"
		}
		writeChunk(chatFinishChunkJSON(model, reason, streamChunkID))
	}
	if lastUsage != nil {
		writeChunk(chatUsageChunkJSON(model, lastUsage, streamChunkID))
	}
	if err := flushOut(); err != nil {
		res.ClientAborted = true
		res.Usage = lastUsage
		return res
	}
	if !res.Emitted {
		errPayload, _ := EncodeCompactJSON(map[string]any{
			"error": map[string]any{
				"message": "empty upstream stream",
				"type":    "server_error",
			},
		}, false)
		if _, err := w.Write([]byte("data: " + string(errPayload) + "\n\n")); err != nil {
			res.ClientAborted = true
			res.Usage = lastUsage
			return res
		}
	}
	if _, err := w.Write([]byte("data: [DONE]\n\n")); err != nil {
		res.ClientAborted = true
		res.Usage = lastUsage
		return res
	}
	if flusher != nil {
		flusher.Flush()
	}

	if lastUsage == nil || usageTotalTokens(lastUsage) == 0 {
		if full := streamedText.String(); full != "" {
			comp := estimateTokens(full)
			promptEst := comp / 2
			if promptEst < 1 {
				promptEst = 1
			}
			lastUsage = map[string]any{
				"prompt_tokens":             promptEst,
				"completion_tokens":         comp,
				"total_tokens":              promptEst + comp,
				"completion_tokens_details": map[string]any{"reasoning_tokens": 0},
				"prompt_tokens_details":     map[string]any{"cached_tokens": 0},
			}
		}
	} else {
		NormalizeUsageCacheAliases(lastUsage)
	}
	res.Usage = lastUsage
	return res
}

// AggregateChatNonStream collects an upstream SSE stream into a standard
// non-streaming OpenAI `chat.completion` JSON map.
func AggregateChatNonStream(
	ctx context.Context,
	upstreamBody io.ReadCloser,
	model string,
	startTime time.Time,
	idleTimeout time.Duration,
) (map[string]any, StreamResult) {
	var res StreamResult

	guard := newStreamGuard(ctx, upstreamBody, idleTimeout, nil)
	defer guard.cleanup()

	br := bufio.NewReaderSize(guard, sseReadBufferSize)

	var contentBuf strings.Builder
	var reasoningBuf strings.Builder
	finish := "stop"
	respID := ""
	var usage map[string]any
	sawDone := false

	type tcEntry struct {
		id      string
		typ     string
		fnName  string
		fnArgs  string
	}
	toolCallsMap := make(map[int]*tcEntry)

	var readErr error
	for {
		lineBytes, err := br.ReadBytes('\n')
		if len(lineBytes) > 0 {
			data := stripDataPrefix(string(lineBytes))
			if data == "[DONE]" {
				sawDone = true
			} else if data != "" {
				chunk, jerr := decodeJSONObject([]byte(data))
				if jerr == nil && chunk != nil {
					if !res.HasFirst {
						res.FirstMS = time.Since(startTime).Milliseconds()
						res.HasFirst = true
					}
					if _, errMsg, isErr := extractStreamError(chunk); isErr {
						readErr = errors.New(errMsg)
						break
					}
					if idStr, ok := chunk["id"].(string); ok && idStr != "" {
						respID = idStr
					}
					if mStr, ok := chunk["model"].(string); ok && mStr != "" {
						model = mStr
					}
					if u, ok := chunk["usage"].(map[string]any); ok && len(u) > 0 {
						if usage == nil || usageTotalTokens(u) >= usageTotalTokens(usage) {
							usage = shallowCopyMap(u)
						}
					}
					if choices, ok := chunk["choices"].([]any); ok {
						for _, c := range choices {
							choice, ok := c.(map[string]any)
							if !ok {
								continue
							}
							if delta, ok := choice["delta"].(map[string]any); ok && delta != nil {
								if s, ok := delta["content"].(string); ok && s != "" {
									contentBuf.WriteString(s)
								}
								if s, ok := delta["reasoning_content"].(string); ok && s != "" {
									reasoningBuf.WriteString(s)
								}
								if tcs, ok := delta["tool_calls"].([]any); ok {
									for _, rawTC := range tcs {
										tc, ok := rawTC.(map[string]any)
										if !ok {
											continue
										}
										idx, hasIdx := toInt(tc["index"])
										if !hasIdx {
											idx = len(toolCallsMap)
										}
										fn, _ := tc["function"].(map[string]any)
										callID, _ := tc["id"].(string)
										tcType, _ := tc["type"].(string)
										fnName, _ := mapGet(fn, "name").(string)
										fnArgs, _ := mapGet(fn, "arguments").(string)

										entry, exists := toolCallsMap[idx]
										if !exists {
											if callID == "" {
												callID = newCallID()
											}
											if tcType == "" {
												tcType = "function"
											}
											toolCallsMap[idx] = &tcEntry{
												id:     callID,
												typ:    tcType,
												fnName: fnName,
												fnArgs: fnArgs,
											}
										} else {
											if callID != "" {
												entry.id = callID
											}
											if fnName != "" {
												entry.fnName += fnName
											}
											if fnArgs != "" {
												entry.fnArgs += fnArgs
											}
										}
									}
								}
								if fc, ok := delta["function_call"].(map[string]any); ok && fc != nil {
									fcName, _ := fc["name"].(string)
									fcArgs, _ := fc["arguments"].(string)
									if fcName != "" {
										entry, exists := toolCallsMap[0]
										if !exists {
											toolCallsMap[0] = &tcEntry{
												id:     newCallID(),
												typ:    "function",
												fnName: fcName,
												fnArgs: fcArgs,
											}
										} else {
											if entry.fnName == "" {
												entry.fnName = fcName
											}
											if fcArgs != "" {
												entry.fnArgs += fcArgs
											}
										}
									}
								}
							}
							if fr, ok := choice["finish_reason"].(string); ok && fr != "" {
								finish = fr
							}
						}
					}
				}
			}
		}
		if err != nil {
			if err != io.EOF {
				readErr = err
			}
			break
		}
	}

	if readErr != nil {
		if errors.Is(readErr, context.Canceled) && !guard.timedOut.Load() {
			res.ClientAborted = true
		} else {
			res.UpstreamErr = readErr
		}
		res.Usage = usage
		return nil, res
	}

	message := map[string]any{
		"role":    "assistant",
		"content": contentBuf.String(),
	}
	if reasoningBuf.Len() > 0 {
		message["reasoning_content"] = reasoningBuf.String()
	}

	if len(toolCallsMap) == 0 && RepairLeakedToolCalls(message) {
		finish = "tool_calls"
	}

	// Filter out placeholder tool calls with empty function name.
	for k, v := range toolCallsMap {
		if v.fnName == "" {
			delete(toolCallsMap, k)
		}
	}

	// Drop truncated tool calls if stream ended by length or without [DONE].
	if len(toolCallsMap) > 0 && (finish == "length" || !sawDone) {
		for k, v := range toolCallsMap {
			if isTruncatedArguments(v.fnArgs) {
				delete(toolCallsMap, k)
			}
		}
	}

	if len(toolCallsMap) > 0 {
		keys := make([]int, 0, len(toolCallsMap))
		for k := range toolCallsMap {
			keys = append(keys, k)
		}
		sort.Ints(keys)
		ordered := make([]any, 0, len(keys))
		for _, k := range keys {
			e := toolCallsMap[k]
			ordered = append(ordered, map[string]any{
				"id":   e.id,
				"type": e.typ,
				"function": map[string]any{
					"name":      e.fnName,
					"arguments": e.fnArgs,
				},
			})
		}
		message["tool_calls"] = ordered
		if finish == "stop" || finish == "" {
			finish = "tool_calls"
		}
	} else if tcs, ok := message["tool_calls"].([]any); ok && len(tcs) > 0 {
		finish = "tool_calls"
	} else if finish == "tool_calls" {
		finish = "stop"
	}

	if usage == nil || usageTotalTokens(usage) == 0 {
		fullC := contentBuf.String()
		fullR := reasoningBuf.String()
		if fullC != "" || fullR != "" {
			comp := estimateTokens(fullC) + estimateTokens(fullR)
			promptEst := comp / 2
			if promptEst < 1 {
				promptEst = 1
			}
			usage = map[string]any{
				"prompt_tokens":             promptEst,
				"completion_tokens":         comp,
				"total_tokens":              promptEst + comp,
				"completion_tokens_details": map[string]any{"reasoning_tokens": estimateTokens(fullR)},
				"prompt_tokens_details":     map[string]any{"cached_tokens": 0},
			}
		}
	}

	if respID == "" {
		respID = newStreamChunkID()
	}
	out := map[string]any{
		"id":      respID,
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{
			map[string]any{
				"index":         0,
				"message":       message,
				"finish_reason": finish,
			},
		},
	}
	if usage != nil {
		NormalizeUsageCacheAliases(usage)
		out["usage"] = usage
	}

	res.Emitted = true
	res.Usage = usage
	return out, res
}
