package persona

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// ExcludeList is persisted in <dir>/exclude.json. Entries are phone numbers
// (international, digits only) and LIDs. Matching works in both directions
// through the LID store.
type ExcludeList struct {
	mu      sync.RWMutex
	path    string
	numbers map[string]struct{}
	lids    map[string]struct{}
}

type excludeFile struct {
	Numbers []string `json:"numbers"`
	LIDs    []string `json:"lids"`
}

// LoadExclude reads <dir>/exclude.json (missing file = empty list).
func LoadExclude(dir string) (*ExcludeList, error) {
	e := &ExcludeList{
		path:    filepath.Join(dir, "exclude.json"),
		numbers: map[string]struct{}{},
		lids:    map[string]struct{}{},
	}
	data, err := os.ReadFile(e.path)
	if err != nil {
		if os.IsNotExist(err) {
			return e, nil
		}
		return e, err
	}
	var f excludeFile
	if err := json.Unmarshal(data, &f); err != nil {
		return e, err
	}
	for _, n := range f.Numbers {
		if v, err := NormalizeNumber(n); err == nil {
			e.numbers[v] = struct{}{}
		}
	}
	for _, l := range f.LIDs {
		l = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(l)), "lid:")
		if isDigits(l) {
			e.lids[l] = struct{}{}
		}
	}
	return e, nil
}

func (e *ExcludeList) saveLocked() error {
	f := excludeFile{Numbers: sortedKeys(e.numbers), LIDs: sortedKeys(e.lids)}
	return writeJSONAtomic(e.path, f)
}

func sortedKeys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ChangeResult reports what an Add/Remove call did.
type ChangeResult struct {
	Changed   []string // added / removed
	Unchanged []string // already present / not present
	Invalid   []string
}

// Add parses free text and adds every valid number/LID.
func (e *ExcludeList) Add(text string) (ChangeResult, error) {
	valid, invalid := ParseNumberList(text)
	e.mu.Lock()
	defer e.mu.Unlock()
	res := ChangeResult{Invalid: invalid}
	for _, v := range valid {
		set := e.numbers
		id := v
		if strings.HasPrefix(v, "lid:") {
			set, id = e.lids, strings.TrimPrefix(v, "lid:")
		}
		if _, ok := set[id]; ok {
			res.Unchanged = append(res.Unchanged, v)
			continue
		}
		set[id] = struct{}{}
		res.Changed = append(res.Changed, v)
	}
	if len(res.Changed) > 0 {
		if err := e.saveLocked(); err != nil {
			return res, err
		}
	}
	return res, nil
}

// Remove parses free text and removes every valid number/LID.
func (e *ExcludeList) Remove(text string) (ChangeResult, error) {
	valid, invalid := ParseNumberList(text)
	e.mu.Lock()
	defer e.mu.Unlock()
	res := ChangeResult{Invalid: invalid}
	for _, v := range valid {
		set := e.numbers
		id := v
		if strings.HasPrefix(v, "lid:") {
			set, id = e.lids, strings.TrimPrefix(v, "lid:")
		}
		if _, ok := set[id]; !ok {
			res.Unchanged = append(res.Unchanged, v)
			continue
		}
		delete(set, id)
		res.Changed = append(res.Changed, v)
	}
	if len(res.Changed) > 0 {
		if err := e.saveLocked(); err != nil {
			return res, err
		}
	}
	return res, nil
}

// List returns sorted numbers and LIDs.
func (e *ExcludeList) List() (numbers, lids []string) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return sortedKeys(e.numbers), sortedKeys(e.lids)
}

// Contains reports whether the JID belongs to an excluded contact, matching by
// phone number and by LID in both directions (via r, which may be nil).
func (e *ExcludeList) Contains(jid string, r Resolver) bool {
	key, aliases := Canon(jid, r)
	if key == "" {
		return false
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	for _, a := range append([]string{key}, aliases...) {
		if strings.HasPrefix(a, "lid:") {
			if _, ok := e.lids[strings.TrimPrefix(a, "lid:")]; ok {
				return true
			}
			continue
		}
		if _, ok := e.numbers[a]; ok {
			return true
		}
	}
	// An excluded number whose LID we can resolve (jid is a bare LID we could
	// not map to a number, but the number maps to this LID).
	if r != nil && strings.HasPrefix(key, "lid:") {
		for n := range e.numbers {
			if lid, ok := r.LIDForPN(n); ok && "lid:"+lid == key {
				return true
			}
		}
	}
	return false
}

// Reload re-reads exclude.json after a hand edit. A broken file keeps the
// current list and returns the error.
func (e *ExcludeList) Reload() error {
	fresh, err := LoadExclude(filepath.Dir(e.path))
	if err != nil {
		return err
	}
	e.mu.Lock()
	e.numbers, e.lids = fresh.numbers, fresh.lids
	e.mu.Unlock()
	return nil
}
