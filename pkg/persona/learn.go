package persona

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	maxSamples      = 500
	maxSampleChars  = 300
	minSamplesLearn = 8
	maxImportBytes  = 24 * 1024
)

// Drafter makes one direct LLM completion (implemented in pkg/agent with the
// persona model). It has no tools.
type Drafter interface {
	Complete(ctx context.Context, system, user string) (string, error)
}

var sampleMu sync.Mutex

// mediaTag matches the bracketed attachment markers channels add to content,
// e.g. "[image: photo 1]" or "[voice]".
var mediaTag = regexp.MustCompile(`\[[^\]\n]{1,60}\]`)

type sampleRec struct {
	At   time.Time `json:"at"`
	Src  string    `json:"src,omitempty"`
	Text string    `json:"text"`
}

// learnTarget returns the file the learning feature maintains: PROFILE.learned.md
// (default; style notes only, the owner's PROFILE.md is never rewritten) or
// PROFILE.md itself when learn_target is "profile".
func (e *Engine) learnTarget() (name, path string) {
	if e.settings.Get().LearnTarget == "profile" {
		return "profile", ProfilePath(e.dir)
	}
	return "learned", LearnedPath(e.dir)
}

func (e *Engine) samplesPath() string { return filepath.Join(e.dir, "samples.jsonl") }

// ProposalPath is where a drafted PROFILE.md proposal is stored (never active).
func (e *Engine) ProposalPath() string { return filepath.Join(e.dir, "PROFILE.proposed.md") }

// recordSample stores one of the owner's own messages (only with consent).
func (e *Engine) recordSample(text string) { e.recordSampleFrom("whatsapp", text) }

// recordSampleFrom stores one of the owner's own messages with its source channel.
func (e *Engine) recordSampleFrom(src, text string) {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\n", " "))
	if len([]rune(text)) < 3 || LooksLikeSecret(text) || e.scanner.Contains(text) {
		return
	}
	if r := []rune(text); len(r) > maxSampleChars {
		text = string(r[:maxSampleChars])
	}
	sampleMu.Lock()
	defer sampleMu.Unlock()
	rec, _ := json.Marshal(sampleRec{At: e.clock.Now(), Src: src, Text: text})
	p := e.samplesPath()
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(append(rec, '\n'))
	f.Close()
	if lines := readLines(p); len(lines) > maxSamples+100 {
		_ = writeFileAtomic(p, []byte(strings.Join(lines[len(lines)-maxSamples:], "\n")+"\n"), 0o600)
	}
}

// samplesSince counts collected messages written after t (all when t is zero).
// Derived from the sample timestamps, so it stays correct across restarts.
func (e *Engine) samplesSince(t time.Time) int {
	sampleMu.Lock()
	lines := readLines(e.samplesPath())
	sampleMu.Unlock()
	n := 0
	for _, l := range lines {
		var r sampleRec
		if json.Unmarshal([]byte(l), &r) == nil && r.Text != "" && (t.IsZero() || r.At.After(t)) {
			n++
		}
	}
	return n
}

// RecordOwnerInput learns from what the owner types TO THE BOT on an allowed
// channel (e.g. Telegram), when the owner consented and the channel is listed in
// learn_channels. Commands and empty text are skipped.
func (e *Engine) RecordOwnerInput(channel, text string) {
	s := e.settings.Get()
	if !s.LearnConsent {
		return
	}
	text = strings.TrimSpace(mediaTag.ReplaceAllString(text, ""))
	if text == "" || strings.HasPrefix(text, "/") {
		return
	}
	ok := false
	for _, c := range s.LearnChannels {
		if strings.EqualFold(c, channel) {
			ok = true
			break
		}
	}
	if !ok {
		return
	}
	e.recordSampleFrom(channel, text)
}

// IsBotSent reports whether id is a message the bot itself sent recently.
func IsBotSent(id string) bool {
	e := Get()
	if e == nil || id == "" {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	_, ok := e.botSent[id]
	return ok
}

// MarkBotSent registers a message id that the bot itself sent (any channel
// feature), so its echo is never mistaken for a message from the owner.
func MarkBotSent(id string) {
	if e := Get(); e != nil && id != "" {
		e.markBot(id)
	}
}

func readLines(p string) []string {
	f, err := os.Open(p)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for sc.Scan() {
		if t := strings.TrimSpace(sc.Text()); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// SampleCount returns how many own messages have been collected.
func (e *Engine) SampleCount() int {
	sampleMu.Lock()
	defer sampleMu.Unlock()
	return len(readLines(e.samplesPath()))
}

// LearnPrompts builds the (system, user) prompts for drafting a PROFILE.md
// proposal from collected samples (+ optional samples_import.txt, e.g. a
// WhatsApp "export chat" the owner dropped into the persona folder).
func (e *Engine) LearnPrompts() (system, user string, n int) {
	sampleMu.Lock()
	lines := readLines(e.samplesPath())
	sampleMu.Unlock()
	var msgs []string
	for _, l := range lines {
		var r sampleRec
		if json.Unmarshal([]byte(l), &r) == nil && r.Text != "" {
			msgs = append(msgs, r.Text)
		}
	}
	if len(msgs) > 200 {
		msgs = msgs[len(msgs)-200:]
	}
	imp := ""
	if data, err := os.ReadFile(filepath.Join(e.dir, "samples_import.txt")); err == nil {
		if len(data) > maxImportBytes {
			data = data[len(data)-maxImportBytes:]
		}
		imp = string(data)
	}
	n = len(msgs)
	if name, _ := e.learnTarget(); name == "learned" {
		system = `You study how a person writes chat messages and produce short STYLE NOTES for an auto-reply assistant.
Use ONLY the messages given. Describe: typical words and short phrases they repeat (quote at most 12, exactly as written), how they greet and end chats, typical message length, how they mix languages/scripts, spelling habits, how they react (e.g. surprise, agreement), and how their tone changes with respectful vs casual people.
STRICT: style only. Do NOT write facts about the person or other people (no names, places, plans, numbers, money, opinions). Do not copy the owner's hand-written profile; do not contradict it. If unsure, leave it out.
Output at most 12 short bullet lines of Markdown starting with "## Learned style", in the same romanised language the person uses where quoting. No preface.`
	} else {
		system = `You help a person write a PROFILE.md that lets an auto-reply assistant answer chat messages in their voice.
You are given messages that the person wrote themselves. Describe ONLY how they write and what they have openly said:
- tone and attitude, formality, typical greeting/sign-off, typical reply length
- language(s) and script(s) they use and how they mix them, spelling habits, slang, emoji use
- recurring phrases (a few short ones)
- general shareable facts they stated about themselves, and a short FAQ only if the messages clearly contain answers
Keep every still-valid fact and habit from the CURRENT PROFILE even if the new messages do not repeat it; only change what the new messages clearly contradict or refine.
Rules: no phone numbers, addresses, money amounts, passwords, keys or other private data; nothing about third parties; do not invent facts; if unsure, leave it out.
Write concise Markdown with the headings: ## Tone, ## Language, ## Style, ## Shareable facts, ## Never do. Output only the Markdown document, no preface.`
	}
	var b strings.Builder
	if name, _ := e.learnTarget(); name == "learned" {
		if prof := ReadProfile(e.dir); prof != "" {
			b.WriteString("OWNER'S HAND-WRITTEN PROFILE (context only: do not repeat, rewrite or contradict it):\n<<<\n" + prof + "\n>>>\n\n")
		}
		if cur := ReadLearned(e.dir); cur != "" {
			b.WriteString("CURRENT LEARNED NOTES (refine them with the new messages):\n<<<\n" + cur + "\n>>>\n\n")
		}
	} else if cur := ReadProfile(e.dir); cur != "" {
		b.WriteString("CURRENT PROFILE.md (update it; keep what is still right):\n<<<\n" + cur + "\n>>>\n\n")
	}
	b.WriteString("THE PERSON'S OWN MESSAGES (oldest to newest):\n")
	for i, m := range msgs {
		fmt.Fprintf(&b, "%d. %s\n", i+1, m)
	}
	if imp != "" {
		b.WriteString("\nEXTRA: pasted chat export (only the person's own lines matter):\n<<<\n" + imp + "\n>>>\n")
	}
	return system, b.String(), n
}

// Learn drafts a PROFILE.md proposal. It is written to PROFILE.proposed.md and
// returned for the owner to review. It is NEVER activated automatically.
func (e *Engine) Learn(ctx context.Context, d Drafter) (string, error) {
	s := e.settings.Get()
	if !s.LearnConsent {
		return "", fmt.Errorf("learning is off. Turn it on first: /persona learn on (it stores only my own sent messages)")
	}
	if d == nil {
		return "", fmt.Errorf("model not available right now")
	}
	system, user, n := e.LearnPrompts()
	_, importErr := os.Stat(filepath.Join(e.dir, "samples_import.txt"))
	if n < minSamplesLearn && importErr != nil {
		return "", fmt.Errorf("only %d of my own messages collected so far (need %d+). Keep chatting and try again, "+
			"or put a WhatsApp chat export in persona/samples_import.txt", n, minSamplesLearn)
	}
	out, err := d.Complete(ctx, system, user)
	if err != nil {
		return "", fmt.Errorf("draft failed: %s", scrubErr(err, e.scanner))
	}
	out = strings.TrimSpace(out)
	if out == "" {
		return "", fmt.Errorf("the model returned an empty draft")
	}
	if e.scanner.Contains(out) {
		return "", fmt.Errorf("draft discarded: it looked like it contained a secret")
	}
	if err := writeFileAtomic(e.ProposalPath(), []byte(out+"\n"), 0o600); err != nil {
		return "", err
	}
	return out, nil
}

// ApplyProposal activates PROFILE.proposed.md into the learning target
// (explicit owner action, or the daily job). The old file is kept as <file>.bak
// and in PROFILE.history/.
func (e *Engine) ApplyProposal() error {
	data, err := os.ReadFile(e.ProposalPath())
	if err != nil {
		return fmt.Errorf("no proposal found. Run /persona learn first")
	}
	if LooksLikeSecret(string(data)) {
		return fmt.Errorf("proposal looks like it contains a secret; not applied")
	}
	name, path := e.learnTarget()
	if name == "learned" && len(data) > maxLearnedBytes {
		cut := cutUTF8(string(data), maxLearnedBytes)
		if i := strings.LastIndex(cut, "\n"); i > 0 {
			cut = cut[:i]
		}
		data = []byte(cut + "\n")
	}
	if cur, err := os.ReadFile(path); err == nil {
		_ = writeFileAtomic(path+".bak", cur, 0o600)
		e.archiveProfile(cur)
	}
	if err := writeFileAtomic(path, data, 0o600); err != nil {
		return err
	}
	_ = os.Remove(e.ProposalPath())
	return nil
}

// AppendProfile adds a line/section to PROFILE.md (owner request via the main
// agent or a command). Secrets are refused.
func (e *Engine) AppendProfile(text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return fmt.Errorf("nothing to add")
	}
	if LooksLikeSecret(text) || e.scanner.Contains(text) {
		return fmt.Errorf("refusing: that looks like a secret, and PROFILE.md is sent to the LLM")
	}
	cur, _ := os.ReadFile(ProfilePath(e.dir))
	if len(cur)+len(text) > maxProfileBytes {
		return fmt.Errorf("PROFILE.md would exceed %d bytes", maxProfileBytes)
	}
	next := strings.TrimRight(string(cur), "\n")
	if next != "" {
		next += "\n"
	}
	next += text + "\n"
	return writeFileAtomic(ProfilePath(e.dir), []byte(next), 0o600)
}

// archiveProfile keeps dated copies (last 14) of replaced profiles.
func (e *Engine) archiveProfile(cur []byte) {
	dir := filepath.Join(e.dir, "PROFILE.history")
	name := e.clock.Now().UTC().Format("2006-01-02T150405") + ".md"
	if writeFileAtomic(filepath.Join(dir, name), cur, 0o600) != nil {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) <= 14 {
		return
	}
	for _, en := range entries[:len(entries)-14] {
		_ = os.Remove(filepath.Join(dir, en.Name()))
	}
}

// UndoProfile restores the previous version of the learning target.
func (e *Engine) UndoProfile() error {
	_, path := e.learnTarget()
	bak, err := os.ReadFile(path + ".bak")
	if err != nil {
		return fmt.Errorf("no previous version to restore")
	}
	if cur, err := os.ReadFile(path); err == nil {
		e.archiveProfile(cur)
	}
	if err := writeFileAtomic(path, bak, 0o600); err != nil {
		return err
	}
	_ = os.Remove(path + ".bak")
	return nil
}
