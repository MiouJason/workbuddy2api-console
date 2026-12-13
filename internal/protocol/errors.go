package protocol

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

const (
	capLimitCode = 6004
)

var (
	modelScopedErrorCodes = map[int]bool{
		11102: true,
		11103: true,
		11129: true,
		11134: true,
		11150: true,
		11152: true,
		11158: true,
	}

	// Upstream codes indicating exhausted credits/quota on HTTP 429 or 402 (v2.2.4 PR #34).
	balanceExhaustedCodeRe = regexp.MustCompile(`(?i)"code"\s*:\s*"?14018"?`)
	balanceExhaustedWords  = []string{
		"insufficient credit",
		"insufficient balance",
		"out of credit",
		"credit exhausted",
		"积分不足",
		"余额不足",
		"额度耗尽",
	}

	// Upstream channel/content-review codes eligible for 3-stage content rescue (v2.3.3).
	contentRescueCodeRe = regexp.MustCompile(`(?i)"code"\s*:\s*"?(?:11128|11-128)"?`)
	contentRescueWords  = []string{
		"unapproved channel",
		"11128",
		"11-128",
		"client is not supported",
		"unsupported client",
		"非官方渠道",
	}

	softLimitMarkers = []string{
		"usage exceeds frequency limit",
		"too many requests",
		"请求过于频繁",
	}

	softLimitCodes = map[int]bool{
		14003: true,
	}

	accountScopeASCIIRes []*regexp.Regexp
	accountScopeCN       = []string{
		"账号级", "账户级", "该账号", "此账号", "该账户", "此账户",
		"账号限流", "账户限流", "凭证级", "该凭证",
	}

	restricted403CodeRe = regexp.MustCompile(`(?i)"code"\s*:\s*"?11140"?`)
	restriction403Words = []string{
		"unusual activity",
		"account has been restricted",
		"账号存在异常行为",
		"已被限制",
	}

	// Rate-limit reset parsers.
	resetWallClockKeywordRe = regexp.MustCompile(`(?i)(?:reset\s+at|将在)\s*(\d{4}-\d{2}-\d{2}[ T]\d{2}:\d{2}:\d{2})`)
	resetWallClockUTCRe     = regexp.MustCompile(`(\d{4}-\d{2}-\d{2}[ T]\d{2}:\d{2}:\d{2})\s*UTC([+-]\d{1,2})(?::?(\d{2}))?`)
	resetUTCOffsetRe        = regexp.MustCompile(`UTC([+-]\d{1,2})(?::?(\d{2}))?`)
	resetISO8601Re          = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})`)
	resetRelativeSecRe      = regexp.MustCompile(`(?i)\bin\s+(\d+(?:\.\d+)?)\s*(?:s|sec|secs|second|seconds)\b`)
	resetEpochPlainRe       = regexp.MustCompile(`^\d{10}(?:\.\d+)?$|^\d{13}$`)
)

func init() {
	asciiPhrases := []string{
		"account-level", "account level", "account-wide", "account scope",
		"account quota", "account rate limit", "account limit",
		"per account", "per-account", "this account", "your account",
		"the account", "an account",
		"credential-level", "credential level", "credential scope",
		"credential limit", "per credential", "this credential",
		"the credential", "your credential",
	}
	accountScopeASCIIRes = make([]*regexp.Regexp, len(asciiPhrases))
	for i, phrase := range asciiPhrases {
		accountScopeASCIIRes[i] = regexp.MustCompile(`\b` + regexp.QuoteMeta(phrase) + `\b`)
	}
}

// unescapeUnicodeJSON decodes \uXXXX escapes (including surrogate pairs) while
// preserving existing raw UTF-8 bytes intact.
func unescapeUnicodeJSON(s string) string {
	if !strings.Contains(s, `\u`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '\\' && i+6 <= len(s) && s[i+1] == 'u' {
			v, err := strconv.ParseUint(s[i+2:i+6], 16, 16)
			if err == nil {
				r := rune(v)
				if utf16.IsSurrogate(r) && i+12 <= len(s) && s[i+6] == '\\' && s[i+7] == 'u' {
					if v2, err2 := strconv.ParseUint(s[i+8:i+12], 16, 16); err2 == nil {
						r = utf16.DecodeRune(r, rune(v2))
						b.WriteRune(r)
						i += 12
						continue
					}
				}
				b.WriteRune(r)
				i += 6
				continue
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func parseISO8601(s string) (float64, bool) {
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999999-0700",
		"2006-01-02T15:04:05-0700",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return float64(t.UnixNano()) / 1e9, true
		}
	}
	return 0, false
}

func normalizeEpoch(val float64) (float64, bool) {
	if val <= 0 {
		return 0, false
	}
	// Millisecond epoch heuristic (> year 2001 in ms, 1e12).
	if val >= 1e12 {
		val = val / 1000.0
	}
	if val < 1e9 {
		return 0, false
	}
	return val, true
}

func parseUTCOffsetSeconds(text string) int64 {
	m := resetUTCOffsetRe.FindStringSubmatch(text)
	if len(m) < 2 {
		return 0
	}
	hours, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0
	}
	var mins int64
	if len(m) >= 3 && m[2] != "" {
		mins, _ = strconv.ParseInt(m[2], 10, 64)
	}
	if hours >= 0 {
		return hours*3600 + mins*60
	}
	return hours*3600 - mins*60
}

// ParseRateLimitReset extracts a Unix epoch (seconds) reset timestamp from an upstream
// 429 body. Supports wall-clock `reset at YYYY-MM-DD HH:MM:SS [UTC±N]`,
// Chinese `将在 YYYY-MM-DD HH:MM:SS [UTC±N] 重置`, ISO-8601 timestamps,
// numeric epochs (plain or JSON reset_at/resetAt/reset_time/resetTime/reset),
// and relative durations (`in Ns` / `in N seconds`).
func ParseRateLimitReset(detail string) (float64, bool) {
	if strings.TrimSpace(detail) == "" {
		return 0, false
	}
	text := unescapeUnicodeJSON(detail)

	// 1. Check keyword-anchored wall-clock ("reset at ..." / "将在 ...").
	if m := resetWallClockKeywordRe.FindStringSubmatchIndex(text); m != nil {
		stamp := strings.ReplaceAll(text[m[2]:m[3]], "T", " ")
		// Check if immediately followed by ISO timezone (Z or ±HH:MM).
		after := text[m[3]:]
		if len(after) > 0 && (after[0] == 'Z' || after[0] == '+' || after[0] == '-') {
			if iso := resetISO8601Re.FindString(text[m[2]:]); iso != "" {
				if ep, ok := parseISO8601(iso); ok {
					return ep, true
				}
			}
		}
		if t, err := time.Parse("2006-01-02 15:04:05", stamp); err == nil {
			offset := parseUTCOffsetSeconds(text)
			return float64(t.UTC().Unix() - offset), true
		}
	}

	// 2. Fallback: bare "YYYY-MM-DD HH:MM:SS UTC±N".
	if m := resetWallClockUTCRe.FindStringSubmatch(text); len(m) >= 3 {
		stamp := strings.ReplaceAll(m[1], "T", " ")
		if t, err := time.Parse("2006-01-02 15:04:05", stamp); err == nil {
			offset := parseUTCOffsetSeconds(m[0])
			return float64(t.UTC().Unix() - offset), true
		}
	}

	// 3. ISO-8601 timestamp anywhere in body.
	if iso := resetISO8601Re.FindString(text); iso != "" {
		if ep, ok := parseISO8601(iso); ok {
			return ep, true
		}
	}

	// 4. Plain numeric epoch string.
	trimmed := strings.TrimSpace(text)
	if resetEpochPlainRe.MatchString(trimmed) {
		if f, err := strconv.ParseFloat(trimmed, 64); err == nil {
			if ep, ok := normalizeEpoch(f); ok {
				return ep, true
			}
		}
	}

	// 5. JSON payload reset fields.
	if strings.HasPrefix(trimmed, "{") {
		var obj map[string]any
		dec := json.NewDecoder(bytes.NewBufferString(trimmed))
		dec.UseNumber()
		if err := dec.Decode(&obj); err == nil && obj != nil {
			for _, key := range []string{"reset_at", "resetAt", "reset_time", "resetTime", "reset"} {
				v, ok := obj[key]
				if !ok || v == nil {
					continue
				}
				switch x := v.(type) {
				case json.Number:
					if f, err := x.Float64(); err == nil {
						if ep, ok := normalizeEpoch(f); ok {
							return ep, true
						}
					}
				case float64:
					if ep, ok := normalizeEpoch(x); ok {
						return ep, true
					}
				case string:
					if ep, ok := parseISO8601(strings.TrimSpace(x)); ok {
						return ep, true
					}
					if f, err := strconv.ParseFloat(strings.TrimSpace(x), 64); err == nil {
						if ep, ok := normalizeEpoch(f); ok {
							return ep, true
						}
					}
				}
			}
		}
	}

	// 6. Relative duration ("in 30s", "in 45 seconds").
	if m := resetRelativeSecRe.FindStringSubmatch(text); len(m) >= 2 {
		if secs, err := strconv.ParseFloat(m[1], 64); err == nil && secs > 0 {
			return float64(time.Now().UnixNano())/1e9 + secs, true
		}
	}

	return 0, false
}

// UpstreamErrorCode extracts the numeric `code` field from a JSON error body.
func UpstreamErrorCode(detail string) (int, bool) {
	trimmed := strings.TrimSpace(detail)
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return 0, false
	}
	var obj map[string]any
	dec := json.NewDecoder(bytes.NewBufferString(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return 0, false
	}
	raw, ok := obj["code"]
	if !ok || raw == nil {
		return 0, false
	}
	return toInt(raw)
}

// IsModelScopedErrorCode reports whether an upstream error code indicates a model/service
// issue rather than an account/credential fault.
func IsModelScopedErrorCode(code int) bool {
	return modelScopedErrorCodes[code]
}

// RateLimitIsCap reports true only for upstream's quota-cap answer (code 6004).
func RateLimitIsCap(detail string) bool {
	code, ok := UpstreamErrorCode(detail)
	return ok && code == capLimitCode
}

// RateLimitIsSoftShape reports true when a 429 body matches known rate-limit shapes
// ("usage exceeds frequency limit", "too many requests", "请求过于频繁", or code 14003).
func RateLimitIsSoftShape(detail string) bool {
	lowered := strings.ToLower(unescapeUnicodeJSON(detail))
	for _, marker := range softLimitMarkers {
		if strings.Contains(lowered, marker) {
			return true
		}
	}
	if code, ok := UpstreamErrorCode(detail); ok && softLimitCodes[code] {
		return true
	}
	return false
}

func credentialScopePhrase(detail string) string {
	lowered := strings.ToLower(unescapeUnicodeJSON(detail))
	for _, re := range accountScopeASCIIRes {
		if m := re.FindString(lowered); m != "" {
			return m
		}
	}
	for _, phrase := range accountScopeCN {
		if strings.Contains(lowered, phrase) {
			return phrase
		}
	}
	return ""
}

// RateLimitIsAccountLevel reports true only when there is positive evidence that
// a 429 body is credential-scoped and does not name a model reset clock.
func RateLimitIsAccountLevel(detail string, hasReset bool) bool {
	if hasReset {
		return false
	}
	return credentialScopePhrase(detail) != ""
}

// RestrictionIsAccountLevel reports true when a 403 body indicates account-level
// restriction (code 11140 / "账号存在异常行为" / "account has been restricted" / "unusual activity").
func RestrictionIsAccountLevel(detail string) bool {
	if detail == "" {
		return false
	}
	if restricted403CodeRe.MatchString(detail) {
		return true
	}
	lowered := strings.ToLower(unescapeUnicodeJSON(detail))
	for _, marker := range restriction403Words {
		if strings.Contains(lowered, marker) {
			return true
		}
	}
	return false
}

// BalanceIsExhausted reports true when an upstream 429 or 402 body indicates
// credit/balance exhaustion (e.g. code 14018, "积分不足", "insufficient credit")
// so the account is parked until local 04:00 instead of triggering auth or soft-rate backoff (v2.2.4 PR #34).
func BalanceIsExhausted(detail string) bool {
	if detail == "" {
		return false
	}
	if balanceExhaustedCodeRe.MatchString(detail) {
		return true
	}
	lowered := strings.ToLower(unescapeUnicodeJSON(detail))
	for _, marker := range balanceExhaustedWords {
		if strings.Contains(lowered, marker) {
			return true
		}
	}
	return false
}

// IsContentRescueError reports true when an upstream 400/403 body indicates
// content/channel filtering (code 11128 / 11-128 / unapproved channel) eligible
// for 3-stage content rescue without consuming account rotation or cooling the account (v2.3.3).
func IsContentRescueError(statusCode int, detail string) bool {
	if statusCode != 400 && statusCode != 403 {
		return false
	}
	if detail == "" {
		return false
	}
	if RestrictionIsAccountLevel(detail) {
		return false
	}
	if contentRescueCodeRe.MatchString(detail) {
		return true
	}
	lowered := strings.ToLower(unescapeUnicodeJSON(detail))
	for _, marker := range contentRescueWords {
		if strings.Contains(lowered, marker) {
			return true
		}
	}
	return false
}
