package persona

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// MaxContactMemoryBytes caps one contact file.
const MaxContactMemoryBytes = 8 * 1024

// ContactMemory stores one small markdown file per contact under
// <dir>/contacts/<sha256(canonical sender)[:16]>.md. The file name is derived
// only from a hash, so no input can influence the path (no traversal).
type ContactMemory struct {
	dir      string
	maxBytes int
	mu       sync.Mutex
}

// NewContactMemory creates the store rooted at <personaDir>/contacts.
func NewContactMemory(personaDir string) *ContactMemory {
	return &ContactMemory{dir: filepath.Join(personaDir, "contacts"), maxBytes: MaxContactMemoryBytes}
}

// FileID returns the 16-hex-char file id for a canonical sender key.
func FileID(senderKey string) string {
	sum := sha256.Sum256([]byte(senderKey))
	return hex.EncodeToString(sum[:])[:16]
}

func (m *ContactMemory) path(senderKey string) (string, error) {
	if strings.TrimSpace(senderKey) == "" {
		return "", fmt.Errorf("no sender in context")
	}
	return filepath.Join(m.dir, FileID(senderKey)+".md"), nil
}

// Get returns the contact's notes ("" when none).
func (m *ContactMemory) Get(senderKey string) (string, error) {
	p, err := m.path(senderKey)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	data, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	return string(data), nil
}

// Append adds one note line, trimming the oldest lines to stay under the cap.
func (m *ContactMemory) Append(senderKey, note string) error {
	p, err := m.path(senderKey)
	if err != nil {
		return err
	}
	note = strings.TrimSpace(strings.ReplaceAll(note, "\r", ""))
	if note == "" {
		return fmt.Errorf("empty note")
	}
	if len(note) > m.maxBytes/2 {
		return fmt.Errorf("note too long (max %d bytes)", m.maxBytes/2)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, err := os.ReadFile(p)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	text := strings.TrimRight(string(cur), "\n")
	if text != "" {
		text += "\n"
	}
	text += "- " + strings.ReplaceAll(note, "\n", " ") + "\n"
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	for len(strings.Join(lines, "\n"))+1 > m.maxBytes && len(lines) > 1 {
		lines = lines[1:]
	}
	return writeFileAtomic(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
}

// Replace overwrites the whole file; it is rejected when larger than the cap.
func (m *ContactMemory) Replace(senderKey, content string) error {
	p, err := m.path(senderKey)
	if err != nil {
		return err
	}
	if len(content) > m.maxBytes {
		return fmt.Errorf("content too large: %d bytes (max %d)", len(content), m.maxBytes)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return writeFileAtomic(p, []byte(content), 0o600)
}
