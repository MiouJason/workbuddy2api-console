package usage

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	DefaultArchiveKeepDays    = 30
	DefaultArchiveMaxHotBytes = 250 * 1024 * 1024 // 250 MiB
)

// ArchiveRealmSummary stores cumulative all-time metrics for rows moved out of
// hot usage.jsonl into compressed monthly archives so all-time dashboard totals
// stay accurate without re-reading archived gigabytes on restart.
type ArchiveRealmSummary struct {
	Requests         int64   `json:"requests"`
	Errors           int64   `json:"errors"`
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	ReasoningTokens  int64   `json:"reasoning_tokens"`
	CachedTokens     int64   `json:"cached_tokens"`
	TotalTokens      int64   `json:"total_tokens"`
	Credit           float64 `json:"credit"`
	ElapsedSum       int64   `json:"elapsed_sum"`
	ElapsedN         int64   `json:"elapsed_n"`
	TTFTSum          int64   `json:"ttft_sum"`
	TTFTN            int64   `json:"ttft_n"`
	SpeedSum         float64 `json:"speed_sum"`
	SpeedN           int64   `json:"speed_n"`
}

// ArchiveSummary is persisted at <usageDir>/archives/archive-summary.json.
type ArchiveSummary struct {
	UpdatedAt     string                         `json:"updated_at"`
	ArchivedRows  int64                          `json:"archived_rows"`
	ByRealm       map[string]ArchiveRealmSummary `json:"by_realm"`
}

// ArchiveOptions configures usage.jsonl rotation and monthly gzip archiving.
type ArchiveOptions struct {
	KeepDays    int
	MaxHotBytes int64
	Force       bool
	Now         time.Time
}

// ArchiveResult describes the outcome of one Archive call.
type ArchiveResult struct {
	Rotated      bool            `json:"rotated"`
	ArchivedRows int64           `json:"archived_rows"`
	KeptRows     int64           `json:"kept_rows"`
	BeforeBytes  int64           `json:"before_bytes"`
	AfterBytes   int64           `json:"after_bytes"`
	Months       []string        `json:"months"`
	Summary      ArchiveSummary  `json:"summary"`
	Reason       string          `json:"reason,omitempty"`
}

// ArchiveFileInfo describes one compressed monthly archive file on disk.
type ArchiveFileInfo struct {
	Name    string `json:"name"`
	Bytes   int64  `json:"bytes"`
	ModTime string `json:"mod_time"`
}

// ArchiveStatusView is returned by GET /usage/archives.
type ArchiveStatusView struct {
	HotBytes      int64             `json:"hot_bytes"`
	HotMB         float64           `json:"hot_mb"`
	ArchiveCount  int               `json:"archive_count"`
	ArchiveBytes  int64             `json:"archive_bytes"`
	ArchiveMB     float64           `json:"archive_mb"`
	Archives      []ArchiveFileInfo `json:"archives"`
	Summary       ArchiveSummary    `json:"summary"`
}

// LoadArchiveSummary reads <usageDir>/archives/archive-summary.json if present.
func LoadArchiveSummary(usageDir string) ArchiveSummary {
	out := ArchiveSummary{ByRealm: make(map[string]ArchiveRealmSummary)}
	p := filepath.Join(usageDir, "archives", "archive-summary.json")
	b, err := os.ReadFile(p)
	if err != nil {
		return out
	}
	if err := json.Unmarshal(b, &out); err != nil || out.ByRealm == nil {
		out.ByRealm = make(map[string]ArchiveRealmSummary)
	}
	return out
}

// ArchiveStatus inspects current hot usage.jsonl size and compressed monthly archives.
func (w *Writer) ArchiveStatus() ArchiveStatusView {
	view := ArchiveStatusView{
		Archives: make([]ArchiveFileInfo, 0),
		Summary:  LoadArchiveSummary(w.usageDir),
	}
	if st, err := os.Stat(w.filePath); err == nil {
		view.HotBytes = st.Size()
		view.HotMB = float64(st.Size()) / (1024 * 1024)
	}
	archDir := filepath.Join(w.usageDir, "archives")
	entries, err := os.ReadDir(archDir)
	if err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl.gz") {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			view.ArchiveBytes += info.Size()
			view.Archives = append(view.Archives, ArchiveFileInfo{
				Name:    e.Name(),
				Bytes:   info.Size(),
				ModTime: info.ModTime().Format("2006-01-02 15:04:05"),
			})
		}
		sort.Slice(view.Archives, func(i, j int) bool { return view.Archives[i].Name > view.Archives[j].Name })
		view.ArchiveCount = len(view.Archives)
		view.ArchiveMB = float64(view.ArchiveBytes) / (1024 * 1024)
	}
	return view
}

type archiveLineMeta struct {
	At               float64 `json:"at"`
	ISO              string  `json:"iso"`
	Realm            string  `json:"realm"`
	Outcome          string  `json:"outcome"`
	Error            any     `json:"error"`
	Status           int     `json:"status"`
	ElapsedMS        *int64  `json:"elapsed_ms"`
	TTFTMS           *int64  `json:"ttft_ms"`
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	ReasoningTokens  int64   `json:"reasoning_tokens"`
	CachedTokens     int64   `json:"cached_tokens"`
	TotalTokens      int64   `json:"total_tokens"`
	Credit           float64 `json:"credit"`
	TokensPerSec     *float64 `json:"tokens_per_sec"`
}

func (m *archiveLineMeta) isFailed() bool {
	if m.Outcome == "failed" || m.Outcome == "upstream_aborted" {
		return true
	}
	if m.Status >= 400 {
		return true
	}
	switch v := m.Error.(type) {
	case bool:
		return v
	case string:
		return strings.TrimSpace(v) != ""
	}
	return false
}

// Archive streams older rows from usage.jsonl into monthly gzipped archives
// (<usageDir>/archives/usage-YYYY-MM.jsonl.gz) while folding their totals into
// archive-summary.json, without stalling live writes during compression.
func (w *Writer) Archive(opts ArchiveOptions) (ArchiveResult, error) {
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	keepDays := opts.KeepDays
	if keepDays <= 0 {
		keepDays = DefaultArchiveKeepDays
	}
	maxHot := opts.MaxHotBytes
	if maxHot <= 0 {
		maxHot = DefaultArchiveMaxHotBytes
	}

	// Phase 0: brief stat under fileMu to capture consistent snapshot offset.
	w.fileMu.Lock()
	st, err := os.Stat(w.filePath)
	if err != nil {
		w.fileMu.Unlock()
		if os.IsNotExist(err) {
			return ArchiveResult{Rotated: false, Reason: "usage.jsonl does not exist", Summary: LoadArchiveSummary(w.usageDir)}, nil
		}
		return ArchiveResult{}, err
	}
	snapshotSize := st.Size()
	w.fileMu.Unlock()

	res := ArchiveResult{
		BeforeBytes: snapshotSize,
		AfterBytes:  snapshotSize,
		Summary:     LoadArchiveSummary(w.usageDir),
	}
	if snapshotSize == 0 {
		res.Reason = "usage.jsonl is empty"
		return res, nil
	}

	cutoff := float64(now.AddDate(0, 0, -keepDays).Unix())
	oversized := snapshotSize > maxHot
	if !opts.Force && !oversized {
		// Peek first line timestamp: if the oldest row is still within keepDays, skip quickly.
		if firstAt, ok := peekFirstLineAt(w.filePath); ok && firstAt >= cutoff {
			res.Reason = "no rows older than retention window and file under size cap"
			return res, nil
		}
	}

	// When oversized (e.g. >250 MB accumulated in <30 days), if default keepDays
	// wouldn't archive anything, trim older rows down to keeping the last 2 days
	// (or 1 day if force=true) so the hot file actually slims down while keeping
	// recent live charts & tables intact.
	if oversized || opts.Force {
		if firstAt, ok := peekFirstLineAt(w.filePath); ok && firstAt >= cutoff {
			fallbackDays := 2
			if opts.Force && keepDays < fallbackDays {
				fallbackDays = keepDays
			}
			fallbackCut := float64(now.AddDate(0, 0, -fallbackDays).Unix())
			if firstAt < fallbackCut {
				cutoff = fallbackCut
			} else if opts.Force {
				// Archive everything older than the most recent 6 hours when forced on fresh data.
				cutoff = float64(now.Add(-6 * time.Hour).Unix())
			}
		}
	}

	archDir := filepath.Join(w.usageDir, "archives")
	if err := os.MkdirAll(archDir, 0o755); err != nil {
		return res, err
	}

	hotTmpPath := w.filePath + ".hot.tmp"
	hotTmp, err := os.OpenFile(hotTmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return res, err
	}
	hotBuf := bufio.NewWriterSize(hotTmp, 1<<20)

	type monthSink struct {
		file *os.File
		gz   *gzip.Writer
	}
	monthSinks := make(map[string]*monthSink)
	cleanupSinks := func() {
		for _, ms := range monthSinks {
			if ms.gz != nil {
				_ = ms.gz.Close()
			}
			if ms.file != nil {
				_ = ms.file.Close()
			}
		}
		_ = hotTmp.Close()
		_ = os.Remove(hotTmpPath)
	}

	getMonthSink := func(ym string) (*monthSink, error) {
		if ms, ok := monthSinks[ym]; ok {
			return ms, nil
		}
		p := filepath.Join(archDir, "usage-"+ym+".jsonl.gz")
		f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return nil, err
		}
		gz, err := gzip.NewWriterLevel(f, gzip.DefaultCompression)
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		ms := &monthSink{file: f, gz: gz}
		monthSinks[ym] = ms
		return ms, nil
	}

	// Phase 1: lock-free scan of [0 .. snapshotSize).
	src, err := os.Open(w.filePath)
	if err != nil {
		cleanupSinks()
		return res, err
	}
	limited := io.LimitReader(src, snapshotSize)
	br := bufio.NewReaderSize(limited, 1<<20)

	summary := LoadArchiveSummary(w.usageDir)
	if summary.ByRealm == nil {
		summary.ByRealm = make(map[string]ArchiveRealmSummary)
	}

	var archivedRows, keptRows int64
	for {
		line, readErr := br.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				var meta archiveLineMeta
				if json.Unmarshal(trimmed, &meta) == nil && meta.At > 0 && meta.At < cutoff {
					ym := time.Unix(int64(meta.At), 0).Format("2006-01")
					ms, err := getMonthSink(ym)
					if err != nil {
						_ = src.Close()
						cleanupSinks()
						return res, err
					}
					if _, err := ms.gz.Write(line); err != nil {
						_ = src.Close()
						cleanupSinks()
						return res, err
					}
					if line[len(line)-1] != '\n' {
						_, _ = ms.gz.Write([]byte{'\n'})
					}
					realm := strings.ToLower(strings.TrimSpace(meta.Realm))
					if realm == "" {
						realm = "intl"
					}
					agg := summary.ByRealm[realm]
					if meta.isFailed() {
						agg.Errors++
					} else {
						agg.Requests++
						agg.PromptTokens += meta.PromptTokens
						agg.CompletionTokens += meta.CompletionTokens
						agg.ReasoningTokens += meta.ReasoningTokens
						agg.CachedTokens += meta.CachedTokens
						agg.TotalTokens += meta.TotalTokens
						agg.Credit += meta.Credit
					}
					if meta.ElapsedMS != nil && *meta.ElapsedMS >= 0 {
						agg.ElapsedSum += *meta.ElapsedMS
						agg.ElapsedN++
					}
					if meta.TTFTMS != nil && *meta.TTFTMS >= 0 {
						agg.TTFTSum += *meta.TTFTMS
						agg.TTFTN++
					}
					if meta.TokensPerSec != nil && *meta.TokensPerSec > 0 {
						agg.SpeedSum += *meta.TokensPerSec
						agg.SpeedN++
					}
					summary.ByRealm[realm] = agg
					archivedRows++
				} else {
					if _, err := hotBuf.Write(line); err != nil {
						_ = src.Close()
						cleanupSinks()
						return res, err
					}
					keptRows++
				}
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			_ = src.Close()
			cleanupSinks()
			return res, readErr
		}
	}
	_ = src.Close()

	if archivedRows == 0 {
		cleanupSinks()
		res.KeptRows = keptRows
		res.Reason = "no eligible rows older than cutoff"
		return res, nil
	}

	// Flush & close all monthly gzip streams first (so archived bytes are durable before swapping hot file).
	months := make([]string, 0, len(monthSinks))
	for ym, ms := range monthSinks {
		months = append(months, ym)
		if err := ms.gz.Close(); err != nil {
			_ = ms.file.Close()
			_ = hotTmp.Close()
			_ = os.Remove(hotTmpPath)
			return res, err
		}
		if err := ms.file.Close(); err != nil {
			_ = hotTmp.Close()
			_ = os.Remove(hotTmpPath)
			return res, err
		}
	}
	sort.Strings(months)

	// Persist archive-summary.json atomically.
	summary.ArchivedRows += archivedRows
	summary.UpdatedAt = now.Format("2006-01-02 15:04:05")
	if sumBytes, err := json.MarshalIndent(summary, "", "  "); err == nil {
		sumPath := filepath.Join(archDir, "archive-summary.json")
		sumTmp := sumPath + ".tmp"
		if os.WriteFile(sumTmp, sumBytes, 0o644) == nil {
			_ = os.Rename(sumTmp, sumPath)
		}
	}

	// Phase 2: brief lock under fileMu to copy any tail bytes written during Phase 1 and atomically swap.
	w.fileMu.Lock()
	if curFile, err := os.Open(w.filePath); err == nil {
		if curStat, statErr := curFile.Stat(); statErr == nil && curStat.Size() > snapshotSize {
			if _, seekErr := curFile.Seek(snapshotSize, io.SeekStart); seekErr == nil {
				_, _ = io.Copy(hotBuf, curFile)
			}
		}
		_ = curFile.Close()
	}
	if err := hotBuf.Flush(); err != nil {
		w.fileMu.Unlock()
		_ = hotTmp.Close()
		_ = os.Remove(hotTmpPath)
		return res, err
	}
	afterInfo, _ := hotTmp.Stat()
	_ = hotTmp.Close()
	renameErr := os.Rename(hotTmpPath, w.filePath)
	w.fileMu.Unlock()

	if renameErr != nil {
		_ = os.Remove(hotTmpPath)
		return res, fmt.Errorf("swap archived usage.jsonl: %w", renameErr)
	}

	res.Rotated = true
	res.ArchivedRows = archivedRows
	res.KeptRows = keptRows
	if afterInfo != nil {
		res.AfterBytes = afterInfo.Size()
	}
	res.Months = months
	res.Summary = summary
	return res, nil
}

func peekFirstLineAt(path string) (float64, bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 64*1024)
	for i := 0; i < 8; i++ {
		line, err := br.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var m struct {
				At float64 `json:"at"`
			}
			if json.Unmarshal(trimmed, &m) == nil && m.At > 0 {
				return m.At, true
			}
		}
		if err != nil {
			break
		}
	}
	return 0, false
}
