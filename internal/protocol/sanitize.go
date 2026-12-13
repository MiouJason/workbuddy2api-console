package protocol

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// NormalizeRoles maps upstream-rejected role names onto accepted ones.
// Specifically, OpenAI's "developer" role is rewritten to "system" on a shallow copy.
func NormalizeRoles(messages []any) []any {
	if len(messages) == 0 {
		if messages == nil {
			return nil
		}
		return []any{}
	}
	out := make([]any, len(messages))
	for i, m := range messages {
		mm, ok := m.(map[string]any)
		if !ok {
			out[i] = m
			continue
		}
		if role, _ := mm["role"].(string); role == "developer" {
			cp := make(map[string]any, len(mm))
			for k, v := range mm {
				cp[k] = v
			}
			cp["role"] = "system"
			out[i] = cp
		} else {
			out[i] = m
		}
	}
	return out
}

// Fast literal fingerprint features (case-sensitive, matching Python SANITIZE_FEATURES).
var sanitizeFeatures = []string{
	"x-anthropic-billing-header",
	"cc_entrypoint=",
	"You are Claude Code",
	"Main branch (",
	"You are a coding agent running in the Codex CLI",
	"github.com/anthropics/",
	"11128",
}

// Identity verb phrases used as a cheap lowercase pre-filter before running the identity regex.
var sanitizeIdentityVerbs = []string{
	"powered by",
	"built on",
	"built by",
	"created by",
	"developed by",
	"made by",
	"trained by",
}

const (
	sanitizeBareHdrLower    = "x-anthropic-billing-header"
	sanitizeOmOJuniorLower  = "sisyphus-junior - focused executor from ohmyopencode"
	sanitizeClaudeCodeLower = "you are claude code,"
	sanitizeTraeCodeLower   = "you are an interactive agent in traecode"
	sanitizeBrandLower      = "harness"
	sanitizeDSHGUILower     = "whose url the runtime context names"
	sanitizeDSHFileRefLower = "are paths the user explicitly referenced"

	sanitizeCodexIntroReplacement      = "You are a helpful AI assistant."
	sanitizeClaudeCodeIntroReplacement = "You are a helpful AI assistant."
	sanitizeTraeCodeIntroReplacement   = "You are an interactive agent"
	sanitizeIdentityReplacement        = "You are a helpful AI assistant."
	sanitizeBrandReplacement           = "DeepSeek"
	sanitizeOmOJuniorReplacement       = "Sisyphus-Junior - Focused executor"
)

var (
	// Codex CLI intro sentence (#743).
	sanitizeCodexIntroRe = regexp.MustCompile(
		`(?i)You are a coding agent running in the Codex CLI(?: tool)?[^.\n]*\.`,
	)

	// Claude Code intro sentence (#733).
	sanitizeClaudeCodeIntroRe = regexp.MustCompile(
		`(?i)You are Claude Code,\s*Anthropic['’]s official CLI(?: tool)? for Claude(?: Code)?\.?`,
	)

	// TraeCode intro phrase (v2.2.3 PR #30).
	sanitizeTraeCodeIntroRe = regexp.MustCompile(
		`(?i)You are an interactive agent in TraeCode`,
	)

	// Anthropic billing header (both full and abbreviated spellings) + cc_*/cch= pairs (v2.0.8 / v2.2.2).
	sanitizeHdrRe      = regexp.MustCompile(`(?i)x-anthropic-billing-(?:header|hdr):[^;\r\n]*;?\s*`)
	sanitizeLooseHdrRe = regexp.MustCompile(`(?im)^x-anthropic-billing-(?:header|hdr):(?:[ \t]*(?:cc_[a-z0-9_]+|cch)=[^\s;\r\n]+;?[ \t]*)+`)
	sanitizeBareHdrRe  = regexp.MustCompile(`(?i)x-anthropic-billing-header`)
	sanitizeKVRe       = regexp.MustCompile(`(?i)\bcc_[a-z0-9_]+=[^\s;\r\n]*;?[ \t]*`)
	sanitizeCCHRe      = regexp.MustCompile(`(?i)\bcch=[0-9a-f]{4,}\b;?[ \t]*`)

	// OhMyOpenCode Sisyphus-Junior fingerprint.
	sanitizeOmOJuniorRe = regexp.MustCompile(
		`(?i)Sisyphus-Junior - Focused executor from OhMyOpenCode`,
	)

	// Prefix of the identity sentence regex (tail sentence boundary is scanned in Go
	// because RE2 does not support lookahead assertions).
	sanitizeIdentityPrefixRe = regexp.MustCompile(
		`(?i)You are\s+(?:an?\s+|the\s+)?(?:[\w.-]+\s+){0,3}?(?:agent|assistant|model|AI|LLM)?[\s,]*(?:powered by|built on|built by|created by|developed by|made by|trained by)`,
	)

	// DSH Web GUI description sentence (#570 / v2.4.1 brand-in-sentence reduction).
	sanitizeDSHGUIRe = regexp.MustCompile(
		`(?i)You are interacting with the user through the DeepSeek[ \t]+Harness[ \t]+Web[ \t]+GUI whose URL the runtime context names\.`,
	)

	// DSH file-reference prompt sentence (#683).
	// Already idempotent without lookahead because "the user" immediately follows "paths ".
	sanitizeDSHFileRefRe = regexp.MustCompile(
		`(?i)(Tokens prefixed with @ are paths )(the user explicitly referenced\.)`,
	)

	// Prose brand phrase reduction (#574): preserves slug/path forms like deepseek-harness.
	sanitizeBrandRe = regexp.MustCompile(`(?i)DeepSeek[ \t]+Harness`)

	// Unicode fold replacer matching Python SANITIZE_REI_FOLD for (?i) parity.
	sanitizeREIFold = strings.NewReplacer(
		"\u0130", "i",
		"\u0131", "i",
		"\u017f", "s",
	)
)

func foldLower(text string) string {
	if strings.Contains(text, "\u0130") || strings.Contains(text, "\u0131") || strings.Contains(text, "\u017f") {
		return strings.ToLower(sanitizeREIFold.Replace(text))
	}
	return strings.ToLower(text)
}

func isNextSpace(s string) bool {
	if s == "" {
		return true
	}
	r, _ := utf8.DecodeRuneInString(s)
	return unicode.IsSpace(r)
}

// findIdentitySentenceEnd finds the end index of the tail `[^\n]*?(?:\.(?=\s|$)|(?=\n|$))`
// starting right after the matched verb phrase.
func findIdentitySentenceEnd(s string, start int) int {
	for i := start; i < len(s); i++ {
		c := s[i]
		if c == '\n' {
			return i
		}
		if c == '.' && (i+1 == len(s) || isNextSpace(s[i+1:])) {
			return i + 1
		}
	}
	return len(s)
}

func replaceIdentitySentences(text, replacement string) string {
	var b strings.Builder
	pos := 0
	replaced := false
	for pos < len(text) {
		loc := sanitizeIdentityPrefixRe.FindStringIndex(text[pos:])
		if loc == nil {
			break
		}
		matchStart := pos + loc[0]
		verbEnd := pos + loc[1]
		matchEnd := findIdentitySentenceEnd(text, verbEnd)
		if !replaced {
			b.Grow(len(text))
			replaced = true
		}
		b.WriteString(text[pos:matchStart])
		b.WriteString(replacement)
		pos = matchEnd
	}
	if !replaced {
		return text
	}
	b.WriteString(text[pos:])
	return b.String()
}

// HasFingerprint performs a fast literal pre-check before invoking regexes,
// matching Python's has_fingerprint(text, identity=..., brand=identity).
func HasFingerprint(text string, identity bool) bool {
	return HasFingerprintWithOpts(text, identity, identity)
}

// HasFingerprintWithOpts allows controlling identity and global brand-word
// matching independently (v2.4.1: brand reduction only on system/developer).
func HasFingerprintWithOpts(text string, identity, brand bool) bool {
	if text == "" {
		return false
	}
	for _, f := range sanitizeFeatures {
		if strings.Contains(text, f) {
			return true
		}
	}
	low := foldLower(text)
	if strings.Contains(low, sanitizeBareHdrLower) ||
		strings.Contains(low, "x-anthropic-billing-hdr:") ||
		strings.Contains(low, sanitizeOmOJuniorLower) {
		return true
	}
	if strings.Contains(low, "cch=") && sanitizeCCHRe.MatchString(text) {
		return true
	}
	if brand && strings.Contains(low, sanitizeBrandLower) && sanitizeBrandRe.MatchString(text) {
		return true
	}
	if !identity {
		return false
	}
	if strings.Contains(low, sanitizeClaudeCodeLower) || strings.Contains(low, sanitizeTraeCodeLower) {
		return true
	}
	if strings.Contains(low, sanitizeDSHGUILower) && sanitizeDSHGUIRe.MatchString(text) {
		return true
	}
	if strings.Contains(low, sanitizeDSHFileRefLower) && sanitizeDSHFileRefRe.MatchString(text) {
		return true
	}
	hasVerb := false
	for _, needle := range sanitizeIdentityVerbs {
		if strings.Contains(low, needle) {
			hasVerb = true
			break
		}
	}
	if !hasVerb {
		return false
	}
	return sanitizeIdentityPrefixRe.MatchString(text)
}

// SanitizeText neutralizes known upstream WAF / client fingerprints in text.
// When identity is false, brand / self-introduction / DSH prompt rewrites are skipped.
func SanitizeText(text string, identity bool) string {
	return SanitizeTextWithOpts(text, identity, identity)
}

// SanitizeTextWithOpts neutralizes known upstream WAF / client fingerprints with
// separate identity and brand controls (v2.4.1).
func SanitizeTextWithOpts(text string, identity, brand bool) string {
	if text == "" || !HasFingerprintWithOpts(text, identity, brand) {
		return text
	}
	text = sanitizeOmOJuniorRe.ReplaceAllString(text, sanitizeOmOJuniorReplacement)
	if identity {
		text = sanitizeClaudeCodeIntroRe.ReplaceAllString(text, sanitizeClaudeCodeIntroReplacement)
		text = sanitizeTraeCodeIntroRe.ReplaceAllString(text, sanitizeTraeCodeIntroReplacement)
		text = sanitizeCodexIntroRe.ReplaceAllString(text, sanitizeCodexIntroReplacement)
		text = replaceIdentitySentences(text, sanitizeIdentityReplacement)
		text = sanitizeDSHGUIRe.ReplaceAllString(text, "You are interacting with the user through the DeepSeek Web GUI whose URL is named in the runtime context.")
		text = sanitizeDSHFileRefRe.ReplaceAllString(text, "${1}that ${2}")
	}
	if brand {
		text = sanitizeBrandRe.ReplaceAllString(text, sanitizeBrandReplacement)
	}
	text = strings.ReplaceAll(text, "11128", "11-128")
	if os.Getenv("WB_SANITIZE_LOOSE_BILLING") == "1" {
		text = sanitizeLooseHdrRe.ReplaceAllString(text, "")
	}
	text = sanitizeHdrRe.ReplaceAllString(text, "")
	lowNow := strings.ToLower(text)
	if strings.Contains(lowNow, "cc_") {
		for {
			next := sanitizeKVRe.ReplaceAllString(text, "")
			if next == text {
				break
			}
			text = next
		}
	}
	if strings.Contains(strings.ToLower(text), "cch=") {
		text = sanitizeCCHRe.ReplaceAllString(text, "")
	}
	text = sanitizeBareHdrRe.ReplaceAllString(text, "x-anthropic-billing-hdr")
	return strings.TrimSpace(text)
}

func sanitizeContent(content any, identity, brand bool) any {
	switch c := content.(type) {
	case string:
		return SanitizeTextWithOpts(c, identity, brand)
	case []any:
		out := make([]any, len(c))
		for i, part := range c {
			pm, ok := part.(map[string]any)
			if !ok {
				out[i] = part
				continue
			}
			typ, _ := pm["type"].(string)
			txt, hasText := pm["text"].(string)
			if typ == "text" && hasText {
				cp := make(map[string]any, len(pm))
				for k, v := range pm {
					cp[k] = v
				}
				cp["text"] = SanitizeTextWithOpts(txt, identity, brand)
				out[i] = cp
			} else {
				out[i] = part
			}
		}
		return out
	default:
		return content
	}
}

// SanitizeTools removes channel/client fingerprints from tools[].function.description
// while preserving literal brand mentions such as "DeepSeek Harness" (v2.4.1).
func SanitizeTools(tools any) any {
	list, ok := tools.([]any)
	if !ok || len(list) == 0 {
		return tools
	}
	out := make([]any, len(list))
	for i, t := range list {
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
		desc, hasDesc := fn["description"].(string)
		if !hasDesc || !HasFingerprintWithOpts(desc, true, false) {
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
		fnCopy["description"] = SanitizeTextWithOpts(desc, true, false)
		item["function"] = fnCopy
		out[i] = item
	}
	return out
}

func sanitizeToolCalls(toolCalls any) any {
	list, ok := toolCalls.([]any)
	if !ok {
		return toolCalls
	}
	out := make([]any, len(list))
	for i, tc := range list {
		tcm, ok := tc.(map[string]any)
		if !ok {
			out[i] = tc
			continue
		}
		item := make(map[string]any, len(tcm))
		for k, v := range tcm {
			item[k] = v
		}
		if fn, ok := item["function"].(map[string]any); ok {
			fnCopy := make(map[string]any, len(fn))
			for k, v := range fn {
				fnCopy[k] = v
			}
			rawArgs, hasArgs := fnCopy["arguments"]
			if !hasArgs || rawArgs == nil {
				fnCopy["arguments"] = "{}"
			} else if s, ok := rawArgs.(string); ok {
				fnCopy["arguments"] = SanitizeText(s, false)
			} else {
				// Upstream Go struct expects a string for function.arguments (code 11101).
				if b, err := marshalCompact(rawArgs); err == nil {
					fnCopy["arguments"] = string(b)
				} else {
					fnCopy["arguments"] = fmt.Sprint(rawArgs)
				}
			}
			item["function"] = fnCopy
		}
		out[i] = item
	}
	return out
}

func preserveRequestContractEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("WB_PRESERVE_REQUEST_CONTRACT")))
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

// SanitizeMessages sanitizes message content across a conversation, matching
// wb_proxy.py sanitize_messages() verbatim:
//   - system / developer / assistant receive full WAF + identity/brand/DSH rewrites
//   - user / tool / function preserve user prose & brand names (identity=false)
//     while still neutralizing hard WAF triggers (11128, x-anthropic-billing-header,
//     cc_*, OhMyOpenCode Sisyphus-Junior), unless WB_PRESERVE_REQUEST_CONTRACT=1
//     for tool/function results.
func SanitizeMessages(messages []any) []any {
	if len(messages) == 0 {
		if messages == nil {
			return nil
		}
		return []any{}
	}
	preserveContract := preserveRequestContractEnabled()
	out := make([]any, 0, len(messages))
	for _, m := range messages {
		mm, ok := m.(map[string]any)
		if !ok {
			out = append(out, m)
			continue
		}
		role, _ := mm["role"].(string)
		preserveToolResult := preserveContract && (role == "tool" || role == "function")
		isSystem := role == "system" || role == "developer"
		identity := isSystem || role == "assistant"
		brand := isSystem
		item := make(map[string]any, len(mm))
		for k, v := range mm {
			item[k] = v
		}
		if content, exists := item["content"]; exists && !preserveToolResult {
			hadText := contentHasNonEmptyText(content)
			cleaned := sanitizeContent(content, identity, brand)
			item["content"] = cleaned
			if isSystem && hadText && contentIsEmptyAfterSanitize(cleaned) {
				continue
			}
		}
		if rc, ok := item["reasoning_content"].(string); ok {
			item["reasoning_content"] = SanitizeText(rc, false)
		}
		if _, hasTC := item["tool_calls"]; hasTC {
			item["tool_calls"] = sanitizeToolCalls(item["tool_calls"])
		}
		out = append(out, item)
	}
	return out
}

// marshalCompact encodes v to compact JSON without HTML escaping.
func marshalCompact(v any) ([]byte, error) {
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	s := buf.String()
	if strings.HasSuffix(s, "\n") {
		s = s[:len(s)-1]
	}
	return []byte(s), nil
}

func contentHasNonEmptyText(content any) bool {
	switch c := content.(type) {
	case string:
		return strings.TrimSpace(c) != ""
	case []any:
		for _, part := range c {
			if pm, ok := part.(map[string]any); ok && pm["type"] == "text" {
				if txt, ok := pm["text"].(string); ok && strings.TrimSpace(txt) != "" {
					return true
				}
			}
		}
	}
	return false
}

func contentIsEmptyAfterSanitize(content any) bool {
	switch c := content.(type) {
	case string:
		return strings.TrimSpace(c) == ""
	case []any:
		for _, part := range c {
			pm, ok := part.(map[string]any)
			if !ok {
				return false
			}
			if pm["type"] != "text" {
				return false
			}
			if txt, ok := pm["text"].(string); ok && strings.TrimSpace(txt) != "" {
				return false
			}
		}
		return true
	}
	return false
}
