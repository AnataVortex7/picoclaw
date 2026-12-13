package persona

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sipeed/picoclaw/pkg/logger"
)

// Transport is implemented by a channel (WhatsApp) so the engine can send with a
// pre-generated message id (to recognise our own echo), show typing, and map
// phone numbers <-> LIDs.
type Transport interface {
	Resolver
	NewMessageID() string
	SendText(ctx context.Context, chatID, msgID, text string) error
	SendTyping(ctx context.Context, chatID string, on bool) error
}

// ReplyRequest is handed to the Responder (the restricted persona agent).
type ReplyRequest struct {
	Channel     string
	ChatID      string
	SenderKey   string // canonical key, injected by code (the model never chooses it)
	SenderID    string
	DisplayName string
	Text        string
	Settings    Settings
	Vars        PromptVars
}

// Responder produces the reply text. It is implemented in pkg/agent.
type Responder interface {
	Reply(ctx context.Context, req ReplyRequest) (string, error)
}

// Notifier sends a one-line message to the owner on an allowed channel.
type Notifier func(ctx context.Context, channel, chatID, text string) error

// Incoming is one inbound message from a non-allowed sender.
type Incoming struct {
	Channel  string
	ChatID   string // chat JID (used for sending)
	SenderID string // sender JID
	Message  string // message id
	Name     string // push name
	Text     string
	IsMedia  bool
	IsDirect bool
	IsFromMe bool
	IsSelf   bool // the owner's own "message yourself" chat
	At       time.Time
}

// OwnEvent is a message sent by the owner (from the phone or any device).
type OwnEvent struct {
	Channel  string
	ChatID   string
	Message  string
	Text     string
	IsDirect bool
	IsSelf   bool // the owner's own "message yourself" chat (talking to the agent)
	At       time.Time
}

// Decision tells what HandleStranger did with a message (useful for tests/logs).
type Decision string

const (
	DecQueued      Decision = "queued"
	DecDisabled    Decision = "disabled"
	DecExcluded    Decision = "excluded"
	DecPaused      Decision = "paused"
	DecNotDirect   Decision = "not_direct"
	DecFromMe      Decision = "from_me"
	DecSelf        Decision = "self_chat"
	DecFlood       Decision = "flood_dropped"
	DecMediaIgnore Decision = "media_ignored"
	DecDuplicate   Decision = "duplicate"
	DecEmpty       Decision = "empty"
)

type pendingMsg struct {
	ID    string    `json:"id"`
	Text  string    `json:"text"`
	Media bool      `json:"media,omitempty"`
	At    time.Time `json:"at"`
}

type batch struct {
	Key      string       `json:"key"`
	Aliases  []string     `json:"aliases"`
	Channel  string       `json:"channel"`
	ChatID   string       `json:"chat_id"`
	SenderID string       `json:"sender_id"`
	Name     string       `json:"name"`
	FirstAt  time.Time    `json:"first_at"`
	LastAt   time.Time    `json:"last_at"` // when the sender's latest message arrived (debounce)
	FireAt   time.Time    `json:"fire_at"`
	HardAt   time.Time    `json:"hard_at"`
	Msgs     []pendingMsg `json:"msgs"`
	timer    Timer
}

type pendingFile struct {
	Items map[string]*batch `json:"items"`
}

type stateFile struct {
	Pauses        map[string]time.Time `json:"pauses"`
	OwnerLast     map[string]time.Time `json:"owner_last"`
	Handled       []string             `json:"handled"`
	MediaNotified map[string]time.Time `json:"media_notified"`
	Replies       []replyRec           `json:"replies"`
	SamplesAdded  int                  `json:"samples_added"` // total own messages collected
	LastLearnAt   time.Time            `json:"last_learn_at"`
	LastLearnMark int                  `json:"last_learn_mark"` // SamplesAdded at the last learn run
	BotSent       map[string]time.Time `json:"bot_sent"`        // recent ids of messages the bot sent (echo recognition across restarts)
}

const (
	// Bounds against floods: one sender can queue at most this many messages
	// per wait, and at most this many different chats can wait at once.
	maxBatchMsgs    = 30
	maxPendingChats = 50
)

// Deps wires the engine.
type Deps struct {
	Dir       string
	Clock     Clock
	Settings  *SettingsStore
	Exclude   *ExcludeList
	Memory    *ContactMemory
	Responder Responder
	Notifier  Notifier
	Transport func(channel string) Transport
	Scanner   *SecretScanner
	Rand      func() float64
	Sleep     func(ctx context.Context, d time.Duration)
}

// Engine implements delay, batching, owner-reply detection, limits and sending.
type Engine struct {
	dir       string
	clock     Clock
	settings  *SettingsStore
	exclude   *ExcludeList
	memory    *ContactMemory
	notifier  Notifier
	transport func(string) Transport
	scanner   *SecretScanner
	rnd       func() float64
	sleep     func(ctx context.Context, d time.Duration)
	limits    *Limits

	mu            sync.Mutex
	responder     Responder
	drafter       Drafter
	dailyTimer    Timer
	curVars       PromptVars
	catchUpDone   bool
	lastAgentWarn time.Time
	build         string
	agentStatus   string
	agentProbe    func() bool
	pending       map[string]*batch
	st            stateFile
	botSent       map[string]time.Time
	lastSend      time.Time

	sendMu sync.Mutex
}

// NewEngine loads persisted state from <dir>/state.json and pending.json.
func NewEngine(d Deps) *Engine {
	if d.Clock == nil {
		d.Clock = RealClock()
	}
	if d.Rand == nil {
		d.Rand = rand.Float64
	}
	if d.Sleep == nil {
		d.Sleep = func(ctx context.Context, dur time.Duration) {
			if dur <= 0 {
				return
			}
			t := time.NewTimer(dur)
			defer t.Stop()
			select {
			case <-ctx.Done():
			case <-t.C:
			}
		}
	}
	if d.Transport == nil {
		d.Transport = func(string) Transport { return nil }
	}
	if d.Scanner == nil {
		d.Scanner = NewSecretScanner()
	}
	e := &Engine{
		dir: d.Dir, clock: d.Clock, settings: d.Settings, exclude: d.Exclude, memory: d.Memory,
		responder: d.Responder, notifier: d.Notifier, transport: d.Transport, scanner: d.Scanner,
		rnd: d.Rand, sleep: d.Sleep,
		pending: map[string]*batch{},
		botSent: map[string]time.Time{},
	}
	e.st = stateFile{
		Pauses: map[string]time.Time{}, OwnerLast: map[string]time.Time{}, MediaNotified: map[string]time.Time{},
	}
	if data, err := os.ReadFile(filepath.Join(d.Dir, "state.json")); err == nil {
		_ = json.Unmarshal(data, &e.st)
	}
	if e.st.Pauses == nil {
		e.st.Pauses = map[string]time.Time{}
	}
	if e.st.OwnerLast == nil {
		e.st.OwnerLast = map[string]time.Time{}
	}
	if e.st.MediaNotified == nil {
		e.st.MediaNotified = map[string]time.Time{}
	}
	for id, t := range e.st.BotSent {
		e.botSent[id] = t
	}
	e.limits = NewLimits(d.Clock, e.st.Replies)
	return e
}

// SetResponder plugs in (or replaces) the persona agent bridge.
func (e *Engine) SetResponder(r Responder) {
	e.mu.Lock()
	e.responder = r
	e.mu.Unlock()
}

// SetNotifier plugs in the owner notifier.
func (e *Engine) SetNotifier(n Notifier) {
	e.mu.Lock()
	e.notifier = n
	e.mu.Unlock()
}

// Dir returns the persona directory.
func (e *Engine) Dir() string { return e.dir }

// Settings returns the settings store.
func (e *Engine) Settings() *SettingsStore { return e.settings }

// ExcludeList returns the exclude list.
func (e *Engine) ExcludeList() *ExcludeList { return e.exclude }

// Memory returns the contact memory store.
func (e *Engine) Memory() *ContactMemory { return e.memory }

// Resolve returns the resolver of a channel (may be nil).
func (e *Engine) Resolve(channel string) Resolver {
	if tr := e.transport(channel); tr != nil {
		return tr
	}
	return nil
}

func mask(key string) string {
	k := strings.TrimPrefix(key, "lid:")
	if len(k) <= 4 {
		return "***"
	}
	return "***" + k[len(k)-4:]
}

// ---------------------------------------------------------------------------
// Persistence

func (e *Engine) persistPendingLocked() {
	f := pendingFile{Items: e.pending}
	if err := writeJSONAtomic(filepath.Join(e.dir, "pending.json"), f); err != nil {
		logger.WarnCF("persona", "failed to persist pending.json", map[string]any{"error": err.Error()})
	}
}

func (e *Engine) persistStateLocked() {
	e.pruneStateLocked()
	e.st.Replies = e.limits.Snapshot()
	if err := writeJSONAtomic(filepath.Join(e.dir, "state.json"), e.st); err != nil {
		logger.WarnCF("persona", "failed to persist state.json", map[string]any{"error": err.Error()})
	}
}

func (e *Engine) pruneStateLocked() {
	now := e.clock.Now()
	for k, t := range e.st.Pauses {
		if now.After(t) {
			delete(e.st.Pauses, k)
		}
	}
	for k, t := range e.st.OwnerLast {
		if now.Sub(t) > 48*time.Hour {
			delete(e.st.OwnerLast, k)
		}
	}
	for k, t := range e.st.MediaNotified {
		if now.Sub(t) > 24*time.Hour {
			delete(e.st.MediaNotified, k)
		}
	}
	if len(e.st.Handled) > 500 {
		e.st.Handled = e.st.Handled[len(e.st.Handled)-500:]
	}
	for id, t := range e.botSent {
		if now.Sub(t) > time.Hour {
			delete(e.botSent, id)
		}
	}
	e.st.BotSent = make(map[string]time.Time, len(e.botSent))
	for id, t := range e.botSent {
		e.st.BotSent[id] = t
	}
}

// Resume reloads pending.json after a restart: recomputes remaining time and
// drops items older than max_age_minutes.
func (e *Engine) Resume() {
	data, err := os.ReadFile(filepath.Join(e.dir, "pending.json"))
	if err != nil {
		return
	}
	var f pendingFile
	if json.Unmarshal(data, &f) != nil {
		return
	}
	s := e.settings.Get()
	maxAge := time.Duration(s.MaxAgeMinutes) * time.Minute
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.clock.Now()
	for key, b := range f.Items {
		if b == nil || len(b.Msgs) == 0 || now.Sub(b.FirstAt) > maxAge {
			continue
		}
		b.Key = key
		if b.LastAt.IsZero() {
			b.LastAt = b.FirstAt
		}
		wait := b.FireAt.Sub(now)
		if wait < 5*time.Second {
			wait = 5*time.Second + time.Duration(e.rnd()*float64(10*time.Second))
		}
		e.pending[key] = b
		e.scheduleLocked(b, wait)
	}
	e.persistPendingLocked()
}

// ---------------------------------------------------------------------------
// Scheduling

func (e *Engine) scheduleLocked(b *batch, wait time.Duration) {
	if b.timer != nil {
		b.timer.Stop()
	}
	b.FireAt = e.clock.Now().Add(wait)
	key := b.Key
	b.timer = e.clock.AfterFunc(wait, func() { e.fire(key) })
}

func (e *Engine) initialDelay(s Settings) time.Duration {
	base := float64(s.DelaySeconds)
	if s.JitterPercent > 0 {
		base *= 1 + (e.rnd()*2-1)*float64(s.JitterPercent)/100
	}
	if base < 0 {
		base = 0
	}
	return time.Duration(base * float64(time.Second))
}

func (e *Engine) findPendingLocked(key string, aliases []string) *batch {
	if b := e.pending[key]; b != nil {
		return b
	}
	for _, b := range e.pending {
		for _, a := range aliases {
			if a == b.Key {
				return b
			}
			for _, ba := range b.Aliases {
				if a == ba {
					return b
				}
			}
		}
	}
	return nil
}

func (e *Engine) pausedLocked(key string, aliases []string) bool {
	now := e.clock.Now()
	for _, k := range append([]string{key}, aliases...) {
		if t, ok := e.st.Pauses[k]; ok && now.Before(t) {
			return true
		}
	}
	return false
}

func (e *Engine) handledLocked(id string) bool {
	for _, h := range e.st.Handled {
		if h == id {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Inbound from strangers

// HandleStranger is called by a channel for a message from a sender that is NOT
// in allow_from. It never blocks on the LLM.
func (e *Engine) HandleStranger(in Incoming) Decision {
	s := e.settings.Get()
	if !s.Enabled {
		return DecDisabled
	}
	if in.IsFromMe {
		return DecFromMe
	}
	if in.IsSelf {
		return DecSelf
	}
	if !in.IsDirect {
		return DecNotDirect
	}
	r := e.Resolve(in.Channel)
	key, aliases := Canon(in.SenderID, r)
	if key == "" {
		return DecNotDirect
	}
	if e.exclude.Contains(in.SenderID, r) {
		e.mu.Lock()
		if b := e.findPendingLocked(key, aliases); b != nil {
			e.dropLocked(b)
		}
		e.mu.Unlock()
		return DecExcluded
	}
	text := strings.TrimSpace(in.Text)
	if text == "" && !in.IsMedia {
		return DecEmpty
	}
	if in.IsMedia && text == "" && s.MediaReply != "text_only_once" {
		return DecMediaIgnore
	}
	if r := []rune(text); len(r) > s.MaxInputChars {
		text = string(r[:s.MaxInputChars])
	}
	now := e.clock.Now()
	at := in.At
	if at.IsZero() || at.After(now) {
		at = now
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.pausedLocked(key, aliases) {
		return DecPaused
	}
	if in.Message != "" {
		if e.handledLocked(in.Channel + ":" + in.Message) {
			return DecDuplicate
		}
		e.st.Handled = append(e.st.Handled, in.Channel+":"+in.Message)
	}
	if in.IsMedia && text == "" {
		if t, ok := e.st.MediaNotified[key]; ok && now.Sub(t) < 24*time.Hour {
			e.persistStateLocked()
			return DecMediaIgnore
		}
	}
	m := pendingMsg{ID: in.Message, Text: text, Media: in.IsMedia && text == "", At: at}
	b := e.findPendingLocked(key, aliases)
	if (b == nil && len(e.pending) >= maxPendingChats) || (b != nil && len(b.Msgs) >= maxBatchMsgs) {
		logger.WarnCF("persona", "flood guard: message dropped", map[string]any{"chat": mask(key), "waiting_chats": len(e.pending)})
		return DecFlood
	}
	if b == nil {
		b = &batch{
			Key: key, Aliases: aliases, Channel: in.Channel, ChatID: in.ChatID, SenderID: in.SenderID,
			Name: sanitizeName(in.Name), FirstAt: now, LastAt: now,
			HardAt: now.Add(time.Duration(float64(s.DelaySeconds) * s.MaxWaitMultiplier * float64(time.Second))),
		}
		b.Msgs = []pendingMsg{m}
		e.pending[key] = b
		e.scheduleLocked(b, e.initialDelay(s))
	} else {
		b.Msgs = append(b.Msgs, m)
		if b.Name == "" {
			b.Name = sanitizeName(in.Name)
		}
		b.LastAt = now // the debounce in fire() waits for the sender to go quiet
	}
	e.persistPendingLocked()
	e.persistStateLocked()
	return DecQueued
}

func sanitizeName(n string) string {
	n = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, strings.TrimSpace(n))
	if r := []rune(n); len(r) > 40 {
		n = string(r[:40])
	}
	return n
}

func (e *Engine) dropLocked(b *batch) {
	if b.timer != nil {
		b.timer.Stop()
	}
	delete(e.pending, b.Key)
	e.persistPendingLocked()
}

// ---------------------------------------------------------------------------
// Owner messages

// HandleOwn is called for every message sent by the owner's account.
// Messages whose id the bot itself sent are ignored (echo).
func (e *Engine) HandleOwn(ev OwnEvent) {
	e.mu.Lock()
	if _, isBot := e.botSent[ev.Message]; isBot && ev.Message != "" {
		e.mu.Unlock()
		return
	}
	if !ev.IsDirect {
		e.mu.Unlock()
		return
	}
	if ev.IsSelf { // talking to the agent in the self-chat: never a reply to a stranger, no pause
		e.mu.Unlock()
		if e.settings.Get().LearnConsent && strings.TrimSpace(ev.Text) != "" {
			e.recordSample(ev.Text)
		}
		return
	}
	r := e.Resolve(ev.Channel)
	key, aliases := Canon(ev.ChatID, r)
	if key == "" {
		e.mu.Unlock()
		return
	}
	s := e.settings.Get()
	now := e.clock.Now()
	at := ev.At
	if at.IsZero() || at.After(now) {
		at = now
	}
	until := at.Add(time.Duration(s.PauseAfterOwnerHours * float64(time.Hour)))
	for _, k := range append([]string{key}, aliases...) {
		e.st.OwnerLast[k] = at
		if until.After(e.st.Pauses[k]) {
			e.st.Pauses[k] = until
		}
	}
	if b := e.findPendingLocked(key, aliases); b != nil && !at.Before(b.FirstAt) {
		logger.InfoCF("persona", "owner replied, cancelling AI reply", map[string]any{"chat": mask(key)})
		e.dropLocked(b)
	}
	e.persistStateLocked()
	e.mu.Unlock()
	if s.LearnConsent && strings.TrimSpace(ev.Text) != "" {
		e.recordSample(ev.Text)
	}
}

func (e *Engine) ownerRepliedSince(b *batch) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, k := range append([]string{b.Key}, b.Aliases...) {
		if t, ok := e.st.OwnerLast[k]; ok && !t.Before(b.FirstAt) {
			return true
		}
	}
	return false
}

func (e *Engine) markBot(id string) {
	e.mu.Lock()
	e.botSent[id] = e.clock.Now()
	e.mu.Unlock()
}

// ---------------------------------------------------------------------------
// Firing

func (e *Engine) fire(key string) {
	e.mu.Lock()
	b := e.pending[key]
	if b == nil {
		e.mu.Unlock()
		return
	}
	// Debounce: if the sender wrote a moment ago (3-4 short messages in a row),
	// wait until they have been quiet for 6-10 s, then answer once for all of them.
	// The overall wait is still capped by HardAt.
	if st := e.settings.Get(); st.DebounceMaxSec > 0 {
		q := time.Duration((float64(st.DebounceMinSec) + e.rnd()*float64(st.DebounceMaxSec-st.DebounceMinSec)) * float64(time.Second))
		now := e.clock.Now()
		if quiet := now.Sub(b.LastAt); quiet < q && now.Before(b.HardAt) {
			wait := q - quiet
			if now.Add(wait).After(b.HardAt) {
				wait = b.HardAt.Sub(now)
			}
			e.scheduleLocked(b, wait+time.Millisecond)
			e.persistPendingLocked()
			e.mu.Unlock()
			return
		}
	}
	delete(e.pending, key)
	e.persistPendingLocked()
	e.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	e.process(ctx, b)
}

func (e *Engine) requeue(b *batch, wait time.Duration, s Settings) bool {
	maxAge := time.Duration(s.MaxAgeMinutes) * time.Minute
	if e.clock.Now().Add(wait).Sub(b.FirstAt) > maxAge {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if ex := e.pending[b.Key]; ex != nil {
		ex.Msgs = append(b.Msgs, ex.Msgs...)
		ex.FirstAt = b.FirstAt
		e.persistPendingLocked()
		return true
	}
	e.pending[b.Key] = b
	e.scheduleLocked(b, wait+time.Second)
	e.persistPendingLocked()
	return true
}

func (e *Engine) process(ctx context.Context, b *batch) {
	started := e.clock.Now()
	s := e.settings.Get()
	lg := map[string]any{"chat": mask(b.Key)}
	if !s.Enabled {
		return
	}
	tr := e.transport(b.Channel)
	var r Resolver
	if tr != nil {
		r = tr
	}
	e.mu.Lock()
	probe := e.agentProbe
	e.mu.Unlock()
	if probe != nil && !probe() {
		// ON but the restricted agent could not start (e.g. unknown model name):
		// say so once an hour instead of failing every reply.
		e.mu.Lock()
		warn := e.clock.Now().Sub(e.lastAgentWarn) > time.Hour
		if warn {
			e.lastAgentWarn = e.clock.Now()
		}
		status := e.agentStatus
		e.mu.Unlock()
		logger.ErrorCF("persona", "persona is ON but its agent is not running; reply dropped", map[string]any{"status": status})
		if warn {
			e.notifyOwner(ctx, s, "Persona is ON but cannot reply: agent not running ("+status+"). Fix with /persona set model <name> or /persona off.")
		}
		return
	}
	if tr == nil {
		// The channel is not connected yet (e.g. right after a restart): try again
		// shortly instead of losing the reply. Gives up after max_age_minutes.
		if e.requeue(b, 20*time.Second, s) {
			logger.InfoCF("persona", "channel not ready, retrying shortly", lg)
		}
		return
	}
	if e.exclude.Contains(b.SenderID, r) {
		return
	}
	if e.ownerRepliedSince(b) {
		logger.InfoCF("persona", "owner already replied; sending nothing", lg)
		return
	}
	v := e.limits.Allow(b.Key, s)
	if !v.OK {
		if v.RetryAfter > 0 && e.requeue(b, v.RetryAfter, s) {
			logger.InfoCF("persona", "reply postponed", map[string]any{"chat": mask(b.Key), "reason": v.Reason})
			return
		}
		logger.InfoCF("persona", "reply dropped by limits", map[string]any{"chat": mask(b.Key), "reason": v.Reason})
		return
	}

	// "typing..." starts now, while the reply is being prepared (never instant).
	if tr != nil {
		_ = tr.SendTyping(ctx, b.ChatID, true)
		// Whatever happens next (guard drop, error, owner replied), never leave
		// "typing..." hanging in the stranger's chat.
		defer func() { _ = tr.SendTyping(context.Background(), b.ChatID, false) }()
	}
	var texts []string
	for _, m := range b.Msgs {
		if !m.Media && m.Text != "" {
			texts = append(texts, m.Text)
		}
	}
	var reply string
	var vars PromptVars
	media := len(texts) == 0
	if media {
		reply = s.MediaReplyText
	} else {
		e.mu.Lock()
		resp := e.responder
		e.mu.Unlock()
		if resp == nil {
			logger.WarnCF("persona", "no responder configured; dropping", lg)
			return
		}
		vars = e.buildVars(b)
		incoming := strings.Join(texts, "\n")
		if rs := []rune(incoming); len(rs) > s.MaxInputChars*4 { // keep the newest part
			incoming = string(rs[len(rs)-s.MaxInputChars*4:])
		}
		out, err := resp.Reply(ctx, ReplyRequest{
			Channel: b.Channel, ChatID: b.ChatID, SenderKey: b.Key, SenderID: b.SenderID,
			DisplayName: b.Name, Text: incoming, Settings: s, Vars: vars,
		})
		if err != nil {
			opened := e.limits.RecordFailure(s)
			logger.WarnCF("persona", "persona LLM error", map[string]any{
				"chat": mask(b.Key), "error": scrubErr(err, e.scanner), "breaker_opened": opened})
			if opened {
				e.notifyOwner(ctx, s, fmt.Sprintf("Persona paused for %d min: repeated errors.", s.BreakerPauseMin))
			}
			return
		}
		e.limits.RecordSuccess()
		reply = out
	}
	reply = CleanReply(reply, s.MaxReplyChars)
	if reply == "" {
		return
	}
	if e.scanner.Contains(reply) {
		logger.WarnCF("persona", "reply blocked: looked like a secret", lg)
		e.notifyOwner(ctx, s, "Persona blocked a reply that looked like it contained a secret. Nothing was sent.")
		return
	}
	if !media {
		whole := strings.ReplaceAll(strings.ReplaceAll(reply, "<|[SPLIT]|>", " "), s.SplitMarker, " ")
		if ok, why := CheckReply(whole, e.groundingText(strings.Join(texts, "\n"), vars), s); !ok {
			logger.WarnCF("persona", "reply blocked by guard", map[string]any{"chat": mask(b.Key), "reason": why})
			if s.Fallback == "" {
				return
			}
			reply = s.Fallback
		}
	}
	parts := SplitReply(reply, s.SplitMarker, s.MaxParts)
	if len(parts) == 0 {
		return
	}
	hash := TextHash(strings.Join(parts, "\n"))
	if e.limits.DuplicateToOthers(b.Key, hash) {
		logger.InfoCF("persona", "reply dropped: identical text already sent to others", lg)
		return
	}
	parts[len(parts)-1] = ApplyDisclosure(parts[len(parts)-1], s)
	if err := e.send(ctx, b, tr, parts, hash, s, started); err != nil {
		return
	}
	if media {
		e.mu.Lock()
		e.st.MediaNotified[b.Key] = e.clock.Now()
		e.persistStateLocked()
		e.mu.Unlock()
	}
	name := b.Name
	if name == "" {
		name = "+" + strings.TrimPrefix(b.Key, "lid:")
	}
	e.notifyOwner(ctx, s, fmt.Sprintf("AI replied to %s: %s", name, truncate(strings.Join(parts, " || "), 120)))
}

func scrubErr(err error, sc *SecretScanner) string {
	msg := err.Error()
	if sc != nil {
		for _, v := range sc.values {
			msg = strings.ReplaceAll(msg, v, "[redacted]")
		}
	}
	return truncate(msg, 300)
}

func truncate(s string, n int) string {
	r := []rune(strings.ReplaceAll(s, "\n", " "))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n]) + "..."
}

func (e *Engine) notifyOwner(ctx context.Context, s Settings, text string) {
	e.mu.Lock()
	n := e.notifier
	e.mu.Unlock()
	if n == nil || !s.NotifyOwner || s.NotifyChannel == "" || s.NotifyChatID == "" {
		return
	}
	if err := n(ctx, s.NotifyChannel, s.NotifyChatID, text); err != nil {
		logger.WarnCF("persona", "owner notification failed", map[string]any{"error": err.Error()})
	}
}

// send paces, types, re-checks the owner, sends and records. One at a time
// across all chats (WhatsApp-friendly, no bursts).
func (e *Engine) send(ctx context.Context, b *batch, tr Transport, parts []string, hash string, s Settings, started time.Time) error {
	if tr == nil {
		logger.WarnCF("persona", "transport not available; dropping", map[string]any{"channel": b.Channel})
		return fmt.Errorf("no transport")
	}
	e.sendMu.Lock()
	defer e.sendMu.Unlock()

	// Global gap between any two persona sends (WhatsApp-friendly, no bursts).
	gap := time.Duration(float64(s.SendGapMinSec)*float64(time.Second) +
		e.rnd()*float64(s.SendGapMaxSec-s.SendGapMinSec)*float64(time.Second))
	if !e.lastSend.IsZero() {
		if wait := e.lastSend.Add(gap).Sub(e.clock.Now()); wait > 0 {
			e.sleep(ctx, wait)
		}
	}
	sent := 0
	for i, text := range parts {
		if e.ownerRepliedSince(b) {
			_ = tr.SendTyping(ctx, b.ChatID, false)
			return fmt.Errorf("owner replied")
		}
		// First message: a random 5-15 s "typing..." counted from when the reply
		// started (generation time counts), never an instant answer. Further
		// messages of the same reply: a short typing pause.
		var wait time.Duration
		if i == 0 {
			total := time.Duration((float64(s.ReplyDelayMinSec) + e.rnd()*float64(s.ReplyDelayMaxSec-s.ReplyDelayMinSec)) * float64(time.Second))
			wait = total - e.clock.Now().Sub(started)
			if wait < 0 {
				wait = 0
			}
			if s.ReplyDelayMaxSec > 0 && wait < 1500*time.Millisecond {
				wait = 1500 * time.Millisecond
			}
		} else {
			wait = time.Duration(1500+e.rnd()*2500) * time.Millisecond
		}
		e.typeFor(ctx, tr, b.ChatID, wait)
		if e.ownerRepliedSince(b) {
			_ = tr.SendTyping(ctx, b.ChatID, false)
			return fmt.Errorf("owner replied")
		}
		id := tr.NewMessageID()
		e.markBot(id) // register BEFORE sending: the echo can arrive before SendMessage returns
		err := tr.SendText(ctx, b.ChatID, id, text)
		_ = tr.SendTyping(ctx, b.ChatID, false)
		if err != nil {
			opened := e.limits.RecordFailure(s)
			logger.WarnCF("persona", "send failed", map[string]any{
				"chat": mask(b.Key), "error": scrubErr(err, e.scanner), "breaker_opened": opened})
			if sent == 0 {
				return err
			}
			break
		}
		sent++
	}
	e.lastSend = e.clock.Now()
	e.limits.RecordReply(b.Key, hash)
	e.mu.Lock()
	e.persistStateLocked()
	e.mu.Unlock()
	logger.InfoCF("persona", "AI reply sent", map[string]any{"chat": mask(b.Key), "messages": sent})
	return nil
}

// typeFor shows "typing..." for d, re-sending the composing state every few
// seconds because WhatsApp clears it after a short while.
func (e *Engine) typeFor(ctx context.Context, tr Transport, chatID string, d time.Duration) {
	for d > 0 {
		step := d
		if step > 8*time.Second {
			step = 8 * time.Second
		}
		_ = tr.SendTyping(ctx, chatID, true)
		e.sleep(ctx, step)
		d -= step
	}
}

// ---------------------------------------------------------------------------
// Owner-facing control API (used by commands and the persona_admin tool)

// SetEnabled flips the feature on/off and persists it.
func (e *Engine) SetEnabled(on bool) error {
	if err := e.settings.Update(func(s *Settings) { s.Enabled = on }); err != nil {
		return err
	}
	if !on {
		e.mu.Lock()
		for _, b := range e.pending {
			if b.timer != nil {
				b.timer.Stop()
			}
		}
		e.pending = map[string]*batch{}
		e.persistPendingLocked()
		e.mu.Unlock()
	}
	return nil
}

// ExcludeAdd adds numbers (free text) and cancels matching pending replies.
func (e *Engine) ExcludeAdd(text string) (ChangeResult, error) {
	res, err := e.exclude.Add(text)
	e.purgeExcluded()
	return res, err
}

// ExcludeRemove removes numbers (free text).
func (e *Engine) ExcludeRemove(text string) (ChangeResult, error) { return e.exclude.Remove(text) }

func (e *Engine) purgeExcluded() {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, b := range e.pending {
		if e.exclude.Contains(b.SenderID, e.Resolve(b.Channel)) {
			e.dropLocked(b)
		}
	}
}

// Pause silences the AI for a number for the given hours (0 clears the pause).
func (e *Engine) Pause(numberText string, hours float64) (string, error) {
	nums, bad := ParseNumberList(numberText)
	if len(nums) == 0 {
		return "", fmt.Errorf("no valid number in %q (invalid: %s)", numberText, strings.Join(bad, ", "))
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.clock.Now()
	var done []string
	for _, n := range nums {
		if hours <= 0 {
			delete(e.st.Pauses, n)
			done = append(done, n+" resumed")
		} else {
			e.st.Pauses[n] = now.Add(time.Duration(hours * float64(time.Hour)))
			if b := e.findPendingLocked(n, []string{n}); b != nil {
				e.dropLocked(b)
			}
			done = append(done, fmt.Sprintf("%s paused %.4g h", n, hours))
		}
	}
	e.persistStateLocked()
	return strings.Join(done, "\n"), nil
}

// Status returns a short owner-readable status.
func (e *Engine) Status() string {
	s := e.settings.Get()
	e.mu.Lock()
	pend := len(e.pending)
	paused := 0
	now := e.clock.Now()
	for _, t := range e.st.Pauses {
		if now.Before(t) {
			paused++
		}
	}
	e.mu.Unlock()
	h, d := e.limits.Counts()
	nums, lids := e.exclude.List()
	state := "OFF"
	if s.Enabled {
		state = "ON"
	}
	model := s.Model
	if model == "" {
		model = "(default model)"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Persona: %s\n", state)
	fmt.Fprintf(&b, "Delay: %ds (+/-%d%%), pause after my reply: %.4g h\n", s.DelaySeconds, s.JitterPercent, s.PauseAfterOwnerHours)
	fmt.Fprintf(&b, "Model: %s\nTools: %s\n", model, strings.Join(EffectiveTools(s.Tools), ", "))
	e.mu.Lock()
	as := e.agentStatus
	e.mu.Unlock()
	if as != "" {
		fmt.Fprintf(&b, "Persona agent: %s\n", as)
	}
	fmt.Fprintf(&b, "Debounce %d-%ds quiet, typing delay %d-%ds before replying, groups ignored: %v (persona never handles groups/status)\n",
		s.DebounceMinSec, s.DebounceMaxSec, s.ReplyDelayMinSec, s.ReplyDelayMaxSec, s.IgnoreGroups)
	fmt.Fprintf(&b, "Temperature %.2g, max %d message(s) per reply, fallback reply: %v, learn target: %s\n",
		s.Temperature, s.MaxParts, s.Fallback != "", s.LearnTarget)
	if lv := e.LiveText(); lv != "" {
		fmt.Fprintf(&b, "Live status: %s\n", lv)
	}
	fmt.Fprintf(&b, "Waiting to reply: %d chat(s), paused chats: %d\n", pend, paused)
	fmt.Fprintf(&b, "AI replies: %d in last hour (max %d), %d in last day (max %d)\n", h, s.GlobalPerHour, d, s.GlobalPerDay)
	fmt.Fprintf(&b, "Excluded: %d number(s), %d LID(s)\n", len(nums), len(lids))
	if until := e.limits.BreakerOpenUntil(); !until.IsZero() {
		fmt.Fprintf(&b, "Circuit breaker OPEN until %s\n", until.Format("15:04"))
	}
	fmt.Fprintf(&b, "Notify me: %v, learn consent: %v\n", s.NotifyOwner, s.LearnConsent)
	if ReadProfile(e.dir) == "" {
		b.WriteString("PROFILE.md: missing/empty (replies will be very generic)\n")
	}
	if w := ProfileWarning(e.dir); w != "" {
		b.WriteString(w + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// ProfileWarning returns a warning when PROFILE.md looks like it holds secrets.
func ProfileWarning(dir string) string {
	if LooksLikeSecret(ReadProfile(dir)) {
		return "WARNING: PROFILE.md looks like it contains a key/token/password. Remove it: the profile is sent to the LLM."
	}
	return ""
}

// ---------------------------------------------------------------------------
// Wiring helpers used by pkg/agent

// SetDrafter plugs in the tone-study completion (persona model, no tools).
func (e *Engine) SetDrafter(d Drafter) {
	e.mu.Lock()
	e.drafter = d
	e.mu.Unlock()
}

// SetAgentStatus records whether the restricted agent is running (for /persona status).
func (e *Engine) SetAgentStatus(s string) {
	e.mu.Lock()
	e.agentStatus = s
	e.mu.Unlock()
}

// SetNeedsAgent registers a probe telling whether the persona agent exists.
func (e *Engine) SetNeedsAgent(probe func() bool) {
	e.mu.Lock()
	e.agentProbe = probe
	e.mu.Unlock()
}

// AgentRunning reports whether the persona agent currently exists.
func (e *Engine) AgentRunning() bool {
	e.mu.Lock()
	p := e.agentProbe
	e.mu.Unlock()
	return p != nil && p()
}

// AddSecretFile registers another config file whose credential values must
// never appear in a reply.
func (e *Engine) AddSecretFile(path string) { e.scanner.CollectFromFile(path) }

// LearnNow drafts a PROFILE.md proposal with the configured drafter.
func (e *Engine) LearnNow(ctx context.Context) (string, error) {
	e.mu.Lock()
	d := e.drafter
	e.mu.Unlock()
	return e.Learn(ctx, d)
}

// AgentStatus returns the last known state of the restricted agent.
func (e *Engine) AgentStatus() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.agentStatus
}

// ReloadFiles re-reads settings.json and exclude.json (after hand edits).
// Broken files keep the current values.
func (e *Engine) ReloadFiles() []string {
	var problems []string
	if err := e.settings.Reload(); err != nil {
		problems = append(problems, err.Error())
	}
	if err := e.exclude.Reload(); err != nil {
		problems = append(problems, "exclude.json: "+err.Error())
	}
	return problems
}

// IsOwner reports whether a command sender may manage the feature.
// With no owners configured every (already allowed) sender may.
func (e *Engine) IsOwner(channel, senderID string) bool {
	owners := e.settings.Get().Owners
	if len(owners) == 0 {
		return true
	}
	return containsStr(owners, ownerKey(channel, senderID))
}

func ownerKey(channel, senderID string) string {
	return strings.ToLower(strings.TrimSpace(channel) + "|" + strings.TrimSpace(senderID))
}

func containsStr(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// AddOwner registers channel|sender as an owner.
func (e *Engine) AddOwner(channel, senderID string) error {
	if strings.TrimSpace(senderID) == "" {
		return fmt.Errorf("cannot identify you on this channel")
	}
	k := ownerKey(channel, senderID)
	return e.settings.Update(func(s *Settings) {
		if !containsStr(s.Owners, k) {
			s.Owners = append(s.Owners, k)
		}
	})
}

// RemoveOwner removes an owner entry (exact "channel|id").
func (e *Engine) RemoveOwner(entry string) error {
	entry = strings.ToLower(strings.TrimSpace(entry))
	return e.settings.Update(func(s *Settings) {
		var out []string
		for _, o := range s.Owners {
			if o != entry {
				out = append(out, o)
			}
		}
		s.Owners = out
	})
}

// SetBuild records the version string of the running binary.
func (e *Engine) SetBuild(b string) {
	e.mu.Lock()
	e.build = b
	e.mu.Unlock()
}

// Diag is a self-check the owner can run from chat: which build runs, whether
// the folder is writable, whether the agent and WhatsApp are up.
func (e *Engine) Diag() string {
	s := e.settings.Get()
	e.mu.Lock()
	build, as := e.build, e.agentStatus
	e.mu.Unlock()
	yn := func(b bool) string {
		if b {
			return "yes"
		}
		return "NO"
	}
	var b strings.Builder
	b.WriteString("Persona diagnostics\n")
	fmt.Fprintf(&b, "Build: %s\n", orDefault(build, "unknown"))
	fmt.Fprintf(&b, "Features in this build: %s\n", orDefault(strings.Join(Features(), ", "), "(none noted)"))
	probe := filepath.Join(e.dir, ".write-test")
	werr := os.WriteFile(probe, []byte("ok"), 0o600)
	_ = os.Remove(probe)
	fmt.Fprintf(&b, "Folder: %s (writable: %s)\n", e.dir, yn(werr == nil))
	fmt.Fprintf(&b, "Feature enabled: %s | persona agent: %s\n", yn(s.Enabled), orDefault(as, "(not built yet)"))
	fmt.Fprintf(&b, "WhatsApp connected to the persona: %s\n", yn(TransportConnected("whatsapp")))
	nums, lids := e.exclude.List()
	fmt.Fprintf(&b, "PROFILE.md: %d bytes | learned notes: %d bytes | excluded: %d | samples: %d\n",
		len(ReadProfile(e.dir)), len(ReadLearned(e.dir)), len(nums)+len(lids), e.SampleCount())
	fmt.Fprintf(&b, "Owner lock: %s\n", yn(len(s.Owners) > 0))
	if !s.Enabled {
		b.WriteString("Hint: it is OFF. Turn on with /persona on\n")
	}
	if s.Enabled && ReadProfile(e.dir) == "" {
		b.WriteString("Hint: PROFILE.md is empty. Paste it with /persona profile set <text>\n")
	}
	b.WriteString("Hint: replies go only to people who are NOT in allow_from (an empty allow_from = everyone is allowed = persona never triggers).")
	return b.String()
}
