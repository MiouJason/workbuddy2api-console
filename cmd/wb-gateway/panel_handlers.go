package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"workbuddy2api-go/internal/account"
	"workbuddy2api-go/internal/logbus"
	"workbuddy2api-go/internal/usage"
)

func (g *Gateway) requirePanel(w http.ResponseWriter, r *http.Request) bool {
	if g.panelAuth == nil || g.panelAuth.IsPanelOK(r) {
		return true
	}
	writeOpenAIError(w, http.StatusUnauthorized, "panel password required", "authentication_error", 0)
	return false
}

func (g *Gateway) requirePanelOrAPIKey(w http.ResponseWriter, r *http.Request) bool {
	if g.panelAuth != nil && g.panelAuth.IsPanelOK(r) {
		return true
	}
	st := g.store.Snapshot()
	if !st.AuthRequired() {
		return true
	}
	if _, ok := st.MatchAPIKey(extractBearerOrAPIKey(r)); ok {
		return true
	}
	writeOpenAIError(w, http.StatusUnauthorized, "unauthorized", "authentication_error", 0)
	return false
}

func decodeOptionalJSON(r *http.Request) map[string]any {
	out := map[string]any{}
	if r.Body == nil {
		return out
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4*1024*1024))
	if err != nil || len(raw) == 0 {
		return out
	}
	_ = json.Unmarshal(raw, &out)
	return out
}

func queryInt(r *http.Request, key string, fallback int) int {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return v
}

// ---- Usage & Analytics ----

func (g *Gateway) handleUsageRoutes(w http.ResponseWriter, r *http.Request) {
	if !g.requirePanelOrAPIKey(w, r) {
		return
	}
	st := g.store.Snapshot()
	q := r.URL.Query()
	realm := strings.TrimSpace(q.Get("realm"))
	if realm == "" {
		realm = st.DefaultRealm
	}
	rng := strings.TrimSpace(q.Get("range"))
	since := strings.TrimSpace(q.Get("since"))
	until := strings.TrimSpace(q.Get("until"))

	switch r.URL.Path {
	case "/usage":
		if rng != "" || since != "" || until != "" {
			writeJSON(w, http.StatusOK, g.analytics.SnapshotRange(realm, rng, since, until))
			return
		}
		writeJSON(w, http.StatusOK, g.analytics.Snapshot(realm))
	case "/usage/recent":
		page := queryInt(r, "page", 1)
		limit := queryInt(r, "limit", 20)
		query := strings.TrimSpace(q.Get("q"))
		if query == "" {
			query = strings.TrimSpace(q.Get("query"))
		}
		outcome := strings.TrimSpace(q.Get("outcome"))
		writeJSON(w, http.StatusOK, g.analytics.Recent(realm, page, limit, query, outcome))
	case "/usage/analytics":
		if rng == "" {
			rng = "today"
		}
		writeJSON(w, http.StatusOK, g.analytics.Analytics(realm, rng, since, until))
	case "/usage/timeseries":
		if rng == "" {
			rng = "today"
		}
		bucket := queryInt(r, "bucket", 0)
		if bucket > 0 {
			writeJSON(w, http.StatusOK, g.analytics.TimeseriesBucket(realm, rng, since, until, bucket))
			return
		}
		writeJSON(w, http.StatusOK, g.analytics.Timeseries(realm, rng, since, until))
	case "/usage/perf":
		sample := queryInt(r, "sample", 5000)
		writeJSON(w, http.StatusOK, g.analytics.Perf(realm, rng, since, until, sample))
	case "/usage/by-account":
		writeJSON(w, http.StatusOK, g.analytics.ByAccount(realm, rng, since, until))
	case "/usage/remaining":
		writeJSON(w, http.StatusOK, g.analytics.Remaining(realm))
	case "/usage/model-live":
		winSec := int64(queryInt(r, "window", 3600))
		writeJSON(w, http.StatusOK, g.analytics.ModelLiveStats(realm, winSec))
	case "/usage/account-live":
		live := g.analytics.AccountLiveStats(realm)
		st := g.store.Snapshot()
		inflightMap := make(map[string]int64)
		for _, a := range g.pool.ListSnapshot() {
			if inf := a.Inflight.Load(); inf > 0 {
				inflightMap[a.Snapshot().UID] = inf
			}
		}
		live["inflight"] = inflightMap
		live["account_max_concurrent"] = st.AccountMaxConcurrent
		writeJSON(w, http.StatusOK, live)
	case "/usage/inflight":
		// Ultra-lightweight (<0.2ms) live per-account inflight snapshot for fast UI polling (2s).
		st := g.store.Snapshot()
		inflightMap := make(map[string]int64)
		for _, a := range g.pool.ListSnapshot() {
			if inf := a.Inflight.Load(); inf > 0 {
				inflightMap[a.Snapshot().UID] = inf
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":                     true,
			"total_inflight":         g.inflight.Load(),
			"inflight":               inflightMap,
			"account_max_concurrent": st.AccountMaxConcurrent,
		})
	case "/usage/archives":
		writeJSON(w, http.StatusOK, g.usageWriter.ArchiveStatus())
	case "/usage/archive":
		if r.Method != http.MethodPost {
			writeOpenAIError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error", 0)
			return
		}
		if !g.requirePanel(w, r) {
			return
		}
		body := decodeOptionalJSON(r)
		keepDays := usage.DefaultArchiveKeepDays
		if v, ok := body["keep_days"]; ok {
			if n, err := strconv.Atoi(fmt.Sprint(v)); err == nil && n > 0 {
				keepDays = n
			}
		}
		maxMB := int64(250)
		if v, ok := body["max_mb"]; ok {
			if n, err := strconv.ParseInt(fmt.Sprint(v), 10, 64); err == nil && n > 0 {
				maxMB = n
			}
		}
		force, _ := body["force"].(bool)
		res, err := g.usageWriter.Archive(usage.ArchiveOptions{
			KeepDays:    keepDays,
			MaxHotBytes: maxMB * 1024 * 1024,
			Force:       force,
		})
		if err != nil {
			writeOpenAIError(w, http.StatusInternalServerError, err.Error(), "server_error", 0)
			return
		}
		if res.Rotated {
			g.logInfo("usage", "archived %d rows into %v (%.1f MB -> %.1f MB)",
				res.ArchivedRows, res.Months,
				float64(res.BeforeBytes)/(1024*1024), float64(res.AfterBytes)/(1024*1024))
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":     true,
			"result": res,
			"status": g.usageWriter.ArchiveStatus(),
		})
	default:
		writeOpenAIError(w, http.StatusNotFound, "unknown usage route", "invalid_request_error", 0)
	}
}

// ---- Pricing ----

func (g *Gateway) handlePricingRoutes(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/pricing":
		if !g.requirePanelOrAPIKey(w, r) {
			return
		}
		writeJSON(w, http.StatusOK, g.pricer.StatusView())
	case "/pricing/refresh":
		if !g.requirePanel(w, r) {
			return
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := g.pricer.RefreshFromOpenRouter(ctx); err != nil {
				g.logWarn("pricing", "OpenRouter refresh failed: %v", err)
			} else {
				g.logInfo("pricing", "OpenRouter pricing refreshed")
			}
		}()
		st := g.pricer.StatusView()
		st["ok"] = true
		st["msg"] = "已开始抓取 OpenRouter 价格"
		writeJSON(w, http.StatusOK, st)
	case "/pricing/mapping":
		if !g.requirePanel(w, r) {
			return
		}
		body := decodeOptionalJSON(r)
		model, _ := body["model"].(string)
		orID, _ := body["or_id"].(string)
		if orID == "" {
			orID, _ = body["openrouter_id"].(string)
		}
		res, err := g.pricer.SetMappingResult(strings.TrimSpace(model), strings.TrimSpace(orID))
		if err != nil {
			writeOpenAIError(w, http.StatusBadRequest, err.Error(), "invalid_request_error", 0)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}
}

// ---- Account Operational Routes (OAuth, Credits, Test, Refresh, Sync, API Key, Checkin, Daily Chat) ----

func (g *Gateway) handleAccountOps(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path

	// Public OAuth callback URL (browser redirect target).
	if path == "/oauth/callback" {
		state := strings.TrimSpace(r.URL.Query().Get("state"))
		res, err := g.billing.HandleCallback(r.Context(), state)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, res)
		return
	}

	// Read-only account endpoints allow panel or API key; mutating endpoints require panel.
	if r.Method == http.MethodGet {
		if !g.requirePanelOrAPIKey(w, r) {
			return
		}
	} else {
		if !g.requirePanel(w, r) {
			return
		}
	}

	switch path {
	case "/accounts":
		g.accountsCRUD.HandleListAccounts(w, r)
	case "/accounts/set":
		g.accountsCRUD.HandleSetAccount(w, r)
	case "/accounts/set-all":
		g.accountsCRUD.HandleSetAll(w, r)
	case "/accounts/assign-slots":
		g.accountsCRUD.HandleAssignSlots(w, r)
	case "/accounts/cleanup-dead":
		g.accountsCRUD.HandleCleanupDead(w, r)
	case "/accounts/batch-delete":
		g.accountsCRUD.HandleBatchDelete(w, r)
	case "/accounts/batch-job":
		g.handleBatchJobStatus(w, r)
	case "/accounts/product":
		g.accountsCRUD.HandleSetProduct(w, r)
	case "/accounts/delete":
		g.accountsCRUD.HandleDeleteAccount(w, r)
	case "/accounts/export":
		g.accountsCRUD.HandleExportAccounts(w, r)
	case "/accounts/import":
		g.accountsCRUD.HandleImportAccounts(w, r)
	case "/accounts/import/file":
		g.accountsCRUD.HandleImportFile(w, r)
	case "/accounts/import/desktop":
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "accounts": []any{}, "message": "desktop scan not available inside container/server mode"})

	case "/accounts/login/start":
		body := decodeOptionalJSON(r)
		realm, _ := body["realm"].(string)
		if realm == "" {
			realm = g.store.Snapshot().DefaultRealm
		}
		platform, _ := body["platform"].(string)
		proxySlot, _ := body["proxySlot"].(string)
		res, err := g.billing.StartLogin(r.Context(), realm, platform, proxySlot)
		if err != nil {
			writeOpenAIError(w, http.StatusBadRequest, err.Error(), "invalid_request_error", 0)
			return
		}
		g.logInfo("auth", "oauth login started (realm=%s platform=%s)", realm, platform)
		writeJSON(w, http.StatusOK, res)

	case "/accounts/login/poll":
		body := decodeOptionalJSON(r)
		state, _ := body["state"].(string)
		if state == "" {
			state = strings.TrimSpace(r.URL.Query().Get("state"))
		}
		res, err := g.billing.PollLogin(r.Context(), state)
		if err != nil {
			writeOpenAIError(w, http.StatusBadRequest, err.Error(), "invalid_request_error", 0)
			return
		}
		writeJSON(w, http.StatusOK, res)

	case "/accounts/login/cancel":
		body := decodeOptionalJSON(r)
		state, _ := body["state"].(string)
		cancelled := g.billing.CancelLogin(state)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cancelled": cancelled})

	case "/accounts/add-api-key":
		body := decodeOptionalJSON(r)
		apiKey, _ := body["key"].(string)
		if apiKey == "" {
			apiKey, _ = body["apiKey"].(string)
		}
		realm, _ := body["realm"].(string)
		if realm == "" {
			realm = g.store.Snapshot().DefaultRealm
		}
		note, _ := body["nickname"].(string)
		if note == "" {
			note, _ = body["note"].(string)
		}
		proxySlot, _ := body["proxySlot"].(string)
		acc, err := g.billing.ProbeAPIKeyAccount(r.Context(), strings.TrimSpace(apiKey), realm, strings.TrimSpace(note), proxySlot)
		if err != nil {
			writeOpenAIError(w, http.StatusBadRequest, err.Error(), "invalid_request_error", 0)
			return
		}
		g.logInfo("accounts", "added static API key account %s (realm=%s)", shortUID(acc.UID), acc.RealmValue())
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"account": g.accountsCRUD.AccountView(acc),
		})

	case "/accounts/credits", "/accounts/credits/fetch":
		body := decodeOptionalJSON(r)
		uid, _ := body["uid"].(string)
		realm, _ := body["realm"].(string)
		asyncMode, _ := body["async"].(bool)
		if uid == "" {
			uid = strings.TrimSpace(r.URL.Query().Get("uid"))
		}
		if realm == "" {
			realm = strings.TrimSpace(r.URL.Query().Get("realm"))
		}
		targets := g.selectTargetAccounts(uid, realm)
		if asyncMode && uid == "" && g.batchJobs != nil {
			job := g.startAsyncCreditsJob(targets)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "async": true, "job": job.Snapshot()})
			return
		}
		if uid == "" {
			targets, _ = filterActiveTargets(targets)
		}
		results := make([]map[string]any, 0, len(targets))
		var mu sync.Mutex
		sem := make(chan struct{}, 16)
		var wg sync.WaitGroup
		for _, a := range targets {
			wg.Add(1)
			go func(acc *account.Account) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				cred, err := g.billing.FetchCredits(r.Context(), acc.UID)
				item := map[string]any{"uid": acc.UID, "ok": err == nil}
				if err != nil {
					item["error"] = err.Error()
				} else {
					item["credits"] = cred
				}
				mu.Lock()
				results = append(results, item)
				mu.Unlock()
			}(a)
		}
		wg.Wait()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "results": results, "count": len(results)})

	case "/accounts/credits/detail":
		uid := strings.TrimSpace(r.URL.Query().Get("uid"))
		force := r.URL.Query().Get("refresh") == "1"
		if r.Method == http.MethodPost {
			body := decodeOptionalJSON(r)
			if u, _ := body["uid"].(string); u != "" {
				uid = u
			}
			if f, ok := body["refresh"].(bool); ok {
				force = f
			}
		}
		if uid == "" {
			writeOpenAIError(w, http.StatusBadRequest, "uid is required", "invalid_request_error", 0)
			return
		}
		detail, err := g.billing.FetchCreditsDetailRefresh(r.Context(), uid, force)
		if err != nil {
			writeOpenAIError(w, http.StatusBadGateway, err.Error(), "server_error", 0)
			return
		}
		writeJSON(w, http.StatusOK, detail)

	case "/accounts/credits/grants":
		uid := strings.TrimSpace(r.URL.Query().Get("uid"))
		realm := strings.TrimSpace(r.URL.Query().Get("realm"))
		if uid != "" {
			res, err := g.billing.FetchCreditsGrants(r.Context(), uid)
			if err != nil {
				writeOpenAIError(w, http.StatusBadGateway, err.Error(), "server_error", 0)
				return
			}
			writeJSON(w, http.StatusOK, res)
			return
		}
		// Aggregate cached grants across pool without burning upstream calls on every poll.
		targets := g.selectTargetAccounts("", realm)
		rows := make([]map[string]any, 0)
		for _, a := range targets {
			vs := a.ViewSnapshot()
			var cred any
			if raw, _, err := g.billing.ReadAccountFile(vs.UID); err == nil {
				cred = raw["credits"]
			}
			rows = append(rows, map[string]any{
				"uid":      vs.UID,
				"nickname": logbus.MaskPhones(vs.Nickname),
				"realm":    vs.Realm,
				"credits":  cred,
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "rows": rows})

	case "/accounts/test":
		body := decodeOptionalJSON(r)
		uid, _ := body["uid"].(string)
		realm, _ := body["realm"].(string)
		model, _ := body["model"].(string)
		asyncMode, _ := body["async"].(bool)
		if uid != "" {
			res := g.billing.TestAccount(r.Context(), uid, model)
			writeJSON(w, http.StatusOK, res)
			return
		}
		targets := g.selectTargetAccounts("", realm)
		if asyncMode && g.batchJobs != nil {
			job := g.startAsyncTestJob(targets, model)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "async": true, "job": job.Snapshot()})
			return
		}
		targets, _ = filterActiveTargets(targets)
		results := make([]map[string]any, 0, len(targets))
		passed := 0
		var mu sync.Mutex
		sem := make(chan struct{}, 10)
		var wg sync.WaitGroup
		for _, a := range targets {
			wg.Add(1)
			go func(acc *account.Account) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				res := g.billing.TestAccount(r.Context(), acc.UID, model)
				mu.Lock()
				if okv, _ := res["ok"].(bool); okv {
					passed++
				}
				results = append(results, res)
				mu.Unlock()
			}(a)
		}
		wg.Wait()
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"results": results,
			"summary": map[string]any{
				"tested": len(results),
				"passed": passed,
				"failed": len(results) - passed,
			},
		})

	case "/accounts/refresh":
		body := decodeOptionalJSON(r)
		uid, _ := body["uid"].(string)
		realm, _ := body["realm"].(string)
		asyncMode, _ := body["async"].(bool)
		targets := g.selectTargetAccounts(uid, realm)
		if asyncMode && uid == "" && g.batchJobs != nil {
			job := g.startAsyncRefreshJob(targets)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "async": true, "job": job.Snapshot()})
			return
		}
		if uid == "" {
			targets, _ = filterActiveTargets(targets)
		}
		results := make([]map[string]any, 0, len(targets))
		var mu sync.Mutex
		sem := make(chan struct{}, 12)
		var wg sync.WaitGroup
		for _, a := range targets {
			wg.Add(1)
			go func(acc *account.Account) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				ok, err := g.billing.RefreshAccountToken(r.Context(), acc.UID)
				item := map[string]any{"uid": acc.UID, "ok": ok && err == nil}
				if err != nil {
					item["error"] = err.Error()
				}
				mu.Lock()
				results = append(results, item)
				mu.Unlock()
			}(a)
		}
		wg.Wait()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "results": results})

	case "/accounts/sync-profile":
		body := decodeOptionalJSON(r)
		uid, _ := body["uid"].(string)
		realm, _ := body["realm"].(string)
		targets := g.selectTargetAccounts(uid, realm)
		updated := make([]map[string]any, 0)
		failed := make([]map[string]any, 0)
		for _, a := range targets {
			nick, err := g.billing.SyncProfile(r.Context(), a.UID)
			if err != nil {
				failed = append(failed, map[string]any{"uid": a.UID, "error": err.Error()})
			} else {
				updated = append(updated, map[string]any{"uid": a.UID, "nickname": logbus.MaskPhones(nick)})
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "updated": updated, "failed": failed})

	case "/accounts/checkin":
		body := decodeOptionalJSON(r)
		uid, _ := body["uid"].(string)
		asyncMode, _ := body["async"].(bool)
		if asyncMode && (strings.TrimSpace(uid) == "" || uid == "all") && g.batchJobs != nil {
			job := g.startAsyncCheckinJob(uid)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "async": true, "job": job.Snapshot()})
			return
		}
		results := g.taskRunner.CheckinCNWithTrigger(r.Context(), uid, "manual")
		checked, skippedToday, failed := 0, 0, 0
		for _, item := range results {
			if sk, _ := item["skipped"].(bool); sk {
				skippedToday++
			} else if okv, _ := item["ok"].(bool); okv {
				checked++
			} else {
				failed++
			}
		}
		skippedRestricted := 0
		if strings.TrimSpace(uid) == "" || uid == "all" {
			now := float64(time.Now().Unix())
			for _, a := range g.pool.ListSnapshot() {
				vs := a.ViewSnapshot()
				if vs.Realm == "cn" && vs.Enabled && vs.RestrictedUntil > now {
					skippedRestricted++
				}
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"results": results,
			"summary": map[string]any{
				"checked":            checked,
				"skipped_today":      skippedToday,
				"skipped_restricted": skippedRestricted,
				"failed":             failed,
				"total":              len(results),
			},
		})

	case "/accounts/daily-chat":
		body := decodeOptionalJSON(r)
		uid, _ := body["uid"].(string)
		pendingOnly, _ := body["pending_only"].(bool)
		if !pendingOnly {
			pendingOnly, _ = body["pendingOnly"].(bool)
		}
		results := g.taskRunner.DailyChatIntlWithTrigger(r.Context(), uid, pendingOnly, false, "manual")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "results": results})

	case "/accounts/daily-chat-web":
		body := decodeOptionalJSON(r)
		uid, _ := body["uid"].(string)
		results := g.taskRunner.DailyChatIntlWithTrigger(r.Context(), uid, false, true, "manual")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "results": results})

	default:
		writeOpenAIError(w, http.StatusNotFound, "unknown account route: "+path, "invalid_request_error", 0)
	}
}

func (g *Gateway) selectTargetAccounts(uid, realm string) []*account.Account {
	if uid != "" {
		if a := g.pool.Get(uid); a != nil {
			return []*account.Account{a}
		}
		return nil
	}
	all := g.pool.ListSnapshot()
	if realm == "" || realm == "all" {
		return all
	}
	out := make([]*account.Account, 0, len(all))
	for _, a := range all {
		if a.RealmValue() == realm {
			out = append(out, a)
		}
	}
	return out
}

// ---- Tasks, Activity History & Scheduler ----

func (g *Gateway) handleTasksRoutes(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if r.Method == http.MethodGet {
		if !g.requirePanelOrAPIKey(w, r) {
			return
		}
	} else {
		if !g.requirePanel(w, r) {
			return
		}
	}
	switch path {
	case "/tasks":
		realm := strings.TrimSpace(r.URL.Query().Get("realm"))
		if realm == "" {
			realm = g.store.Snapshot().DefaultRealm
		}
		uid := strings.TrimSpace(r.URL.Query().Get("uid"))
		writeJSON(w, http.StatusOK, g.taskRunner.Status(r.Context(), realm, uid))
	case "/tasks/run":
		body := decodeOptionalJSON(r)
		uid, _ := body["uid"].(string)
		asyncMode, _ := body["async"].(bool)
		autoClaim := true
		if v, ok := body["auto_claim"].(bool); ok {
			autoClaim = v
		} else if v, ok := body["autoClaim"].(bool); ok {
			autoClaim = v
		}
		if asyncMode && (strings.TrimSpace(uid) == "" || uid == "all") && g.batchJobs != nil {
			job := g.startAsyncGrowthTasksJob(uid, autoClaim)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "async": true, "job": job.Snapshot()})
			return
		}
		writeJSON(w, http.StatusOK, g.taskRunner.RunGrowthTasks(r.Context(), uid, autoClaim))
	case "/tasks/claim":
		body := decodeOptionalJSON(r)
		uid, _ := body["uid"].(string)
		code, _ := body["code"].(string)
		if code == "" {
			code, _ = body["task_id"].(string)
		}
		writeJSON(w, http.StatusOK, g.taskRunner.ClaimGrowthTask(r.Context(), uid, code))
	case "/tasks/travel":
		body := decodeOptionalJSON(r)
		uid, _ := body["uid"].(string)
		asyncMode, _ := body["async"].(bool)
		if asyncMode && (strings.TrimSpace(uid) == "" || uid == "all") && g.batchJobs != nil {
			job := g.startAsyncCatTravelJob(uid)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "async": true, "job": job.Snapshot()})
			return
		}
		writeJSON(w, http.StatusOK, g.taskRunner.CatTravel(r.Context(), uid))
	case "/tasks/streak-bonus":
		body := decodeOptionalJSON(r)
		uid, _ := body["uid"].(string)
		asyncMode, _ := body["async"].(bool)
		if asyncMode && (strings.TrimSpace(uid) == "" || uid == "all") && g.batchJobs != nil {
			job := g.startAsyncStreakBonusJob(uid)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "async": true, "job": job.Snapshot()})
			return
		}
		writeJSON(w, http.StatusOK, g.taskRunner.StreakBonus(r.Context(), uid))
	case "/activity/history":
		q := r.URL.Query()
		rng := strings.TrimSpace(q.Get("range"))
		taskType := strings.TrimSpace(q.Get("task"))
		if taskType == "" {
			taskType = strings.TrimSpace(q.Get("type"))
		}
		result := strings.TrimSpace(q.Get("result"))
		acct := strings.TrimSpace(q.Get("account"))
		limit := queryInt(r, "limit", 200)
		writeJSON(w, http.StatusOK, g.activity.Query(rng, taskType, result, acct, limit))
	}
}

func (g *Gateway) handleSchedulerRoutes(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/scheduler":
		if !g.requirePanelOrAPIKey(w, r) {
			return
		}
		writeJSON(w, http.StatusOK, g.sched.Status())
	case "/scheduler/toggle":
		if !g.requirePanel(w, r) {
			return
		}
		body := decodeOptionalJSON(r)
		var desired *bool
		if v, ok := body["enabled"].(bool); ok {
			desired = &v
		}
		res := g.sched.Toggle(desired)
		g.logInfo("scheduler", "scheduler toggled: enabled=%v", res["enabled"])
		writeJSON(w, http.StatusOK, res)
	case "/scheduler/trigger":
		if !g.requirePanel(w, r) {
			return
		}
		res := g.sched.TriggerNow(r.Context())
		g.logInfo("scheduler", "manual scheduler trigger requested")
		writeJSON(w, http.StatusOK, res)
	}
}

func (g *Gateway) handleProxyRoutes(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		if !g.requirePanelOrAPIKey(w, r) {
			return
		}
	} else {
		if !g.requirePanel(w, r) {
			return
		}
	}
	g.proxyHandler.ServeHTTP(w, r)
}

func (g *Gateway) handleLogRoutes(w http.ResponseWriter, r *http.Request) {
	if !g.requirePanel(w, r) {
		return
	}
	switch r.URL.Path {
	case "/logs":
		g.logBus.HandleLogs(w, r)
	case "/logs/clear":
		g.logBus.HandleClear(w, r)
	case "/logs/export":
		g.logBus.HandleExport(w, r)
	}
}

func (g *Gateway) handleAdminRoutes(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case path == "/settings":
		if !g.requirePanelOrAPIKey(w, r) {
			return
		}
		g.settingsHandler.HandleGetSettings(w, r)
	case path == "/settings/save":
		if !g.requirePanel(w, r) {
			return
		}
		g.settingsHandler.HandleSaveSettings(w, r)
	case path == "/settings/reveal":
		if !g.requirePanel(w, r) {
			return
		}
		g.settingsHandler.HandleRevealKey(w, r)
	case path == "/settings/restriction/reset":
		if !g.requirePanel(w, r) {
			return
		}
		g.settingsHandler.HandleResetRestriction(w, r)
	case path == "/realm" || path == "/realm/switch":
		if r.Method != http.MethodGet && !g.requirePanel(w, r) {
			return
		}
		g.settingsHandler.HandleRealm(w, r)

	case path == "/agents/available":
		if !g.requirePanelOrAPIKey(w, r) {
			return
		}
		g.miscHandler.HandleAgentsAvailable(w, r)
	case path == "/agents":
		if !g.requirePanelOrAPIKey(w, r) {
			return
		}
		g.miscHandler.HandleAgentsOverview(w, r)
	case path == "/agents/cli":
		if !g.requirePanelOrAPIKey(w, r) {
			return
		}
		g.miscHandler.HandleAgentsCLI(w, r)
	case path == "/agents/model-selection":
		if r.Method != http.MethodGet && !g.requirePanel(w, r) {
			return
		}
		g.miscHandler.HandleAgentsModelSelection(w, r)
	case path == "/agents/apply":
		if !g.requirePanel(w, r) {
			return
		}
		g.miscHandler.HandleAgentsApply(w, r)
	case path == "/agents/restore":
		if !g.requirePanel(w, r) {
			return
		}
		g.miscHandler.HandleAgentsRestore(w, r)

	case path == "/updates":
		if !g.requirePanelOrAPIKey(w, r) {
			return
		}
		g.miscHandler.HandleGetUpdates(w, r)
	case path == "/updates/backups":
		if !g.requirePanelOrAPIKey(w, r) {
			return
		}
		g.miscHandler.HandleGetUpdateBackups(w, r)
	case path == "/updates/check":
		if !g.requirePanel(w, r) {
			return
		}
		g.miscHandler.HandleCheckUpdates(w, r)
	case path == "/updates/install":
		if !g.requirePanel(w, r) {
			return
		}
		g.miscHandler.HandleInstallUpdate(w, r)
	case path == "/updates/rollback":
		if !g.requirePanel(w, r) {
			return
		}
		g.miscHandler.HandleRollbackUpdate(w, r)

	case path == "/console/state":
		if !g.requirePanelOrAPIKey(w, r) {
			return
		}
		g.miscHandler.HandleConsoleState(w, r)
	case path == "/console/toggle":
		if !g.requirePanel(w, r) {
			return
		}
		g.miscHandler.HandleConsoleToggle(w, r)

	case path == "/codearts" || strings.HasPrefix(path, "/codearts/"):
		g.miscHandler.HandleCodeartsStub(w, r)

	case path == "/v1/balance-summary":
		if !g.requirePanelOrAPIKey(w, r) {
			return
		}
		st := g.store.Snapshot()
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":             true,
			"realm":          st.DefaultRealm,
			"accounts":       g.pool.TotalAccounts(st.DefaultRealm),
			"accounts_ready": g.pool.CountReady(st.DefaultRealm, "", nil),
		})
	default:
		writeOpenAIError(w, http.StatusNotFound, "not found: "+path, "invalid_request_error", 0)
	}
}

func (g *Gateway) logInfo(tag, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if g.logBus != nil {
		g.logBus.Log("INFO", tag, msg)
	}
	if g.logger != nil {
		g.logger.Printf("[%s] %s", tag, logbus.MaskPhones(msg))
	}
}

func (g *Gateway) logWarn(tag, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if g.logBus != nil {
		g.logBus.Log("WARN", tag, msg)
	}
	if g.logger != nil {
		g.logger.Printf("[%s] WARN: %s", tag, logbus.MaskPhones(msg))
	}
}
