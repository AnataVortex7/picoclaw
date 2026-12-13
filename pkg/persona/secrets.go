package persona

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
)

const minSecretLen = 8

// keyLike matches common credential shapes (used for PROFILE.md warnings and
// as a second layer when scanning replies).
var keyLike = []*regexp.Regexp{
	regexp.MustCompile(`sk-[A-Za-z0-9_\-]{16,}`),             // OpenAI/Anthropic style
	regexp.MustCompile(`AIza[0-9A-Za-z_\-]{30,}`),            // Google API key
	regexp.MustCompile(`\b\d{8,10}:[A-Za-z0-9_\-]{30,}\b`),   // Telegram bot token
	regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{30,}`),         // GitHub token
	regexp.MustCompile(`xox[baprs]-[A-Za-z0-9\-]{10,}`),      // Slack
	regexp.MustCompile(`hf_[A-Za-z0-9]{30,}`),                // HuggingFace
	regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`), // PEM
	regexp.MustCompile(`(?i)\b(api[_-]?key|secret|token|password|passwd)\s*[:=]\s*\S{8,}`),
}

// LooksLikeSecret reports whether text contains key-like strings.
func LooksLikeSecret(text string) bool {
	for _, re := range keyLike {
		if re.MatchString(text) {
			return true
		}
	}
	return false
}

var secretKeyName = regexp.MustCompile(`(?i)(api[_-]?key|secret|token|password|passwd|credential|private[_-]?key|authorization|auth[_-]?(token|key|secret))`)

// SecretScanner blocks replies that contain configured secret values.
type SecretScanner struct {
	values []string
}

// NewSecretScanner builds a scanner from explicit values.
func NewSecretScanner(values ...string) *SecretScanner {
	s := &SecretScanner{}
	s.Add(values...)
	return s
}

// Add registers more secret values (short values are ignored to avoid
// false positives).
func (s *SecretScanner) Add(values ...string) {
	for _, v := range values {
		v = strings.TrimSpace(v)
		if len(v) >= minSecretLen {
			s.values = append(s.values, v)
		}
	}
}

// Count returns how many secret values are tracked.
func (s *SecretScanner) Count() int { return len(s.values) }

// Contains reports whether text leaks any tracked secret or looks like a key.
func (s *SecretScanner) Contains(text string) bool {
	if text == "" {
		return false
	}
	if s != nil {
		for _, v := range s.values {
			if strings.Contains(text, v) {
				return true
			}
		}
	}
	return LooksLikeSecret(text)
}

// CollectFromJSON walks a JSON document and adds string values whose key name
// looks credential-like. Works on any config shape.
func (s *SecretScanner) CollectFromJSON(data []byte) {
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return
	}
	var walk func(key string, v any)
	walk = func(key string, v any) {
		switch t := v.(type) {
		case map[string]any:
			for k, vv := range t {
				walk(k, vv)
			}
		case []any:
			for _, vv := range t {
				walk(key, vv)
			}
		case string:
			if secretKeyName.MatchString(key) {
				s.Add(t)
			}
		}
	}
	walk("", v)
}

// CollectFromEnv adds values of environment variables with credential-like names.
func (s *SecretScanner) CollectFromEnv(environ []string) {
	for _, kv := range environ {
		i := strings.Index(kv, "=")
		if i <= 0 {
			continue
		}
		if secretKeyName.MatchString(kv[:i]) {
			s.Add(kv[i+1:])
		}
	}
}

// CollectFromFile reads a JSON file (e.g. config.json) if it exists.
func (s *SecretScanner) CollectFromFile(path string) {
	if path == "" {
		return
	}
	if data, err := os.ReadFile(path); err == nil {
		s.CollectFromJSON(data)
	}
}
