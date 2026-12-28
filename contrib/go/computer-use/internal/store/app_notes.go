// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	// MaxAppNoteRunes caps each per-app note so injected prompt context stays crisp.
	MaxAppNoteRunes = 200
	// MaxAppNoteBundleIDLen caps bundle ID key length.
	MaxAppNoteBundleIDLen = 128
	// MaxAppNotesCount bounds the total number of stored per-app notes.
	MaxAppNotesCount = 256
)

var appNotesMu sync.Mutex

// DefaultAppNotesPath returns the persistent per-app notes JSON path
// (~/.adk-computer-use/app_notes.json, overridable via ADK_COMPUTER_USE_APP_NOTES_PATH).
func DefaultAppNotesPath() string {
	if override := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_APP_NOTES_PATH")); override != "" {
		return override
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return filepath.Join(".", ".adk-computer-use", "app_notes.json")
	}
	return filepath.Join(home, ".adk-computer-use", "app_notes.json")
}

// LoadAppNotes reads persistent per-app notes from path. Missing files return
// an empty map and a nil error.
func LoadAppNotes(path string) (map[string]string, error) {
	appNotesMu.Lock()
	defer appNotesMu.Unlock()
	return loadAppNotesLocked(path)
}

// SaveAppNote persists a trimmed, <=200-rune note for bundleID at path (0600
// permissions, atomic temp+rename) and returns a copy of the updated map.
func SaveAppNote(path, bundleID, note string) (map[string]string, error) {
	cleanBundle := sanitizeAppNoteBundleID(bundleID)
	if cleanBundle == "" {
		return nil, errors.New("bundle_id is required")
	}
	cleanNote := sanitizeAppNoteText(note)
	if cleanNote == "" {
		return nil, errors.New("note is required")
	}

	appNotesMu.Lock()
	defer appNotesMu.Unlock()

	notes, err := loadAppNotesLocked(path)
	if err != nil {
		return nil, err
	}
	if _, exists := notes[cleanBundle]; !exists && len(notes) >= MaxAppNotesCount {
		return nil, fmt.Errorf("app notes limit (%d) reached", MaxAppNotesCount)
	}
	notes[cleanBundle] = cleanNote
	if err := writeAppNotesAtomicLocked(path, notes); err != nil {
		return nil, err
	}
	return cloneStringMap(notes), nil
}

// DeleteAppNote removes the note for bundleID at path (0600 permissions, atomic
// temp+rename) and returns a copy of the updated map.
func DeleteAppNote(path, bundleID string) (map[string]string, error) {
	cleanBundle := sanitizeAppNoteBundleID(bundleID)
	if cleanBundle == "" {
		return nil, errors.New("bundle_id is required")
	}

	appNotesMu.Lock()
	defer appNotesMu.Unlock()

	notes, err := loadAppNotesLocked(path)
	if err != nil {
		return nil, err
	}
	if _, exists := notes[cleanBundle]; exists {
		delete(notes, cleanBundle)
		if err := writeAppNotesAtomicLocked(path, notes); err != nil {
			return nil, err
		}
	}
	return cloneStringMap(notes), nil
}

func loadAppNotesLocked(path string) (map[string]string, error) {
	p := strings.TrimSpace(path)
	if p == "" {
		p = DefaultAppNotesPath()
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, fmt.Errorf("read app notes: %w", err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return map[string]string{}, nil
	}
	var parsed map[string]string
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("decode app notes: %w", err)
	}
	out := make(map[string]string, len(parsed))
	for k, v := range parsed {
		ck := sanitizeAppNoteBundleID(k)
		cv := sanitizeAppNoteText(v)
		if ck != "" && cv != "" {
			out[ck] = cv
		}
	}
	return out, nil
}

func writeAppNotesAtomicLocked(path string, notes map[string]string) error {
	p := strings.TrimSpace(path)
	if p == "" {
		p = DefaultAppNotesPath()
	}
	dir := filepath.Dir(p)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create app notes dir: %w", err)
		}
	}
	data, err := json.MarshalIndent(notes, "", "  ")
	if err != nil {
		return fmt.Errorf("encode app notes: %w", err)
	}
	data = append(data, '\n')

	if err := writeFileAtomic(p, data); err != nil {
		return fmt.Errorf("write app notes: %w", err)
	}
	return nil
}

// writeFileAtomic replaces path with data through a 0600 temp file and rename.
func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp.Name())
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func sanitizeAppNoteBundleID(raw string) string {
	clean := strings.TrimSpace(raw)
	if clean == "" || strings.ContainsAny(clean, "\r\n\t") {
		return ""
	}
	if len(clean) > MaxAppNoteBundleIDLen {
		clean = clean[:MaxAppNoteBundleIDLen]
	}
	return clean
}

func sanitizeAppNoteText(raw string) string {
	clean := strings.Join(strings.Fields(strings.TrimSpace(raw)), " ")
	if clean == "" {
		return ""
	}
	if utf8.RuneCountInString(clean) <= MaxAppNoteRunes {
		return clean
	}
	runes := []rune(clean)
	return strings.TrimSpace(string(runes[:MaxAppNoteRunes]))
}

func cloneStringMap(src map[string]string) map[string]string {
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}
