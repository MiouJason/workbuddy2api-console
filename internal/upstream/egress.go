package upstream

import (
	"math"
	"math/rand/v2"
	"sync"
	"time"
)

const (
	EgressBackoffBase = 1 * time.Second
	EgressBackoffMax  = 15 * time.Second
	EgressStreakReset = 60 * time.Second
	EgressJitterLow   = 0.75
	EgressJitterHigh  = 1.25
)

type egressState struct {
	streak  int
	lastHit time.Time
}

// EgressTracker tracks transient transport failures per egress exit (matching
// wb_egress.py) so link jitter triggers short second-scale backoff instead of
// tripping 30-minute per-account circuit breakers.
type EgressTracker struct {
	mu         sync.Mutex
	state      map[string]*egressState
	nowFunc    func() time.Time
	jitterFunc func(time.Duration) time.Duration
}

// NewEgressTracker creates an EgressTracker with wb_egress.py defaults.
func NewEgressTracker() *EgressTracker {
	return &EgressTracker{
		state: make(map[string]*egressState),
	}
}

func (t *EgressTracker) now() time.Time {
	if t.nowFunc != nil {
		return t.nowFunc()
	}
	return time.Now()
}

func (t *EgressTracker) applyJitter(d time.Duration) time.Duration {
	if t.jitterFunc != nil {
		return t.jitterFunc(d)
	}
	factor := EgressJitterLow + rand.Float64()*(EgressJitterHigh-EgressJitterLow)
	return time.Duration(float64(d) * factor)
}

// TransientBackoff computes the unjittered backoff for a given consecutive
// transient failure streak (1s -> 2s -> 4s -> 8s -> 15s max).
func TransientBackoff(streak int) time.Duration {
	step := streak - 1
	if step < 0 {
		step = 0
	}
	if step > 20 {
		step = 20
	}
	secs := EgressBackoffBase.Seconds() * math.Exp2(float64(step))
	if secs > EgressBackoffMax.Seconds() {
		secs = EgressBackoffMax.Seconds()
	}
	return time.Duration(secs * float64(time.Second))
}

// NoteTransient records one transient failure for key and returns the jittered
// backoff duration (0.75x - 1.25x of TransientBackoff).
func (t *EgressTracker) NoteTransient(key string) time.Duration {
	now := t.now()
	t.mu.Lock()
	if len(t.state) >= 64 {
		for k, s := range t.state {
			if s == nil || now.Sub(s.lastHit) > EgressStreakReset {
				delete(t.state, k)
			}
		}
	}
	st := t.state[key]
	if st == nil || now.Sub(st.lastHit) > EgressStreakReset {
		st = &egressState{}
		t.state[key] = st
	}
	st.streak++
	st.lastHit = now
	streak := st.streak
	t.mu.Unlock()

	return t.applyJitter(TransientBackoff(streak))
}

// NoteSuccess clears the transient failure streak for key.
func (t *EgressTracker) NoteSuccess(key string) {
	t.mu.Lock()
	delete(t.state, key)
	t.mu.Unlock()
}

// Streak returns the active transient failure streak for key (0 if expired or absent).
func (t *EgressTracker) Streak(key string) int {
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.state[key]
	if st == nil || now.Sub(st.lastHit) > EgressStreakReset {
		return 0
	}
	return st.streak
}

// Reset clears all tracked egress state.
func (t *EgressTracker) Reset() {
	t.mu.Lock()
	clear(t.state)
	t.mu.Unlock()
}
