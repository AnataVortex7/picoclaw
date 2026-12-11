package persona

import (
	"fmt"
	"regexp"
	"strings"
)

// Resolver maps between phone-number JIDs and LIDs (whatsmeow's LID store).
// Arguments/results are the bare user part (digits), without server.
type Resolver interface {
	PNForLID(lid string) (pn string, ok bool)
	LIDForPN(pn string) (lid string, ok bool)
}

const (
	serverPN  = "s.whatsapp.net"
	serverLID = "lid"
)

// splitJID returns the bare user (device/agent suffix removed) and lower-case server.
func splitJID(jid string) (user, server string) {
	jid = strings.TrimSpace(jid)
	if i := strings.LastIndex(jid, "@"); i >= 0 {
		user, server = jid[:i], strings.ToLower(jid[i+1:])
	} else {
		user = jid
	}
	if i := strings.Index(user, ":"); i >= 0 {
		user = user[:i]
	}
	if i := strings.Index(user, "."); i >= 0 {
		user = user[:i]
	}
	return user, server
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// Canon returns the canonical person key for a JID plus every alias we know
// for the same person. The key is the phone number when it can be resolved,
// otherwise "lid:<id>". Non-person JIDs (groups, broadcast, ...) return "".
func Canon(jid string, r Resolver) (key string, aliases []string) {
	user, server := splitJID(jid)
	switch server {
	case serverPN, "":
		if !isDigits(user) {
			return "", nil
		}
		key = user
		aliases = []string{user}
		if r != nil {
			if lid, ok := r.LIDForPN(user); ok && isDigits(lid) {
				aliases = append(aliases, "lid:"+lid)
			}
		}
	case serverLID:
		if !isDigits(user) {
			return "", nil
		}
		if r != nil {
			if pn, ok := r.PNForLID(user); ok && isDigits(pn) {
				return pn, []string{pn, "lid:" + user}
			}
		}
		key = "lid:" + user
		aliases = []string{key}
	default:
		return "", nil
	}
	return key, aliases
}

var numberStrip = regexp.MustCompile(`[\s\-\(\)\.\+]`)

// NormalizeNumber turns user input into a full international number without '+'.
//
//	9876543210        -> 919876543210   (10 digits: India 91 added)
//	09876543210       -> 919876543210   (leading 0 removed)
//	91 98765 43210    -> 919876543210   (12 digits starting 91: kept)
//	+44 7700 900123   -> 447700900123   (other international numbers kept)
func NormalizeNumber(in string) (string, error) {
	s := numberStrip.ReplaceAllString(strings.TrimSpace(in), "")
	if !isDigits(s) {
		return "", fmt.Errorf("%q is not a phone number", in)
	}
	switch {
	case len(s) == 10:
		return "91" + s, nil
	case len(s) == 11 && strings.HasPrefix(s, "0"):
		return "91" + s[1:], nil
	case len(s) >= 11 && len(s) <= 15:
		return s, nil
	}
	return "", fmt.Errorf("%q: expected a 10-digit number or a number with country code", in)
}

var chunkSplit = regexp.MustCompile(`[,;\n\r]+`)

// ParseNumberList extracts numbers from free text (comma, newline or space
// separated). Entries like "lid:123..." or "123...@lid" are returned as
// "lid:<id>". Unparseable pieces are returned in invalid.
func ParseNumberList(text string) (valid, invalid []string) {
	seen := map[string]struct{}{}
	add := func(v string) {
		if _, ok := seen[v]; !ok {
			seen[v] = struct{}{}
			valid = append(valid, v)
		}
	}
	try := func(tok string) bool {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			return true
		}
		low := strings.ToLower(tok)
		if strings.HasPrefix(low, "lid:") {
			id := strings.TrimSpace(tok[4:])
			if isDigits(id) {
				add("lid:" + id)
				return true
			}
			return false
		}
		if strings.Contains(low, "@") {
			u, srv := splitJID(low)
			if srv == serverLID && isDigits(u) {
				add("lid:" + u)
				return true
			}
			if (srv == serverPN) && isDigits(u) {
				if n, err := NormalizeNumber(u); err == nil {
					add(n)
					return true
				}
			}
			return false
		}
		n, err := NormalizeNumber(tok)
		if err != nil {
			return false
		}
		add(n)
		return true
	}
	for _, chunk := range chunkSplit.Split(text, -1) {
		chunk = strings.TrimSpace(chunk)
		if chunk == "" {
			continue
		}
		if try(chunk) {
			continue
		}
		// The chunk has several space-separated parts. Numbers may themselves be
		// written with spaces ("+91 98765 43210"), so group consecutive numeric
		// tokens and take the SHORTEST group that forms a valid number.
		toks := strings.Fields(chunk)
		for i := 0; i < len(toks); {
			if !numericish.MatchString(toks[i]) {
				if !try(toks[i]) {
					invalid = append(invalid, toks[i])
				}
				i++
				continue
			}
			matched := false
			for j := i; j < len(toks) && numericish.MatchString(toks[j]); j++ {
				if cand := strings.Join(toks[i:j+1], ""); isValidNumber(cand) {
					try(cand)
					i, matched = j+1, true
					break
				}
			}
			if !matched {
				invalid = append(invalid, toks[i])
				i++
			}
		}
	}
	return valid, invalid
}

var numericish = regexp.MustCompile(`^[\d+\-().]+$`)

func isValidNumber(s string) bool {
	_, err := NormalizeNumber(s)
	return err == nil
}

// SplitLeadingNumber takes a phone number from the start of s (the number may
// contain spaces, "+91 98765 43210") and returns it with the remaining text.
func SplitLeadingNumber(s string) (number, rest string, ok bool) {
	toks := strings.Fields(strings.TrimSpace(s))
	for j := 0; j < len(toks) && numericish.MatchString(toks[j]); j++ {
		if cand := strings.Join(toks[:j+1], ""); isValidNumber(cand) {
			n, _ := NormalizeNumber(cand)
			return n, strings.Join(toks[j+1:], " "), true
		}
	}
	if len(toks) > 0 { // lid:... or a full JID
		if v, inv := ParseNumberList(toks[0]); len(v) == 1 && len(inv) == 0 {
			return v[0], strings.Join(toks[1:], " "), true
		}
	}
	return "", s, false
}
