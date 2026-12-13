package main

import (
	"sync"
	"time"
)

type liveSecondBucket struct {
	sec    int64
	reqs   int64
	tokens int64
}

// liveUsageTracker tracks completed requests and tokens across a 60-second
// sliding window in O(1) time per request (v2.6.0 RPM / TPM / active_chats).
type liveUsageTracker struct {
	mu      sync.Mutex
	buckets [60]liveSecondBucket
	nowSec  func() int64
}

func newLiveUsageTracker() *liveUsageTracker {
	return &liveUsageTracker{
		nowSec: func() int64 { return time.Now().Unix() },
	}
}

// Record increments the current 1-second slot with one completed request and its token count.
func (t *liveUsageTracker) Record(tokens int64) {
	if t == nil {
		return
	}
	t.mu.Lock()
	now := t.nowSec()
	idx := int(((now % 60) + 60) % 60)
	if t.buckets[idx].sec != now {
		t.buckets[idx] = liveSecondBucket{sec: now}
	}
	t.buckets[idx].reqs++
	if tokens > 0 {
		t.buckets[idx].tokens += tokens
	}
	t.mu.Unlock()
}

// Snapshot returns current RPM, TPM, active chat concurrency, and chat limit.
func (t *liveUsageTracker) Snapshot(activeChats int64, chatLimit int) map[string]any {
	var rpm, tpm int64
	if t != nil {
		t.mu.Lock()
		now := t.nowSec()
		for _, b := range t.buckets {
			if b.sec > 0 && now-b.sec >= 0 && now-b.sec < 60 {
				rpm += b.reqs
				tpm += b.tokens
			}
		}
		t.mu.Unlock()
	}
	return map[string]any{
		"rpm":          rpm,
		"tpm":          tpm,
		"active_chats": activeChats,
		"chat_limit":   chatLimit,
	}
}
