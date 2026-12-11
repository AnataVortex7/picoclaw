package persona

import (
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"
)

type replyRec struct {
	Key  string    `json:"key"`
	At   time.Time `json:"at"`
	Hash string    `json:"hash"`
}

// Limits enforces per-sender / global caps, cooldown, duplicate-text guard and
// a circuit breaker. All time comes from the injected Clock.
type Limits struct {
	mu        sync.Mutex
	clock     Clock
	log       []replyRec // replies in the last 24h (persisted by the engine)
	fails     int
	openUntil time.Time
}

// NewLimits creates limits seeded with a persisted reply log.
func NewLimits(c Clock, log []replyRec) *Limits {
	l := &Limits{clock: c, log: append([]replyRec(nil), log...)}
	l.pruneLocked()
	return l
}

func (l *Limits) pruneLocked() {
	cut := l.clock.Now().Add(-24 * time.Hour)
	out := l.log[:0]
	for _, r := range l.log {
		if r.At.After(cut) {
			out = append(out, r)
		}
	}
	l.log = out
	if len(l.log) > 2000 {
		l.log = l.log[len(l.log)-2000:]
	}
}

// Snapshot returns the log for persistence.
func (l *Limits) Snapshot() []replyRec {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pruneLocked()
	return append([]replyRec(nil), l.log...)
}

// Verdict is the result of an Allow check.
type Verdict struct {
	OK     bool
	Reason string
	// RetryAfter > 0 means "not now, try again later" (cooldown/breaker);
	// 0 with !OK means "drop".
	RetryAfter time.Duration
}

// Allow decides whether the AI may answer this sender now.
func (l *Limits) Allow(key string, s Settings) Verdict {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clock.Now()
	l.pruneLocked()
	if now.Before(l.openUntil) {
		return Verdict{Reason: "circuit_breaker_open", RetryAfter: l.openUntil.Sub(now)}
	}
	var hourSender, daySender, hourAll, dayAll int
	var last time.Time
	for _, r := range l.log {
		age := now.Sub(r.At)
		dayAll++
		if age < time.Hour {
			hourAll++
		}
		if r.Key == key {
			daySender++
			if age < time.Hour {
				hourSender++
			}
			if r.At.After(last) {
				last = r.At
			}
		}
	}
	if cd := time.Duration(s.CooldownSeconds) * time.Second; !last.IsZero() && now.Sub(last) < cd {
		return Verdict{Reason: "cooldown", RetryAfter: cd - now.Sub(last)}
	}
	switch {
	case hourSender >= s.PerSenderPerHour:
		return Verdict{Reason: "per_sender_hour"}
	case daySender >= s.PerSenderPerDay:
		return Verdict{Reason: "per_sender_day"}
	case hourAll >= s.GlobalPerHour:
		return Verdict{Reason: "global_hour"}
	case dayAll >= s.GlobalPerDay:
		return Verdict{Reason: "global_day"}
	}
	return Verdict{OK: true}
}

// TextHash fingerprints a reply for the duplicate guard.
func TextHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:8])
}

// DuplicateToOthers reports whether the same text was already sent to 2+ other
// senders in the last hour (looks like spam to WhatsApp).
func (l *Limits) DuplicateToOthers(key, hash string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clock.Now()
	others := map[string]struct{}{}
	for _, r := range l.log {
		if r.Hash == hash && r.Key != key && now.Sub(r.At) < time.Hour {
			others[r.Key] = struct{}{}
		}
	}
	return len(others) >= 2
}

// RecordReply logs a sent reply and closes the failure streak.
func (l *Limits) RecordReply(key, hash string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.log = append(l.log, replyRec{Key: key, At: l.clock.Now(), Hash: hash})
	l.fails = 0
}

// RecordSuccess resets the failure streak (e.g. after a good LLM call).
func (l *Limits) RecordSuccess() {
	l.mu.Lock()
	l.fails = 0
	l.mu.Unlock()
}

// RecordFailure counts an LLM/send error; opens the breaker at the threshold.
func (l *Limits) RecordFailure(s Settings) (opened bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fails++
	if l.fails >= s.BreakerFailures {
		l.openUntil = l.clock.Now().Add(time.Duration(s.BreakerPauseMin) * time.Minute)
		l.fails = 0
		return true
	}
	return false
}

// BreakerOpenUntil returns when the breaker closes (zero when closed).
func (l *Limits) BreakerOpenUntil() time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.clock.Now().Before(l.openUntil) {
		return l.openUntil
	}
	return time.Time{}
}

// Counts returns replies in the last hour and day (for /persona status).
func (l *Limits) Counts() (hour, day int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clock.Now()
	l.pruneLocked()
	for _, r := range l.log {
		day++
		if now.Sub(r.At) < time.Hour {
			hour++
		}
	}
	return hour, day
}
