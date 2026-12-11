package persona

import (
	"context"
	"strings"
	"testing"
	"time"
)

func humanHarness(t *testing.T, rnd float64) *harness {
	h := newHarness(t, func(s *Settings) {
		s.DelaySeconds = 60
		s.DebounceMinSec, s.DebounceMaxSec = 6, 10
		s.ReplyDelayMinSec, s.ReplyDelayMaxSec = 5, 15
		s.CooldownSeconds = 0
	})
	h.e.rnd = func() float64 { return rnd }
	return h
}

func TestDebounceWaitsForTheSenderToGoQuietThenRepliesOnce(t *testing.T) {
	h := humanHarness(t, 0.5) // debounce = 8 s, reply delay = 10 s
	var llmAt time.Time
	h.e.SetResponder(responderFunc(func(_ context.Context, r ReplyRequest) (string, error) {
		llmAt = h.clk.Now()
		h.tr.mu.Lock()
		h.tr.log = append(h.tr.log, "llm")
		h.tr.mu.Unlock()
		h.llm.last = r
		return "Ho, bar aahe", nil
	}))
	start := h.clk.Now()
	h.e.HandleStranger(in("m1", "Namaskar"))
	h.clk.Advance(56 * time.Second)
	h.e.HandleStranger(in("m2", "kase aahat"))
	h.clk.Advance(2 * time.Second)
	h.e.HandleStranger(in("m3", "ek kam hota"))
	h.clk.Advance(1 * time.Second)
	h.e.HandleStranger(in("m4", "free aahat ka"))
	lastMsg := h.clk.Now()
	// the 60 s timer fires 2 s later: only 2 s of quiet -> must keep waiting
	h.clk.Advance(5 * time.Second)
	if !llmAt.IsZero() {
		t.Fatal("replied while the sender was still writing")
	}
	h.clk.Advance(10 * time.Second)
	if llmAt.IsZero() {
		t.Fatal("never replied")
	}
	if llmAt.Sub(lastMsg) < 6*time.Second {
		t.Fatalf("replied only %v after the last message (need a 6-10 s quiet period)", llmAt.Sub(lastMsg))
	}
	_ = start
	for _, w := range []string{"Namaskar", "kase aahat", "ek kam hota", "free aahat ka"} {
		if !strings.Contains(h.llm.last.Text, w) {
			t.Fatalf("batch lost %q: %q", w, h.llm.last.Text)
		}
	}
	if h.tr.count() != 1 {
		t.Fatalf("expected ONE reply for 4 messages, got %d", h.tr.count())
	}
}

func TestDebounceNeverExceedsTheHardCap(t *testing.T) {
	h := humanHarness(t, 0.5)
	start := h.clk.Now()
	h.e.HandleStranger(in("m0", "start"))
	// the sender keeps writing every 3 s for ever
	for i := 1; i < 200 && h.tr.count() == 0; i++ {
		h.clk.Advance(3 * time.Second)
		h.e.HandleStranger(in("m"+strings.Repeat("x", i), "still typing"))
	}
	if h.tr.count() == 0 {
		t.Fatal("never replied: debounce waited for ever")
	}
	if el := h.clk.Now().Sub(start); el > 2*60*time.Second+40*time.Second {
		t.Fatalf("replied after %v: hard cap (2x delay) not respected", el)
	}
}

func TestReplyIsNeverInstantAndTypingComesFirst(t *testing.T) {
	for _, rnd := range []float64{0, 0.5, 0.999} {
		h := humanHarness(t, rnd)
		h.e.SetResponder(responderFunc(func(_ context.Context, r ReplyRequest) (string, error) {
			h.tr.mu.Lock()
			h.tr.log = append(h.tr.log, "llm")
			h.tr.mu.Unlock()
			return "Ho, bar aahe", nil
		}))
		h.e.HandleStranger(in("m1", "Hi"))
		h.clk.Advance(75 * time.Second)
		if h.tr.count() != 1 {
			t.Fatalf("rnd=%v: no reply", rnd)
		}
		log := strings.Join(h.tr.log, ",")
		if !strings.HasPrefix(log, "typing_on,llm,") || !strings.HasSuffix(log, ",send") {
			t.Fatalf("rnd=%v: order %q (typing must start before the model runs and before sending)", rnd, log)
		}
		var total time.Duration
		for _, d := range h.sleeps {
			total += d
		}
		if total < 5*time.Second || total > 15*time.Second+time.Second {
			t.Fatalf("rnd=%v: typing/wait before sending was %v, want 5-15 s", rnd, total)
		}
	}
}

func TestSecondMessageOfAReplyGetsItsOwnTypingPause(t *testing.T) {
	h := humanHarness(t, 0.5)
	h.llm.reply = "Kahi nahi, thoda study || Tumhi sanga, kay chalay?"
	h.e.HandleStranger(in("m1", "Hi"))
	h.clk.Advance(75 * time.Second)
	if h.tr.count() != 2 {
		t.Fatalf("sent %d", h.tr.count())
	}
	if n := strings.Count(strings.Join(h.tr.log, ","), "typing_on"); n < 3 {
		t.Fatalf("typing must be shown before each message (typing_on x%d)", n)
	}
}

func TestSelfChatIsNeverAStrangerAndNeverPausesAnything(t *testing.T) {
	h := newHarness(t, func(s *Settings) { s.LearnConsent = true })
	self := in("s1", "mala udya 6 la uthav")
	self.IsSelf = true
	if d := h.e.HandleStranger(self); d != DecSelf {
		t.Fatalf("self chat treated as stranger: %s", d)
	}
	base := h.e.SampleCount()
	h.e.HandleOwn(OwnEvent{Channel: "whatsapp", ChatID: "919876543210@s.whatsapp.net", Message: "o1", Text: "remind me tomorrow", IsDirect: true, IsSelf: true})
	if h.e.SampleCount() != base+1 {
		t.Fatal("own self-chat message should still teach my tone")
	}
	// no pause was created for the self chat key
	if d := h.e.HandleStranger(in("m1", "hello")); d != DecQueued {
		t.Fatalf("self-chat message paused a chat: %s", d)
	}
}

func TestSettingsDebounceReplyDelayAndGroups(t *testing.T) {
	dir := t.TempDir()
	st, _ := NewSettingsStore(dir, func(string) string { return "" })
	d := DefaultSettings()
	if d.DebounceMinSec != 6 || d.DebounceMaxSec != 10 || d.ReplyDelayMinSec != 5 || d.ReplyDelayMaxSec != 15 || d.IgnoreGroups {
		t.Fatalf("defaults: %+v", d)
	}
	if _, _, err := st.SetField("debounce", "4-7"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetField("reply_delay", "8"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetField("ignore_groups", "on"); err != nil {
		t.Fatal(err)
	}
	g := st.Get()
	if g.DebounceMinSec != 4 || g.DebounceMaxSec != 7 || g.ReplyDelayMinSec != 8 || g.ReplyDelayMaxSec != 8 || !g.IgnoreGroups {
		t.Fatalf("%+v", g)
	}
	for _, bad := range []string{"10-5", "abc", "-3", ""} {
		if _, _, err := st.SetField("debounce", bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	h := newHarness(t, func(s *Settings) { s.IgnoreGroups = true })
	SetForTest(h.e)
	t.Cleanup(func() { SetForTest(nil) })
	if !IgnoreGroups() {
		t.Fatal("IgnoreGroups() not reflecting the setting")
	}
	SetForTest(nil)
	if IgnoreGroups() {
		t.Fatal("must be false when the feature is not initialised")
	}
}
