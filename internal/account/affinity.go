package account

import (
	"sync"
	"time"
)

const (
	DefaultAffinityTTL        = 7200 * time.Second
	DefaultAffinityMaxEntries = 5000
	DefaultAffinityHistory    = 3
)

type affinityEntry struct {
	uid     string
	expires time.Time
}

// SessionAffinity tracks which upstream account(s) recently served a
// conversation so subsequent turns prefer warm accounts (prompt cache reuse).
// Matches wb_accounts.SessionAffinity semantics.
type SessionAffinity struct {
	ttl        time.Duration
	maxEntries int
	history    int
	nowFunc    func() time.Time

	mu       sync.Mutex
	bindings map[string][]affinityEntry
}

// NewSessionAffinity creates a SessionAffinity with defaults matching wb_accounts.py
// (TTL 7200s, maxEntries 5000, history 3) when zero or negative values are passed.
func NewSessionAffinity(ttl time.Duration, maxEntries, history int) *SessionAffinity {
	if ttl <= 0 {
		ttl = DefaultAffinityTTL
	}
	if maxEntries <= 0 {
		maxEntries = DefaultAffinityMaxEntries
	}
	if history <= 0 {
		history = DefaultAffinityHistory
	}
	return &SessionAffinity{
		ttl:        ttl,
		maxEntries: maxEntries,
		history:    history,
		nowFunc:    time.Now,
		bindings:   make(map[string][]affinityEntry),
	}
}

func (s *SessionAffinity) now() time.Time {
	if s.nowFunc != nil {
		return s.nowFunc()
	}
	return time.Now()
}

// liveLocked returns unexpired entries for key, updating or deleting the map entry in place.
func (s *SessionAffinity) liveLocked(key string, now time.Time) []affinityEntry {
	entries := s.bindings[key]
	if len(entries) == 0 {
		return nil
	}
	live := entries[:0]
	for _, e := range entries {
		if e.expires.After(now) {
			live = append(live, e)
		}
	}
	if len(live) == 0 {
		delete(s.bindings, key)
		return nil
	}
	s.bindings[key] = live
	return live
}

// Get returns the most recently bound account UID for key (sliding its expiry),
// or "" if no unexpired binding exists.
func (s *SessionAffinity) Get(key string) string {
	if key == "" {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	live := s.liveLocked(key, now)
	if len(live) == 0 {
		return ""
	}
	live[0].expires = now.Add(s.ttl)
	return live[0].uid
}

// Recent returns all unexpired account UIDs for key, most recent first.
func (s *SessionAffinity) Recent(key string) []string {
	if key == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	live := s.liveLocked(key, s.now())
	if len(live) == 0 {
		return nil
	}
	out := make([]string, len(live))
	for i, e := range live {
		out[i] = e.uid
	}
	return out
}

// Bind makes uid the front entry for key, deduped and capped at history.
func (s *SessionAffinity) Bind(key, uid string) {
	if key == "" || uid == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	if len(s.bindings) >= s.maxEntries {
		for k, v := range s.bindings {
			if len(v) == 0 || !v[0].expires.After(now) {
				delete(s.bindings, k)
			}
		}
	}

	existing := s.bindings[key]
	next := make([]affinityEntry, 0, s.history)
	next = append(next, affinityEntry{uid: uid, expires: now.Add(s.ttl)})
	for _, e := range existing {
		if e.uid == uid {
			continue
		}
		if len(next) >= s.history {
			break
		}
		next = append(next, e)
	}
	s.bindings[key] = next
}

// Demote removes uid from key's history while preserving other warm accounts.
// If uid is "", drops the front entry.
func (s *SessionAffinity) Demote(key, uid string) {
	if key == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	entries := s.bindings[key]
	if len(entries) == 0 {
		return
	}
	var kept []affinityEntry
	if uid == "" {
		kept = entries[1:]
	} else {
		kept = make([]affinityEntry, 0, len(entries))
		for _, e := range entries {
			if e.uid != uid {
				kept = append(kept, e)
			}
		}
	}
	if len(kept) == 0 {
		delete(s.bindings, key)
	} else {
		s.bindings[key] = kept
	}
}

// Unbind removes all affinity history for key.
func (s *SessionAffinity) Unbind(key string) {
	if key == "" {
		return
	}
	s.mu.Lock()
	delete(s.bindings, key)
	s.mu.Unlock()
}
