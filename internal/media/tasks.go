package media

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DefaultVideoConcurrency = 3
	DefaultMaxPendingTasks  = 20
	DefaultMaxTasks         = 200
	DefaultMaxDiskMB        = 2048
	DefaultTTLDays          = 7
	DefaultSignTTLSeconds   = 3600

	DefaultVideoPollInterval = 5 * time.Second
	DefaultVideoPollTimeout  = 600 * time.Second
)

// Internal task lifecycle states matching wb_media_tasks.py.
const (
	StatusWaiting    = "waiting"
	StatusSubmitting = "submitting"
	StatusQueued     = "queued"
	StatusRunning    = "running"
	StatusCompleted  = "completed"
	StatusFailed     = "failed"
	StatusRejected   = "rejected"
	StatusLost       = "lost"
	StatusCancelled  = "cancelled"
)

var safeTokenRe = regexp.MustCompile(`[^0-9A-Za-z_-]+`)

// Task represents one tracked asynchronous video generation task.
type Task struct {
	ID                    string   `json:"id"`
	Status                string   `json:"status"`
	Model                 string   `json:"model"`
	Realm                 string   `json:"realm"`
	Account               string   `json:"account,omitempty"`
	Key                   string   `json:"key"`
	UpstreamID            string   `json:"upstream_id,omitempty"`
	Seconds               int      `json:"seconds,omitempty"`
	Resolution            string   `json:"resolution,omitempty"`
	AspectRatio           string   `json:"aspect_ratio,omitempty"`
	EnableAudio           *bool    `json:"enable_audio,omitempty"`
	ImageToVideo          bool     `json:"image_to_video,omitempty"`
	HasReferenceMaterials bool     `json:"has_reference_materials,omitempty"`
	PromptHead            string   `json:"prompt_head,omitempty"`
	PromptLen             int      `json:"prompt_len,omitempty"`
	CreatedAt             int64    `json:"created_at"`
	StartedAt             *int64   `json:"started_at,omitempty"`
	CompletedAt           *int64   `json:"completed_at,omitempty"`
	Credit                *float64 `json:"credit,omitempty"`
	Error                 string   `json:"error,omitempty"`
	Videos                []string `json:"videos"`
	Warnings              []string `json:"warnings,omitempty"`
}

func cloneTask(t *Task) *Task {
	if t == nil {
		return nil
	}
	cp := *t
	if t.EnableAudio != nil {
		v := *t.EnableAudio
		cp.EnableAudio = &v
	}
	if t.StartedAt != nil {
		v := *t.StartedAt
		cp.StartedAt = &v
	}
	if t.CompletedAt != nil {
		v := *t.CompletedAt
		cp.CompletedAt = &v
	}
	if t.Credit != nil {
		v := *t.Credit
		cp.Credit = &v
	}
	if t.Videos != nil {
		cp.Videos = append([]string(nil), t.Videos...)
	} else {
		cp.Videos = []string{}
	}
	if t.Warnings != nil {
		cp.Warnings = append([]string(nil), t.Warnings...)
	}
	return &cp
}

// PublicTaskError is the OpenAI Video API error shape on a task.
type PublicTaskError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// PublicTask is the OpenAI Video API representation returned to clients.
type PublicTask struct {
	ID            string           `json:"id"`
	Object        string           `json:"object"`
	Status        string           `json:"status"`
	Model         string           `json:"model"`
	CreatedAt     int64            `json:"created_at"`
	CompletedAt   *int64           `json:"completed_at,omitempty"`
	Seconds       string           `json:"seconds,omitempty"`
	Resolution    string           `json:"resolution,omitempty"`
	Credit        *float64         `json:"credit,omitempty"`
	Error         *PublicTaskError `json:"error,omitempty"`
	URL           string           `json:"url,omitempty"`
	Videos        []string         `json:"videos,omitempty"`
	QueuePosition int              `json:"queue_position,omitempty"`
	Hint          string           `json:"hint,omitempty"`
}

// StatusOut maps internal task states to OpenAI Video API statuses.
func StatusOut(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case StatusQueued, StatusWaiting, StatusSubmitting:
		return "queued"
	case StatusRunning:
		return "in_progress"
	case StatusCompleted:
		return "completed"
	case StatusRejected, StatusFailed, StatusLost, StatusCancelled:
		return "failed"
	default:
		return "in_progress"
	}
}

// ErrorCodeFor maps failed internal states to a stable public error.code.
func ErrorCodeFor(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case StatusRejected:
		return "invalid_request"
	case StatusLost:
		return "task_lost"
	case StatusCancelled:
		return "cancelled"
	case StatusFailed:
		return "upstream_error"
	default:
		return ""
	}
}

// ToPublicTask converts an internal Task to its OpenAI Video API representation.
func ToPublicTask(t *Task, contentURL string) PublicTask {
	if t == nil {
		return PublicTask{Object: "video"}
	}
	out := PublicTask{
		ID:          t.ID,
		Object:      "video",
		Status:      StatusOut(t.Status),
		Model:       t.Model,
		CreatedAt:   t.CreatedAt,
		CompletedAt: t.CompletedAt,
		Resolution:  t.Resolution,
		Credit:      t.Credit,
	}
	if t.Seconds > 0 {
		out.Seconds = strconv.Itoa(t.Seconds)
	}
	if code := ErrorCodeFor(t.Status); code != "" {
		out.Error = &PublicTaskError{
			Code:    code,
			Message: t.Error,
		}
	}
	if contentURL != "" {
		out.URL = contentURL
	} else if len(t.Videos) > 0 {
		out.Videos = append([]string(nil), t.Videos...)
	}
	return out
}

// WaitingSubmission holds in-memory request data for a queued (unsubmitted) video task.
type WaitingSubmission struct {
	Body  map[string]any
	Model string
	Realm string
	Key   string
}

// SubmitOutcome is returned by the deferred task submitter callback.
type SubmitOutcome struct {
	UpstreamID string
	AccountUID string
	Warning    string
}

// VideoPollResult is the parsed outcome of polling upstream /v2/videos/tasks.
type VideoPollResult struct {
	Status    string
	Videos    []string
	Credit    *float64
	Error     string
	ErrorCode string
}

// TaskStoreStats summarizes the current state of the video task store.
type TaskStoreStats struct {
	Total        int            `json:"total"`
	Pending      int            `json:"pending"`
	ByStatus     map[string]int `json:"by_status"`
	QueueDepth   int            `json:"queue_depth"`
	Workers      int            `json:"workers"`
	Concurrency  int            `json:"concurrency"`
	Active       int            `json:"active"`
	Waiting      int            `json:"waiting"`
	BusyAccounts int            `json:"busy_accounts"`
}

// TaskStoreOptions configures a TaskStore.
type TaskStoreOptions struct {
	OutDir       string
	Concurrency  int
	MaxPending   int
	MaxTasks     int
	MaxDiskMB    int
	TTLDays      int
	PollInterval time.Duration
	PollTimeout  time.Duration
	NowFunc      func() time.Time
	PollFunc     func(ctx context.Context, accountUID, upstreamID string) (*VideoPollResult, error)
	DownloadFunc func(ctx context.Context, accountUID, videoURL, outDir string, index int) (string, error)
	SubmitFunc   func(ctx context.Context, task *Task, sub WaitingSubmission) (*SubmitOutcome, error)
	OnFinish     func(task *Task)
}

// TaskStore manages asynchronous video generation tasks in memory with JSONL
// persistence, bounded concurrency, HMAC-signed download tokens, and background polling.
type TaskStore struct {
	outDir       string
	jsonlPath    string
	concurrency  int
	maxPending   int
	maxTasks     int
	maxDiskBytes int64
	ttlSeconds   int64
	pollInterval time.Duration
	pollTimeout  time.Duration
	nowFunc      func() time.Time
	secret       []byte

	pollFunc     func(ctx context.Context, accountUID, upstreamID string) (*VideoPollResult, error)
	downloadFunc func(ctx context.Context, accountUID, videoURL, outDir string, index int) (string, error)
	submitFunc   func(ctx context.Context, task *Task, sub WaitingSubmission) (*SubmitOutcome, error)
	onFinish     func(task *Task)

	mu            sync.RWMutex
	tasks         map[string]*Task
	order         []string
	waitingBodies map[string]WaitingSubmission
	cancelFuncs   map[string]context.CancelFunc
	closed        bool

	queueCh   chan string
	pumpCh    chan struct{}
	stopCtx   context.Context
	stopFunc  context.CancelFunc
	startOnce sync.Once
	stopOnce  sync.Once
	wg        sync.WaitGroup
}

// NewTaskStore creates a TaskStore, reloads prior tasks from JSONL (marking
// previously in-flight tasks as lost/failed), and starts background workers.
func NewTaskStore(opts TaskStoreOptions) *TaskStore {
	if opts.OutDir == "" {
		opts.OutDir = filepath.Join(".", "media")
	}
	if opts.Concurrency <= 0 {
		opts.Concurrency = DefaultVideoConcurrency
	}
	if opts.MaxPending <= 0 {
		opts.MaxPending = DefaultMaxPendingTasks
	}
	if opts.MaxTasks <= 0 {
		opts.MaxTasks = DefaultMaxTasks
	}
	if opts.MaxDiskMB <= 0 {
		opts.MaxDiskMB = DefaultMaxDiskMB
	}
	if opts.TTLDays <= 0 {
		opts.TTLDays = DefaultTTLDays
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = DefaultVideoPollInterval
	}
	if opts.PollTimeout <= 0 {
		opts.PollTimeout = DefaultVideoPollTimeout
	}
	if opts.NowFunc == nil {
		opts.NowFunc = time.Now
	}

	secret := make([]byte, 32)
	_, _ = rand.Read(secret)

	ctx, cancel := context.WithCancel(context.Background())
	ts := &TaskStore{
		outDir:        opts.OutDir,
		jsonlPath:     filepath.Join(opts.OutDir, "tasks.jsonl"),
		concurrency:   opts.Concurrency,
		maxPending:    opts.MaxPending,
		maxTasks:      opts.MaxTasks,
		maxDiskBytes:  int64(opts.MaxDiskMB) * 1024 * 1024,
		ttlSeconds:    int64(opts.TTLDays) * 86400,
		pollInterval:  opts.PollInterval,
		pollTimeout:   opts.PollTimeout,
		nowFunc:       opts.NowFunc,
		secret:        secret,
		pollFunc:      opts.PollFunc,
		downloadFunc:  opts.DownloadFunc,
		submitFunc:    opts.SubmitFunc,
		onFinish:      opts.OnFinish,
		tasks:         make(map[string]*Task),
		waitingBodies: make(map[string]WaitingSubmission),
		cancelFuncs:   make(map[string]context.CancelFunc),
		queueCh:       make(chan string, opts.MaxPending*4+16),
		pumpCh:        make(chan struct{}, 1),
		stopCtx:       ctx,
		stopFunc:      cancel,
	}
	ts.loadJSONL()
	return ts
}

// Start launches the background polling worker goroutines and waiting-queue pumper.
// Safe to call multiple times.
func (s *TaskStore) Start() {
	s.startOnce.Do(func() {
		for i := 0; i < s.concurrency; i++ {
			s.wg.Add(1)
			go s.workerLoop()
		}
		s.wg.Add(1)
		go s.pumpLoop()
	})
}

// Close cancels all background polling goroutines and waits for them to exit.
func (s *TaskStore) Close() {
	s.stopOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		for _, fn := range s.cancelFuncs {
			fn()
		}
		s.mu.Unlock()
		s.stopFunc()
		s.wg.Wait()
	})
}

// SetConcurrency updates the video concurrency limit dynamically.
func (s *TaskStore) SetConcurrency(n int) {
	if n < 1 {
		n = 1
	}
	s.mu.Lock()
	s.concurrency = n
	s.mu.Unlock()
	s.triggerPump()
}

// Concurrency returns the configured maximum simultaneous active video tasks.
func (s *TaskStore) Concurrency() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.concurrency
}

// MaxPending returns the queue cap for pending tasks.
func (s *TaskStore) MaxPending() int {
	return s.maxPending
}

// OutDir returns the directory used for task persistence and downloaded videos.
func (s *TaskStore) OutDir() string {
	return s.outDir
}

// Create registers an already-submitted upstream video task and schedules polling.
func (s *TaskStore) Create(model string, params VideoParams, accountUID string, body map[string]any, upstreamID, realm, keyID, warning string) *Task {
	s.Start()
	now := s.nowFunc().Unix()
	prompt, _ := body["prompt"].(string)
	hasRef := hasReferenceMaterials(body)
	enableAudio := params.EnableAudio
	warnings := append([]string(nil), params.Warnings...)
	if warning != "" {
		warnings = append(warnings, warning)
	}

	task := &Task{
		ID:                    newTaskID(),
		Status:                StatusQueued,
		Model:                 model,
		Realm:                 realm,
		Account:               accountUID,
		Key:                   keyID,
		UpstreamID:            upstreamID,
		Seconds:               params.Seconds,
		Resolution:            params.Resolution,
		AspectRatio:           params.AspectRatio,
		EnableAudio:           &enableAudio,
		ImageToVideo:          params.ImageToVideo,
		HasReferenceMaterials: hasRef,
		PromptHead:            truncateRunes(prompt, 80),
		PromptLen:             len([]rune(prompt)),
		CreatedAt:             now,
		Videos:                []string{},
		Warnings:              warnings,
	}

	s.mu.Lock()
	s.tasks[task.ID] = task
	s.order = append(s.order, task.ID)
	s.evictLocked()
	s.appendJSONLLocked(task)
	cp := cloneTask(task)
	s.mu.Unlock()

	s.enqueue(task.ID)
	return cp
}

// CreatePending registers a task waiting locally for a video concurrency slot
// (not yet submitted to upstream, zero credits spent).
func (s *TaskStore) CreatePending(model string, params VideoParams, body map[string]any, realm, keyID string) *Task {
	s.Start()
	now := s.nowFunc().Unix()
	prompt, _ := body["prompt"].(string)
	hasRef := hasReferenceMaterials(body)
	enableAudio := params.EnableAudio
	warnings := append([]string(nil), params.Warnings...)

	task := &Task{
		ID:                    newTaskID(),
		Status:                StatusWaiting,
		Model:                 model,
		Realm:                 realm,
		Key:                   keyID,
		Seconds:               params.Seconds,
		Resolution:            params.Resolution,
		AspectRatio:           params.AspectRatio,
		EnableAudio:           &enableAudio,
		ImageToVideo:          params.ImageToVideo,
		HasReferenceMaterials: hasRef,
		PromptHead:            truncateRunes(prompt, 80),
		PromptLen:             len([]rune(prompt)),
		CreatedAt:             now,
		Videos:                []string{},
		Warnings:              warnings,
	}

	s.mu.Lock()
	s.tasks[task.ID] = task
	s.order = append(s.order, task.ID)
	s.waitingBodies[task.ID] = WaitingSubmission{
		Body:  body,
		Model: model,
		Realm: realm,
		Key:   keyID,
	}
	s.evictLocked()
	s.appendJSONLLocked(task)
	cp := cloneTask(task)
	s.mu.Unlock()

	s.triggerPump()
	return cp
}

// Get returns a defensive copy of the task with taskID, or nil if not found.
func (s *TaskStore) Get(taskID string) *Task {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneTask(s.tasks[taskID])
}

// List returns up to limit most recently created tasks (newest first).
func (s *TaskStore) List(limit int) []*Task {
	if limit <= 0 {
		limit = 50
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]*Task, 0, min(limit, len(s.order)))
	for i := len(s.order) - 1; i >= 0 && len(out) < limit; i-- {
		if t := s.tasks[s.order[i]]; t != nil {
			out = append(out, cloneTask(t))
		}
	}
	return out
}

// ActiveCount returns the number of tasks currently occupying upstream video slots.
func (s *TaskStore) ActiveCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.activeCountLocked()
}

func (s *TaskStore) activeCountLocked() int {
	n := 0
	for _, t := range s.tasks {
		if t.Status == StatusQueued || t.Status == StatusRunning || t.Status == StatusSubmitting {
			n++
		}
	}
	return n
}

// PendingCount returns the number of unfinished tasks (waiting + submitting + queued + running).
func (s *TaskStore) PendingCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	for _, t := range s.tasks {
		switch t.Status {
		case StatusWaiting, StatusSubmitting, StatusQueued, StatusRunning:
			n++
		}
	}
	return n
}

// BusyAccounts returns the set of account UIDs currently running/queued on video tasks.
func (s *TaskStore) BusyAccounts() map[string]bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	busy := make(map[string]bool)
	for _, t := range s.tasks {
		if (t.Status == StatusQueued || t.Status == StatusRunning) && t.Account != "" {
			busy[t.Account] = true
		}
	}
	return busy
}

// QueuePosition returns the 1-based position of a waiting task, or 0 if not waiting.
func (s *TaskStore) QueuePosition(taskID string) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	t := s.tasks[taskID]
	if t == nil || t.Status != StatusWaiting {
		return 0
	}
	pos := 0
	for _, id := range s.order {
		if cur := s.tasks[id]; cur != nil && cur.Status == StatusWaiting {
			pos++
			if id == taskID {
				return pos
			}
		}
	}
	return 0
}

// Stats returns aggregate store counters matching wb_media_tasks.py.
func (s *TaskStore) Stats() TaskStoreStats {
	s.mu.RLock()
	defer s.mu.RUnlock()
	counts := make(map[string]int)
	pending := 0
	active := 0
	waiting := 0
	busy := make(map[string]bool)
	for _, t := range s.tasks {
		counts[t.Status]++
		switch t.Status {
		case StatusWaiting:
			waiting++
			pending++
		case StatusSubmitting:
			active++
			pending++
		case StatusQueued, StatusRunning:
			active++
			pending++
			if t.Account != "" {
				busy[t.Account] = true
			}
		}
	}
	return TaskStoreStats{
		Total:        len(s.tasks),
		Pending:      pending,
		ByStatus:     counts,
		QueueDepth:   len(s.queueCh),
		Workers:      s.concurrency,
		Concurrency:  s.concurrency,
		Active:       active,
		Waiting:      waiting,
		BusyAccounts: len(busy),
	}
}

// Cancel cancels a waiting, queued, or running task and stops its background polling.
// Returns true if the task transitioned to cancelled, false if not found or already terminal.
func (s *TaskStore) Cancel(taskID string) bool {
	s.mu.Lock()
	t := s.tasks[taskID]
	if t == nil {
		s.mu.Unlock()
		return false
	}
	now := s.nowFunc().Unix()
	var cancelFn context.CancelFunc
	switch t.Status {
	case StatusWaiting:
		t.Status = StatusCancelled
		t.Error = "cancelled while queued (未提交到上游，未扣费)"
		t.CompletedAt = &now
		delete(s.waitingBodies, taskID)
		s.appendJSONLLocked(t)
	case StatusQueued:
		t.Status = StatusCancelled
		t.Error = "cancelled before polling（上游已受理，仍会跑完并计费）"
		t.CompletedAt = &now
		s.appendJSONLLocked(t)
	case StatusRunning:
		t.Status = StatusCancelled
		t.Error = "cancelled during polling（上游已受理，仍会跑完并计费）"
		t.CompletedAt = &now
		cancelFn = s.cancelFuncs[taskID]
		delete(s.cancelFuncs, taskID)
		s.appendJSONLLocked(t)
	default:
		s.mu.Unlock()
		return false
	}
	s.mu.Unlock()

	if cancelFn != nil {
		cancelFn()
	}
	s.triggerPump()
	return true
}

// Wait blocks until taskID reaches a terminal state or timeout/ctx expires.
func (s *TaskStore) Wait(ctx context.Context, taskID string, timeout time.Duration) *Task {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		t := s.Get(taskID)
		if t == nil || isTerminalStatus(t.Status) {
			return t
		}
		select {
		case <-ctx.Done():
			return s.Get(taskID)
		case <-deadline.C:
			return s.Get(taskID)
		case <-ticker.C:
		}
	}
}

// ContentPath returns the local file path of the index-th downloaded video for taskID.
func (s *TaskStore) ContentPath(taskID string, index int) string {
	t := s.Get(taskID)
	if t == nil || index < 0 || index >= len(t.Videos) {
		return ""
	}
	p := t.Videos[index]
	if info, err := os.Stat(p); err == nil && !info.IsDir() {
		return p
	}
	return ""
}

// Sign issues a short-lived HMAC-SHA256 download token for (taskID, index).
func (s *TaskStore) Sign(taskID string, index int, ttlSeconds int64) string {
	if ttlSeconds < 0 {
		ttlSeconds = DefaultSignTTLSeconds
	}
	exp := s.nowFunc().Unix() + ttlSeconds
	return s.signAt(taskID, index, exp)
}

func (s *TaskStore) signAt(taskID string, index int, exp int64) string {
	msg := fmt.Sprintf("%s|%d|%d", safeToken(taskID), index, exp)
	mac := hmac.New(sha256.New, s.secret)
	_, _ = mac.Write([]byte(msg))
	sum := hex.EncodeToString(mac.Sum(nil))[:32]
	return fmt.Sprintf("%d.%s", exp, sum)
}

// Verify checks a download token's signature and expiration.
func (s *TaskStore) Verify(taskID string, index int, token string) bool {
	expText, macHex, ok := strings.Cut(strings.TrimSpace(token), ".")
	if !ok || expText == "" || macHex == "" {
		return false
	}
	exp, err := strconv.ParseInt(expText, 10, 64)
	if err != nil || exp < s.nowFunc().Unix() {
		return false
	}
	expected := s.signAt(taskID, index, exp)
	return hmac.Equal([]byte(expected), []byte(token))
}

func (s *TaskStore) enqueue(taskID string) {
	select {
	case s.queueCh <- taskID:
	case <-s.stopCtx.Done():
	}
}

func (s *TaskStore) triggerPump() {
	select {
	case s.pumpCh <- struct{}{}:
	default:
	}
}

func (s *TaskStore) pumpLoop() {
	defer s.wg.Done()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-s.stopCtx.Done():
			return
		case <-s.pumpCh:
			s.pumpWaiting()
		case <-ticker.C:
			s.pumpWaiting()
		}
	}
}

func (s *TaskStore) pumpWaiting() {
	if s.submitFunc == nil {
		return
	}
	for {
		if s.stopCtx.Err() != nil {
			return
		}
		var candidate *Task
		var sub WaitingSubmission
		var hasSub bool

		s.mu.Lock()
		if s.closed || s.activeCountLocked() >= s.concurrency {
			s.mu.Unlock()
			return
		}
		for _, id := range s.order {
			t := s.tasks[id]
			if t != nil && t.Status == StatusWaiting {
				t.Status = StatusSubmitting
				s.appendJSONLLocked(t)
				candidate = cloneTask(t)
				sub, hasSub = s.waitingBodies[id]
				delete(s.waitingBodies, id)
				break
			}
		}
		s.mu.Unlock()

		if candidate == nil {
			return
		}
		if !hasSub {
			s.finishTask(candidate.ID, StatusFailed, "排队中的任务体丢失（进程重启过），请重新提交", nil, nil)
			continue
		}

		outcome, err := s.submitFunc(s.stopCtx, candidate, sub)
		if err != nil {
			var me *MediaError
			msg := fmt.Sprintf("提交失败：%v", err)
			if errors.As(err, &me) {
				msg = me.Message
			}
			s.finishTask(candidate.ID, StatusRejected, msg, nil, nil)
			continue
		}
		if outcome == nil || outcome.UpstreamID == "" {
			s.finishTask(candidate.ID, StatusRejected, "上游没有返回任务 id", nil, nil)
			continue
		}

		s.mu.Lock()
		t := s.tasks[candidate.ID]
		if t != nil && t.Status == StatusSubmitting {
			t.Status = StatusQueued
			t.UpstreamID = outcome.UpstreamID
			if outcome.AccountUID != "" {
				t.Account = outcome.AccountUID
			}
			if outcome.Warning != "" {
				t.Warnings = append(t.Warnings, outcome.Warning)
			}
			s.appendJSONLLocked(t)
		}
		s.mu.Unlock()

		s.enqueue(candidate.ID)
	}
}

func (s *TaskStore) workerLoop() {
	defer s.wg.Done()
	for {
		select {
		case <-s.stopCtx.Done():
			return
		case taskID := <-s.queueCh:
			s.runTask(taskID)
			s.triggerPump()
		}
	}
}

func (s *TaskStore) runTask(taskID string) {
	taskCtx, cancel := context.WithCancel(s.stopCtx)
	defer cancel()

	s.mu.Lock()
	t := s.tasks[taskID]
	if t == nil || t.Status != StatusQueued {
		s.mu.Unlock()
		return
	}
	now := s.nowFunc().Unix()
	t.Status = StatusRunning
	t.StartedAt = &now
	s.cancelFuncs[taskID] = cancel
	s.appendJSONLLocked(t)
	accountUID := t.Account
	upstreamID := t.UpstreamID
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		delete(s.cancelFuncs, taskID)
		s.mu.Unlock()
	}()

	if s.pollFunc == nil {
		s.finishTask(taskID, StatusLost, "没有配置轮询器，上游任务可能仍在进行且已扣费", nil, nil)
		return
	}

	outcome, err := s.pollUntilDone(taskCtx, taskID, accountUID, upstreamID)
	if err != nil {
		// If the task was explicitly cancelled, preserve cancelled state.
		if cur := s.Get(taskID); cur != nil && cur.Status == StatusCancelled {
			return
		}
		if s.stopCtx.Err() != nil {
			// Process shutting down; leave running so next startup marks lost.
			return
		}
		var me *MediaError
		if errors.As(err, &me) {
			if me.Code == CodeAccountLost {
				s.finishTask(taskID, StatusLost, me.Message, nil, nil)
				return
			}
			s.finishTask(taskID, StatusFailed, me.Message, nil, nil)
			return
		}
		s.finishTask(taskID, StatusFailed, err.Error(), nil, nil)
		return
	}

	if cur := s.Get(taskID); cur != nil && cur.Status == StatusCancelled {
		return
	}

	paths := make([]string, 0, len(outcome.Videos))
	if s.downloadFunc != nil {
		for idx, videoURL := range outcome.Videos {
			p, dlErr := s.downloadFunc(taskCtx, accountUID, videoURL, s.outDir, idx)
			if dlErr != nil {
				if cur := s.Get(taskID); cur != nil && cur.Status == StatusCancelled {
					return
				}
				msg := fmt.Sprintf("下载产物失败：%v", dlErr)
				var me *MediaError
				if errors.As(dlErr, &me) {
					msg = fmt.Sprintf("下载产物失败：%s", me.Message)
				}
				s.finishTask(taskID, StatusFailed, msg, nil, outcome.Videos)
				return
			}
			paths = append(paths, p)
		}
	} else {
		paths = append(paths, outcome.Videos...)
	}

	s.finishTask(taskID, StatusCompleted, "", outcome.Credit, paths)
}

func (s *TaskStore) pollUntilDone(ctx context.Context, taskID, accountUID, upstreamID string) (*VideoPollResult, error) {
	deadline := s.nowFunc().Add(s.pollTimeout)
	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if cur := s.Get(taskID); cur != nil && cur.Status == StatusCancelled {
			return nil, context.Canceled
		}
		if s.nowFunc().After(deadline) {
			return nil, &MediaError{
				Code:    CodeUpstream,
				Message: fmt.Sprintf("轮询超过 %d 秒仍未完成（task %s）", int(s.pollTimeout.Seconds()), upstreamID),
			}
		}

		res, err := s.pollFunc(ctx, accountUID, upstreamID)
		if err != nil {
			return nil, err
		}
		status := strings.ToLower(strings.TrimSpace(res.Status))
		if status == "completed" && len(res.Videos) > 0 {
			return res, nil
		}
		if status == "failed" {
			reason := res.Error
			if reason == "" {
				reason = "上游没有给出原因"
			}
			return nil, &MediaError{
				Code:    CodeUpstream,
				Message: "生视频任务失败：" + reason,
			}
		}
		if status == "cancelled" || status == "canceled" {
			return nil, &MediaError{
				Code:    CodeUpstream,
				Message: "生视频任务已被上游取消",
			}
		}

		timer := time.NewTimer(s.pollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func (s *TaskStore) finishTask(taskID, status, errMsg string, credit *float64, videos []string) {
	now := s.nowFunc().Unix()
	var finishedCopy *Task

	s.mu.Lock()
	t := s.tasks[taskID]
	if t != nil {
		// Never overwrite an explicit cancellation with a late failure/completion.
		if t.Status != StatusCancelled {
			t.Status = status
			t.CompletedAt = &now
			t.Error = errMsg
			if credit != nil {
				c := *credit
				t.Credit = &c
			}
			if videos != nil {
				t.Videos = append([]string(nil), videos...)
			}
			s.appendJSONLLocked(t)
			finishedCopy = cloneTask(t)
		}
	}
	s.mu.Unlock()

	if finishedCopy != nil && s.onFinish != nil {
		s.onFinish(finishedCopy)
	}
	s.pruneOutputs()
}

func (s *TaskStore) evictLocked() {
	if len(s.order) <= s.maxTasks {
		return
	}
	kept := make([]string, 0, len(s.order))
	removed := 0
	needRemove := len(s.order) - s.maxTasks
	for _, id := range s.order {
		t := s.tasks[id]
		if t == nil {
			continue
		}
		if removed < needRemove && isTerminalStatus(t.Status) {
			delete(s.tasks, id)
			removed++
			continue
		}
		kept = append(kept, id)
	}
	s.order = kept
}

func (s *TaskStore) pruneOutputs() {
	now := s.nowFunc().Unix()

	type outputEntry struct {
		id          string
		completedAt int64
		size        int64
		videos      []string
	}

	s.mu.RLock()
	var entries []outputEntry
	var total int64
	for _, id := range s.order {
		t := s.tasks[id]
		if t == nil || len(t.Videos) == 0 || !isTerminalStatus(t.Status) {
			continue
		}
		var sz int64
		for _, p := range t.Videos {
			if info, err := os.Stat(p); err == nil {
				sz += info.Size()
			}
		}
		var comp int64
		if t.CompletedAt != nil {
			comp = *t.CompletedAt
		}
		entries = append(entries, outputEntry{
			id:          id,
			completedAt: comp,
			size:        sz,
			videos:      append([]string(nil), t.Videos...),
		})
		total += sz
	}
	s.mu.RUnlock()

	var victims []outputEntry
	for _, e := range entries {
		expired := e.completedAt > 0 && (now-e.completedAt) > s.ttlSeconds
		oversized := total > s.maxDiskBytes
		if !expired && !oversized {
			continue
		}
		victims = append(victims, e)
		total -= e.size
	}
	if len(victims) == 0 {
		return
	}

	for _, v := range victims {
		for _, p := range v.videos {
			_ = os.Remove(p)
		}
		s.mu.Lock()
		if t := s.tasks[v.id]; t != nil {
			t.Videos = []string{}
			s.appendJSONLLocked(t)
		}
		s.mu.Unlock()
	}
}

func (s *TaskStore) appendJSONLLocked(t *Task) {
	if s.jsonlPath == "" || t == nil {
		return
	}
	if err := os.MkdirAll(s.outDir, 0o755); err != nil {
		return
	}
	line, err := json.Marshal(t)
	if err != nil {
		return
	}
	line = append(line, '\n')
	f, err := os.OpenFile(s.jsonlPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	_, _ = f.Write(line)
	_ = f.Close()
}

func (s *TaskStore) loadJSONL() {
	if s.jsonlPath == "" {
		return
	}
	f, err := os.Open(s.jsonlPath)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	seenOrder := make(map[string]bool)
	for scanner.Scan() {
		raw := strings.TrimSpace(scanner.Text())
		if raw == "" {
			continue
		}
		var t Task
		if err := json.Unmarshal([]byte(raw), &t); err != nil || t.ID == "" {
			continue
		}
		if t.Videos == nil {
			t.Videos = []string{}
		}
		if !seenOrder[t.ID] {
			seenOrder[t.ID] = true
			s.order = append(s.order, t.ID)
		}
		cp := t
		s.tasks[t.ID] = &cp
	}

	// Mark tasks that were in-flight before process restart.
	for _, id := range s.order {
		t := s.tasks[id]
		if t == nil {
			continue
		}
		switch t.Status {
		case StatusQueued, StatusRunning:
			t.Status = StatusLost
			t.Error = "网关重启时任务仍在进行，上游可能已扣费"
			s.appendJSONLLocked(t)
		case StatusWaiting, StatusSubmitting:
			t.Status = StatusFailed
			t.Error = "排队期间网关重启（未提交到上游，未扣费），请重新提交"
			s.appendJSONLLocked(t)
		}
	}
}

func isTerminalStatus(status string) bool {
	switch status {
	case StatusCompleted, StatusFailed, StatusRejected, StatusLost, StatusCancelled:
		return true
	default:
		return false
	}
}

func hasReferenceMaterials(body map[string]any) bool {
	if body == nil {
		return false
	}
	for _, key := range []string{"reference_images", "reference_videos", "reference_audios"} {
		if v, ok := body[key]; ok && v != nil {
			switch slice := v.(type) {
			case []any:
				if len(slice) > 0 {
					return true
				}
			case []map[string]string:
				if len(slice) > 0 {
					return true
				}
			case []string:
				if len(slice) > 0 {
					return true
				}
			}
		}
	}
	return false
}

func newTaskID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "vid_" + hex.EncodeToString(b[:])
}

func safeToken(v string) string {
	cleaned := safeTokenRe.ReplaceAllString(v, "-")
	if len(cleaned) > 48 {
		cleaned = cleaned[:48]
	}
	if cleaned == "" {
		return "task"
	}
	return cleaned
}

func truncateRunes(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}
