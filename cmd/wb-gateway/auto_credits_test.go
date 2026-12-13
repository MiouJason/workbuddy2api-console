package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPostChatDebouncedCreditsRefreshCoalescesAndRespectsCooldown(t *testing.T) {
	var creditsHits atomic.Int64
	var totalHits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalHits.Add(1)
		// Count primary billing/credits query (not secondary tier probe)
		if !strings.Contains(strings.ToLower(r.URL.Path), "tier") && !strings.Contains(strings.ToLower(r.URL.Path), "package") {
			creditsHits.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"data":{"Response":{"Data":{"Accounts":[{"Balance":888,"Total":1000}]}}}}`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	// Enterprise ID skips extra intl tier probe so each FetchCredits does 1 clean billing request
	acct := `{"uid":"u-chat","realm":"intl","enterpriseId":"ent-1","accessToken":"tok1","enabled":true}`
	if err := os.WriteFile(filepath.Join(dir, "u-chat.json"), []byte(acct), 0o600); err != nil {
		t.Fatal(err)
	}

	gw, err := NewGateway(Options{
		AccountsDir:  dir,
		UsageDir:     t.TempDir(),
		EnvAPIKey:    "k1",
		DisableSched: true,
	})
	if err != nil {
		t.Fatalf("NewGateway: %v", err)
	}
	defer gw.Close()

	gw.billing.SetEndpointOverrides(
		func(string) string { return srv.URL },
		func(string, string) (string, string) { return srv.URL, "www.workbuddy.ai" },
		func(string) string { return srv.URL },
	)
	gw.postChatCreditDelay = 40 * time.Millisecond
	gw.postChatCreditCooldown = 5 * time.Second

	// Burst 5 completions rapidly -> must coalesce into exactly 1 billing request!
	for i := 0; i < 5; i++ {
		gw.schedulePostChatCreditsRefresh("u-chat")
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if totalHits.Load() >= 1 && gw.sched.LastCreditsRefreshTime() != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := totalHits.Load(); got != 1 {
		t.Fatalf("expected exactly 1 coalesced billing hit, got total=%d credits=%d", got, creditsHits.Load())
	}

	// Trigger again inside 5s cooldown -> must NOT fire a 2nd request
	gw.schedulePostChatCreditsRefresh("u-chat")
	time.Sleep(120 * time.Millisecond)
	if got := totalHits.Load(); got != 1 {
		t.Fatalf("expected cooldown to block 2nd hit, got %d", got)
	}
}
