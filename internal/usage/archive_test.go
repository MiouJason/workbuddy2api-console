package usage

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestArchiveMonthlyGzipAndSummaryPreserved(t *testing.T) {
	dir := t.TempDir()
	w := NewWriter(dir, 64)
	defer w.Close()

	now := time.Date(2026, 11, 21, 12, 0, 0, 0, time.Local)
	oldTime := now.AddDate(0, -1, -5) // Oct 2026 (>30 days ago)
	recentTime := now.Add(-2 * time.Hour)

	// Write 3 old rows (Oct) + 2 recent rows (Nov)
	for i := 0; i < 3; i++ {
		w.Record(Row{
			At:           float64(oldTime.Add(time.Duration(i)*time.Minute).Unix()),
			Model:        "deepseek-v4.1-flash",
			Outcome:      "completed",
			Realm:        "cn",
			PromptTokens: 1000,
			TotalTokens:  1100,
			Credit:       0.5,
		})
	}
	for i := 0; i < 2; i++ {
		w.Record(Row{
			At:           float64(recentTime.Add(time.Duration(i)*time.Minute).Unix()),
			Model:        "hy4-preview",
			Outcome:      "completed",
			Realm:        "cn",
			PromptTokens: 500,
			TotalTokens:  600,
			Credit:       0.2,
		})
	}
	// Give async writer a moment to flush batch
	time.Sleep(350 * time.Millisecond)

	res, err := w.Archive(ArchiveOptions{KeepDays: 30, Now: now})
	if err != nil {
		t.Fatalf("Archive failed: %v", err)
	}
	if !res.Rotated || res.ArchivedRows != 3 || res.KeptRows != 2 {
		t.Fatalf("unexpected archive result: %+v", res)
	}
	if len(res.Months) != 1 || res.Months[0] != "2026-10" {
		t.Fatalf("expected month 2026-10, got %v", res.Months)
	}

	// Verify gzip file is valid and contains the 3 archived lines
	gzPath := filepath.Join(dir, "archives", "usage-2026-10.jsonl.gz")
	f, err := os.Open(gzPath)
	if err != nil {
		t.Fatalf("open gz archive: %v", err)
	}
	defer f.Close()
	gr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	raw, _ := io.ReadAll(gr)
	_ = gr.Close()
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 lines in gzip archive, got %d", len(lines))
	}

	// Verify archive-summary.json preserved CN totals
	sum := LoadArchiveSummary(dir)
	cn := sum.ByRealm["cn"]
	if cn.Requests != 3 || cn.TotalTokens != 3300 {
		t.Fatalf("unexpected summary cn totals: %+v", cn)
	}

	// Verify hot usage.jsonl has exactly the 2 recent rows
	hotBytes, err := os.ReadFile(filepath.Join(dir, "usage.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	hotLines := strings.Split(strings.TrimSpace(string(hotBytes)), "\n")
	if len(hotLines) != 2 {
		t.Fatalf("expected 2 hot lines remaining, got %d", len(hotLines))
	}
	var chk map[string]any
	if err := json.Unmarshal([]byte(hotLines[0]), &chk); err != nil || chk["model"] != "hy4-preview" {
		t.Fatalf("unexpected remaining hot row: %s", hotLines[0])
	}
}
