package persona

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/sipeed/picoclaw/pkg/logger"
)

func jsonIndent(v any) ([]byte, error) { return json.MarshalIndent(v, "", "  ") }

var (
	global     atomic.Pointer[Engine]
	transports sync.Map // channel name -> Transport
)

// Get returns the running engine (nil when the feature is not initialised).
func Get() *Engine { return global.Load() }

// RegisterTransport is called by a channel when it connects.
func RegisterTransport(channel string, t Transport) { transports.Store(channel, t) }

// UnregisterTransport is called by a channel when it stops.
func UnregisterTransport(channel string, t Transport) {
	if cur, ok := transports.Load(channel); ok && cur == t {
		transports.Delete(channel)
	}
}

func lookupTransport(channel string) Transport {
	if v, ok := transports.Load(channel); ok {
		if t, ok := v.(Transport); ok {
			return t
		}
	}
	return nil
}

// Dir returns <workspace>/persona.
func Dir(workspace string) string { return filepath.Join(workspace, "persona") }

// InitOptions configures Init.
type InitOptions struct {
	Workspace string
	// SecretJSON are JSON documents (config) scanned for credential values.
	SecretJSON [][]byte
	SecretFile []string
}

// Init creates (or returns) the global engine for a workspace. Safe to call
// again (e.g. after a config reload): the existing engine is kept so pending
// timers survive.
func Init(opts InitOptions) (*Engine, error) {
	if cur := Get(); cur != nil && cur.dir == Dir(opts.Workspace) {
		scanner := cur.scanner
		for _, j := range opts.SecretJSON {
			scanner.CollectFromJSON(j)
		}
		return cur, nil
	}
	dir := Dir(opts.Workspace)
	if err := os.MkdirAll(filepath.Join(dir, "contacts"), 0o755); err != nil {
		return nil, err
	}
	st, serr := NewSettingsStore(dir, nil)
	if serr != nil {
		logger.WarnCF("persona", "settings problem", map[string]any{"error": serr.Error()})
	}
	ex, eerr := LoadExclude(dir)
	if eerr != nil {
		logger.WarnCF("persona", "exclude.json problem", map[string]any{"error": eerr.Error()})
	}
	sc := NewSecretScanner()
	sc.CollectFromEnv(os.Environ())
	for _, j := range opts.SecretJSON {
		sc.CollectFromJSON(j)
	}
	for _, f := range opts.SecretFile {
		sc.CollectFromFile(f)
	}
	e := NewEngine(Deps{
		Dir: dir, Settings: st, Exclude: ex, Memory: NewContactMemory(dir),
		Transport: lookupTransport, Scanner: sc,
	})
	global.Store(e)
	e.Resume()
	e.StartDaily()
	if w := ProfileWarning(dir); w != "" {
		logger.WarnCF("persona", w, nil)
	}
	logger.InfoCF("persona", "persona feature initialised", map[string]any{
		"enabled": st.Get().Enabled, "dir": dir, "secrets_tracked": sc.Count()})
	return e, nil
}

// SetForTest replaces the global engine (tests only).
func SetForTest(e *Engine) { global.Store(e) }

// IgnoreGroups reports whether the owner turned group handling off (WhatsApp
// drops group messages entirely). False when the feature is not initialised.
func IgnoreGroups() bool {
	if e := Get(); e != nil {
		return e.settings.Get().IgnoreGroups
	}
	return false
}
