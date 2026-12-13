package persona

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTypingIsSwitchedOffWhenAReplyIsDropped(t *testing.T) {
	h := newHarness(t, nil)
	h.llm.reply = "Ho, mi AI aahe" // blocked by the guard, no fallback
	h.e.HandleStranger(in("m1", "kon aahes?"))
	h.clk.Advance(241 * time.Second)
	if h.tr.count() != 0 {
		t.Fatal("blocked reply was sent")
	}
	h.tr.mu.Lock()
	defer h.tr.mu.Unlock()
	if h.tr.typingOn == 0 || h.tr.typingOff < h.tr.typingOn {
		t.Fatalf("typing left hanging: on=%d off=%d", h.tr.typingOn, h.tr.typingOff)
	}
}

func TestReplyWaitsForTheChannelAfterARestart(t *testing.T) {
	h := newHarness(t, nil)
	ready := false
	h.e.transport = func(string) Transport {
		if !ready {
			return nil
		}
		return h.tr
	}
	h.e.HandleStranger(in("m1", "hello"))
	h.clk.Advance(241 * time.Second) // fires, but WhatsApp is not connected yet
	if h.llm.calls != 0 {
		t.Fatal("called the model although nothing could be sent")
	}
	ready = true
	h.clk.Advance(30 * time.Second)
	if h.tr.count() != 1 {
		t.Fatalf("reply lost after the channel came up: %d", h.tr.count())
	}
	// ... and it gives up after max_age_minutes
	h2 := newHarness(t, nil)
	h2.e.transport = func(string) Transport { return nil }
	h2.e.HandleStranger(in("m1", "hello"))
	h2.clk.Advance(2 * time.Hour)
	if h2.clk.Pending() != 0 {
		t.Fatal("kept retrying for ever")
	}
}

func TestBotIdsSurviveARestart(t *testing.T) {
	h := newHarness(t, nil)
	h.e.HandleStranger(in("m1", "hello"))
	h.clk.Advance(241 * time.Second)
	if h.tr.count() != 1 {
		t.Fatal("no reply")
	}
	id := h.tr.ids[0]
	st, _ := NewSettingsStore(h.dir, func(string) string { return "" })
	ex, _ := LoadExclude(h.dir)
	e2 := NewEngine(Deps{Dir: h.dir, Clock: h.clk, Settings: st, Exclude: ex, Memory: NewContactMemory(h.dir),
		Transport: func(string) Transport { return h.tr }, Sleep: func(context.Context, time.Duration) {}})
	// the echo of the pre-restart reply arrives after the restart: still not the owner
	e2.HandleOwn(OwnEvent{Channel: "whatsapp", ChatID: "919876543210@s.whatsapp.net", Message: id, Text: "echo", IsDirect: true})
	if d := e2.HandleStranger(in("m2", "thanks")); d != DecQueued {
		t.Fatalf("echo after restart paused the chat: %s", d)
	}
}

func TestBrokenSettingsFileAtRuntimeKeepsTheRunningSettings(t *testing.T) {
	dir := t.TempDir()
	st, _ := NewSettingsStore(dir, func(string) string { return "" })
	_ = st.Update(func(s *Settings) { s.Enabled = true; s.Model = "lite" })
	_ = os.WriteFile(filepath.Join(dir, "settings.json"), []byte("{oops"), 0o600)
	if err := st.Reload(); err == nil {
		t.Fatal("no error for a broken file")
	}
	if g := st.Get(); !g.Enabled || g.Model != "lite" {
		t.Fatalf("a typo in settings.json switched the feature off or lost values: %+v", g)
	}
	// hand-edit of a valid file is picked up
	_ = os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"enabled":true,"model":"other"}`), 0o600)
	if err := st.Reload(); err != nil || st.Get().Model != "other" {
		t.Fatalf("hand edit not picked up: %v %+v", err, st.Get())
	}
	// same for exclude.json
	ex, _ := LoadExclude(dir)
	_, _ = ex.Add("9876543210")
	_ = os.WriteFile(filepath.Join(dir, "exclude.json"), []byte("{oops"), 0o600)
	if err := ex.Reload(); err == nil {
		t.Fatal("no error")
	}
	if n, _ := ex.List(); len(n) != 1 {
		t.Fatal("exclude list lost on a broken file")
	}
}

func TestDelayZeroIsAllowedAndOwnersNormalise(t *testing.T) {
	dir := t.TempDir()
	st, _ := NewSettingsStore(dir, func(string) string { return "" })
	if _, _, err := st.SetField("delay", "0"); err != nil {
		t.Fatal(err)
	}
	if st.Get().DelaySeconds != 0 {
		t.Fatalf("delay 0 turned into %d", st.Get().DelaySeconds)
	}
	if _, _, err := st.SetField("owners", "Telegram|111, whatsapp|919876543210"); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, func(s *Settings) { s.Owners = []string{"telegram|111"} })
	if !h.e.IsOwner("Telegram", " 111 ") || h.e.IsOwner("telegram", "222") || h.e.IsOwner("whatsapp", "111") || h.e.IsOwner("telegram", "") {
		t.Fatal("owner matching wrong")
	}
}

func TestSecretScannerHasNoFalsePositivesOnPlainNames(t *testing.T) {
	sc := NewSecretScanner()
	sc.CollectFromEnv([]string{"GIT_AUTHOR_NAME=Akshay Kumar Patil", "AUTHORITY=Government of India", "HOME=/home/user",
		"OPENAI_API_KEY=sk-realsecretvalue12345678", "TELEGRAM_BOT_TOKEN=123456789:AAHdqTcvCH1vGWJxfSeofSAs0K5PALDsaw9",
		"MY_AUTH_TOKEN=supersecretauthtoken99"})
	for _, ok := range []string{"Namaskar mi Akshay Kumar Patil", "Government of India chi job", "/home/user"} {
		if sc.Contains(ok) {
			t.Errorf("%q wrongly treated as a secret", ok)
		}
	}
	for _, leak := range []string{"key sk-realsecretvalue12345678", "supersecretauthtoken99", "123456789:AAHdqTcvCH1vGWJxfSeofSAs0K5PALDsaw9"} {
		if !sc.Contains(leak) {
			t.Errorf("%q not detected", leak)
		}
	}
}

func TestMultibyteCapsNeverSplitACharacter(t *testing.T) {
	dir := t.TempDir()
	long := strings.Repeat("आ", maxLearnedBytes) // 3 bytes per rune
	_ = os.WriteFile(LearnedPath(dir), []byte(long), 0o600)
	got := ReadLearned(dir)
	if !strings.HasPrefix(long, got) || len(got) > maxLearnedBytes || strings.ContainsRune(got, '\uFFFD') {
		t.Fatalf("broken UTF-8 after cap (len %d)", len(got))
	}
	_ = os.WriteFile(ProfilePath(dir), []byte(strings.Repeat("ळ", maxProfileBytes)), 0o600)
	if p := ReadProfile(dir); strings.ContainsRune(p, '\uFFFD') {
		t.Fatal("broken UTF-8 in profile")
	}
}

func TestEnabledHelper(t *testing.T) {
	SetForTest(nil)
	if Enabled() {
		t.Fatal("true without engine")
	}
	h := newHarness(t, nil)
	SetForTest(h.e)
	t.Cleanup(func() { SetForTest(nil) })
	if !Enabled() {
		t.Fatal("should be enabled")
	}
	_ = h.e.SetEnabled(false)
	if Enabled() {
		t.Fatal("should be off")
	}
}

func TestAgentNotRunningDropsRepliesAndTellsTheOwnerOnce(t *testing.T) {
	h := newHarness(t, func(s *Settings) {
		s.NotifyOwner, s.NotifyChannel, s.NotifyChatID = true, "telegram", "1"
		s.CooldownSeconds = 0
	})
	h.e.SetNeedsAgent(func() bool { return false })
	h.e.SetAgentStatus("not running: model \"x\" is not in model_list")
	for i := 0; i < 3; i++ {
		h.e.HandleStranger(in("m"+string(rune('a'+i)), "hello"))
		h.clk.Advance(241 * time.Second)
	}
	if h.llm.calls != 0 || h.tr.count() != 0 {
		t.Fatal("replied without a running agent")
	}
	if len(h.nt) != 1 || !strings.Contains(h.nt[0], "cannot reply") || !strings.Contains(h.nt[0], "model_list") {
		t.Fatalf("owner notices: %v", h.nt)
	}
	h.e.SetNeedsAgent(func() bool { return true })
	h.e.HandleStranger(in("mz", "hello again"))
	h.clk.Advance(241 * time.Second)
	if h.tr.count() != 1 {
		t.Fatal("did not recover once the agent runs")
	}
}

func TestFloodGuardsBoundMemoryAndLLMInput(t *testing.T) {
	// one sender, thousands of messages
	h := newHarness(t, func(s *Settings) { s.MaxInputChars = 100 })
	queued := 0
	for i := 0; i < 500; i++ {
		if h.e.HandleStranger(in("f"+strings.Repeat("x", i%7)+string(rune('a'+i%26))+string(rune('A'+i/26)), strings.Repeat("spam ", 20))) == DecQueued {
			queued++
		}
	}
	if queued > maxBatchMsgs {
		t.Fatalf("%d messages queued for one sender (cap %d)", queued, maxBatchMsgs)
	}
	h.clk.Advance(241 * time.Second)
	if n := len([]rune(h.llm.last.Text)); n > 100*4 {
		t.Fatalf("model got %d chars (cap %d)", n, 100*4)
	}
	// many different senders
	h2 := newHarness(t, nil)
	chats := 0
	for i := 0; i < 200; i++ {
		num := "9199" + strings.Repeat("0", 4) + string(rune('0'+i/100)) + string(rune('0'+(i/10)%10)) + string(rune('0'+i%10))
		m := in("c"+num, "hi")
		m.SenderID, m.ChatID = num+"@s.whatsapp.net", num+"@s.whatsapp.net"
		if h2.e.HandleStranger(m) == DecQueued {
			chats++
		}
	}
	if chats > maxPendingChats {
		t.Fatalf("%d chats waiting (cap %d)", chats, maxPendingChats)
	}
}

func TestDailyFreshnessSurvivesARestart(t *testing.T) {
	h := learnHarnessTarget(t, "apply", "learned")
	h.e.SetDrafter(drafterFunc(func(string, string) (string, error) { return "## Learned style\n- short lines, bgh", nil }))
	feed(h, 6)
	// "restart": a new engine over the same folder (counters in memory are gone)
	st, _ := NewSettingsStore(h.dir, func(string) string { return "" })
	ex, _ := LoadExclude(h.dir)
	e2 := NewEngine(Deps{Dir: h.dir, Clock: h.clk, Settings: st, Exclude: ex, Memory: NewContactMemory(h.dir),
		Transport: func(string) Transport { return h.tr }, Sleep: func(context.Context, time.Duration) {}})
	e2.SetDrafter(drafterFunc(func(string, string) (string, error) { return "## Learned style\n- short lines, bgh", nil }))
	if got := e2.DailyRun(context.Background()); got != "applied" {
		t.Fatalf("after a restart the new messages were not counted: %s", got)
	}
	if got := e2.DailyRun(context.Background()); got != "skipped" {
		t.Fatalf("learned twice from the same messages: %s", got)
	}
}

func TestAdminToolIsReadOnlyWhileTheOwnerLockIsOn(t *testing.T) {
	h := newHarness(t, func(s *Settings) { s.Owners = []string{"telegram|111"} })
	SetForTest(h.e)
	t.Cleanup(func() { SetForTest(nil) })
	tool := AdminTool{}
	for _, a := range []string{"off", "exclude_add", "pause", "profile_set", "profile_append", "schedule_set", "live_set", "note_add", "mode_set", "on"} {
		r := tool.Execute(context.Background(), map[string]any{"action": a, "numbers": "9876543210", "text": "some text here to write", "hours": 1.0})
		if !r.IsError || !strings.Contains(r.ForLLM, "owner lock") {
			t.Errorf("%s was allowed through the tool while the owner lock is on: %+v", a, r)
		}
	}
	if !h.e.Settings().Get().Enabled {
		t.Fatal("a write got through")
	}
	for _, a := range []string{"status", "exclude_list", "show", "profile_show", "mode_list"} {
		if r := tool.Execute(context.Background(), map[string]any{"action": a}); r.IsError {
			t.Errorf("read-only action %s refused: %+v", a, r)
		}
	}
	// without an owner lock the tool works as before
	_ = h.e.Settings().Update(func(s *Settings) { s.Owners = nil })
	if r := tool.Execute(context.Background(), map[string]any{"action": "exclude_add", "numbers": "9876543210"}); r.IsError {
		t.Fatalf("%+v", r)
	}
}
