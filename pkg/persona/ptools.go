package persona

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/sipeed/picoclaw/pkg/tools"
)

type senderCtxKey struct{}

// WithSender injects the canonical sender key into the context. The key is
// chosen by code; no tool argument can override it.
func WithSender(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, senderCtxKey{}, key)
}

// SenderFrom returns the sender key injected by code ("" if none).
func SenderFrom(ctx context.Context) string {
	v, _ := ctx.Value(senderCtxKey{}).(string)
	return v
}

// ContactMemoryTool reads/writes ONLY the current sender's notes.
type ContactMemoryTool struct {
	mem *ContactMemory
	// canon derives the key from the turn's chat id when the context carries no
	// injected sender (fallback; still code-chosen, never model-chosen).
	canon func(channel, chatID string) string
}

// NewContactMemoryTool creates the tool.
func NewContactMemoryTool(mem *ContactMemory, canon func(channel, chatID string) string) *ContactMemoryTool {
	return &ContactMemoryTool{mem: mem, canon: canon}
}

func (t *ContactMemoryTool) Name() string { return "contact_memory" }
func (t *ContactMemoryTool) Description() string {
	return "Read or save short notes about the person you are chatting with right now (only them). " +
		"Use get before answering follow-ups; append to remember a useful non-sensitive fact; replace to rewrite the notes."
}
func (t *ContactMemoryTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{"type": "string", "enum": []string{"get", "append", "replace"}},
			"text":   map[string]any{"type": "string", "description": "note text for append/replace"},
		},
		"required": []string{"action"},
	}
}

func (t *ContactMemoryTool) sender(ctx context.Context) string {
	if k := SenderFrom(ctx); k != "" {
		return k
	}
	if t.canon != nil {
		return t.canon(tools.ToolChannel(ctx), tools.ToolChatID(ctx))
	}
	return ""
}

func (t *ContactMemoryTool) Execute(ctx context.Context, args map[string]any) *tools.ToolResult {
	key := t.sender(ctx)
	if key == "" {
		return tools.ErrorResult("no current contact")
	}
	action, _ := args["action"].(string)
	text, _ := args["text"].(string)
	switch strings.ToLower(action) {
	case "get":
		s, err := t.mem.Get(key)
		if err != nil {
			return tools.ErrorResult("could not read notes")
		}
		if s == "" {
			return tools.NewToolResult("(no notes yet)")
		}
		return tools.NewToolResult(s)
	case "append":
		if LooksLikeSecret(text) {
			return tools.ErrorResult("refused: looks like a secret")
		}
		if err := t.mem.Append(key, text); err != nil {
			return tools.ErrorResult(err.Error())
		}
		return tools.NewToolResult("saved")
	case "replace":
		if LooksLikeSecret(text) {
			return tools.ErrorResult("refused: looks like a secret")
		}
		if err := t.mem.Replace(key, text); err != nil {
			return tools.ErrorResult(err.Error())
		}
		return tools.NewToolResult("saved")
	}
	return tools.ErrorResult("unknown action; use get, append or replace")
}

// OwnerScheduleTool returns the owner's schedule.md (read-only).
type OwnerScheduleTool struct{ dir string }

// NewOwnerScheduleTool creates the tool for <dir>/schedule.md.
func NewOwnerScheduleTool(dir string) *OwnerScheduleTool { return &OwnerScheduleTool{dir: dir} }

func (t *OwnerScheduleTool) Name() string { return "owner_schedule" }
func (t *OwnerScheduleTool) Description() string {
	return "Read the owner's availability notes (read-only). Use it before saying whether the owner is free."
}
func (t *OwnerScheduleTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (t *OwnerScheduleTool) Execute(_ context.Context, _ map[string]any) *tools.ToolResult {
	data, err := os.ReadFile(SchedulePath(t.dir))
	if err != nil || strings.TrimSpace(string(data)) == "" {
		return tools.NewToolResult("(no schedule has been shared)")
	}
	if len(data) > 8*1024 {
		data = data[:8*1024]
	}
	return tools.NewToolResult(string(data))
}

// AdminTool lets the OWNER (via the main agent, never the persona agent) manage
// the feature in natural language. It is on the persona hard denylist.
type AdminTool struct{}

func (AdminTool) Name() string { return "persona_admin" }
func (AdminTool) Description() string {
	return "Manage the WhatsApp auto-reply persona for the owner: status, on/off, exclude list (add/remove/list numbers), " +
		"pause a number, show settings, add a line to PROFILE.md, set the owner schedule. " +
		"Only use when the owner asks. 10-digit Indian numbers get 91 added automatically."
}
func (AdminTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{"type": "string", "enum": []string{
				"status", "on", "off", "show", "exclude_list", "exclude_add", "exclude_remove",
				"pause", "profile_show", "profile_append", "profile_set", "schedule_show", "schedule_set",
				"live_set", "live_clear", "mode_set", "mode_list", "note_add", "note_show", "learned_show"}},
			"numbers": map[string]any{"type": "string", "description": "one or many phone numbers (comma/newline separated)"},
			"hours":   map[string]any{"type": "number", "description": "pause length in hours (0 resumes)"},
			"text":    map[string]any{"type": "string", "description": "text for profile_append / profile_set / schedule_set / live_set (live_set may end with 'for 2h') / note_add / mode_set (the mode)"},
		},
		"required": []string{"action"},
	}
}

func (AdminTool) Execute(_ context.Context, args map[string]any) *tools.ToolResult {
	e := Get()
	if e == nil {
		return tools.ErrorResult("persona feature is not initialised")
	}
	action, _ := args["action"].(string)
	numbers, _ := args["numbers"].(string)
	text, _ := args["text"].(string)
	hours, _ := args["hours"].(float64)
	action = strings.ToLower(action)
	// The tool cannot tell WHO is talking to the agent. With an owner lock active
	// (other people are allowed to chat with the agent) it may only read; changes
	// must go through /persona, which checks the sender.
	if len(e.settings.Get().Owners) > 0 && !adminReadOnly[action] {
		return tools.ErrorResult("the owner lock is on: changing persona settings is only possible with the /persona command from an owner account")
	}
	out, err := e.AdminAction(action, numbers, text, hours)
	if err != nil {
		return tools.ErrorResult(err.Error())
	}
	return tools.NewToolResult(out)
}

// adminReadOnly are the persona_admin actions that never change anything.
var adminReadOnly = map[string]bool{
	"status": true, "show": true, "exclude_list": true, "profile_show": true,
	"schedule_show": true, "mode_list": true, "note_show": true, "learned_show": true,
}

// AdminAction is the shared implementation behind the persona_admin tool and
// the /persona commands.
func (e *Engine) AdminAction(action, numbers, text string, hours float64) (string, error) {
	switch action {
	case "status":
		return e.Status(), nil
	case "on":
		if err := e.SetEnabled(true); err != nil {
			return "", err
		}
		return "Persona is ON. " + e.Status(), nil
	case "off":
		if err := e.SetEnabled(false); err != nil {
			return "", err
		}
		return "Persona is OFF. Pending replies were cancelled.", nil
	case "show":
		return e.ShowSettings(), nil
	case "exclude_list":
		return e.ExcludeText(), nil
	case "exclude_add":
		res, err := e.ExcludeAdd(numbers)
		if err != nil {
			return "", err
		}
		return e.changeText("Added to exclude list", res) + "\n" + e.ExcludeText(), nil
	case "exclude_remove":
		res, err := e.ExcludeRemove(numbers)
		if err != nil {
			return "", err
		}
		return e.changeText("Removed from exclude list", res) + "\n" + e.ExcludeText(), nil
	case "pause":
		return e.Pause(numbers, hours)
	case "profile_show":
		p := ReadProfile(e.dir)
		if p == "" {
			return "PROFILE.md is empty.", nil
		}
		return p, nil
	case "profile_append":
		if err := e.AppendProfile(text); err != nil {
			return "", err
		}
		return "Added to PROFILE.md.", nil
	case "profile_set":
		return e.SetProfile(text)
	case "live_set":
		t, d := ParseLive(text)
		if err := e.SetLive(t, d); err != nil {
			return "", err
		}
		if d > 0 {
			return fmt.Sprintf("Live status set for %s: %s", d, t), nil
		}
		return "Live status set: " + t, nil
	case "live_clear":
		if err := e.ClearLive(); err != nil {
			return "", err
		}
		return "Live status cleared.", nil
	case "mode_set":
		return e.SetMode(numbers, text)
	case "mode_list":
		return e.Modes(), nil
	case "note_add", "note_show":
		if action == "note_show" {
			text = ""
		}
		return e.NoteAdd(numbers, text)
	case "learned_show":
		if l := ReadLearned(e.dir); l != "" {
			return l, nil
		}
		return "No learned style notes yet.", nil
	case "schedule_show":
		data, _ := os.ReadFile(SchedulePath(e.dir))
		if strings.TrimSpace(string(data)) == "" {
			return "schedule.md is empty.", nil
		}
		return string(data), nil
	case "schedule_set":
		if LooksLikeSecret(text) {
			return "", fmt.Errorf("refusing: looks like a secret")
		}
		if err := writeFileAtomic(SchedulePath(e.dir), []byte(strings.TrimSpace(text)+"\n"), 0o600); err != nil {
			return "", err
		}
		return "schedule.md updated.", nil
	}
	return "", fmt.Errorf("unknown action %q", action)
}

func (e *Engine) changeText(title string, r ChangeResult) string {
	var parts []string
	if len(r.Changed) > 0 {
		parts = append(parts, fmt.Sprintf("%s: %s", title, strings.Join(r.Changed, ", ")))
	}
	if len(r.Unchanged) > 0 {
		parts = append(parts, "No change (already so): "+strings.Join(r.Unchanged, ", "))
	}
	if len(r.Invalid) > 0 {
		parts = append(parts, "Not a valid number: "+strings.Join(r.Invalid, ", "))
	}
	if len(parts) == 0 {
		return "No numbers found in your message."
	}
	return strings.Join(parts, "\n")
}

// ExcludeText renders the exclude list for the owner.
func (e *Engine) ExcludeText() string {
	nums, lids := e.exclude.List()
	if len(nums) == 0 && len(lids) == 0 {
		return "Exclude list is empty."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Exclude list (%d):\n", len(nums)+len(lids))
	for i, n := range nums {
		fmt.Fprintf(&b, "%d. +%s\n", i+1, n)
	}
	for i, l := range lids {
		fmt.Fprintf(&b, "%d. LID %s\n", len(nums)+i+1, l)
	}
	return strings.TrimRight(b.String(), "\n")
}

// ShowSettings renders current settings (no secrets live in settings.json).
func (e *Engine) ShowSettings() string {
	s := e.settings.Get()
	s.Tools = EffectiveTools(s.Tools)
	data, _ := jsonIndent(s)
	return string(data)
}

// SetProfile replaces PROFILE.md (the old one is kept as PROFILE.md.bak). Used
// to paste a complete handwritten persona prompt from a chat.
func (e *Engine) SetProfile(text string) (string, error) {
	text = strings.TrimSpace(text)
	if len(text) < 20 {
		return "", fmt.Errorf("profile text is too short")
	}
	if len(text) > maxProfileBytes {
		return "", fmt.Errorf("profile too long: %d bytes (max %d). Shorten it - small models work better with short prompts", len(text), maxProfileBytes)
	}
	if LooksLikeSecret(text) || e.scanner.Contains(text) {
		return "", fmt.Errorf("refusing: the profile looks like it contains a key/token/password (it is sent to the LLM)")
	}
	if cur, err := os.ReadFile(ProfilePath(e.dir)); err == nil && len(cur) > 0 {
		_ = writeFileAtomic(ProfilePath(e.dir)+".bak", cur, 0o600)
	}
	if err := writeFileAtomic(ProfilePath(e.dir), []byte(text+"\n"), 0o600); err != nil {
		return "", err
	}
	words := len(strings.Fields(text))
	note := ""
	if words > 700 {
		note = " (long: ~" + fmt.Sprint(words) + " words; a shorter profile is cheaper and safer on a small model)"
	}
	return fmt.Sprintf("PROFILE.md saved (%d words)%s. Previous version kept as PROFILE.md.bak.", words, note), nil
}
