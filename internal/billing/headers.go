package billing

import (
	"strings"
	"time"

	"workbuddy2api-go/internal/account"
	"workbuddy2api-go/internal/identity"
	"workbuddy2api-go/internal/upstream"
)

const (
	BillingBaseCN   = "https://www.codebuddy.cn"
	BillingBaseIntl = "https://www.workbuddy.ai"
	WebOriginCN     = "https://www.workbuddy.cn"
	WebOriginIntl   = "https://www.workbuddy.ai"

	WebUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
		"(KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36"
)

// BuildBillingHeaders constructs outbound billing/check-in headers matching
// wb_accounts.Account.headers(purpose="billing") (lines 1997-2029) verbatim,
// preserving exact wire-case header names and per-account device fingerprints.
func BuildBillingHeaders(snap account.AccountSnapshot, deviceToken string, versions map[string]string) []upstream.HeaderPair {
	realm := normalizeRealm(snap.Realm)
	origin := identity.RealmOrigin(realm)
	domain := strings.TrimSpace(snap.Domain)
	if domain == "" {
		if realm == "cn" {
			domain = "copilot.tencent.com"
		} else {
			domain = "www.workbuddy.ai"
		}
	}
	acceptLang := "en-US"
	if realm != "intl" {
		acceptLang = "zh-CN"
	}

	headers := make([]upstream.HeaderPair, 0, 20)
	headers = append(headers,
		upstream.HeaderPair{Key: "Content-Type", Value: "application/json"},
		upstream.HeaderPair{Key: "Accept", Value: "application/json, text/plain, */*"},
		upstream.HeaderPair{Key: "X-Requested-With", Value: "XMLHttpRequest"},
		upstream.HeaderPair{Key: "User-Agent", Value: identity.RealmBillingUA(realm, versions)},
		upstream.HeaderPair{Key: "Origin", Value: origin},
		upstream.HeaderPair{Key: "Referer", Value: origin + "/"},
		upstream.HeaderPair{Key: "Authorization", Value: "Bearer " + snap.AccessToken},
		upstream.HeaderPair{Key: "X-User-Id", Value: snap.UID},
		upstream.HeaderPair{Key: "X-Domain", Value: domain},
		upstream.HeaderPair{Key: "X-CodeBuddy-Request", Value: "1"},
		upstream.HeaderPair{Key: "Accept-Language", Value: acceptLang},
		upstream.HeaderPair{Key: "X-Request-ID", Value: identity.GenerateRequestID()},
		upstream.HeaderPair{Key: "X-Machine-ID", Value: identity.DeriveID(snap.UID, "machine")},
		upstream.HeaderPair{Key: "X-Session-ID", Value: identity.SessionID(snap.UID)},
	)

	if snap.IsAPIKey || isAPIKeyToken(snap.AccessToken) {
		headers = append(headers, upstream.HeaderPair{Key: "X-API-Key", Value: snap.AccessToken})
	}

	if ent := strings.TrimSpace(snap.EnterpriseID); ent != "" {
		headers = append(headers,
			upstream.HeaderPair{Key: "X-Enterprise-Id", Value: ent},
			upstream.HeaderPair{Key: "X-Tenant-Id", Value: ent},
		)
	} else {
		headers = append(headers, upstream.HeaderPair{Key: "X-No-Enterprise-Id", Value: "1"})
	}

	for _, ch := range identity.DesktopClientHeaders(realm, versions) {
		headers = SetHeader(headers, ch.Key, ch.Value)
	}

	if realm == "cn" {
		headers = append(headers, upstream.HeaderPair{Key: "X-Product", Value: "SaaS"})
	}

	// X-Device-Token is only sent for CN non-CLI accounts (#448: international
	// clients never carry this header, and sending it would correlate accounts).
	if realm == "cn" && identity.NormalizeProduct(snap.Product) != identity.ProductCLI {
		if dt := strings.TrimSpace(deviceToken); dt != "" {
			headers = append(headers, upstream.HeaderPair{Key: "X-Device-Token", Value: dt})
		}
	}

	return headers
}

// BuildLoginHeaders builds the exact headers for OAuth state/token/account
// endpoints matching wb_accounts.AccountPool._start_login / poll_login.
func BuildLoginHeaders(realm string, versions map[string]string) []upstream.HeaderPair {
	r := normalizeRealm(realm)
	origin := identity.RealmOrigin(r)
	return []upstream.HeaderPair{
		{Key: "Content-Type", Value: "application/json"},
		{Key: "Accept", Value: "application/json, text/plain, */*"},
		{Key: "X-Requested-With", Value: "XMLHttpRequest"},
		{Key: "User-Agent", Value: identity.RealmBillingUA(r, versions)},
		{Key: "Origin", Value: origin},
		{Key: "Referer", Value: origin + "/"},
	}
}

// BuildProfileHeaders builds web-console headers for GET /console/account
// matching wb_accounts.fetch_account_profile.
func BuildProfileHeaders(accessToken string) []upstream.HeaderPair {
	return []upstream.HeaderPair{
		{Key: "Authorization", Value: "Bearer " + accessToken},
		{Key: "Accept", Value: "application/json, text/plain, */*"},
		{Key: "x-client-platform", Value: "web"},
		{Key: "Origin", Value: WebOriginCN},
		{Key: "Referer", Value: WebOriginCN + "/profile/account-settings"},
		{Key: "User-Agent", Value: WebUserAgent},
	}
}

// ConvertIdentityHeaders converts identity.HeaderPair slices to upstream.HeaderPair slices.
func ConvertIdentityHeaders(src []identity.HeaderPair) []upstream.HeaderPair {
	out := make([]upstream.HeaderPair, len(src))
	for i, h := range src {
		out[i] = upstream.HeaderPair{Key: h.Key, Value: h.Value}
	}
	return out
}

// SetHeader returns a new header slice with (key, value) replaced in-place or appended.
func SetHeader(pairs []upstream.HeaderPair, key, value string) []upstream.HeaderPair {
	out := make([]upstream.HeaderPair, len(pairs), len(pairs)+1)
	copy(out, pairs)
	for i := range out {
		if out[i].Key == key {
			out[i].Value = value
			return out
		}
	}
	return append(out, upstream.HeaderPair{Key: key, Value: value})
}

// DesktopFingerprint generates the exact desktop event fingerprint matching
// wb_fingerprint.get_desktop_fingerprint(uid, nickname, os_name="win32").
func DesktopFingerprint(uid, nickname string) map[string]any {
	now := time.Now().UnixMilli()
	return map[string]any{
		"timezone":     "Asia/Shanghai",
		"reportDelay":  2000,
		"userId":       uid,
		"username":     nickname,
		"userNickname": nickname,
		"product":      "SaaS",
		"releaseDate":  int64(1789036585355),
		"commit":       "5f9692923c93033111c51ad7b003eb80204a9b75",
		"ideName":      "WorkBuddy",
		"ideType":      "WorkBuddy",
		"ideVersion":   "5.11.3",
		"machineId":    identity.DeriveID(uid, "machine"),
		"sessionId":    identity.SessionID(uid),
		"extName":      "workbuddy-desktop",
		"extVersion":   "5.11.3",
		"os":           "win32",
		"arch":         "x64",
		"osVersion":    "10.0.26220",
		"cpuCores":     20,
		"memorySize":   24,
		"timestamp":    now,
		"presentAt":    now,
	}
}

func normalizeRealm(realm string) string {
	if strings.EqualFold(strings.TrimSpace(realm), "cn") {
		return "cn"
	}
	return "intl"
}

func isAPIKeyToken(token string) bool {
	return strings.HasPrefix(token, "ck_") || strings.HasPrefix(token, "pt_")
}
