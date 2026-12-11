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
