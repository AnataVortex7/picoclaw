package persona

import (
	"fmt"
	"regexp"
	"strings"
)

var (
	// Words that would reveal the reply is automated.
	revealRe = regexp.MustCompile(`(?i)\b(ai|a\.i\.|artificial intelligence|language model|llm|chat ?bot|openai|chatgpt|gpt-?\d*|gemini|claude|anthropic|automated|auto-?reply)\b`)
	// Credentials / payment secrets must never be asked for or given.
	sensitiveRe = regexp.MustCompile(`(?i)\b(otp|password|passcode|cvv|upi pin|atm pin|pin number)\b`)
	devanagari  = regexp.MustCompile(`[\x{0900}-\x{097F}]`)
	digitRun    = regexp.MustCompile(`\d[\d,]*\d|\d`)
)

// digitTokens returns digit runs (commas removed) of at least minLen digits.
func digitTokens(s string, minLen int) []string {
	var out []string
	for _, m := range digitRun.FindAllString(s, -1) {
		m = strings.ReplaceAll(m, ",", "")
		if len(m) >= minLen {
			out = append(out, m)
		}
	}
	return out
}

// CheckReply applies the code-level guards that a small model cannot be
// trusted to follow from the prompt alone. grounded is every text the reply may
// legitimately take numbers from (the incoming messages, PROFILE, live status,
// contact notes). It returns ok=false with a short reason.
func CheckReply(reply, grounded string, s Settings) (bool, string) {
	if revealRe.MatchString(reply) {
		return false, "mentions being automated/AI"
	}
	if sensitiveRe.MatchString(reply) {
		return false, "mentions OTP/password/PIN"
	}
	for _, w := range s.BlockedWords {
		if w == "" {
			continue
		}
		// whole-word match: "ji" blocks " ji " but not "jivan" or "jijaji" names
		re, err := regexp.Compile(`(?i)(^|[^\p{L}\p{N}])` + regexp.QuoteMeta(w) + `($|[^\p{L}\p{N}])`)
		if err == nil && re.MatchString(reply) {
			return false, fmt.Sprintf("contains blocked word %q", w)
		}
	}
	if s.RomanOnly && devanagari.MatchString(reply) {
		return false, "contains Devanagari script"
	}
	// Invented numbers: any 3+ digit number (amount, phone, house no.) that is
	// not present in the grounding text. Plausible years are allowed.
	known := map[string]struct{}{}
	for _, t := range digitTokens(grounded, 3) {
		known[t] = struct{}{}
	}
	for _, t := range digitTokens(reply, 3) {
		if _, ok := known[t]; ok {
			continue
		}
		if len(t) == 4 && (strings.HasPrefix(t, "19") || strings.HasPrefix(t, "20")) {
			continue
		}
		return false, "contains a number that is not in the known facts"
	}
	return true, ""
}

// SplitReply splits a reply at marker into at most max messages (the rest is
// merged into the last one). Empty parts are dropped.
func SplitReply(reply, marker string, max int) []string {
	reply = strings.ReplaceAll(reply, "<|[SPLIT]|>", marker)
	var parts []string
	if marker == "" {
		parts = []string{reply}
	} else {
		for _, p := range strings.Split(reply, marker) {
			if p = strings.TrimSpace(p); p != "" {
				parts = append(parts, p)
			}
		}
	}
	if len(parts) == 0 {
		return nil
	}
	if max > 0 && len(parts) > max {
		parts = append(parts[:max-1], strings.Join(parts[max-1:], " "))
	}
	return parts
}
