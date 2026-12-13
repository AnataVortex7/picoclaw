package persona

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sipeed/picoclaw/pkg/logger"
)

// nextDailyRun returns the next instant at which hour:00 (in the configured UTC
// offset) occurs strictly after now.
func nextDailyRun(now time.Time, s Settings) time.Time {
	off := time.Duration(s.LearnUTCOffsetMin) * time.Minute
	local := now.UTC().Add(off)
	run := time.Date(local.Year(), local.Month(), local.Day(), s.LearnHour, 0, 0, 0, time.UTC)
	if !run.After(local) {
		run = run.Add(24 * time.Hour)
	}
	return run.Add(-off)
}

// StartDaily schedules the daily profile update. Safe to call repeatedly.
func (e *Engine) StartDaily() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.dailyTimer != nil {
		e.dailyTimer.Stop()
	}
	s := e.settings.Get()
	wait := nextDailyRun(e.clock.Now(), s).Sub(e.clock.Now())
	// Free/sleeping hosts may miss the nightly slot: if the last run is more than
	// a day old, catch up a few minutes after (re)start.
	if s.LearnDaily != "off" && s.LearnConsent && !e.catchUpDone {
		e.catchUpDone = true
		if e.st.LastLearnAt.IsZero() || e.clock.Now().Sub(e.st.LastLearnAt) > 26*time.Hour {
			wait = 3 * time.Minute
		}
	}
	e.dailyTimer = e.clock.AfterFunc(wait, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		e.DailyRun(ctx)
		e.StartDaily() // schedule the next slot (settings may have changed)
	})
}

// LearnedNotes returns the current learned style notes.
func (e *Engine) LearnedNotes() string { return ReadLearned(e.dir) }

// DailyRun performs one daily update now (also used by tests).
func (e *Engine) DailyRun(ctx context.Context) string {
	s := e.settings.Get()
	if s.LearnDaily == "off" || !s.LearnConsent {
		return "disabled"
	}
	e.mu.Lock()
	lastAt := e.st.LastLearnAt
	e.mu.Unlock()
	startedAt := e.clock.Now()
	fresh := e.samplesSince(lastAt)
	if fresh < s.LearnMinNew {
		logger.InfoCF("persona", "daily learn skipped: not enough new messages", map[string]any{"new": fresh})
		return "skipped"
	}
	draft, err := e.LearnNow(ctx)
	if err != nil {
		e.notifyLearn(ctx, s, "Daily profile update failed: "+err.Error())
		return "error"
	}
	e.mu.Lock()
	e.st.LastLearnAt = startedAt // messages written while the model was thinking count for tomorrow
	e.persistStateLocked()
	e.mu.Unlock()

	if s.LearnDaily != "apply" {
		e.notifyLearn(ctx, s, "Daily PROFILE.md draft from "+fmt.Sprint(fresh)+" new messages (NOT active):\n\n"+
			truncateKeep(draft, 1500)+"\n\nApprove: /persona learn apply")
		return "proposed"
	}
	// Auto-apply, with sanity checks. A suspicious draft is only proposed.
	name, path := e.learnTarget()
	label := filepath.Base(path)
	curData, _ := os.ReadFile(path)
	cur := strings.TrimSpace(string(curData))
	minLen := 80
	if name == "learned" {
		minLen = 30
	}
	switch {
	case len(strings.TrimSpace(draft)) < minLen || (name == "profile" && !strings.Contains(draft, "## ")):
		e.notifyLearn(ctx, s, "Daily update: the draft looked incomplete, so I did NOT change "+label+". See it with /persona learn show")
		return "rejected"
	case name == "profile" && cur != "" && len(draft)*100 < len(cur)*30:
		e.notifyLearn(ctx, s, "Daily update: the new draft is much shorter than your profile, so I did NOT apply it. See it with /persona learn show, apply with /persona learn apply")
		return "rejected"
	}
	if err := e.ApplyProposal(); err != nil {
		e.notifyLearn(ctx, s, "Daily update could not be applied: "+err.Error())
		return "error"
	}
	e.notifyLearn(ctx, s, label+" updated automatically from "+fmt.Sprint(fresh)+" new messages.\n"+
		"See: /persona learn notes   Undo: /persona learn undo")
	return "applied"
}

func truncateKeep(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "\n...(cut; /persona learn show for all)"
}

func (e *Engine) notifyLearn(ctx context.Context, s Settings, text string) {
	ch, chat := s.LearnNotifyChannel, s.LearnNotifyChatID
	if ch == "" || chat == "" {
		ch, chat = s.NotifyChannel, s.NotifyChatID
	}
	e.mu.Lock()
	n := e.notifier
	e.mu.Unlock()
	if n == nil || ch == "" || chat == "" {
		logger.InfoCF("persona", "daily learn result (no notify target set)", map[string]any{"result": truncate(text, 80)})
		return
	}
	if err := n(ctx, ch, chat, text); err != nil {
		logger.WarnCF("persona", "learn notification failed", map[string]any{"error": err.Error()})
	}
}

// LearnStatus describes consent, daily mode and counters.
func (e *Engine) LearnStatus() string {
	s := e.settings.Get()
	e.mu.Lock()
	last := e.st.LastLearnAt
	e.mu.Unlock()
	var b strings.Builder
	fmt.Fprintf(&b, "Learning: %v, daily mode: %s at %02d:00 (UTC%+d:%02d)\n", s.LearnConsent, s.LearnDaily,
		s.LearnHour, s.LearnUTCOffsetMin/60, abs(s.LearnUTCOffsetMin%60))
	if s.LearnTarget == "profile" {
		b.WriteString("Updates: PROFILE.md itself (learn_target=profile)\n")
	} else {
		b.WriteString("Updates: PROFILE.learned.md style notes only; your hand-written PROFILE.md is never rewritten\n")
	}
	fmt.Fprintf(&b, "Learned from: my WhatsApp messages + my messages to the bot on: %s\n", strings.Join(s.LearnChannels, ", "))
	fmt.Fprintf(&b, "Samples stored: %d (new since last update: %d, need %d)\n", e.SampleCount(), e.samplesSince(last), s.LearnMinNew)
	if !last.IsZero() {
		fmt.Fprintf(&b, "Last update: %s\n", last.UTC().Format("2006-01-02 15:04 UTC"))
	}
	if _, err := os.Stat(e.ProposalPath()); err == nil {
		b.WriteString("A draft is waiting: /persona learn show | apply\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}
