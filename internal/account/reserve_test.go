package account

import (
	"os"
	"path/filepath"
	"testing"
)

func TestGlobalReserveAndPerAccountOverride(t *testing.T) {
	dir := t.TempDir()
	// Account 1: 50 credits remaining, inherits global reserve
	a1 := `{"uid":"u1","realm":"intl","accessToken":"tok1","enabled":true,"credits":{"remain":50,"size":1000}}`
	// Account 2: 50 credits remaining, explicit override 0 (drain to 0)
	a2 := `{"uid":"u2","realm":"intl","accessToken":"tok2","enabled":true,"reserveCreditsOverride":0,"credits":{"remain":50,"size":1000}}`
	// Account 3: 50 credits remaining, explicit override 100 (blocked even when global=0)
	a3 := `{"uid":"u3","realm":"intl","accessToken":"tok3","enabled":true,"reserveCreditsOverride":100,"credits":{"remain":50,"size":1000}}`
	for name, body := range map[string]string{
		"account-u1.json": a1,
		"account-u2.json": a2,
		"account-u3.json": a3,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	pool, err := NewPool(dir, nil)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}

	// Global reserve = 0 -> u1 and u2 ready, u3 blocked by override=100
	if got := pool.CountReady("intl", "", nil); got != 2 {
		t.Fatalf("global=0 CountReady=%d want 2", got)
	}

	// Global reserve = 100 -> u1 blocked by global, u3 blocked by override, ONLY u2 (override=0) ready!
	pool.SetReserveConfigFunc(func() int { return 100 })
	if got := pool.CountReady("intl", "", nil); got != 1 {
		t.Fatalf("global=100 CountReady=%d want 1", got)
	}
	picked := pool.PickForSession("intl", "claude-4.5-sonnet", "", nil, nil, nil, 0)
	if picked == nil || picked.UID != "u2" {
		t.Fatalf("expected u2 (override=0) to be picked under global reserve 100, got %v", picked)
	}
	pool.ReleaseSlot(picked.UID)
}
