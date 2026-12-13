package logbus

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultCapacity is the default ring buffer capacity, matching Python LOG_BUFFER(maxlen=2000).
	DefaultCapacity = 2000

	defaultSubscriberBuf = 128
	defaultListLimit     = 200
	ssePingInterval      = 15 * time.Second
)

// Entry represents a single structured log line exposed over /logs and SSE.
// Both the canonical Go/API fields (module, message, raw) and the legacy
// dashboard.html fields (ts, tag, msg) are serialized for 100% compatibility.
type Entry struct {
	ID      int64  `json:"id"`
	TS      string `json:"ts"`
	Time    string `json:"time"`
	Level   string `json:"level"`
	Module  string `json:"module"`
	Tag     string `json:"tag"`
	Message string `json:"message"`
	Msg     string `json:"msg"`
	Raw     string `json:"raw"`
}

// Ordered classification hints ported 1:1 from wb_proxy.py.
var (
	logErrorHints = []string{
		"error", "exception", "failed", "fail:", "reject", "traceback", "errno", "fatal",
		"11-128", "11101", "11140",
		"失败", "异常", "错误", "拒绝", "不可用", "无效",
	}

	logWarnHints = []string{
		"warn", "warning", "retry", "timeout", "throttl",
		"重试", "超时", "告警", "警告", "降级", "限流",
	}

	logTagOrder = []string{
		"chat", "tasks", "scheduler", "accounts", "agents", "pricing",
		"egress", "upstream", "webtools", "catalog", "auth", "settings",
		"update", "usage", "system",
	}

	logTagHints = []struct {
		tag   string
		hints []string
	}{
		{"chat", []string{"chat:", "chat done", "request error", "/v1/chat", "/chat/completions", "responses"}},
		{"scheduler", []string{"scheduler", "调度器"}},
		{"tasks", []string{"task", "任务", "打卡", "签到", "猫猫", "travel", "growth"}},
		{"accounts", []string{"account", "账号", "pool", "imported"}},
		{"pricing", []string{"pricing", "定价", "取价", "价格", "price", "抓取"}},
		{"egress", []string{"egress", "出口", "槽位", "proxy slot", "mihomo"}},
		{"upstream", []string{"upstream", "上游"}},
		{"webtools", []string{"webtool", "web tool", "本地网络工具"}},
		{"catalog", []string{"model", "catalog", "模型"}},
		{"auth", []string{"auth", "token", "oauth"}},
		{"settings", []string{"settings", "设置"}},
		{"update", []string{"更新", "release"}},
		{"usage", []string{"usage", "用量"}},
		{"agents", []string{"agents", "智能体"}},
	}
)

func isDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func isIdentByte(b byte) bool {
	return (b >= '0' && b <= '9') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= 'a' && b <= 'z') ||
		b == '_'
}

// skipPhoneSep advances past at most one optional separator in [ \t\-.·] (U+00B7).
func skipPhoneSep(s string, pos int) int {
	if pos >= len(s) {
		return pos
	}
	switch s[pos] {
	case ' ', '\t', '-', '.':
		return pos + 1
	case 0xC2:
		if pos+1 < len(s) && s[pos+1] == 0xB7 {
			return pos + 2
		}
	}
	return pos
}

func hasFourDigits(s string, pos int) bool {
	if pos+4 > len(s) {
		return false
	}
	return isDigit(s[pos]) && isDigit(s[pos+1]) && isDigit(s[pos+2]) && isDigit(s[pos+3])
}

// MaskPhone masks a standalone 11-digit Chinese mobile number ("1[3-9]d{9}")
// into "138****1234"; any other string is returned unchanged.
func MaskPhone(value string) string {
	trimmed := strings.TrimSpace(value)
	if len(trimmed) != 11 || trimmed[0] != '1' || trimmed[1] < '3' || trimmed[1] > '9' {
		return value
	}
	for i := 2; i < 11; i++ {
		if !isDigit(trimmed[i]) {
			return value
		}
	}
	return trimmed[:3] + "****" + trimmed[7:]
}

// MaskPhones masks 11-digit Chinese mobile numbers (1[3-9]\d{9}, optionally
// separated in 3-4-4 form by space, tab, '-', '.', or '·') appearing outside
// ASCII identifier characters ([0-9A-Za-z_]). Exact parity with wb_proxy._mask_text:
// UUIDs, timestamps, and long order/deal IDs are left untouched, and calling
// MaskPhones repeatedly is idempotent.
func MaskPhones(text string) string {
	n := len(text)
	if n < 11 {
		return text
	}

	var b strings.Builder
	last := 0

	for i := 0; i <= n-11; {
		if text[i] == '1' && text[i+1] >= '3' && text[i+1] <= '9' && isDigit(text[i+2]) {
			if i == 0 || !isIdentByte(text[i-1]) {
				pos := skipPhoneSep(text, i+3)
				if hasFourDigits(text, pos) {
					pos = skipPhoneSep(text, pos+4)
					if hasFourDigits(text, pos) {
						suffixStart := pos
						end := pos + 4
						if end == n || !isIdentByte(text[end]) {
							if b.Len() == 0 {
								b.Grow(n)
							}
							b.WriteString(text[last:i])
							b.WriteString(text[i : i+3])
							b.WriteString("****")
							b.WriteString(text[suffixStart:end])
							last = end
							i = end
							continue
						}
					}
				}
			}
		}
		i++
	}

	if last == 0 {
		return text
	}
	b.WriteString(text[last:])
	return b.String()
}

func inferLevel(msg string) string {
	lower := strings.ToLower(msg)
	for _, h := range logErrorHints {
		if strings.Contains(lower, h) {
			return "ERROR"
		}
	}
	for _, h := range logWarnHints {
		if strings.Contains(lower, h) {
			return "WARN"
		}
	}
	return "INFO"
}

func inferModule(msg string) string {
	lower := strings.ToLower(msg)
	for _, rule := range logTagHints {
		for _, h := range rule.hints {
			if strings.Contains(lower, h) {
				return rule.tag
			}
		}
	}
	return "system"
}

// Bus is a thread-safe in-memory ring buffer and live pub/sub hub for gateway logs.
type Bus struct {
	mu      sync.RWMutex
	entries []Entry
	cap     int
	head    int
	count   int
	counter int64

	subMu  sync.Mutex
	nextID uint64
	subs   map[uint64]chan Entry

	nowFn func() time.Time
}

// NewBus creates a Bus with the default 2000-entry ring buffer capacity.
func NewBus() *Bus {
	return NewBusWithCapacity(DefaultCapacity)
}

// NewBusWithCapacity creates a Bus with the given ring buffer capacity
// (falling back to DefaultCapacity when capacity <= 0).
func NewBusWithCapacity(capacity int) *Bus {
	if capacity <= 0 {
		capacity = DefaultCapacity
	}
	return &Bus{
		entries: make([]Entry, capacity),
		cap:     capacity,
		subs:    make(map[uint64]chan Entry),
		nowFn:   time.Now,
	}
}

// Log appends a log entry to the ring buffer and broadcasts it to active subscribers.
// Empty level or tag values are automatically inferred from msg before phone masking.
func (b *Bus) Log(level, tag, msg string) {
	msg = strings.TrimRight(msg, " \t\r\n")
	lvl := strings.ToUpper(strings.TrimSpace(level))
	if lvl == "" {
		lvl = inferLevel(msg)
	}
	mod := strings.ToLower(strings.TrimSpace(tag))
	if mod == "" {
		mod = inferModule(msg)
	}

	// Mask after classification so mobile numbers inside messages never alter tags/levels.
	safeMsg := MaskPhones(msg)

	now := b.nowFn()
	ts := now.Format("2006-01-02 15:04:05")
	tShort := now.Format("15:04:05")
	raw := fmt.Sprintf("[%s] [%s] [%s] %s", ts, lvl, mod, safeMsg)

	b.mu.Lock()
	b.counter++
	entry := Entry{
		ID:      b.counter,
		TS:      ts,
		Time:    tShort,
		Level:   lvl,
		Module:  mod,
		Tag:     mod,
		Message: safeMsg,
		Msg:     safeMsg,
		Raw:     raw,
	}
	if b.count < b.cap {
		idx := (b.head + b.count) % b.cap
		b.entries[idx] = entry
		b.count++
	} else {
		b.entries[b.head] = entry
		b.head = (b.head + 1) % b.cap
	}
	b.mu.Unlock()

	b.subMu.Lock()
	for _, ch := range b.subs {
		select {
		case ch <- entry:
		default:
			// Slow subscriber: drop instead of blocking log producers.
		}
	}
	b.subMu.Unlock()
}

// Logf formats a log message and records it via Log.
func (b *Bus) Logf(level, tag, format string, args ...any) {
	b.Log(level, tag, fmt.Sprintf(format, args...))
}

func matchesFilter(e Entry, afterID int64, level, module, query string) bool {
	if afterID > 0 && e.ID <= afterID {
		return false
	}
	if level != "" && !strings.EqualFold(e.Level, level) {
		return false
	}
	if module != "" && !strings.EqualFold(e.Module, module) {
		return false
	}
	if query != "" {
		q := strings.ToLower(query)
		if !strings.Contains(strings.ToLower(e.Message), q) &&
			!strings.Contains(strings.ToLower(e.Module), q) {
			return false
		}
	}
	return true
}

// Snapshot returns a copy of buffered entries matching the given filters in chronological order.
func (b *Bus) Snapshot(afterID int64, level, module, query string) []Entry {
	level = strings.TrimSpace(level)
	module = strings.TrimSpace(module)
	query = strings.TrimSpace(query)

	b.mu.RLock()
	defer b.mu.RUnlock()

	out := make([]Entry, 0, b.count)
	for i := 0; i < b.count; i++ {
		e := b.entries[(b.head+i)%b.cap]
		if matchesFilter(e, afterID, level, module, query) {
			out = append(out, e)
		}
	}
	return out
}

// Modules returns the deduplicated list of modules currently present in the buffer,
// ordered using dashboard.html's canonical LOG_TAG_ORDER followed by sorted extras.
func (b *Bus) Modules() []string {
	b.mu.RLock()
	seen := make(map[string]struct{}, 16)
	for i := 0; i < b.count; i++ {
		mod := b.entries[(b.head+i)%b.cap].Module
		if mod != "" {
			seen[mod] = struct{}{}
		}
	}
	b.mu.RUnlock()

	ordered := make([]string, 0, len(seen))
	inCanonical := make(map[string]struct{}, len(logTagOrder))
	for _, mod := range logTagOrder {
		inCanonical[mod] = struct{}{}
		if _, ok := seen[mod]; ok {
			ordered = append(ordered, mod)
		}
	}
	var extras []string
	for mod := range seen {
		if _, ok := inCanonical[mod]; !ok {
			extras = append(extras, mod)
		}
	}
	sort.Strings(extras)
	return append(ordered, extras...)
}

// Clear empties the ring buffer without resetting the monotonic ID counter.
func (b *Bus) Clear() {
	b.mu.Lock()
	for i := 0; i < b.count; i++ {
		b.entries[(b.head+i)%b.cap] = Entry{}
	}
	b.head = 0
	b.count = 0
	b.mu.Unlock()
}

// ExportText renders all buffered log entries as newline-separated lines with
// phone numbers masked.
func (b *Bus) ExportText() string {
	entries := b.Snapshot(0, "", "", "")
	if len(entries) == 0 {
		return ""
	}
	lines := make([]string, len(entries))
	for i, e := range entries {
		lines[i] = fmt.Sprintf("[%s] [%s] [%s] %s", e.TS, e.Level, e.Module, MaskPhones(e.Message))
	}
	return strings.Join(lines, "\n")
}

// Subscribe registers a live subscriber channel and returns an idempotent unsubscribe callback.
func (b *Bus) Subscribe() (chan Entry, func()) {
	ch := make(chan Entry, defaultSubscriberBuf)
	b.subMu.Lock()
	b.nextID++
	id := b.nextID
	b.subs[id] = ch
	b.subMu.Unlock()

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			b.subMu.Lock()
			if c, ok := b.subs[id]; ok {
				delete(b.subs, id)
				close(c)
			}
			b.subMu.Unlock()
		})
	}
	return ch, unsub
}

func parseInt64Param(q map[string][]string, keys ...string) int64 {
	for _, k := range keys {
		if vals := q[k]; len(vals) > 0 && strings.TrimSpace(vals[0]) != "" {
			if v, err := strconv.ParseInt(strings.TrimSpace(vals[0]), 10, 64); err == nil {
				return v
			}
		}
	}
	return 0
}

func firstNonEmptyParam(q map[string][]string, keys ...string) string {
	for _, k := range keys {
		if vals := q[k]; len(vals) > 0 {
			if s := strings.TrimSpace(vals[0]); s != "" {
				return s
			}
		}
	}
	return ""
}

// HandleLogs serves GET /logs:
//   - When ?stream=1 (or ?stream=true), streams live entries over Server-Sent Events (SSE).
//   - Otherwise returns JSON {logs, total, latest_id, max_id, modules, mode}.
func (b *Bus) HandleLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	stream := strings.TrimSpace(q.Get("stream"))
	afterID := parseInt64Param(q, "since_id", "after_id")
	level := firstNonEmptyParam(q, "level")
	module := firstNonEmptyParam(q, "module", "tag")
	query := firstNonEmptyParam(q, "search", "q", "query")

	if stream == "1" || strings.EqualFold(stream, "true") {
		b.serveSSE(w, r, afterID, level, module, query)
		return
	}

	limit := defaultListLimit
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		if parsed, err := strconv.Atoi(rawLimit); err == nil {
			limit = parsed
		}
	}

	items := b.Snapshot(afterID, level, module, query)
	total := len(items)
	if limit > 0 && afterID == 0 && len(items) > limit {
		items = items[len(items)-limit:]
	}

	latestID := afterID
	if len(items) > 0 {
		latestID = items[len(items)-1].ID
	}

	payload := map[string]any{
		"logs":      items,
		"total":     total,
		"latest_id": latestID,
		"max_id":    latestID,
		"modules":   b.Modules(),
		"mode":      "memory",
	}
	writeJSON(w, http.StatusOK, payload)
}

func (b *Bus) serveSSE(w http.ResponseWriter, r *http.Request, afterID int64, level, module, query string) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	// Subscribe before snapshotting so no entries are lost in the gap.
	ch, unsub := b.Subscribe()
	defer unsub()

	// Only replay backlog if caller explicitly asks or cap initial backlog to 250
	// so opening an SSE stream without since_id never floods the browser with 2000 events.
	backlog := b.Snapshot(afterID, level, module, query)
	if afterID == 0 && len(backlog) > 250 {
		backlog = backlog[len(backlog)-250:]
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	var lastSentID int64 = afterID
	writeEntry := func(e Entry) bool {
		if e.ID <= lastSentID {
			return true
		}
		raw, err := json.Marshal(e)
		if err != nil {
			return true
		}
		if _, err := fmt.Fprintf(w, "id: %d\ndata: %s\n\n", e.ID, raw); err != nil {
			return false
		}
		lastSentID = e.ID
		flusher.Flush()
		return true
	}

	for _, e := range backlog {
		if !writeEntry(e) {
			return
		}
	}
	flusher.Flush()

	ticker := time.NewTicker(ssePingInterval)
	defer ticker.Stop()

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case e, open := <-ch:
			if !open {
				return
			}
			if !matchesFilter(e, lastSentID, level, module, query) {
				continue
			}
			if !writeEntry(e) {
				return
			}
		case <-ticker.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// HandleClear serves POST /logs/clear and returns {"ok": true}.
func (b *Bus) HandleClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{
			"error": map[string]any{
				"message": "method not allowed",
				"type":    "invalid_request_error",
			},
		})
		return
	}
	b.Clear()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// HandleExport serves GET /logs/export as a downloadable UTF-8 plain text log file.
func (b *Bus) HandleExport(w http.ResponseWriter, r *http.Request) {
	text := b.ExportText()
	filename := fmt.Sprintf("wb-proxy-%s.log", b.nowFn().Format("20060102-150405"))
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.Header().Set("Content-Length", strconv.Itoa(len(text)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(text))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		http.Error(w, `{"error":{"message":"marshal failed"}}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
