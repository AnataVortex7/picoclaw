package persona

import (
	"sort"
	"strings"
)

// HardAllow is the only set of tools the persona agent can ever have.
// Settings.Tools is intersected with it. (`message` is intentionally absent:
// the reply is sent by the engine, and a message tool could target other chats.)
var HardAllow = []string{"web_search", "web_fetch", "contact_memory", "owner_schedule"}

// hardDenyExact can never be enabled for the persona agent, even if a bug or a
// hand-edited settings file lists it.
var hardDenyExact = map[string]struct{}{
	"exec": {}, "shell": {}, "bash": {}, "sh": {}, "run": {}, "terminal": {},
	"read_file": {}, "write_file": {}, "edit_file": {}, "append_file": {}, "delete_file": {}, "list_dir": {},
	"cron": {}, "schedule": {}, "reminder": {},
	"spawn": {}, "spawn_status": {}, "subagent": {}, "subagents": {},
	"send_file": {}, "send_tts": {}, "message": {}, "reaction": {}, "load_image": {},
	"skills": {}, "find_skills": {}, "install_skill": {}, "skill": {},
	"i2c": {}, "spi": {}, "serial": {},
	"persona_admin": {},
}

// hardDenyContains blocks any tool whose name contains one of these words.
var hardDenyContains = []string{
	"exec", "shell", "bash", "file", "cron", "spawn", "subagent", "mcp", "skill",
	"env", "config", "secret", "credential", "token", "password", "admin", "tool_search",
}

// IsDenied reports whether a tool name is on the hard denylist.
func IsDenied(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" {
		return true
	}
	if _, ok := hardDenyExact[n]; ok {
		return true
	}
	for _, frag := range hardDenyContains {
		if strings.Contains(n, frag) {
			return true
		}
	}
	return false
}

// EffectiveTools returns configured ∩ HardAllow minus anything denied.
// The result is what gets enforced as the agent's tool allowlist.
func EffectiveTools(configured []string) []string {
	allow := map[string]struct{}{}
	for _, n := range HardAllow {
		allow[n] = struct{}{}
	}
	seen := map[string]struct{}{}
	for _, raw := range configured {
		n := strings.ToLower(strings.TrimSpace(raw))
		if _, ok := allow[n]; !ok || IsDenied(n) {
			continue
		}
		seen[n] = struct{}{}
	}
	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
