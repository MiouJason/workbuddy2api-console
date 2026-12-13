package scheduler

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"workbuddy2api-go/internal/account"
	"workbuddy2api-go/internal/billing"
	"workbuddy2api-go/internal/tasks"
)

const (
	DefaultTickInterval          = 30 * time.Second
	DefaultCreditsTickInterval   = 30 * time.Second
	DefaultCreditsRefreshMinutes = 5.0
	MaxCreditsRefreshMinutes     = 24.0 * 30 * 60
	DefaultCreditsRefreshHours   = 12.0
	MaxCreditsRefreshHours       = 24.0 * 30
	DefaultCreditsBatchCap       = 10
	TransientCreditsParkDuration = 3 * time.Minute
	DefaultKeepaliveLeadHours    = 24.0
	KeepaliveLeadMinHours        = 1.0
	KeepaliveLeadMaxHours        = 24.0 * 30
	DailyChatSlotGraceMinutes    = 720
	DefaultDailyChatBudgetSec    = 240
	FailedAccountParkDuration    = 6 * time.Hour
	MaxLogEntries                = 60
)

type dailyChatLive struct {
	UID     string
	Started time.Time
	Budget  int
}

// Scheduler coordinates periodic background token keepalive, CN check-in /
// growth tasks / cat travel / streak bonus, intl daily chat in configurable or
// daily random windows, and slow off-path background credits refreshing.
type Scheduler struct {
	pool        *account.Pool
	billing     *billing.Client
	runner      *tasks.Runner
	accountsDir string

	mu sync.Mutex

	enabled bool
	running bool

	checkinHours        []int
	travelHours         []int
	keepaliveHours      []int
	catHours            []int
	allHours            []int
	dailyChatTimes      []string
	dailyChatRandom     bool
	dailyActivityOn     bool
	dailyChatBudgetSec  int
	creditsRefreshMinutes   float64
	creditsRefreshHours     float64
	creditsRefreshAfterChat bool
	checkinJitterMinutes    int
	checkinJitterCache      map[string]int

	dailyChatDone map[string]map[string]bool
	hourlyDone    map[string]map[int]bool
	dailyChatLive map[string]dailyChatLive
	abandoned     int

	// Keepalive & credits refresher state
	keepaliveFailedUntil map[string]time.Time
	creditsParkedUntil   map[string]time.Time
	lastCreditsTick      time.Time
	creditsLastRun       string
	creditsLastUID       string
	creditsLastCount     int
	creditsLastError     string
	creditsSweepBusy     atomic.Bool
	creditsBatchCap      int
	creditsStaggerMin    time.Duration
	creditsStaggerMax    time.Duration

	lastRunTime string
	nextRunTime string
	logs        []string

	// Tunables (overridable for deterministic tests)
	tickInterval        time.Duration
	creditsTickInterval time.Duration
	startupDelay        time.Duration
	interAccountMin     time.Duration
	interAccountMax     time.Duration
	nowFunc             func() time.Time
	logSink             func(string)

	runLock sync.Mutex
	isRun   atomic.Bool

	lifecycleMu sync.Mutex
	cancel      context.CancelFunc
	doneCh      chan struct{}
	started     bool
	wg          sync.WaitGroup
}

// New constructs a Scheduler with defaults matching wb_scheduler.py.
func New(pool *account.Pool, bc *billing.Client, runner *tasks.Runner, accountsDir string) *Scheduler {
	s := &Scheduler{
		pool:                 pool,
		billing:              bc,
		runner:               runner,
		accountsDir:          accountsDir,
		enabled:              true,
		checkinHours:         []int{9, 21},
		travelHours:          []int{9, 21},
		keepaliveHours:       []int{22},
		catHours:             []int{1},
		dailyActivityOn:      true,
		dailyChatBudgetSec:      DefaultDailyChatBudgetSec,
		creditsRefreshMinutes:   DefaultCreditsRefreshMinutes,
		creditsRefreshHours:     math.Round((DefaultCreditsRefreshMinutes/60.0)*10000) / 10000,
		creditsRefreshAfterChat: true,
		creditsBatchCap:         DefaultCreditsBatchCap,
		creditsStaggerMin:       300 * time.Millisecond,
		creditsStaggerMax:       800 * time.Millisecond,
		dailyChatDone:        make(map[string]map[string]bool),
		hourlyDone:           make(map[string]map[int]bool),
		checkinJitterCache:   make(map[string]int),
		dailyChatLive:        make(map[string]dailyChatLive),
		keepaliveFailedUntil: make(map[string]time.Time),
		creditsParkedUntil:   make(map[string]time.Time),
		tickInterval:         DefaultTickInterval,
		creditsTickInterval:  DefaultCreditsTickInterval,
		startupDelay:         10 * time.Second,
		interAccountMin:      2 * time.Second,
		interAccountMax:      5 * time.Second,
		nowFunc:              time.Now,
	}
	s.loadPersistedEnabled()
	s.reloadScheduleLocked()
	s.calcNextFireLocked()
	return s
}

// SetTickInterval overrides the background loop interval (default 30s).
func (s *Scheduler) SetTickInterval(d time.Duration) {
	if d <= 0 {
		d = DefaultTickInterval
	}
	s.mu.Lock()
	s.tickInterval = d
	s.mu.Unlock()
}

// SetDelays overrides startup delay and inter-account stagger delays (useful in tests).
func (s *Scheduler) SetDelays(startupDelay, interMin, interMax time.Duration) {
	s.mu.Lock()
	s.startupDelay = startupDelay
	s.interAccountMin = interMin
	s.interAccountMax = interMax
	if interMax == 0 {
		s.creditsStaggerMin = 0
		s.creditsStaggerMax = 0
	}
	s.mu.Unlock()
}

// SetCreditsTickInterval overrides how often the background credits refresher visits one stale account.
func (s *Scheduler) SetCreditsTickInterval(d time.Duration) {
	if d <= 0 {
		d = DefaultCreditsTickInterval
	}
	s.mu.Lock()
	s.creditsTickInterval = d
	s.mu.Unlock()
}

// SetLogSink registers an external log sink.
func (s *Scheduler) SetLogSink(fn func(string)) {
	s.mu.Lock()
	s.logSink = fn
	s.mu.Unlock()
}

func (s *Scheduler) now() time.Time {
	if s.nowFunc != nil {
		return s.nowFunc()
	}
	return time.Now()
}

func (s *Scheduler) logf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	stamp := s.now().Format("2006-01-02 15:04:05")
	entry := fmt.Sprintf("[%s] %s", stamp, msg)

	s.mu.Lock()
	s.logs = append(s.logs, entry)
	if len(s.logs) > MaxLogEntries {
		s.logs = s.logs[len(s.logs)-MaxLogEntries:]
	}
	sink := s.logSink
	s.mu.Unlock()

	if sink != nil {
		sink("[调度器] " + msg)
	}
}

// Start launches the 30-second background loop. Stopping ctx cancels it cleanly.
func (s *Scheduler) Start(ctx context.Context) {
	s.lifecycleMu.Lock()
	if s.started {
		s.lifecycleMu.Unlock()
		return
	}
	loopCtx, cancel := context.WithCancel(ctx)
	doneCh := make(chan struct{})
	s.cancel = cancel
	s.doneCh = doneCh
	s.started = true
	s.lifecycleMu.Unlock()

	s.logf("后台定时调度器已启动")
	go func() {
		defer close(doneCh)
		defer func() {
			s.lifecycleMu.Lock()
			s.started = false
			s.lifecycleMu.Unlock()
		}()
		s.runLoop(loopCtx)
	}()
}

// Stop stops the background loop and waits for active cycles to exit.
func (s *Scheduler) Stop() {
	s.lifecycleMu.Lock()
	cancel := s.cancel
	doneCh := s.doneCh
	s.lifecycleMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if doneCh != nil {
		<-doneCh
	}
	s.wg.Wait()
	s.logf("后台定时调度器已暂停")
}

func (s *Scheduler) runLoop(ctx context.Context) {
	s.mu.Lock()
	delay := s.startupDelay
	tickDur := s.tickInterval
	s.mu.Unlock()

	if delay > 0 {
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}

	if ctx.Err() != nil {
		return
	}
	s.executeCycle(ctx, "启动初次初始化巡检", false, false)
	s.launchStaleCreditsSweep(ctx)

	ticker := time.NewTicker(tickDur)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.tickOnce(ctx)
		}
	}
}

func (s *Scheduler) tickOnce(ctx context.Context) {
	now := s.now()

	s.mu.Lock()
	s.reloadScheduleLocked()
	s.calcNextFireLocked()
	enabled := s.enabled
	dueSlot := ""
	dueHour := -1
	if enabled {
		dueSlot = s.dueDailyChatSlotLocked(now)
		if containsInt(s.allHours, now.Hour()) {
			day := now.Format("2006-01-02")
			targetMin := 0
			if s.checkinJitterMinutes > 0 && containsInt(s.checkinHours, now.Hour()) {
				targetMin = s.jitterMinuteLocked(day, now.Hour())
			}
			if now.Minute() == targetMin && !s.hourlyDone[day][now.Hour()] {
				if s.hourlyDone[day] == nil {
					s.hourlyDone[day] = make(map[int]bool)
				}
				s.hourlyDone[day][now.Hour()] = true
				for other := range s.hourlyDone {
					if other != day {
						delete(s.hourlyDone, other)
					}
				}
				dueHour = now.Hour()
			}
		}
	}
	creditsDue := enabled && s.creditsRefreshMinutes > 0 && (s.lastCreditsTick.IsZero() || now.Sub(s.lastCreditsTick) >= s.creditsTickInterval)
	if creditsDue {
		s.lastCreditsTick = now
	}
	s.mu.Unlock()

	if !enabled {
		return
	}

	if dueSlot != "" {
		s.executeCycle(ctx, fmt.Sprintf("网页活跃定时命中 (%s)", dueSlot), false, true)
	}
	if dueHour >= 0 {
		s.executeCycle(ctx, fmt.Sprintf("整点排程命中 (%02d:00)", dueHour), false, false)
	} else {
		// Proactive token keepalive for accounts expiring within 24h between scheduled hours.
		s.sweepExpiringTokens(ctx, KeepaliveLeadDuration())
	}
	if creditsDue {
		s.launchStaleCreditsSweep(ctx)
	}
}

// Toggle sets enabled explicitly when non-nil, or flips it when nil, persists
// `scheduler_enabled` to settings.json, and returns Status().
func (s *Scheduler) Toggle(enabled *bool) map[string]any {
	s.mu.Lock()
	if enabled != nil {
		s.enabled = *enabled
	} else {
		s.enabled = !s.enabled
	}
	cur := s.enabled
	s.mu.Unlock()

	s.persistEnabled(cur)
	stateText := "暂停"
	if cur {
		stateText = "启用"
	}
	s.logf("用户切换调度器状态为: %s", stateText)
	return s.Status()
}

// TriggerNow starts a non-blocking forced sweep (POST /scheduler/trigger).
func (s *Scheduler) TriggerNow(ctx context.Context) map[string]any {
	if s.isRun.Load() {
		return map[string]any{"ok": false, "msg": "已有巡检正在执行，请稍候再试"}
	}
	runCtx := ctx
	if runCtx == nil {
		runCtx = context.Background()
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.executeCycle(runCtx, "手动立即触发", true, false)
	}()
	return map[string]any{"ok": true, "msg": "已触发后台调度执行"}
}

// Status returns the exact snapshot expected by GET /scheduler.
func (s *Scheduler) Status() map[string]any {
	s.mu.Lock()
	s.reloadScheduleLocked()
	s.calcNextFireLocked()

	enabled := s.enabled
	running := s.isRun.Load()
	lastRun := s.lastRunTime
	if lastRun == "" {
		lastRun = "尚未运行"
	}
	nextRun := s.nextRunTime
	if nextRun == "" {
		nextRun = "待调度"
	}

	checkinH := append([]int(nil), s.checkinHours...)
	travelH := append([]int(nil), s.travelHours...)
	keepaliveH := append([]int(nil), s.keepaliveHours...)
	catH := append([]int(nil), s.catHours...)
	dcTimes := append([]string(nil), s.dailyChatTimes...)
	dcRandom := s.dailyChatRandom
	budgetSec := s.dailyChatBudgetSec
	abandoned := s.abandoned
	creditsMins := s.creditsRefreshMinutes
	creditsHours := s.creditsRefreshHours
	creditsAfterChat := s.creditsRefreshAfterChat
	creditsLastRun := s.creditsLastRun
	creditsLastUID := s.creditsLastUID
	creditsLastCount := s.creditsLastCount
	creditsLastErr := s.creditsLastError
	creditsRunning := s.creditsSweepBusy.Load()

	now := s.now()
	today := now.Format("2006-01-02")
	var doneSlots []string
	for slot := range s.dailyChatDone[today] {
		doneSlots = append(doneSlots, slot)
	}
	sort.Strings(doneSlots)
	doneSet := s.dailyChatDone[today]
	nextSlot := ""
	for _, slot := range dcTimes {
		if !doneSet[slot] {
			nextSlot = slot
			break
		}
	}

	live := make([]map[string]any, 0, len(s.dailyChatLive))
	for uid8, item := range s.dailyChatLive {
		elapsed := int(now.Sub(item.Started).Seconds())
		if elapsed < 0 {
			elapsed = 0
		}
		var rem any
		if item.Budget > 0 {
			r := item.Budget - elapsed
			if r < 0 {
				r = 0
			}
			rem = r
		}
		live = append(live, map[string]any{
			"uid8":        uid8,
			"uid":         item.UID,
			"elapsed_s":   elapsed,
			"budget_s":    item.Budget,
			"remaining_s": rem,
		})
	}

	logTail := s.logs
	if len(logTail) > 20 {
		logTail = logTail[len(logTail)-20:]
	}
	logsCopy := append([]string(nil), logTail...)
	s.mu.Unlock()

	checkinStr := formatHourList(checkinH)
	travelStr := formatHourList(travelH)
	keepaliveStr := formatHourList(keepaliveH)
	catStr := formatHourList(catH)
	modeCN := fmt.Sprintf("整点排程 (签到 %s · 猫猫旅行 %s · 每日活跃上报 · Token保活 %s · 夜猫 %s) + 后台积分刷新",
		checkinStr, travelStr, keepaliveStr, catStr)
	modeIntl := fmt.Sprintf("账号 Token 自动保活与凭证常驻 (每日 %s 集中巡检) + 国际版每日活跃", keepaliveStr)

	return map[string]any{
		"enabled":       enabled,
		"running":       running,
		"mode":          modeCN,
		"mode_cn":       modeCN,
		"mode_intl":     modeIntl,
		"last_run":      lastRun,
		"last_run_time": lastRun,
		"next_run":      nextRun,
		"next_run_time": nextRun,
		"schedule": map[string]any{
			"checkin":                    checkinH,
			"travel":                     travelH,
			"keepalive":                  keepaliveH,
			"cat":                        catH,
			"daily_chat":                 dcTimes,
			"credits_refresh_minutes":    creditsMins,
			"credits_refresh_hours":      creditsHours,
			"credits_refresh_after_chat": creditsAfterChat,
		},
		"daily_chat": map[string]any{
			"times":      dcTimes,
			"random":     dcRandom,
			"done_slots": doneSlots,
			"next_slot":  nextSlot,
			"live":       live,
			"budget_s":   budgetSec,
			"abandoned":  abandoned,
		},
		"credits_refresher": map[string]any{
			"interval_minutes": creditsMins,
			"interval_hours":   creditsHours,
			"after_chat":       creditsAfterChat,
			"running":          creditsRunning,
			"last_run":         creditsLastRun,
			"last_uid":         creditsLastUID,
			"last_count":       creditsLastCount,
			"last_error":       creditsLastErr,
		},
		"logs": logsCopy,
	}
}

func (s *Scheduler) executeCycle(ctx context.Context, reason string, force, dailyChatOnly bool) {
	if !s.runLock.TryLock() {
		s.logf("跳过本次巡检 (%s)：上一轮仍在执行", reason)
		return
	}
	s.isRun.Store(true)
	defer func() {
		s.isRun.Store(false)
		s.runLock.Unlock()
	}()

	s.runCycle(ctx, reason, force, dailyChatOnly)
}

func (s *Scheduler) runCycle(ctx context.Context, reason string, force, dailyChatOnly bool) {
	now := s.now()
	s.mu.Lock()
	s.lastRunTime = now.Format("2006-01-02 15:04:05")
	s.reloadScheduleLocked()
	checkinH := append([]int(nil), s.checkinHours...)
	travelH := append([]int(nil), s.travelHours...)
	keepaliveH := append([]int(nil), s.keepaliveHours...)
	catH := append([]int(nil), s.catHours...)
	activityOn := s.dailyActivityOn
	dcTimes := append([]string(nil), s.dailyChatTimes...)
	interMin, interMax := s.interAccountMin, s.interAccountMax
	budgetSec := s.dailyChatBudgetSec
	s.mu.Unlock()

	s.logf("开始执行任务 (%s)...", reason)
	if s.pool == nil {
		s.logf("账号池不可用，跳过本次巡检")
		return
	}
	accounts := s.pool.ListSnapshot()
	if len(accounts) == 0 {
		s.logf("暂无可用的活跃账号，跳过本次巡检")
		return
	}

	curHour := now.Hour()
	runCheckin := !dailyChatOnly && (force || containsInt(checkinH, curHour))
	runTravel := !dailyChatOnly && (force || containsInt(travelH, curHour))
	runKeepalive := !dailyChatOnly && (force || containsInt(keepaliveH, curHour))
	runCat := !dailyChatOnly && (force || containsInt(catH, curHour))
	runDailyChat := activityOn && (force || dailyChatOnly || (len(dcTimes) == 0 && runCheckin))

	leadDur := KeepaliveLeadDuration()

	var (
		refreshedCount int
		checkinCount   int
		reportCount    int
		travelCount    int
		dailyChatCount int
		dcTargets      []account.AccountSnapshot
	)

	for idx, acc := range accounts {
		if ctx.Err() != nil {
			return
		}
		if idx > 0 {
			s.sleepJitter(ctx, interMin, interMax)
		}
		snap := acc.Snapshot()
		uid8 := short8(snap.UID)

		if s.runner != nil && s.runner.IsRestricted(snap.UID) {
			s.logf("跳过受限账号 [%s]：处于上游风控限制窗口", uid8)
			continue
		}
		if hold := s.pool.RestrictionHoldRemaining(snap.Realm); hold > 0 {
			s.logf("跳过 [%s]：%s 区域风控暂停剩余 %ds", uid8, snap.Realm, int(hold.Seconds()))
			continue
		}

		// 1. Token keepalive (runs for every OAuth account regardless of tasksEnabled)
		if runKeepalive || s.tokenExpiringSoon(acc, now, leadDur) {
			if s.keepaliveOne(ctx, acc, now, leadDur) {
				refreshedCount++
			}
		}

		taskActive := s.runner == nil || s.runner.TaskEnabled(snap.UID)
		if !taskActive || s.runner == nil {
			continue
		}

		// 2. CN check-in, activity report, cat travel, streak bonus, growth tasks, night growth
		if snap.Realm == "cn" {
			if runCheckin {
				if s.runner.CanCheckin(snap.UID) {
					s.logf("检测到国内版账号 [%s] 今日尚未签到，执行自动签到...", uid8)
					resList := s.runner.CheckinCNWithTrigger(ctx, snap.UID, "scheduler")
					if len(resList) > 0 && asBoolAny(resList[0]["ok"]) {
						checkinCount++
						s.logf("✓ 账号 [%s] 自动签到成功: %v", uid8, resList[0]["msg"])
					} else if len(resList) > 0 {
						s.logf("! 账号 [%s] 自动签到未成功: %v", uid8, resList[0]["error"])
					}
				}
				if s.runner.CanReportActivity(snap.UID) {
					res := s.runner.ReportActivity(ctx, snap.UID)
					if asBoolAny(res["ok"]) {
						reportCount++
						s.logf("✓ 账号 [%s] %v", uid8, res["msg"])
					}
				}
			}

			if runTravel {
				tr := s.runner.CatTravel(ctx, snap.UID)
				if asBoolAny(tr["ok"]) {
					travelCount++
					s.logf("🐱 账号 [%s] 猫猫日常: %v", uid8, tr["msg"])
				}
				_ = s.runner.DoBuddyOpen(ctx, snap.UID)
				bonus := s.runner.StreakBonus(ctx, snap.UID)
				if asBoolAny(bonus["ok"]) {
					s.logf("★ 账号 [%s] %v", uid8, bonus["msg"])
				}
				// Also progress CN growth tasks on scheduled travel/checkin runs.
				if runCheckin {
					_ = s.runner.RunGrowthTasks(ctx, snap.UID, true)
				}
			}

			if runCat {
				night := s.runner.RunNightGrowth(ctx, snap.UID)
				if logs, ok := night["logs"].([]string); ok {
					for _, l := range logs {
						s.logf("🌙 %s", l)
					}
				}
			}
		}

		// 3. Collect intl daily chat targets
		if snap.Realm == "intl" && runDailyChat && s.runner.CanDailyChat(snap.UID) {
			dcTargets = append(dcTargets, snap)
		}
	}

	for _, snap := range dcTargets {
		if ctx.Err() != nil {
			return
		}
		uid8 := short8(snap.UID)
		s.mu.Lock()
		s.dailyChatLive[uid8] = dailyChatLive{UID: snap.UID, Started: s.now(), Budget: budgetSec}
		s.mu.Unlock()

		resList := s.runner.DailyChatIntlWithTrigger(ctx, snap.UID, true, false, "scheduler")

		s.mu.Lock()
		delete(s.dailyChatLive, uid8)
		s.mu.Unlock()

		if len(resList) > 0 && asBoolAny(resList[0]["ok"]) {
			dailyChatCount++
			s.logf("✓ 账号 [%s] 每日活跃对话成功: %v", uid8, resList[0]["msg"])
		} else if len(resList) > 0 {
			s.logf("! 账号 [%s] 每日活跃对话失败: %v", uid8, resList[0]["error"])
		}
	}

	// On forced manual trigger, also sweep stale accounts' credits.
	if force {
		s.refreshStaleCreditsBatch(ctx, s.creditsBatchCapValue())
	}

	s.logf("巡检完成：Token保活 %d 个，国内签到 %d 个，活跃上报 %d 个，猫猫日常 %d 个，国际活跃 %d 个",
		refreshedCount, checkinCount, reportCount, travelCount, dailyChatCount)
}

// KeepaliveLeadDuration returns the token refresh lead time (default 24h, configurable via WB_KEEPALIVE_LEAD_HOURS).
func KeepaliveLeadDuration() time.Duration {
	raw := strings.TrimSpace(os.Getenv("WB_KEEPALIVE_LEAD_HOURS"))
	if raw == "" {
		return time.Duration(DefaultKeepaliveLeadHours * float64(time.Hour))
	}
	h, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(h) || h < KeepaliveLeadMinHours || h > KeepaliveLeadMaxHours {
		return time.Duration(DefaultKeepaliveLeadHours * float64(time.Hour))
	}
	return time.Duration(h * float64(time.Hour))
}

func (s *Scheduler) tokenExpiringSoon(acc *account.Account, now time.Time, lead time.Duration) bool {
	if acc == nil || acc.IsAPIKey() {
		return false
	}
	exp := s.accountExpiresAt(acc)
	if exp <= 0 {
		return false
	}
	return exp-float64(now.Unix()) < lead.Seconds()
}

func (s *Scheduler) accountExpiresAt(acc *account.Account) float64 {
	snap := acc.Snapshot()
	if s.billing != nil {
		if raw, _, err := s.billing.ReadAccountFile(snap.UID); err == nil && raw != nil {
			return floatAny(raw["expiresAt"])
		}
	}
	return 0
}

func (s *Scheduler) sweepExpiringTokens(ctx context.Context, lead time.Duration) {
	if s.pool == nil || s.billing == nil {
		return
	}
	now := s.now()
	for _, acc := range s.pool.ListSnapshot() {
		if ctx.Err() != nil {
			return
		}
		if s.tokenExpiringSoon(acc, now, lead) {
			_ = s.keepaliveOne(ctx, acc, now, lead)
		}
	}
}

func (s *Scheduler) keepaliveOne(ctx context.Context, acc *account.Account, now time.Time, lead time.Duration) bool {
	if acc == nil || acc.IsAPIKey() || s.billing == nil {
		return false
	}
	snap := acc.Snapshot()
	exp := s.accountExpiresAt(acc)
	if exp > 0 && exp-float64(now.Unix()) >= lead.Seconds() {
		return false
	}

	s.mu.Lock()
	until := s.keepaliveFailedUntil[snap.UID]
	s.mu.Unlock()
	if until.After(now) {
		return false
	}

	uid8 := short8(snap.UID)
	ok, err := s.billing.RefreshAccountToken(ctx, snap.UID)
	if ok {
		s.mu.Lock()
		delete(s.keepaliveFailedUntil, snap.UID)
		s.mu.Unlock()
		s.logf("✓ 账号 [%s] Token 自动保活刷新成功", uid8)
		return true
	}
	s.mu.Lock()
	s.keepaliveFailedUntil[snap.UID] = now.Add(time.Hour)
	s.mu.Unlock()
	if err != nil {
		s.logf("! 账号 [%s] Token 保活刷新失败: %v", uid8, err)
	}
	return false
}

// RecordExternalCreditsRefresh records an out-of-band automatic credits refresh
// (such as post-chat debounced sync) so /scheduler and /health report live state.
func (s *Scheduler) RecordExternalCreditsRefresh(uid string) {
	if s == nil {
		return
	}
	now := s.now()
	s.mu.Lock()
	s.creditsLastRun = now.Format("2006-01-02 15:04:05")
	if uid != "" {
		s.creditsLastUID = uid
		delete(s.creditsParkedUntil, uid)
	}
	s.creditsLastCount = 1
	s.creditsLastError = ""
	s.mu.Unlock()
}

// LastCreditsRefreshTime returns the formatted timestamp of the most recent automatic credits refresh.
func (s *Scheduler) LastCreditsRefreshTime() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.creditsLastRun
}

func (s *Scheduler) creditsBatchCapValue() int {
	s.mu.Lock()
	n := s.creditsBatchCap
	s.mu.Unlock()
	if n <= 0 {
		return DefaultCreditsBatchCap
	}
	return n
}

func (s *Scheduler) launchStaleCreditsSweep(ctx context.Context) {
	if s.pool == nil || s.billing == nil {
		return
	}
	s.mu.Lock()
	enabled := s.enabled
	mins := s.creditsRefreshMinutes
	capN := s.creditsBatchCap
	s.mu.Unlock()
	if !enabled || mins <= 0 {
		return
	}
	if capN <= 0 {
		capN = DefaultCreditsBatchCap
	}
	if !s.creditsSweepBusy.CompareAndSwap(false, true) {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer s.creditsSweepBusy.Store(false)
		s.refreshStaleCreditsBatch(ctx, capN)
	}()
}

// RefreshStalestCreditsOnce refreshes the single stalest enabled account past
// the configured credits refresh interval.
func (s *Scheduler) RefreshStalestCreditsOnce(ctx context.Context) string {
	_, lastUID := s.refreshStaleCreditsBatch(ctx, 1)
	return lastUID
}

// RefreshStaleCreditsBatch refreshes up to `limit` stalest enabled accounts past
// the configured `credits_refresh_minutes` interval, gently staggered.
func (s *Scheduler) RefreshStaleCreditsBatch(ctx context.Context, limit int) int {
	n, _ := s.refreshStaleCreditsBatch(ctx, limit)
	return n
}

func isPermanentCreditsErr(err error) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "401") ||
		strings.Contains(low, "403") ||
		strings.Contains(low, "12153") ||
		strings.Contains(low, "unauth") ||
		strings.Contains(low, "expired") ||
		strings.Contains(low, "forbidden")
}

func (s *Scheduler) refreshStaleCreditsBatch(ctx context.Context, limit int) (int, string) {
	if s.pool == nil || s.billing == nil {
		return 0, ""
	}
	if limit <= 0 {
		limit = DefaultCreditsBatchCap
	}
	s.mu.Lock()
	s.reloadScheduleLocked()
	ttlMins := s.creditsRefreshMinutes
	stagMin, stagMax := s.creditsStaggerMin, s.creditsStaggerMax
	s.mu.Unlock()
	if ttlMins <= 0 {
		return 0, ""
	}
	ttlSec := ttlMins * 60.0
	now := s.now()
	nowEpoch := float64(now.Unix())

	type staleCand struct {
		uid string
		age float64
	}
	cands := make([]staleCand, 0)
	for _, acc := range s.pool.ListSnapshot() {
		vs := acc.ViewSnapshot()
		if !vs.Enabled || vs.TokenExpired || vs.AccessToken == "" {
			continue
		}
		s.mu.Lock()
		parked := s.creditsParkedUntil[vs.UID].After(now)
		s.mu.Unlock()
		if parked {
			continue
		}
		if s.runner != nil && s.runner.IsRestricted(vs.UID) {
			continue
		}

		age := math.Inf(1)
		var upd float64
		if vs.Credits != nil {
			upd = floatAny(vs.Credits["updated_at"])
		}
		if upd <= 0 {
			rawDoc, _, err := s.billing.ReadAccountFile(vs.UID)
			if err == nil && rawDoc != nil {
				if en, exists := rawDoc["enabled"]; exists && !asBoolAny(en) {
					continue
				}
				if cr, ok := rawDoc["credits"].(map[string]any); ok {
					upd = floatAny(cr["updated_at"])
				}
			}
		}
		if upd > 0 {
			age = nowEpoch - upd
		}
		if age < ttlSec {
			continue
		}
		cands = append(cands, staleCand{uid: vs.UID, age: age})
	}

	if len(cands) == 0 {
		return 0, ""
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].age != cands[j].age {
			return cands[i].age > cands[j].age
		}
		return cands[i].uid < cands[j].uid
	})
	if len(cands) > limit {
		cands = cands[:limit]
	}

	okCount := 0
	lastUID := ""
	for idx, c := range cands {
		if ctx.Err() != nil {
			break
		}
		if idx > 0 && stagMax > 0 {
			s.sleepJitter(ctx, stagMin, stagMax)
			if ctx.Err() != nil {
				break
			}
		}
		reqCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
		_, err := s.billing.FetchCredits(reqCtx, c.uid)
		cancel()
		tNow := s.now()
		s.mu.Lock()
		if err != nil {
			parkDur := TransientCreditsParkDuration
			if isPermanentCreditsErr(err) {
				parkDur = FailedAccountParkDuration
			}
			s.creditsParkedUntil[c.uid] = tNow.Add(parkDur)
			s.creditsLastError = err.Error()
		} else {
			delete(s.creditsParkedUntil, c.uid)
			s.creditsLastRun = tNow.Format("2006-01-02 15:04:05")
			s.creditsLastUID = c.uid
			s.creditsLastError = ""
			okCount++
			lastUID = c.uid
		}
		s.mu.Unlock()
	}
	if okCount > 0 {
		s.mu.Lock()
		s.creditsLastCount = okCount
		s.mu.Unlock()
		s.logf("✓ 自动刷新额度完成：成功同步 %d/%d 个账号", okCount, len(cands))
	}
	return okCount, lastUID
}

// --- Settings & schedule persistence helpers ---

func (s *Scheduler) settingsPath() string {
	if s.accountsDir == "" {
		return ""
	}
	return filepath.Join(s.accountsDir, "settings.json")
}

func (s *Scheduler) readSettingsJSON() map[string]any {
	p := s.settingsPath()
	if p == "" {
		return nil
	}
	data, err := os.ReadFile(p)
	if err != nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil
	}
	return m
}

var schedTmpSeq atomic.Uint64

func (s *Scheduler) patchSettingsJSON(patch func(m map[string]any)) {
	p := s.settingsPath()
	if p == "" {
		return
	}
	m := s.readSettingsJSON()
	if m == nil {
		m = make(map[string]any)
	}
	patch(m)
	encoded, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return
	}
	encoded = append(encoded, '\n')
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return
	}
	tmp := fmt.Sprintf("%s.%d.%d.tmp", p, os.Getpid(), schedTmpSeq.Add(1))
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return
	}
	_, wErr := f.Write(encoded)
	sErr := f.Sync()
	cErr := f.Close()
	if wErr != nil || sErr != nil || cErr != nil {
		_ = os.Remove(tmp)
		return
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
	}
}

func (s *Scheduler) loadPersistedEnabled() {
	m := s.readSettingsJSON()
	if m == nil {
		return
	}
	if v, ok := m["scheduler_enabled"]; ok && v != nil {
		s.enabled = asBoolAny(v)
	}
}

func (s *Scheduler) persistEnabled(enabled bool) {
	s.patchSettingsJSON(func(m map[string]any) {
		m["scheduler_enabled"] = enabled
	})
}

func (s *Scheduler) reloadScheduleLocked() {
	m := s.readSettingsJSON()
	sched, _ := m["schedule"].(map[string]any)

	s.checkinHours = parseHourList(sched["checkin"], []int{9, 21})
	s.checkinJitterMinutes = 0
	if jm, ok := m["checkin_jitter_minutes"]; ok && jm != nil {
		if f, okF := asFloatAny(jm); okF && f >= 0 {
			iv := int(f)
			if iv > 55 {
				iv = 55
			}
			s.checkinJitterMinutes = iv
		}
	}
	s.travelHours = parseHourList(sched["travel"], []int{9, 21})
	s.keepaliveHours = parseHourList(sched["keepalive"], []int{22})
	s.catHours = parseHourList(sched["cat"], []int{1})

	hourSet := make(map[int]bool)
	for _, list := range [][]int{s.checkinHours, s.travelHours, s.keepaliveHours, s.catHours} {
		for _, h := range list {
			hourSet[h] = true
		}
	}
	s.allHours = s.allHours[:0]
	for h := range hourSet {
		s.allHours = append(s.allHours, h)
	}
	sort.Ints(s.allHours)

	if v, ok := m["daily_activity"]; ok && v != nil {
		s.dailyActivityOn = asBoolAny(v)
	} else {
		s.dailyActivityOn = true
	}

	if v, ok := m["credits_refresh_minutes"]; ok && v != nil {
		if mins := floatAny(v); mins >= 0 {
			if mins > MaxCreditsRefreshMinutes {
				mins = MaxCreditsRefreshMinutes
			}
			s.creditsRefreshMinutes = mins
			s.creditsRefreshHours = math.Round((mins/60.0)*10000) / 10000
		}
	} else if v, ok := m["credits_refresh_hours"]; ok && v != nil {
		if hrs := floatAny(v); hrs >= 0 {
			if hrs > MaxCreditsRefreshHours {
				hrs = MaxCreditsRefreshHours
			}
			s.creditsRefreshHours = hrs
			s.creditsRefreshMinutes = math.Round(math.Min(hrs*60.0, MaxCreditsRefreshMinutes)*100) / 100
		}
	} else {
		s.creditsRefreshMinutes = DefaultCreditsRefreshMinutes
		s.creditsRefreshHours = math.Round((DefaultCreditsRefreshMinutes/60.0)*10000) / 10000
	}
	if v, ok := m["credits_refresh_after_chat"]; ok && v != nil {
		s.creditsRefreshAfterChat = asBoolAny(v)
	} else {
		s.creditsRefreshAfterChat = true
	}

	if v, ok := m["daily_chat_budget"]; ok && v != nil {
		if b := int(floatAny(v)); b >= 0 {
			s.dailyChatBudgetSec = b
		}
	}

	explicit := parseTimeSlots(sched["daily_chat"])
	if len(explicit) > 0 {
		s.dailyChatTimes = explicit
		s.dailyChatRandom = false
	} else {
		s.dailyChatTimes = s.ensureDailyRandomSlotsLocked(m)
		s.dailyChatRandom = true
	}
}

func (s *Scheduler) ensureDailyRandomSlotsLocked(settings map[string]any) []string {
	today := s.now().Format("2006-01-02")
	if settings != nil {
		if stored, ok := settings["daily_chat_random"].(map[string]any); ok {
			if strAny(stored["date"]) == today {
				if times := parseTimeSlots(stored["times"]); len(times) == 2 {
					return times
				}
			}
		}
	}
	times := drawDailyChatRandomTimes()
	if s.accountsDir != "" {
		s.patchSettingsJSON(func(m map[string]any) {
			m["daily_chat_random"] = map[string]any{
				"date":  today,
				"times": times,
			}
		})
	}
	return times
}

func drawDailyChatRandomTimes() []string {
	// Matching wb_settings._draw_daily_chat_times: hour in [6..11], minute in [5..55], and +12h twin.
	hour := 6 + cryptoIntn(6)
	minute := 5 + cryptoIntn(51)
	t1 := fmt.Sprintf("%02d:%02d", hour, minute)
	t2 := fmt.Sprintf("%02d:%02d", (hour+12)%24, minute)
	res := []string{t1, t2}
	sort.Strings(res)
	return res
}

func (s *Scheduler) dueDailyChatSlotLocked(now time.Time) string {
	if len(s.dailyChatTimes) == 0 {
		return ""
	}
	currentMin := now.Hour()*60 + now.Minute()
	day := now.Format("2006-01-02")
	done := s.dailyChatDone[day]
	if done == nil {
		done = make(map[string]bool)
		s.dailyChatDone[day] = done
	}
	for _, slot := range s.dailyChatTimes {
		if done[slot] {
			continue
		}
		h, m, ok := parseHHMM(slot)
		if !ok {
			continue
		}
		targetMin := h*60 + m
		if currentMin < targetMin || currentMin-targetMin > DailyChatSlotGraceMinutes {
			continue
		}
		done[slot] = true
		for other := range s.dailyChatDone {
			if other != day {
				delete(s.dailyChatDone, other)
			}
		}
		return slot
	}
	return ""
}

func (s *Scheduler) calcNextFireLocked() {
	if len(s.allHours) == 0 {
		s.nextRunTime = "待调度"
		return
	}
	now := s.now()
	curH := now.Hour()
	nextH := -1
	for _, h := range s.allHours {
		if h > curH || (h == curH && now.Minute() == 0 && now.Second() < 10) {
			nextH = h
			break
		}
	}
	y, m, d := now.Date()
	var target time.Time
	if nextH >= 0 {
		target = time.Date(y, m, d, nextH, 0, 0, 0, now.Location())
	} else {
		tom := now.Add(24 * time.Hour)
		ty, tm, td := tom.Date()
		target = time.Date(ty, tm, td, s.allHours[0], 0, 0, 0, now.Location())
	}
	s.nextRunTime = target.Format("2006-01-02 15:04:05")
}

func (s *Scheduler) sleepJitter(ctx context.Context, minD, maxD time.Duration) {
	if maxD <= 0 {
		return
	}
	d := minD
	if maxD > minD {
		span := maxD - minD
		d = minD + time.Duration(cryptoInt64n(int64(span)))
	}
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// --- Parsing helpers ---

func parseHourList(raw any, fallback []int) []int {
	if raw == nil {
		return append([]int(nil), fallback...)
	}
	var items []string
	switch v := raw.(type) {
	case string:
		for _, p := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == '，' || r == ' ' || r == ';' }) {
			if p != "" {
				items = append(items, p)
			}
		}
	case []any:
		for _, it := range v {
			items = append(items, strAny(it))
		}
	case []int:
		for _, h := range v {
			items = append(items, strconv.Itoa(h))
		}
	}
	seen := make(map[int]bool)
	var out []int
	for _, it := range items {
		h, err := strconv.Atoi(strings.TrimSpace(it))
		if err == nil && h >= 0 && h <= 23 && !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	if len(out) == 0 {
		return append([]int(nil), fallback...)
	}
	sort.Ints(out)
	return out
}

func parseTimeSlots(raw any) []string {
	if raw == nil {
		return nil
	}
	var items []string
	switch v := raw.(type) {
	case string:
		for _, p := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == '，' || r == ' ' || r == '\t' || r == '\n' }) {
			if p != "" {
				items = append(items, p)
			}
		}
	case []any:
		for _, it := range v {
			items = append(items, strAny(it))
		}
	case []string:
		items = append(items, v...)
	}
	seen := make(map[string]bool)
	var out []string
	for _, it := range items {
		clean := strings.ReplaceAll(strings.TrimSpace(it), "：", ":")
		h, m, ok := parseHHMM(clean)
		if !ok {
			continue
		}
		norm := fmt.Sprintf("%02d:%02d", h, m)
		if !seen[norm] {
			seen[norm] = true
			out = append(out, norm)
		}
	}
	sort.Strings(out)
	if len(out) > 24 {
		out = out[:24]
	}
	return out
}

func parseHHMM(s string) (int, int, bool) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 2 {
		return 0, 0, false
	}
	h, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	m, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, 0, false
	}
	return h, m, true
}

func formatHourList(hours []int) string {
	parts := make([]string, len(hours))
	for i, h := range hours {
		parts[i] = fmt.Sprintf("%02d:00", h)
	}
	return strings.Join(parts, "/")
}

func containsInt(list []int, target int) bool {
	for _, v := range list {
		if v == target {
			return true
		}
	}
	return false
}

func short8(s string) string {
	if len(s) <= 8 {
		return s
	}
	return s[:8]
}

func cryptoIntn(n int) int {
	if n <= 1 {
		return 0
	}
	return int(cryptoInt64n(int64(n)))
}

func cryptoInt64n(n int64) int64 {
	if n <= 1 {
		return 0
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	return int64(binary.BigEndian.Uint64(b[:]) % uint64(n))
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

func floatAny(v any) float64 {
	if v == nil {
		return 0
	}
	switch x := v.(type) {
	case float64:
		return x
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case json.Number:
		f, _ := x.Float64()
		return f
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f
	}
	return 0
}

func asBoolAny(v any) bool {
	if v == nil {
		return false
	}
	switch x := v.(type) {
	case bool:
		return x
	case int:
		return x != 0
	case float64:
		return x != 0
	case json.Number:
		f, _ := x.Float64()
		return f != 0
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "1", "true", "yes", "ok":
			return true
		}
	}
	return false
}


func (s *Scheduler) jitterMinuteLocked(day string, hour int) int {
	if s.checkinJitterMinutes <= 0 {
		return 0
	}
	if s.checkinJitterCache == nil {
		s.checkinJitterCache = make(map[string]int)
	}
	key := fmt.Sprintf("%s#%02d#%d", day, hour, s.checkinJitterMinutes)
	if v, ok := s.checkinJitterCache[key]; ok {
		return v
	}
	for k := range s.checkinJitterCache {
		if !strings.HasPrefix(k, day+"#") {
			delete(s.checkinJitterCache, k)
		}
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	m := int(binary.LittleEndian.Uint64(b[:]) % uint64(s.checkinJitterMinutes+1))
	s.checkinJitterCache[key] = m
	return m
}

func asFloatAny(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	}
	return 0, false
}
