package account

import (
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultExpiringWindowDays = 7.0
	expiringFadeHours         = 24.0 // smooth fade-in buffer above window
	expiringShareWindowSec    = 60.0 // rolling 60s share window
	defaultExpiringShareCap   = 0.70 // cap single expiring account to 70% of 60s picks
	expiringShareMinPicks     = 4    // enforce share cap once >= 4 picks occurred in 60s
	expiringMinCredits        = 1.0  // ignore dust packages (< 1 credit)
)

var shanghaiLoc = func() *time.Location {
	if loc, err := time.LoadLocation("Asia/Shanghai"); err == nil {
		return loc
	}
	return time.FixedZone("CST", 8*3600)
}()

// ExpiringTracker tracks recent picks in a rolling 60s window so a single
// about-to-expire account does not absorb 100% of traffic and trip 429 (v2.3.5).
type ExpiringTracker struct {
	mu          sync.Mutex
	windowPicks []expPick
	counts      map[string]int
}

type expPick struct {
	at  float64
	uid string
}

func (t *ExpiringTracker) record(uid string, now float64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked(now)
	if t.counts == nil {
		t.counts = make(map[string]int)
	}
	t.windowPicks = append(t.windowPicks, expPick{at: now, uid: uid})
	t.counts[uid]++
}

func (t *ExpiringTracker) overShareCap(uid string, now, shareCap float64) bool {
	if shareCap <= 0 || shareCap >= 1.0 {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked(now)
	total := len(t.windowPicks)
	if total < expiringShareMinPicks {
		return false
	}
	mine := t.counts[uid]
	return float64(mine)/float64(total) >= shareCap
}

func (t *ExpiringTracker) pruneLocked(now float64) {
	cutoff := now - expiringShareWindowSec
	keep := 0
	for keep < len(t.windowPicks) && t.windowPicks[keep].at < cutoff {
		u := t.windowPicks[keep].uid
		if t.counts != nil {
			if c := t.counts[u] - 1; c <= 0 {
				delete(t.counts, u)
			} else {
				t.counts[u] = c
			}
		}
		keep++
	}
	if keep > 0 {
		t.windowPicks = append(t.windowPicks[:0], t.windowPicks[keep:]...)
	}
}

func parseExpiringEnvFloat(name string, def float64) float64 {
	v, ok := parseExpiringEnvFloatOpt(name)
	if !ok {
		return def
	}
	return v
}

func parseExpiringEnvFloatOpt(name string) (float64, bool) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

func expiringPriorityEnvOverride() (bool, bool) {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv("WB_EXPIRING_PRIORITY")))
	if raw == "" {
		return true, false
	}
	if raw == "0" || raw == "false" || raw == "off" || raw == "no" {
		return false, true
	}
	return true, true
}

func expiringPriorityEnabled() bool {
	v, _ := expiringPriorityEnvOverride()
	return v
}

// ExpiringSeconds returns the real-time remaining seconds until the account's
// earliest non-empty expiring credit package expires, computed directly from
// live expire_time / cycle_end_time / expire_iso (never trusting stale days_left).
// Returns (0, false) when the account has no expiring package with remaining credits.
func (a *Account) ExpiringSeconds(now float64) (float64, bool) {
	a.mu.RLock()
	raw := a.creditsRaw
	realm := a.Realm
	a.mu.RUnlock()
	if raw == nil {
		return 0, false
	}

	var bestSec float64
	found := false

	considerPkg := func(pkg map[string]any) {
		if pkg == nil {
			return
		}
		if noExp, _ := pkg["no_expiry"].(bool); noExp {
			return
		}
		if isExp, _ := pkg["is_expired"].(bool); isExp {
			return
		}
		if remain := floatField(pkg, "remain"); remain < expiringMinCredits {
			return
		}
		expAt := extractExpireEpoch(pkg, realm)
		if expAt <= 0 {
			return
		}
		rem := expAt - now
		if rem <= 0 {
			return
		}
		if !found || rem < bestSec {
			bestSec = rem
			found = true
		}
	}

	if pkgs, ok := raw["packages"].([]any); ok && len(pkgs) > 0 {
		for _, item := range pkgs {
			if m, ok := item.(map[string]any); ok {
				considerPkg(m)
			}
		}
	}
	if !found {
		if earliest, ok := raw["earliest_expiring"].(map[string]any); ok {
			considerPkg(earliest)
		}
	}
	return bestSec, found
}

func extractExpireEpoch(pkg map[string]any, realm string) float64 {
	// 1. Numeric Unix epoch (seconds or milliseconds).
	for _, k := range []string{
		"expire_at", "expireAt", "expire_time", "expireTime",
		"expires_at", "expiresAt", "cycle_end_time", "cycleEndTime",
	} {
		if v := floatField(pkg, k); v > 0 {
			if v > 1e12 {
				v /= 1000.0
			}
			if v > 1e9 {
				return v
			}
		}
	}
	// 2. Date/time string fields (live CN billing uses "expire_time" / "cycle_end_time" in CST).
	loc := shanghaiLoc
	if strings.EqualFold(strings.TrimSpace(realm), "intl") {
		loc = time.UTC
	}
	for _, k := range []string{
		"expire_time", "expireTime", "cycle_end_time", "cycleEndTime",
		"expire_iso", "expireIso", "expire_date", "expireDate",
		"expire_at", "expireAt", "expires_at", "expiresAt",
	} {
		s := strings.TrimSpace(strField(pkg, k))
		if s == "" {
			continue
		}
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
			if t, err := time.Parse(layout, s); err == nil {
				return float64(t.Unix())
			}
		}
		for _, layout := range []string{
			"2006-01-02 15:04:05",
			"2006-01-02T15:04:05",
			"2006-01-02",
		} {
			if t, err := time.ParseInLocation(layout, s, loc); err == nil {
				return float64(t.Unix())
			}
		}
	}
	return 0
}

// ExpiringBoostWeight computes an automatic priority weight (2..8) when an
// account's credits expire within windowDays (with a 24h smooth fade-in buffer,
// matching v2.3.5). Returns 0 when not within the expiring window.
func (a *Account) ExpiringBoostWeight(now float64) int {
	if !expiringPriorityEnabled() {
		return 0
	}
	winDays := parseExpiringEnvFloat("WB_EXPIRING_WINDOW_DAYS", defaultExpiringWindowDays)
	return a.ExpiringBoostWeightWithWindow(now, winDays)
}

// ExpiringBoostWeightWithWindow computes the expiring priority weight using an
// explicit windowDays threshold (used by Pool when wired to settings.json).
func (a *Account) ExpiringBoostWeightWithWindow(now, winDays float64) int {
	if winDays <= 0 {
		return 0
	}
	remSec, ok := a.ExpiringSeconds(now)
	if !ok {
		return 0
	}
	remHours := remSec / 3600.0
	winHours := winDays * 24.0
	if remHours > winHours+expiringFadeHours {
		return 0
	}
	// Smooth urgency boost: 2..8 inside window, 2 inside fade-in buffer.
	if remHours > winHours {
		return 2
	}
	if remHours <= 12 {
		return 8
	}
	if remHours <= 24 {
		return 6
	}
	if remHours <= 72 {
		return 4
	}
	return 3
}
