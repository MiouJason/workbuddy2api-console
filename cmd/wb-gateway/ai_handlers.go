package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"workbuddy2api-go/internal/account"
	"workbuddy2api-go/internal/config"
	"workbuddy2api-go/internal/identity"
	"workbuddy2api-go/internal/media"
	"workbuddy2api-go/internal/protocol"
	"workbuddy2api-go/internal/upstream"
)

func (g *Gateway) authenticateAI(w http.ResponseWriter, r *http.Request, anthropicErr bool) (*config.Settings, *config.APIKeyEntry, bool) {
	st := g.store.Snapshot()
	suppliedKey := extractBearerOrAPIKey(r)
	if st.AuthRequired() {
		// Also accept a logged-in panel session for dashboard-originated API calls.
		if g.panelAuth != nil && g.panelAuth.IsPanelOK(r) {
			return st, nil, true
		}
		matched, ok := st.MatchAPIKey(suppliedKey)
		if !ok {
			if anthropicErr {
				writeAnthropicError(w, http.StatusUnauthorized, "authentication_error", "invalid or missing API key", 0)
			} else {
				writeOpenAIError(w, http.StatusUnauthorized, "invalid or missing API key", "authentication_error", 0)
			}
			return nil, nil, false
		}
		return st, matched, true
	}
	if suppliedKey != "" {
		if matched, ok := st.MatchAPIKey(suppliedKey); ok {
			return st, matched, true
		}
	}
	return st, nil, true
}

func (g *Gateway) readJSONPayload(w http.ResponseWriter, r *http.Request, maxBytes int64, anthropicErr bool) (map[string]any, []byte, bool) {
	if maxBytes <= 0 {
		maxBytes = config.DefaultMaxPayloadBytes
	}
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		if anthropicErr {
			writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "failed to read request body: "+err.Error(), 0)
		} else {
			writeOpenAIError(w, http.StatusBadRequest, "failed to read request body: "+err.Error(), "invalid_request_error", 0)
		}
		return nil, nil, false
	}
	if int64(len(rawBody)) > maxBytes {
		msg := fmt.Sprintf("payload too large (limit %d bytes)", maxBytes)
		if anthropicErr {
			writeAnthropicError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", msg, 0)
		} else {
			writeOpenAIError(w, http.StatusRequestEntityTooLarge, msg, "invalid_request_error", 0)
		}
		return nil, nil, false
	}
	var payload map[string]any
	dec := json.NewDecoder(bytes.NewReader(rawBody))
	dec.UseNumber()
	if err := dec.Decode(&payload); err != nil || payload == nil {
		if anthropicErr {
			writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "invalid JSON request body", 0)
		} else {
			writeOpenAIError(w, http.StatusBadRequest, "invalid JSON request body", "invalid_request_error", 0)
		}
		return nil, nil, false
	}
	return payload, rawBody, true
}

func (g *Gateway) handleV1Models(w http.ResponseWriter, r *http.Request) {
	st, keyEntry, ok := g.authenticateAI(w, r, false)
	if !ok {
		return
	}
	realm := strings.TrimSpace(r.URL.Query().Get("realm"))
	if realm == "" && keyEntry != nil && keyEntry.Realm != "" && keyEntry.Realm != "all" {
		realm = keyEntry.Realm
	}
	if realm == "" {
		realm = st.DefaultRealm
	}
	if realm == "" {
		realm = "cn"
	}
	var allowed []string
	if keyEntry != nil {
		allowed = keyEntry.Models
	}
	filterByKey := g.readSettingsBool("filter_models_by_key", false)
	g.catalog.HandleV1Models(w, r, realm, allowed, filterByKey)
}

func (g *Gateway) handleCatalogRefresh(w http.ResponseWriter, r *http.Request) {
	if !g.requirePanel(w, r) {
		return
	}
	var body map[string]any
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body)
	st := g.store.Snapshot()
	realm, _ := body["realm"].(string)
	realm = strings.TrimSpace(strings.ToLower(realm))
	if realm == "" {
		realm = st.DefaultRealm
	}
	if realm == "" {
		realm = "cn"
	}
	if realm == "codearts" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "msg": "CodeArts disabled in Go build"})
		return
	}
	count, err := g.refreshCatalogForRealm(r.Context(), realm)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "msg": err.Error(), "realm": realm})
		return
	}
	g.logInfo("catalog", "refreshed %s model catalog: %d models", realm, count)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"realm":  realm,
		"models": count,
		"msg":    fmt.Sprintf("已刷新 %d 个模型", count),
	})
}

func (g *Gateway) refreshCatalogForRealm(ctx context.Context, realm string) (int, error) {
	st := g.store.Snapshot()
	acc := g.pool.PickForSession(realm, "", "", nil, nil, nil, 0)
	if acc == nil {
		return 0, fmt.Errorf("no healthy %s account available to fetch /v3/config", realm)
	}
	defer g.pool.ReleaseSlot(acc.UID)
	snap := acc.Snapshot()
	prod := identity.NormalizeProduct(snap.Product)
	baseURL, defaultDomain := g.upstreamBaseFn(snap.Realm, prod)
	configURL := strings.TrimRight(baseURL, "/") + "/v3/config"
	idHeaders := identity.BuildChatHeaders(identity.ChatHeaderOpts{
		Product:      prod,
		Realm:        snap.Realm,
		UID:          snap.UID,
		Token:        snap.AccessToken,
		Domain:       defaultDomain,
		EnterpriseID: snap.EnterpriseID,
		TenantID:     snap.EnterpriseID,
		PrivateData:  st.IdentityPrivateData,
		DeviceToken:  st.DeviceToken,
		Versions:     st.IdentityVersions,
	})
	upHeaders := make([]upstream.HeaderPair, len(idHeaders))
	for i, h := range idHeaders {
		upHeaders[i] = upstream.HeaderPair{Key: h.Key, Value: h.Value}
	}
	return g.catalog.RefreshFromUpstream(ctx, realm, configURL, func(c context.Context, targetURL string) ([]byte, error) {
		resp, err := g.clients.Do(c, snap.UID, snap.Proxy, http.MethodGet, targetURL, nil, upHeaders, 30*time.Second)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
		if err != nil {
			return nil, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("upstream /v3/config HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw[:min(len(raw), 200)])))
		}
		// Feed the raw /v3/config into media service so /v1/media/models sees live media models too.
		var parsed map[string]any
		if json.Unmarshal(raw, &parsed) == nil && g.mediaSvc != nil {
			g.mediaSvc.SetCatalogCache(realm, parsed)
		}
		return raw, nil
	})
}

func (g *Gateway) handleResponses(w http.ResponseWriter, r *http.Request, pinnedRef string, isCompact bool) {
	st, keyEntry, ok := g.authenticateAI(w, r, false)
	if !ok {
		return
	}
	payload, _, ok := g.readJSONPayload(w, r, st.MaxPayloadBytes, false)
	if !ok {
		return
	}

	chatPayload, meta, err := protocol.ResponsesToChat(payload)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, err.Error(), "invalid_request_error", 0)
		return
	}
	if isCompact {
		chatPayload["stream"] = false
	}

	keyID := ""
	if keyEntry != nil {
		keyID = keyEntry.ID
	}
	explicitRealm := ""
	if keyEntry != nil && keyEntry.Realm != "" && keyEntry.Realm != "all" {
		explicitRealm = keyEntry.Realm
	}
	reqRealm := explicitRealm
	if reqRealm == "" {
		reqRealm = st.DefaultRealm
	}
	if reqRealm == "" {
		reqRealm = "cn"
	}

	requestedModel, _ := chatPayload["model"].(string)
	if requestedModel == "" {
		requestedModel = "hy4-preview"
		chatPayload["model"] = requestedModel
	}
	if keyEntry != nil && len(keyEntry.Models) > 0 && !modelAllowedByKey(keyEntry.Models, requestedModel) {
		writeOpenAIError(w, http.StatusBadRequest,
			fmt.Sprintf("API key %q does not allow model %q", keyEntry.Name, requestedModel),
			"invalid_request_error", 0)
		return
	}

	if keyEntry != nil && keyEntry.ConcurrencyLimit > 0 {
		if !g.acquireKeySlot(keyEntry.ID, keyEntry.ConcurrencyLimit) {
			msg := fmt.Sprintf("Rate limit reached: API key %q reached its concurrency limit (%d in flight)", keyEntry.Name, keyEntry.ConcurrencyLimit)
			g.recordError(requestedModel, http.StatusTooManyRequests, msg, wantStream(chatPayload), 0, "", "", "", reqRealm, keyID)
			writeOpenAIError(w, http.StatusTooManyRequests, msg, "rate_limit_error", time.Now().Unix()+2)
			return
		}
		defer g.releaseKeySlot(keyEntry.ID)
	}

	if !g.acquireChatSlot(r.Context()) {
		msg := fmt.Sprintf("gateway is at its concurrent chat limit (%d in flight); retry shortly", g.maxChatSlots)
		resetAt := time.Now().Unix() + 5
		g.recordError(requestedModel, http.StatusTooManyRequests, msg, wantStream(chatPayload), 0, "", "", "", reqRealm, keyID)
		writeOpenAIErrorCode(w, http.StatusTooManyRequests, msg, "rate_limit_error", "pool_busy", resetAt)
		return
	}
	defer g.releaseChatSlot()

	g.inflight.Add(1)
	defer g.inflight.Add(-1)

	tStart := time.Now()
	isStream := wantStream(chatPayload) && !isCompact

	pMode, pText := g.effectivePromptConfig(st)
	if err := protocol.NormalizeVisionImages(chatPayload, st.ImageFormatPolicy); err != nil {
		g.recordError(requestedModel, http.StatusUnsupportedMediaType, err.Error(), isStream, time.Since(tStart).Milliseconds(), "", "", "", reqRealm, keyID)
		writeOpenAIError(w, http.StatusUnsupportedMediaType, err.Error(), "invalid_request_error", 0)
		return
	}
	chatPayload = protocol.ApplyModelReasoningEffort(chatPayload, st.ModelAliases, toProtocolEffortRules(st.ModelReasoningEfforts))
	upstreamBody, model, effort := protocol.BuildUpstreamBody(chatPayload, st.ModelAliases, pMode, pText)
	msgs, _ := upstreamBody["messages"].([]any)
	fp := protocol.PromptFingerprintOf(msgs)

	sessionKey := protocol.ExtractSessionKey(r.Header, payload)
	var pageSpec *account.PageSpec
	if sessionKey == "" {
		ak, pIdx, pSz, hasPage := protocol.AffinityRoute(msgs, st.AffinityStableKey, g.affMaxMsgs, g.affPageSize)
		sessionKey = ak
		if hasPage {
			pageSpec = &account.PageSpec{Index: pIdx, Size: pSz}
		}
	}

	var allowed map[string]bool
	if keyEntry != nil && len(keyEntry.AllowedAccounts) > 0 {
		allowed = make(map[string]bool, len(keyEntry.AllowedAccounts))
		for _, uid := range keyEntry.AllowedAccounts {
			allowed[uid] = true
		}
	}
	var pinnedAcc *account.Account
	if pinnedRef != "" {
		pinnedAcc = g.findAccountByRef(pinnedRef)
		if pinnedAcc == nil {
			writeOpenAIError(w, http.StatusNotFound, fmt.Sprintf("pinned account %q not found", pinnedRef), "invalid_request_error", 0)
			return
		}
		if allowed != nil && !allowed[pinnedAcc.UID] {
			writeOpenAIError(w, http.StatusForbidden, fmt.Sprintf("pinned account %q is not allowed by this API key", pinnedRef), "invalid_request_error", 0)
			return
		}
		reqRealm = pinnedAcc.RealmValue()
	}

	resp, accSnap, usedRealm, openErr := g.openUpstreamWithFallback(
		r.Context(), st, upstreamBody, model, reqRealm, explicitRealm == "", sessionKey, pageSpec, allowed, pinnedAcc,
	)
	if openErr != nil {
		elapsed := time.Since(tStart).Milliseconds()
		g.recordError(model, openErr.status, openErr.message, isStream, elapsed, openErr.accountUID, openErr.proxySlot, openErr.proxyExit, usedRealm, keyID)
		writeOpenAIErrorCode(w, openErr.status, openErr.message, openErr.errType, openErr.errCode, openErr.resetAt)
		return
	}
	defer func() {
		_ = resp.Body.Close()
		g.pool.ReleaseSlot(accSnap.UID)
	}()

	idleTimeout := time.Duration(st.IdleTimeoutSec) * time.Second
	if idleTimeout <= 0 {
		idleTimeout = time.Duration(config.DefaultIdleTimeoutSec) * time.Second
	}
	egressKey := accSnap.Realm + "|" + accSnap.Proxy
	proxyExit := upstream.EgressExitLabel(accSnap.Proxy)

	if isStream {
		flusher, _ := w.(http.Flusher)
		res := protocol.StreamResponsesSSE(r.Context(), resp.Body, w, flusher, model, meta, tStart, idleTimeout)
		wallMS := time.Since(tStart).Milliseconds()
		outcome := "completed"
		if res.ClientAborted {
			outcome = "client_aborted"
		} else if res.UpstreamErr != nil {
			outcome = "upstream_aborted"
			if st.EgressBackoffEnabled {
				g.egress.NoteTransient(egressKey)
			}
		} else if st.EgressBackoffEnabled && res.Emitted {
			g.egress.NoteSuccess(egressKey)
		}
		g.recordCompleted(model, requestedModel, true, outcome, wallMS, res, fp, accSnap, proxyExit, usedRealm, keyID, effort)
		return
	}

	respObj, res := protocol.AggregateResponsesNonStream(r.Context(), resp.Body, model, meta, tStart, idleTimeout)
	wallMS := time.Since(tStart).Milliseconds()
	if res.UpstreamErr != nil {
		if st.EgressBackoffEnabled {
			g.egress.NoteTransient(egressKey)
		}
		g.recordError(model, http.StatusBadGateway, "upstream stream error: "+res.UpstreamErr.Error(), false, wallMS, accSnap.UID, accSnap.ProxySlot, proxyExit, usedRealm, keyID)
		writeOpenAIError(w, http.StatusBadGateway, "upstream stream error: "+res.UpstreamErr.Error(), "server_error", 0)
		return
	}
	if st.EgressBackoffEnabled {
		g.egress.NoteSuccess(egressKey)
	}
	g.recordCompleted(model, requestedModel, false, "completed", wallMS, res, fp, accSnap, proxyExit, usedRealm, keyID, effort)
	writeJSON(w, http.StatusOK, respObj)
}

func (g *Gateway) handleMessages(w http.ResponseWriter, r *http.Request, pinnedRef string, isCountTokens bool) {
	st, keyEntry, ok := g.authenticateAI(w, r, true)
	if !ok {
		return
	}

	// Respect the panel switch for Anthropic Messages (matching wb_proxy.py fail-closed default).
	if !g.anthropicMessagesEnabled() {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error",
			"Anthropic Messages is disabled by default. Enable it in Settings or set WB_ENABLE_ANTHROPIC_MESSAGES=1.", 0)
		return
	}

	payload, _, ok := g.readJSONPayload(w, r, st.MaxPayloadBytes, true)
	if !ok {
		return
	}

	if isCountTokens {
		n := protocol.CountMessagesTokens(payload)
		writeJSON(w, http.StatusOK, map[string]any{"input_tokens": n})
		return
	}

	chatPayload, err := protocol.MessagesToChat(payload)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error(), 0)
		return
	}

	keyID := ""
	if keyEntry != nil {
		keyID = keyEntry.ID
	}
	explicitRealm := ""
	if keyEntry != nil && keyEntry.Realm != "" && keyEntry.Realm != "all" {
		explicitRealm = keyEntry.Realm
	}
	reqRealm := explicitRealm
	if reqRealm == "" {
		reqRealm = st.DefaultRealm
	}
	if reqRealm == "" {
		reqRealm = "cn"
	}

	requestedModel, _ := chatPayload["model"].(string)
	if requestedModel == "" {
		requestedModel = "hy4-preview"
		chatPayload["model"] = requestedModel
	}
	if keyEntry != nil && len(keyEntry.Models) > 0 && !modelAllowedByKey(keyEntry.Models, requestedModel) {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error",
			fmt.Sprintf("API key %q does not allow model %q", keyEntry.Name, requestedModel), 0)
		return
	}

	if keyEntry != nil && keyEntry.ConcurrencyLimit > 0 {
		if !g.acquireKeySlot(keyEntry.ID, keyEntry.ConcurrencyLimit) {
			msg := fmt.Sprintf("Rate limit reached: API key %q reached its concurrency limit (%d in flight)", keyEntry.Name, keyEntry.ConcurrencyLimit)
			g.recordError(requestedModel, http.StatusTooManyRequests, msg, wantStream(chatPayload), 0, "", "", "", reqRealm, keyID)
			writeAnthropicError(w, http.StatusTooManyRequests, "rate_limit_error", msg, time.Now().Unix()+2)
			return
		}
		defer g.releaseKeySlot(keyEntry.ID)
	}

	if !g.acquireChatSlot(r.Context()) {
		msg := fmt.Sprintf("gateway is at its concurrent chat limit (%d in flight); retry shortly", g.maxChatSlots)
		resetAt := time.Now().Unix() + 5
		g.recordError(requestedModel, http.StatusTooManyRequests, msg, wantStream(chatPayload), 0, "", "", "", reqRealm, keyID)
		writeAnthropicError(w, http.StatusTooManyRequests, "rate_limit_error", msg, resetAt)
		return
	}
	defer g.releaseChatSlot()

	g.inflight.Add(1)
	defer g.inflight.Add(-1)

	tStart := time.Now()
	isStream := wantStream(chatPayload)

	pMode, pText := g.effectivePromptConfig(st)
	if err := protocol.NormalizeVisionImages(chatPayload, st.ImageFormatPolicy); err != nil {
		g.recordError(requestedModel, http.StatusUnsupportedMediaType, err.Error(), isStream, time.Since(tStart).Milliseconds(), "", "", "", reqRealm, keyID)
		writeAnthropicError(w, http.StatusUnsupportedMediaType, "invalid_request_error", err.Error(), 0)
		return
	}
	chatPayload = protocol.ApplyModelReasoningEffort(chatPayload, st.ModelAliases, toProtocolEffortRules(st.ModelReasoningEfforts))
	upstreamBody, model, effort := protocol.BuildUpstreamBody(chatPayload, st.ModelAliases, pMode, pText)
	msgs, _ := upstreamBody["messages"].([]any)
	fp := protocol.PromptFingerprintOf(msgs)

	sessionKey := protocol.ExtractSessionKey(r.Header, payload)
	var pageSpec *account.PageSpec
	if sessionKey == "" {
		ak, pIdx, pSz, hasPage := protocol.AffinityRoute(msgs, st.AffinityStableKey, g.affMaxMsgs, g.affPageSize)
		sessionKey = ak
		if hasPage {
			pageSpec = &account.PageSpec{Index: pIdx, Size: pSz}
		}
	}

	var allowed map[string]bool
	if keyEntry != nil && len(keyEntry.AllowedAccounts) > 0 {
		allowed = make(map[string]bool, len(keyEntry.AllowedAccounts))
		for _, uid := range keyEntry.AllowedAccounts {
			allowed[uid] = true
		}
	}
	var pinnedAcc *account.Account
	if pinnedRef != "" {
		pinnedAcc = g.findAccountByRef(pinnedRef)
		if pinnedAcc == nil {
			writeAnthropicError(w, http.StatusNotFound, "not_found_error", fmt.Sprintf("pinned account %q not found", pinnedRef), 0)
			return
		}
		if allowed != nil && !allowed[pinnedAcc.UID] {
			writeAnthropicError(w, http.StatusForbidden, "permission_error", fmt.Sprintf("pinned account %q is not allowed by this API key", pinnedRef), 0)
			return
		}
		reqRealm = pinnedAcc.RealmValue()
	}

	resp, accSnap, usedRealm, openErr := g.openUpstreamWithFallback(
		r.Context(), st, upstreamBody, model, reqRealm, explicitRealm == "", sessionKey, pageSpec, allowed, pinnedAcc,
	)
	if openErr != nil {
		elapsed := time.Since(tStart).Milliseconds()
		g.recordError(model, openErr.status, openErr.message, isStream, elapsed, openErr.accountUID, openErr.proxySlot, openErr.proxyExit, usedRealm, keyID)
		writeAnthropicError(w, openErr.status, anthropicErrType(openErr.status), openErr.message, openErr.resetAt)
		return
	}
	defer func() {
		_ = resp.Body.Close()
		g.pool.ReleaseSlot(accSnap.UID)
	}()

	idleTimeout := time.Duration(st.IdleTimeoutSec) * time.Second
	if idleTimeout <= 0 {
		idleTimeout = time.Duration(config.DefaultIdleTimeoutSec) * time.Second
	}
	egressKey := accSnap.Realm + "|" + accSnap.Proxy
	proxyExit := upstream.EgressExitLabel(accSnap.Proxy)

	if isStream {
		flusher, _ := w.(http.Flusher)
		res := protocol.StreamMessagesSSE(r.Context(), resp.Body, w, flusher, model, tStart, idleTimeout)
		wallMS := time.Since(tStart).Milliseconds()
		outcome := "completed"
		if res.ClientAborted {
			outcome = "client_aborted"
		} else if res.UpstreamErr != nil {
			outcome = "upstream_aborted"
			if st.EgressBackoffEnabled {
				g.egress.NoteTransient(egressKey)
			}
		} else if st.EgressBackoffEnabled && res.Emitted {
			g.egress.NoteSuccess(egressKey)
		}
		g.recordCompleted(model, requestedModel, true, outcome, wallMS, res, fp, accSnap, proxyExit, usedRealm, keyID, effort)
		return
	}

	msgObj, res := protocol.AggregateMessagesNonStream(r.Context(), resp.Body, model, tStart, idleTimeout)
	wallMS := time.Since(tStart).Milliseconds()
	if res.UpstreamErr != nil {
		if st.EgressBackoffEnabled {
			g.egress.NoteTransient(egressKey)
		}
		g.recordError(model, http.StatusBadGateway, "upstream stream error: "+res.UpstreamErr.Error(), false, wallMS, accSnap.UID, accSnap.ProxySlot, proxyExit, usedRealm, keyID)
		writeAnthropicError(w, http.StatusBadGateway, "api_error", "upstream stream error: "+res.UpstreamErr.Error(), 0)
		return
	}
	if st.EgressBackoffEnabled {
		g.egress.NoteSuccess(egressKey)
	}
	g.recordCompleted(model, requestedModel, false, "completed", wallMS, res, fp, accSnap, proxyExit, usedRealm, keyID, effort)
	writeJSON(w, http.StatusOK, msgObj)
}

func (g *Gateway) handleMediaRoute(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	// Signed video content download links carry ?token=... and don't require Bearer auth.
	isPublicContent := r.Method == http.MethodGet && strings.HasSuffix(path, "/content") && r.URL.Query().Get("token") != ""
	var caller media.CallerInfo
	if !isPublicContent {
		if g.panelAuth != nil && g.panelAuth.IsPanelOK(r) {
			caller.IsPanel = true
		} else {
			_, keyEntry, ok := g.authenticateAI(w, r, false)
			if !ok {
				return
			}
			if keyEntry != nil {
				caller.KeyID = keyEntry.ID
				caller.KeyRealm = keyEntry.Realm
				if len(keyEntry.AllowedAccounts) > 0 {
					caller.AllowedAccounts = make(map[string]bool, len(keyEntry.AllowedAccounts))
					for _, uid := range keyEntry.AllowedAccounts {
						caller.AllowedAccounts[uid] = true
					}
				}
			}
		}
	}
	ctx := media.WithCaller(r.Context(), caller)
	g.mediaSvc.ServeHTTP(w, r.WithContext(ctx))
}

func (g *Gateway) anthropicMessagesEnabled() bool {
	if raw := strings.TrimSpace(os.Getenv("WB_ENABLE_ANTHROPIC_MESSAGES")); raw != "" {
		low := strings.ToLower(raw)
		return low == "1" || low == "true" || low == "yes" || low == "on"
	}
	return g.readSettingsBool("enable_anthropic_messages", false) || g.readSettingsBool("anthropic_messages_enabled", false)
}

func (g *Gateway) readSettingsBool(key string, fallback bool) bool {
	data, err := os.ReadFile(g.accountsDir + "/settings.json")
	if err != nil {
		return fallback
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return fallback
	}
	if b, ok := m[key].(bool); ok {
		return b
	}
	return fallback
}

func (g *Gateway) readSettingsString(key, fallback string) string {
	data, err := os.ReadFile(g.accountsDir + "/settings.json")
	if err != nil {
		return fallback
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return fallback
	}
	if s, ok := m[key].(string); ok && strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	return fallback
}

func anthropicErrType(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case http.StatusServiceUnavailable:
		return "overloaded_error"
	default:
		return "api_error"
	}
}

func writeAnthropicError(w http.ResponseWriter, status int, errType, message string, resetAt int64) {
	if errType == "" {
		errType = anthropicErrType(status)
	}
	if resetAt > 0 {
		retryAfter := resetAt - time.Now().Unix()
		if retryAfter < 1 {
			retryAfter = 1
		}
		w.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfter))
	}
	writeJSON(w, status, map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    errType,
			"message": message,
		},
	})
}

func parsePinnedRoute(path string) (pinnedRef string, subPath string) {
	if strings.HasPrefix(path, "/u/") {
		rest := strings.TrimPrefix(path, "/u/")
		idx := strings.IndexByte(rest, '/')
		if idx > 0 {
			return rest[:idx], rest[idx:]
		}
	}
	return "", path
}

func isMediaPath(path string) bool {
	return path == "/v1/images/generations" || path == "/images/generations" ||
		path == "/v1/images/edits" || path == "/images/edits" ||
		path == "/v1/videos/generations" || path == "/videos/generations" ||
		path == "/v1/videos" || strings.HasPrefix(path, "/v1/videos/") ||
		path == "/v1/media/models" || path == "/v1/media/tasks" || strings.HasPrefix(path, "/v1/media/tasks/")
}

// Keep unused error import avoided.
var _ = errors.Is
