package pricing

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func almostEqual(a, b, tol float64) bool {
	return math.Abs(a-b) <= tol
}

func TestBuiltinCostCNYAndBands(t *testing.T) {
	eng := NewEngine("", "")

	if got := eng.USDCNY(); got != DefaultUSDCNY {
		t.Fatalf("expected default usd_cny=%v, got %v", DefaultUSDCNY, got)
	}

	// deepseek-v4.1-flash: hit=0.006, miss=0.045, output=0.5 (USD/1M), usd_cny=7.25
	// prompt=100000, cached=80000 -> uncached=20000, comp=10000
	// usd = (20000*0.045 + 80000*0.006 + 10000*0.5)/1e6 = (900 + 480 + 5000)/1e6 = 0.00638
	// cny = 0.00638 * 7.25 = 0.046255
	cny, known := eng.CostCNY("deepseek-v4.1-flash", 100_000, 10_000, 80_000)
	if !known {
		t.Fatal("expected deepseek-v4.1-flash to be known")
	}
	if !almostEqual(cny, 0.00638*7.25, 1e-9) {
		t.Fatalf("unexpected cny=%v want=%v", cny, 0.00638*7.25)
	}

	// Cached tokens > prompt tokens must clamp to prompt tokens (no negative uncached).
	cnyClamped, known := eng.CostCNY("glm-5.3", 1000, 0, 5000)
	if !known {
		t.Fatal("expected glm-5.3 to be known")
	}
	// glm-5.3 hit=0.076 -> 1000*0.076/1e6 * 7.25
	wantClamped := (1000.0 * 0.076 / 1e6) * 7.25
	if !almostEqual(cnyClamped, wantClamped, 1e-12) {
		t.Fatalf("clamped cny=%v want=%v", cnyClamped, wantClamped)
	}

	// Missing cache-hit rate (hunyuan-chat) falls back to miss rate (0.14).
	cnyHY, known := eng.CostCNY("hunyuan-chat", 1_000_000, 0, 500_000)
	if !known {
		t.Fatal("expected hunyuan-chat to be known")
	}
	if !almostEqual(cnyHY, 0.14*7.25, 1e-9) {
		t.Fatalf("hunyuan-chat cny=%v want=%v", cnyHY, 0.14*7.25)
	}

	// Variant suffix fallback on unknown suffix combination (e.g. glm-5.3-lkeap -> glm-5.3).
	cnyVar, known := eng.CostCNY("glm-5.3-lkeap", 1_000_000, 0, 0)
	if !known {
		t.Fatal("expected glm-5.3-lkeap to inherit from glm-5.3")
	}
	if !almostEqual(cnyVar, 0.08*7.25, 1e-9) {
		t.Fatalf("glm-5.3-lkeap cny=%v want=%v", cnyVar, 0.08*7.25)
	}

	// Unknown model returns (0, false).
	cnyUnk, known := eng.CostCNY("nonexistent-model-xyz", 1000, 1000, 0)
	if known || cnyUnk != 0 {
		t.Fatalf("expected unknown model to return (0, false), got (%v, %v)", cnyUnk, known)
	}

	// Conditional prompt-length band on gpt-6-astra (>= 272000 uses 20/75/2 instead of 10/50/1).
	rcLow := eng.CostForRow("gpt-6-astra", "", 0, 100_000, 10_000, 0, true)
	rcHigh := eng.CostForRow("gpt-6-astra", "", 0, 300_000, 10_000, 0, true)
	if !rcLow.Known || rcLow.Band != nil {
		t.Fatalf("expected low prompt to use flat band, got band=%v", rcLow.Band)
	}
	if !rcHigh.Known || rcHigh.Band == nil || *rcHigh.Band != 0 {
		t.Fatalf("expected high prompt to hit band 0, got band=%v", rcHigh.Band)
	}
	wantHigh := (300_000.0*20.0 + 10_000.0*75.0) / 1e6 * 7.25
	if !almostEqual(rcHigh.CNY, wantHigh, 1e-9) {
		t.Fatalf("gpt-6-astra high band cny=%v want=%v", rcHigh.CNY, wantHigh)
	}
	if rcHigh.BandNote == "" || rcHigh.Rates == nil || rcHigh.OpenRouterID != "openai/gpt-6-astra" {
		t.Fatalf("expected hover details on rcHigh, got %+v", rcHigh)
	}

	// Conditional UTC time-of-day band on hy4-preview (16:00-24:00 UTC has discounted rate).
	tDay := float64(time.Date(2026, 11, 10, 10, 0, 0, 0, time.UTC).Unix())
	tNight := float64(time.Date(2026, 11, 10, 18, 30, 0, 0, time.UTC).Unix())
	rcDay := eng.CostForRow("hy4-preview", "", tDay, 1_000_000, 0, 0, true)
	rcNight := eng.CostForRow("hy4-preview", "", tNight, 1_000_000, 0, 0, true)
	if rcDay.Band == nil || *rcDay.Band != 0 || rcNight.Band == nil || *rcNight.Band != 1 {
		t.Fatalf("expected hy4-preview bands 0 and 1, got %v and %v", rcDay.Band, rcNight.Band)
	}
	if rcNight.CNY >= rcDay.CNY {
		t.Fatalf("expected night band (%v) to be cheaper than day band (%v)", rcNight.CNY, rcDay.CNY)
	}

	// CodeArts unpriced sentinel must never fall back to builtin pricing.
	rcCodeArts := eng.CostForRow("deepseek-v4.1-flash", "codearts:unpriced", tDay, 100_000, 10_000, 0, true)
	if rcCodeArts.Known || rcCodeArts.CNY != 0 {
		t.Fatalf("expected codearts:unpriced to be unknown, got %+v", rcCodeArts)
	}

	// Master switch off disables pricing cleanly.
	eng.SetEnabled(false)
	rcOff := eng.CostForRow("deepseek-v4.1-flash", "", tDay, 100_000, 10_000, 0, true)
	if rcOff.Known || !rcOff.Disabled {
		t.Fatalf("expected disabled row cost, got %+v", rcOff)
	}
}

func TestLoadPoliciesTimelineSettingsAndMarkup(t *testing.T) {
	root := t.TempDir()
	usageDir := filepath.Join(root, "usage")
	acctDir := filepath.Join(root, "accounts")
	if err := os.MkdirAll(usageDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(acctDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Write a historical policy with usd_cny=7.10 matching real usage/pricing-policies.jsonl format.
	polLine := `{"id":"921d9517422b","model":"deepseek-v4.1-flash","or_id":"deepseek/deepseek-v4.1-flash","currency":"USD","unit":1000000,"usd_cny":7.1,"flat":{"input_cache_hit":0.018,"input_cache_miss":0.045,"output":0.5},"bands":null,"via":"direct","inherited_from":null,"override_from":null,"first_seen":1793852670.8}` + "\n"
	if err := os.WriteFile(filepath.Join(usageDir, "pricing-policies.jsonl"), []byte(polLine), 0o644); err != nil {
		t.Fatal(err)
	}
	tlLine := `{"at":1793852670.8,"policies":{"deepseek-v4.1-flash":"921d9517422b"}}` + "\n"
	if err := os.WriteFile(filepath.Join(usageDir, "pricing-timeline.jsonl"), []byte(tlLine), 0o644); err != nil {
		t.Fatal(err)
	}
	// settings.json with manual pricing_mapping
	settingsJSON := `{"pricing_mapping":{"custom-ds":"deepseek/deepseek-v4.1-flash"}}`
	if err := os.WriteFile(filepath.Join(acctDir, "settings.json"), []byte(settingsJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	// pricing-markup.json scaling deepseek-v4.1-flash by 2x
	if err := os.WriteFile(filepath.Join(usageDir, "pricing-markup.json"), []byte(`{"deepseek-v4.1-flash":2.0}`), 0o644); err != nil {
		t.Fatal(err)
	}

	eng := NewEngine(usageDir, acctDir)

	// Row referencing historical policy 921d9517422b uses hit=0.018, usd_cny=7.1, markup=2.0.
	rc := eng.CostForRow("deepseek-v4.1-flash", "921d9517422b", 1793852700, 1_000_000, 0, 1_000_000, true)
	if !rc.Known {
		t.Fatal("expected historical policy row to be known")
	}
	want := 0.018 * 7.1 * 2.0
	if !almostEqual(rc.CNY, want, 1e-9) {
		t.Fatalf("got cny=%v want=%v", rc.CNY, want)
	}
	if rc.Source != "921d9517422b" || rc.SourceAt == nil {
		t.Fatalf("expected source=921d9517422b with source_at, got %+v", rc)
	}

	// Row from before timeline backfills from first timeline entry.
	rcBF := eng.CostForRow("deepseek-v4.1-flash", "", 1793850000, 1_000_000, 0, 1_000_000, true)
	if !rcBF.Known || !rcBF.Backfilled {
		t.Fatalf("expected backfilled=true, got %+v", rcBF)
	}

	// Manual mapping from settings.json resolved offline via existing policy for openrouter ID.
	mp, ok := eng.GetPrice("custom-ds")
	if !ok || mp.OpenRouterID != "deepseek/deepseek-v4.1-flash" || !almostEqual(mp.CachedPerM, 0.018, 1e-9) {
		t.Fatalf("expected custom-ds mapped via settings.json, got ok=%v mp=%+v", ok, mp)
	}
}

func TestRefreshFromOpenRouterAndSetMapping(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]any{
			"data": []map[string]any{
				{
					"id": "deepseek/deepseek-v4.1-flash",
					"pricing": map[string]any{
						"prompt":           "0.0000001",
						"completion":       "0.0000008",
						"input_cache_read": "0.00000002",
					},
				},
				{
					"id": "deepseek/deepseek-r1-0528",
					"pricing": map[string]any{
						"prompt":           "0.0000005",
						"completion":       "0.000002",
						"input_cache_read": "0.00000025",
					},
				},
				{
					"id": "deepseek/deepseek-r1-0528:free", // variant must be ignored by auto-match
					"pricing": map[string]any{
						"prompt":     "0",
						"completion": "0",
					},
				},
				{
					"id": "acme/super-coder-1",
					"pricing": map[string]any{
						"prompt":           "0.000003",
						"completion":       "0.000015",
						"input_cache_read": "0.0000003",
						"overrides": []map[string]any{
							{
								"min_prompt_tokens": 200000,
								"prompt":            "0.000006",
								"completion":        "0.000030",
								"input_cache_read":  "0.0000006",
							},
						},
					},
				},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	usageDir := t.TempDir()
	eng := NewEngine(usageDir, "")
	eng.SetOpenRouterURL(srv.URL)
	eng.SetHTTPClient(srv.Client())

	if err := eng.RefreshFromOpenRouter(context.Background()); err != nil {
		t.Fatalf("RefreshFromOpenRouter failed: %v", err)
	}

	// Direct match updated rate: prompt=0.10, completion=0.80, cached=0.02 USD/1M
	mp, ok := eng.GetPrice("deepseek-v4.1-flash")
	if !ok {
		t.Fatal("expected deepseek-v4.1-flash")
	}
	if !almostEqual(mp.PromptPerM, 0.1, 1e-9) || !almostEqual(mp.CompletionPerM, 0.8, 1e-9) || !almostEqual(mp.CachedPerM, 0.02, 1e-9) {
		t.Fatalf("unexpected refreshed price: %+v", mp)
	}

	// Variant suffix stripping (-sg, -lkeap) matched automatically.
	mpSG, ok := eng.GetPrice("deepseek-v4.1-flash-sg")
	if !ok || mpSG.OpenRouterID != "deepseek/deepseek-v4.1-flash" || !almostEqual(mpSG.PromptPerM, 0.1, 1e-9) {
		t.Fatalf("expected -sg variant to inherit refreshed price, got %+v", mpSG)
	}
	mpLkeap, ok := eng.GetPrice("deepseek-r1-0528-lkeap")
	if !ok || mpLkeap.OpenRouterID != "deepseek/deepseek-r1-0528" || !almostEqual(mpLkeap.CompletionPerM, 2.0, 1e-9) {
		t.Fatalf("expected -lkeap variant to inherit refreshed price, got %+v", mpLkeap)
	}

	// Manual mapping via SetMapping persists & immediately prices the model from live catalog.
	if err := eng.SetMapping("", "acme/super-coder-1"); err == nil {
		t.Fatal("expected error for empty model")
	}
	if err := eng.SetMapping("my-coder", "invalid-no-slash"); err == nil {
		t.Fatal("expected error for invalid openrouter id")
	}
	res, err := eng.SetMappingResult("my-coder", "acme/super-coder-1")
	if err != nil {
		t.Fatalf("SetMappingResult failed: %v", err)
	}
	if res["ok"] != true || res["known"] != true {
		t.Fatalf("expected ok=true known=true, got %+v", res)
	}

	// Verify conditional band from OpenRouter overrides works on mapped model.
	rc := eng.CostForRow("my-coder", "", 0, 250_000, 10_000, 0, true)
	if !rc.Known || rc.Band == nil || *rc.Band != 0 {
		t.Fatalf("expected band 0 for my-coder >=200k prompt, got %+v", rc)
	}
	wantCNY := (250_000.0*6.0 + 10_000.0*30.0) / 1e6 * DefaultUSDCNY
	if !almostEqual(rc.CNY, wantCNY, 1e-9) {
		t.Fatalf("my-coder cny=%v want=%v", rc.CNY, wantCNY)
	}

	// Verify pricing-overrides.json and pricing-policies.jsonl were persisted.
	if _, err := os.Stat(filepath.Join(usageDir, "pricing-overrides.json")); err != nil {
		t.Fatalf("expected pricing-overrides.json to be written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(usageDir, "pricing-policies.jsonl")); err != nil {
		t.Fatalf("expected pricing-policies.jsonl to be written: %v", err)
	}

	// Verify StatusView shape has all keys expected by dashboard.html.
	st := eng.StatusView()
	requiredKeys := []string{
		"interval_minutes", "enabled", "master_enabled", "running",
		"last_run", "last_run_label", "next_run", "next_run_label",
		"last_error", "last_models", "policies", "models", "usd_cny",
		"current_at", "current_at_label", "current", "gaps", "gap_summary",
		"variant_inherit", "overrides_file", "policies_file", "timeline", "logs",
	}
	for _, k := range requiredKeys {
		if _, exists := st[k]; !exists {
			t.Errorf("StatusView missing required key %q", k)
		}
	}

	// Clearing mapping removes it cleanly.
	if err := eng.SetMapping("my-coder", ""); err != nil {
		t.Fatalf("clear mapping failed: %v", err)
	}
	if _, ok := eng.GetPrice("my-coder"); ok {
		t.Fatal("expected cleared my-coder to no longer be priced")
	}
}

func TestPricingConcurrentAccess(t *testing.T) {
	eng := NewEngine("", "")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				eng.CostCNY("deepseek-v4.1-flash", int64(j*100), int64(j*10), int64(j*50))
				eng.CostForRow("gpt-6-astra", "", 1793852700, 300_000, 1000, 50_000, true)
				_ = eng.StatusView()
			}
		}(i)
	}
	wg.Wait()
}
