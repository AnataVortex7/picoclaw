package persona

import (
	"context"
	"strings"
	"testing"
	"time"
)

func learnHarness(t *testing.T, mode string) *harness { return learnHarnessTarget(t, mode, "profile") }

func learnHarnessTarget(t *testing.T, mode, target string) *harness {
	h := newHarness(t, func(s *Settings) {
		s.LearnTarget = target
		s.LearnConsent = true
		s.LearnDaily = mode
		s.LearnMinNew = 3
		s.NotifyChannel, s.NotifyChatID = "telegram", "42"
	})
	h.e.SetDrafter(drafterFunc(func(string, string) (string, error) {
		return "## Tone\nRelaxed, short.\n## Language\nMarathi + English in Roman letters.\n## Style\nNo emojis.", nil
	}))
	// 8 older messages already learned from in an earlier run
	for i := 0; i < 8; i++ {
		h.e.RecordOwnerInput("telegram", "old message number "+strings.Repeat("o", i+1))
	}
	h.clk.Advance(time.Minute)
	h.e.mu.Lock()
	h.e.st.LastLearnAt = h.clk.Now() // everything before this was already learned from
	h.e.mu.Unlock()
	h.clk.Advance(time.Minute)
	return h
}

func feed(h *harness, n int) {
	for i := 0; i < n; i++ {
		h.clk.Advance(time.Second)
		h.e.RecordOwnerInput("telegram", "bhai udya bhetu "+strings.Repeat("x", i))
	}
}

func TestNextDailyRunUsesOffset(t *testing.T) {
	s := DefaultSettings() // 04:00 IST = 22:30 UTC previous day
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	got := nextDailyRun(now, s)
	want := time.Date(2026, 12, 9, 22, 30, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	// already past today's slot -> tomorrow
	got = nextDailyRun(time.Date(2026, 12, 9, 23, 0, 0, 0, time.UTC), s)
	if !got.Equal(want.Add(24 * time.Hour)) {
		t.Fatalf("got %v", got)
	}
}

func TestDailyApplyUpdatesProfileAndCanUndo(t *testing.T) {
	h := learnHarness(t, "apply")
	_ = writeFileAtomic(ProfilePath(h.dir), []byte("## Tone\nOld tone profile that is reasonably long to pass the size sanity check.\n"), 0o600)
	feed(h, 5)
	if got := h.e.DailyRun(context.Background()); got != "applied" {
		t.Fatalf("got %s", got)
	}
	if !strings.Contains(ReadProfile(h.dir), "Marathi + English") {
		t.Fatal("profile not updated")
	}
	if len(h.nt) == 0 || !strings.Contains(h.nt[len(h.nt)-1], "updated automatically") {
		t.Fatalf("owner not told: %v", h.nt)
	}
	if err := h.e.UndoProfile(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ReadProfile(h.dir), "Old tone profile") {
		t.Fatal("undo did not restore the previous profile")
	}
}

func TestDailyProposeDoesNotTouchProfile(t *testing.T) {
	h := learnHarness(t, "propose")
	feed(h, 5)
	if got := h.e.DailyRun(context.Background()); got != "proposed" {
		t.Fatalf("got %s", got)
	}
	if ReadProfile(h.dir) != "" {
		t.Fatal("propose mode changed PROFILE.md")
	}
}

func TestDailySkipsWithFewNewMessagesAndWithoutConsent(t *testing.T) {
	h := learnHarness(t, "apply")
	feed(h, 2)
	if got := h.e.DailyRun(context.Background()); got != "skipped" {
		t.Fatalf("got %s", got)
	}
	feed(h, 3)
	if got := h.e.DailyRun(context.Background()); got != "applied" {
		t.Fatalf("got %s", got)
	}
	// nothing new since the last run
	if got := h.e.DailyRun(context.Background()); got != "skipped" {
		t.Fatalf("second run: %s", got)
	}
	_ = h.e.Settings().Update(func(s *Settings) { s.LearnConsent = false })
	if got := h.e.DailyRun(context.Background()); got != "disabled" {
		t.Fatalf("got %s", got)
	}
}

func TestDailyRejectsSuspiciousDrafts(t *testing.T) {
	h := learnHarness(t, "apply")
	_ = writeFileAtomic(ProfilePath(h.dir), []byte("## Tone\n"+strings.Repeat("existing profile text. ", 40)), 0o600)
	h.e.SetDrafter(drafterFunc(func(string, string) (string, error) {
		return "## Tone\nshort but long enough to pass the minimum length check of eighty chars ok", nil
	}))
	feed(h, 5)
	if got := h.e.DailyRun(context.Background()); got != "rejected" {
		t.Fatalf("a draft far shorter than the profile must not auto-apply: %s", got)
	}
	if !strings.Contains(ReadProfile(h.dir), "existing profile text") {
		t.Fatal("profile was overwritten")
	}
	h2 := learnHarness(t, "apply")
	h2.e.SetDrafter(drafterFunc(func(string, string) (string, error) {
		return "## Tone\napi_key = abcdefgh12345678 and more text to be long enough for sure sure", nil
	}))
	feed(h2, 5)
	if got := h2.e.DailyRun(context.Background()); got == "applied" {
		t.Fatal("secret-looking draft was applied")
	}
}

func TestDailyTimerRunsOnSchedule(t *testing.T) {
	h := learnHarness(t, "apply")
	feed(h, 5)
	h.e.StartDaily()              // learnHarness already marks a recent run: no catch-up, wait for the nightly slot
	h.clk.Advance(12 * time.Hour) // clock starts 10:00 UTC; the run is at 22:30 UTC
	if ReadProfile(h.dir) != "" {
		t.Fatal("ran too early")
	}
	h.clk.Advance(1 * time.Hour)
	if !strings.Contains(ReadProfile(h.dir), "Relaxed") {
		t.Fatal("daily timer did not update the profile")
	}
	if h.clk.Pending() == 0 {
		t.Fatal("next day not scheduled")
	}
}

func TestOwnerInputSourcesAndBotEchoNotLearned(t *testing.T) {
	h := learnHarness(t, "apply")
	base := h.e.SampleCount()
	h.e.RecordOwnerInput("discord", "should not be learned")
	h.e.RecordOwnerInput("telegram", "/persona status")
	h.e.RecordOwnerInput("telegram", "my key sk-abcdefghijklmnopqrstuvwx")
	h.e.RecordOwnerInput("telegram", "real message from me")
	if n := h.e.SampleCount() - base; n != 1 {
		t.Fatalf("samples=%d", n)
	}
	// the bot's own message (any channel feature) must not become an owner sample
	MarkBotSent("X1") // no global engine in this harness: must be a no-op, not a panic
	SetForTest(h.e)
	t.Cleanup(func() { SetForTest(nil) })
	MarkBotSent("BOT-ID-1")
	h.e.HandleOwn(OwnEvent{Channel: "whatsapp", ChatID: "919876543210@s.whatsapp.net", Message: "BOT-ID-1", Text: "agent reply text", IsDirect: true})
	h.e.HandleOwn(OwnEvent{Channel: "whatsapp", ChatID: "919876543210@s.whatsapp.net", Message: "OWN-ID", Text: "typed by me", IsDirect: true})
	if n := h.e.SampleCount() - base; n != 2 {
		t.Fatalf("samples=%d (bot echo must not be learned)", n)
	}
}
