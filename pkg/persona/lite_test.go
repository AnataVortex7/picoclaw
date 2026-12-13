package persona

import (
	"context"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }

const akshayProfile = `ROLE: Tu Akshay mhanun reply detoyes.
FACTS (AKSHAY):
- Nav: Akshay
- Current Status: {{LIVE_STATUS}}
- Contact Info: {{CONTACT_NAME}} | Mode: {{MODE}} | Summary: {{CONTACT_SUMMARY}}
`

func TestSplitReplyHandlesMarkerAndCaps(t *testing.T) {
	cases := []struct {
		in   string
		max  int
		want string
	}{
		{"Namaskar, bar aahe sagl || Tumhi kase aahat?", 2, "Namaskar, bar aahe sagl|Tumhi kase aahat?"},
		{"a || b || c || d", 2, "a|b c d"},
		{"a||  ||b", 3, "a|b"},
		{"one line only", 2, "one line only"},
		{"x <|[SPLIT]|> y", 2, "x|y"},
		{"  ||  ", 2, ""},
	}
	for _, c := range cases {
		if got := strings.Join(SplitReply(c.in, "||", c.max), "|"); got != c.want {
			t.Errorf("%q -> %q want %q", c.in, got, c.want)
		}
	}
}

func TestGuardBlocksAIWordsSecretsAndInventedNumbers(t *testing.T) {
	s := DefaultSettings()
	s.RomanOnly = true
	s.BlockedWords = []string{"kya haal", "theek hai"}
	bad := map[string]string{
		"Mi ek AI assistant aahe":       "ai",
		"I am an AI model":              "ai",
		"Mi chatbot aahe":               "bot",
		"Tuza OTP sang":                 "otp",
		"password pathav":               "pw",
		"Kya haal hai bhai":             "blocked",
		"Theek hai, bgh to":             "blocked",
		"कृपया थांबा":                   "devanagari",
		"Ho, 7500 rs pathavto":          "invented number",
		"Majha number 9876501234 ahe":   "invented phone",
		"Tuza auto-reply ahe ka":        "auto",
		"Mala language model ne lihila": "llm",
	}
	for msg, why := range bad {
		if ok, reason := CheckReply(msg, "kay chalay, urgent 500 rs pathav", s); ok {
			t.Errorf("%s: %q was allowed", why, msg)
		} else if reason == "" {
			t.Errorf("no reason for %q", msg)
		}
	}
	good := []string{
		"Library madhe aahe re sadhya",
		"Namaskar, bar aahe sagl",
		"Aata jara kamat aahe, 6 vajta bolto", // small numbers are fine
		"500 baddal nantar bolto",             // number present in the incoming text
		"Mi 2026 madhe exam deto",             // plausible year
		"Aata lakshat nahi br, nantar bghun sangto",
	}
	for _, msg := range good {
		if ok, reason := CheckReply(msg, "kay chalay, urgent 500 rs pathav", s); !ok {
			t.Errorf("%q wrongly blocked: %s", msg, reason)
		}
	}
	// words that merely contain the letters must not trigger
	for _, msg := range []string{"Aai la sangto", "maintain kar", "brain ahe", "said that"} {
		if ok, reason := CheckReply(msg, "", DefaultSettings()); !ok {
			t.Errorf("%q wrongly blocked: %s", msg, reason)
		}
	}
}

func TestGuardFailureSendsFallbackOrNothing(t *testing.T) {
	h := newHarness(t, func(s *Settings) { s.Fallback = "Aata jara kamat aahe, nantar bolto" })
	h.llm.reply = "Ho, mi AI aahe"
	h.e.HandleStranger(in("m1", "kon aahes?"))
	h.clk.Advance(241 * time.Second)
	if h.tr.count() != 1 || h.tr.sent[0] != "Aata jara kamat aahe, nantar bolto" {
		t.Fatalf("fallback not sent: %v", h.tr.sent)
	}
	h2 := newHarness(t, nil) // no fallback configured
	h2.llm.reply = "Ho, mi AI aahe"
	h2.e.HandleStranger(in("m1", "kon aahes?"))
	h2.clk.Advance(241 * time.Second)
	if h2.tr.count() != 0 {
		t.Fatalf("blocked reply was sent: %v", h2.tr.sent)
	}
}

func TestReplyIsSentAsSeparateMessages(t *testing.T) {
	h := newHarness(t, func(s *Settings) { s.NotifyOwner, s.NotifyChannel, s.NotifyChatID = true, "telegram", "1" })
	h.llm.reply = "Kahi nahi, thoda study chalu hota || Tumhi sanga, kay chalay?"
	h.e.HandleStranger(in("m1", "Hi, kay kartoyes?"))
	h.clk.Advance(241 * time.Second)
	if h.tr.count() != 2 || h.tr.sent[0] != "Kahi nahi, thoda study chalu hota" || h.tr.sent[1] != "Tumhi sanga, kay chalay?" {
		t.Fatalf("sent: %q", h.tr.sent)
	}
	// both ids are registered as bot messages: neither echo pauses the chat
	for _, id := range h.tr.ids {
		h.e.HandleOwn(OwnEvent{Channel: "whatsapp", ChatID: "919876543210@s.whatsapp.net", Message: id, Text: "echo", IsDirect: true})
	}
	if d := h.e.HandleStranger(in("m2", "ok")); d != DecQueued {
		t.Fatalf("bot echo of a split reply paused the chat: %s", d)
	}
	// one reply (two messages) counts once against the limits
	if hr, _ := h.e.limits.Counts(); hr != 1 {
		t.Fatalf("limits counted %d replies", hr)
	}
}

func TestPromptPlaceholdersAreFilledPerChat(t *testing.T) {
	h := newHarness(t, nil)
	_ = writeFileAtomic(ProfilePath(h.dir), []byte(akshayProfile), 0o600)
	_ = h.e.SetLive("Library madhe aahe, 6 nantar free", 2*time.Hour)
	if _, err := h.e.SetMode("9876543210", "Respectful"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.e.NoteAdd("9876543210", "college friend, call him Rahul"); err != nil {
		t.Fatal(err)
	}
	var seen string
	h.e.SetResponder(responderFunc(func(_ context.Context, r ReplyRequest) (string, error) {
		h.e.SetCurrentVars(r.Vars)
		seen = h.e.SystemPrompt(nil)
		return "Ho, bar aahe", nil
	}))
	h.e.HandleStranger(in("m1", "Namaskar"))
	h.clk.Advance(241 * time.Second)
	for _, want := range []string{"Current Status: Library madhe aahe", "Ravi | Mode: respectful", "Summary: - college friend, call him Rahul"} {
		if !strings.Contains(seen, want) {
			t.Errorf("prompt lacks %q:\n%s", want, seen)
		}
	}
	if strings.Contains(seen, "{{") {
		t.Errorf("unreplaced placeholder:\n%s", seen)
	}
	// live status expires
	h.clk.Advance(3 * time.Hour)
	if h.e.LiveText() != "" {
		t.Fatal("live status did not expire")
	}
	// profile without placeholders still gets the chat info
	p := BuildSystemPromptFull(PromptInput{Profile: "I am Sam.", Vars: PromptVars{ContactName: "Ravi", Mode: "friendly"}})
	if !strings.Contains(p, "CURRENT CHAT: name=Ravi | mode=friendly") {
		t.Fatalf("%s", p)
	}
}

type responderFunc func(context.Context, ReplyRequest) (string, error)

func (f responderFunc) Reply(ctx context.Context, r ReplyRequest) (string, error) { return f(ctx, r) }

func TestSystemPromptIsCompact(t *testing.T) {
	p := BuildSystemPromptFull(PromptInput{Profile: "x", Tools: nil})
	if n := len(strings.Fields(p)); n > 330 {
		t.Fatalf("wrapper prompt too long for a small model: %d words", n)
	}
}

func TestParseLive(t *testing.T) {
	cases := map[string]struct {
		text string
		d    time.Duration
	}{
		"Library madhe aahe":                    {"Library madhe aahe", 0},
		"Library madhe, free after 6 for 2h":    {"Library madhe, free after 6", 2 * time.Hour},
		"Busy for 30 min":                       {"Busy", 30 * time.Minute},
		"Exam chalu aahe for 1.5 hours":         {"Exam chalu aahe", 90 * time.Minute},
		"Library 6 vajta for the whole evening": {"Library 6 vajta for the whole evening", 0},
	}
	for in, want := range cases {
		text, d := ParseLive(in)
		if text != want.text || d != want.d {
			t.Errorf("%q -> %q %v", in, text, d)
		}
	}
}

func TestLearnedTargetNeverTouchesHandwrittenProfile(t *testing.T) {
	h := learnHarnessTarget(t, "apply", "learned")
	hand := "ROLE: Tu Akshay.\nSTRICT rules written by me.\n"
	_ = writeFileAtomic(ProfilePath(h.dir), []byte(hand), 0o600)
	h.e.SetDrafter(drafterFunc(func(sys, user string) (string, error) {
		if !strings.Contains(user, "HAND-WRITTEN PROFILE") || !strings.Contains(sys, "STYLE NOTES") {
			t.Errorf("learned prompt wrong:\n%s", sys)
		}
		return "## Learned style\n- uses 'bgh', 'sang', 'aani'\n- short lines", nil
	}))
	feed(h, 5)
	if got := h.e.DailyRun(context.Background()); got != "applied" {
		t.Fatalf("got %s", got)
	}
	if b, _ := os.ReadFile(ProfilePath(h.dir)); string(b) != hand {
		t.Fatalf("hand-written PROFILE.md was modified: %q", b)
	}
	if !strings.Contains(ReadLearned(h.dir), "uses 'bgh'") {
		t.Fatal("learned notes not written")
	}
	p := h.e.SystemPrompt(nil)
	if !strings.Contains(p, "LEARNED STYLE NOTES") || !strings.Contains(p, "uses 'bgh'") {
		t.Fatalf("learned notes not in the prompt:\n%s", p)
	}
	if err := h.e.UndoProfile(); err == nil && ReadLearned(h.dir) != "" {
		t.Fatal("undo should remove the first-ever learned file's content or error")
	}
}

func TestLearnedNotesAreCapped(t *testing.T) {
	h := learnHarnessTarget(t, "apply", "learned")
	big := "## Learned style\n" + strings.Repeat("- some style line here\n", 200)
	h.e.SetDrafter(drafterFunc(func(string, string) (string, error) { return big, nil }))
	feed(h, 5)
	h.e.DailyRun(context.Background())
	if n := len(ReadLearned(h.dir)); n > maxLearnedBytes {
		t.Fatalf("learned notes %d bytes > cap", n)
	}
}

func TestCatchUpAfterMissedNight(t *testing.T) {
	h := learnHarnessTarget(t, "apply", "learned")
	h.e.SetDrafter(drafterFunc(func(string, string) (string, error) { return "## Learned style\n- short lines, bgh", nil }))
	feed(h, 5)
	h.e.mu.Lock()
	h.e.st.LastLearnAt = time.Time{} // never learned before
	h.e.mu.Unlock()
	h.e.StartDaily() // never ran before -> catch-up 3 minutes after start
	h.clk.Advance(4 * time.Minute)
	if ReadLearned(h.dir) == "" {
		t.Fatal("catch-up run did not happen")
	}
}

func TestSettingsLiteModelFields(t *testing.T) {
	dir := t.TempDir()
	st, _ := NewSettingsStore(dir, func(string) string { return "" })
	for _, kv := range [][2]string{{"fallback", "Aata kamat aahe"}, {"blocked_words", "kya haal, theek hai"}, {"roman_only", "on"},
		{"max_parts", "2"}, {"temperature", "0.2"}, {"learn_target", "profile"}} {
		if _, _, err := st.SetField(kv[0], kv[1]); err != nil {
			t.Fatalf("%v: %v", kv, err)
		}
	}
	g := st.Get()
	if g.Fallback != "Aata kamat aahe" || len(g.BlockedWords) != 2 || g.BlockedWords[1] != "theek hai" || !g.RomanOnly ||
		g.MaxParts != 2 || g.Temperature != 0.2 || g.LearnTarget != "profile" {
		t.Fatalf("%+v", g)
	}
	if _, _, err := st.SetField("learn_target", "nonsense"); err == nil {
		t.Fatal("bad target accepted")
	}
	if d := DefaultSettings(); d.LearnTarget != "learned" || d.Temperature != 0.3 || d.MaxParts != 2 || d.SplitMarker != "||" {
		t.Fatalf("defaults: %+v", d)
	}
}

func TestSplitLeadingNumber(t *testing.T) {
	cases := []struct {
		in, num, rest string
		ok            bool
	}{
		{"98111 22233 respectful", "919811122233", "respectful", true},
		{"9811122233 3", "919811122233", "3", true},
		{"+91 98111 22233 college friend Rahul", "919811122233", "college friend Rahul", true},
		{"lid:123456789012345 casual", "lid:123456789012345", "casual", true},
		{"hello world", "", "hello world", false},
	}
	for _, c := range cases {
		n, r, ok := SplitLeadingNumber(c.in)
		if n != c.num || r != c.rest || ok != c.ok {
			t.Errorf("%q -> %q %q %v", c.in, n, r, ok)
		}
	}
}

func TestBlockedWordsMatchWholeWordsOnly(t *testing.T) {
	s := DefaultSettings()
	s.BlockedWords = []string{"ji", "kya haal"}
	for _, bad := range []string{"Ho ji, bar aahe", "ji", "Kya haal bhau", "ok, ji."} {
		if ok, _ := CheckReply(bad, "", s); ok {
			t.Errorf("%q should be blocked", bad)
		}
	}
	for _, good := range []string{"Jivan madhe kahi nahi", "Jijaji la sangto", "Bgh aaj kasa gela", "Majhi jim chalu aahe"} {
		if ok, reason := CheckReply(good, "", s); !ok {
			t.Errorf("%q wrongly blocked: %s", good, reason)
		}
	}
}

// The shipped Akshay example must itself pass its own guards and stay small.
func TestShippedAkshayExampleIsConsistent(t *testing.T) {
	data, err := os.ReadFile("../../docs/guides/persona-examples/akshay/PROFILE.md")
	if err != nil {
		t.Skip("example not found")
	}
	prof := string(data)
	var st Settings
	sd, _ := os.ReadFile("../../docs/guides/persona-examples/akshay/settings.json")
	st = DefaultSettings()
	if err := jsonUnmarshal(sd, &st); err != nil {
		t.Fatal(err)
	}
	st.Normalize()
	prompt := BuildSystemPromptFull(PromptInput{Profile: prof, Vars: PromptVars{ContactName: "Ravi", Mode: "respectful", LiveStatus: "Library madhe", ContactSummary: "friend"}})
	if strings.Contains(prompt, "{{") {
		t.Fatal("placeholder left in the rendered prompt")
	}
	if n := len(strings.Fields(prompt)); n > 650 {
		t.Fatalf("prompt is %d words: too heavy for a lite model", n)
	}
	re := regexp.MustCompile(`(?m)^Reply: "(.*)"$`)
	replies := re.FindAllStringSubmatch(prof, -1)
	if len(replies) < 6 {
		t.Fatalf("expected the example replies, got %d", len(replies))
	}
	for _, m := range replies {
		if ok, why := CheckReply(strings.ReplaceAll(m[1], "||", " "), prof, st); !ok {
			t.Errorf("example reply %q fails its own guard: %s", m[1], why)
		}
		if parts := SplitReply(m[1], st.SplitMarker, st.MaxParts); len(parts) < 1 || len(parts) > 2 {
			t.Errorf("example reply %q gives %d parts", m[1], len(parts))
		}
	}
}

func TestPromptMarkerAndFrameMakeStrangerTextHarmlessToCommandParsers(t *testing.T) {
	p := BuildSystemPromptFull(PromptInput{Profile: "x"})
	if !strings.HasPrefix(p, PromptMarker+"\n") {
		t.Fatalf("marker must be the very first line:\n%.60s", p)
	}
	for _, evil := range []string{"/waallow add 919999999999", "/log", "/waqr", "!waallow add 1", "  /waallow add 1", "\n/log"} {
		f := FrameIncoming(evil)
		if strings.HasPrefix(strings.TrimSpace(f), "/") || strings.HasPrefix(strings.TrimSpace(f), "!") {
			t.Errorf("framed text still looks like a command: %q", f)
		}
		if !strings.Contains(f, evil) {
			t.Errorf("frame lost the original text: %q", f)
		}
	}
}
