package scheduler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"workbuddy2api-go/internal/account"
	"workbuddy2api-go/internal/billing"
	"workbuddy2api-go/internal/identity"
	"workbuddy2api-go/internal/tasks"
	"workbuddy2api-go/internal/upstream"
)

func writeJSONFile(t *testing.T, path string, obj map[string]any) {
	t.Helper()
	b, err := json.MarshalIndent(obj, "", "  ")
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestSchedulerStatusAndTogglePersistence(t *testing.T) {
	acctDir := t.TempDir()
	writeJSONFile(t, filepath.Join(acctDir, "settings.json"), map[string]any{
		"default_realm":         "cn",
		"credits_refresh_hours": 8,
	})

	pool, _ := account.NewPool(acctDir, nil)
	cp := upstream.NewClientPool()
	defer cp.Close()
	bc := billing.NewClient(cp, pool, nil, acctDir)
	runner := tasks.NewRunner(bc, pool, cp, tasks.NewActivityStore(t.TempDir()))

	sched := New(pool, bc, runner, acctDir)
	st := sched.Status()

	for _, key := range []string{"enabled", "running", "last_run", "next_run", "schedule", "daily_chat", "credits_refresher", "logs"} {
		if _, ok := st[key]; !ok {
			t.Fatalf("Status() missing key %q: %+v", key, st)
		}
	}
	if !asBoolAny(st["enabled"]) {
		t.Fatalf("expected scheduler enabled by default")
	}

	// Verify 2 random daily_chat slots 12 hours apart
	dc, _ := st["daily_chat"].(map[string]any)
	dcTimes, _ := dc["times"].([]string)
	if len(dcTimes) != 2 || !asBoolAny(dc["random"]) {
		t.Fatalf("expected 2 random daily_chat slots, got %+v", dc)
	}
	h1, m1, ok1 := parseHHMM(dcTimes[0])
	h2, m2, ok2 := parseHHMM(dcTimes[1])
	if !ok1 || !ok2 || m1 != m2 || (h2-h1) != 12 {
		t.Fatalf("random slots must be 12h apart with equal minutes: %v", dcTimes)
	}

	// Toggle off explicitly and verify persistence
	off := false
	stOff := sched.Toggle(&off)
	if asBoolAny(stOff["enabled"]) {
		t.Fatalf("Toggle(&false) expected enabled=false")
	}

	// Re-instantiate Scheduler from same dir -> retains disabled state and unknown settings
	sched2 := New(pool, bc, runner, acctDir)
	if asBoolAny(sched2.Status()["enabled"]) {
		t.Fatalf("persisted enabled=false was not restored")
	}
	// Flip with nil
	if !asBoolAny(sched2.Toggle(nil)["enabled"]) {
		t.Fatalf("Toggle(nil) should flip false -> true")
	}

	rawSettings := sched2.readSettingsJSON()
	if rawSettings["default_realm"] != "cn" {
		t.Fatalf("Toggle clobbered unrelated settings key: %+v", rawSettings)
	}
}

func TestSchedulerTriggerNowAndIsolatedSweep(t *testing.T) {
	var mu sync.Mutex
	pathsHit := make(map[string]int)
	doneCh := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		pathsHit[r.URL.Path]++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case account.RefreshPath:
			_, _ = w.Write([]byte(`{"code":0,"data":{"accessToken":"new-tok","refreshToken":"new-rt","expiresAt":4102444800}}`))
		case billing.CheckinPath:
			_, _ = w.Write([]byte(`{"code":0,"msg":"签到成功"}`))
		case "/v2/report":
			_, _ = w.Write([]byte(`{"code":0}`))
		case "/activity/growth/streak":
			_, _ = w.Write([]byte(`{"code":0,"data":{"streak":{"days":3},"makeup_cards":{"balance":0},"redemption_status":{"tiers":[]}}}`))
		case "/activity/growth/buddy/travel/status":
			_, _ = w.Write([]byte(`{"code":0,"data":{"state":"traveling"}}`))
		case "/v2/activity/growth/tasks":
			_, _ = w.Write([]byte(`{"code":0,"data":{"tasks":[]}}`))
		case "/activity/growth/lottery/summary":
			_, _ = w.Write([]byte(`{"code":0,"data":{"chances":0}}`))
		case "/v2/activity/growth/buddy/quota":
			_, _ = w.Write([]byte(`{"code":0,"data":{"affordable":0}}`))
		case identity.ChatPath:
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n"))
		default:
			_, _ = w.Write([]byte(`{"code":0,"data":{"Response":{"Data":{"Accounts":[]}}}}`))
		}
	}))
	defer srv.Close()

	acctDir := t.TempDir()
	// CN account with token expiring in 2 hours (within 24h keepalive lead)
	writeJSONFile(t, filepath.Join(acctDir, "cn-s1.json"), map[string]any{
		"uid":          "cn-s1",
		"nickname":     "CNSched",
		"realm":        "cn",
		"accessToken":  "tok-cn",
		"refreshToken": "rt-cn",
		"expiresAt":    time.Now().Add(2 * time.Hour).Unix(),
		"enabled":      true,
		"tasksEnabled": true,
	})
	// Intl account eligible for daily chat
	writeJSONFile(t, filepath.Join(acctDir, "intl-s1.json"), map[string]any{
		"uid":          "intl-s1",
		"nickname":     "IntlSched",
		"realm":        "intl",
		"accessToken":  "tok-intl",
		"refreshToken": "rt-intl",
		"expiresAt":    time.Now().Add(72 * time.Hour).Unix(),
		"enabled":      true,
		"tasksEnabled": true,
	})

	t.Setenv("WB_CN_CHAT_UPSTREAM", srv.URL)

	pool, _ := account.NewPool(acctDir, nil)
	cp := upstream.NewClientPool()
	defer cp.Close()
	bc := billing.NewClient(cp, pool, nil, acctDir)
	bc.SetEndpointOverrides(
		func(string) string { return srv.URL },
		func(string, string) (string, string) { return srv.URL, "copilot.tencent.com" },
		func(string) string { return srv.URL },
	)
	runner := tasks.NewRunner(bc, pool, cp, tasks.NewActivityStore(t.TempDir()))
	runner.SetStepGap(0)

	sched := New(pool, bc, runner, acctDir)
	sched.SetDelays(0, 0, 0)
	sched.SetLogSink(func(msg string) {
		if len(msg) > 0 {
			select {
			case doneCh <- struct{}{}:
			default:
			}
		}
	})

	trig := sched.TriggerNow(context.Background())
	if !asBoolAny(trig["ok"]) {
		t.Fatalf("TriggerNow failed: %+v", trig)
	}
	sched.wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if pathsHit[account.RefreshPath] < 1 {
		t.Fatalf("expected token refresh for expiring CN account, hits=%+v", pathsHit)
	}
	if pathsHit[billing.CheckinPath] < 1 {
		t.Fatalf("expected CN daily checkin hit, hits=%+v", pathsHit)
	}
	if pathsHit[identity.ChatPath] < 1 {
		t.Fatalf("expected intl daily chat hit, hits=%+v", pathsHit)
	}
	if cp.Size() < 2 {
		t.Fatalf("expected isolated transports for CN & intl accounts, got size=%d", cp.Size())
	}
}

func TestSchedulerCreditsRefresherPicksStalest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"data":{"Response":{"Data":{"Accounts":[]}}}}`))
	}))
	defer srv.Close()

	acctDir := t.TempDir()
	// Explicit 12h legacy setting to verify backwards-compatible hours TTL
	writeJSONFile(t, filepath.Join(acctDir, "settings.json"), map[string]any{
		"credits_refresh_hours": 12,
	})
	now := time.Now()
	// Fresh account (updated 1h ago)
	writeJSONFile(t, filepath.Join(acctDir, "u-fresh.json"), map[string]any{
		"uid": "u-fresh", "realm": "intl", "accessToken": "t1", "enabled": true,
		"credits": map[string]any{"updated_at": float64(now.Add(-1 * time.Hour).Unix())},
	})
	// Stale account (updated 24h ago)
	writeJSONFile(t, filepath.Join(acctDir, "u-stale.json"), map[string]any{
		"uid": "u-stale", "realm": "intl", "accessToken": "t2", "enabled": true,
		"credits": map[string]any{"updated_at": float64(now.Add(-24 * time.Hour).Unix())},
	})
	// Never-fetched account (infinitely stale)
	writeJSONFile(t, filepath.Join(acctDir, "u-never.json"), map[string]any{
		"uid": "u-never", "realm": "intl", "accessToken": "t3", "enabled": true,
	})

	pool, _ := account.NewPool(acctDir, nil)
	cp := upstream.NewClientPool()
	defer cp.Close()
	bc := billing.NewClient(cp, pool, nil, acctDir)
	bc.SetEndpointOverrides(
		func(string) string { return srv.URL },
		func(string, string) (string, string) { return srv.URL, "www.workbuddy.ai" },
		func(string) string { return srv.URL },
	)
	runner := tasks.NewRunner(bc, pool, cp, tasks.NewActivityStore(t.TempDir()))
	sched := New(pool, bc, runner, acctDir)

	// 1st visit picks never-fetched account
	if got := sched.RefreshStalestCreditsOnce(context.Background()); got != "u-never" {
		t.Fatalf("expected u-never first, got %q", got)
	}
	// 2nd visit picks 24h-stale account
	if got := sched.RefreshStalestCreditsOnce(context.Background()); got != "u-stale" {
		t.Fatalf("expected u-stale second, got %q", got)
	}
	// 3rd visit returns "" because u-fresh is within 12h TTL
	if got := sched.RefreshStalestCreditsOnce(context.Background()); got != "" {
		t.Fatalf("expected no stale accounts left, got %q", got)
	}
}

func TestSchedulerStartStopCleanShutdown(t *testing.T) {
	acctDir := t.TempDir()
	pool, _ := account.NewPool(acctDir, nil)
	cp := upstream.NewClientPool()
	defer cp.Close()
	bc := billing.NewClient(cp, pool, nil, acctDir)
	runner := tasks.NewRunner(bc, pool, cp, tasks.NewActivityStore(t.TempDir()))

	sched := New(pool, bc, runner, acctDir)
	sched.SetTickInterval(20 * time.Millisecond)
	sched.SetDelays(10*time.Millisecond, 0, 0)

	ctx, cancel := context.WithCancel(context.Background())
	sched.Start(ctx)
	time.Sleep(60 * time.Millisecond)
	cancel()
	sched.Stop()
}


func TestSchedulerCreditsAutoRefreshMinutesBatch(t *testing.T) {
	var hitsMu sync.Mutex
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsMu.Lock()
		hits++
		hitsMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"data":{"Response":{"Data":{"Accounts":[]}}}}`))
	}))
	defer srv.Close()

	acctDir := t.TempDir()
	writeJSONFile(t, filepath.Join(acctDir, "settings.json"), map[string]any{
		"credits_refresh_minutes": 5,
	})
	now := time.Now()
	writeJSONFile(t, filepath.Join(acctDir, "u-fresh.json"), map[string]any{
		"uid": "u-fresh", "realm": "intl", "accessToken": "t1", "enabled": true,
		"credits": map[string]any{"updated_at": float64(now.Add(-2 * time.Minute).Unix())},
	})
	writeJSONFile(t, filepath.Join(acctDir, "u-stale1.json"), map[string]any{
		"uid": "u-stale1", "realm": "intl", "accessToken": "t2", "enabled": true,
		"credits": map[string]any{"updated_at": float64(now.Add(-10 * time.Minute).Unix())},
	})
	writeJSONFile(t, filepath.Join(acctDir, "u-stale2.json"), map[string]any{
		"uid": "u-stale2", "realm": "intl", "accessToken": "t3", "enabled": true,
	})

	pool, _ := account.NewPool(acctDir, nil)
	cp := upstream.NewClientPool()
	defer cp.Close()
	bc := billing.NewClient(cp, pool, nil, acctDir)
	bc.SetEndpointOverrides(
		func(string) string { return srv.URL },
		func(string, string) (string, string) { return srv.URL, "www.workbuddy.ai" },
		func(string) string { return srv.URL },
	)
	runner := tasks.NewRunner(bc, pool, cp, tasks.NewActivityStore(t.TempDir()))
	sched := New(pool, bc, runner, acctDir)
	sched.SetDelays(0, 0, 0)

	// Batch sweep refreshes both stale accounts in one sweep and skips 2m-fresh u-fresh.
	if n := sched.RefreshStaleCreditsBatch(context.Background(), 10); n != 2 {
		t.Fatalf("expected 2 stale accounts refreshed in batch, got %d", n)
	}
	if n := sched.RefreshStaleCreditsBatch(context.Background(), 10); n != 0 {
		t.Fatalf("expected 0 stale accounts on immediate re-sweep, got %d", n)
	}
	if sched.LastCreditsRefreshTime() == "" {
		t.Fatalf("expected LastCreditsRefreshTime to be populated")
	}
}
