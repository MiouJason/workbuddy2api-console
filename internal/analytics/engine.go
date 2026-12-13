package analytics

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"workbuddy2api-go/internal/pricing"
	"workbuddy2api-go/internal/usage"
)

const (
	// Key bucket sentinel IDs matching wb_proxy.py and dashboard.html.
	KeyBucketBefore  = "__before_keys__"
	KeyBucketAnon    = "__no_key__"
	KeyBucketUnknown = "__unknown_key__"

	unattributedAccount = "(unattributed)"

	// Memory bounds.
	recentRingCap        = 10_000
	maxDistinctKeys      = 500
	maxBucketUnknownKeys = 64
	maxHourlyBuckets     = 72
	maxSeriesHours       = 14 * 24 // 336 hours for 14-day hourly charts
	maxSeriesMinutes     = 6 * 60  // 360 minutes for 6-hour minute charts
	maxDailyBuckets      = 366     // 1 year + 1 day for heatmap
	maxCreditEvents      = 500
	seriesCreditsOutCap  = 50
	keyModelTopN         = 5
	tailSigBytes         = 64

	limitWindowSeconds   = 86400.0
	remainingKeepSeconds = 48 * 3600.0
	maxRemainingPoints   = 50_000
)

var (
	rateLimitResetRe = regexp.MustCompile(`(\d{4}-\d{2}-\d{2}[ T]\d{2}:\d{2}:\d{2})`)
	rateLimitSecRe   = regexp.MustCompile(`(?i)retry[_ -]?after[^0-9]*(\d+(?:\.\d+)?)`)
)

// AccountLookup resolves account metadata for a given uid.
type AccountLookup func(uid string) (nickname, realm string, creditsRemain, creditsSize *float64)

// KeyLookup resolves a human-readable key name for a key ID.
type KeyLookup func(keyID string) string

// Engine is a fast, memory-bounded incremental analytics engine reading
// usage/usage.jsonl (and usage/limit-events.jsonl) and producing the exact JSON
// structures consumed by dashboard.html.
type Engine struct {
	usageDir      string
	usagePath     string
	limitPath     string
	pricer        *pricing.Engine
	accountLookup AccountLookup
	keyLookup     KeyLookup
	startedAt     float64
	nowFn         func() time.Time

	mu sync.Mutex

	// Incremental scanner state for usage.jsonl.
	fileDev uint64
	fileIno uint64
	offset  int64
	tailSig []byte

	// Incremental scanner state for limit-events.jsonl.
	limitDev     uint64
	limitIno     uint64
	limitOffset  int64
	limitTailSig []byte

	// Global counters and key-capping state.
	totalRows       int64
	parsedRows      int64
	realmRows       map[string]int64
	maxAt           float64
	observedAccts   map[string]string // uid -> last seen realm
	unknownKeySet   map[string]struct{}
	overflowedKeys  bool
	creditHistory   []creditEvent // bounded to maxCreditEvents (newest kept)

	// Bounded recent rows ring buffer (size <= recentRingCap).
	ring      []recentRow
	ringHead  int // index of oldest element when ringCount == recentRingCap
	ringCount int

	// All-time aggregates per realm.
	allTime map[string]*realmAgg

	// Full-breakdown hourly buckets (last 72h), keyed by hourStart unix sec.
	hourly map[int64]*timeBucket

	// Full-breakdown daily buckets (last 366d), keyed by local dayStart unix sec.
	daily map[int64]*timeBucket

	// Compact timeseries-only counters:
	// - minuteSeries: last 6h (360 min), keyed by minuteStart unix sec.
	// - hourSeries: last 14d (336h), keyed by hourStart unix sec.
	minuteSeries map[int64]map[string]*seriesCounters
	hourSeries   map[int64]map[string]*seriesCounters

	// Remaining-usage state (48h sliding usage points + limit events).
	remPoints      map[acctModelKey]*tokenPointRing
	remTotalPoints int
	limitEvents    []limitEvent
	limitEventSeen map[string]int // dedup key -> index in limitEvents
}

type acctModelKey struct {
	uid   string
	model string
}

type tokenPoint struct {
	at     float64
	tokens int64
}

type tokenPointRing struct {
	pts []tokenPoint
}

type limitEvent struct {
	At      float64 `json:"at"`
	Account string  `json:"account"`
	Model   string  `json:"model"`
	Realm   string  `json:"realm"`
	Reset   float64 `json:"reset"`
	Sample  int64   `json:"sample"`
}

type creditEvent struct {
	at          float64
	iso         string
	model       string
	account     string
	realm       string
	credit      float64
	totalTokens int64
}

// recentRow is a compact representation of a single usage.jsonl row kept in the
// bounded ring buffer (~200 bytes per entry).
type recentRow struct {
	at               float64
	iso              string
	model            string
	requestedModel   string
	stream           bool
	outcome          string
	kind             string
	elapsedMS        *int64
	ttftMS           *int64
	genMS            *int64
	usageMissing     bool
	promptTokens     int64
	completionTokens int64
	reasoningTokens  int64
	cachedTokens     int64
	totalTokens      int64
	credit           float64
	account          string
	proxySlot        string
	proxyExit        string
	realm            string
	rawKey           string
	keyPresent       bool
	canonKey         string
	costPolicy       string
	costCNY          float64
	costKnown        bool
	costDisabled     bool
	reasoningEffort  string
	tokensPerSec     *float64
	cacheHitPct      *float64
	status           int
	isError          bool
	message          string
}

type statAccum struct {
	requests         int64
	errors           int64
	promptTokens     int64
	completionTokens int64
	reasoningTokens  int64
	cachedTokens     int64
	totalTokens      int64
	credit           float64
	costCNY          float64
	ttftSum          float64
	ttftN            int64
	speedSum         float64
	speedN           int64
	elapsedSum       float64
	elapsedN         int64
	genSum           float64
	genN             int64
}

func (s *statAccum) add(other *statAccum) {
	if other == nil {
		return
	}
	s.requests += other.requests
	s.errors += other.errors
	s.promptTokens += other.promptTokens
	s.completionTokens += other.completionTokens
	s.reasoningTokens += other.reasoningTokens
	s.cachedTokens += other.cachedTokens
	s.totalTokens += other.totalTokens
	s.credit += other.credit
	s.costCNY += other.costCNY
	s.ttftSum += other.ttftSum
	s.ttftN += other.ttftN
	s.speedSum += other.speedSum
	s.speedN += other.speedN
	s.elapsedSum += other.elapsedSum
	s.elapsedN += other.elapsedN
	s.genSum += other.genSum
	s.genN += other.genN
}

type modelMiniStat struct {
	requests  int64
	tokens    int64
	reasoning int64
	costCNY   float64
}

func (m *modelMiniStat) add(o *modelMiniStat) {
	m.requests += o.requests
	m.tokens += o.tokens
	m.reasoning += o.reasoning
	m.costCNY += o.costCNY
}

type snapModelBucket struct {
	requests         int64
	promptTokens     int64
	completionTokens int64
	reasoningTokens  int64
	cachedTokens     int64
	totalTokens      int64
	credit           float64
	costCNY          float64
	accounts         map[string]int64
}

func (b *snapModelBucket) add(o *snapModelBucket) {
	b.requests += o.requests
	b.promptTokens += o.promptTokens
	b.completionTokens += o.completionTokens
	b.reasoningTokens += o.reasoningTokens
	b.cachedTokens += o.cachedTokens
	b.totalTokens += o.totalTokens
	b.credit += o.credit
	b.costCNY += o.costCNY
	for uid, cnt := range o.accounts {
		if b.accounts == nil {
			b.accounts = make(map[string]int64)
		}
		b.accounts[uid] += cnt
	}
}

type acctAgg struct {
	realm   string
	stat    statAccum
	models  map[string]*modelMiniStat
	byAcctM map[string]int64 // completed model counts for /usage/by-account
	okStat  snapModelBucket  // completed-only totals for /usage/by-account
}

type keyAgg struct {
	stat   statAccum
	models map[string]*modelMiniStat
	realms map[string]int64
	lastAt float64
}

type seriesCounters struct {
	requests         int64
	errors           int64
	promptTokens     int64
	completionTokens int64
	reasoningTokens  int64
	cachedTokens     int64
	totalTokens      int64
	credit           float64
}

func (c *seriesCounters) add(o *seriesCounters) {
	if o == nil {
		return
	}
	c.requests += o.requests
	c.errors += o.errors
	c.promptTokens += o.promptTokens
	c.completionTokens += o.completionTokens
	c.reasoningTokens += o.reasoningTokens
	c.cachedTokens += o.cachedTokens
	c.totalTokens += o.totalTokens
	c.credit += o.credit
}

type realmAgg struct {
	// Analytics summary (counts tokens/credit/cost across all non-aborted rows;
	// requests=completed, errors=non-completed).
	summary statAccum
	// Snapshot summary (completed-only tokens; non-aborted credit/cost).
	snapRequests         int64
	snapErrors           int64
	snapPromptTokens     int64
	snapCompletionTokens int64
	snapReasoningTokens  int64
	snapCachedTokens     int64
	snapTotalTokens      int64
	snapCredit           float64
	snapCostCNY          float64
	costMissing          map[string]int64

	snapByModel     map[string]*snapModelBucket
	snapByModelAcct map[string]map[string]*snapModelBucket // model -> acct -> bucket

	models map[string]*statAccum
	accts  map[string]*acctAgg
	keys   map[string]*keyAgg
	series seriesCounters

	bucketUnknownKeys int
}

func newRealmAgg() *realmAgg {
	return &realmAgg{
		costMissing:     make(map[string]int64),
		snapByModel:     make(map[string]*snapModelBucket),
		snapByModelAcct: make(map[string]map[string]*snapModelBucket),
		models:          make(map[string]*statAccum),
		accts:           make(map[string]*acctAgg),
		keys:            make(map[string]*keyAgg),
	}
}

type timeBucket struct {
	start  int64
	realms map[string]*realmAgg
}

func newTimeBucket(start int64) *timeBucket {
	return &timeBucket{
		start:  start,
		realms: make(map[string]*realmAgg, 4),
	}
}

// NewEngine creates an incremental analytics engine rooted at usageDir.
func NewEngine(
	usageDir string,
	pricer *pricing.Engine,
	accountLookup func(uid string) (nickname, realm string, creditsRemain, creditsSize *float64),
	keyLookup func(keyID string) string,
) *Engine {
	e := &Engine{
		usageDir:      usageDir,
		usagePath:     filepath.Join(usageDir, "usage.jsonl"),
		limitPath:     filepath.Join(usageDir, "limit-events.jsonl"),
		pricer:        pricer,
		accountLookup: accountLookup,
		keyLookup:     keyLookup,
		startedAt:     float64(time.Now().UnixNano()) / 1e9,
		nowFn:         time.Now,
	}
	e.resetLocked()
	return e
}

func (e *Engine) resetLocked() {
	e.offset = 0
	e.tailSig = nil
	e.totalRows = 0
	e.parsedRows = 0
	e.realmRows = make(map[string]int64)
	e.maxAt = 0
	e.observedAccts = make(map[string]string)
	e.unknownKeySet = make(map[string]struct{})
	e.overflowedKeys = false
	e.creditHistory = nil
	e.ring = make([]recentRow, 0, minInt(recentRingCap, 256))
	e.ringHead = 0
	e.ringCount = 0
	e.allTime = make(map[string]*realmAgg)
	e.hourly = make(map[int64]*timeBucket)
	e.daily = make(map[int64]*timeBucket)
	e.minuteSeries = make(map[int64]map[string]*seriesCounters)
	e.hourSeries = make(map[int64]map[string]*seriesCounters)
	e.remPoints = make(map[acctModelKey]*tokenPointRing)
	e.remTotalPoints = 0
	e.limitEvents = nil
	e.limitEventSeen = make(map[string]int)
	e.limitOffset = 0
	e.limitTailSig = nil

	// Seed allTime totals from usage/archives/archive-summary.json so archived
	// monthly history remains reflected in all-time summary counters.
	arch := usage.LoadArchiveSummary(e.usageDir)
	for realm, s := range arch.ByRealm {
		if s.Requests == 0 && s.Errors == 0 && s.TotalTokens == 0 {
			continue
		}
		ra := newRealmAgg()
		ra.summary.requests = s.Requests
		ra.summary.errors = s.Errors
		ra.summary.promptTokens = s.PromptTokens
		ra.summary.completionTokens = s.CompletionTokens
		ra.summary.reasoningTokens = s.ReasoningTokens
		ra.summary.cachedTokens = s.CachedTokens
		ra.summary.totalTokens = s.TotalTokens
		ra.summary.credit = s.Credit
		ra.summary.elapsedSum = float64(s.ElapsedSum)
		ra.summary.elapsedN = s.ElapsedN
		ra.summary.ttftSum = float64(s.TTFTSum)
		ra.summary.ttftN = s.TTFTN
		ra.summary.speedSum = s.SpeedSum
		ra.summary.speedN = s.SpeedN
		ra.snapRequests = s.Requests
		ra.snapErrors = s.Errors
		ra.snapPromptTokens = s.PromptTokens
		ra.snapCompletionTokens = s.CompletionTokens
		ra.snapReasoningTokens = s.ReasoningTokens
		ra.snapCachedTokens = s.CachedTokens
		ra.snapTotalTokens = s.TotalTokens
		ra.snapCredit = s.Credit
		e.allTime[realm] = ra
	}
}

// ---- incremental JSONL scanner ---------------------------------------------

type flexError struct {
	isErr bool
	msg   string
}

func (fe *flexError) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		return nil
	}
	if bytes.Equal(b, []byte("true")) {
		fe.isErr = true
		return nil
	}
	if bytes.Equal(b, []byte("false")) {
		fe.isErr = false
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		if strings.TrimSpace(s) != "" {
			fe.isErr = true
			fe.msg = s
		}
		return nil
	}
	return nil
}

type flexFloat struct {
	val float64
	set bool
}

func (ff *flexFloat) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		return nil
	}
	var f float64
	if err := json.Unmarshal(b, &f); err == nil {
		if !math.IsNaN(f) && !math.IsInf(f, 0) {
			ff.val = f
			ff.set = true
		}
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		if parsed, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil && !math.IsNaN(parsed) && !math.IsInf(parsed, 0) {
			ff.val = parsed
			ff.set = true
		}
	}
	return nil
}

type flexInt64 struct {
	val int64
	set bool
}

func (fi *flexInt64) UnmarshalJSON(b []byte) error {
	var ff flexFloat
	if err := ff.UnmarshalJSON(b); err != nil {
		return err
	}
	if ff.set {
		fi.val = int64(math.Round(ff.val))
		fi.set = true
	}
	return nil
}

type rawJSONRow struct {
	At               flexFloat `json:"at"`
	ISO              string    `json:"iso"`
	Model            string    `json:"model"`
	RequestedModel   string    `json:"requested_model"`
	Stream           bool      `json:"stream"`
	Outcome          string    `json:"outcome"`
	Kind             string    `json:"kind"`
	ElapsedMS        flexInt64 `json:"elapsed_ms"`
	TTFTMS           flexInt64 `json:"ttft_ms"`
	GenMS            flexInt64 `json:"gen_ms"`
	UsageMissing     bool      `json:"usage_missing"`
	PromptTokens     flexInt64 `json:"prompt_tokens"`
	CompletionTokens flexInt64 `json:"completion_tokens"`
	ReasoningTokens  flexInt64 `json:"reasoning_tokens"`
	CachedTokens     flexInt64 `json:"cached_tokens"`
	TotalTokens      flexInt64 `json:"total_tokens"`
	Credit           flexFloat `json:"credit"`
	Account          string    `json:"account"`
	ProxySlot        string    `json:"proxy_slot"`
	ProxyExit        string    `json:"proxy_exit"`
	Realm            string    `json:"realm"`
	Key              *string   `json:"key"`
	CostPolicy       string    `json:"cost_policy"`
	ReasoningEffort  string    `json:"reasoning_effort"`
	TokensPerSec     flexFloat `json:"tokens_per_sec"`
	CacheHitPct      flexFloat `json:"cache_hit_pct"`
	Status           flexInt64 `json:"status"`
	Error            flexError `json:"error"`
	Message          string    `json:"message"`
}

func fileDevInoSize(path string) (dev, ino uint64, size int64, ok bool) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, 0, 0, false
	}
	if st, good := info.Sys().(*syscall.Stat_t); good {
		return uint64(st.Dev), uint64(st.Ino), info.Size(), true
	}
	return 0, 0, info.Size(), true
}

func readTailSig(f *os.File, offset int64) []byte {
	if offset <= 0 {
		return nil
	}
	start := offset - tailSigBytes
	if start < 0 {
		start = 0
	}
	buf := make([]byte, offset-start)
	n, err := f.ReadAt(buf, start)
	if err != nil && err != io.EOF {
		return nil
	}
	return buf[:n]
}

// syncLocked incrementally reads any newly appended lines from usage.jsonl and
// limit-events.jsonl. Must be called with e.mu held.
func (e *Engine) syncLocked() {
	e.syncUsageLocked()
	e.syncLimitEventsLocked()
}

func (e *Engine) syncUsageLocked() {
	if e.usagePath == "" {
		return
	}
	dev, ino, size, ok := fileDevInoSize(e.usagePath)
	if !ok {
		if e.offset > 0 || e.totalRows > 0 {
			e.resetLocked()
		}
		return
	}

	// Fast path: unchanged file and already at EOF.
	if e.offset > 0 && dev == e.fileDev && ino == e.fileIno && size == e.offset {
		return
	}

	f, err := os.Open(e.usagePath)
	if err != nil {
		return
	}
	defer f.Close()

	needReset := false
	if e.offset > 0 {
		if dev != e.fileDev || ino != e.fileIno || size < e.offset {
			needReset = true
		} else if len(e.tailSig) > 0 {
			curSig := readTailSig(f, e.offset)
			if !bytes.Equal(curSig, e.tailSig) {
				needReset = true
			}
		}
	}
	if needReset {
		e.resetLocked()
	}

	e.fileDev = dev
	e.fileIno = ino

	if _, err := f.Seek(e.offset, io.SeekStart); err != nil {
		return
	}

	reader := bufio.NewReaderSize(f, 256*1024)
	pos := e.offset
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) == 0 && readErr != nil {
			break
		}
		// Never consume a partial trailing line without '\n' so concurrent writers
		// don't cause torn parses.
		if !bytes.HasSuffix(line, []byte("\n")) {
			break
		}
		pos += int64(len(line))
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			e.ingestLineLocked(trimmed)
		}
		if readErr != nil {
			break
		}
	}

	if pos != e.offset {
		e.offset = pos
		e.tailSig = readTailSig(f, pos)
		e.pruneOldBucketsLocked()
	}
}

func (e *Engine) syncLimitEventsLocked() {
	if e.limitPath == "" {
		return
	}
	dev, ino, size, ok := fileDevInoSize(e.limitPath)
	if !ok {
		return
	}
	if e.limitOffset > 0 && dev == e.limitDev && ino == e.limitIno && size == e.limitOffset {
		return
	}
	f, err := os.Open(e.limitPath)
	if err != nil {
		return
	}
	defer f.Close()

	if e.limitOffset > 0 {
		if dev != e.limitDev || ino != e.limitIno || size < e.limitOffset || !bytes.Equal(readTailSig(f, e.limitOffset), e.limitTailSig) {
			e.limitOffset = 0
			e.limitTailSig = nil
		}
	}
	e.limitDev = dev
	e.limitIno = ino
	if _, err := f.Seek(e.limitOffset, io.SeekStart); err != nil {
		return
	}
	reader := bufio.NewReaderSize(f, 64*1024)
	pos := e.limitOffset
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) == 0 && readErr != nil {
			break
		}
		if !bytes.HasSuffix(line, []byte("\n")) {
			break
		}
		pos += int64(len(line))
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var ev limitEvent
			if json.Unmarshal(trimmed, &ev) == nil && ev.Account != "" && ev.Model != "" && ev.Reset > 0 {
				e.mergeLimitEventLocked(ev)
			}
		}
		if readErr != nil {
			break
		}
	}
	if pos != e.limitOffset {
		e.limitOffset = pos
		e.limitTailSig = readTailSig(f, pos)
	}
}

func (e *Engine) ingestLineLocked(line []byte) {
	e.totalRows++
	var raw rawJSONRow
	if err := json.Unmarshal(line, &raw); err != nil {
		return
	}
	e.parsedRows++
	row := e.normalizeRowLocked(&raw)
	e.realmRows[row.realm]++
	if row.at > e.maxAt {
		e.maxAt = row.at
	}
	if row.account != "" {
		e.observedAccts[row.account] = row.realm
	}

	// Push to bounded recent ring.
	e.pushRingLocked(row)

	// Fold into all-time realm bucket.
	allAgg := e.realmAggLocked(e.allTime, row.realm)
	e.foldRowIntoAggLocked(allAgg, &row, false)

	// Fold into daily bucket (kept for 366 days).
	if row.at > 0 {
		dayStart := localDayStart(row.at)
		if e.maxAt == 0 || dayStart >= localDayStart(e.maxAt)-int64(maxDailyBuckets)*86400 {
			db := e.daily[dayStart]
			if db == nil {
				db = newTimeBucket(dayStart)
				e.daily[dayStart] = db
			}
			dAgg := e.realmAggLocked(db.realms, row.realm)
			e.foldRowIntoAggLocked(dAgg, &row, true)
		}

		// Fold into full-breakdown hourly bucket (last 72h).
		hourStart := localHourStart(row.at)
		if e.maxAt == 0 || hourStart >= localHourStart(e.maxAt)-int64(maxHourlyBuckets)*3600 {
			hb := e.hourly[hourStart]
			if hb == nil {
				hb = newTimeBucket(hourStart)
				e.hourly[hourStart] = hb
			}
			hAgg := e.realmAggLocked(hb.realms, row.realm)
			e.foldRowIntoAggLocked(hAgg, &row, true)
		}

		// Fold into compact timeseries hourly counters (last 14d).
		if e.maxAt == 0 || hourStart >= localHourStart(e.maxAt)-int64(maxSeriesHours)*3600 {
			hm := e.hourSeries[hourStart]
			if hm == nil {
				hm = make(map[string]*seriesCounters, 2)
				e.hourSeries[hourStart] = hm
			}
			sc := hm[row.realm]
			if sc == nil {
				sc = &seriesCounters{}
				hm[row.realm] = sc
			}
			feedSeriesCounters(sc, &row)
		}

		// Fold into compact timeseries minute counters (last 6h).
		minStart := (int64(row.at) / 60) * 60
		if e.maxAt == 0 || minStart >= (int64(e.maxAt)/60)*60-int64(maxSeriesMinutes)*60 {
			mm := e.minuteSeries[minStart]
			if mm == nil {
				mm = make(map[string]*seriesCounters, 2)
				e.minuteSeries[minStart] = mm
			}
			sc := mm[row.realm]
			if sc == nil {
				sc = &seriesCounters{}
				mm[row.realm] = sc
			}
			feedSeriesCounters(sc, &row)
		}
	}

	// Track credited rows for timeseries credit history.
	if row.credit > 0 {
		e.creditHistory = append(e.creditHistory, creditEvent{
			at:          row.at,
			iso:         row.iso,
			model:       row.model,
			account:     row.account,
			realm:       row.realm,
			credit:      row.credit,
			totalTokens: row.totalTokens,
		})
		if len(e.creditHistory) > maxCreditEvents*2 {
			sort.SliceStable(e.creditHistory, func(i, j int) bool {
				return e.creditHistory[i].at > e.creditHistory[j].at
			})
			e.creditHistory = e.creditHistory[:maxCreditEvents]
		}
	}

	// Fold into remaining-usage tracker (48h window + 429 rate-limit detection).
	e.foldRemainingLocked(&row)
}

func (e *Engine) normalizeRowLocked(raw *rawJSONRow) recentRow {
	outcome := strings.TrimSpace(raw.Outcome)
	if outcome == "" {
		if raw.Error.isErr {
			outcome = "failed"
		} else {
			outcome = "completed"
		}
	}
	kind := strings.TrimSpace(raw.Kind)
	if kind == "" {
		kind = "chat"
	}
	realm := strings.TrimSpace(raw.Realm)
	if realm == "" && raw.Account != "" && e.accountLookup != nil {
		_, r, _, _ := e.accountLookup(raw.Account)
		realm = strings.TrimSpace(r)
	}
	if realm == "" {
		realm = "intl"
	}

	var rawKey string
	var keyPresent bool
	if raw.Key != nil {
		keyPresent = true
		rawKey = strings.TrimSpace(*raw.Key)
	}
	canonKey := e.canonicalizeKeyLocked(rawKey, keyPresent)

	var elapsedPtr, ttftPtr, genPtr *int64
	if raw.ElapsedMS.set {
		v := raw.ElapsedMS.val
		elapsedPtr = &v
	}
	if raw.TTFTMS.set {
		v := raw.TTFTMS.val
		ttftPtr = &v
	}
	if raw.GenMS.set {
		v := raw.GenMS.val
		genPtr = &v
	}
	var tpsPtr, hitPtr *float64
	if raw.TokensPerSec.set {
		v := raw.TokensPerSec.val
		tpsPtr = &v
	}
	if raw.CacheHitPct.set {
		v := raw.CacheHitPct.val
		hitPtr = &v
	}

	msg := raw.Message
	if msg == "" {
		msg = raw.Error.msg
	}

	var costCNY float64
	var costKnown, costDisabled bool
	if e.pricer != nil {
		rc := e.pricer.CostForRow(
			raw.Model,
			raw.CostPolicy,
			raw.At.val,
			raw.PromptTokens.val,
			raw.CompletionTokens.val,
			raw.CachedTokens.val,
			false,
		)
		costCNY = rc.CNY
		costKnown = rc.Known
		costDisabled = rc.Disabled
	}

	return recentRow{
		at:               raw.At.val,
		iso:              raw.ISO,
		model:            raw.Model,
		requestedModel:   raw.RequestedModel,
		stream:           raw.Stream,
		outcome:          outcome,
		kind:             kind,
		elapsedMS:        elapsedPtr,
		ttftMS:           ttftPtr,
		genMS:            genPtr,
		usageMissing:     raw.UsageMissing,
		promptTokens:     raw.PromptTokens.val,
		completionTokens: raw.CompletionTokens.val,
		reasoningTokens:  raw.ReasoningTokens.val,
		cachedTokens:     raw.CachedTokens.val,
		totalTokens:      raw.TotalTokens.val,
		credit:           raw.Credit.val,
		account:          raw.Account,
		proxySlot:        strings.TrimSpace(raw.ProxySlot),
		proxyExit:        strings.TrimSpace(raw.ProxyExit),
		realm:            realm,
		rawKey:           rawKey,
		keyPresent:       keyPresent,
		canonKey:         canonKey,
		costPolicy:       raw.CostPolicy,
		costCNY:          costCNY,
		costKnown:        costKnown,
		costDisabled:     costDisabled,
		reasoningEffort:  raw.ReasoningEffort,
		tokensPerSec:     tpsPtr,
		cacheHitPct:      hitPtr,
		status:           int(raw.Status.val),
		isError:          raw.Error.isErr || outcome != "completed",
		message:          msg,
	}
}

func (e *Engine) isRecognizedKey(keyID string) bool {
	if keyID == "" || keyID == "launcher" || keyID == KeyBucketBefore || keyID == KeyBucketAnon || keyID == KeyBucketUnknown {
		return true
	}
	if e.keyLookup != nil {
		name := strings.TrimSpace(e.keyLookup(keyID))
		if name != "" && name != keyID {
			return true
		}
	}
	return false
}

func (e *Engine) canonicalizeKeyLocked(rawKey string, present bool) string {
	if !present {
		return KeyBucketBefore
	}
	if rawKey == "" {
		return KeyBucketAnon
	}
	if e.isRecognizedKey(rawKey) {
		return rawKey
	}
	if _, ok := e.unknownKeySet[rawKey]; ok {
		return rawKey
	}
	if len(e.unknownKeySet) < maxDistinctKeys {
		e.unknownKeySet[rawKey] = struct{}{}
		return rawKey
	}
	e.overflowedKeys = true
	return KeyBucketUnknown
}

func (e *Engine) pushRingLocked(r recentRow) {
	if len(e.ring) < recentRingCap {
		e.ring = append(e.ring, r)
		e.ringCount = len(e.ring)
		return
	}
	e.ring[e.ringHead] = r
	e.ringHead = (e.ringHead + 1) % recentRingCap
	e.ringCount = recentRingCap
}

// ringAt returns the i-th oldest element in the ring (0 <= i < e.ringCount).
func (e *Engine) ringAtLocked(i int) *recentRow {
	if e.ringCount < recentRingCap {
		return &e.ring[i]
	}
	return &e.ring[(e.ringHead+i)%recentRingCap]
}

func (e *Engine) realmAggLocked(m map[string]*realmAgg, realm string) *realmAgg {
	agg := m[realm]
	if agg == nil {
		agg = newRealmAgg()
		m[realm] = agg
	}
	return agg
}

func (e *Engine) foldRowIntoAggLocked(agg *realmAgg, r *recentRow, capBucketKeys bool) {
	isErr := r.outcome != "completed"
	model := r.model
	if model == "" {
		model = "unknown"
	}
	acctKey := r.account
	if acctKey == "" {
		acctKey = unattributedAccount
	}

	// Series counters
	feedSeriesCounters(&agg.series, r)

	// Analytics summary
	feedStat(&agg.summary, r, isErr)

	// Per-model analytics
	ms := agg.models[model]
	if ms == nil {
		ms = &statAccum{}
		agg.models[model] = ms
	}
	feedStat(ms, r, isErr)

	// Per-account analytics & by-account totals
	aa := agg.accts[acctKey]
	if aa == nil {
		aa = &acctAgg{
			realm:   r.realm,
			models:  make(map[string]*modelMiniStat),
			byAcctM: make(map[string]int64),
		}
		agg.accts[acctKey] = aa
	}
	feedStat(&aa.stat, r, isErr)
	if !isErr {
		am := aa.models[model]
		if am == nil {
			am = &modelMiniStat{}
			aa.models[model] = am
		}
		am.requests++
		am.tokens += r.totalTokens
		am.reasoning += r.reasoningTokens
		am.costCNY += r.costCNY

		aa.okStat.requests++
		aa.okStat.promptTokens += r.promptTokens
		aa.okStat.completionTokens += r.completionTokens
		aa.okStat.reasoningTokens += r.reasoningTokens
		aa.okStat.cachedTokens += r.cachedTokens
		aa.okStat.totalTokens += r.totalTokens
		aa.byAcctM[model]++
	}

	// Per-key analytics (with per-bucket unknown key cap to prevent day/hour map explosion)
	kID := r.canonKey
	if capBucketKeys && kID != KeyBucketUnknown && !e.isRecognizedKey(kID) {
		if _, exists := agg.keys[kID]; !exists {
			if agg.bucketUnknownKeys >= maxBucketUnknownKeys {
				kID = KeyBucketUnknown
			} else {
				agg.bucketUnknownKeys++
			}
		}
	}
	ka := agg.keys[kID]
	if ka == nil {
		ka = &keyAgg{
			models: make(map[string]*modelMiniStat),
			realms: make(map[string]int64),
		}
		agg.keys[kID] = ka
	}
	feedStat(&ka.stat, r, isErr)
	if !isErr {
		km := ka.models[model]
		if km == nil {
			km = &modelMiniStat{}
			ka.models[model] = km
		}
		km.requests++
		km.tokens += r.totalTokens
		km.reasoning += r.reasoningTokens
		km.costCNY += r.costCNY
	}
	ka.realms[r.realm]++
	if r.at > ka.lastAt {
		ka.lastAt = r.at
	}

	// Snapshot totals (matches wb_proxy.py _fold_usage_snapshot)
	if isErr {
		agg.snapErrors++
		if r.outcome != "client_aborted" {
			agg.snapCredit += r.credit
			if r.costKnown {
				agg.snapCostCNY += r.costCNY
			} else if !r.costDisabled {
				agg.costMissing[model]++
			}
		}
		return
	}

	agg.snapRequests++
	agg.snapPromptTokens += r.promptTokens
	agg.snapCompletionTokens += r.completionTokens
	agg.snapReasoningTokens += r.reasoningTokens
	agg.snapCachedTokens += r.cachedTokens
	agg.snapTotalTokens += r.totalTokens
	agg.snapCredit += r.credit
	if r.costKnown {
		agg.snapCostCNY += r.costCNY
	} else if !r.costDisabled {
		agg.costMissing[model]++
	}

	bm := agg.snapByModel[model]
	if bm == nil {
		bm = &snapModelBucket{accounts: make(map[string]int64)}
		agg.snapByModel[model] = bm
	}
	feedSnapBucket(bm, r)

	bmaMap := agg.snapByModelAcct[model]
	if bmaMap == nil {
		bmaMap = make(map[string]*snapModelBucket)
		agg.snapByModelAcct[model] = bmaMap
	}
	bma := bmaMap[acctKey]
	if bma == nil {
		bma = &snapModelBucket{accounts: make(map[string]int64)}
		bmaMap[acctKey] = bma
	}
	feedSnapBucket(bma, r)
}

func feedStat(s *statAccum, r *recentRow, isErr bool) {
	if isErr {
		s.errors++
	} else {
		s.requests++
	}
	s.promptTokens += r.promptTokens
	s.completionTokens += r.completionTokens
	s.reasoningTokens += r.reasoningTokens
	s.cachedTokens += r.cachedTokens
	s.totalTokens += r.totalTokens
	s.credit += r.credit
	if r.costKnown {
		s.costCNY += r.costCNY
	}
	if r.ttftMS != nil && *r.ttftMS > 0 {
		s.ttftSum += float64(*r.ttftMS)
		s.ttftN++
	}
	if r.tokensPerSec != nil && *r.tokensPerSec > 0 {
		s.speedSum += *r.tokensPerSec
		s.speedN++
	}
	if r.elapsedMS != nil && *r.elapsedMS > 0 {
		s.elapsedSum += float64(*r.elapsedMS)
		s.elapsedN++
	}
	if r.genMS != nil && *r.genMS > 0 {
		s.genSum += float64(*r.genMS)
		s.genN++
	}
}

func feedSnapBucket(b *snapModelBucket, r *recentRow) {
	b.requests++
	b.promptTokens += r.promptTokens
	b.completionTokens += r.completionTokens
	b.reasoningTokens += r.reasoningTokens
	b.cachedTokens += r.cachedTokens
	b.totalTokens += r.totalTokens
	b.credit += r.credit
	if r.costKnown {
		b.costCNY += r.costCNY
	}
	if r.account != "" {
		if b.accounts == nil {
			b.accounts = make(map[string]int64)
		}
		b.accounts[r.account]++
	}
}

func feedSeriesCounters(c *seriesCounters, r *recentRow) {
	if r.outcome == "completed" {
		c.requests++
		c.promptTokens += r.promptTokens
		c.completionTokens += r.completionTokens
		c.reasoningTokens += r.reasoningTokens
		c.cachedTokens += r.cachedTokens
		c.totalTokens += r.totalTokens
	} else {
		c.errors++
	}
	if r.outcome != "client_aborted" {
		c.credit += r.credit
	}
}

func (e *Engine) pruneOldBucketsLocked() {
	if e.maxAt <= 0 {
		return
	}
	dayFloor := localDayStart(e.maxAt) - int64(maxDailyBuckets)*86400
	for k := range e.daily {
		if k < dayFloor {
			delete(e.daily, k)
		}
	}
	hourFloor := localHourStart(e.maxAt) - int64(maxHourlyBuckets)*3600
	for k := range e.hourly {
		if k < hourFloor {
			delete(e.hourly, k)
		}
	}
	seriesHourFloor := localHourStart(e.maxAt) - int64(maxSeriesHours)*3600
	for k := range e.hourSeries {
		if k < seriesHourFloor {
			delete(e.hourSeries, k)
		}
	}
	minFloor := (int64(e.maxAt)/60)*60 - int64(maxSeriesMinutes)*60
	for k := range e.minuteSeries {
		if k < minFloor {
			delete(e.minuteSeries, k)
		}
	}
}

func (e *Engine) foldRemainingLocked(r *recentRow) {
	if r.account == "" || r.model == "" || r.at <= 0 {
		return
	}
	key := acctModelKey{uid: r.account, model: r.model}
	if r.status == 429 {
		if reset, ok := parseRateLimitReset(r.message, r.at); ok {
			sample := e.sumRemainingRangeLocked(key, reset-limitWindowSeconds, r.at)
			e.mergeLimitEventLocked(limitEvent{
				At:      r.at,
				Account: r.account,
				Model:   r.model,
				Realm:   r.realm,
				Reset:   reset,
				Sample:  sample,
			})
		}
		return
	}
	if r.isError || r.usageMissing || r.outcome == "client_aborted" {
		return
	}
	if e.maxAt > 0 && r.at < e.maxAt-remainingKeepSeconds {
		return
	}
	ring := e.remPoints[key]
	if ring == nil {
		ring = &tokenPointRing{}
		e.remPoints[key] = ring
	}
	ring.pts = append(ring.pts, tokenPoint{at: r.at, tokens: r.totalTokens})
	e.remTotalPoints++

	// Trim points older than 48h for this pair.
	cutoff := r.at - remainingKeepSeconds
	if len(ring.pts) > 0 && ring.pts[0].at < cutoff {
		drop := sort.Search(len(ring.pts), func(i int) bool {
			return ring.pts[i].at >= cutoff
		})
		if drop > 0 {
			ring.pts = ring.pts[drop:]
			e.remTotalPoints -= drop
		}
	}
	// Global safety cap to bound memory under extreme bursts.
	if e.remTotalPoints > maxRemainingPoints {
		e.trimAllRemainingLocked(e.maxAt - remainingKeepSeconds)
	}
}

func (e *Engine) trimAllRemainingLocked(cutoff float64) {
	total := 0
	for k, ring := range e.remPoints {
		drop := sort.Search(len(ring.pts), func(i int) bool {
			return ring.pts[i].at >= cutoff
		})
		if drop > 0 {
			ring.pts = ring.pts[drop:]
		}
		if len(ring.pts) == 0 {
			delete(e.remPoints, k)
			continue
		}
		total += len(ring.pts)
	}
	e.remTotalPoints = total
}

func (e *Engine) mergeLimitEventLocked(ev limitEvent) {
	// Dedup by (account, model, rounded reset second) matching wb_proxy.py.
	key := ev.Account + "\x00" + ev.Model + "\x00" + strconv.FormatInt(int64(math.Round(ev.Reset)), 10)
	if idx, exists := e.limitEventSeen[key]; exists {
		if ev.Sample > e.limitEvents[idx].Sample {
			e.limitEvents[idx].Sample = ev.Sample
		}
		if ev.At > 0 && (e.limitEvents[idx].At == 0 || ev.At < e.limitEvents[idx].At) {
			e.limitEvents[idx].At = ev.At
		}
		if e.limitEvents[idx].Realm == "" && ev.Realm != "" {
			e.limitEvents[idx].Realm = ev.Realm
		}
		return
	}
	e.limitEventSeen[key] = len(e.limitEvents)
	e.limitEvents = append(e.limitEvents, ev)
}

func (e *Engine) sumRemainingRangeLocked(key acctModelKey, lo, hi float64) int64 {
	ring := e.remPoints[key]
	if ring == nil || len(ring.pts) == 0 {
		return 0
	}
	var sum int64
	for _, p := range ring.pts {
		if p.at >= lo && p.at <= hi {
			sum += p.tokens
		}
	}
	return sum
}

func parseRateLimitReset(msg string, at float64) (float64, bool) {
	if msg == "" {
		return 0, false
	}
	if m := rateLimitResetRe.FindStringSubmatch(msg); len(m) == 2 {
		ts := strings.Replace(m[1], "T", " ", 1)
		if t, err := time.ParseInLocation("2006-01-02 15:04:05", ts, time.Local); err == nil {
			return float64(t.Unix()), true
		}
	}
	if m := rateLimitSecRe.FindStringSubmatch(msg); len(m) == 2 {
		if sec, err := strconv.ParseFloat(m[1], 64); err == nil && sec > 0 {
			return at + sec, true
		}
	}
	return 0, false
}

// ---- query helpers: realm & time range resolution --------------------------

func normalizeRealmFilter(realm string) string {
	r := strings.ToLower(strings.TrimSpace(realm))
	if r == "" || r == "all" {
		return ""
	}
	return r
}

func (e *Engine) resolveRange(rng, sinceStr, untilStr string) (lo, hi *float64) {
	now := e.nowFn()
	nowSec := float64(now.UnixNano()) / 1e9
	v := strings.ToLower(strings.TrimSpace(rng))
	switch v {
	case "today", "day", "1d":
		m := float64(localMidnight(now, 0))
		return &m, nil
	case "3d", "d3":
		s := nowSec - 3*86400
		return &s, nil
	case "week", "w":
		// Monday start matching wb_proxy.py (Python tm_wday: Mon=0..Sun=6)
		wday := (int(now.Weekday()) + 6) % 7
		m := float64(localMidnight(now, wday))
		return &m, nil
	case "7d":
		s := nowSec - 7*86400
		return &s, nil
	case "month", "m":
		first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
		m := float64(first.Unix())
		return &m, nil
	case "30d", "d30":
		s := nowSec - 30*86400
		return &s, nil
	case "custom":
		lo = parseEpochOrTime(sinceStr)
		hi = parseEpochOrTime(untilStr)
		if lo != nil && hi != nil && *hi < *lo {
			lo, hi = hi, lo
		}
		return lo, hi
	default:
		// "all" or empty: if caller still passed explicit since/until, honor them.
		if sinceStr != "" || untilStr != "" {
			lo = parseEpochOrTime(sinceStr)
			hi = parseEpochOrTime(untilStr)
			if lo != nil && hi != nil && *hi < *lo {
				lo, hi = hi, lo
			}
			return lo, hi
		}
		return nil, nil
	}
}

func parseEpochOrTime(s string) *float64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 0 {
		return &f
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"} {
		var (
			t   time.Time
			err error
		)
		if layout == time.RFC3339 {
			t, err = time.Parse(layout, s)
		} else {
			t, err = time.ParseInLocation(layout, s, time.Local)
		}
		if err == nil {
			v := float64(t.Unix())
			return &v
		}
	}
	return nil
}

func localMidnight(t time.Time, daysBack int) int64 {
	lt := t.Local()
	d := time.Date(lt.Year(), lt.Month(), lt.Day()-daysBack, 0, 0, 0, 0, lt.Location())
	return d.Unix()
}

func localDayStart(epoch float64) int64 {
	return localMidnight(time.Unix(int64(epoch), 0), 0)
}

func localHourStart(epoch float64) int64 {
	lt := time.Unix(int64(epoch), 0).Local()
	return time.Date(lt.Year(), lt.Month(), lt.Day(), lt.Hour(), 0, 0, 0, lt.Location()).Unix()
}

func (e *Engine) usdCNY() float64 {
	if e.pricer != nil {
		return e.pricer.USDCNY()
	}
	return pricing.DefaultUSDCNY
}

// collectWindowAggLocked builds a realm -> *realmAgg map covering [lo, hi] for
// realmFilter ("" means all realms).
func (e *Engine) collectWindowAggLocked(realmFilter string, lo, hi *float64) map[string]*realmAgg {
	// Open window: return allTime directly.
	if lo == nil && hi == nil {
		return e.filterRealmMap(e.allTime, realmFilter)
	}

	// If the recent ring holds all rows that could fall inside [lo, hi],
	// fold directly from the ring for exact second-level precision!
	ringCoversLo := false
	if e.parsedRows <= int64(e.ringCount) {
		ringCoversLo = true
	} else if e.ringCount > 0 && lo != nil && e.ringAtLocked(0).at <= *lo {
		ringCoversLo = true
	}
	if ringCoversLo {
		out := make(map[string]*realmAgg)
		for i := 0; i < e.ringCount; i++ {
			r := e.ringAtLocked(i)
			if realmFilter != "" && r.realm != realmFilter {
				continue
			}
			if lo != nil && r.at < *lo {
				continue
			}
			if hi != nil && r.at > *hi {
				continue
			}
			agg := e.realmAggLocked(out, r.realm)
			e.foldRowIntoAggLocked(agg, r, false)
		}
		return out
	}

	// Otherwise combine compact hourly (last 72h) and daily (last 366d) buckets.
	out := make(map[string]*realmAgg)
	var loVal, hiVal float64
	if lo != nil {
		loVal = *lo
	}
	if hi != nil {
		hiVal = *hi
	} else {
		hiVal = math.MaxFloat64
	}

	// Find earliest hourly bucket boundary.
	earliestHour := int64(math.MaxInt64)
	for hs := range e.hourly {
		if hs < earliestHour {
			earliestHour = hs
		}
	}

	// 1) If window is entirely within hourly coverage, sum matching hourly buckets.
	if lo != nil && earliestHour != math.MaxInt64 && int64(loVal) >= earliestHour {
		loHour := localHourStart(loVal)
		for hs, hb := range e.hourly {
			if hs < loHour {
				continue
			}
			if hi != nil && float64(hs) > hiVal {
				continue
			}
			for rName, rAgg := range hb.realms {
				if realmFilter != "" && rName != realmFilter {
					continue
				}
				mergeRealmAgg(e.realmAggLocked(out, rName), rAgg)
			}
		}
		return out
	}

	// 2) Sum daily buckets overlapping [lo, hi].
	loDay := int64(math.MinInt64)
	if lo != nil {
		loDay = localDayStart(loVal)
	}
	for ds, db := range e.daily {
		dayEnd := ds + 86400
		if lo != nil && float64(dayEnd) <= loVal {
			continue
		}
		if hi != nil && float64(ds) > hiVal {
			continue
		}
		// If this is a partial boundary day covered by hourly buckets, use hourly buckets instead.
		isPartialLo := lo != nil && ds == loDay && float64(ds) < loVal
		isPartialHi := hi != nil && float64(dayEnd) > hiVal
		if (isPartialLo || isPartialHi) && earliestHour != math.MaxInt64 && ds >= earliestHour {
			for h := ds; h < dayEnd; h += 3600 {
				if lo != nil && float64(h+3600) <= loVal {
					continue
				}
				if hi != nil && float64(h) > hiVal {
					continue
				}
				if hb := e.hourly[h]; hb != nil {
					for rName, rAgg := range hb.realms {
						if realmFilter != "" && rName != realmFilter {
							continue
						}
						mergeRealmAgg(e.realmAggLocked(out, rName), rAgg)
					}
				}
			}
			continue
		}
		for rName, rAgg := range db.realms {
			if realmFilter != "" && rName != realmFilter {
				continue
			}
			mergeRealmAgg(e.realmAggLocked(out, rName), rAgg)
		}
	}
	return out
}

func (e *Engine) filterRealmMap(src map[string]*realmAgg, realmFilter string) map[string]*realmAgg {
	out := make(map[string]*realmAgg, len(src))
	for r, agg := range src {
		if realmFilter != "" && r != realmFilter {
			continue
		}
		out[r] = agg
	}
	return out
}

func mergeRealmAgg(dst, src *realmAgg) {
	dst.summary.add(&src.summary)
	dst.snapRequests += src.snapRequests
	dst.snapErrors += src.snapErrors
	dst.snapPromptTokens += src.snapPromptTokens
	dst.snapCompletionTokens += src.snapCompletionTokens
	dst.snapReasoningTokens += src.snapReasoningTokens
	dst.snapCachedTokens += src.snapCachedTokens
	dst.snapTotalTokens += src.snapTotalTokens
	dst.snapCredit += src.snapCredit
	dst.snapCostCNY += src.snapCostCNY
	for mid, cnt := range src.costMissing {
		dst.costMissing[mid] += cnt
	}
	for mid, sb := range src.snapByModel {
		t := dst.snapByModel[mid]
		if t == nil {
			t = &snapModelBucket{accounts: make(map[string]int64)}
			dst.snapByModel[mid] = t
		}
		t.add(sb)
	}
	for mid, amap := range src.snapByModelAcct {
		dm := dst.snapByModelAcct[mid]
		if dm == nil {
			dm = make(map[string]*snapModelBucket)
			dst.snapByModelAcct[mid] = dm
		}
		for uid, sb := range amap {
			t := dm[uid]
			if t == nil {
				t = &snapModelBucket{accounts: make(map[string]int64)}
				dm[uid] = t
			}
			t.add(sb)
		}
	}
	for mid, ms := range src.models {
		t := dst.models[mid]
		if t == nil {
			t = &statAccum{}
			dst.models[mid] = t
		}
		t.add(ms)
	}
	for uid, aa := range src.accts {
		t := dst.accts[uid]
		if t == nil {
			t = &acctAgg{
				realm:   aa.realm,
				models:  make(map[string]*modelMiniStat),
				byAcctM: make(map[string]int64),
			}
			dst.accts[uid] = t
		}
		t.stat.add(&aa.stat)
		t.okStat.add(&aa.okStat)
		for mid, mm := range aa.models {
			dm := t.models[mid]
			if dm == nil {
				dm = &modelMiniStat{}
				t.models[mid] = dm
			}
			dm.add(mm)
		}
		for mid, cnt := range aa.byAcctM {
			t.byAcctM[mid] += cnt
		}
	}
	for kid, ka := range src.keys {
		t := dst.keys[kid]
		if t == nil {
			t = &keyAgg{
				models: make(map[string]*modelMiniStat),
				realms: make(map[string]int64),
			}
			dst.keys[kid] = t
		}
		t.stat.add(&ka.stat)
		for mid, mm := range ka.models {
			dm := t.models[mid]
			if dm == nil {
				dm = &modelMiniStat{}
				t.models[mid] = dm
			}
			dm.add(mm)
		}
		for r, cnt := range ka.realms {
			t.realms[r] += cnt
		}
		if ka.lastAt > t.lastAt {
			t.lastAt = ka.lastAt
		}
	}
	dst.series.add(&src.series)
}

// ---- Endpoint 1: GET /usage ------------------------------------------------

// Warm incrementally scans usage.jsonl and limit-events.jsonl so the first
// dashboard request after startup does not block on cold-start disk parsing.
func (e *Engine) Warm() {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.syncLocked()
	e.mu.Unlock()
}

// Snapshot returns the all-time usage snapshot for the given realm ("all",
// "cn", "intl", "codearts", or ""). Matches GET /usage.
func (e *Engine) Snapshot(realm string) map[string]any {
	return e.SnapshotRange(realm, "", "", "")
}

// SnapshotRange returns a windowed usage snapshot matching GET /usage with
// optional range/since/until parameters.
func (e *Engine) SnapshotRange(realm, rng, since, until string) map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.syncLocked()

	rf := normalizeRealmFilter(realm)
	lo, hi := e.resolveRange(rng, since, until)
	realmMaps := e.collectWindowAggLocked(rf, lo, hi)

	var (
		requests, errors, promptTok, compTok, reasonTok, cachedTok, totalTok int64
		credit, costCNY                                                      float64
		ttftSum, genSum, wallSum                                             float64
		ttftN, genN, wallN                                                   int64
	)
	costMissing := make(map[string]int64)
	byModelRaw := make(map[string]*snapModelBucket)
	byModelRealm := make(map[string]map[string]any)
	byModelAcct := make(map[string]map[string]map[string]any)

	for rName, agg := range realmMaps {
		requests += agg.snapRequests
		errors += agg.snapErrors
		promptTok += agg.snapPromptTokens
		compTok += agg.snapCompletionTokens
		reasonTok += agg.snapReasoningTokens
		cachedTok += agg.snapCachedTokens
		totalTok += agg.snapTotalTokens
		credit += agg.snapCredit
		costCNY += agg.snapCostCNY
		ttftSum += agg.summary.ttftSum
		ttftN += agg.summary.ttftN
		genSum += agg.summary.genSum
		genN += agg.summary.genN
		wallSum += agg.summary.elapsedSum
		wallN += agg.summary.elapsedN

		for mid, cnt := range agg.costMissing {
			costMissing[mid] += cnt
		}
		for mid, sb := range agg.snapByModel {
			tot := byModelRaw[mid]
			if tot == nil {
				tot = &snapModelBucket{accounts: make(map[string]int64)}
				byModelRaw[mid] = tot
			}
			tot.add(sb)

			if byModelRealm[mid] == nil {
				byModelRealm[mid] = make(map[string]any)
			}
			byModelRealm[mid][rName] = snapBucketToMap(sb)
		}
		for mid, amap := range agg.snapByModelAcct {
			if byModelAcct[mid] == nil {
				byModelAcct[mid] = make(map[string]map[string]any)
			}
			if byModelAcct[mid][rName] == nil {
				byModelAcct[mid][rName] = make(map[string]any)
			}
			for uid, sb := range amap {
				byModelAcct[mid][rName][uid] = snapBucketToMap(sb)
			}
		}
	}

	byModel := make(map[string]any, len(byModelRaw))
	for mid, sb := range byModelRaw {
		byModel[mid] = snapBucketToMap(sb)
	}

	accountsMap := make(map[string]any, len(e.observedAccts))
	for uid, lastRealm := range e.observedAccts {
		nick := ""
		r := lastRealm
		if e.accountLookup != nil {
			n, ar, _, _ := e.accountLookup(uid)
			if n != "" {
				nick = n
			}
			if ar != "" {
				r = ar
			}
		}
		accountsMap[uid] = map[string]any{
			"nickname": nick,
			"realm":    r,
		}
	}

	realmOut := rf
	if realmOut == "" {
		realmOut = "all"
	}

	return map[string]any{
		"requests":          requests,
		"errors":            errors,
		"prompt_tokens":     promptTok,
		"completion_tokens": compTok,
		"reasoning_tokens":  reasonTok,
		"cached_tokens":     cachedTok,
		"total_tokens":      totalTok,
		"credit":            credit,
		"cost_cny":          costCNY,
		"cost_missing":      costMissing,
		"started":           e.startedAt,
		"since":             time.Unix(int64(e.startedAt), 0).Local().Format("2006-01-02 15:04:05"),
		"log_file":          e.usagePath,
		"realm":             realmOut,
		"usd_cny":           e.usdCNY(),
		"accounts_map":      accountsMap,
		"account": map[string]any{
			"uid":             "",
			"domain":          "",
			"issuer":          "",
			"credential_file": "",
			"expires_at":      0,
			"accounts":        len(accountsMap),
			"accounts_ready":  len(accountsMap),
		},
		"by_model":       byModel,
		"by_model_realm": byModelRealm,
		"by_model_acct":  byModelAcct,
		"ttft_ms_sum":    ttftSum,
		"ttft_samples":   ttftN,
		"gen_ms_sum":     genSum,
		"gen_samples":    genN,
		"wall_ms_sum":    wallSum,
		"wall_samples":   wallN,
	}
}

func snapBucketToMap(b *snapModelBucket) map[string]any {
	accts := make(map[string]int64, len(b.accounts))
	for k, v := range b.accounts {
		accts[k] = v
	}
	return map[string]any{
		"requests":          b.requests,
		"prompt_tokens":     b.promptTokens,
		"completion_tokens": b.completionTokens,
		"reasoning_tokens":  b.reasoningTokens,
		"cached_tokens":     b.cachedTokens,
		"total_tokens":      b.totalTokens,
		"credit":            b.credit,
		"cost_cny":          b.costCNY,
		"accounts":          accts,
	}
}

// ---- Endpoint 2: GET /usage/recent -----------------------------------------

// Recent returns paginated newest-first usage rows enriched with key_name and
// per-row OpenRouter pricing hover breakdown. Matches GET /usage/recent.
func (e *Engine) Recent(realm string, page, limit int, query, outcome string) map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.syncLocked()

	if limit <= 0 {
		limit = 100
	} else if limit > 1000 {
		limit = 1000
	}
	if page < 1 {
		page = 1
	}
	rf := normalizeRealmFilter(realm)
	qLower := strings.ToLower(strings.TrimSpace(query))
	outFilter := strings.ToLower(strings.TrimSpace(outcome))

	// Collect matching rows from newest to oldest in the bounded ring.
	matched := make([]*recentRow, 0, minInt(e.ringCount, limit*2))
	for i := e.ringCount - 1; i >= 0; i-- {
		r := e.ringAtLocked(i)
		if rf != "" && r.realm != rf {
			continue
		}
		if outFilter != "" && strings.ToLower(r.outcome) != outFilter {
			continue
		}
		if qLower != "" && !e.rowMatchesQuery(r, qLower) {
			continue
		}
		matched = append(matched, r)
	}

	var total int
	if qLower == "" && outFilter == "" {
		if rf == "" {
			total = int(e.totalRows)
		} else {
			total = int(e.realmRows[rf])
		}
		if total < len(matched) {
			total = len(matched)
		}
	} else {
		total = len(matched)
	}

	totalPages := 1
	if total > 0 {
		totalPages = (total + limit - 1) / limit
	}
	if page > totalPages {
		page = totalPages
	}

	start := (page - 1) * limit
	end := start + limit
	var pageSlice []*recentRow
	if start < len(matched) {
		if end > len(matched) {
			end = len(matched)
		}
		pageSlice = matched[start:end]
	}

	rows := make([]map[string]any, 0, len(pageSlice))
	for _, r := range pageSlice {
		rows = append(rows, e.formatRecentRow(r))
	}

	return map[string]any{
		"total":       total,
		"page":        page,
		"limit":       limit,
		"total_pages": totalPages,
		"usd_cny":     e.usdCNY(),
		"rows":        rows,
	}
}

func (e *Engine) rowMatchesQuery(r *recentRow, qLower string) bool {
	if strings.Contains(strings.ToLower(r.model), qLower) ||
		strings.Contains(strings.ToLower(r.account), qLower) ||
		strings.Contains(strings.ToLower(r.proxySlot), qLower) ||
		strings.Contains(strings.ToLower(r.proxyExit), qLower) ||
		strings.Contains(strings.ToLower(r.rawKey), qLower) ||
		strings.Contains(strings.ToLower(r.message), qLower) ||
		strings.Contains(strings.ToLower(r.outcome), qLower) ||
		strings.Contains(strings.ToLower(r.reasoningEffort), qLower) {
		return true
	}
	if e.keyLookup != nil && r.rawKey != "" {
		if strings.Contains(strings.ToLower(e.keyLookup(r.rawKey)), qLower) {
			return true
		}
	}
	if e.accountLookup != nil && r.account != "" {
		nick, _, _, _ := e.accountLookup(r.account)
		if strings.Contains(strings.ToLower(nick), qLower) {
			return true
		}
	}
	return false
}

func (e *Engine) formatRecentRow(r *recentRow) map[string]any {
	keyName := r.rawKey
	if e.keyLookup != nil && r.rawKey != "" {
		if lbl := e.keyLookup(r.rawKey); lbl != "" {
			keyName = lbl
		}
	} else if !r.keyPresent {
		keyName = "(切换前)"
	} else if r.rawKey == "" {
		keyName = "(无 key)"
	} else if r.rawKey == "launcher" {
		keyName = "启动参数"
	}

	accountName := ""
	if e.accountLookup != nil && r.account != "" {
		nick, _, _, _ := e.accountLookup(r.account)
		accountName = strings.TrimSpace(nick)
	}

	m := map[string]any{
		"at":                r.at,
		"iso":               r.iso,
		"model":             r.model,
		"stream":            r.stream,
		"outcome":           r.outcome,
		"kind":              r.kind,
		"elapsed_ms":        r.elapsedMS,
		"ttft_ms":           r.ttftMS,
		"gen_ms":            r.genMS,
		"prompt_tokens":     r.promptTokens,
		"completion_tokens": r.completionTokens,
		"reasoning_tokens":  r.reasoningTokens,
		"cached_tokens":     r.cachedTokens,
		"total_tokens":      r.totalTokens,
		"credit":            r.credit,
		"account":           r.account,
		"realm":             r.realm,
		"key":               r.rawKey,
		"key_name":          keyName,
	}
	if accountName != "" {
		m["account_name"] = accountName
	}
	if r.proxySlot != "" {
		m["proxy_slot"] = r.proxySlot
	}
	if r.proxyExit != "" {
		m["proxy_exit"] = r.proxyExit
	}
	if r.requestedModel != "" {
		m["requested_model"] = r.requestedModel
	}
	if r.usageMissing {
		m["usage_missing"] = true
	}
	if r.reasoningEffort != "" {
		m["reasoning_effort"] = r.reasoningEffort
	}
	if r.tokensPerSec != nil {
		m["tokens_per_sec"] = *r.tokensPerSec
	}
	if r.cacheHitPct != nil {
		m["cache_hit_pct"] = *r.cacheHitPct
	}
	if r.status != 0 {
		m["status"] = r.status
	}
	if r.isError {
		m["error"] = true
	}
	if r.message != "" {
		m["message"] = r.message
	}
	if r.costPolicy != "" {
		m["cost_policy"] = r.costPolicy
	}

	// Detailed per-row OpenRouter pricing hover breakdown (matching wb_proxy.py:6666-6686).
	if e.pricer != nil {
		cost := e.pricer.CostForRow(r.model, r.costPolicy, r.at, r.promptTokens, r.completionTokens, r.cachedTokens, true)
		if cost.Known {
			m["cost_cny"] = roundTo(cost.CNY, 6)
			m["cost_band"] = cost.Band
			m["cost_source"] = cost.Source
			m["cost_source_at"] = cost.SourceAt
			m["cost_backfilled"] = cost.Backfilled
			m["cost_rates"] = cost.Rates
			m["cost_unit"] = cost.Unit
			m["cost_currency"] = cost.Currency
			m["cost_usd_cny"] = cost.USDCNY
			m["cost_or_id"] = cost.OpenRouterID
			m["cost_via"] = cost.Via
			m["cost_inherited_from"] = emptyToNil(cost.InheritedFrom)
			m["cost_override_from"] = emptyToNil(cost.OverrideFrom)
			m["cost_band_note"] = emptyToNil(cost.BandNote)
			m["cost_via_derived"] = cost.ViaDerived
		} else {
			setNilCostFields(m)
		}
	} else {
		setNilCostFields(m)
	}
	return m
}

func setNilCostFields(m map[string]any) {
	m["cost_cny"] = nil
	m["cost_band"] = nil
	m["cost_source"] = nil
	m["cost_source_at"] = nil
	m["cost_backfilled"] = false
	m["cost_rates"] = nil
	m["cost_unit"] = nil
	m["cost_currency"] = nil
	m["cost_usd_cny"] = nil
	m["cost_or_id"] = nil
	m["cost_via"] = nil
	m["cost_inherited_from"] = nil
	m["cost_override_from"] = nil
	m["cost_band_note"] = nil
	m["cost_via_derived"] = nil
}

// ---- Endpoint 3: GET /usage/analytics --------------------------------------

// Analytics returns the full analytics payload with summary (window + all_time),
// accounts, models, and keys breakdowns matching GET /usage/analytics.
func (e *Engine) Analytics(realm, rng, since, until string) map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.syncLocked()

	rf := normalizeRealmFilter(realm)
	lo, hi := e.resolveRange(rng, since, until)

	allMaps := e.filterRealmMap(e.allTime, rf)
	winMaps := e.collectWindowAggLocked(rf, lo, hi)

	allMerged := newRealmAgg()
	for _, agg := range allMaps {
		mergeRealmAgg(allMerged, agg)
	}
	winMerged := newRealmAgg()
	for _, agg := range winMaps {
		mergeRealmAgg(winMerged, agg)
	}

	// Accounts list (union of all-time and window accounts)
	acctUIDs := make(map[string]struct{}, len(allMerged.accts)+len(winMerged.accts))
	for uid := range allMerged.accts {
		acctUIDs[uid] = struct{}{}
	}
	for uid := range winMerged.accts {
		acctUIDs[uid] = struct{}{}
	}
	type acctEntry struct {
		winTok int64
		allTok int64
		uid    string
		data   map[string]any
	}
	acctEntries := make([]acctEntry, 0, len(acctUIDs))
	for uid := range acctUIDs {
		allA := allMerged.accts[uid]
		winA := winMerged.accts[uid]
		var allStat, winStat statAccum
		var allModels, winModels map[string]*modelMiniStat
		acctRealm := ""
		if allA != nil {
			allStat = allA.stat
			allModels = allA.models
			acctRealm = allA.realm
		}
		if winA != nil {
			winStat = winA.stat
			winModels = winA.models
			if acctRealm == "" {
				acctRealm = winA.realm
			}
		}
		nick := uid
		credits := map[string]any{}
		if e.accountLookup != nil && uid != unattributedAccount {
			n, ar, rem, sz := e.accountLookup(uid)
			if n != "" {
				nick = n
			}
			if ar != "" {
				acctRealm = ar
			}
			if rem != nil {
				credits["remain"] = *rem
			}
			if sz != nil {
				credits["size"] = *sz
			}
		}
		acctEntries = append(acctEntries, acctEntry{
			winTok: winStat.totalTokens,
			allTok: allStat.totalTokens,
			uid:    uid,
			data: map[string]any{
				"uid":           uid,
				"nickname":      nick,
				"realm":         acctRealm,
				"domain":        "",
				"credits":       credits,
				"window":        finalizeAnalyticsStat(&winStat),
				"all_time":      finalizeAnalyticsStat(&allStat),
				"window_models": formatMiniModelsMap(winModels),
				"all_models":    formatMiniModelsMap(allModels),
			},
		})
	}
	sort.Slice(acctEntries, func(i, j int) bool {
		if acctEntries[i].winTok != acctEntries[j].winTok {
			return acctEntries[i].winTok > acctEntries[j].winTok
		}
		if acctEntries[i].allTok != acctEntries[j].allTok {
			return acctEntries[i].allTok > acctEntries[j].allTok
		}
		return acctEntries[i].uid < acctEntries[j].uid
	})
	acctsList := make([]map[string]any, len(acctEntries))
	for i, a := range acctEntries {
		acctsList[i] = a.data
	}

	// Models list
	modelIDs := make(map[string]struct{}, len(allMerged.models)+len(winMerged.models))
	for mid := range allMerged.models {
		modelIDs[mid] = struct{}{}
	}
	for mid := range winMerged.models {
		modelIDs[mid] = struct{}{}
	}
	type modelEntry struct {
		winTok int64
		allTok int64
		model  string
		data   map[string]any
	}
	modelEntries := make([]modelEntry, 0, len(modelIDs))
	for mid := range modelIDs {
		var allStat, winStat statAccum
		if s := allMerged.models[mid]; s != nil {
			allStat = *s
		}
		if s := winMerged.models[mid]; s != nil {
			winStat = *s
		}
		modelEntries = append(modelEntries, modelEntry{
			winTok: winStat.totalTokens,
			allTok: allStat.totalTokens,
			model:  mid,
			data: map[string]any{
				"model":    mid,
				"window":   finalizeAnalyticsStat(&winStat),
				"all_time": finalizeAnalyticsStat(&allStat),
			},
		})
	}
	sort.Slice(modelEntries, func(i, j int) bool {
		if modelEntries[i].winTok != modelEntries[j].winTok {
			return modelEntries[i].winTok > modelEntries[j].winTok
		}
		if modelEntries[i].allTok != modelEntries[j].allTok {
			return modelEntries[i].allTok > modelEntries[j].allTok
		}
		return modelEntries[i].model < modelEntries[j].model
	})
	modelsList := make([]map[string]any, len(modelEntries))
	for i, m := range modelEntries {
		modelsList[i] = m.data
	}

	// Keys list
	keyIDs := make(map[string]struct{}, len(allMerged.keys)+len(winMerged.keys))
	for kid := range allMerged.keys {
		keyIDs[kid] = struct{}{}
	}
	for kid := range winMerged.keys {
		keyIDs[kid] = struct{}{}
	}
	type keyEntry struct {
		winTok int64
		allTok int64
		name   string
		data   map[string]any
	}
	keyEntries := make([]keyEntry, 0, len(keyIDs))
	for kid := range keyIDs {
		allK := allMerged.keys[kid]
		winK := winMerged.keys[kid]
		var allStat, winStat statAccum
		var allModels, winModels map[string]*modelMiniStat
		realmsMap := make(map[string]int64)
		var lastAt float64
		if allK != nil {
			allStat = allK.stat
			allModels = allK.models
			for r, c := range allK.realms {
				realmsMap[r] += c
			}
			lastAt = allK.lastAt
		}
		if winK != nil {
			winStat = winK.stat
			winModels = winK.models
			if winK.lastAt > lastAt {
				lastAt = winK.lastAt
			}
		}

		name, source, enabled := e.describeKey(kid)
		topModels, modelsOther := buildTopModels(winModels, keyModelTopN)
		nonEmptyRealms := 0
		for r := range realmsMap {
			if r != "" {
				nonEmptyRealms++
			}
		}

		keyEntries = append(keyEntries, keyEntry{
			winTok: winStat.totalTokens,
			allTok: allStat.totalTokens,
			name:   name,
			data: map[string]any{
				"key":           kid,
				"name":          name,
				"realm":         "",
				"enabled":       enabled,
				"source":        source,
				"window":        finalizeAnalyticsStat(&winStat),
				"all_time":      finalizeAnalyticsStat(&allStat),
				"window_models": formatMiniModelsMap(winModels),
				"all_models":    formatMiniModelsMap(allModels),
				"models":        topModels,
				"models_other":  modelsOther,
				"realms":        realmsMap,
				"cross_realm":   nonEmptyRealms > 1,
				"last_at":       lastAt,
			},
		})
	}
	sort.Slice(keyEntries, func(i, j int) bool {
		if keyEntries[i].winTok != keyEntries[j].winTok {
			return keyEntries[i].winTok > keyEntries[j].winTok
		}
		if keyEntries[i].allTok != keyEntries[j].allTok {
			return keyEntries[i].allTok > keyEntries[j].allTok
		}
		return keyEntries[i].name < keyEntries[j].name
	})
	keysList := make([]map[string]any, len(keyEntries))
	for i, k := range keyEntries {
		keysList[i] = k.data
	}

	realmOut := rf
	if realmOut == "" {
		realmOut = "all"
	}

	return map[string]any{
		"window": map[string]any{
			"since": lo,
			"until": hi,
		},
		"realm":   realmOut,
		"usd_cny": e.usdCNY(),
		"summary": map[string]any{
			"window":   finalizeAnalyticsStat(&winMerged.summary),
			"all_time": finalizeAnalyticsStat(&allMerged.summary),
		},
		"accounts": acctsList,
		"models":   modelsList,
		"keys":     keysList,
	}
}

func (e *Engine) describeKey(kid string) (name, source string, enabled bool) {
	switch kid {
	case KeyBucketBefore:
		return "(切换前)", "bucket", false
	case KeyBucketAnon:
		return "(无 key)", "bucket", false
	case KeyBucketUnknown:
		return "(未知 key)", "bucket", false
	case "launcher":
		return "启动参数", "launcher", true
	default:
		if e.keyLookup != nil {
			if n := strings.TrimSpace(e.keyLookup(kid)); n != "" {
				return n, "panel", true
			}
		}
		return kid, "panel", true
	}
}

func finalizeAnalyticsStat(s *statAccum) map[string]any {
	cacheHitPct := 0.0
	if s.promptTokens > 0 {
		cacheHitPct = roundTo(float64(s.cachedTokens)/float64(s.promptTokens)*100.0, 1)
	}
	reasoningRatio := 0.0
	if s.completionTokens > 0 {
		reasoningRatio = roundTo(float64(s.reasoningTokens)/float64(s.completionTokens)*100.0, 1)
	}
	var ttftAvg int64
	if s.ttftN > 0 {
		ttftAvg = int64(math.Round(s.ttftSum / float64(s.ttftN)))
	}
	speedAvg := 0.0
	if s.speedN > 0 {
		speedAvg = roundTo(s.speedSum/float64(s.speedN), 1)
	}
	var elapsedAvg int64
	if s.elapsedN > 0 {
		elapsedAvg = int64(math.Round(s.elapsedSum / float64(s.elapsedN)))
	}
	return map[string]any{
		"requests":          s.requests,
		"errors":            s.errors,
		"prompt_tokens":     s.promptTokens,
		"completion_tokens": s.completionTokens,
		"reasoning_tokens":  s.reasoningTokens,
		"cached_tokens":     s.cachedTokens,
		"total_tokens":      s.totalTokens,
		"credit":            s.credit,
		"cost_cny":          s.costCNY,
		"ttft_sum":          s.ttftSum,
		"ttft_n":            s.ttftN,
		"speed_sum":         s.speedSum,
		"speed_n":           s.speedN,
		"elapsed_sum":       s.elapsedSum,
		"elapsed_n":         s.elapsedN,
		"cache_hit_pct":     cacheHitPct,
		"reasoning_ratio":   reasoningRatio,
		"ttft_ms_avg":       ttftAvg,
		"speed_avg":         speedAvg,
		"elapsed_ms_avg":    elapsedAvg,
	}
}

func formatMiniModelsMap(m map[string]*modelMiniStat) map[string]any {
	out := make(map[string]any, len(m))
	for mid, st := range m {
		out[mid] = map[string]any{
			"requests":  st.requests,
			"tokens":    st.tokens,
			"reasoning": st.reasoning,
			"cost_cny":  st.costCNY,
		}
	}
	return out
}

func buildTopModels(m map[string]*modelMiniStat, topN int) ([]map[string]any, map[string]any) {
	if len(m) == 0 {
		return []map[string]any{}, nil
	}
	type item struct {
		model string
		st    *modelMiniStat
	}
	list := make([]item, 0, len(m))
	for mid, st := range m {
		list = append(list, item{model: mid, st: st})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].st.tokens != list[j].st.tokens {
			return list[i].st.tokens > list[j].st.tokens
		}
		if list[i].st.requests != list[j].st.requests {
			return list[i].st.requests > list[j].st.requests
		}
		return list[i].model < list[j].model
	})
	headLen := minInt(len(list), topN)
	head := make([]map[string]any, headLen)
	for i := 0; i < headLen; i++ {
		head[i] = map[string]any{
			"model":     list[i].model,
			"requests":  list[i].st.requests,
			"tokens":    list[i].st.tokens,
			"reasoning": list[i].st.reasoning,
		}
	}
	if len(list) <= topN {
		return head, nil
	}
	var reqs, toks, reas int64
	for _, it := range list[topN:] {
		reqs += it.st.requests
		toks += it.st.tokens
		reas += it.st.reasoning
	}
	other := map[string]any{
		"model":     "(其他)",
		"other":     true,
		"models":    len(list) - topN,
		"requests":  reqs,
		"tokens":    toks,
		"reasoning": reas,
	}
	return head, other
}

// ---- Endpoint 4: GET /usage/timeseries -------------------------------------

// Timeseries returns bucketed token/request/credit series matching
// GET /usage/timeseries (auto-selecting bucket width from span).
func (e *Engine) Timeseries(realm, rng, since, until string) map[string]any {
	return e.TimeseriesBucket(realm, rng, since, until, 0)
}

// TimeseriesBucket returns bucketed series with an optional explicit bucket
// size in seconds (e.g. 86400 for the 365-day heatmap).
func (e *Engine) TimeseriesBucket(realm, rng, since, until string, bucketSeconds int) map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.syncLocked()

	rf := normalizeRealmFilter(realm)
	loPtr, hiPtr := e.resolveRange(rng, since, until)

	nowSec := float64(e.nowFn().UnixNano()) / 1e9
	hi := nowSec
	if hiPtr != nil {
		hi = *hiPtr
	}
	lo := hi - 86400
	if loPtr != nil {
		lo = *loPtr
	}
	span := hi - lo
	if span < 1 {
		span = 1
	}

	step := 86400
	if bucketSeconds > 0 {
		step = bucketSeconds
		if step < 60 {
			step = 60
		}
	} else if span <= 6*3600 {
		step = 60
	} else if span <= 14*86400 {
		step = 3600
	}

	buckets := make(map[int64]*seriesCounters)
	switch step {
	case 86400:
		loDay := localDayStart(lo)
		for ds, db := range e.daily {
			if ds < loDay || float64(ds) > hi || (float64(ds) == hi && hi > lo) {
				continue
			}
			for rName, rAgg := range db.realms {
				if rf != "" && rName != rf {
					continue
				}
				sc := buckets[ds]
				if sc == nil {
					sc = &seriesCounters{}
					buckets[ds] = sc
				}
				sc.add(&rAgg.series)
			}
		}
	case 3600:
		loHour := localHourStart(lo)
		for hs, hm := range e.hourSeries {
			if hs < loHour || float64(hs) > hi {
				continue
			}
			for rName, cnt := range hm {
				if rf != "" && rName != rf {
					continue
				}
				sc := buckets[hs]
				if sc == nil {
					sc = &seriesCounters{}
					buckets[hs] = sc
				}
				sc.add(cnt)
			}
		}
	case 60:
		loMin := (int64(lo) / 60) * 60
		for ms, mm := range e.minuteSeries {
			if ms < loMin || float64(ms) > hi {
				continue
			}
			for rName, cnt := range mm {
				if rf != "" && rName != rf {
					continue
				}
				sc := buckets[ms]
				if sc == nil {
					sc = &seriesCounters{}
					buckets[ms] = sc
				}
				sc.add(cnt)
			}
		}
	default:
		// Custom step: aggregate from the recent ring or daily buckets.
		origin := int64(lo)
		for i := 0; i < e.ringCount; i++ {
			r := e.ringAtLocked(i)
			if rf != "" && r.realm != rf {
				continue
			}
			if r.at < lo || r.at > hi {
				continue
			}
			k := int64(math.Floor((r.at-float64(origin))/float64(step)))*int64(step) + origin
			sc := buckets[k]
			if sc == nil {
				sc = &seriesCounters{}
				buckets[k] = sc
			}
			feedSeriesCounters(sc, r)
		}
	}

	keys := make([]int64, 0, len(buckets))
	for k := range buckets {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })

	series := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		b := buckets[k]
		if b.requests == 0 && b.errors == 0 && b.totalTokens == 0 && b.credit == 0 {
			continue
		}
		series = append(series, map[string]any{
			"at":                float64(k),
			"requests":          b.requests,
			"errors":            b.errors,
			"prompt_tokens":     b.promptTokens,
			"completion_tokens": b.completionTokens,
			"reasoning_tokens":  b.reasoningTokens,
			"cached_tokens":     b.cachedTokens,
			"total_tokens":      b.totalTokens,
			"credit":            b.credit,
		})
	}

	// Build up to 50 newest credited rows within [lo, hi] for realm.
	filteredCredits := make([]creditEvent, 0, minInt(len(e.creditHistory), seriesCreditsOutCap))
	for _, ce := range e.creditHistory {
		if rf != "" && ce.realm != rf {
			continue
		}
		if ce.at < lo || ce.at > hi {
			continue
		}
		filteredCredits = append(filteredCredits, ce)
	}
	sort.SliceStable(filteredCredits, func(i, j int) bool {
		return filteredCredits[i].at > filteredCredits[j].at
	})
	if len(filteredCredits) > seriesCreditsOutCap {
		filteredCredits = filteredCredits[:seriesCreditsOutCap]
	}
	credits := make([]map[string]any, len(filteredCredits))
	for i, ce := range filteredCredits {
		credits[i] = map[string]any{
			"at":           ce.at,
			"iso":          ce.iso,
			"model":        ce.model,
			"account":      ce.account,
			"credit":       ce.credit,
			"total_tokens": ce.totalTokens,
		}
	}

	realmOut := rf
	if realmOut == "" {
		realmOut = "all"
	}

	return map[string]any{
		"ok":             true,
		"realm":          realmOut,
		"bucket_seconds": step,
		"since":          lo,
		"until":          hi,
		"series":         series,
		"credits":        credits,
	}
}

// ---- Endpoint 5: GET /usage/perf -------------------------------------------

type perfBucket struct {
	total    int
	ok       int
	err      int
	aborted  int
	ttfts    []float64
	gens     []float64
	walls    []float64
	tokRates []float64
	hits     []float64
}

func (pb *perfBucket) addRow(r *recentRow) {
	pb.total++
	switch r.outcome {
	case "client_aborted":
		pb.aborted++
		if r.elapsedMS != nil && *r.elapsedMS > 0 {
			pb.walls = append(pb.walls, float64(*r.elapsedMS))
		}
		return
	case "completed":
		pb.ok++
		if r.ttftMS != nil {
			pb.ttfts = append(pb.ttfts, float64(*r.ttftMS))
		}
		if r.genMS != nil {
			pb.gens = append(pb.gens, float64(*r.genMS))
		}
		if r.elapsedMS != nil {
			pb.walls = append(pb.walls, float64(*r.elapsedMS))
		}
		if r.tokensPerSec != nil && *r.tokensPerSec > 0 {
			pb.tokRates = append(pb.tokRates, *r.tokensPerSec)
		}
		if r.cacheHitPct != nil {
			pb.hits = append(pb.hits, *r.cacheHitPct)
		}
	default:
		pb.err++
		if r.elapsedMS != nil && *r.elapsedMS > 0 {
			pb.walls = append(pb.walls, float64(*r.elapsedMS))
		}
	}
}

func (pb *perfBucket) toMap() map[string]any {
	var succRate any
	if pb.ok+pb.err > 0 {
		succRate = roundTo(float64(pb.ok)*100.0/float64(pb.ok+pb.err), 1)
	}
	return map[string]any{
		"requests":         pb.total,
		"errors":           pb.err,
		"client_aborted":   pb.aborted,
		"success_rate_pct": succRate,
		"ttft_ms":          computePerfBlock(pb.ttfts),
		"generation_ms":    computePerfBlock(pb.gens),
		"wall_ms":          computePerfBlock(pb.walls),
		"tokens_per_sec":   computePerfBlock(pb.tokRates),
		"cache_hit_pct":    computePerfBlock(pb.hits),
	}
}

func computePerfBlock(vals []float64) any {
	n := len(vals)
	if n == 0 {
		return nil
	}
	ordered := make([]float64, n)
	copy(ordered, vals)
	sort.Float64s(ordered)

	var sum float64
	maxVal := vals[0]
	for _, v := range vals {
		sum += v
		if v > maxVal {
			maxVal = v
		}
	}
	rank := func(q float64) float64 {
		idx := int(math.Round((q / 100.0) * float64(n-1)))
		if idx < 0 {
			idx = 0
		}
		if idx >= n {
			idx = n - 1
		}
		return ordered[idx]
	}
	return map[string]any{
		"avg":     roundTo(sum/float64(n), 1),
		"p50":     rank(50),
		"p90":     rank(90),
		"p99":     rank(99),
		"max":     maxVal,
		"samples": n,
	}
}

// Perf computes exact latency/speed/cache percentiles from the last `sample`
// rows in the bounded ring, broken down globally and by model / (model, realm)
// / (model, realm, account). Matches GET /usage/perf.
func (e *Engine) Perf(realm, rng, since, until string, sample int) map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.syncLocked()

	if sample <= 0 {
		sample = 5000
	}
	if sample < 10 {
		sample = 10
	}
	if sample > recentRingCap {
		sample = recentRingCap
	}

	rf := normalizeRealmFilter(realm)
	lo, hi := e.resolveRange(rng, since, until)

	startIdx := 0
	if e.ringCount > sample {
		startIdx = e.ringCount - sample
	}
	sampleCapped := e.totalRows >= int64(sample)
	var sampleFrom any

	global := &perfBucket{}
	byModel := make(map[string]*perfBucket)
	byModelRealm := make(map[string]map[string]*perfBucket)
	byModelAcct := make(map[string]map[string]map[string]*perfBucket)

	for i := startIdx; i < e.ringCount; i++ {
		r := e.ringAtLocked(i)
		if sampleFrom == nil {
			sampleFrom = r.at
		}
		if rf != "" && r.realm != rf {
			continue
		}
		if lo != nil && r.at < *lo {
			continue
		}
		if hi != nil && r.at > *hi {
			continue
		}

		global.addRow(r)

		mid := r.model
		if mid == "" {
			mid = "unknown"
		}
		acct := r.account
		if acct == "" {
			acct = unattributedAccount
		}

		mb := byModel[mid]
		if mb == nil {
			mb = &perfBucket{}
			byModel[mid] = mb
		}
		mb.addRow(r)

		rmap := byModelRealm[mid]
		if rmap == nil {
			rmap = make(map[string]*perfBucket)
			byModelRealm[mid] = rmap
		}
		rb := rmap[r.realm]
		if rb == nil {
			rb = &perfBucket{}
			rmap[r.realm] = rb
		}
		rb.addRow(r)

		amap := byModelAcct[mid]
		if amap == nil {
			amap = make(map[string]map[string]*perfBucket)
			byModelAcct[mid] = amap
		}
		armap := amap[r.realm]
		if armap == nil {
			armap = make(map[string]*perfBucket)
			amap[r.realm] = armap
		}
		ab := armap[acct]
		if ab == nil {
			ab = &perfBucket{}
			armap[acct] = ab
		}
		ab.addRow(r)
	}

	var succRate any
	if global.ok+global.err > 0 {
		succRate = roundTo(float64(global.ok)*100.0/float64(global.ok+global.err), 1)
	}

	byModelOut := make(map[string]any, len(byModel))
	for mid, pb := range byModel {
		byModelOut[mid] = pb.toMap()
	}
	byModelRealmOut := make(map[string]any, len(byModelRealm))
	for mid, rmap := range byModelRealm {
		sub := make(map[string]any, len(rmap))
		for rName, pb := range rmap {
			sub[rName] = pb.toMap()
		}
		byModelRealmOut[mid] = sub
	}
	byModelAcctOut := make(map[string]any, len(byModelAcct))
	for mid, amap := range byModelAcct {
		subR := make(map[string]any, len(amap))
		for rName, armap := range amap {
			subA := make(map[string]any, len(armap))
			for uid, pb := range armap {
				subA[uid] = pb.toMap()
			}
			subR[rName] = subA
		}
		byModelAcctOut[mid] = subR
	}

	return map[string]any{
		"sampled":          global.total,
		"sample_from":      sampleFrom,
		"sample_capped":    sampleCapped,
		"success":          global.ok,
		"errors":           global.err,
		"client_aborted":   global.aborted,
		"success_rate_pct": succRate,
		"ttft_ms":          computePerfBlock(global.ttfts),
		"generation_ms":    computePerfBlock(global.gens),
		"wall_ms":          computePerfBlock(global.walls),
		"tokens_per_sec":   computePerfBlock(global.tokRates),
		"cache_hit_pct":    computePerfBlock(global.hits),
		"by_model":         byModelOut,
		"by_model_realm":   byModelRealmOut,
		"by_model_acct":    byModelAcctOut,
	}
}

// ---- Endpoint 6: GET /usage/by-account -------------------------------------

// ByAccount aggregates usage per account ID, sorted descending by total_tokens.
// Matches GET /usage/by-account (`{"accounts": [...]}`).
func (e *Engine) ByAccount(realm, rng, since, until string) map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.syncLocked()

	rf := normalizeRealmFilter(realm)
	lo, hi := e.resolveRange(rng, since, until)
	realmMaps := e.collectWindowAggLocked(rf, lo, hi)

	merged := newRealmAgg()
	for _, agg := range realmMaps {
		mergeRealmAgg(merged, agg)
	}

	type acctRow struct {
		totalTokens int64
		uid         string
		data        map[string]any
	}
	rows := make([]acctRow, 0, len(merged.accts))
	for uid, aa := range merged.accts {
		if aa.okStat.requests == 0 {
			continue
		}
		type mc struct {
			m string
			c int64
		}
		mList := make([]mc, 0, len(aa.byAcctM))
		for m, c := range aa.byAcctM {
			mList = append(mList, mc{m: m, c: c})
		}
		sort.Slice(mList, func(i, j int) bool {
			if mList[i].c != mList[j].c {
				return mList[i].c > mList[j].c
			}
			return mList[i].m < mList[j].m
		})
		if len(mList) > 5 {
			mList = mList[:5]
		}
		topModels := make([][]any, len(mList))
		for i, item := range mList {
			topModels[i] = []any{item.m, item.c}
		}

		nick := ""
		acctRealm := aa.realm
		if e.accountLookup != nil && uid != unattributedAccount {
			n, ar, _, _ := e.accountLookup(uid)
			if n != "" {
				nick = n
			}
			if ar != "" {
				acctRealm = ar
			}
		}

		rows = append(rows, acctRow{
			totalTokens: aa.okStat.totalTokens,
			uid:         uid,
			data: map[string]any{
				"account":           uid,
				"nickname":          nick,
				"realm":             acctRealm,
				"requests":          aa.okStat.requests,
				"prompt_tokens":     aa.okStat.promptTokens,
				"completion_tokens": aa.okStat.completionTokens,
				"reasoning_tokens":  aa.okStat.reasoningTokens,
				"cached_tokens":     aa.okStat.cachedTokens,
				"total_tokens":      aa.okStat.totalTokens,
				"models":            topModels,
			},
		})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].totalTokens != rows[j].totalTokens {
			return rows[i].totalTokens > rows[j].totalTokens
		}
		return rows[i].uid < rows[j].uid
	})

	out := make([]map[string]any, len(rows))
	for i, r := range rows {
		out[i] = r.data
	}
	return map[string]any{
		"accounts": out,
	}
}

// ---- Endpoint 7: GET /usage/remaining --------------------------------------

type realmModelKey struct {
	realm string
	model string
}

type budgetStats struct {
	avg float64
	min float64
	max float64
	n   int
}

// Remaining computes the 24-hour sliding window quota estimate per (account,
// model), learned budgets from 429 limit events, and per-model remaining
// totals. Matches GET /usage/remaining.
func (e *Engine) Remaining(realm string) map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.syncLocked()

	rf := normalizeRealmFilter(realm)
	nowTime := e.nowFn()
	now := float64(nowTime.UnixNano()) / 1e9
	floor := float64(localMidnight(nowTime, 0)) - limitWindowSeconds

	// Compute per-(realm, model) budgets from limit events with sample > 0
	// (per-account mean, then cross-account mean, matching wb_proxy.py).
	samplesByRM := make(map[realmModelKey]map[string][]float64)
	samplesListByRM := make(map[realmModelKey][]map[string]any)
	anchors := make(map[acctModelKey][]limitEvent)
	active := make(map[realmModelKey]bool)

	for _, ev := range e.limitEvents {
		evRealm := ev.Realm
		if evRealm == "" {
			evRealm = e.accountRealmLocked(ev.Account)
		}
		if rf != "" && evRealm != rf {
			continue
		}
		amk := acctModelKey{uid: ev.Account, model: ev.Model}
		anchors[amk] = append(anchors[amk], ev)

		rmk := realmModelKey{realm: evRealm, model: ev.Model}
		if math.Max(ev.At, ev.Reset) >= floor {
			active[rmk] = true
		}
		if ev.Sample > 0 {
			if samplesByRM[rmk] == nil {
				samplesByRM[rmk] = make(map[string][]float64)
			}
			samplesByRM[rmk][ev.Account] = append(samplesByRM[rmk][ev.Account], float64(ev.Sample))
			samplesListByRM[rmk] = append(samplesListByRM[rmk], map[string]any{
				"at":      ev.At,
				"at_iso":  formatLocalTime(ev.At),
				"account": ev.Account,
				"sample":  ev.Sample,
			})
		}
	}

	budgets := make(map[realmModelKey]budgetStats, len(samplesByRM))
	for rmk, perAcct := range samplesByRM {
		var means []float64
		totalN := 0
		for _, vals := range perAcct {
			var sum float64
			for _, v := range vals {
				sum += v
			}
			means = append(means, sum/float64(len(vals)))
			totalN += len(vals)
		}
		if len(means) == 0 {
			continue
		}
		var sum float64
		minV, maxV := means[0], means[0]
		for _, v := range means {
			sum += v
			if v < minV {
				minV = v
			}
			if v > maxV {
				maxV = v
			}
		}
		budgets[rmk] = budgetStats{
			avg: math.Round(sum / float64(len(means))),
			min: math.Round(minV),
			max: math.Round(maxV),
			n:   totalN,
		}
	}

	// Mark active (realm, model) pairs from recent 48h usage points.
	acctsByRealm := make(map[string]map[string]bool)
	for amk, ring := range e.remPoints {
		if len(ring.pts) == 0 {
			continue
		}
		r := e.accountRealmLocked(amk.uid)
		if rf != "" && r != rf {
			continue
		}
		if acctsByRealm[r] == nil {
			acctsByRealm[r] = make(map[string]bool)
		}
		acctsByRealm[r][amk.uid] = true
		if ring.pts[len(ring.pts)-1].at >= floor {
			active[realmModelKey{realm: r, model: amk.model}] = true
		}
	}
	for uid, lastR := range e.observedAccts {
		r := e.accountRealmLocked(uid)
		if r == "" {
			r = lastR
		}
		if rf != "" && r != rf {
			continue
		}
		if acctsByRealm[r] == nil {
			acctsByRealm[r] = make(map[string]bool)
		}
		acctsByRealm[r][uid] = true
	}

	type modelTotal struct {
		realm          string
		model          string
		totalRemaining *int64
		budget         *float64
		pairs          int
		available      int
		cooling        int
		unknown        int
		estimated      int
	}
	totals := make(map[realmModelKey]*modelTotal)
	type remRow struct {
		remNil   bool
		remVal   int64
		realm    string
		nickname string
		model    string
		data     map[string]any
	}
	var rows []remRow

	for r, uidSet := range acctsByRealm {
		for uid := range uidSet {
			modelsSet := make(map[string]bool)
			for rmk := range budgets {
				if rmk.realm == r && active[rmk] {
					modelsSet[rmk.model] = true
				}
			}
			for amk := range e.remPoints {
				if amk.uid == uid && active[realmModelKey{realm: r, model: amk.model}] {
					modelsSet[amk.model] = true
				}
			}
			for amk := range anchors {
				if amk.uid == uid && active[realmModelKey{realm: r, model: amk.model}] {
					modelsSet[amk.model] = true
				}
			}

			nick := ""
			if e.accountLookup != nil {
				n, _, _, _ := e.accountLookup(uid)
				nick = n
			}

			for model := range modelsSet {
				amk := acctModelKey{uid: uid, model: model}
				rmk := realmModelKey{realm: r, model: model}
				evs := anchors[amk]

				var lastPast, upcoming *limitEvent
				for i := range evs {
					ev := &evs[i]
					if ev.Reset <= now {
						if lastPast == nil || ev.Reset > lastPast.Reset {
							lastPast = ev
						}
					} else {
						if upcoming == nil || ev.Reset < upcoming.Reset {
							upcoming = ev
						}
					}
				}

				var (
					windowStart float64
					used        int64
					resetAt     *float64
					cooling     bool
					estimated   bool
					segments    = make([]map[string]any, 0, 2)
				)
				if upcoming != nil {
					ra := upcoming.Reset
					resetAt = &ra
					windowStart = ra - limitWindowSeconds
					end := now
					if upcoming.At > 0 && upcoming.At < end {
						end = upcoming.At
					}
					used = e.sumRemainingRangeLocked(amk, windowStart, end)
					segments = append(segments, map[string]any{
						"start":     windowStart,
						"end":       end,
						"used":      used,
						"capped":    true,
						"current":   true,
						"start_iso": formatLocalTime(windowStart),
						"end_iso":   formatLocalTime(end),
					})
					cooling = true
					estimated = false
				} else if lastPast != nil {
					ra := lastPast.Reset
					resetAt = &ra
					windowStart = math.Max(ra, now-limitWindowSeconds)
					used = e.sumRemainingRangeLocked(amk, windowStart, now)
					cooling = false
					estimated = ra < now-limitWindowSeconds
					if !estimated {
						segments = append(segments, map[string]any{
							"start":     ra,
							"end":       now,
							"used":      used,
							"capped":    false,
							"current":   true,
							"start_iso": formatLocalTime(ra),
							"end_iso":   formatLocalTime(now),
						})
					}
				} else {
					windowStart = now - limitWindowSeconds
					used = e.sumRemainingRangeLocked(amk, windowStart, now)
					cooling = false
					estimated = true
				}

				b, hasBudget := budgets[rmk]
				var (
					budgetPtr, bMinPtr, bMaxPtr, pctPtr *float64
					remPtr                              *int64
					samplesN                            int
				)
				if hasBudget {
					avg, minV, maxV := b.avg, b.min, b.max
					budgetPtr = &avg
					bMinPtr = &minV
					bMaxPtr = &maxV
					samplesN = b.n
				}
				if cooling {
					z := int64(0)
					remPtr = &z
					if hasBudget && b.avg > 0 {
						p := roundTo(float64(used)*100.0/b.avg, 1)
						pctPtr = &p
					}
				} else if hasBudget {
					rem := int64(b.avg) - used
					if rem < 0 {
						rem = 0
					}
					remPtr = &rem
					if b.avg > 0 {
						p := roundTo(float64(used)*100.0/b.avg, 1)
						pctPtr = &p
					}
				}

				var resetISO any
				if resetAt != nil {
					resetISO = formatLocalTime(*resetAt)
				}

				rowMap := map[string]any{
					"uid":          uid,
					"nickname":     nick,
					"realm":        r,
					"model":        model,
					"used":         used,
					"budget":       budgetPtr,
					"budget_min":   bMinPtr,
					"budget_max":   bMaxPtr,
					"samples":      samplesN,
					"remaining":    remPtr,
					"used_pct":     pctPtr,
					"window_start": windowStart,
					"window_iso":   formatLocalTime(windowStart),
					"reset_at":     resetAt,
					"reset_iso":    resetISO,
					"cooling":      cooling,
					"estimated":    estimated,
					"segments":     segments,
				}
				var rv int64
				if remPtr != nil {
					rv = *remPtr
				}
				rows = append(rows, remRow{
					remNil:   remPtr == nil,
					remVal:   rv,
					realm:    r,
					nickname: nick,
					model:    model,
					data:     rowMap,
				})

				mt := totals[rmk]
				if mt == nil {
					mt = &modelTotal{realm: r, model: model, budget: budgetPtr}
					totals[rmk] = mt
				}
				mt.pairs++
				if cooling {
					mt.cooling++
				}
				if estimated {
					mt.estimated++
				}
				if remPtr == nil {
					mt.unknown++
				} else {
					if mt.totalRemaining == nil {
						v := *remPtr
						mt.totalRemaining = &v
					} else {
						*mt.totalRemaining += *remPtr
					}
					if !cooling {
						mt.available++
					}
				}
			}
		}
	}

	sort.Slice(rows, func(i, j int) bool {
		if rows[i].remNil != rows[j].remNil {
			return !rows[i].remNil
		}
		if rows[i].remVal != rows[j].remVal {
			return rows[i].remVal < rows[j].remVal
		}
		if rows[i].realm != rows[j].realm {
			return rows[i].realm < rows[j].realm
		}
		if rows[i].nickname != rows[j].nickname {
			return rows[i].nickname < rows[j].nickname
		}
		return rows[i].model < rows[j].model
	})
	rowsOut := make([]map[string]any, len(rows))
	for i, r := range rows {
		rowsOut[i] = r.data
	}

	budgetKeys := make([]realmModelKey, 0, len(budgets))
	for k := range budgets {
		budgetKeys = append(budgetKeys, k)
	}
	sort.Slice(budgetKeys, func(i, j int) bool {
		if budgetKeys[i].realm != budgetKeys[j].realm {
			return budgetKeys[i].realm < budgetKeys[j].realm
		}
		return budgetKeys[i].model < budgetKeys[j].model
	})
	budgetsOut := make([]map[string]any, len(budgetKeys))
	for i, k := range budgetKeys {
		b := budgets[k]
		sl := samplesListByRM[k]
		if sl == nil {
			sl = []map[string]any{}
		}
		budgetsOut[i] = map[string]any{
			"realm":        k.realm,
			"model":        k.model,
			"avg":          b.avg,
			"min":          b.min,
			"max":          b.max,
			"n":            b.n,
			"active":       active[k],
			"samples_list": sl,
		}
	}

	modelTotalsList := make([]*modelTotal, 0, len(totals))
	for _, mt := range totals {
		modelTotalsList = append(modelTotalsList, mt)
	}
	sort.Slice(modelTotalsList, func(i, j int) bool {
		aNil, bNil := modelTotalsList[i].totalRemaining == nil, modelTotalsList[j].totalRemaining == nil
		if aNil != bNil {
			return !aNil
		}
		if !aNil && *modelTotalsList[i].totalRemaining != *modelTotalsList[j].totalRemaining {
			return *modelTotalsList[i].totalRemaining > *modelTotalsList[j].totalRemaining
		}
		if modelTotalsList[i].realm != modelTotalsList[j].realm {
			return modelTotalsList[i].realm < modelTotalsList[j].realm
		}
		return modelTotalsList[i].model < modelTotalsList[j].model
	})
	modelsOut := make([]map[string]any, len(modelTotalsList))
	for i, mt := range modelTotalsList {
		modelsOut[i] = map[string]any{
			"realm":           mt.realm,
			"model":           mt.model,
			"total_remaining": mt.totalRemaining,
			"budget":          mt.budget,
			"pairs":           mt.pairs,
			"available":       mt.available,
			"cooling":         mt.cooling,
			"unknown":         mt.unknown,
			"estimated":       mt.estimated,
		}
	}

	return map[string]any{
		"window_seconds":     int(limitWindowSeconds),
		"generated_at":       now,
		"generated_iso":      formatLocalTime(now),
		"activity_floor":     floor,
		"activity_floor_iso": formatLocalTime(floor),
		"budgets":            budgetsOut,
		"models":             modelsOut,
		"rows":               rowsOut,
	}
}

// AccountLiveStats returns lightweight per-account performance metrics over the
// trailing 60m plus 5h / 24h usage windows directly from the in-memory ring
// buffer (no disk re-scan on already-synced state) so the Sub2API-style
// Accounts table renders live TPS, TTFT avg, cache hit %, error rate, and
// usage windows with sub-millisecond latency.
func (e *Engine) AccountLiveStats(realm string) map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	// Avoid blocking Accounts page if usage.jsonl is mid-cold-scan; use in-memory ring snapshot.
	now := float64(e.nowFn().Unix())
	cut60m := now - 3600
	cut5h := now - 5*3600
	cut24h := now - 24*3600

	type accLive struct {
		// 60m performance
		ok60        int64
		err60       int64
		speedSum    float64
		speedN      int64
		ttftSum     float64
		ttftN       int64
		prompt60    int64
		cached60    int64
		// 5h window
		req5h       int64
		tok5h       int64
		credit5h    float64
		// 24h window
		req24h      int64
		tok24h      int64
		credit24h   float64
		// last used
		lastAt      float64
		lastISO     string
	}
	byAcct := make(map[string]*accLive)
	n := e.ringCount
	for i := 0; i < n; i++ {
		idx := (e.ringHead + i) % len(e.ring)
		row := e.ring[idx]
		if row.account == "" {
			continue
		}
		if realm != "" && realm != "all" && row.realm != realm {
			continue
		}
		a := byAcct[row.account]
		if a == nil {
			a = &accLive{}
			byAcct[row.account] = a
		}
		if row.at > a.lastAt {
			a.lastAt = row.at
			a.lastISO = row.iso
		}
		if row.at >= cut24h {
			if row.outcome == "completed" {
				a.req24h++
				a.tok24h += row.totalTokens
				a.credit24h += row.credit
			}
		}
		if row.at >= cut5h {
			if row.outcome == "completed" {
				a.req5h++
				a.tok5h += row.totalTokens
				a.credit5h += row.credit
			}
		}
		if row.at >= cut60m {
			if row.outcome == "completed" {
				a.ok60++
				a.prompt60 += row.promptTokens
				a.cached60 += row.cachedTokens
				if row.tokensPerSec != nil && *row.tokensPerSec > 0 {
					a.speedSum += *row.tokensPerSec
					a.speedN++
				}
				if row.ttftMS != nil && *row.ttftMS >= 0 {
					a.ttftSum += float64(*row.ttftMS)
					a.ttftN++
				}
			} else if row.outcome != "client_aborted" {
				a.err60++
			}
		}
	}

	out := make(map[string]map[string]any, len(byAcct))
	for uid, a := range byAcct {
		var tpsAvg *float64
		if a.speedN > 0 {
			v := math.Round((a.speedSum/float64(a.speedN))*10) / 10
			tpsAvg = &v
		}
		var ttftAvg *int64
		if a.ttftN > 0 {
			v := int64(math.Round(a.ttftSum / float64(a.ttftN)))
			ttftAvg = &v
		}
		var cachePct *float64
		if a.prompt60 > 0 {
			v := math.Round((float64(a.cached60)*1000.0/float64(a.prompt60))) / 10.0
			cachePct = &v
		}
		tot60 := a.ok60 + a.err60
		var errRate *float64
		if tot60 > 0 {
			v := math.Round((float64(a.err60)*1000.0/float64(tot60))) / 10.0
			errRate = &v
		}
		out[uid] = map[string]any{
			"tps_avg":       tpsAvg,
			"ttft_avg_ms":   ttftAvg,
			"cache_hit_pct": cachePct,
			"error_rate":    errRate,
			"req_60m":       tot60,
			"err_60m":       a.err60,
			"req_5h":        a.req5h,
			"tok_5h":        a.tok5h,
			"credit_5h":     math.Round(a.credit5h*100) / 100,
			"req_24h":       a.req24h,
			"tok_24h":       a.tok24h,
			"credit_24h":    math.Round(a.credit24h*100) / 100,
			"last_at":       a.lastAt,
			"last_iso":      a.lastISO,
		}
	}
	return map[string]any{
		"ok":           true,
		"sampled_at":   e.nowFn().Format("2006/01/02 15:04:05"),
		"sampled_time": e.nowFn().Format("15:04:05"),
		"accounts":     out,
	}
}

// ModelLiveStats returns per-model live latency (p50 TTFT) and success rate over
// the trailing windowSec seconds (default 3600s = 1h) from the in-memory ring.
func (e *Engine) ModelLiveStats(realm string, windowSec int64) map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.syncLocked()

	if windowSec <= 0 {
		windowSec = 3600
	}
	now := float64(e.nowFn().Unix())
	cutoff := now - float64(windowSec)

	type mLive struct {
		ok       int64
		fail     int64
		ttfts    []int64
		speedSum float64
		speedN   int64
	}
	byModel := make(map[string]*mLive)
	n := e.ringCount
	for i := 0; i < n; i++ {
		idx := (e.ringHead + i) % len(e.ring)
		row := e.ring[idx]
		if row.at < cutoff {
			continue
		}
		if realm != "" && realm != "all" && row.realm != realm {
			continue
		}
		if row.model == "" {
			continue
		}
		m := byModel[row.model]
		if m == nil {
			m = &mLive{}
			byModel[row.model] = m
		}
		if row.outcome == "completed" {
			m.ok++
			if row.ttftMS != nil && *row.ttftMS >= 0 {
				m.ttfts = append(m.ttfts, *row.ttftMS)
			}
			if row.tokensPerSec != nil && *row.tokensPerSec > 0 {
				m.speedSum += *row.tokensPerSec
				m.speedN++
			}
		} else if row.outcome != "client_aborted" {
			m.fail++
		}
	}

	modelsOut := make(map[string]map[string]any, len(byModel))
	for mid, m := range byModel {
		tot := m.ok + m.fail
		rate := 100.0
		if tot > 0 {
			rate = math.Round(float64(m.ok)*1000.0/float64(tot)) / 10.0
		}
		var ttftP50 *int64
		if len(m.ttfts) > 0 {
			sort.Slice(m.ttfts, func(i, j int) bool { return m.ttfts[i] < m.ttfts[j] })
			v := m.ttfts[len(m.ttfts)/2]
			ttftP50 = &v
		}
		var speedAvg *float64
		if m.speedN > 0 {
			v := math.Round(m.speedSum/float64(m.speedN)*10) / 10
			speedAvg = &v
		}
		modelsOut[mid] = map[string]any{
			"requests":     tot,
			"ok":           m.ok,
			"errors":       m.fail,
			"success_rate": rate,
			"ttft_p50_ms":  ttftP50,
			"speed_avg":    speedAvg,
		}
	}
	return map[string]any{
		"ok":             true,
		"realm":          realm,
		"window_seconds": windowSec,
		"models":         modelsOut,
	}
}

func (e *Engine) accountRealmLocked(uid string) string {
	if e.accountLookup != nil && uid != "" {
		_, r, _, _ := e.accountLookup(uid)
		if r != "" {
			return r
		}
	}
	if r := e.observedAccts[uid]; r != "" {
		return r
	}
	return "intl"
}

// ---- utilities -------------------------------------------------------------

func roundTo(val float64, decimals int) float64 {
	pow := math.Pow(10, float64(decimals))
	return math.Round(val*pow) / pow
}

func emptyToNil(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func formatLocalTime(epoch float64) string {
	return time.Unix(int64(epoch), 0).Local().Format("2006-01-02 15:04:05")
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
