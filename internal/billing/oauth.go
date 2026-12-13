package billing

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"workbuddy2api-go/internal/config"
	"workbuddy2api-go/internal/account"
	"workbuddy2api-go/internal/identity"
	"workbuddy2api-go/internal/upstream"
)

const (
	AuthStatePath    = "/v2/plugin/auth/state"
	AuthTokenPath    = "/v2/plugin/auth/token"
	LoginAccountPath = "/v2/plugin/login/account"

	LoginPendingCode = 11217
	LoginTTL         = 600 * time.Second
	LoginSlotAuto    = "auto"
)

type loginSession struct {
	Created   time.Time
	Platform  string
	Realm     string
	ProxySlot string
	ProxyURL  string
	AutoSlot  bool
}

// StartLogin initiates an OAuth device/QR login session (`POST /v2/plugin/auth/state`)
// through upstream.ClientPool and tracks the pending login state.
func (c *Client) StartLogin(ctx context.Context, realm, platform, proxySlot string) (map[string]any, error) {
	r := normalizeRealm(realm)
	plat := strings.TrimSpace(platform)
	if plat == "" {
		plat = "CLI"
	}

	autoSlot := strings.TrimSpace(proxySlot) == LoginSlotAuto
	slotID, proxyURL := c.pickLoginProxy(proxySlot)
	defer func() {
		if autoSlot && slotID != "" {
			c.loginMu.Lock()
			delete(c.reservedSlots, slotID)
			c.loginMu.Unlock()
		}
	}()

	settings := c.Settings()
	chatBase, _ := c.ChatBaseURL(r, identity.ProductDesktop)
	reqURL := fmt.Sprintf("%s%s?platform=%s", chatBase, AuthStatePath, url.QueryEscape(plat))
	hdrs := BuildLoginHeaders(r, settings.IdentityVersions)

	transportKey := "login-start-" + identity.GenerateRequestID()
	status, payload, rawBytes, err := c.DoJSON(ctx, transportKey, proxyURL, http.MethodPost, reqURL, []byte("{}"), hdrs, fallbackHTTPTimeout)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("auth/state HTTP %d: %s", status, truncateString(string(rawBytes), 200))
	}

	data, _ := payload["data"].(map[string]any)
	state := strings.TrimSpace(strFromAny(data["state"]))
	authURL := strings.TrimSpace(strFromAny(data["authUrl"]))
	if state == "" || authURL == "" {
		return nil, fmt.Errorf("auth/state returned no state/authUrl: %s", truncateString(string(rawBytes), 200))
	}

	now := c.now()
	c.loginMu.Lock()
	c.pruneExpiredLoginsLocked(now)
	c.logins[state] = &loginSession{
		Created:   now,
		Platform:  plat,
		Realm:     r,
		ProxySlot: slotID,
		ProxyURL:  proxyURL,
		AutoSlot:  autoSlot,
	}
	c.loginMu.Unlock()

	proxyDisplay := ""
	if strings.TrimSpace(proxyURL) != "" {
		proxyDisplay = upstream.EgressExitLabel(proxyURL)
	}
	return map[string]any{
		"state":     state,
		"authUrl":   authURL,
		"realm":     r,
		"platform":  plat,
		"proxySlot": slotID,
		"proxy":     proxyDisplay,
	}, nil
}

// PollLogin checks OAuth completion (`GET /v2/plugin/auth/token`), fetches the
// profile nickname (`GET /v2/plugin/login/account`), saves the account JSON
// atomically to accounts/<uid>.json, and reloads the pool.
func (c *Client) PollLogin(ctx context.Context, state string) (map[string]any, error) {
	st := strings.TrimSpace(state)
	c.loginMu.Lock()
	info, exists := c.logins[st]
	c.loginMu.Unlock()
	if !exists || info == nil {
		return map[string]any{
			"status":  "unknown",
			"message": "state not recognised - start the login again",
		}, nil
	}

	if c.now().Sub(info.Created) > LoginTTL {
		c.loginMu.Lock()
		delete(c.logins, st)
		c.loginMu.Unlock()
		return map[string]any{
			"status":  "expired",
			"message": "login window expired - start again",
		}, nil
	}

	realm := normalizeRealm(info.Realm)
	proxyURL := info.ProxyURL
	settings := c.Settings()
	chatBase, defaultDomain := c.ChatBaseURL(realm, identity.ProductDesktop)
	tokenURL := fmt.Sprintf("%s%s?state=%s", chatBase, AuthTokenPath, url.QueryEscape(st))
	hdrs := BuildLoginHeaders(realm, settings.IdentityVersions)

	status, payload, _, err := c.DoJSON(ctx, "login-poll-"+st, proxyURL, http.MethodGet, tokenURL, nil, hdrs, fallbackHTTPTimeout)
	if err != nil {
		return map[string]any{
			"status":  "pending",
			"message": fmt.Sprintf("poll error: %v", err),
		}, nil
	}
	if status < 200 || status >= 300 || payload == nil {
		return map[string]any{
			"status":  "pending",
			"message": fmt.Sprintf("poll HTTP %d", status),
		}, nil
	}

	code := intFromAny(payload["code"])
	if code == LoginPendingCode {
		msg := strFromAny(payload["msg"])
		if msg == "" {
			msg = "waiting for browser login"
		}
		return map[string]any{"status": "pending", "message": msg}, nil
	}
	if code != 0 {
		return map[string]any{
			"status":  "error",
			"message": fmt.Sprintf("code=%d msg=%s", code, strFromAny(payload["msg"])),
		}, nil
	}

	data, _ := payload["data"].(map[string]any)
	token := strings.TrimSpace(strFromAny(data["accessToken"]))
	if token == "" {
		return map[string]any{"status": "pending", "message": "waiting for token"}, nil
	}

	uid := jwtUID(token)
	if uid == "" {
		uid = strings.TrimSpace(strFromAny(data["uid"]))
	}
	if uid == "" {
		return map[string]any{
			"status":  "error",
			"message": "accessToken missing subject uid",
		}, errors.New("accessToken missing subject uid")
	}

	slotID := info.ProxySlot
	if info.AutoSlot && c.pool != nil {
		if existing := c.pool.Get(uid); existing != nil && existing.Snapshot().ProxySlot != "" {
			// Preserve existing proxy slot binding on re-login.
			slotID = existing.Snapshot().ProxySlot
		}
	}

	// Best-effort profile nickname fetch via /v2/plugin/login/account using per-account transport.
	nickname := ""
	acctURL := fmt.Sprintf("%s%s?state=%s", chatBase, LoginAccountPath, url.QueryEscape(st))
	acctHdrs := SetHeader(hdrs, "Authorization", "Bearer "+token)
	if stCode, profPayload, _, profErr := c.DoJSON(ctx, uid, proxyURL, http.MethodGet, acctURL, nil, acctHdrs, defaultHTTPTimeout); profErr == nil && stCode >= 200 && stCode < 300 && profPayload != nil {
		if profData, ok := profPayload["data"].(map[string]any); ok {
			nickname = strings.TrimSpace(strFromAny(profData["nickname"]))
		}
	}
	if nickname == "" {
		nickname = shortUID(uid)
	}

	domain := strings.TrimSpace(strFromAny(data["domain"]))
	if domain == "" {
		domain = defaultDomain
	}
	expiresAt := normalizeEpoch(data["expiresAt"])
	if expiresAt == 0 {
		expiresAt = jwtExp(token)
	}

	doc := map[string]any{
		"uid":          uid,
		"nickname":     nickname,
		"domain":       domain,
		"realm":        realm,
		"platform":     info.Platform,
		"accessToken":  token,
		"refreshToken": strings.TrimSpace(strFromAny(data["refreshToken"])),
		"expiresAt":    expiresAt,
		"source":         "oauth",
		"enabled":        true,
		"maxConcurrency": account.DefaultMaxConcurrency,
	}
	if slotID != "" {
		doc["proxySlot"] = slotID
	}

	if c.accountsDir != "" {
		if _, saveErr := c.SaveNewAccountFile(uid, doc); saveErr != nil {
			return map[string]any{
				"status":  "error",
				"message": fmt.Sprintf("save account failed: %v", saveErr),
			}, saveErr
		}
	}
	if c.pool != nil {
		if reloadErr := c.pool.Reload(); reloadErr != nil {
			return map[string]any{
				"status":  "error",
				"message": fmt.Sprintf("reload pool failed: %v", reloadErr),
			}, reloadErr
		}
	}

	c.loginMu.Lock()
	delete(c.logins, st)
	hook := c.onAccountAdd
	c.loginMu.Unlock()

	if hook != nil {
		hook(ctx, uid, realm)
	}

	publicAcct := map[string]any{
		"uid":       uid,
		"nickname":  nickname,
		"realm":     realm,
		"platform":  info.Platform,
		"domain":    domain,
		"enabled":   true,
		"source":    "oauth",
		"expiresAt": expiresAt,
		"proxySlot": slotID,
	}
	return map[string]any{
		"status":  "ok",
		"account": publicAcct,
	}, nil
}

// CancelLogin removes a pending OAuth login state and returns true if found.
func (c *Client) CancelLogin(state string) bool {
	st := strings.TrimSpace(state)
	now := c.now()
	c.loginMu.Lock()
	defer c.loginMu.Unlock()
	c.pruneExpiredLoginsLocked(now)
	if _, ok := c.logins[st]; ok {
		delete(c.logins, st)
		return true
	}
	return false
}

func (c *Client) pruneExpiredLoginsLocked(now time.Time) {
	for k, sess := range c.logins {
		if sess == nil || now.Sub(sess.Created) > LoginTTL {
			delete(c.logins, k)
		}
	}
}

// HandleCallback completes a browser/device OAuth callback for state by
// polling the token endpoint immediately.
func (c *Client) HandleCallback(ctx context.Context, state string) (map[string]any, error) {
	st := strings.TrimSpace(state)
	if st == "" {
		return map[string]any{"status": "error", "message": "missing state"}, errors.New("missing state")
	}
	return c.PollLogin(ctx, st)
}

func (c *Client) pickLoginProxy(proxySlot string) (slotID string, proxyURL string) {
	trimmed := strings.TrimSpace(proxySlot)
	settings := c.Settings()
	if trimmed == "" {
		return "", ""
	}
	if trimmed != LoginSlotAuto {
		return trimmed, settings.ResolveProxy(trimmed, "")
	}

	// Count current bindings + in-flight logins per enabled slot in natural slot
	// order (slot-1, slot-2, ..., slot-N). Pick the first enabled slot with the
	// fewest bindings so slots are filled 1->N in order, then wrap back around
	// from slot-1 for round 2, round 3, etc. instead of falling back to direct.
	counts := make(map[string]int)
	if c.pool != nil {
		for _, acc := range c.pool.ListSnapshot() {
			if s := acc.Snapshot().ProxySlot; s != "" {
				counts[s]++
			}
		}
	}

	now := c.now()
	c.loginMu.Lock()
	defer c.loginMu.Unlock()
	c.pruneExpiredLoginsLocked(now)

	for _, sess := range c.logins {
		if sess.ProxySlot != "" {
			counts[sess.ProxySlot]++
		}
	}
	for s := range c.reservedSlots {
		counts[s]++
	}

	var enabled []config.ProxySlot
	for _, slot := range settings.ProxySlots {
		if slot.Enabled && slot.URL != "" {
			enabled = append(enabled, slot)
		}
	}
	if len(enabled) == 0 {
		return "", ""
	}
	sort.Slice(enabled, func(i, j int) bool { return compareSlotIDs(enabled[i].ID, enabled[j].ID) })

	chosen := enabled[0]
	minCount := counts[chosen.ID]
	for _, slot := range enabled[1:] {
		if cnt := counts[slot.ID]; cnt < minCount {
			minCount = cnt
			chosen = slot
		}
	}
	c.reservedSlots[chosen.ID] = true
	return chosen.ID, config.NormalizeProxyURL(chosen.URL)
}

func compareSlotIDs(a, b string) bool {
	na, oka := parseSlotNumber(a)
	nb, okb := parseSlotNumber(b)
	if oka && okb && na != nb {
		return na < nb
	}
	return a < b
}

func parseSlotNumber(id string) (int, bool) {
	if !strings.HasPrefix(id, "slot-") {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimPrefix(id, "slot-"))
	return n, err == nil
}
