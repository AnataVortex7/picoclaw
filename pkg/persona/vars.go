package persona

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// ---- live status ("what am I doing right now") ------------------------------

type liveFile struct {
	Text  string    `json:"text"`
	Until time.Time `json:"until,omitempty"`
}

func (e *Engine) livePath() string { return filepath.Join(e.dir, "live.json") }

// SetLive sets the current live status; d > 0 makes it expire.
func (e *Engine) SetLive(text string, d time.Duration) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return fmt.Errorf("empty status")
	}
	if len([]rune(text)) > 300 {
		return fmt.Errorf("status too long (max 300 chars)")
	}
	if LooksLikeSecret(text) || e.scanner.Contains(text) {
		return fmt.Errorf("refusing: looks like a secret")
	}
	lf := liveFile{Text: text}
	if d > 0 {
		lf.Until = e.clock.Now().Add(d)
	}
	return writeJSONAtomic(e.livePath(), lf)
}

// ClearLive removes the live status.
func (e *Engine) ClearLive() error {
	if err := os.Remove(e.livePath()); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// LiveText returns the live status when set and not expired.
func (e *Engine) LiveText() string {
	data, err := os.ReadFile(e.livePath())
	if err != nil {
		return ""
	}
	var lf liveFile
	if json.Unmarshal(data, &lf) != nil {
		return ""
	}
	if !lf.Until.IsZero() && e.clock.Now().After(lf.Until) {
		return ""
	}
	return lf.Text
}

var liveFor = regexp.MustCompile(`(?i)\s+for\s+(\d+(?:\.\d+)?)\s*(h|hr|hrs|hour|hours|m|min|mins|minutes)?\s*$`)

// ParseLive splits "Library madhe, free after 6 for 2h" into text and duration.
func ParseLive(in string) (string, time.Duration) {
	in = strings.TrimSpace(in)
	m := liveFor.FindStringSubmatchIndex(in)
	if m == nil {
		return in, 0
	}
	var n float64
	fmt.Sscanf(in[m[2]:m[3]], "%f", &n)
	unit := ""
	if m[4] >= 0 {
		unit = strings.ToLower(in[m[4]:m[5]])
	}
	d := time.Duration(n * float64(time.Hour))
	if strings.HasPrefix(unit, "m") {
		d = time.Duration(n * float64(time.Minute))
	}
	return strings.TrimSpace(in[:m[0]]), d
}

// ---- per-contact mode -------------------------------------------------------

var modeRe = regexp.MustCompile(`^[a-z0-9_-]{1,20}$`)

func (e *Engine) modesPath() string { return filepath.Join(e.dir, "modes.json") }

func (e *Engine) loadModes() map[string]string {
	m := map[string]string{}
	if data, err := os.ReadFile(e.modesPath()); err == nil {
		_ = json.Unmarshal(data, &m)
	}
	return m
}

// SetMode stores a per-contact mode label ("respectful", "friendly", ...);
// "auto"/"clear" removes it.
func (e *Engine) SetMode(numberText, mode string) (string, error) {
	nums, _ := ParseNumberList(numberText)
	if len(nums) != 1 {
		return "", fmt.Errorf("give exactly one number")
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	e.mu.Lock()
	defer e.mu.Unlock()
	m := e.loadModes()
	if mode == "auto" || mode == "clear" || mode == "" {
		delete(m, nums[0])
		return nums[0] + ": mode auto", writeJSONAtomic(e.modesPath(), m)
	}
	if !modeRe.MatchString(mode) {
		return "", fmt.Errorf("mode must be 1-20 letters/digits, e.g. respectful, friendly, casual")
	}
	m[nums[0]] = mode
	return nums[0] + ": mode " + mode, writeJSONAtomic(e.modesPath(), m)
}

// Modes lists all per-contact modes.
func (e *Engine) Modes() string {
	e.mu.Lock()
	m := e.loadModes()
	e.mu.Unlock()
	if len(m) == 0 {
		return "No per-contact modes set (all are auto)."
	}
	var b strings.Builder
	for k, v := range m {
		fmt.Fprintf(&b, "+%s: %s\n", strings.TrimPrefix(k, "lid:"), v)
	}
	return strings.TrimRight(b.String(), "\n")
}

// ---- contact notes written by the owner -------------------------------------

// NoteAdd appends an owner-written note about a contact (shown to the model as
// CONTACT_SUMMARY). With text "clear" the notes are removed.
func (e *Engine) NoteAdd(numberText, text string) (string, error) {
	nums, _ := ParseNumberList(numberText)
	if len(nums) != 1 {
		return "", fmt.Errorf("give exactly one number")
	}
	text = strings.TrimSpace(text)
	switch strings.ToLower(text) {
	case "":
		cur, _ := e.memory.Get(nums[0])
		if cur == "" {
			return "No notes for +" + nums[0], nil
		}
		return "Notes for +" + nums[0] + ":\n" + cur, nil
	case "clear":
		return "Notes cleared.", e.memory.Replace(nums[0], "")
	}
	if LooksLikeSecret(text) {
		return "", fmt.Errorf("refusing: looks like a secret")
	}
	if err := e.memory.Append(nums[0], text); err != nil {
		return "", err
	}
	return "Saved note for +" + nums[0], nil
}

// ---- per-reply variables ----------------------------------------------------

func tailRunes(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return "..." + string(r[len(r)-n:])
}

func (e *Engine) buildVars(b *batch) PromptVars {
	v := PromptVars{ContactName: b.Name, Mode: "auto"}
	e.mu.Lock()
	if m, ok := e.loadModes()[b.Key]; ok {
		v.Mode = m
	}
	e.mu.Unlock()
	if sum, err := e.memory.Get(b.Key); err == nil {
		v.ContactSummary = tailRunes(sum, 600)
	}
	v.LiveStatus = e.LiveText()
	if v.LiveStatus == "" {
		if data, err := os.ReadFile(SchedulePath(e.dir)); err == nil {
			v.LiveStatus = "usually: " + tailRunes(strings.ReplaceAll(string(data), "\n", "; "), 400)
		}
	}
	return v
}

// SetCurrentVars sets the per-chat values used by SystemPrompt. The agent bridge
// serialises replies, so exactly one chat's values are active during a turn.
func (e *Engine) SetCurrentVars(v PromptVars) {
	e.mu.Lock()
	e.curVars = v
	e.mu.Unlock()
}

// SystemPrompt builds the persona system prompt right now (profile and learned
// notes are re-read, so edits apply immediately).
func (e *Engine) SystemPrompt(tools []string) string {
	e.mu.Lock()
	v := e.curVars
	e.mu.Unlock()
	_, schedErr := os.Stat(SchedulePath(e.dir))
	return BuildSystemPromptFull(PromptInput{
		Profile: ReadProfile(e.dir), Learned: ReadLearned(e.dir), Vars: v, Tools: tools, HasSchedule: schedErr == nil,
	})
}

// groundingText is every text a reply may take numbers from.
func (e *Engine) groundingText(incoming string, v PromptVars) string {
	return strings.Join([]string{incoming, ReadProfile(e.dir), ReadLearned(e.dir), v.LiveStatus, v.ContactSummary, v.ContactName}, "\n")
}
