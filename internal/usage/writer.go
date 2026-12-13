package usage

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultBufSize = 4096
	maxBatchSize   = 64
	flushInterval  = 200 * time.Millisecond
)

// Row represents one finished request written as a JSONL line to usage/usage.jsonl.
// JSON tags and semantics match wb_proxy.py record_usage / record_error so the
// Python dashboard and analytics read Go-written rows transparently.
type Row struct {
	At               float64  `json:"at"`
	ISO              string   `json:"iso"`
	Model            string   `json:"model"`
	RequestedModel   string   `json:"requested_model,omitempty"`
	Stream           bool     `json:"stream"`
	Outcome          string   `json:"outcome"`
	Kind             string   `json:"kind"`
	ElapsedMS        *int64   `json:"elapsed_ms"`
	TTFTMS           *int64   `json:"ttft_ms"`
	GenMS            *int64   `json:"gen_ms"`
	UsageMissing     bool     `json:"usage_missing,omitempty"`
	PromptTokens     int64    `json:"prompt_tokens,omitempty"`
	CompletionTokens int64    `json:"completion_tokens,omitempty"`
	ReasoningTokens  int64    `json:"reasoning_tokens,omitempty"`
	CachedTokens     int64    `json:"cached_tokens,omitempty"`
	TotalTokens      int64    `json:"total_tokens,omitempty"`
	Credit           float64  `json:"credit,omitempty"`
	MsgsSHA          string   `json:"msgs_sha,omitempty"`
	NMsgs            int      `json:"n_msgs,omitempty"`
	SystemSHA        string   `json:"system_sha,omitempty"`
	PrefixSHA        string   `json:"prefix_sha,omitempty"`
	Account          string   `json:"account,omitempty"`
	ProxySlot        string   `json:"proxy_slot,omitempty"`
	ProxyExit        string   `json:"proxy_exit,omitempty"`
	Realm            string   `json:"realm,omitempty"`
	Key              string   `json:"key"`
	ReasoningEffort  string   `json:"reasoning_effort,omitempty"`
	TokensPerSec     *float64 `json:"tokens_per_sec,omitempty"`
	CacheHitPct      *float64 `json:"cache_hit_pct,omitempty"`
	Status           int      `json:"status,omitempty"`
	Error            string   `json:"error,omitempty"`
}

// ExtractUsageFields normalizes an upstream usage JSON object into the tracked
// fields, matching wb_proxy.py _extract_usage and _best_cached_tokens.
//
// Cached token alias precedence (first positive value wins; zero aliases never
// shadow a real hit):
//
//	prompt_tokens_details.cached_tokens >
//	prompt_cache_hit_tokens >
//	cache_read_input_tokens >
//	cached_tokens >
//	input_tokens_details.cached_tokens >
//	completion_tokens_details.cached_tokens
func ExtractUsageFields(u map[string]any) (promptTok, compTok, reasonTok, cachedTok, totalTok int64, credit float64, ok bool) {
	if len(u) == 0 {
		return 0, 0, 0, 0, 0, 0, false
	}

	compDetails := asMap(u["completion_tokens_details"])

	promptTok = toInt64(u["prompt_tokens"])
	compTok = toInt64(u["completion_tokens"])
	reasonTok = toInt64(compDetails["reasoning_tokens"])
	cachedTok = bestCachedTokens(u)
	totalTok = toInt64(u["total_tokens"])
	credit = toFloat64(u["credit"])
	return promptTok, compTok, reasonTok, cachedTok, totalTok, credit, true
}

func bestCachedTokens(u map[string]any) int64 {
	if len(u) == 0 {
		return 0
	}
	promptDetails := asMap(u["prompt_tokens_details"])
	inputDetails := asMap(u["input_tokens_details"])
	compDetails := asMap(u["completion_tokens_details"])

	candidates := []any{
		promptDetails["cached_tokens"],
		u["prompt_cache_hit_tokens"],
		u["cache_read_input_tokens"],
		u["cached_tokens"],
		inputDetails["cached_tokens"],
		compDetails["cached_tokens"],
	}
	for _, raw := range candidates {
		v, valid := toFloat64OK(raw)
		if !valid {
			continue
		}
		if v > 0 {
			return int64(v)
		}
	}
	return 0
}

func asMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return nil
}

func toInt64(v any) int64 {
	f, ok := toFloat64OK(v)
	if !ok {
		return 0
	}
	return int64(f)
}

func toFloat64(v any) float64 {
	f, ok := toFloat64OK(v)
	if !ok {
		return 0
	}
	return f
}

func toFloat64OK(v any) (float64, bool) {
	if v == nil {
		return 0, false
	}
	var f float64
	switch n := v.(type) {
	case float64:
		f = n
	case float32:
		f = float64(n)
	case int:
		f = float64(n)
	case int64:
		f = float64(n)
	case int32:
		f = float64(n)
	case int16:
		f = float64(n)
	case int8:
		f = float64(n)
	case uint:
		f = float64(n)
	case uint64:
		f = float64(n)
	case uint32:
		f = float64(n)
	case uint16:
		f = float64(n)
	case uint8:
		f = float64(n)
	case json.Number:
		parsed, err := n.Float64()
		if err != nil {
			return 0, false
		}
		f = parsed
	case string:
		s := strings.TrimSpace(n)
		if s == "" {
			return 0, false
		}
		parsed, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return 0, false
		}
		f = parsed
	default:
		return 0, false
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

// Writer asynchronously batches and appends Row entries to <usageDir>/usage.jsonl.
type Writer struct {
	usageDir string
	filePath string

	mu        sync.RWMutex
	fileMu    sync.Mutex
	closed    bool
	ch        chan Row
	done      chan struct{}
	closeOnce sync.Once
	dropped   atomic.Int64
}

// NewWriter creates a buffered async JSONL writer targeting <usageDir>/usage.jsonl.
// bufSize defaults to 4096 when <= 0.
func NewWriter(usageDir string, bufSize int) *Writer {
	if bufSize <= 0 {
		bufSize = defaultBufSize
	}
	w := &Writer{
		usageDir: usageDir,
		filePath: filepath.Join(usageDir, "usage.jsonl"),
		ch:       make(chan Row, bufSize),
		done:     make(chan struct{}),
	}
	go w.loop()
	return w
}

// Record enqueues row for background persistence without ever blocking the caller.
// If the channel is full (or the writer is already closed), the row is dropped
// and the dropped counter is incremented.
func (w *Writer) Record(row Row) {
	if w == nil {
		return
	}
	row = normalizeRow(row)

	w.mu.RLock()
	if w.closed {
		w.mu.RUnlock()
		w.dropped.Add(1)
		return
	}
	select {
	case w.ch <- row:
	default:
		w.dropped.Add(1)
	}
	w.mu.RUnlock()
}

// Close stops accepting new rows and flushes all queued rows to disk before returning.
// Close is safe to call multiple times.
func (w *Writer) Close() {
	if w == nil {
		return
	}
	w.closeOnce.Do(func() {
		w.mu.Lock()
		w.closed = true
		close(w.ch)
		w.mu.Unlock()
		<-w.done
	})
}

// Dropped returns the number of rows dropped due to a full buffer or post-Close sends.
func (w *Writer) Dropped() int64 {
	if w == nil {
		return 0
	}
	return w.dropped.Load()
}

func normalizeRow(row Row) Row {
	if row.At == 0 {
		now := time.Now()
		row.At = float64(now.UnixNano()) / 1e9
		if row.ISO == "" {
			row.ISO = now.Format("2006-01-02T15:04:05")
		}
	} else if row.ISO == "" {
		sec := int64(row.At)
		nsec := int64((row.At - float64(sec)) * 1e9)
		row.ISO = time.Unix(sec, nsec).Format("2006-01-02T15:04:05")
	}
	if row.Kind == "" {
		row.Kind = "chat"
	}
	if row.Outcome == "" {
		if row.Error != "" {
			row.Outcome = "failed"
		} else {
			row.Outcome = "completed"
		}
	}
	if row.RequestedModel != "" && row.RequestedModel == row.Model {
		row.RequestedModel = ""
	}
	if row.Error == "" {
		if row.TokensPerSec == nil && row.GenMS != nil && *row.GenMS > 0 {
			tps := math.Round((float64(row.CompletionTokens)/(float64(*row.GenMS)/1000.0))*100) / 100
			if tps == 0 {
				tps = 0 // avoid -0.0
			}
			row.TokensPerSec = &tps
		}
		if row.CacheHitPct == nil && row.PromptTokens > 0 {
			pct := math.Round((float64(row.CachedTokens)*100.0/float64(row.PromptTokens))*10) / 10
			if pct == 0 {
				pct = 0 // avoid -0.0
			}
			row.CacheHitPct = &pct
		}
	}
	return row
}

func (w *Writer) loop() {
	defer close(w.done)

	batch := make([]Row, 0, maxBatchSize)
	timer := time.NewTimer(flushInterval)
	if !timer.Stop() {
		<-timer.C
	}
	timerRunning := false

	stopTimer := func() {
		if !timerRunning {
			return
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timerRunning = false
	}

	flush := func() {
		if len(batch) == 0 {
			return
		}
		w.writeBatch(batch)
		batch = batch[:0]
		stopTimer()
	}

	for {
		select {
		case row, ok := <-w.ch:
			if !ok {
				flush()
				return
			}
			batch = append(batch, row)
			if len(batch) == 1 && !timerRunning {
				timer.Reset(flushInterval)
				timerRunning = true
			}
			if len(batch) >= maxBatchSize {
				flush()
				continue
			}
		drain:
			for len(batch) < maxBatchSize {
				select {
				case next, ok := <-w.ch:
					if !ok {
						flush()
						return
					}
					batch = append(batch, next)
				default:
					break drain
				}
			}
			if len(batch) >= maxBatchSize {
				flush()
			}
		case <-timer.C:
			timerRunning = false
			flush()
		}
	}
}

func (w *Writer) writeBatch(batch []Row) {
	if len(batch) == 0 {
		return
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	for i := range batch {
		if err := enc.Encode(batch[i]); err != nil {
			continue
		}
	}
	if buf.Len() == 0 {
		return
	}

	w.fileMu.Lock()
	defer w.fileMu.Unlock()
	if dir := filepath.Dir(w.filePath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return
		}
	}
	f, err := os.OpenFile(w.filePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	_, _ = f.Write(buf.Bytes())
	_ = f.Close()
}
