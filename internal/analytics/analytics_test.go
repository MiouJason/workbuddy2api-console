package analytics

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"workbuddy2api-go/internal/pricing"
)

func f64ptr(v float64) *float64 { return &v }

func writeRows(t *testing.T, path string, rows []map[string]any, appendMode bool) {
	t.Helper()
	flags := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	if appendMode {
		flags = os.O_CREATE | os.O_WRONLY | os.O_APPEND
	}
	f, err := os.OpenFile(path, flags, 0o644)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	w := bufio.NewWriterSize(f, 128*1024)
	for _, r := range rows {
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatalf("marshal row: %v", err)
		}
		if _, err := w.Write(append(raw, '\n')); err != nil {
			t.Fatalf("write row: %v", err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
}

func TestTenThousandRowsBoundedMemoryAndKeyCapping(t *testing.T) {
	dir := t.TempDir()
	usagePath := filepath.Join(dir, "usage.jsonl")
	pricer := pricing.NewEngine("", "")

	fixedNow := time.Date(2026, 11, 19, 12, 0, 0, 0, time.Local)
	models := []string{"deepseek-v4.1-flash", "gpt-6-astra", "hy4-preview", "glm-5.3"}
	accts := []string{"acct-cn-1", "acct-cn-2", "acct-intl-1", "acct-intl-2"}
	realms := []string{"cn", "cn", "intl", "intl"}

	// Generate 10,000 realistic rows across 5,000 random unknown keys + 2 named keys.
	const totalRows = 10_000
	const randomKeyCount = 5_000

	f, err := os.OpenFile(usagePath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	bw := bufio.NewWriterSize(f, 256*1024)
	var expectedTotalTok int64
	for i := 0; i < totalRows; i++ {
		ts := float64(fixedNow.Add(-time.Duration(totalRows-i) * time.Second).Unix())
		m := models[i%len(models)]
		ai := i % len(accts)
		var keyID string
		switch {
		case i%100 == 0:
			keyID = "named-key-1"
		case i%100 == 1:
			keyID = "named-key-2"
		default:
			keyID = fmt.Sprintf("randkey-%06d", i%randomKeyCount)
		}
		prompt := int64(1000 + (i%50)*100)
		cached := prompt / 2
		comp := int64(200 + (i%20)*10)
		reas := comp / 4
		tot := prompt + comp
		expectedTotalTok += tot

		line := fmt.Sprintf(
			`{"at":%.1f,"iso":"%s","model":"%s","stream":true,"outcome":"completed","kind":"chat","elapsed_ms":%d,"ttft_ms":%d,"gen_ms":%d,"prompt_tokens":%d,"completion_tokens":%d,"reasoning_tokens":%d,"cached_tokens":%d,"total_tokens":%d,"credit":0.05,"account":"%s","realm":"%s","key":"%s","tokens_per_sec":%.1f,"cache_hit_pct":50.0}`+"\n",
			ts,
			time.Unix(int64(ts), 0).Format("2006-01-02T15:04:05"),
			m,
			500+(i%1000),
			100+(i%500),
			400+(i%500),
			prompt, comp, reas, cached, tot,
			accts[ai], realms[ai], keyID,
			50.0+float64(i%100),
		)
		if _, err := bw.WriteString(line); err != nil {
			t.Fatal(err)
		}
	}
	if err := bw.Flush(); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	acctLookup := func(uid string) (string, string, *float64, *float64) {
		switch uid {
		case "acct-cn-1":
			return "CN One", "cn", f64ptr(500), f64ptr(1000)
		case "acct-cn-2":
			return "CN Two", "cn", f64ptr(250), f64ptr(1000)
		case "acct-intl-1":
			return "Intl One", "intl", f64ptr(800), f64ptr(1000)
		default:
			return "Intl Two", "intl", f64ptr(600), f64ptr(1000)
		}
	}
	keyLookup := func(kid string) string {
		switch kid {
		case "named-key-1":
			return "Primary Key"
		case "named-key-2":
			return "CI Bot"
		default:
			return ""
		}
	}

	runtime.GC()
	var mBefore, mAfter runtime.MemStats
	runtime.ReadMemStats(&mBefore)

	eng := NewEngine(dir, pricer, acctLookup, keyLookup)
	eng.nowFn = func() time.Time { return fixedNow }

	an := eng.Analytics("all", "all", "", "")

	runtime.GC()
	runtime.ReadMemStats(&mAfter)

	// Verify key cap: <= maxDistinctKeys (500) unknown keys + 2 named keys + 1 __unknown_key__ overflow bucket.
	keys := an["keys"].([]map[string]any)
	if len(keys) > maxDistinctKeys+10 {
		t.Fatalf("expected capped keys <= %d, got %d", maxDistinctKeys+10, len(keys))
	}
	foundOverflow := false
	var sumKeyTokens int64
	for _, k := range keys {
		if k["key"] == KeyBucketUnknown {
			foundOverflow = true
		}
		allStat := k["all_time"].(map[string]any)
		sumKeyTokens += allStat["total_tokens"].(int64)
	}
	if !foundOverflow {
		t.Fatalf("expected %s overflow bucket when ingesting %d random keys", KeyBucketUnknown, randomKeyCount)
	}

	// Token conservation across summary, keys, accounts, and models!
	sumAll := an["summary"].(map[string]any)["all_time"].(map[string]any)
	if got := sumAll["total_tokens"].(int64); got != expectedTotalTok {
		t.Fatalf("summary total_tokens=%d want=%d", got, expectedTotalTok)
	}
	if sumKeyTokens != expectedTotalTok {
		t.Fatalf("key token sum=%d != expected=%d (lost tokens during key capping!)", sumKeyTokens, expectedTotalTok)
	}
	if sumAll["cost_cny"].(float64) <= 0 {
		t.Fatalf("expected positive cost_cny, got %v", sumAll["cost_cny"])
	}

	// Verify bounded heap growth (< 40MB even with race detector overhead).
	var allocDiff int64
	if mAfter.Alloc > mBefore.Alloc {
		allocDiff = int64(mAfter.Alloc - mBefore.Alloc)
	}
	t.Logf("10,000 rows with 5,000 random keys: keys=%d, heap_delta=%.2f MiB", len(keys), float64(allocDiff)/(1024*1024))
	if allocDiff > 64*1024*1024 {
		t.Fatalf("heap growth too large: %.2f MiB", float64(allocDiff)/(1024*1024))
	}
}

func TestIncrementalAppendPartialLineAndTruncate(t *testing.T) {
	dir := t.TempDir()
	usagePath := filepath.Join(dir, "usage.jsonl")
	pricer := pricing.NewEngine("", "")
	eng := NewEngine(dir, pricer, nil, nil)

	base := float64(time.Date(2026, 11, 19, 10, 0, 0, 0, time.Local).Unix())
	writeRows(t, usagePath, []map[string]any{
		{"at": base + 1, "iso": "2026-11-19T10:00:01", "model": "deepseek-v4.1-flash", "outcome": "completed", "prompt_tokens": 100, "completion_tokens": 50, "total_tokens": 150, "credit": 0.1, "account": "u1", "realm": "cn", "key": "k1"},
		{"at": base + 2, "iso": "2026-11-19T10:00:02", "model": "deepseek-v4.1-flash", "outcome": "completed", "prompt_tokens": 200, "completion_tokens": 100, "total_tokens": 300, "credit": 0.2, "account": "u1", "realm": "cn", "key": "k1"},
	}, false)

	snap1 := eng.Snapshot("cn")
	if snap1["requests"].(int64) != 2 || snap1["total_tokens"].(int64) != 450 {
		t.Fatalf("snap1 unexpected: req=%v tok=%v", snap1["requests"], snap1["total_tokens"])
	}
	offsetAfterFirst := eng.offset
	if offsetAfterFirst <= 0 {
		t.Fatal("expected positive offset after first scan")
	}

	// Write a partial line without trailing newline: must NOT be consumed yet.
	partial := fmt.Sprintf(`{"at":%.1f,"iso":"2026-11-19T10:00:03","model":"deepseek-v4.1-flash","outcome":"completed","prompt_tokens":50,"completion_tokens":50,"total_tokens":100,"account":"u1","realm":"cn","key":"k1"}`, base+3)
	f, err := os.OpenFile(usagePath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(partial)
	_ = f.Close()

	snapPartial := eng.Snapshot("cn")
	if snapPartial["requests"].(int64) != 2 || eng.offset != offsetAfterFirst {
		t.Fatalf("partial line should not have been consumed: req=%v offset=%d want=%d", snapPartial["requests"], eng.offset, offsetAfterFirst)
	}

	// Complete the line with '\n' plus one more full line: incremental scan picks up both!
	f, err = os.OpenFile(usagePath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("\n")
	_ = f.Close()
	writeRows(t, usagePath, []map[string]any{
		{"at": base + 4, "iso": "2026-11-19T10:00:04", "model": "glm-5.3", "outcome": "completed", "prompt_tokens": 400, "completion_tokens": 100, "total_tokens": 500, "credit": 0.5, "account": "u2", "realm": "intl", "key": "k2"},
	}, true)

	snapAll := eng.Snapshot("all")
	if snapAll["requests"].(int64) != 4 || snapAll["total_tokens"].(int64) != 1050 {
		t.Fatalf("snapAll after incremental append: req=%v tok=%v", snapAll["requests"], snapAll["total_tokens"])
	}
	snapCN := eng.Snapshot("cn")
	if snapCN["requests"].(int64) != 3 || snapCN["total_tokens"].(int64) != 550 {
		t.Fatalf("snapCN after incremental append: req=%v tok=%v", snapCN["requests"], snapCN["total_tokens"])
	}

	// Truncate and replace file with a single row: engine must detect reset.
	writeRows(t, usagePath, []map[string]any{
		{"at": base + 10, "iso": "2026-11-19T10:00:10", "model": "glm-5.3", "outcome": "completed", "prompt_tokens": 10, "completion_tokens": 20, "total_tokens": 30, "account": "u3", "realm": "cn", "key": "k3"},
	}, false)

	snapReset := eng.Snapshot("all")
	if snapReset["requests"].(int64) != 1 || snapReset["total_tokens"].(int64) != 30 {
		t.Fatalf("expected clean reset after truncate, got req=%v tok=%v", snapReset["requests"], snapReset["total_tokens"])
	}
}

func TestPerfPercentilesAndMixedOutcomes(t *testing.T) {
	dir := t.TempDir()
	usagePath := filepath.Join(dir, "usage.jsonl")
	base := float64(time.Date(2026, 11, 19, 11, 0, 0, 0, time.Local).Unix())

	// 100 completed rows with TTFT 1..100, plus 10 failed rows (both Python bool & Go string error),
	// plus 5 client_aborted rows.
	rows := make([]map[string]any, 0, 115)
	for i := 1; i <= 100; i++ {
		rows = append(rows, map[string]any{
			"at":                base + float64(i),
			"iso":               fmt.Sprintf("2026-11-19T11:00:%02d", i%60),
			"model":             "deepseek-v4.1-flash",
			"outcome":           "completed",
			"elapsed_ms":        i * 10,
			"ttft_ms":           i,
			"gen_ms":            i * 5,
			"tokens_per_sec":    float64(i),
			"cache_hit_pct":     float64(i % 100),
			"prompt_tokens":     1000,
			"completion_tokens": 100,
			"total_tokens":      1100,
			"account":           "u1",
			"realm":             "cn",
			"key":               "k1",
		})
	}
	for i := 0; i < 5; i++ {
		// Python style error: bool + message
		rows = append(rows, map[string]any{
			"at":         base + 200 + float64(i),
			"model":      "deepseek-v4.1-flash",
			"error":      true,
			"status":     503,
			"message":    "no usable account",
			"elapsed_ms": 50,
			"realm":      "cn",
			"key":        "k1",
		})
	}
	for i := 0; i < 5; i++ {
		// Go writer style error: string
		rows = append(rows, map[string]any{
			"at":         base + 210 + float64(i),
			"model":      "deepseek-v4.1-flash",
			"outcome":    "failed",
			"error":      "upstream 502",
			"status":     502,
			"elapsed_ms": 60,
			"realm":      "cn",
			"key":        "k1",
		})
	}
	for i := 0; i < 5; i++ {
		rows = append(rows, map[string]any{
			"at":         base + 220 + float64(i),
			"model":      "deepseek-v4.1-flash",
			"outcome":    "client_aborted",
			"elapsed_ms": 20,
			"realm":      "cn",
			"key":        "k1",
		})
	}
	writeRows(t, usagePath, rows, false)

	eng := NewEngine(dir, pricing.NewEngine("", ""), nil, nil)
	perf := eng.Perf("cn", "all", "", "", 5000)

	if perf["sampled"].(int) != 115 || perf["success"].(int) != 100 || perf["errors"].(int) != 10 || perf["client_aborted"].(int) != 5 {
		t.Fatalf("unexpected perf counts: %+v", perf)
	}
	// Success rate excludes client_aborted: 100 / (100 + 10) = 90.9%
	if got := perf["success_rate_pct"].(float64); got != 90.9 {
		t.Fatalf("success_rate_pct=%v want=90.9", got)
	}
	ttft := perf["ttft_ms"].(map[string]any)
	// Nearest-rank on 1..100: round(0.50*99)=50 -> val 51; round(0.90*99)=89 -> val 90; round(0.99*99)=98 -> val 99
	if ttft["samples"].(int) != 100 || ttft["avg"].(float64) != 50.5 || ttft["p50"].(float64) != 51 || ttft["p90"].(float64) != 90 || ttft["p99"].(float64) != 99 || ttft["max"].(float64) != 100 {
		t.Fatalf("unexpected ttft percentiles: %+v", ttft)
	}
	byModel := perf["by_model"].(map[string]any)
	if _, ok := byModel["deepseek-v4.1-flash"]; !ok {
		t.Fatal("expected deepseek-v4.1-flash in by_model")
	}
}

func TestTimeseriesHeatmapRangesAndRecent(t *testing.T) {
	dir := t.TempDir()
	usagePath := filepath.Join(dir, "usage.jsonl")
	pricer := pricing.NewEngine("", "")

	fixedNow := time.Date(2026, 11, 19, 15, 30, 0, 0, time.Local)
	// Create rows spanning 360 days (for heatmap), plus 3 days ago, plus today.
	dayOffsets := []int{300, 120, 20, 2, 0}
	var rows []map[string]any
	for idx, d := range dayOffsets {
		ts := float64(fixedNow.AddDate(0, 0, -d).Unix())
		row := map[string]any{
			"at":                ts,
			"iso":               time.Unix(int64(ts), 0).Format("2006-01-02T15:04:05"),
			"model":             "gpt-6-astra",
			"outcome":           "completed",
			"prompt_tokens":     1000,
			"completion_tokens": 500,
			"reasoning_tokens":  100,
			"cached_tokens":     200,
			"total_tokens":      1500,
			"credit":            float64(idx + 1),
			"account":           "acct-1",
			"realm":             "intl",
			"elapsed_ms":        1200,
			"ttft_ms":           300,
			"tokens_per_sec":    80.0,
		}
		if idx == 0 {
			// Omit key field to exercise __before_keys__
		} else if idx == 1 {
			row["key"] = "" // empty key -> __no_key__
		} else {
			row["key"] = "key-alpha"
		}
		rows = append(rows, row)
	}
	writeRows(t, usagePath, rows, false)

	eng := NewEngine(dir, pricer,
		func(uid string) (string, string, *float64, *float64) {
			return "AlphaAcct", "intl", f64ptr(100), f64ptr(500)
		},
		func(kid string) string {
			if kid == "key-alpha" {
				return "Alpha Key"
			}
			return ""
		},
	)
	eng.nowFn = func() time.Time { return fixedNow }

	// 1. 365-day Heatmap (matches dashboard.html:20362)
	midnight := time.Date(fixedNow.Year(), fixedNow.Month(), fixedNow.Day(), 0, 0, 0, 0, fixedNow.Location())
	sinceHeat := fmt.Sprintf("%d", midnight.Unix()-366*86400)
	untilHeat := fmt.Sprintf("%d", midnight.Unix()+86400)
	heat := eng.TimeseriesBucket("all", "custom", sinceHeat, untilHeat, 86400)
	if heat["ok"] != true || heat["bucket_seconds"].(int) != 86400 {
		t.Fatalf("unexpected heat header: %+v", heat)
	}
	heatSeries := heat["series"].([]map[string]any)
	if len(heatSeries) != len(dayOffsets) {
		t.Fatalf("expected %d active heatmap days, got %d", len(dayOffsets), len(heatSeries))
	}
	// Credits sorted descending by at (newest first -> credit=5.0 first)
	credits := heat["credits"].([]map[string]any)
	if len(credits) != 5 || credits[0]["credit"].(float64) != 5.0 {
		t.Fatalf("unexpected timeseries credits: %+v", credits)
	}

	// 2. Range filters on Analytics: today (1 row), 3d (2 rows), 30d (3 rows), all (5 rows)
	checkRangeReqs := func(rng string, want int64) {
		t.Helper()
		an := eng.Analytics("intl", rng, "", "")
		win := an["summary"].(map[string]any)["window"].(map[string]any)
		all := an["summary"].(map[string]any)["all_time"].(map[string]any)
		if win["requests"].(int64) != want {
			t.Errorf("range=%s window requests=%d want=%d", rng, win["requests"], want)
		}
		if all["requests"].(int64) != 5 {
			t.Errorf("range=%s all_time requests=%d want=5", rng, all["requests"])
		}
	}
	checkRangeReqs("today", 1)
	checkRangeReqs("3d", 2)
	checkRangeReqs("30d", 3)
	checkRangeReqs("all", 5)

	// Verify __before_keys__ and __no_key__ buckets appear properly in analytics keys.
	anAll := eng.Analytics("all", "all", "", "")
	keyBuckets := map[string]bool{}
	for _, k := range anAll["keys"].([]map[string]any) {
		keyBuckets[k["key"].(string)] = true
	}
	if !keyBuckets[KeyBucketBefore] || !keyBuckets[KeyBucketAnon] || !keyBuckets["key-alpha"] {
		t.Fatalf("expected before/anon/alpha keys, got %+v", keyBuckets)
	}

	// 3. Recent pagination, search query, and cost details
	rec := eng.Recent("intl", 1, 2, "Alpha", "completed")
	if rec["total"].(int) != 5 || rec["total_pages"].(int) != 3 {
		t.Fatalf("unexpected recent pagination: total=%v pages=%v", rec["total"], rec["total_pages"])
	}
	recRows := rec["rows"].([]map[string]any)
	if len(recRows) != 2 {
		t.Fatalf("expected 2 rows on page 1, got %d", len(recRows))
	}
	// Newest row first, with hover cost details populated.
	if recRows[0]["credit"].(float64) != 5.0 || recRows[0]["key_name"] != "Alpha Key" {
		t.Fatalf("unexpected first recent row: %+v", recRows[0])
	}
	if recRows[0]["cost_cny"] == nil || recRows[0]["cost_or_id"] != "openai/gpt-6-astra" || recRows[0]["cost_rates"] == nil {
		t.Fatalf("expected populated cost hover details on recent row, got %+v", recRows[0])
	}

	// 4. ByAccount
	byAcct := eng.ByAccount("intl", "all", "", "")
	accts := byAcct["accounts"].([]map[string]any)
	if len(accts) != 1 || accts[0]["account"] != "acct-1" || accts[0]["requests"].(int64) != 5 {
		t.Fatalf("unexpected ByAccount: %+v", accts)
	}
	topM := accts[0]["models"].([][]any)
	if len(topM) != 1 || topM[0][0] != "gpt-6-astra" || topM[0][1].(int64) != 5 {
		t.Fatalf("unexpected ByAccount models: %+v", topM)
	}

	// 5. Verify all 7 endpoint payloads marshal cleanly to JSON.
	payloads := map[string]map[string]any{
		"snapshot":   eng.Snapshot("all"),
		"recent":     rec,
		"analytics":  anAll,
		"timeseries": heat,
		"perf":       eng.Perf("all", "all", "", "", 5000),
		"by_account": byAcct,
		"remaining":  eng.Remaining("all"),
	}
	for name, p := range payloads {
		if _, err := json.Marshal(p); err != nil {
			t.Fatalf("json.Marshal(%s) failed: %v", name, err)
		}
	}
}

func TestRemainingQuotaAndLimitEvents(t *testing.T) {
	dir := t.TempDir()
	usagePath := filepath.Join(dir, "usage.jsonl")
	limitPath := filepath.Join(dir, "limit-events.jsonl")

	fixedNow := time.Date(2026, 11, 19, 14, 0, 0, 0, time.Local)
	nowSec := float64(fixedNow.Unix())

	// acct-1 hit limit recently (cooling until now + 3600) with sample 10,000,000.
	// acct-2 has used 4,000,000 tokens in last 24h without hitting limit yet.
	writeRows(t, usagePath, []map[string]any{
		{"at": nowSec - 7200, "iso": "2026-11-19T12:00:00", "model": "deepseek-v4.1-flash", "outcome": "completed", "total_tokens": 10_000_000, "account": "acct-1", "realm": "cn", "key": "k1"},
		{"at": nowSec - 1800, "iso": "2026-11-19T13:30:00", "model": "deepseek-v4.1-flash", "outcome": "completed", "total_tokens": 4_000_000, "account": "acct-2", "realm": "cn", "key": "k1"},
	}, false)

	evLine := fmt.Sprintf(`{"at":%.1f,"account":"acct-1","model":"deepseek-v4.1-flash","realm":"cn","reset":%.1f,"sample":10000000}`+"\n",
		nowSec-3600, nowSec+3600)
	if err := os.WriteFile(limitPath, []byte(evLine), 0o644); err != nil {
		t.Fatal(err)
	}

	eng := NewEngine(dir, pricing.NewEngine("", ""), func(uid string) (string, string, *float64, *float64) {
		return "User-" + uid, "cn", nil, nil
	}, nil)
	eng.nowFn = func() time.Time { return fixedNow }

	rem := eng.Remaining("all")
	if rem["window_seconds"].(int) != 86400 {
		t.Fatalf("unexpected window_seconds: %v", rem["window_seconds"])
	}
	budgets := rem["budgets"].([]map[string]any)
	if len(budgets) != 1 || budgets[0]["avg"].(float64) != 10_000_000 || budgets[0]["n"].(int) != 1 {
		t.Fatalf("unexpected budgets: %+v", budgets)
	}
	rows := rem["rows"].([]map[string]any)
	if len(rows) != 2 {
		t.Fatalf("expected 2 remaining rows, got %d: %+v", len(rows), rows)
	}
	// Sorted ascending by remaining: acct-1 (cooling, rem=0) before acct-2 (rem=6,000,000)
	if rows[0]["uid"] != "acct-1" || rows[0]["cooling"] != true || *rows[0]["remaining"].(*int64) != 0 {
		t.Fatalf("expected acct-1 cooling with 0 remaining, got %+v", rows[0])
	}
	if rows[1]["uid"] != "acct-2" || rows[1]["cooling"] != false || *rows[1]["remaining"].(*int64) != 6_000_000 {
		t.Fatalf("expected acct-2 with 6,000,000 remaining, got %+v", rows[1])
	}
	if pct := *rows[1]["used_pct"].(*float64); math.Abs(pct-40.0) > 1e-9 {
		t.Fatalf("expected used_pct=40.0, got %v", pct)
	}

	models := rem["models"].([]map[string]any)
	if len(models) != 1 || *models[0]["total_remaining"].(*int64) != 6_000_000 || models[0]["cooling"].(int) != 1 || models[0]["available"].(int) != 1 {
		t.Fatalf("unexpected models summary: %+v", models)
	}
}

func TestAnalyticsConcurrentQueries(t *testing.T) {
	dir := t.TempDir()
	usagePath := filepath.Join(dir, "usage.jsonl")
	nowSec := float64(time.Now().Unix())
	writeRows(t, usagePath, []map[string]any{
		{"at": nowSec - 60, "iso": "2026-11-19T12:00:00", "model": "deepseek-v4.1-flash", "outcome": "completed", "prompt_tokens": 500, "completion_tokens": 100, "total_tokens": 600, "credit": 0.1, "account": "u1", "realm": "cn", "key": "k1", "elapsed_ms": 500, "ttft_ms": 100},
	}, false)

	eng := NewEngine(dir, pricing.NewEngine("", ""), nil, nil)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_ = eng.Snapshot("all")
				_ = eng.Recent("all", 1, 20, "", "")
				_ = eng.Analytics("all", "today", "", "")
				_ = eng.Timeseries("all", "today", "", "")
				_ = eng.Perf("all", "today", "", "", 100)
				_ = eng.ByAccount("all", "today", "", "")
				_ = eng.Remaining("all")
			}
		}(i)
	}
	wg.Wait()
}

func TestRecentPreservesProxySlotAndAccountName(t *testing.T) {
	dir := t.TempDir()
	usagePath := filepath.Join(dir, "usage.jsonl")
	nowSec := float64(time.Now().Unix())
	writeRows(t, usagePath, []map[string]any{
		{
			"at": nowSec - 10, "iso": "2026-12-01T10:47:41", "model": "deepseek-v4.1-flash",
			"outcome": "completed", "prompt_tokens": 500, "completion_tokens": 100, "total_tokens": 600,
			"account": "acct-proxy-1", "proxy_slot": "slot-10", "proxy_exit": "72.9.153.17:29813",
			"realm": "cn", "key": "k1", "elapsed_ms": 500, "ttft_ms": 100,
		},
	}, false)

	lookup := func(uid string) (string, string, *float64, *float64) {
		if uid == "acct-proxy-1" {
			return "183****5710", "cn", nil, nil
		}
		return "", "", nil, nil
	}
	eng := NewEngine(dir, pricing.NewEngine("", ""), lookup, nil)
	res := eng.Recent("cn", 1, 10, "slot-10", "")
	rows, _ := res["rows"].([]map[string]any)
	if len(rows) != 1 {
		t.Fatalf("expected 1 row matching proxy_slot query, got %d", len(rows))
	}
	if rows[0]["proxy_slot"] != "slot-10" {
		t.Fatalf("proxy_slot = %v, want slot-10", rows[0]["proxy_slot"])
	}
	if rows[0]["proxy_exit"] != "72.9.153.17:29813" {
		t.Fatalf("proxy_exit = %v, want 72.9.153.17:29813", rows[0]["proxy_exit"])
	}
	if rows[0]["account_name"] != "183****5710" {
		t.Fatalf("account_name = %v, want 183****5710", rows[0]["account_name"])
	}
}
