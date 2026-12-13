package tasks

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	HistoryFileName = "activity_history.jsonl"

	TaskCheckin   = "checkin"
	TaskDailyChat = "daily_chat"

	DefaultRange = "7d"
	DefaultLimit = 100
	MaxLimit     = 1000

	MaxRecords          = 5000
	MaxAgeDays          = 90
	CompactTriggerBytes = 2000000
	CompactInterval     = 6 * time.Hour
	MaxMessageLen       = 200
)

var (
	validTasks = map[string]bool{
		TaskCheckin:   true,
		TaskDailyChat: true,
	}
	validTriggers = map[string]bool{
		"scheduler":      true,
		"manual":         true,
		"account_add":    true,
		"account_import": true,
		"unknown":        true,
	}
	validRealms = map[string]bool{
		"cn":   true,
		"intl": true,
	}
	resultAliases = map[string]string{
		"ok":        "ok",
		"success":   "ok",
		"succeeded": "ok",
		"failed":    "failed",
		"fail":      "failed",
		"failure":   "failed",
	}
	rangeDays = map[string]int{
		"1d":  1,
		"7d":  7,
		"30d": 30,
		"90d": 90,
		"all": -1,
	}

	secretPatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\b(?:bearer|basic)\s+[A-Za-z0-9._~+/=-]{8,}`),
		regexp.MustCompile(`(?i)\b(?:access[_-]?token|refresh[_-]?token|api[_-]?key|apikey|authorization|cookie|set-cookie|password|secret|token)\b\s*[:=]\s*\S+`),
		regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{4,}\b`),
		regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{12,}\b`),
		regexp.MustCompile(`\b[0-9a-fA-F]{32,}\b`),
		regexp.MustCompile(`\b[A-Za-z0-9+/]{40,}={0,2}\b`),
	}
	redactedReplacement = "[redacted]"
)

// ActivityEvent represents a single structured daily-activity attempt row in
// activity_history.jsonl, matching wb_activity.ALLOWED_FIELDS verbatim.
type ActivityEvent struct {
	TS       string `json:"ts"`
	UID      string `json:"uid"`
	Nickname string `json:"nickname"`
	Realm    string `json:"realm"`
	Task     string `json:"task"`
	Trigger  string `json:"trigger"`
	OK       bool   `json:"ok"`
	Message  string `json:"message"`
}

// ActivityStore persists and queries structured activity history in
// <usageDir>/activity_history.jsonl.
type ActivityStore struct {
	usageDir    string
	mu          sync.Mutex
	lastCompact time.Time
	nowFunc     func() time.Time
}

// NewActivityStore constructs an ActivityStore rooted at usageDir.
func NewActivityStore(usageDir string) *ActivityStore {
	return &ActivityStore{
		usageDir: usageDir,
		nowFunc:  time.Now,
	}
}

// Path returns the full path to activity_history.jsonl.
func (s *ActivityStore) Path() string {
	dir := s.usageDir
	if dir == "" {
		dir = "./usage"
	}
	return filepath.Join(dir, HistoryFileName)
}

func (s *ActivityStore) now() time.Time {
	if s.nowFunc != nil {
		return s.nowFunc()
	}
	return time.Now()
}

// SafeMessage collapses whitespace, redacts known credential shapes, and
// truncates to MaxMessageLen runes, matching wb_activity.safe_message.
func SafeMessage(text string) string {
	line := strings.Join(strings.Fields(text), " ")
	for _, pat := range secretPatterns {
		line = pat.ReplaceAllString(line, redactedReplacement)
	}
	return truncateRunes(line, MaxMessageLen)
}

// ProjectRow projects an arbitrary JSONL object onto the 8 allowed fields so
// extra/secret fields injected on disk can never leak through API reads.
func ProjectRow(raw map[string]any) ActivityEvent {
	realm := strings.TrimSpace(strAny(raw["realm"]))
	if !validRealms[realm] {
		realm = ""
	}
	task := strings.TrimSpace(strAny(raw["task"]))
	if !validTasks[task] {
		task = ""
	}
	trigger := strings.TrimSpace(strAny(raw["trigger"]))
	if !validTriggers[trigger] {
		trigger = "unknown"
	}
	return ActivityEvent{
		TS:       truncateRunes(strAny(raw["ts"]), 40),
		UID:      truncateRunes(strAny(raw["uid"]), 80),
		Nickname: truncateRunes(strAny(raw["nickname"]), 120),
		Realm:    realm,
		Task:     task,
		Trigger:  trigger,
		OK:       asBool(raw["ok"]),
		Message:  SafeMessage(strAny(raw["message"])),
	}
}

// Record appends one sanitized activity event to activity_history.jsonl and
// performs bounded compaction when the size or time threshold is reached.
func (s *ActivityStore) Record(event ActivityEvent) (ActivityEvent, error) {
	if event.TS == "" {
		event.TS = s.now().Format(time.RFC3339)
	}
	if !validRealms[event.Realm] {
		event.Realm = ""
	}
	if !validTriggers[event.Trigger] {
		event.Trigger = "unknown"
	}
	event.Message = SafeMessage(event.Message)

	encoded, err := json.Marshal(event)
	if err != nil {
		return event, err
	}
	encoded = append(encoded, '\n')

	path := s.Path()
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return event, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return event, err
	}
	_, writeErr := f.Write(encoded)
	closeErr := f.Close()
	if writeErr != nil {
		return event, writeErr
	}
	if closeErr != nil {
		return event, closeErr
	}

	if s.compactionDueLocked(path) {
		_, _, _ = s.compactLocked(path, MaxRecords, MaxAgeDays)
	}
	return event, nil
}

// Query returns filtered activity history (newest first) in the `/activity/history`
// response shape. Invalid filter arguments populate the "error" field.
func (s *ActivityStore) Query(rng, taskType, result, accountUID string, limit int) map[string]any {
	res, err := s.QueryChecked(rng, taskType, result, accountUID, limit)
	if err != nil {
		return map[string]any{
			"rows":  []ActivityEvent{},
			"total": 0,
			"limit": normalizeLimit(limit),
			"range": strings.ToLower(strings.TrimSpace(rng)),
			"error": err.Error(),
		}
	}
	return res
}

// QueryChecked returns filtered activity history (newest first) and reports an
// explicit error when any filter parameter is invalid.
func (s *ActivityStore) QueryChecked(rng, taskType, result, accountUID string, limit int) (map[string]any, error) {
	key := strings.ToLower(strings.TrimSpace(rng))
	if key == "" {
		key = DefaultRange
	}
	cutoff, hasCutoff, err := s.rangeCutoff(key)
	if err != nil {
		return nil, err
	}

	task := strings.TrimSpace(taskType)
	if task != "" && !validTasks[task] {
		return nil, fmt.Errorf("task must be one of: %s, %s", TaskCheckin, TaskDailyChat)
	}

	resKey := strings.ToLower(strings.TrimSpace(result))
	normResult := ""
	if resKey != "" {
		mapped, ok := resultAliases[resKey]
		if !ok {
			return nil, fmt.Errorf("result must be one of: ok, failed")
		}
		normResult = mapped
	}

	lim := normalizeLimit(limit)
	uid := strings.TrimSpace(accountUID)

	s.mu.Lock()
	rawRows := readRawRows(s.Path())
	s.mu.Unlock()

	matched := make([]ActivityEvent, 0)
	for i := len(rawRows) - 1; i >= 0; i-- {
		row := ProjectRow(rawRows[i])
		if uid != "" && row.UID != uid {
			continue
		}
		if task != "" && row.Task != task {
			continue
		}
		if normResult != "" && row.OK != (normResult == "ok") {
			continue
		}
		if hasCutoff {
			ts, ok := parseActivityTS(row.TS)
			if !ok || ts.Before(cutoff) {
				continue
			}
		}
		matched = append(matched, row)
	}

	paged := matched
	if len(paged) > lim {
		paged = paged[:lim]
	}

	return map[string]any{
		"rows":  paged,
		"total": len(matched),
		"limit": lim,
		"range": key,
		"filters": map[string]any{
			"uid":    uid,
			"task":   task,
			"result": normResult,
		},
	}, nil
}

// Compact trims expired and excess records atomically, returning (kept, dropped).
func (s *ActivityStore) Compact(maxRecords, maxAgeDays int) (int, int, error) {
	if maxRecords <= 0 {
		maxRecords = MaxRecords
	}
	if maxAgeDays <= 0 {
		maxAgeDays = MaxAgeDays
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.compactLocked(s.Path(), maxRecords, maxAgeDays)
}

func (s *ActivityStore) compactionDueLocked(path string) bool {
	if s.lastCompact.IsZero() || s.now().Sub(s.lastCompact) >= CompactInterval {
		return true
	}
	if info, err := os.Stat(path); err == nil && info.Size() > CompactTriggerBytes {
		return true
	}
	return false
}

var activityTmpSeq atomic.Uint64

func (s *ActivityStore) compactLocked(path string, maxRecords, maxAgeDays int) (int, int, error) {
	s.lastCompact = s.now()
	rows := readRawRows(path)
	if len(rows) == 0 {
		return 0, 0, nil
	}
	cutoff := s.now().Add(-time.Duration(maxAgeDays) * 24 * time.Hour)
	keep := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		ts, ok := parseActivityTS(strAny(row["ts"]))
		if ok && ts.Before(cutoff) {
			continue
		}
		keep = append(keep, row)
	}
	if maxRecords > 0 && len(keep) > maxRecords {
		keep = keep[len(keep)-maxRecords:]
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return len(rows), 0, err
	}
	tmpPath := fmt.Sprintf("%s.%d.%d.tmp", path, os.Getpid(), activityTmpSeq.Add(1))
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return len(rows), 0, err
	}
	bw := bufio.NewWriter(f)
	for _, row := range keep {
		b, mErr := json.Marshal(row)
		if mErr != nil {
			continue
		}
		_, _ = bw.Write(b)
		_ = bw.WriteByte('\n')
	}
	if err := bw.Flush(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return len(rows), 0, err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return len(rows), 0, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return len(rows), 0, err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return len(rows), 0, err
	}
	return len(keep), len(rows) - len(keep), nil
}

func (s *ActivityStore) rangeCutoff(key string) (time.Time, bool, error) {
	now := s.now()
	if key == "today" {
		y, m, d := now.Date()
		return time.Date(y, m, d, 0, 0, 0, 0, now.Location()), true, nil
	}
	days, ok := rangeDays[key]
	if !ok {
		return time.Time{}, false, fmt.Errorf("range must be one of: today, 1d, 7d, 30d, 90d, all")
	}
	if days < 0 {
		return time.Time{}, false, nil
	}
	return now.Add(-time.Duration(days) * 24 * time.Hour), true, nil
}

func readRawRows(path string) []map[string]any {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	var rows []map[string]any
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.UseNumber()
		var item map[string]any
		if err := dec.Decode(&item); err != nil || item == nil {
			continue
		}
		rows = append(rows, item)
	}
	return rows
}

func parseActivityTS(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
	} {
		var (
			t   time.Time
			err error
		)
		if layout == time.RFC3339 || layout == time.RFC3339Nano {
			t, err = time.Parse(layout, s)
		} else {
			t, err = time.ParseInLocation(layout, s, time.Local)
		}
		if err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func normalizeLimit(limit int) int {
	if limit <= 0 {
		return DefaultLimit
	}
	if limit > MaxLimit {
		return MaxLimit
	}
	return limit
}

func truncateRunes(s string, maxLen int) string {
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	return string(r[:maxLen])
}

func strAny(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	default:
		return fmt.Sprint(x)
	}
}

func asBool(v any) bool {
	if v == nil {
		return false
	}
	switch x := v.(type) {
	case bool:
		return x
	case int:
		return x != 0
	case int64:
		return x != 0
	case float64:
		return x != 0
	case json.Number:
		f, _ := x.Float64()
		return f != 0
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "1", "true", "yes", "ok", "success":
			return true
		}
	}
	return false
}
