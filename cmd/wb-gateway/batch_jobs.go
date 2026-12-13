package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"workbuddy2api-go/internal/account"
)

// BatchJob tracks a long-running batch account operation (credits / checkin /
// refresh / test) with real-time atomic progress so the dashboard never blocks
// on a single long HTTP request or hits proxy/browser timeouts.
type BatchJob struct {
	ID        string
	Kind      string
	Label     string
	Total     int64
	Done      atomic.Int64
	OK        atomic.Int64
	Skipped   atomic.Int64
	Failed    atomic.Int64
	StartedAt time.Time

	mu          sync.RWMutex
	finishedAt  time.Time
	finished    bool
	summary     map[string]any
	errorSample []string
}

func (j *BatchJob) addErrorSample(s string) {
	if s == "" {
		return
	}
	j.mu.Lock()
	if len(j.errorSample) < 5 {
		j.errorSample = append(j.errorSample, s)
	}
	j.mu.Unlock()
}

func (j *BatchJob) markFinished(summary map[string]any) {
	j.mu.Lock()
	j.finished = true
	j.finishedAt = time.Now()
	j.summary = summary
	j.mu.Unlock()
}

func (j *BatchJob) Snapshot() map[string]any {
	j.mu.RLock()
	finished := j.finished
	finAt := j.finishedAt
	sum := j.summary
	errs := append([]string(nil), j.errorSample...)
	j.mu.RUnlock()

	elapsed := time.Since(j.StartedAt)
	if finished && !finAt.IsZero() {
		elapsed = finAt.Sub(j.StartedAt)
	}
	done := j.Done.Load()
	pct := 100
	if j.Total > 0 {
		pct = int(done * 100 / j.Total)
		if pct > 100 {
			pct = 100
		}
	}
	return map[string]any{
		"id":           j.ID,
		"kind":         j.Kind,
		"label":        j.Label,
		"total":        j.Total,
		"done":         done,
		"ok":           j.OK.Load(),
		"skipped":      j.Skipped.Load(),
		"failed":       j.Failed.Load(),
		"percent":      pct,
		"finished":     finished,
		"elapsed_ms":   elapsed.Milliseconds(),
		"summary":      sum,
		"error_sample": errs,
	}
}

type batchJobManager struct {
	mu   sync.RWMutex
	seq  atomic.Int64
	jobs map[string]*BatchJob
}

func newBatchJobManager() *batchJobManager {
	return &batchJobManager{jobs: make(map[string]*BatchJob)}
}

func (m *batchJobManager) create(kind, label string, total int) *BatchJob {
	id := fmt.Sprintf("%s-%d-%d", kind, time.Now().Unix(), m.seq.Add(1))
	j := &BatchJob{
		ID:        id,
		Kind:      kind,
		Label:     label,
		Total:     int64(total),
		StartedAt: time.Now(),
	}
	m.mu.Lock()
	// Prune old finished jobs (>30m) so memory stays tiny
	cutoff := time.Now().Add(-30 * time.Minute)
	for k, existing := range m.jobs {
		existing.mu.RLock()
		old := existing.finished && existing.finishedAt.Before(cutoff)
		existing.mu.RUnlock()
		if old {
			delete(m.jobs, k)
		}
	}
	m.jobs[id] = j
	m.mu.Unlock()
	return j
}

func (m *batchJobManager) get(id string) *BatchJob {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.jobs[id]
}

func (m *batchJobManager) latestActive() *BatchJob {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var best *BatchJob
	for _, j := range m.jobs {
		j.mu.RLock()
		fin := j.finished
		j.mu.RUnlock()
		if !fin && (best == nil || j.StartedAt.After(best.StartedAt)) {
			best = j
		}
	}
	return best
}

func (g *Gateway) handleBatchJobStatus(w http.ResponseWriter, r *http.Request) {
	if g.batchJobs == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job": nil})
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	var job *BatchJob
	if id != "" {
		job = g.batchJobs.get(id)
	} else {
		job = g.batchJobs.latestActive()
	}
	if job == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job": nil})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job": job.Snapshot()})
}

// filterActiveTargets skips disabled & permanently revoked accounts in batch mode
// so dead accounts never burn upstream RTTs or proxy slots.
func filterActiveTargets(targets []*account.Account) ([]*account.Account, int) {
	out := make([]*account.Account, 0, len(targets))
	skipped := 0
	for _, a := range targets {
		vs := a.ViewSnapshot()
		if !vs.Enabled || vs.TokenExpired {
			skipped++
			continue
		}
		out = append(out, a)
	}
	return out, skipped
}

func (g *Gateway) startAsyncCreditsJob(targets []*account.Account) *BatchJob {
	active, skippedDead := filterActiveTargets(targets)
	job := g.batchJobs.create("credits", "批量刷新积分", len(active))
	job.Skipped.Store(int64(skippedDead))

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		sem := make(chan struct{}, 16)
		var wg sync.WaitGroup
		for _, acc := range active {
			wg.Add(1)
			go func(a *account.Account) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				_, err := g.billing.FetchCredits(ctx, a.UID)
				if err != nil {
					job.Failed.Add(1)
					job.addErrorSample(shortUID(a.UID) + ": " + err.Error())
				} else {
					job.OK.Add(1)
				}
				job.Done.Add(1)
			}(acc)
		}
		wg.Wait()
		job.markFinished(map[string]any{
			"count":        len(active),
			"ok":           job.OK.Load(),
			"failed":       job.Failed.Load(),
			"skipped_dead": skippedDead,
		})
	}()
	return job
}

func (g *Gateway) startAsyncCheckinJob(uid string) *BatchJob {
	// Count CN eligible task accounts upfront for accurate progress bar denominator
	total := 0
	skippedRestricted := 0
	if strings.TrimSpace(uid) != "" && uid != "all" {
		total = 1
	} else {
		now := float64(time.Now().Unix())
		for _, a := range g.pool.ListSnapshot() {
			vs := a.ViewSnapshot()
			if vs.Realm != "cn" || !vs.Enabled || vs.TokenExpired || !vs.TasksEnabled || vs.IsAPIKey || vs.EnterpriseID != "" {
				continue
			}
			if vs.RestrictedUntil > now {
				skippedRestricted++
				continue
			}
			total++
		}
	}
	job := g.batchJobs.create("checkin", "Buddy 加油站批量签到", total)

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		var checked, skippedToday, failed atomic.Int64
		g.taskRunner.CheckinCNWithProgress(ctx, uid, "manual", func(res map[string]any, skipped bool) {
			if skipped {
				skippedToday.Add(1)
				job.Skipped.Add(1)
			} else if okv, _ := res["ok"].(bool); okv {
				checked.Add(1)
				job.OK.Add(1)
			} else {
				failed.Add(1)
				job.Failed.Add(1)
				if msg, _ := res["error"].(string); msg != "" {
					job.addErrorSample(msg)
				}
			}
			job.Done.Add(1)
		})
		job.markFinished(map[string]any{
			"checked":            checked.Load(),
			"skipped_today":      skippedToday.Load(),
			"skipped_restricted": skippedRestricted,
			"failed":             failed.Load(),
			"total":              total,
		})
	}()
	return job
}

func (g *Gateway) startAsyncRefreshJob(targets []*account.Account) *BatchJob {
	active, skippedDead := filterActiveTargets(targets)
	job := g.batchJobs.create("refresh", "批量刷新凭证", len(active))
	job.Skipped.Store(int64(skippedDead))

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		sem := make(chan struct{}, 12)
		var wg sync.WaitGroup
		for _, acc := range active {
			wg.Add(1)
			go func(a *account.Account) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				ok, err := g.billing.RefreshAccountToken(ctx, a.UID)
				if ok && err == nil {
					job.OK.Add(1)
				} else {
					job.Failed.Add(1)
					if err != nil {
						job.addErrorSample(shortUID(a.UID) + ": " + err.Error())
					}
				}
				job.Done.Add(1)
			}(acc)
		}
		wg.Wait()
		job.markFinished(map[string]any{
			"total":        len(active),
			"ok":           job.OK.Load(),
			"failed":       job.Failed.Load(),
			"skipped_dead": skippedDead,
		})
	}()
	return job
}

func (g *Gateway) startAsyncTestJob(targets []*account.Account, model string) *BatchJob {
	active, skippedDead := filterActiveTargets(targets)
	job := g.batchJobs.create("test", "批量测活", len(active))
	job.Skipped.Store(int64(skippedDead))

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		sem := make(chan struct{}, 10)
		var wg sync.WaitGroup
		for _, acc := range active {
			wg.Add(1)
			go func(a *account.Account) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				res := g.billing.TestAccount(ctx, a.UID, model)
				if okv, _ := res["ok"].(bool); okv {
					job.OK.Add(1)
				} else {
					job.Failed.Add(1)
					if e, _ := res["error"].(string); e != "" {
						job.addErrorSample(shortUID(a.UID) + ": " + e)
					}
				}
				job.Done.Add(1)
			}(acc)
		}
		wg.Wait()
		job.markFinished(map[string]any{
			"tested":       len(active),
			"passed":       job.OK.Load(),
			"failed":       job.Failed.Load(),
			"skipped_dead": skippedDead,
		})
	}()
	return job
}

func (g *Gateway) countCNTaskEligible(uid string) int {
	if strings.TrimSpace(uid) != "" && uid != "all" {
		return 1
	}
	now := float64(time.Now().Unix())
	n := 0
	for _, a := range g.pool.ListSnapshot() {
		vs := a.ViewSnapshot()
		if vs.Realm != "cn" || !vs.Enabled || vs.TokenExpired || !vs.TasksEnabled || vs.RestrictedUntil > now {
			continue
		}
		n++
	}
	return n
}

func (g *Gateway) startAsyncCatTravelJob(uid string) *BatchJob {
	total := g.countCNTaskEligible(uid)
	job := g.batchJobs.create("travel", "猫猫旅行批量执行", total)

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		res := g.taskRunner.CatTravelWithProgress(ctx, uid, func(item map[string]any) {
			if okv, _ := item["ok"].(bool); okv {
				act, _ := item["action"].(string)
				if act == "depart" || act == "claim" {
					job.OK.Add(1)
				} else {
					job.Skipped.Add(1)
				}
			} else {
				job.Failed.Add(1)
				if msg, _ := item["msg"].(string); msg != "" {
					job.addErrorSample(msg)
				}
			}
			job.Done.Add(1)
		})
		sum, _ := res["summary"].(map[string]any)
		if sum == nil {
			sum = map[string]any{}
		}
		sum["msg"] = res["msg"]
		job.markFinished(sum)
	}()
	return job
}

func (g *Gateway) startAsyncStreakBonusJob(uid string) *BatchJob {
	total := g.countCNTaskEligible(uid)
	job := g.batchJobs.create("streak", "连登兑换与抽奖", total)

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		res := g.taskRunner.StreakBonusWithProgress(ctx, uid, func(okv bool, acted bool, msg string) {
			if !okv {
				job.Failed.Add(1)
				job.addErrorSample(msg)
			} else if acted {
				job.OK.Add(1)
			} else {
				job.Skipped.Add(1)
			}
			job.Done.Add(1)
		})
		job.markFinished(map[string]any{
			"msg":   res["msg"],
			"acted": res["acted"],
		})
	}()
	return job
}

func (g *Gateway) startAsyncGrowthTasksJob(uid string, autoClaim bool) *BatchJob {
	total := g.countCNTaskEligible(uid)
	job := g.batchJobs.create("growth", "成长任务批量执行", total)

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		res := g.taskRunner.RunGrowthTasksWithProgress(ctx, uid, autoClaim, func(okv bool, earned int, errMsg string) {
			if okv {
				job.OK.Add(1)
			} else {
				job.Failed.Add(1)
				job.addErrorSample(errMsg)
			}
			job.Done.Add(1)
		})
		job.markFinished(map[string]any{
			"msg":          res["msg"],
			"credit_added": res["credit_added"],
		})
	}()
	return job
}
