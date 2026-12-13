// Package persona implements a restricted "auto-reply as the owner" assistant
// for strangers who message the owner on WhatsApp.
//
// The package is deliberately self-contained: it does not import the agent loop
// or any channel. Channels feed it events (Engine.HandleStranger / HandleOwn),
// and the agent package plugs in a Responder that runs the restricted
// "persona" agent. All state lives under <workspace>/persona/.
package persona

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Settings is persisted in <workspace>/persona/settings.json. It is owned by
// this feature (the host may regenerate config.json on every boot).
type Settings struct {
	Enabled bool `json:"enabled"`

	// Timing.
	DelaySeconds         int     `json:"delay_seconds"`           // wait before the AI answers (default 240)
	JitterPercent        int     `json:"jitter_percent"`          // +/- random jitter on the delay
	MaxWaitMultiplier    float64 `json:"max_wait_multiplier"`     // total batching wait cap = delay * this
	PauseAfterOwnerHours float64 `json:"pause_after_owner_hours"` // AI silent in a chat after the owner wrote there
	MaxAgeMinutes        int     `json:"max_age_minutes"`         // drop pending items older than this on restart

	// Model / tools.
	Model string   `json:"model"` // name of a configured model (model_list)
	Tools []string `json:"tools"` // intersected with the hard allowlist in code

	// Message handling.
	MediaReply         string `json:"media_reply"`         // "ignore" | "text_only_once"
	MediaReplyText     string `json:"media_reply_text"`    // canned line for media
	DisclosureText     string `json:"disclosure_text"`     // empty = never disclose (default)
	DisclosurePosition string `json:"disclosure_position"` // "prefix" | "suffix"
	MaxInputChars      int    `json:"max_input_chars"`     // per incoming message
	MaxOutputTokens    int    `json:"max_output_tokens"`   // LLM output cap
	MaxReplyChars      int    `json:"max_reply_chars"`     // hard cap on the sent text
	HistoryWindow      int    `json:"history_window"`      // messages before the session is summarised

	// Abuse / WhatsApp-risk control.
	CooldownSeconds  int  `json:"cooldown_seconds"`    // min gap between AI replies to one sender
	PerSenderPerHour int  `json:"per_sender_per_hour"` //
	PerSenderPerDay  int  `json:"per_sender_per_day"`  //
	GlobalPerHour    int  `json:"global_per_hour"`     //
	GlobalPerDay     int  `json:"global_per_day"`      //
	SendGapMinSec    int  `json:"send_gap_min_sec"`    // min pause between any two persona sends
	SendGapMaxSec    int  `json:"send_gap_max_sec"`    //
	ReplyDelayMinSec int  `json:"reply_delay_min_sec"` // never answer instantly: typing... for a random time in [min,max]
	ReplyDelayMaxSec int  `json:"reply_delay_max_sec"`
	DebounceMinSec   int  `json:"debounce_min_sec"` // wait until the sender has been quiet for a random 6-10 s, then answer once
	DebounceMaxSec   int  `json:"debounce_max_sec"`
	IgnoreGroups     bool `json:"ignore_groups"`     // WhatsApp: drop group messages entirely (persona never handles groups anyway)
	BreakerFailures  int  `json:"breaker_failures"`  // consecutive LLM/send errors that open the breaker
	BreakerPauseMin  int  `json:"breaker_pause_min"` // how long the breaker stays open

	// Output shaping and hallucination guards (code-level, not just prompt).
	SplitMarker  string   `json:"split_marker"`   // "||" in a reply = send as separate messages
	MaxParts     int      `json:"max_parts"`      // max messages per reply
	Fallback     string   `json:"fallback_reply"` // sent instead of a reply that fails a guard ("" = send nothing)
	BlockedWords []string `json:"blocked_words"`  // a reply containing any of these is not sent
	RomanOnly    bool     `json:"roman_only"`     // block replies containing Devanagari script
	Temperature  float64  `json:"temperature"`    // low = fewer inventions (applied when the agent is rebuilt)

	// Owner notification (one-line summary after each AI reply).
	NotifyOwner   bool   `json:"notify_owner"`
	NotifyChannel string `json:"notify_channel"`
	NotifyChatID  string `json:"notify_chat_id"`

	// Owners allowed to run /persona (entries "channel|sender id"). Empty = every
	// allowed sender may (they already passed allow_from).
	Owners []string `json:"owners"`

	// Consent: the owner allows analysing own sent messages to draft PROFILE.md.
	LearnConsent bool `json:"learn_consent"`
	// Daily profile update from the owner's messages: "off" | "propose" | "apply".
	LearnDaily         string   `json:"learn_daily"`
	LearnHour          int      `json:"learn_hour"`           // local hour (0-23) of the daily run
	LearnUTCOffsetMin  int      `json:"learn_utc_offset_min"` // 330 = India (IST)
	LearnMinNew        int      `json:"learn_min_new"`        // skip the run with fewer new messages
	LearnChannels      []string `json:"learn_channels"`       // channels where the owner's messages TO THE BOT are learned
	LearnTarget        string   `json:"learn_target"`         // "learned" (PROFILE.learned.md, style only) | "profile" (PROFILE.md)
	LearnNotifyChannel string   `json:"learn_notify_channel"`
	LearnNotifyChatID  string   `json:"learn_notify_chat_id"`
}

// DefaultSettings returns safe defaults (feature OFF).
func DefaultSettings() Settings {
	return Settings{
		Enabled:              false,
		DelaySeconds:         240,
		JitterPercent:        20,
		MaxWaitMultiplier:    2,
		PauseAfterOwnerHours: 6,
		MaxAgeMinutes:        30,
		Tools:                []string{}, // none: live status, schedule and contact notes are put in the prompt (cheapest for a small model)
		MediaReply:           "ignore",
		MediaReplyText:       "I can only read text messages here - please type it out.",
		DisclosurePosition:   "suffix",
		MaxInputChars:        1500,
		MaxOutputTokens:      400,
		MaxReplyChars:        600,
		HistoryWindow:        10,
		CooldownSeconds:      60,
		PerSenderPerHour:     3,
		PerSenderPerDay:      6,
		GlobalPerHour:        10,
		GlobalPerDay:         60,
		SendGapMinSec:        3,
		SendGapMaxSec:        8,
		ReplyDelayMinSec:     5,
		ReplyDelayMaxSec:     15,
		DebounceMinSec:       6,
		DebounceMaxSec:       10,
		BreakerFailures:      3,
		BreakerPauseMin:      15,
		SplitMarker:          "||",
		MaxParts:             2,
		Temperature:          0.3,
		LearnTarget:          "learned",
		LearnDaily:           "off",
		LearnHour:            4,
		LearnUTCOffsetMin:    330,
		LearnMinNew:          5,
		LearnChannels:        []string{"telegram"},
	}
}

// Normalize clamps values into sane ranges.
func (s *Settings) Normalize() {
	d := DefaultSettings()
	clampI := func(v *int, lo, hi, def int) {
		if *v == 0 && def != 0 {
			*v = def
		}
		if *v < lo {
			*v = lo
		}
		if *v > hi {
			*v = hi
		}
	}
	clampI(&s.DelaySeconds, 0, 6*3600, 0) // 0 is allowed (the debounce and typing delay still apply)
	clampI(&s.JitterPercent, 0, 90, 0)
	clampI(&s.MaxAgeMinutes, 1, 24*60, d.MaxAgeMinutes)
	clampI(&s.MaxInputChars, 50, 8000, d.MaxInputChars)
	clampI(&s.MaxOutputTokens, 50, 4000, d.MaxOutputTokens)
	clampI(&s.MaxReplyChars, 50, 4000, d.MaxReplyChars)
	clampI(&s.HistoryWindow, 2, 100, d.HistoryWindow)
	clampI(&s.CooldownSeconds, 0, 86400, 0)
	clampI(&s.PerSenderPerHour, 1, 100, d.PerSenderPerHour)
	clampI(&s.PerSenderPerDay, 1, 1000, d.PerSenderPerDay)
	clampI(&s.GlobalPerHour, 1, 1000, d.GlobalPerHour)
	clampI(&s.GlobalPerDay, 1, 10000, d.GlobalPerDay)
	clampI(&s.SendGapMinSec, 0, 600, 0)
	clampI(&s.SendGapMaxSec, 0, 600, 0)
	clampI(&s.ReplyDelayMinSec, 0, 120, 0)
	clampI(&s.ReplyDelayMaxSec, 0, 120, 0)
	clampI(&s.DebounceMinSec, 0, 120, 0)
	clampI(&s.DebounceMaxSec, 0, 120, 0)
	clampI(&s.BreakerFailures, 1, 50, d.BreakerFailures)
	clampI(&s.BreakerPauseMin, 1, 24*60, d.BreakerPauseMin)
	if s.SendGapMaxSec < s.SendGapMinSec {
		s.SendGapMaxSec = s.SendGapMinSec
	}
	if s.ReplyDelayMaxSec < s.ReplyDelayMinSec {
		s.ReplyDelayMaxSec = s.ReplyDelayMinSec
	}
	if s.DebounceMaxSec < s.DebounceMinSec {
		s.DebounceMaxSec = s.DebounceMinSec
	}
	if s.MaxWaitMultiplier < 1 {
		s.MaxWaitMultiplier = 1
	}
	if s.MaxWaitMultiplier > 10 {
		s.MaxWaitMultiplier = 10
	}
	if s.PauseAfterOwnerHours < 0 {
		s.PauseAfterOwnerHours = 0
	}
	if s.PauseAfterOwnerHours > 24*30 {
		s.PauseAfterOwnerHours = 24 * 30
	}
	switch strings.ToLower(s.MediaReply) {
	case "text_only_once":
		s.MediaReply = "text_only_once"
	default:
		s.MediaReply = "ignore"
	}
	if s.DisclosurePosition != "prefix" {
		s.DisclosurePosition = "suffix"
	}
	if strings.TrimSpace(s.MediaReplyText) == "" {
		s.MediaReplyText = d.MediaReplyText
	}
	switch strings.ToLower(strings.TrimSpace(s.LearnDaily)) {
	case "propose":
		s.LearnDaily = "propose"
	case "apply", "on":
		s.LearnDaily = "apply"
	default:
		s.LearnDaily = "off"
	}
	if s.LearnHour < 0 {
		s.LearnHour = 0
	}
	if s.LearnHour > 23 {
		s.LearnHour = 23
	}
	if s.LearnUTCOffsetMin < -720 {
		s.LearnUTCOffsetMin = -720
	}
	if s.LearnUTCOffsetMin > 840 {
		s.LearnUTCOffsetMin = 840
	}
	if s.LearnMinNew < 1 {
		s.LearnMinNew = 1
	}
	s.LearnChannels = normalizeNames(s.LearnChannels)
	if strings.ToLower(strings.TrimSpace(s.LearnTarget)) == "profile" {
		s.LearnTarget = "profile"
	} else {
		s.LearnTarget = "learned"
	}
	if strings.TrimSpace(s.SplitMarker) == "" {
		s.SplitMarker = "||"
	}
	if s.MaxParts < 1 {
		s.MaxParts = 1
	}
	if s.MaxParts > 4 {
		s.MaxParts = 4
	}
	if s.Temperature < 0 {
		s.Temperature = 0
	}
	if s.Temperature > 1 {
		s.Temperature = 1
	}
	s.Owners = normalizeNames(s.Owners)
	s.Fallback = strings.TrimSpace(s.Fallback)
	s.BlockedWords = cleanPhrases(s.BlockedWords)
	s.Model = strings.TrimSpace(s.Model)
	s.Tools = normalizeNames(s.Tools)
	s.DisclosureText = strings.TrimSpace(s.DisclosureText)
}

func cleanPhrases(in []string) []string {
	var out []string
	for _, p := range in {
		if p = strings.ToLower(strings.TrimSpace(p)); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func normalizeNames(in []string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(in))
	for _, n := range in {
		n = strings.ToLower(strings.TrimSpace(n))
		if n == "" {
			continue
		}
		if _, ok := seen[n]; ok {
			continue
		}
		seen[n] = struct{}{}
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// applyEnv applies optional PICOCLAW_PERSONA_* defaults. settings.json wins.
func applyEnv(s *Settings, getenv func(string) string) {
	if getenv == nil {
		getenv = os.Getenv
	}
	b := func(v string) (bool, bool) {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "1", "true", "yes", "on":
			return true, true
		case "0", "false", "no", "off":
			return false, true
		}
		return false, false
	}
	if v, ok := b(getenv("PICOCLAW_PERSONA_ENABLED")); ok {
		s.Enabled = v
	}
	if n, err := strconv.Atoi(strings.TrimSpace(getenv("PICOCLAW_PERSONA_DELAY_SECONDS"))); err == nil {
		s.DelaySeconds = n
	}
	if f, err := strconv.ParseFloat(strings.TrimSpace(getenv("PICOCLAW_PERSONA_PAUSE_AFTER_OWNER_HOURS")), 64); err == nil {
		s.PauseAfterOwnerHours = f
	}
	if n, err := strconv.Atoi(strings.TrimSpace(getenv("PICOCLAW_PERSONA_MAX_AGE_MINUTES"))); err == nil {
		s.MaxAgeMinutes = n
	}
	if v := strings.TrimSpace(getenv("PICOCLAW_PERSONA_MODEL")); v != "" {
		s.Model = v
	}
	if v := strings.TrimSpace(getenv("PICOCLAW_PERSONA_TOOLS")); v != "" {
		s.Tools = strings.Split(v, ",")
	}
	if v := strings.TrimSpace(getenv("PICOCLAW_PERSONA_DISCLOSURE_TEXT")); v != "" {
		s.DisclosureText = v
	}
	if v, ok := b(getenv("PICOCLAW_PERSONA_NOTIFY_OWNER")); ok {
		s.NotifyOwner = v
	}
	if v := strings.TrimSpace(getenv("PICOCLAW_PERSONA_MEDIA_REPLY")); v != "" {
		s.MediaReply = v
	}
}

// SettingsStore loads/saves Settings atomically and is safe for concurrent use.
type SettingsStore struct {
	mu     sync.RWMutex
	path   string
	getenv func(string) string
	cur    Settings
	loaded bool
}

// NewSettingsStore reads <dir>/settings.json (defaults -> env -> file).
func NewSettingsStore(dir string, getenv func(string) string) (*SettingsStore, error) {
	st := &SettingsStore{path: filepath.Join(dir, "settings.json"), getenv: getenv}
	if err := st.Reload(); err != nil {
		return st, err
	}
	return st, nil
}

// Reload re-reads the settings file. A corrupt file keeps defaults+env and
// returns the error (the feature then stays at safe defaults).
func (st *SettingsStore) Reload() error {
	s := DefaultSettings()
	applyEnv(&s, st.getenv)
	var rerr error
	data, err := os.ReadFile(st.path)
	switch {
	case err == nil:
		if jerr := json.Unmarshal(data, &s); jerr != nil {
			st.mu.RLock()
			loaded := st.loaded
			prev := st.cur
			st.mu.RUnlock()
			if loaded {
				// Runtime reload of a broken hand-edit: keep what is running.
				return fmt.Errorf("persona settings.json is invalid, keeping the current settings: %w", jerr)
			}
			_ = prev
			rerr = fmt.Errorf("persona settings.json is invalid, using safe defaults (feature off): %w", jerr)
			s = DefaultSettings()
			applyEnv(&s, st.getenv)
		}
	case !os.IsNotExist(err):
		rerr = err
	}
	s.Normalize()
	st.mu.Lock()
	st.cur = s
	st.loaded = true
	st.mu.Unlock()
	return rerr
}

// Get returns a copy of the current settings.
func (st *SettingsStore) Get() Settings {
	st.mu.RLock()
	defer st.mu.RUnlock()
	c := st.cur
	c.Tools = append([]string(nil), st.cur.Tools...)
	return c
}

// Update mutates the settings under lock, normalises and persists them.
func (st *SettingsStore) Update(fn func(*Settings)) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	next := st.cur
	next.Tools = append([]string(nil), st.cur.Tools...)
	fn(&next)
	next.Normalize()
	if err := writeJSONAtomic(st.path, next); err != nil {
		return err
	}
	st.cur = next
	return nil
}

// Path returns the settings.json path.
func (st *SettingsStore) Path() string { return st.path }

func writeJSONAtomic(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, data, 0o600)
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Chmod(name, perm); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}

// SetField applies a friendly `/persona set <field> <value>` change.
// reload reports whether the persona agent must be rebuilt (model/tools/limits
// that are baked into the agent instance).
func (st *SettingsStore) SetField(field, value string) (summary string, reload bool, err error) {
	field = strings.ToLower(strings.TrimSpace(field))
	value = strings.TrimSpace(value)
	atoi := func() (int, error) {
		n, e := strconv.Atoi(value)
		if e != nil {
			return 0, fmt.Errorf("%q is not a whole number", value)
		}
		return n, nil
	}
	atof := func() (float64, error) {
		f, e := strconv.ParseFloat(value, 64)
		if e != nil {
			return 0, fmt.Errorf("%q is not a number", value)
		}
		return f, nil
	}
	onoff := func() (bool, error) {
		switch strings.ToLower(value) {
		case "on", "true", "yes", "1":
			return true, nil
		case "off", "false", "no", "0":
			return false, nil
		}
		return false, fmt.Errorf("use on or off")
	}
	var apply func(*Settings)
	switch field {
	case "delay", "delay_seconds":
		n, e := atoi()
		if e != nil {
			return "", false, e
		}
		apply = func(s *Settings) { s.DelaySeconds = n }
	case "pause", "pause_hours", "pause_after_owner_hours":
		f, e := atof()
		if e != nil {
			return "", false, e
		}
		apply = func(s *Settings) { s.PauseAfterOwnerHours = f }
	case "max_age", "max_age_minutes":
		n, e := atoi()
		if e != nil {
			return "", false, e
		}
		apply = func(s *Settings) { s.MaxAgeMinutes = n }
	case "model":
		if value == "" {
			return "", false, fmt.Errorf("give a model name from model_list")
		}
		apply = func(s *Settings) { s.Model = value }
		reload = true
	case "tools":
		names := strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ' ' || r == ';' })
		apply = func(s *Settings) { s.Tools = names }
		reload = true
	case "media", "media_reply":
		apply = func(s *Settings) { s.MediaReply = value }
	case "disclosure", "disclosure_text":
		v := value
		if strings.EqualFold(v, "off") || strings.EqualFold(v, "none") {
			v = ""
		}
		apply = func(s *Settings) { s.DisclosureText = v }
	case "disclosure_pos", "disclosure_position":
		apply = func(s *Settings) { s.DisclosurePosition = strings.ToLower(value) }
	case "per_sender_hour", "per_sender_per_hour":
		n, e := atoi()
		if e != nil {
			return "", false, e
		}
		apply = func(s *Settings) { s.PerSenderPerHour = n }
	case "per_sender_day", "per_sender_per_day":
		n, e := atoi()
		if e != nil {
			return "", false, e
		}
		apply = func(s *Settings) { s.PerSenderPerDay = n }
	case "global_hour", "global_per_hour":
		n, e := atoi()
		if e != nil {
			return "", false, e
		}
		apply = func(s *Settings) { s.GlobalPerHour = n }
	case "global_day", "global_per_day":
		n, e := atoi()
		if e != nil {
			return "", false, e
		}
		apply = func(s *Settings) { s.GlobalPerDay = n }
	case "cooldown", "cooldown_seconds":
		n, e := atoi()
		if e != nil {
			return "", false, e
		}
		apply = func(s *Settings) { s.CooldownSeconds = n }
	case "max_input", "max_input_chars":
		n, e := atoi()
		if e != nil {
			return "", false, e
		}
		apply = func(s *Settings) { s.MaxInputChars = n }
	case "max_output", "max_output_tokens":
		n, e := atoi()
		if e != nil {
			return "", false, e
		}
		apply = func(s *Settings) { s.MaxOutputTokens = n }
		reload = true
	case "max_reply", "max_reply_chars":
		n, e := atoi()
		if e != nil {
			return "", false, e
		}
		apply = func(s *Settings) { s.MaxReplyChars = n }
	case "history", "history_window":
		n, e := atoi()
		if e != nil {
			return "", false, e
		}
		apply = func(s *Settings) { s.HistoryWindow = n }
		reload = true
	case "send_gap_min", "send_gap_min_sec":
		n, e := atoi()
		if e != nil {
			return "", false, e
		}
		apply = func(s *Settings) { s.SendGapMinSec = n }
	case "send_gap_max", "send_gap_max_sec":
		n, e := atoi()
		if e != nil {
			return "", false, e
		}
		apply = func(s *Settings) { s.SendGapMaxSec = n }
	case "notify", "notify_owner":
		v, e := onoff()
		if e != nil {
			return "", false, e
		}
		apply = func(s *Settings) { s.NotifyOwner = v }
	case "debounce", "reply_delay":
		lo, hi, e := parseRange(value)
		if e != nil {
			return "", false, e
		}
		if field == "debounce" {
			apply = func(s *Settings) { s.DebounceMinSec, s.DebounceMaxSec = lo, hi }
		} else {
			apply = func(s *Settings) { s.ReplyDelayMinSec, s.ReplyDelayMaxSec = lo, hi }
		}
	case "ignore_groups":
		v, e := onoff()
		if e != nil {
			return "", false, e
		}
		apply = func(s *Settings) { s.IgnoreGroups = v }
	case "owners":
		var list []string
		if !strings.EqualFold(value, "none") && !strings.EqualFold(value, "off") {
			list = strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ';' || r == '\n' })
		}
		apply = func(s *Settings) { s.Owners = list }
	case "split_marker":
		v := value
		apply = func(s *Settings) { s.SplitMarker = v }
	case "max_parts":
		n, e := atoi()
		if e != nil {
			return "", false, e
		}
		apply = func(s *Settings) { s.MaxParts = n }
	case "fallback", "fallback_reply":
		v := value
		if strings.EqualFold(v, "off") || strings.EqualFold(v, "none") {
			v = ""
		}
		apply = func(s *Settings) { s.Fallback = v }
	case "blocked_words":
		var words []string
		if !strings.EqualFold(value, "none") && !strings.EqualFold(value, "off") {
			words = strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ';' || r == '\n' })
		}
		apply = func(s *Settings) { s.BlockedWords = words }
	case "roman_only":
		v, e := onoff()
		if e != nil {
			return "", false, e
		}
		apply = func(s *Settings) { s.RomanOnly = v }
	case "temperature":
		f, e := atof()
		if e != nil {
			return "", false, e
		}
		apply = func(s *Settings) { s.Temperature = f }
		reload = true
	case "learn_target":
		v := strings.ToLower(value)
		if v != "learned" && v != "profile" {
			return "", false, fmt.Errorf("use learned (safe, style notes only) or profile")
		}
		apply = func(s *Settings) { s.LearnTarget = v }
	case "learn_daily":
		v := strings.ToLower(value)
		if v != "off" && v != "propose" && v != "apply" && v != "on" {
			return "", false, fmt.Errorf("use off, propose or apply")
		}
		apply = func(s *Settings) { s.LearnDaily = v }
	case "learn_hour":
		n, e := atoi()
		if e != nil {
			return "", false, e
		}
		apply = func(s *Settings) { s.LearnHour = n }
	case "learn_utc_offset", "learn_utc_offset_min", "timezone_offset":
		n, e := atoi()
		if e != nil {
			return "", false, e
		}
		apply = func(s *Settings) { s.LearnUTCOffsetMin = n }
	case "learn_min_new":
		n, e := atoi()
		if e != nil {
			return "", false, e
		}
		apply = func(s *Settings) { s.LearnMinNew = n }
	case "learn_channels", "learn_sources":
		names := strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ' ' || r == ';' })
		if strings.EqualFold(value, "none") || strings.EqualFold(value, "off") {
			names = nil
		}
		apply = func(s *Settings) { s.LearnChannels = names }
	case "learn", "learn_consent":
		v, e := onoff()
		if e != nil {
			return "", false, e
		}
		apply = func(s *Settings) { s.LearnConsent = v }
	default:
		return "", false, fmt.Errorf("unknown field %q (try: delay, pause_hours, model, tools, media, disclosure, "+
			"per_sender_hour, per_sender_day, global_hour, global_day, cooldown, max_input, max_output, max_reply, "+
			"history, notify, learn, learn_daily, learn_hour, learn_utc_offset, learn_channels, learn_target, "+
			"split_marker, max_parts, fallback, blocked_words, roman_only, temperature, debounce, reply_delay, ignore_groups)", field)
	}
	if err := st.Update(apply); err != nil {
		return "", false, err
	}
	return fmt.Sprintf("%s = %s", field, value), reload, nil
}

// parseRange reads "6-10" (or a single "8") as a seconds range.
func parseRange(v string) (lo, hi int, err error) {
	v = strings.TrimSpace(strings.ReplaceAll(v, " ", ""))
	a, b := v, v
	if i := strings.IndexAny(v, "-,:"); i > 0 {
		a, b = v[:i], v[i+1:]
	}
	lo, e1 := strconv.Atoi(a)
	hi, e2 := strconv.Atoi(b)
	if e1 != nil || e2 != nil || lo < 0 || hi < lo {
		return 0, 0, fmt.Errorf("use seconds like 6-10 (min-max)")
	}
	return lo, hi, nil
}

// cutUTF8 returns at most n bytes of s without splitting a character.
func cutUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "")
}
