package account

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
)

const (
	RefreshPath             = "/v2/plugin/auth/token/refresh"
	DefaultIntlChatUpstream = "https://www.workbuddy.ai"
	DefaultCNChatUpstream   = "https://copilot.tencent.com"
	DefaultIntlBillingUA    = "WorkBuddy/5.11.7"
	DefaultCNBillingUA      = "WorkBuddy/5.11.3"
	maxRefreshResponseBytes = 1024 * 1024
)

var ErrAccountNotFound = errors.New("account not found")

type refreshFlight struct {
	done chan struct{}
	ok   bool
	err  error
}

type realmRefreshConfig struct {
	chatUpstream string
	origin       string
	domain       string
	billingUA    string
	refreshSrc   string
	acceptLang   string
}

func refreshConfigForRealm(realm string) realmRefreshConfig {
	if realm == "cn" {
		base := DefaultCNChatUpstream
		if env := strings.TrimSpace(os.Getenv("WB_CN_CHAT_UPSTREAM")); env != "" {
			if u, err := url.Parse(env); err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" {
				base = strings.TrimRight(env, "/")
			}
		}
		return realmRefreshConfig{
			chatUpstream: base,
			origin:       "https://www.codebuddy.cn",
			domain:       "copilot.tencent.com",
			billingUA:    DefaultCNBillingUA,
			refreshSrc:   "workbuddy",
			acceptLang:   "zh-CN",
		}
	}
	return realmRefreshConfig{
		chatUpstream: DefaultIntlChatUpstream,
		origin:       "https://www.workbuddy.ai",
		domain:       "www.workbuddy.ai",
		billingUA:    DefaultIntlBillingUA,
		refreshSrc:   "plugin",
		acceptLang:   "en-US",
	}
}

// RefreshToken refreshes an OAuth account's access token with built-in per-UID
// singleflight deduplication so concurrent 401s do not race and burn a rotated
// refresh token. Updates the account in memory and atomically persists
// accessToken/refreshToken/expiresAt while preserving all unknown JSON fields.
func (p *Pool) RefreshToken(
	ctx context.Context,
	uid string,
	doer func(req *http.Request, proxyURL string) (*http.Response, error),
) (bool, error) {
	if uid == "" {
		return false, ErrAccountNotFound
	}

	p.refreshMu.Lock()
	if flight, inFlight := p.refreshFlights[uid]; inFlight {
		p.refreshMu.Unlock()
		select {
		case <-flight.done:
			return flight.ok, flight.err
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	flight := &refreshFlight{done: make(chan struct{})}
	p.refreshFlights[uid] = flight
	p.refreshMu.Unlock()

	ok, err := p.doRefreshToken(ctx, uid, doer)

	flight.ok = ok
	flight.err = err
	close(flight.done)

	p.refreshMu.Lock()
	delete(p.refreshFlights, uid)
	p.refreshMu.Unlock()

	return ok, err
}

func (p *Pool) doRefreshToken(
	ctx context.Context,
	uid string,
	doer func(req *http.Request, proxyURL string) (*http.Response, error),
) (bool, error) {
	acc := p.Get(uid)
	if acc == nil {
		return false, ErrAccountNotFound
	}

	acc.mu.Lock()
	if acc.isAPIKeyLocked() {
		acc.mu.Unlock()
		return false, nil
	}
	refreshTok := acc.RefreshToken
	if refreshTok == "" {
		acc.TokenExpired = true
		acc.LastError = "no refresh token; sign in again"
		acc.LastErrorDetail = ""
		acc.mu.Unlock()
		return false, nil
	}
	realm := acc.Realm
	domain := acc.Domain
	enterpriseID := acc.EnterpriseID
	proxyURL := acc.Proxy
	acc.mu.Unlock()

	cfg := refreshConfigForRealm(realm)
	if domain == "" {
		domain = cfg.domain
	}
	reqURL := strings.TrimRight(cfg.chatUpstream, "/") + RefreshPath

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, bytes.NewReader([]byte("{}")))
	if err != nil {
		return false, err
	}
	req.ContentLength = 2
	// Exact header casing matching wb_accounts.py lines 2144-2159.
	req.Header["Content-Type"] = []string{"application/json"}
	req.Header["Accept"] = []string{"application/json, text/plain, */*"}
	req.Header["X-Requested-With"] = []string{"XMLHttpRequest"}
	req.Header["User-Agent"] = []string{cfg.billingUA}
	req.Header["Origin"] = []string{cfg.origin}
	req.Header["Referer"] = []string{cfg.origin + "/"}
	req.Header["X-Refresh-Token"] = []string{refreshTok}
	req.Header["X-Auth-Refresh-Source"] = []string{cfg.refreshSrc}
	req.Header["X-User-Id"] = []string{uid}
	req.Header["X-Domain"] = []string{domain}
	req.Header["X-CodeBuddy-Request"] = []string{"1"}
	req.Header["Accept-Language"] = []string{cfg.acceptLang}
	if enterpriseID != "" {
		req.Header["X-Enterprise-Id"] = []string{enterpriseID}
	}

	if doer == nil {
		return false, fmt.Errorf("refresh requires an isolated per-account HTTP doer")
	}
	resp, err := doer(req, proxyURL)
	if err != nil {
		errMsg := err.Error()
		acc.mu.Lock()
		if isAuthFailureText(errMsg) {
			acc.TokenExpired = true
			acc.LastError = "登录已过期 (HTTP 401)，请重新登录"
		} else {
			acc.LastError = truncateStr("refresh failed: "+errMsg, 200)
		}
		acc.LastErrorDetail = ""
		acc.mu.Unlock()
		return false, err
	}
	defer resp.Body.Close()

	bodyBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, maxRefreshResponseBytes))
	if readErr != nil {
		acc.mu.Lock()
		acc.LastError = truncateStr("refresh read failed: "+readErr.Error(), 200)
		acc.mu.Unlock()
		return false, readErr
	}

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		bodyStr := strings.TrimSpace(string(bodyBytes))
		errMsg := fmt.Sprintf("HTTP %d: %s", resp.StatusCode, bodyStr)
		revoked := isPermanentRevoked(bodyStr)
		now := p.nowEpoch()
		var persistPath string
		acc.mu.Lock()
		authErr := resp.StatusCode == http.StatusUnauthorized || isAuthFailureText(errMsg)
		detailTrunc := truncateStr(bodyStr, 2000)
		if revoked {
			acc.TokenExpired = true
			acc.Enabled = false
			acc.TasksEnabled = false
			acc.LastError = "凭证已撤销 (12153)，已自动停用隔离"
			acc.LastAuthError = acc.LastError
			acc.LastAuthErrorAt = now
			persistPath = acc.Path
		} else if authErr {
			acc.TokenExpired = true
			acc.LastError = "登录已过期 (HTTP 401)，请重新登录"
			acc.LastAuthError = acc.LastError
			acc.LastAuthErrorAt = now
			persistPath = acc.Path
		} else {
			acc.LastError = truncateStr("refresh failed: "+errMsg, 200)
		}
		acc.LastErrorDetail = detailTrunc
		lastAuthCopy := acc.LastAuthError
		acc.mu.Unlock()
		if (revoked || authErr) && persistPath != "" {
			_ = acc.patchDiskJSON(persistPath, func(raw map[string]any) {
				raw["lastAuthError"] = lastAuthCopy
				raw["lastAuthErrorAt"] = now
				raw["lastErrorDetail"] = detailTrunc
				if revoked {
					raw["enabled"] = false
					raw["tasksEnabled"] = false
					raw["tokenExpired"] = true
					raw["revokedAt"] = now
					raw["revokedReason"] = "12153 refresh token revoked"
				}
			})
		}
		return false, fmt.Errorf("token refresh %s", truncateStr(errMsg, 300))
	}

	dec := json.NewDecoder(bytes.NewReader(bodyBytes))
	dec.UseNumber()
	var payload map[string]any
	if err := dec.Decode(&payload); err != nil {
		acc.mu.Lock()
		acc.LastError = truncateStr("refresh invalid JSON: "+err.Error(), 200)
		acc.mu.Unlock()
		return false, err
	}

	dataObj, _ := payload["data"].(map[string]any)
	if dataObj != nil {
		if inner, ok := dataObj["data"].(map[string]any); ok && len(inner) > 0 {
			dataObj = inner
		}
	}

	newAccess := ""
	newRefresh := ""
	var newExpiresAt float64
	if dataObj != nil {
		newAccess = strings.TrimSpace(strField(dataObj, "accessToken"))
		newRefresh = strings.TrimSpace(strField(dataObj, "refreshToken"))
		newExpiresAt = normalizeEpoch(dataObj["expiresAt"])
	}

	if newAccess == "" {
		msg := strField(payload, "msg")
		acc.mu.Lock()
		acc.TokenExpired = true
		acc.LastError = truncateStr(fmt.Sprintf("refresh returned no token (%s)", msg), 200)
		acc.LastErrorDetail = truncateStr(string(bodyBytes), 2000)
		acc.mu.Unlock()
		return false, nil
	}

	if jwtExpVal := jwtExp(newAccess); jwtExpVal > 0 {
		newExpiresAt = jwtExpVal
	}

	acc.mu.Lock()
	acc.AccessToken = newAccess
	if newRefresh != "" {
		acc.RefreshToken = newRefresh
	}
	if newExpiresAt > 0 {
		acc.ExpiresAt = newExpiresAt
	}
	finalRefresh := acc.RefreshToken
	finalExpiresAt := acc.ExpiresAt
	persistPath := acc.Path
	acc.TokenExpired = false
	acc.LastError = ""
	acc.LastErrorDetail = ""
	acc.LastAuthError = ""
	acc.LastAuthErrorAt = 0
	acc.CooldownUntil = 0
	acc.mu.Unlock()

	if persistPath != "" {
		if err := acc.patchDiskJSON(persistPath, func(raw map[string]any) {
			raw["accessToken"] = newAccess
			raw["refreshToken"] = finalRefresh
			raw["expiresAt"] = int64(finalExpiresAt)
			delete(raw, "tokenExpired")
			delete(raw, "revokedAt")
			delete(raw, "revokedReason")
			delete(raw, "lastAuthError")
			delete(raw, "lastAuthErrorAt")
			delete(raw, "lastErrorDetail")
		}); err != nil {
			return true, err
		}
	}

	return true, nil
}

func isPermanentRevoked(detail string) bool {
	low := strings.ToLower(detail)
	return strings.Contains(low, "12153") ||
		strings.Contains(low, "refresh token revoked") ||
		strings.Contains(low, "invalid_grant")
}

func isAuthFailureText(msg string) bool {
	low := strings.ToLower(msg)
	// Avoid false-positive auth failures when a non-401 error body contains "401"
	// inside a UUID requestId or code 14018 balance-exhausted payload (v2.2.4 PR #34).
	if strings.Contains(low, "14018") {
		return false
	}
	return strings.Contains(low, "http 401") ||
		strings.Contains(low, "unauthorized") ||
		strings.Contains(low, "invalid_token") ||
		strings.Contains(low, "invalid token") ||
		strings.Contains(low, "token expired") ||
		strings.Contains(low, "invalid_grant") ||
		strings.Contains(low, "refresh token revoked")
}
