package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"workbuddy2api-go/internal/account"
	"workbuddy2api-go/internal/admin"
	"workbuddy2api-go/internal/analytics"
	"workbuddy2api-go/internal/billing"
	"workbuddy2api-go/internal/catalog"
	"workbuddy2api-go/internal/config"
	"workbuddy2api-go/internal/controlproxy"
	"workbuddy2api-go/internal/identity"
	"workbuddy2api-go/internal/logbus"
	"workbuddy2api-go/internal/media"
	"workbuddy2api-go/internal/panel"
	"workbuddy2api-go/internal/pricing"
	"workbuddy2api-go/internal/protocol"
	"workbuddy2api-go/internal/proxyintel"
	"workbuddy2api-go/internal/scheduler"
	"workbuddy2api-go/internal/tasks"
	"workbuddy2api-go/internal/upstream"
	"workbuddy2api-go/internal/usage"
)

const (
	gatewayVersion      = "wb-gateway-go/2.6.0"
	defaultMaxChatSlots = 1000
	defaultSlotWaitSec  = 30
	defaultAffMaxMsgs   = 400
	defaultAffPageSize  = 3
	maxErrorBodyRead    = 600
	egressSleepMax      = 15 * time.Second
)

// Gateway is the full standalone Go gateway (Scheme B: zero Python required,
// with optional control-plane fallback when --control-plane is set).
type Gateway struct {
	accountsDir     string
	usageDir        string
	dashboardPath   string
	webDistDir      string
	store           *config.Store
	pool            *account.Pool
	clients         *upstream.ClientPool
	egress          *upstream.EgressTracker
	usageWriter     *usage.Writer
	logBus          *logbus.Bus
	panelAuth       *panel.Auth
	dashboardFn     http.HandlerFunc
	catalog         *catalog.Manager
	pricer          *pricing.Engine
	analytics       *analytics.Engine
	mediaSvc        *media.Service
	proxyHandler    *proxyintel.Handler
	billing         *billing.Client
	activity        *tasks.ActivityStore
	taskRunner      *tasks.Runner
	sched           *scheduler.Scheduler
	settingsHandler *admin.SettingsHandler
	accountsCRUD    *admin.AccountsCRUD
	miscHandler     *admin.MiscHandler
	batchJobs       *batchJobManager
	rescueCache     *protocol.RescueCache
	controlProxy    *httputil.ReverseProxy
	controlURL      string
	enableSched     bool

	chatSlots      chan struct{}
	maxChatSlots   int
	slotWait       time.Duration
	affMaxMsgs     int
	affPageSize    int
	inflight       atomic.Int64
	liveUsage      *liveUsageTracker
	degradeUntil   atomic.Int64
	keyMu             sync.Mutex
	keyInflight       map[string]int
	refresh500Mu           sync.Mutex
	refresh500Pending      map[string]bool
	refresh500Delay        time.Duration
	postChatCreditMu       sync.Mutex
	postChatCreditLast     map[string]time.Time
	postChatCreditPending  map[string]bool
	postChatCreditSem      chan struct{}
	postChatCreditDelay    time.Duration
	postChatCreditCooldown time.Duration
	postChatCreditStopOnce sync.Once
	postChatCreditStop     chan struct{}
	upstreamBaseFn func(realm, product string) (string, string)
	logger         *log.Logger
	shutdownFn     func()
}

// Options configures a Gateway instance.
type Options struct {
	AccountsDir     string
	UsageDir        string
	DashboardPath   string
	WebDistDir      string
	EnvAPIKey       string
	DefaultRealm    string
	ControlPlaneURL string
	MaxChatSlots    int
	SlotWait        time.Duration
	AffinityMaxMsgs int
	AffinityPageSz  int
	DisableSched    bool
	Logger          *log.Logger
}

// NewGateway wires all standalone Scheme B subsystems into a runnable Gateway.
func NewGateway(opts Options) (*Gateway, error) {
	if opts.AccountsDir == "" {
		opts.AccountsDir = "./accounts"
	}
	if opts.UsageDir == "" {
		opts.UsageDir = "./usage"
	}
	if opts.WebDistDir == "" {
		if envDir := strings.TrimSpace(os.Getenv("WB_WEB_DIST")); envDir != "" {
			if st, err := os.Stat(filepath.Join(envDir, "index.html")); err == nil && !st.IsDir() {
				opts.WebDistDir = envDir
			}
		}
	}
	if opts.WebDistDir == "" {
		for _, candidate := range []string{"./web/dist", "/app/web/dist", "../web/dist"} {
			if st, err := os.Stat(filepath.Join(candidate, "index.html")); err == nil && !st.IsDir() {
				opts.WebDistDir = candidate
				break
			}
		}
	}
	if opts.DashboardPath == "" {
		for _, candidate := range []string{"./dashboard.html", "/app/dashboard.html", "../dashboard.html"} {
			if _, err := os.Stat(candidate); err == nil {
				opts.DashboardPath = candidate
				break
			}
		}
	}
	if opts.DefaultRealm == "" {
		opts.DefaultRealm = "cn"
	}
	if opts.MaxChatSlots <= 0 {
		opts.MaxChatSlots = defaultMaxChatSlots
	}
	if opts.SlotWait <= 0 {
		opts.SlotWait = defaultSlotWaitSec * time.Second
	}
	if opts.AffinityMaxMsgs < 0 {
		opts.AffinityMaxMsgs = defaultAffMaxMsgs
	}
	if opts.AffinityPageSz < 0 {
		opts.AffinityPageSz = defaultAffPageSize
	}
	if opts.Logger == nil {
		opts.Logger = log.New(os.Stderr, "[wb-go] ", log.LstdFlags)
	}

	store := config.NewStore(opts.AccountsDir, opts.EnvAPIKey, opts.DefaultRealm)
	pool, err := account.NewPool(opts.AccountsDir, func(slotID, legacyProxy string) string {
		return store.Snapshot().ResolveProxy(slotID, legacyProxy)
	})
	if err != nil {
		return nil, fmt.Errorf("init account pool: %w", err)
	}
	pool.SetReserveConfigFunc(func() int {
		return store.Snapshot().ReserveCredits
	})
	pool.SetExpiringConfigFunc(func() (bool, float64) {
		st := store.Snapshot()
		return st.RemainingPriorityEnabled, float64(st.ExpiringWindowDays)
	})

	var cp *httputil.ReverseProxy
	if strings.TrimSpace(opts.ControlPlaneURL) != "" {
		cp, err = controlproxy.New(opts.ControlPlaneURL)
		if err != nil {
			return nil, fmt.Errorf("init control proxy: %w", err)
		}
	}

	clients := upstream.NewClientPool()
	usageWriter := usage.NewWriter(opts.UsageDir, 4096)
	bus := logbus.NewBus()
	pAuth := panel.NewAuth(opts.AccountsDir)
	catMgr := catalog.NewManager(opts.AccountsDir)
	pricer := pricing.NewEngine(opts.UsageDir, opts.AccountsDir)

	billingClient := billing.NewClient(clients, pool, store.Snapshot, opts.AccountsDir)
	acctLookup := func(uid string) (string, string, *float64, *float64) {
		a := pool.Get(uid)
		if a == nil {
			return "", "", nil, nil
		}
		vs := a.ViewSnapshot()
		return logbus.MaskPhones(vs.Nickname), vs.Realm, vs.CreditsRemain, vs.CreditsSize
	}
	keyLookup := func(keyID string) string {
		st := store.Snapshot()
		for _, k := range st.APIKeys {
			if k.ID == keyID {
				if k.Name != "" {
					return k.Name
				}
				return k.ID
			}
		}
		return ""
	}
	analyticsEng := analytics.NewEngine(opts.UsageDir, pricer, acctLookup, keyLookup)
	actStore := tasks.NewActivityStore(opts.UsageDir)
	taskRunner := tasks.NewRunner(billingClient, pool, clients, actStore)
	taskRunner.SetLogger(func(line string) {
		bus.Log("INFO", "tasks", line)
	})

	sched := scheduler.New(pool, billingClient, taskRunner, opts.AccountsDir)
	sched.SetLogSink(func(line string) {
		bus.Log("INFO", "scheduler", line)
	})

	prober := proxyintel.NewProber(proxyintel.ProberOptions{Clients: clients})
	proxyHandler := proxyintel.NewHandler(proxyintel.HandlerOptions{
		AccountsDir: opts.AccountsDir,
		Pool:        pool,
		Prober:      prober,
		OnSave: func(_ []proxyintel.StoredSlot) {
			store.Invalidate()
			_ = pool.Reload()
		},
	})

	gw := &Gateway{
		accountsDir:    opts.AccountsDir,
		usageDir:       opts.UsageDir,
		dashboardPath:  opts.DashboardPath,
		webDistDir:     opts.WebDistDir,
		store:          store,
		pool:           pool,
		clients:        clients,
		egress:         upstream.NewEgressTracker(),
		usageWriter:    usageWriter,
		logBus:         bus,
		panelAuth:      pAuth,
		catalog:        catMgr,
		pricer:         pricer,
		analytics:      analyticsEng,
		proxyHandler:   proxyHandler,
		billing:        billingClient,
		activity:       actStore,
		taskRunner:     taskRunner,
		sched:          sched,
		batchJobs:      newBatchJobManager(),
		rescueCache:    protocol.NewRescueCache(),
		controlProxy:   cp,
		controlURL:     strings.TrimSpace(opts.ControlPlaneURL),
		enableSched:    !opts.DisableSched,
		chatSlots:      make(chan struct{}, opts.MaxChatSlots),
		maxChatSlots:   opts.MaxChatSlots,
		slotWait:       opts.SlotWait,
		affMaxMsgs:     opts.AffinityMaxMsgs,
		affPageSize:    opts.AffinityPageSz,
		keyInflight:       make(map[string]int),
		refresh500Pending:      make(map[string]bool),
		refresh500Delay:        60 * time.Second,
		postChatCreditLast:     make(map[string]time.Time),
		postChatCreditPending:  make(map[string]bool),
		postChatCreditSem:      make(chan struct{}, 4),
		postChatCreditDelay:    3 * time.Second,
		postChatCreditCooldown: 60 * time.Second,
		postChatCreditStop:     make(chan struct{}),
		liveUsage:         newLiveUsageTracker(),
		upstreamBaseFn: identity.EndpointFor,
		logger:         opts.Logger,
	}

	gw.mediaSvc = media.NewService(media.ServiceOptions{
		AccountsDir: opts.AccountsDir,
		OutDir:      filepath.Join(opts.UsageDir, "media"),
		Pool:        pool,
		Clients:     clients,
		UsageWriter: usageWriter,
		ConfigFunc: func() media.MediaConfig {
			return media.LoadMediaConfig(opts.AccountsDir)
		},
		RuntimeMetaFunc: func() media.RuntimeMeta {
			st := store.Snapshot()
			return media.RuntimeMeta{
				PrivateData:        st.IdentityPrivateData,
				DeviceToken:        st.DeviceToken,
				Versions:           st.IdentityVersions,
				RestrictionHoldSec: st.RestrictionHoldSec,
			}
		},
		UpstreamBaseFunc: func(realm, product string) (string, string) {
			return gw.upstreamBaseFn(realm, product)
		},
	})

	gw.settingsHandler = admin.NewSettingsHandler(
		opts.AccountsDir, store, pool,
		func() {
			store.Invalidate()
			_ = pool.Reload()
		},
		admin.WithPanelAuth(pAuth),
		admin.WithLogBus(bus),
		admin.WithUsageDir(opts.UsageDir),
	)
	gw.accountsCRUD = admin.NewAccountsCRUD(opts.AccountsDir, pool, store, logbus.MaskPhones).WithLogBus(bus)
	gw.miscHandler = admin.NewMiscHandler(opts.AccountsDir, store, catMgr, bus).WithVersion(gatewayVersion)
	gw.dashboardFn = panel.ServeDashboard(opts.DashboardPath, func() string {
		return gw.readSettingsString("ui_language", "zh")
	})

	return gw, nil
}

// StartBackground launches account hot-reloading, idle transport sweeping, analytics warming, auto usage archiving, and the task scheduler.
func (g *Gateway) StartBackground(ctx context.Context) {
	if g.analytics != nil {
		go g.analytics.Warm()
	}
	g.pool.StartWatcher(ctx, account.DefaultWatcherInterval)
	g.clients.StartSweeper(ctx, upstream.DefaultSweepInterval)
	go g.runAutoUsageArchiveLoop(ctx)
	if g.enableSched && g.sched != nil {
		g.sched.Start(ctx)
	}
}

func (g *Gateway) runAutoUsageArchiveLoop(ctx context.Context) {
	keepDays := envInt("WB_USAGE_ARCHIVE_DAYS", usage.DefaultArchiveKeepDays)
	maxMB := int64(envInt("WB_USAGE_ARCHIVE_MAX_MB", 250))
	runOnce := func() {
		res, err := g.usageWriter.Archive(usage.ArchiveOptions{
			KeepDays:    keepDays,
			MaxHotBytes: maxMB * 1024 * 1024,
		})
		if err != nil {
			g.logWarn("usage", "auto archive failed: %v", err)
			return
		}
		if res.Rotated {
			g.logInfo("usage", "auto-archived %d rows into %v (%.1f MB -> %.1f MB)",
				res.ArchivedRows, res.Months,
				float64(res.BeforeBytes)/(1024*1024), float64(res.AfterBytes)/(1024*1024))
		}
	}

	initTimer := time.NewTimer(2 * time.Minute)
	defer initTimer.Stop()
	select {
	case <-ctx.Done():
		return
	case <-initTimer.C:
		runOnce()
	}

	ticker := time.NewTicker(6 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runOnce()
		}
	}
}

// Close cleanly stops background workers, flushes usage logs, and closes idle upstream connections.
func (g *Gateway) Close() {
	if g.postChatCreditStop != nil {
		g.postChatCreditStopOnce.Do(func() { close(g.postChatCreditStop) })
	}
	if g.sched != nil {
		g.sched.Stop()
	}
	if g.mediaSvc != nil {
		g.mediaSvc.Close()
	}
	g.usageWriter.Close()
	g.clients.Close()
}

// ServeHTTP handles 100% of WorkBuddy API and Web Dashboard routes natively in pure Go.
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path

	if r.Method == http.MethodOptions {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-API-Key, X-Panel-Token, X-Conversation-Id, X-Session-Id, Conversation-Id, Session-Id, anthropic-version, anthropic-beta")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.WriteHeader(http.StatusNoContent)
		return
	}

	// 1. Health & Sub2API-style WB SPA Dashboard UI
	if r.Method == http.MethodGet && (path == "/health" || path == "/go/health") {
		g.handleHealth(w, r)
		return
	}
	if r.Method == http.MethodGet && g.serveWebDistAsset(w, r, path) {
		return
	}
	if r.Method == http.MethodGet && (path == "/" || path == "/index.html" || path == "/next" || path == "/next/") {
		if g.webDistDir != "" {
			g.serveWebDistIndex(w, r)
			return
		}
		if g.dashboardPath != "" {
			g.dashboardFn(w, r)
			return
		}
		if g.controlProxy != nil {
			g.controlProxy.ServeHTTP(w, r)
			return
		}
		writeOpenAIError(w, http.StatusNotFound, "dashboard not found", "invalid_request_error", 0)
		return
	}
	if r.Method == http.MethodGet && path == "/favicon.ico" {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	// 2. Panel Auth
	switch path {
	case "/panel/status":
		g.panelAuth.HandleStatus(w, r)
		return
	case "/panel/login":
		g.panelAuth.HandleLogin(w, r)
		return
	case "/panel/logout":
		g.panelAuth.HandleLogout(w, r)
		return
	case "/panel/password":
		g.panelAuth.HandleChangePassword(w, r)
		return
	case "/shutdown":
		if !g.requirePanel(w, r) {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "msg": "shutting down"})
		if g.shutdownFn != nil {
			go func() {
				time.Sleep(200 * time.Millisecond)
				g.shutdownFn()
			}()
		}
		return
	}

	// 3. AI Protocol Hot Paths (supports /u/<ref>/... pinned routing and /anthropic/... prefix)
	pinnedRef, subPath := parsePinnedRoute(path)
	normSubPath := strings.TrimRight(subPath, "/")
	if normSubPath == "" {
		normSubPath = subPath
	}
	if r.Method == http.MethodPost {
		switch normSubPath {
		case "/v1/chat/completions", "/chat/completions":
			g.handleChatCompletions(w, r, pinnedRef)
			return
		case "/v1/responses", "/responses":
			g.handleResponses(w, r, pinnedRef, false)
			return
		case "/v1/responses/compact", "/responses/compact":
			g.handleResponses(w, r, pinnedRef, true)
			return
		case "/v1/messages", "/messages", "/anthropic/v1/messages", "/anthropic/messages":
			g.handleMessages(w, r, pinnedRef, false)
			return
		case "/v1/messages/count_tokens", "/messages/count_tokens", "/anthropic/v1/messages/count_tokens", "/anthropic/messages/count_tokens":
			g.handleMessages(w, r, pinnedRef, true)
			return
		}
	}
	if r.Method == http.MethodGet && (normSubPath == "/v1/models" || normSubPath == "/models" || normSubPath == "/anthropic/v1/models" || normSubPath == "/anthropic/models") {
		g.handleV1Models(w, r)
		return
	}
	if r.Method == http.MethodPost && path == "/catalog/refresh" {
		g.handleCatalogRefresh(w, r)
		return
	}

	// 4. Media Generation (/v1/images/*, /v1/videos/*, /v1/media/*)
	if isMediaPath(path) {
		g.handleMediaRoute(w, r)
		return
	}

	// 5. Usage & Analytics (browser navigation GET /usage serves SPA)
	if path == "/usage" && g.webDistDir != "" && isBrowserPageRequest(r) {
		g.serveWebDistIndex(w, r)
		return
	}
	if path == "/usage" || strings.HasPrefix(path, "/usage/") {
		g.handleUsageRoutes(w, r)
		return
	}

	// 6. Pricing
	if path == "/pricing" || strings.HasPrefix(path, "/pricing/") {
		g.handlePricingRoutes(w, r)
		return
	}

	// 7. Accounts & OAuth (browser navigation GET /accounts serves SPA)
	if path == "/accounts" && g.webDistDir != "" && isBrowserPageRequest(r) {
		g.serveWebDistIndex(w, r)
		return
	}
	if path == "/accounts" || strings.HasPrefix(path, "/accounts/") || path == "/oauth/callback" {
		g.handleAccountOps(w, r)
		return
	}

	// 8. Tasks, Activity History & Scheduler (browser navigation GET /tasks serves SPA)
	if path == "/tasks" && g.webDistDir != "" && isBrowserPageRequest(r) {
		g.serveWebDistIndex(w, r)
		return
	}
	if path == "/tasks" || strings.HasPrefix(path, "/tasks/") || path == "/activity/history" {
		g.handleTasksRoutes(w, r)
		return
	}
	if path == "/scheduler" || strings.HasPrefix(path, "/scheduler/") {
		g.handleSchedulerRoutes(w, r)
		return
	}

	// 9. Proxy Slots (HTTP + SOCKS5)
	if strings.HasPrefix(path, "/proxy/") {
		g.handleProxyRoutes(w, r)
		return
	}

	// 10. Logs (JSON + SSE; browser navigation GET /logs serves SPA)
	if path == "/logs" && g.webDistDir != "" && isBrowserPageRequest(r) {
		g.serveWebDistIndex(w, r)
		return
	}
	if path == "/logs" || strings.HasPrefix(path, "/logs/") {
		g.handleLogRoutes(w, r)
		return
	}

	// 11. Settings, Realm, Agents, Updates, Console, CodeArts Stub
	if path == "/settings" && g.webDistDir != "" && isBrowserPageRequest(r) {
		g.serveWebDistIndex(w, r)
		return
	}
	if path == "/settings" || strings.HasPrefix(path, "/settings/") ||
		path == "/realm" || path == "/realm/switch" ||
		path == "/agents" || strings.HasPrefix(path, "/agents/") ||
		path == "/updates" || strings.HasPrefix(path, "/updates/") ||
		path == "/console/state" || path == "/console/toggle" ||
		path == "/codearts" || strings.HasPrefix(path, "/codearts/") ||
		path == "/v1/balance-summary" {
		g.handleAdminRoutes(w, r)
		return
	}

	// SPA History fallback for browser navigation (/dashboard, /accounts, /proxies, /usage, /logs, /settings, /login)
	if r.Method == http.MethodGet && g.webDistDir != "" && strings.Contains(r.Header.Get("Accept"), "text/html") {
		g.serveWebDistIndex(w, r)
		return
	}

	// Optional fallback proxy if --control-plane was explicitly supplied.
	if g.controlProxy != nil {
		g.controlProxy.ServeHTTP(w, r)
		return
	}
	writeOpenAIError(w, http.StatusNotFound, "not found: "+path, "invalid_request_error", 0)
}

// isBrowserPageRequest distinguishes a browser document navigation (F5 / direct URL)
// from an XHR / fetch API call so SPA paths like /accounts, /usage, /logs, /settings
// never collide with JSON API endpoints of the same path.
func isBrowserPageRequest(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	if r.URL.RawQuery != "" {
		return false
	}
	if strings.EqualFold(r.Header.Get("Sec-Fetch-Dest"), "document") {
		return true
	}
	accept := r.Header.Get("Accept")
	return strings.Contains(accept, "text/html") && !strings.Contains(accept, "application/json")
}

func (g *Gateway) serveWebDistIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
	http.ServeFile(w, r, filepath.Join(g.webDistDir, "index.html"))
}

func (g *Gateway) serveWebDistAsset(w http.ResponseWriter, r *http.Request, urlPath string) bool {
	if g.webDistDir == "" {
		return false
	}
	if urlPath != "/logo.svg" && !strings.HasPrefix(urlPath, "/assets/") {
		return false
	}
	cleaned := filepath.Clean(strings.TrimPrefix(urlPath, "/"))
	if strings.HasPrefix(cleaned, "..") || filepath.IsAbs(cleaned) {
		return false
	}
	full := filepath.Join(g.webDistDir, cleaned)
	st, err := os.Stat(full)
	if err != nil || st.IsDir() {
		return false
	}
	if strings.HasPrefix(urlPath, "/assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=86400")
	}
	http.ServeFile(w, r, full)
	return true
}

func (g *Gateway) handleHealth(w http.ResponseWriter, _ *http.Request) {
	st := g.store.Snapshot()
	realm := st.DefaultRealm
	if realm == "" {
		realm = "cn"
	}
	cnTotal := g.pool.TotalAccounts("cn")
	intlTotal := g.pool.TotalAccounts("intl")
	cnReady := g.pool.CountReady("cn", "", nil)
	intlReady := g.pool.CountReady("intl", "", nil)
	curReady := cnReady
	if realm == "intl" {
		curReady = intlReady
	}
	cnCap := g.pool.TotalCapacity("cn", st.AccountMaxConcurrent)
	intlCap := g.pool.TotalCapacity("intl", st.AccountMaxConcurrent)
	totalCap := cnCap + intlCap
	curCap := cnCap
	if realm == "intl" {
		curCap = intlCap
	}
	mcfg := media.LoadMediaConfig(g.accountsDir)
	liveStats := g.liveUsage.Snapshot(g.inflight.Load(), g.maxChatSlots)
	resp := map[string]any{
		"ok":                           true,
		"engine":                       gatewayVersion,
		"mode":                         "standalone-go",
		"tls_profile":                  upstream.UTLSProfile(),
		"realm":                        realm,
		"crypto_ok":                    true,
		"accounts":                     cnTotal + intlTotal,
		"accounts_ready":               cnReady + intlReady,
		"accounts_by_realm":            map[string]int{"cn": cnTotal, "intl": intlTotal},
		"accounts_ready_by_realm":      map[string]int{"cn": cnReady, "intl": intlReady},
		"accounts_ready_current_realm": curReady,
		"inflight":                     g.inflight.Load(),
		"max_concurrent_chat":          g.maxChatSlots,
		"live_usage":                   liveStats,
		"rpm":                          liveStats["rpm"],
		"tpm":                          liveStats["tpm"],
		"active_chats":                 liveStats["active_chats"],
		"chat_limit":                   liveStats["chat_limit"],
		"settings_parse_error":         st.SettingsParseError,
		"image_format_policy":          st.ImageFormatPolicy,
		"credits_auto_refresh": map[string]any{
			"interval_minutes": st.CreditsRefreshMinutes,
			"after_chat":       st.CreditsRefreshAfterChat,
			"last_run":         g.sched.LastCreditsRefreshTime(),
		},
		"total_capacity":               totalCap,
		"total_capacity_by_realm":      map[string]int{"cn": cnCap, "intl": intlCap},
		"total_capacity_current_realm": curCap,
		"default_account_capacity":     account.DefaultMaxConcurrency,
		"api_key_required":             st.AuthRequired(),
		"usage_dropped":                g.usageWriter.Dropped(),
		"codearts":                     map[string]any{"configured": false},
		"media": map[string]any{
			"enabled":           mcfg.Enabled,
			"realm":             mcfg.Realm,
			"identity":          mcfg.Identity,
			"slots":             media.DefaultMediaSlots,
			"video_concurrency": mcfg.VideoConcurrency,
		},
	}
	writeJSON(w, http.StatusOK, resp)
}

func (g *Gateway) handleChatCompletions(w http.ResponseWriter, r *http.Request, pinnedRef string) {
	st, keyEntry, ok := g.authenticateAI(w, r, false)
	if !ok {
		return
	}
	keyID := ""
	if keyEntry != nil {
		keyID = keyEntry.ID
	}

	payload, _, ok := g.readJSONPayload(w, r, st.MaxPayloadBytes, false)
	if !ok {
		return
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
	if reqRealm == "codearts" {
		writeOpenAIError(w, http.StatusBadRequest, "CodeArts realm is disabled in this Go gateway build", "invalid_request_error", 0)
		return
	}

	requestedModel, _ := payload["model"].(string)
	if requestedModel == "" {
		requestedModel = "hy4-preview"
		payload["model"] = requestedModel
	}

	if keyEntry != nil && len(keyEntry.Models) > 0 && !modelAllowedByKey(keyEntry.Models, requestedModel) {
		writeOpenAIError(w, http.StatusBadRequest,
			fmt.Sprintf("API key %q does not allow model %q", keyEntry.Name, requestedModel),
			"invalid_request_error", 0)
		return
	}

	if keyEntry != nil && keyEntry.ConcurrencyLimit > 0 {
		if !g.acquireKeySlot(keyEntry.ID, keyEntry.ConcurrencyLimit) {
			msg := fmt.Sprintf("Rate limit reached: API key %q reached its concurrency limit (%d in flight); retry shortly",
				keyEntry.Name, keyEntry.ConcurrencyLimit)
			g.recordError(requestedModel, http.StatusTooManyRequests, msg, wantStream(payload), 0, "", "", "", reqRealm, keyID)
			writeOpenAIError(w, http.StatusTooManyRequests, msg, "rate_limit_error", time.Now().Unix()+2)
			return
		}
		defer g.releaseKeySlot(keyEntry.ID)
	}

	if !g.acquireChatSlot(r.Context()) {
		msg := fmt.Sprintf("gateway is at its concurrent chat limit (%d in flight); retry shortly", g.maxChatSlots)
		resetAt := time.Now().Unix() + 5
		g.recordError(requestedModel, http.StatusTooManyRequests, msg, wantStream(payload), 0, "", "", "", reqRealm, keyID)
		writeOpenAIErrorCode(w, http.StatusTooManyRequests, msg, "rate_limit_error", "pool_busy", resetAt)
		return
	}
	defer g.releaseChatSlot()

	g.inflight.Add(1)
	defer g.inflight.Add(-1)

	tStart := time.Now()
	isStream := wantStream(payload)

	pMode, pText := g.effectivePromptConfig(st)
	if err := protocol.NormalizeVisionImages(payload, st.ImageFormatPolicy); err != nil {
		g.recordError(requestedModel, http.StatusUnsupportedMediaType, err.Error(), isStream, time.Since(tStart).Milliseconds(), "", "", "", reqRealm, keyID)
		writeOpenAIError(w, http.StatusUnsupportedMediaType, err.Error(), "invalid_request_error", 0)
		return
	}
	payload = protocol.ApplyModelReasoningEffort(payload, st.ModelAliases, toProtocolEffortRules(st.ModelReasoningEfforts))
	upstreamBody, model, effort := protocol.BuildUpstreamBody(payload, st.ModelAliases, pMode, pText)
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
		res := protocol.StreamChatSSE(r.Context(), resp.Body, w, flusher, model, tStart, idleTimeout)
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

	chatObj, res := protocol.AggregateChatNonStream(r.Context(), resp.Body, model, tStart, idleTimeout)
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
	writeJSON(w, http.StatusOK, chatObj)
}

type upstreamOpenError struct {
	status     int
	message    string
	errType    string
	errCode    any
	resetAt    int64
	accountUID string
	proxySlot  string
	proxyExit  string
	isRateLim  bool
}

func (g *Gateway) openUpstreamWithFallback(
	ctx context.Context,
	st *config.Settings,
	upstreamBody map[string]any,
	model, realm string,
	allowFallback bool,
	sessionKey string,
	pageSpec *account.PageSpec,
	allowed map[string]bool,
	pinnedAcc *account.Account,
) (*http.Response, account.AccountSnapshot, string, *upstreamOpenError) {
	resp, snap, err := g.openUpstream(ctx, st, upstreamBody, model, realm, sessionKey, pageSpec, allowed, pinnedAcc)
	if err == nil {
		return resp, snap, realm, nil
	}
	if allowFallback && pinnedAcc == nil && st.CrossRealmFallback && realm == "intl" && (err.isRateLim || err.status == http.StatusServiceUnavailable) {
		if g.pool.CountReady("cn", model, allowed) > 0 {
			resp2, snap2, err2 := g.openUpstream(ctx, st, upstreamBody, model, "cn", sessionKey, pageSpec, allowed, nil)
			if err2 == nil {
				return resp2, snap2, "cn", nil
			}
			return nil, account.AccountSnapshot{}, "cn", err2
		}
	}
	return nil, account.AccountSnapshot{}, realm, err
}

func (g *Gateway) openUpstream(
	ctx context.Context,
	st *config.Settings,
	upstreamBody map[string]any,
	model, realm, sessionKey string,
	pageSpec *account.PageSpec,
	allowed map[string]bool,
	pinnedAcc *account.Account,
) (*http.Response, account.AccountSnapshot, *upstreamOpenError) {
	turnRequestID := identity.NewMessageID()
	vscodeConvID := identity.NewMessageID()
	liveBasePresent := false
	if realm == "intl" && g.catalog != nil {
		liveBasePresent, _ = g.catalog.HasLiveModel("intl", model)
	}
	if aliased := protocol.IntlModelAliasAdaptive(model, realm, liveBasePresent); aliased != model {
		model = aliased
		cp := make(map[string]any, len(upstreamBody))
		for k, v := range upstreamBody {
			cp[k] = v
		}
		cp["model"] = model
		upstreamBody = cp
	}
	headerTimeout := time.Duration(st.HeaderTimeoutSec) * time.Second
	if headerTimeout <= 0 {
		headerTimeout = time.Duration(config.DefaultHeaderTimeoutSec) * time.Second
	}

	readyTotal := 1
	if pinnedAcc == nil {
		readyTotal = g.pool.CountReady(realm, model, allowed)
		if readyTotal < 1 {
			readyTotal = 1
		}
	}
	maxAttempts := readyTotal + 1
	if pinnedAcc != nil {
		maxAttempts = 2
	} else if maxAttempts < 2 {
		maxAttempts = 2
	}

	var (
		encodedStd     []byte
		encodedCLI     []byte
		gzippedStd     []byte
		gzippedCLI     []byte
		encodedStdDone bool
		encodedCLIDone bool
	)

	tried := make(map[string]bool)
	refreshed := make(map[string]bool)
	charged := make(map[string]bool)
	egressWaited := make(map[string]time.Duration)
	var (
		refreshUID       string
		transientHits    int
		rescueStage        protocol.RescueStage
		rescueFromCache    bool
		rescueCacheRetried bool
		rescueKey          string
		rescueBudgetUsed   int
		origUpstreamBody = upstreamBody
		lastErr          *upstreamOpenError
	)

	// v2.3.3 11-128 content rescue cache lookup (only hash when cache is non-empty and mode allows rescue).
	pm := strings.ToLower(strings.TrimSpace(st.PromptMode))
	rescueAllowed := pm == "" || pm == "passthrough" || pm == "append"
	if rescueAllowed && g.rescueCache != nil && !g.rescueCache.IsEmpty() {
		rescueKey = protocol.RescueFingerprint(realm, model, pm, origUpstreamBody)
		if cachedStage := g.rescueCache.Get(rescueKey); cachedStage != protocol.RescueNone {
			rescueStage = cachedStage
			rescueFromCache = true
			upstreamBody = protocol.ApplyRescueStage(origUpstreamBody, rescueStage)
		}
	}

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return nil, account.AccountSnapshot{}, &upstreamOpenError{
				status:  499,
				message: "client canceled request",
				errType: "invalid_request_error",
			}
		}

		var acc *account.Account
		if pinnedAcc != nil {
			if !tried[pinnedAcc.UID] {
				acc = pinnedAcc
				acc.Inflight.Add(1)
			}
		} else if refreshUID != "" {
			acc = g.pool.Get(refreshUID)
			refreshUID = ""
			if acc != nil {
				acc.Inflight.Add(1)
			}
		} else {
			acc = g.pool.PickForSession(realm, sessionKey, model, tried, pageSpec, allowed, st.AccountMaxConcurrent)
		}

		if acc == nil && pinnedAcc == nil && transientHits > 0 && transientHits <= 2 {
			clear(tried)
			sleepDur := time.Duration(min(transientHits*1500, 3000)) * time.Millisecond
			select {
			case <-time.After(sleepDur):
			case <-ctx.Done():
				return nil, account.AccountSnapshot{}, &upstreamOpenError{status: 499, message: "client canceled"}
			}
			acc = g.pool.PickForSession(realm, sessionKey, model, tried, pageSpec, allowed, st.AccountMaxConcurrent)
		}
		if acc == nil {
			break
		}

		snap := acc.Snapshot()
		tried[snap.UID] = true
		prod := identity.NormalizeProduct(snap.Product)
		isCLI := prod == identity.ProductCLI
		isVSCode := prod == identity.ProductVSCode
		useGzip := isCLI || isVSCode

		var reqBytes []byte
		var encErr error
		if isCLI {
			if !encodedCLIDone {
				encodedCLI, encErr = protocol.EncodeCompactJSON(upstreamBody, true)
				if encErr == nil {
					gzippedCLI, encErr = identity.GzipBody(encodedCLI)
				}
				encodedCLIDone = true
			}
			reqBytes = gzippedCLI
		} else {
			if !encodedStdDone {
				encodedStd, encErr = protocol.EncodeCompactJSON(upstreamBody, false)
				encodedStdDone = true
			}
			if encErr == nil && useGzip {
				if len(gzippedStd) == 0 {
					gzippedStd, encErr = identity.GzipBody(encodedStd)
				}
				reqBytes = gzippedStd
			} else {
				reqBytes = encodedStd
			}
		}
		if encErr != nil {
			g.pool.ReleaseSlot(snap.UID)
			return nil, account.AccountSnapshot{}, &upstreamOpenError{
				status:  http.StatusInternalServerError,
				message: "failed to encode upstream body: " + encErr.Error(),
				errType: "server_error",
			}
		}

		baseURL, defaultDomain := g.upstreamBaseFn(snap.Realm, prod)
		chatURL := strings.TrimRight(baseURL, "/") + identity.ChatPath

		convID := ""
		if isVSCode {
			convID = vscodeConvID
		} else if sessionKey != "" {
			convID = identity.ConversationIDFor(snap.UID, sessionKey)
		}

		idHeaders := identity.BuildChatHeaders(identity.ChatHeaderOpts{
			Product:        prod,
			Realm:          snap.Realm,
			UID:            snap.UID,
			Token:          snap.AccessToken,
			Domain:         defaultDomain,
			EnterpriseID:   snap.EnterpriseID,
			TenantID:       snap.EnterpriseID,
			Model:          model,
			SessionKey:     sessionKey,
			TurnRequestID:  turnRequestID,
			ConversationID: convID,
			PrivateData:    st.IdentityPrivateData,
			DeviceToken:    st.DeviceToken,
			Versions:       st.IdentityVersions,
			GzipBody:       useGzip,
		})
		upHeaders := make([]upstream.HeaderPair, len(idHeaders))
		var convReqID string
		for i, h := range idHeaders {
			upHeaders[i] = upstream.HeaderPair{Key: h.Key, Value: h.Value}
			if h.Key == "X-Conversation-Request-ID" {
				convReqID = h.Value
			}
		}

		// When desktop chat compat is enabled, inject conversationRequestId onto the last user message (v2.1.5).
		if prod == identity.ProductDesktop && identity.DesktopChatCompatEnabled() && convReqID != "" {
			compatBody := identity.InjectConversationFields(upstreamBody, convReqID)
			if b, err := protocol.EncodeCompactJSON(compatBody, false); err == nil {
				reqBytes = b
			}
		}

		resp, err := g.clients.Do(ctx, snap.UID, snap.Proxy, http.MethodPost, chatURL, reqBytes, upHeaders, headerTimeout)
		proxyExit := upstream.EgressExitLabel(snap.Proxy)
		if err != nil {
			g.pool.ReleaseSlot(snap.UID)
			if errors.Is(err, context.Canceled) {
				return nil, account.AccountSnapshot{}, &upstreamOpenError{status: 499, message: "client canceled"}
			}
			g.pool.AffinityDemote(sessionKey, snap.UID)
			transientHits++
			if st.EgressBackoffEnabled {
				ek := snap.Realm + "|" + snap.Proxy
				wait, seen := egressWaited[ek]
				if !seen {
					wait = g.egress.NoteTransient(ek)
					egressWaited[ek] = wait
				}
				if wait > egressSleepMax {
					wait = egressSleepMax
				}
				g.logWarn("egress", "network error for %s (%s): %v; backoff %.1fs", shortUID(snap.UID), model, err, wait.Seconds())
				select {
				case <-time.After(wait):
				case <-ctx.Done():
					return nil, account.AccountSnapshot{}, &upstreamOpenError{status: 499, message: "client canceled"}
				}
			} else if !charged[snap.UID] {
				charged[snap.UID] = true
				g.pool.NoteFailure(snap.UID, err.Error())
			}
			lastErr = &upstreamOpenError{
				status:     http.StatusBadGateway,
				message:    "upstream request failed: " + err.Error(),
				errType:    "server_error",
				accountUID: snap.UID,
				proxySlot:  snap.ProxySlot,
				proxyExit:  proxyExit,
			}
			continue
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			g.pool.NoteSuccess(snap.UID, model)
			if rescueStage != protocol.RescueNone && !rescueFromCache && g.rescueCache != nil {
				if rescueKey == "" {
					rescueKey = protocol.RescueFingerprint(realm, model, pm, origUpstreamBody)
				}
				g.rescueCache.Set(rescueKey, rescueStage)
				g.logInfo("protocol", "11-128 rescue succeeded on stage=%s for %s (cached)", rescueStage.String(), model)
			}
			return resp, snap, nil
		}

		detailBytes, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyRead))
		_ = resp.Body.Close()
		detail := strings.TrimSpace(string(detailBytes))
		code := resp.StatusCode

		// Helper to step through the v2.3.3 3-stage 11-128 content rescue ladder
		// using its own independent rescue budget (no account cooling or rotation burned).
		// Scoped strictly to this request + per-fingerprint RescueCache (no global prompt degrade).
		tryAdvanceRescue := func() bool {
			if !rescueAllowed {
				return false
			}
			if rescueFromCache {
				if rescueCacheRetried {
					return false
				}
				// Cached stage got blocked: invalidate stale entry and retry original body once
				// without consuming the 3-stage ladder budget.
				if g.rescueCache != nil && rescueKey != "" {
					g.rescueCache.Delete(rescueKey)
				}
				rescueCacheRetried = true
				rescueFromCache = false
				rescueStage = protocol.RescueNone
				upstreamBody = origUpstreamBody
			} else if rescueBudgetUsed < 3 && rescueStage < protocol.RescueNeutralMinimal {
				rescueStage++
				upstreamBody = protocol.ApplyRescueStage(origUpstreamBody, rescueStage)
				rescueBudgetUsed++
			} else {
				return false
			}
			encodedStdDone = false
			encodedCLIDone = false
			gzippedStd = nil
			gzippedCLI = nil
			delete(tried, snap.UID)
			if pinnedAcc == nil {
				refreshUID = snap.UID
			}
			attempt-- // independent rescue budget: does not consume account rotation attempts
			g.logWarn("protocol", "upstream %d (11-128 rescue) for %s -> stage=%s", code, model, rescueStage.String())
			return true
		}

		switch {
		case code == http.StatusTooManyRequests:
			g.pool.ReleaseSlot(snap.UID)
			if protocol.BalanceIsExhausted(detail) {
				// v2.2.4 PR #34: HTTP 429 + code 14018 / credit exhaustion -> balance-cool until 04:00.
				g.pool.NoteBalanceCooled(snap.UID, detail)
				g.pool.AffinityDemote(sessionKey, snap.UID)
				g.logWarn("accounts", "account %s credit exhausted (429/14018), balance-protected until 04:00", shortUID(snap.UID))
				lastErr = &upstreamOpenError{
					status:     http.StatusPaymentRequired,
					message:    "upstream 429 (balance exhausted): " + detail,
					errType:    "invalid_request_error",
					accountUID: snap.UID,
					proxySlot:  snap.ProxySlot,
					proxyExit:  proxyExit,
				}
				continue
			}
			resetAt, hasReset := protocol.ParseRateLimitReset(detail)
			if protocol.RateLimitIsAccountLevel(detail, hasReset) {
				wait := g.pool.NoteAccountSoftRate(snap.UID, detail)
				g.logWarn("accounts", "account %s soft-rate limited (429), cooling %.0fs", shortUID(snap.UID), wait.Seconds())
			} else {
				isCap := protocol.RateLimitIsCap(detail)
				g.pool.NoteModelRateLimit(snap.UID, model, detail, resetAt, isCap)
				g.logWarn("accounts", "account %s throttled on %s (429 cap=%v)", shortUID(snap.UID), model, isCap)
			}
			g.pool.AffinityDemote(sessionKey, snap.UID)
			resetInt := int64(resetAt)
			if resetInt <= 0 {
				resetInt = time.Now().Unix() + 60
			}
			lastErr = &upstreamOpenError{
				status:     http.StatusTooManyRequests,
				message:    "upstream 429: " + detail,
				errType:    "rate_limit_error",
				resetAt:    resetInt,
				accountUID: snap.UID,
				proxySlot:  snap.ProxySlot,
				proxyExit:  proxyExit,
				isRateLim:  true,
			}
			continue

		case code == http.StatusForbidden:
			g.pool.ReleaseSlot(snap.UID)
			if protocol.RestrictionIsAccountLevel(detail) {
				// Cool down ONLY this account for 24 hours and rotate to another healthy account.
				g.pool.AffinityDemote(sessionKey, snap.UID)
				g.pool.NoteRestricted(snap.UID, detail, 0)
				g.logWarn("accounts", "account %s got 403 (11140); cooling 24h and rotating", shortUID(snap.UID))
				lastErr = &upstreamOpenError{
					status:     http.StatusForbidden,
					message:    "upstream 403: " + detail,
					errType:    "invalid_request_error",
					accountUID: snap.UID,
					proxySlot:  snap.ProxySlot,
					proxyExit:  proxyExit,
				}
				continue
			}
			// Content-review / 11-128 channel block: run 3-stage rescue on the SAME account.
			// If rescue is exhausted or disallowed, return 403 immediately without cooling
			// this account or rotating across the rest of the healthy pool.
			if protocol.IsContentRescueError(code, detail) {
				if tryAdvanceRescue() {
					continue
				}
				g.logWarn("protocol", "upstream 403 (11-128) rescue exhausted for %s; returning 403 without cooling account %s", model, shortUID(snap.UID))
				return nil, account.AccountSnapshot{}, &upstreamOpenError{
					status:     http.StatusForbidden,
					message:    "upstream 403: " + detail,
					errType:    "invalid_request_error",
					accountUID: snap.UID,
					proxySlot:  snap.ProxySlot,
					proxyExit:  proxyExit,
				}
			}
			g.pool.AffinityDemote(sessionKey, snap.UID)
			g.pool.NoteRestricted(snap.UID, detail, 0)
			g.logWarn("accounts", "account %s got 403; cooling 24h and rotating", shortUID(snap.UID))
			lastErr = &upstreamOpenError{
				status:     http.StatusForbidden,
				message:    "upstream 403: " + detail,
				errType:    "invalid_request_error",
				accountUID: snap.UID,
				proxySlot:  snap.ProxySlot,
				proxyExit:  proxyExit,
			}
			continue

		case code == http.StatusPaymentRequired:
			g.pool.ReleaseSlot(snap.UID)
			g.pool.NoteBalanceCooled(snap.UID, detail)
			g.pool.AffinityDemote(sessionKey, snap.UID)
			g.logWarn("accounts", "account %s out of credits (402), rotating", shortUID(snap.UID))
			lastErr = &upstreamOpenError{
				status:     http.StatusPaymentRequired,
				message:    "upstream 402: " + detail,
				errType:    "invalid_request_error",
				accountUID: snap.UID,
				proxySlot:  snap.ProxySlot,
				proxyExit:  proxyExit,
			}
			continue

		case code == http.StatusUnauthorized:
			g.pool.ReleaseSlot(snap.UID)
			g.pool.AffinityDemote(sessionKey, snap.UID)
			if !refreshed[snap.UID] && !snap.IsAPIKey {
				refreshed[snap.UID] = true
				ok, refErr := g.billing.RefreshAccountToken(ctx, snap.UID)
				if refErr == nil && ok {
					g.logInfo("auth", "account %s HTTP 401 refreshed; retrying same account", shortUID(snap.UID))
					delete(tried, snap.UID)
					refreshUID = snap.UID
					continue
				}
				g.logWarn("auth", "account %s HTTP 401 refresh failed: %v", shortUID(snap.UID), refErr)
			}
			if !charged[snap.UID] {
				charged[snap.UID] = true
				g.pool.NoteFailure(snap.UID, "HTTP 401")
			}
			lastErr = &upstreamOpenError{
				status:     http.StatusUnauthorized,
				message:    "upstream 401: " + detail,
				errType:    "authentication_error",
				accountUID: snap.UID,
				proxySlot:  snap.ProxySlot,
				proxyExit:  proxyExit,
			}
			continue

		case code == http.StatusBadRequest:
			g.pool.ReleaseSlot(snap.UID)
			if protocol.IsContentRescueError(code, detail) && tryAdvanceRescue() {
				continue
			}
			return nil, account.AccountSnapshot{}, &upstreamOpenError{
				status:     http.StatusBadRequest,
				message:    "upstream 400: " + detail,
				errType:    "invalid_request_error",
				accountUID: snap.UID,
				proxySlot:  snap.ProxySlot,
				proxyExit:  proxyExit,
			}

		case code >= 500:
			g.pool.ReleaseSlot(snap.UID)
			errCode, hasCode := protocol.UpstreamErrorCode(detail)
			if hasCode && protocol.IsModelScopedErrorCode(errCode) {
				return nil, account.AccountSnapshot{}, &upstreamOpenError{
					status:     code,
					message:    fmt.Sprintf("upstream %d: %s", code, detail),
					errType:    "server_error",
					accountUID: snap.UID,
					proxySlot:  snap.ProxySlot,
					proxyExit:  proxyExit,
				}
			}
			transientHits++
			g.pool.AffinityDemote(sessionKey, snap.UID)
			if st.EgressBackoffEnabled && (code == 502 || code == 503 || code == 504) {
				ek := snap.Realm + "|" + snap.Proxy
				wait, seen := egressWaited[ek]
				if !seen {
					wait = g.egress.NoteTransient(ek)
					egressWaited[ek] = wait
				}
				if wait > egressSleepMax {
					wait = egressSleepMax
				}
				select {
				case <-time.After(wait):
				case <-ctx.Done():
					return nil, account.AccountSnapshot{}, &upstreamOpenError{status: 499, message: "client canceled"}
				}
			} else if code == http.StatusInternalServerError && !hasCode {
				// v2.5.2 (PR #94): stateless HTTP 500 without upstream business code —
				// do not charge failure or cool down the account; rotate and schedule a
				// deduplicated background OAuth refresh in 60s.
				g.logWarn("accounts", "upstream 500 for %q (code -), not charging %s; token refresh scheduled in 60s", model, shortUID(snap.UID))
				g.schedule500TokenRefresh(acc)
			} else if !charged[snap.UID] {
				charged[snap.UID] = true
				g.pool.NoteFailure(snap.UID, fmt.Sprintf("HTTP %d", code))
			}
			lastErr = &upstreamOpenError{
				status:     code,
				message:    fmt.Sprintf("upstream %d: %s", code, detail),
				errType:    "server_error",
				accountUID: snap.UID,
				proxySlot:  snap.ProxySlot,
				proxyExit:  proxyExit,
			}
			continue

		default:
			g.pool.ReleaseSlot(snap.UID)
			return nil, account.AccountSnapshot{}, &upstreamOpenError{
				status:     code,
				message:    fmt.Sprintf("upstream %d: %s", code, detail),
				errType:    "server_error",
				accountUID: snap.UID,
				proxySlot:  snap.ProxySlot,
				proxyExit:  proxyExit,
			}
		}
	}

	if lastErr != nil {
		return nil, account.AccountSnapshot{}, lastErr
	}
	if pinnedAcc == nil {
		busyCnt, mcCnt, earliestReset := g.pool.DiagnoseUnavailable(realm, model, allowed, st.AccountMaxConcurrent)
		if busyCnt > 0 {
			// v2.4.1: all usable accounts are busy at concurrency cap -> 429 pool_busy + Retry-After: 5.
			resetAt := time.Now().Unix() + 5
			return nil, account.AccountSnapshot{}, &upstreamOpenError{
				status:    http.StatusTooManyRequests,
				message:   fmt.Sprintf("every usable account in realm %q is already at its concurrency limit (%d busy); retry shortly", realm, busyCnt),
				errType:   "rate_limit_error",
				errCode:   "pool_busy",
				resetAt:   resetAt,
				isRateLim: true,
			}
		}
		if mcCnt > 0 && earliestReset > float64(time.Now().Unix()) {
			wait := int64(earliestReset) - time.Now().Unix()
			if wait < 1 {
				wait = 1
			}
			return nil, account.AccountSnapshot{}, &upstreamOpenError{
				status:    http.StatusTooManyRequests,
				message:   fmt.Sprintf("every candidate account is waiting for upstream %q cooldown to reset (%d account(s), earliest in %ds)", model, mcCnt, wait),
				errType:   "rate_limit_error",
				resetAt:   time.Now().Unix() + wait,
				isRateLim: true,
			}
		}
	}
	return nil, account.AccountSnapshot{}, &upstreamOpenError{
		status:  http.StatusServiceUnavailable,
		message: fmt.Sprintf("no healthy account available in realm %q for model %q", realm, model),
		errType: "server_error",
	}
}

// schedule500TokenRefresh schedules a deduplicated background OAuth refresh after
// refresh500Delay (60s) when an account receives a stateless upstream HTTP 500 (v2.5.2).
func (g *Gateway) schedule500TokenRefresh(acc *account.Account) {
	if acc == nil || acc.IsAPIKey() || g.billing == nil {
		return
	}
	snap := acc.ViewSnapshot()
	if !snap.Enabled || snap.TokenExpired || strings.TrimSpace(snap.RefreshToken) == "" {
		return
	}
	g.refresh500Mu.Lock()
	if g.refresh500Pending == nil {
		g.refresh500Pending = make(map[string]bool)
	}
	if g.refresh500Pending[snap.UID] {
		g.refresh500Mu.Unlock()
		return
	}
	g.refresh500Pending[snap.UID] = true
	delay := g.refresh500Delay
	if delay <= 0 {
		delay = 60 * time.Second
	}
	g.refresh500Mu.Unlock()

	uid := snap.UID
	time.AfterFunc(delay, func() {
		defer func() {
			g.refresh500Mu.Lock()
			delete(g.refresh500Pending, uid)
			g.refresh500Mu.Unlock()
		}()
		cur := g.pool.Get(uid)
		if cur == nil || cur.IsAPIKey() || g.billing == nil {
			return
		}
		cs := cur.ViewSnapshot()
		if !cs.Enabled || cs.TokenExpired || strings.TrimSpace(cs.RefreshToken) == "" {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if ok, err := g.billing.RefreshAccountToken(ctx, uid); err != nil {
			g.logWarn("accounts", "deferred 500 token refresh for %s failed: %v", shortUID(uid), err)
		} else if ok {
			g.logInfo("accounts", "deferred 500 token refresh succeeded for %s", shortUID(uid))
		}
	})
}

func (g *Gateway) recordCompleted(
	model, requestedModel string,
	stream bool,
	outcome string,
	wallMS int64,
	res protocol.StreamResult,
	fp protocol.PromptFingerprint,
	snap account.AccountSnapshot,
	proxyExit, realm, keyID, effort string,
) {
	pTok, cTok, rTok, cacheTok, totTok, credit, hasUsage := usage.ExtractUsageFields(res.Usage)
	row := usage.Row{
		At:               float64(time.Now().UnixNano()) / 1e9,
		ISO:              time.Now().Format("2006-01-02T15:04:05"),
		Model:            model,
		RequestedModel:   requestedModel,
		Stream:           stream,
		Outcome:          outcome,
		Kind:             "chat",
		ElapsedMS:        &wallMS,
		UsageMissing:     !hasUsage,
		PromptTokens:     pTok,
		CompletionTokens: cTok,
		ReasoningTokens:  rTok,
		CachedTokens:     cacheTok,
		TotalTokens:      totTok,
		Credit:           credit,
		MsgsSHA:          fp.MsgsSHA,
		NMsgs:            fp.NMsgs,
		SystemSHA:        fp.SystemSHA,
		PrefixSHA:        fp.PrefixSHA,
		Account:          snap.UID,
		ProxySlot:        snap.ProxySlot,
		ProxyExit:        proxyExit,
		Realm:            realm,
		Key:              keyID,
		ReasoningEffort:  effort,
	}
	if res.HasFirst {
		first := res.FirstMS
		gen := wallMS - first
		if gen < 0 {
			gen = 0
		}
		row.TTFTMS = &first
		row.GenMS = &gen
	}
	if outcome == "completed" {
		if g.liveUsage != nil {
			g.liveUsage.Record(totTok)
		}
		if snap.UID != "" {
			g.schedulePostChatCreditsRefresh(snap.UID)
		}
	}
	g.usageWriter.Record(row)
}

// schedulePostChatCreditsRefresh triggers a debounced background credits fetch
// after an account finishes a chat request, strictly capped per UID by cooldown
// (default 60s) and delayed ~3s so upstream billing settles before querying.
func (g *Gateway) schedulePostChatCreditsRefresh(uid string) {
	if uid == "" || g.billing == nil || g.pool == nil || g.store == nil {
		return
	}
	if !g.store.Snapshot().CreditsRefreshAfterChat {
		return
	}
	acc := g.pool.Get(uid)
	if acc == nil {
		return
	}
	vs := acc.ViewSnapshot()
	if !vs.Enabled || vs.TokenExpired || vs.AccessToken == "" {
		return
	}

	now := time.Now()
	g.postChatCreditMu.Lock()
	if g.postChatCreditPending == nil {
		g.postChatCreditPending = make(map[string]bool)
	}
	if g.postChatCreditLast == nil {
		g.postChatCreditLast = make(map[string]time.Time)
	}
	cooldown := g.postChatCreditCooldown
	if cooldown <= 0 {
		cooldown = 60 * time.Second
	}
	delay := g.postChatCreditDelay
	if delay < 0 {
		delay = 3 * time.Second
	}
	if g.postChatCreditPending[uid] {
		g.postChatCreditMu.Unlock()
		return
	}
	if last, ok := g.postChatCreditLast[uid]; ok && now.Sub(last) < cooldown {
		g.postChatCreditMu.Unlock()
		return
	}
	g.postChatCreditPending[uid] = true
	stopCh := g.postChatCreditStop
	sem := g.postChatCreditSem
	g.postChatCreditMu.Unlock()

	go func() {
		defer func() {
			g.postChatCreditMu.Lock()
			delete(g.postChatCreditPending, uid)
			g.postChatCreditMu.Unlock()
		}()
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-stopCh:
				timer.Stop()
				return
			}
		}
		if sem != nil {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-stopCh:
				return
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, err := g.billing.FetchCredits(ctx, uid)
		doneAt := time.Now()
		g.postChatCreditMu.Lock()
		if err != nil {
			// Back off longer on failure to avoid spamming billing
			low := strings.ToLower(err.Error())
			if strings.Contains(low, "401") || strings.Contains(low, "403") || strings.Contains(low, "12153") {
				g.postChatCreditLast[uid] = doneAt.Add(29 * time.Minute)
			} else {
				g.postChatCreditLast[uid] = doneAt.Add(2 * time.Minute)
			}
		} else {
			g.postChatCreditLast[uid] = doneAt
		}
		g.postChatCreditMu.Unlock()
		if err == nil && g.sched != nil {
			g.sched.RecordExternalCreditsRefresh(uid)
		}
	}()
}

func (g *Gateway) recordError(model string, status int, msg string, stream bool, elapsedMS int64, acctUID, proxySlot, proxyExit, realm, keyID string) {
	if len(msg) > 200 {
		msg = msg[:200]
	}
	el := elapsedMS
	g.usageWriter.Record(usage.Row{
		At:        float64(time.Now().UnixNano()) / 1e9,
		ISO:       time.Now().Format("2006-01-02T15:04:05"),
		Model:     model,
		Stream:    stream,
		Outcome:   "failed",
		Kind:      "chat",
		ElapsedMS: &el,
		Account:   acctUID,
		ProxySlot: proxySlot,
		ProxyExit: proxyExit,
		Realm:     realm,
		Key:       keyID,
		Status:    status,
		Error:     msg,
	})
}

func (g *Gateway) isPromptDegraded() bool {
	until := g.degradeUntil.Load()
	return until > 0 && time.Now().Unix() < until
}

func (g *Gateway) triggerPromptDegrade() {
	now := time.Now()
	nextMidnight := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, now.Location())
	g.degradeUntil.Store(nextMidnight.Unix())
}

func (g *Gateway) effectivePromptConfig(st *config.Settings) (string, string) {
	pm := strings.ToLower(strings.TrimSpace(st.PromptMode))
	if g.isPromptDegraded() && (pm == "" || pm == "passthrough" || pm == "append") {
		return "replace", protocol.DefaultSystemPrompt
	}
	return st.PromptMode, st.CustomPrompt
}

func degradeUpstreamSystemPrompt(body map[string]any) map[string]any {
	cp := make(map[string]any, len(body))
	for k, v := range body {
		cp[k] = v
	}
	msgs, _ := body["messages"].([]any)
	out := make([]any, 0, len(msgs)+1)
	out = append(out, map[string]any{"role": "system", "content": protocol.DefaultSystemPrompt})
	for _, m := range msgs {
		if mm, ok := m.(map[string]any); ok {
			if role, _ := mm["role"].(string); role == "system" || role == "developer" {
				continue
			}
		}
		out = append(out, m)
	}
	cp["messages"] = out
	return cp
}

func (g *Gateway) findAccountByRef(ref string) *account.Account {
	if acc := g.pool.Get(ref); acc != nil {
		return acc
	}
	low := strings.ToLower(strings.TrimSpace(ref))
	for _, a := range g.pool.ListSnapshot() {
		if strings.HasPrefix(strings.ToLower(a.UID), low) || strings.EqualFold(a.Nickname, ref) {
			return a
		}
	}
	return nil
}

func (g *Gateway) acquireChatSlot(ctx context.Context) bool {
	select {
	case g.chatSlots <- struct{}{}:
		return true
	default:
	}
	timer := time.NewTimer(g.slotWait)
	defer timer.Stop()
	select {
	case g.chatSlots <- struct{}{}:
		return true
	case <-timer.C:
		return false
	case <-ctx.Done():
		return false
	}
}

func (g *Gateway) releaseChatSlot() {
	select {
	case <-g.chatSlots:
	default:
	}
}

func (g *Gateway) acquireKeySlot(keyID string, limit int) bool {
	g.keyMu.Lock()
	defer g.keyMu.Unlock()
	if g.keyInflight[keyID] >= limit {
		return false
	}
	g.keyInflight[keyID]++
	return true
}

func (g *Gateway) releaseKeySlot(keyID string) {
	g.keyMu.Lock()
	defer g.keyMu.Unlock()
	if g.keyInflight[keyID] > 1 {
		g.keyInflight[keyID]--
	} else {
		delete(g.keyInflight, keyID)
	}
}

func extractBearerOrAPIKey(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	if xk := strings.TrimSpace(r.Header.Get("X-API-Key")); xk != "" {
		return xk
	}
	return ""
}

func modelAllowedByKey(allowed []string, model string) bool {
	for _, pat := range allowed {
		if pat == "*" || strings.EqualFold(pat, model) {
			return true
		}
		if matched, _ := filepath.Match(strings.ToLower(pat), strings.ToLower(model)); matched {
			return true
		}
	}
	return false
}

func wantStream(payload map[string]any) bool {
	b, _ := payload["stream"].(bool)
	return b
}

func shortUID(uid string) string {
	if len(uid) > 8 {
		return uid[:8]
	}
	return uid
}

func numberFromAny(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func writeOpenAIError(w http.ResponseWriter, status int, message, errType string, resetAt int64) {
	writeOpenAIErrorCode(w, status, message, errType, status, resetAt)
}

func writeOpenAIErrorCode(w http.ResponseWriter, status int, message, errType string, errCode any, resetAt int64) {
	if errType == "" {
		errType = "server_error"
	}
	if errCode == nil || errCode == "" {
		errCode = status
	}
	errObj := map[string]any{
		"message": message,
		"type":    errType,
		"code":    errCode,
	}
	if resetAt > 0 {
		errObj["reset_at"] = resetAt
		retryAfter := resetAt - time.Now().Unix()
		if retryAfter < 1 {
			retryAfter = 1
		}
		w.Header().Set("Retry-After", strconv.FormatInt(retryAfter, 10))
	}
	writeJSON(w, status, map[string]any{"error": errObj})
}

func envInt(key string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return v
}

func main() {
	hostFlag := flag.String("host", "", "listen host (env HOST, default 0.0.0.0)")
	portFlag := flag.Int("port", 0, "listen port (env PORT, default 7863)")
	accountsFlag := flag.String("accounts-dir", "", "accounts directory (env WB_ACCOUNTS_DIR)")
	usageFlag := flag.String("usage-dir", "", "usage directory (env WB_USAGE_DIR)")
	dashFlag := flag.String("dashboard-html", "", "path to dashboard.html (env WB_DASHBOARD_HTML)")
	controlFlag := flag.String("control-plane", "", "optional fallback control plane URL (env WB_CONTROL_PLANE_URL)")
	apiKeyFlag := flag.String("api-key", "", "fallback API key (env API_KEY / WB_PROXY_KEY)")
	realmFlag := flag.String("realm", "", "default realm cn/intl (env WB_PROXY_DEFAULT_REALM)")
	maxChatFlag := flag.Int("max-concurrent-chat", 0, "max concurrent chats (env WB_MAX_CONCURRENT_CHAT)")
	noSchedFlag := flag.Bool("no-scheduler", false, "disable background scheduler loop")
	flag.Parse()

	host := *hostFlag
	if host == "" {
		host = strings.TrimSpace(os.Getenv("HOST"))
		if host == "" {
			host = "0.0.0.0"
		}
	}
	port := *portFlag
	if port <= 0 {
		port = envInt("PORT", 7863)
	}
	accountsDir := *accountsFlag
	if accountsDir == "" {
		accountsDir = strings.TrimSpace(os.Getenv("WB_ACCOUNTS_DIR"))
		if accountsDir == "" {
			accountsDir = "./accounts"
		}
	}
	usageDir := *usageFlag
	if usageDir == "" {
		usageDir = strings.TrimSpace(os.Getenv("WB_USAGE_DIR"))
		if usageDir == "" {
			usageDir = "./usage"
		}
	}
	dashPath := *dashFlag
	if dashPath == "" {
		dashPath = strings.TrimSpace(os.Getenv("WB_DASHBOARD_HTML"))
	}
	controlURL := *controlFlag
	if controlURL == "" {
		controlURL = strings.TrimSpace(os.Getenv("WB_CONTROL_PLANE_URL"))
	}
	envAPIKey := *apiKeyFlag
	if envAPIKey == "" {
		envAPIKey = strings.TrimSpace(os.Getenv("API_KEY"))
		if envAPIKey == "" {
			envAPIKey = strings.TrimSpace(os.Getenv("WB_PROXY_KEY"))
		}
	}
	realm := *realmFlag
	if realm == "" {
		realm = strings.TrimSpace(os.Getenv("WB_PROXY_DEFAULT_REALM"))
		if realm == "" {
			realm = "cn"
		}
	}
	maxChat := *maxChatFlag
	if maxChat <= 0 {
		maxChat = envInt("WB_MAX_CONCURRENT_CHAT", defaultMaxChatSlots)
	}
	slotWait := time.Duration(envInt("WB_CHAT_SLOT_WAIT", defaultSlotWaitSec)) * time.Second
	affMaxMsgs := envInt("WB_AFFINITY_MAX_MSGS", defaultAffMaxMsgs)
	affPageSize := envInt("WB_AFFINITY_PAGE_SIZE", defaultAffPageSize)

	logger := log.New(os.Stderr, "[wb-go] ", log.LstdFlags)
	gw, err := NewGateway(Options{
		AccountsDir:     accountsDir,
		UsageDir:        usageDir,
		DashboardPath:   dashPath,
		EnvAPIKey:       envAPIKey,
		DefaultRealm:    realm,
		ControlPlaneURL: controlURL,
		MaxChatSlots:    maxChat,
		SlotWait:        slotWait,
		AffinityMaxMsgs: affMaxMsgs,
		AffinityPageSz:  affPageSize,
		DisableSched:    *noSchedFlag,
		Logger:          logger,
	})
	if err != nil {
		logger.Fatalf("startup failed: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	gw.shutdownFn = stop
	gw.StartBackground(ctx)

	addr := net.JoinHostPort(host, strconv.Itoa(port))
	srv := &http.Server{
		Addr:              addr,
		Handler:           withPanelGzip(gw),
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		logger.Printf("shutting down gracefully...")
		shutCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		gw.Close()
	}()

	gw.logInfo("system", "%s listening on http://%s (standalone-go, realm=%s, accounts=%d/%d ready, max_chat=%d, dashboard=%q)",
		gatewayVersion, addr, realm,
		gw.pool.CountReady(realm, "", nil), gw.pool.TotalAccounts(realm),
		maxChat, gw.dashboardPath)

	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Fatalf("server error: %v", err)
	}
	<-shutdownDone
}

func toProtocolEffortRules(src map[string]config.ModelReasoningEffortRule) map[string]protocol.ReasoningEffortRule {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]protocol.ReasoningEffortRule, len(src))
	for k, v := range src {
		out[k] = protocol.ReasoningEffortRule{Effort: v.Effort, Force: v.Force}
	}
	return out
}
