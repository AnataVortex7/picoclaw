package commands

import (
	"context"
	"strings"
	"testing"

	"github.com/sipeed/picoclaw/pkg/persona"
)

func runPersonaCmd(t *testing.T, text string) string {
	t.Helper()
	var out []string
	req := Request{Channel: "telegram", ChatID: "42", Text: text, Reply: func(s string) error { out = append(out, s); return nil }}
	if err := handlePersona(context.Background(), req, &Runtime{}); err != nil {
		t.Fatal(err)
	}
	return strings.Join(out, "\n")
}

func TestPersonaCommandFlow(t *testing.T) {
	dir := t.TempDir()
	eng, err := persona.Init(persona.InitOptions{Workspace: dir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { persona.SetForTest(nil) })

	if got := runPersonaCmd(t, "/persona exclude list"); !strings.Contains(got, "empty") {
		t.Fatalf("%s", got)
	}
	got := runPersonaCmd(t, "/persona exclude add 9876543210, 98111 22233\n+91 99999 88888 919000000001 abc")
	for _, want := range []string{"+919876543210", "+919811122233", "+919999988888", "+919000000001", "abc"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
	if got := runPersonaCmd(t, "/persona exclude list"); !strings.Contains(got, "(4)") {
		t.Fatalf("%s", got)
	}
	if got := runPersonaCmd(t, "/persona exclude remove 9876543210"); !strings.Contains(got, "Removed") || strings.Contains(got, "+919876543210\n") {
		t.Fatalf("%s", got)
	}
	if got := runPersonaCmd(t, "/persona pause 9811122233 3"); !strings.Contains(got, "paused") {
		t.Fatalf("%s", got)
	}
	if got := runPersonaCmd(t, "/persona set delay 120"); !strings.Contains(got, "delay = 120") {
		t.Fatalf("%s", got)
	}
	if eng.Settings().Get().DelaySeconds != 120 {
		t.Fatal("delay not saved")
	}
	if got := runPersonaCmd(t, "/persona set delay abc"); !strings.Contains(got, "Error") {
		t.Fatalf("%s", got)
	}
	if got := runPersonaCmd(t, "/persona notify on"); !strings.Contains(got, "this chat") {
		t.Fatalf("%s", got)
	}
	if s := eng.Settings().Get(); !s.NotifyOwner || s.NotifyChannel != "telegram" || s.NotifyChatID != "42" {
		t.Fatalf("notify target not saved: %+v", s)
	}
	if got := runPersonaCmd(t, "/persona status"); !strings.Contains(got, "Persona: OFF") {
		t.Fatalf("%s", got)
	}
	if got := runPersonaCmd(t, "/persona learn"); !strings.Contains(got, "learning is off") {
		t.Fatalf("learn must require consent: %s", got)
	}
	// pasted handwritten prompt, live status, per-contact mode and note
	prompt := "/persona profile set ROLE: Tu Akshay.\nFACTS: Current Status: {{LIVE_STATUS}} | {{CONTACT_NAME}} | {{MODE}} | {{CONTACT_SUMMARY}}"
	if got := runPersonaCmd(t, prompt); !strings.Contains(got, "PROFILE.md saved") {
		t.Fatalf("%s", got)
	}
	if !strings.Contains(persona.ReadProfile(eng.Dir()), "{{CONTACT_SUMMARY}}") {
		t.Fatal("multi-line profile not stored as pasted")
	}
	if got := runPersonaCmd(t, "/persona live Library madhe aahe for 2h"); !strings.Contains(got, "Live status set for 2h") {
		t.Fatalf("%s", got)
	}
	if eng.LiveText() != "Library madhe aahe" {
		t.Fatalf("live: %q", eng.LiveText())
	}
	if got := runPersonaCmd(t, "/persona mode 98111 22233 respectful"); !strings.Contains(got, "mode respectful") {
		t.Fatalf("%s", got)
	}
	if got := runPersonaCmd(t, "/persona mode list"); !strings.Contains(got, "919811122233") {
		t.Fatalf("%s", got)
	}
	if got := runPersonaCmd(t, "/persona note 9811122233 college friend Rahul"); !strings.Contains(got, "Saved note") {
		t.Fatalf("%s", got)
	}
	if got := runPersonaCmd(t, "/persona note 9811122233"); !strings.Contains(got, "college friend Rahul") {
		t.Fatalf("%s", got)
	}
	if got := runPersonaCmd(t, "/persona set fallback Aata kamat aahe, nantar bolto"); !strings.Contains(got, "Saved") || eng.Settings().Get().Fallback != "Aata kamat aahe, nantar bolto" {
		t.Fatalf("%s", got)
	}
	if got := runPersonaCmd(t, "/persona learn daily on"); !strings.Contains(got, "Daily update ON") {
		t.Fatalf("%s", got)
	}
	if s := eng.Settings().Get(); s.LearnDaily != "apply" || !s.LearnConsent || s.LearnNotifyChatID != "42" {
		t.Fatalf("%+v", s)
	}
	if got := runPersonaCmd(t, "/persona learn status"); !strings.Contains(got, "never rewritten") {
		t.Fatalf("%s", got)
	}
	if got := runPersonaCmd(t, "/persona profile set sk-abcdefghijklmnopqrstuvwx secret prompt text here"); !strings.Contains(got, "Error") {
		t.Fatalf("secret profile accepted: %s", got)
	}
	if got := runPersonaCmd(t, "/persona bogus"); !strings.Contains(got, "Unknown") {
		t.Fatalf("%s", got)
	}
	if got := runPersonaCmd(t, "/persona profile add my api_key = abcdefgh12345678"); !strings.Contains(got, "Error") {
		t.Fatalf("secret accepted into profile: %s", got)
	}
}

func runPersonaCmdAs(t *testing.T, channel, sender, text string) string {
	t.Helper()
	var out []string
	req := Request{Channel: channel, ChatID: "c", SenderID: sender, Text: text, Reply: func(s string) error { out = append(out, s); return nil }}
	if err := handlePersona(context.Background(), req, &Runtime{}); err != nil {
		t.Fatal(err)
	}
	return strings.Join(out, "\n")
}

func TestPersonaCommandsAreOwnerOnlyOnceOwnersAreSet(t *testing.T) {
	if _, err := persona.Init(persona.InitOptions{Workspace: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { persona.SetForTest(nil) })
	// no owners yet: any allowed sender can use it (they already passed allow_from)
	if got := runPersonaCmdAs(t, "telegram", "111", "/persona status"); !strings.Contains(got, "Persona:") {
		t.Fatalf("%s", got)
	}
	if got := runPersonaCmdAs(t, "telegram", "111", "/persona owner me"); !strings.Contains(got, "now an owner") {
		t.Fatalf("%s", got)
	}
	// family member who is merely allowed is now refused, on every subcommand
	for _, cmd := range []string{"/persona status", "/persona off", "/persona exclude add 9876543210", "/persona profile set ROLE: hack the planet please now",
		"/persona owner me", "/persona learn daily on"} {
		if got := runPersonaCmdAs(t, "telegram", "222", cmd); !strings.Contains(got, "Only the owner") {
			t.Fatalf("%q was not refused: %s", cmd, got)
		}
	}
	if persona.Get().Settings().Get().Enabled {
		t.Fatal("a non-owner changed the state")
	}
	// the same id on another channel is not the owner either
	if got := runPersonaCmdAs(t, "whatsapp", "111", "/persona status"); !strings.Contains(got, "Only the owner") {
		t.Fatalf("%s", got)
	}
	if got := runPersonaCmdAs(t, "telegram", "111", "/persona owner list"); !strings.Contains(got, "telegram|111") {
		t.Fatalf("%s", got)
	}
	if got := runPersonaCmdAs(t, "telegram", "111", "/persona owner off"); !strings.Contains(got, "removed") {
		t.Fatalf("%s", got)
	}
	if got := runPersonaCmdAs(t, "telegram", "222", "/persona status"); !strings.Contains(got, "Persona:") {
		t.Fatalf("%s", got)
	}
}

// The command must be reachable through the REAL executor (not just by calling
// the handler): "/persona", Telegram's "/persona@bot", "!persona", and the
// Hermes commands must keep passing through to the proxy.
func TestPersonaIsRoutedByTheRealExecutor(t *testing.T) {
	if _, err := persona.Init(persona.InitOptions{Workspace: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	persona.NoteFeature("test-feature")
	t.Cleanup(func() { persona.SetForTest(nil) })
	ex := NewExecutor(NewRegistry(BuiltinDefinitions()), &Runtime{})
	for _, text := range []string{"/persona status", "/persona@my_bot status", "!persona status", "/PERSONA status"} {
		var out []string
		res := ex.Execute(context.Background(), Request{Channel: "telegram", ChatID: "1", SenderID: "1", Text: text,
			Reply: func(s string) error { out = append(out, s); return nil }})
		if res.Outcome != OutcomeHandled || res.Command != "persona" || len(out) == 0 || !strings.Contains(out[0], "Persona:") {
			t.Fatalf("%q -> %+v %v", text, res, out)
		}
	}
	var out []string
	res := ex.Execute(context.Background(), Request{Channel: "whatsapp", ChatID: "1", SenderID: "1", Text: "/persona diag",
		Reply: func(s string) error { out = append(out, s); return nil }})
	if res.Outcome != OutcomeHandled || !strings.Contains(strings.Join(out, ""), "Features in this build: test-feature") ||
		!strings.Contains(strings.Join(out, ""), "writable: yes") {
		t.Fatalf("diag: %+v %v", res, out)
	}
	for _, name := range []string{"/log", "/waqr", "/waallow add 9876543210"} {
		if r := ex.Execute(context.Background(), Request{Text: name}); r.Outcome != OutcomePassthrough {
			t.Fatalf("hermes command %q must keep passing through, got %+v", name, r)
		}
	}
}
