package usage

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func int64Ptr(v int64) *int64 { return &v }

func TestExtractUsageFieldsEmptyAndNil(t *testing.T) {
	if _, _, _, _, _, _, ok := ExtractUsageFields(nil); ok {
		t.Fatalf("expected ok=false for nil map")
	}
	if _, _, _, _, _, _, ok := ExtractUsageFields(map[string]any{}); ok {
		t.Fatalf("expected ok=false for empty map")
	}
}

func TestExtractUsageFieldsBasicAndTypes(t *testing.T) {
	u := map[string]any{
		"prompt_tokens":     float64(1200),
		"completion_tokens": json.Number("350"),
		"total_tokens":      1550,
		"credit":            1.75,
		"prompt_tokens_details": map[string]any{
			"cached_tokens": 800.0,
		},
		"completion_tokens_details": map[string]any{
			"reasoning_tokens": "120",
		},
	}

	p, c, r, cached, tot, cred, ok := ExtractUsageFields(u)
	if !ok {
		t.Fatalf("expected ok=true")
	}
	if p != 1200 || c != 350 || r != 120 || cached != 800 || tot != 1550 || cred != 1.75 {
		t.Fatalf("unexpected values: p=%d c=%d r=%d cached=%d tot=%d cred=%v", p, c, r, cached, tot, cred)
	}
}

func TestBestCachedTokensAliasPrecedence(t *testing.T) {
	tests := []struct {
		name  string
		usage map[string]any
		want  int64
	}{
		{
			name: "1_prompt_tokens_details_wins_over_all",
			usage: map[string]any{
				"prompt_tokens_details":     map[string]any{"cached_tokens": 111},
				"prompt_cache_hit_tokens":   222,
				"cache_read_input_tokens":   333,
				"cached_tokens":             444,
				"input_tokens_details":      map[string]any{"cached_tokens": 555},
				"completion_tokens_details": map[string]any{"cached_tokens": 666},
			},
			want: 111,
		},
		{
			name: "2_prompt_cache_hit_tokens_wins_when_first_zero",
			usage: map[string]any{
				"prompt_tokens_details":     map[string]any{"cached_tokens": 0},
				"prompt_cache_hit_tokens":   222,
				"cache_read_input_tokens":   333,
				"cached_tokens":             444,
				"input_tokens_details":      map[string]any{"cached_tokens": 555},
				"completion_tokens_details": map[string]any{"cached_tokens": 666},
			},
			want: 222,
		},
		{
			name: "3_cache_read_input_tokens_wins",
			usage: map[string]any{
				"prompt_tokens_details":     map[string]any{"cached_tokens": 0},
				"prompt_cache_hit_tokens":   0,
				"cache_read_input_tokens":   333,
				"cached_tokens":             444,
				"input_tokens_details":      map[string]any{"cached_tokens": 555},
				"completion_tokens_details": map[string]any{"cached_tokens": 666},
			},
			want: 333,
		},
		{
			name: "4_cached_tokens_wins",
			usage: map[string]any{
				"prompt_tokens_details":     map[string]any{"cached_tokens": nil},
				"prompt_cache_hit_tokens":   "not-a-number",
				"cache_read_input_tokens":   0.0,
				"cached_tokens":             444,
				"input_tokens_details":      map[string]any{"cached_tokens": 555},
				"completion_tokens_details": map[string]any{"cached_tokens": 666},
			},
			want: 444,
		},
		{
			name: "5_input_tokens_details_wins",
			usage: map[string]any{
				"prompt_tokens_details":     "invalid",
				"prompt_cache_hit_tokens":   0,
				"cache_read_input_tokens":   0,
				"cached_tokens":             0,
				"input_tokens_details":      map[string]any{"cached_tokens": 555.9},
				"completion_tokens_details": map[string]any{"cached_tokens": 666},
			},
			want: 555,
		},
		{
			name: "6_completion_tokens_details_fallback",
			usage: map[string]any{
				"prompt_tokens_details":     map[string]any{"cached_tokens": 0},
				"prompt_cache_hit_tokens":   0,
				"cache_read_input_tokens":   0,
				"cached_tokens":             0,
				"input_tokens_details":      map[string]any{"cached_tokens": 0},
				"completion_tokens_details": map[string]any{"cached_tokens": json.Number("666")},
			},
			want: 666,
		},
		{
			name: "all_zero_or_negative_returns_zero",
			usage: map[string]any{
				"prompt_tokens_details":     map[string]any{"cached_tokens": -5},
				"prompt_cache_hit_tokens":   0,
				"cache_read_input_tokens":   0,
				"cached_tokens":             0,
				"input_tokens_details":      map[string]any{"cached_tokens": 0},
				"completion_tokens_details": map[string]any{"cached_tokens": 0},
			},
			want: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, _, _, cached, _, _, ok := ExtractUsageFields(tc.usage)
			if !ok {
				t.Fatalf("expected ok=true")
			}
			if cached != tc.want {
				t.Fatalf("cached_tokens = %d, want %d", cached, tc.want)
			}
		})
	}
}

func TestWriterJSONLSchemaCompatibility(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "usage")
	w := NewWriter(dir, 16)

	w.Record(Row{
		At:               1700000000.5,
		ISO:              "2023-11-14T22:13:20",
		Model:            "claude-sonnet-4",
		RequestedModel:   "claude-sonnet-4", // same as Model -> must be omitted
		Stream:           true,
		Outcome:          "completed",
		ElapsedMS:        int64Ptr(1500),
		TTFTMS:           int64Ptr(500),
		GenMS:            int64Ptr(1000),
		PromptTokens:     200,
		CompletionTokens: 50,
		ReasoningTokens:  10,
		CachedTokens:     100,
		TotalTokens:      250,
		Credit:           0.42,
		MsgsSHA:          "abc123",
		NMsgs:            4,
		SystemSHA:        "sys456",
		PrefixSHA:        "pre789",
		Account:          "acct-001",
		ProxySlot:        "slot-a",
		ProxyExit:        "1.2.3.4",
		Realm:            "workbuddy",
		Key:              "", // must STILL appear as "key":""
		ReasoningEffort:  "high",
	})

	// Second row: error row with HTML chars to verify SetEscapeHTML(false) and null timing pointers
	w.Record(Row{
		Model:          "gpt-5",
		RequestedModel: "gpt-5-alias",
		Stream:         false,
		Outcome:        "failed",
		Status:         502,
		Error:          "upstream <bad> & broken",
	})

	w.Close()
	if w.Dropped() != 0 {
		t.Fatalf("expected 0 dropped rows, got %d", w.Dropped())
	}

	raw, err := os.ReadFile(filepath.Join(dir, "usage.jsonl"))
	if err != nil {
		t.Fatalf("read usage.jsonl: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines, got %d:\n%s", len(lines), string(raw))
	}

	// Validate row 1 as raw JSON map
	var m1 map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &m1); err != nil {
		t.Fatalf("unmarshal line 1: %v", err)
	}
	if _, exists := m1["key"]; !exists || m1["key"] != "" {
		t.Fatalf("expected key=\"\" always present, got %#v", m1["key"])
	}
	if _, exists := m1["requested_model"]; exists {
		t.Fatalf("expected requested_model omitted when equal to model, got %#v", m1["requested_model"])
	}
	if m1["kind"] != "chat" {
		t.Fatalf("expected default kind=\"chat\", got %#v", m1["kind"])
	}
	if m1["tokens_per_sec"] != float64(50) {
		t.Fatalf("expected tokens_per_sec=50, got %#v", m1["tokens_per_sec"])
	}
	if m1["cache_hit_pct"] != float64(50) {
		t.Fatalf("expected cache_hit_pct=50, got %#v", m1["cache_hit_pct"])
	}
	if m1["elapsed_ms"] != float64(1500) || m1["ttft_ms"] != float64(500) || m1["gen_ms"] != float64(1000) {
		t.Fatalf("unexpected timing fields: elapsed=%v ttft=%v gen=%v", m1["elapsed_ms"], m1["ttft_ms"], m1["gen_ms"])
	}

	// Validate row 2: unescaped HTML, explicit null timing pointers, requested_model kept
	if !strings.Contains(lines[1], "upstream <bad> & broken") {
		t.Fatalf("expected SetEscapeHTML(false) on line 2, got: %s", lines[1])
	}
	var m2 map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &m2); err != nil {
		t.Fatalf("unmarshal line 2: %v", err)
	}
	if m2["requested_model"] != "gpt-5-alias" {
		t.Fatalf("expected requested_model=gpt-5-alias, got %#v", m2["requested_model"])
	}
	for _, k := range []string{"elapsed_ms", "ttft_ms", "gen_ms"} {
		val, exists := m2[k]
		if !exists || val != nil {
			t.Fatalf("expected %s to exist as null, exists=%v val=%#v", k, exists, val)
		}
	}
	if m2["at"] == nil || m2["at"].(float64) <= 0 {
		t.Fatalf("expected auto-populated at, got %#v", m2["at"])
	}
	if m2["iso"] == nil || len(m2["iso"].(string)) != len("2006-01-02T15:04:05") {
		t.Fatalf("expected auto-populated iso, got %#v", m2["iso"])
	}
}

func TestWriterTimerFlush(t *testing.T) {
	dir := t.TempDir()
	w := NewWriter(dir, 64)
	defer w.Close()

	w.Record(Row{Model: "timer-test", Outcome: "completed"})

	// Wait up to 1s for the 200ms flush timer to persist without calling Close().
	deadline := time.Now().Add(1 * time.Second)
	path := filepath.Join(dir, "usage.jsonl")
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil && strings.Contains(string(data), "timer-test") {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("expected timer flush to write row within 1s")
}

func TestWriterConcurrentBurstAndCleanClose(t *testing.T) {
	dir := t.TempDir()
	const (
		goroutines = 20
		perWorker  = 50
		totalRows  = goroutines * perWorker
	)

	w := NewWriter(dir, 4096)

	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		go func(workerID int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				ms := int64(100 + i)
				w.Record(Row{
					Model:            fmt.Sprintf("model-%d", workerID),
					Stream:           i%2 == 0,
					Outcome:          "completed",
					ElapsedMS:        &ms,
					PromptTokens:     100,
					CompletionTokens: int64(i + 1),
					CachedTokens:     25,
					TotalTokens:      int64(101 + i),
					Account:          fmt.Sprintf("acct-%02d-%03d", workerID, i),
					Key:              fmt.Sprintf("key-%d", workerID),
				})
			}
		}(g)
	}
	wg.Wait()

	// Double Close must be safe.
	w.Close()
	w.Close()

	if dropped := w.Dropped(); dropped != 0 {
		t.Fatalf("expected 0 dropped rows, got %d", dropped)
	}

	f, err := os.Open(filepath.Join(dir, "usage.jsonl"))
	if err != nil {
		t.Fatalf("open usage.jsonl: %v", err)
	}
	defer f.Close()

	seen := make(map[string]bool, totalRows)
	scanner := bufio.NewScanner(f)
	lineCount := 0
	for scanner.Scan() {
		line := scanner.Text()
		var row Row
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatalf("line %d invalid JSON: %v\nline=%s", lineCount+1, err, line)
		}
		if row.Kind != "chat" {
			t.Fatalf("line %d expected kind=chat, got %q", lineCount+1, row.Kind)
		}
		seen[row.Account] = true
		lineCount++
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan usage.jsonl: %v", err)
	}
	if lineCount != totalRows {
		t.Fatalf("expected %d rows in usage.jsonl, got %d", totalRows, lineCount)
	}
	if len(seen) != totalRows {
		t.Fatalf("expected %d unique accounts, got %d", totalRows, len(seen))
	}
}

func TestWriterNonBlockingDropAndPostClose(t *testing.T) {
	dir := t.TempDir()
	// Buffer of 1, blast many records without waiting: Record must never block.
	w := NewWriter(dir, 1)
	const burst = 5000
	start := time.Now()
	for i := 0; i < burst; i++ {
		w.Record(Row{Model: "drop-test", Outcome: "completed"})
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Record blocked unexpectedly: %v", elapsed)
	}
	w.Close()

	// Post-close Record must not panic and must increment Dropped.
	before := w.Dropped()
	w.Record(Row{Model: "after-close"})
	after := w.Dropped()
	if after != before+1 {
		t.Fatalf("expected post-close Record to increment Dropped from %d to %d, got %d", before, before+1, after)
	}

	// Written + dropped (excluding the 1 post-close row) must equal burst.
	raw, err := os.ReadFile(filepath.Join(dir, "usage.jsonl"))
	if err != nil {
		t.Fatalf("read usage.jsonl: %v", err)
	}
	written := 0
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line != "" {
			written++
		}
	}
	if int64(written)+before != burst {
		t.Fatalf("written (%d) + dropped (%d) != burst (%d)", written, before, burst)
	}
}
