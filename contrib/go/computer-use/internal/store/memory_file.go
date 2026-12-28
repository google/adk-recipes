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
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/recorder"
)

const (
	// MaxMemoryFileTokens is the single hard budget for MEMORY.md.
	MaxMemoryFileTokens = 500
	// MaxMemoryFileChars is MaxMemoryFileTokens at ~4 characters per token.
	MaxMemoryFileChars = 2000

	memoryFileName         = "MEMORY.md"
	maxMemoryFileReadBytes = 64 * 1024
)

// ErrNoMemoryFile is returned when writing MEMORY.md for an in-memory database.
var ErrNoMemoryFile = errors.New("MEMORY.md needs an on-disk database")

var memoryFileMu sync.Mutex

// EstimateMemoryTokens approximates the token count of s at 4 characters per token.
func EstimateMemoryTokens(s string) int {
	return (utf8.RuneCountInString(strings.TrimSpace(s)) + 3) / 4
}

// NormalizeMemory scrubs secrets, normalizes newlines, and caps s at
// MaxMemoryFileChars, cutting on a line boundary when there is one.
func NormalizeMemory(s string) string {
	s = strings.ToValidUTF8(s, "")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	// Scrub before capping so the cut can never split a secret past its pattern.
	s = strings.TrimSpace(recorder.ScrubSecrets(s))
	r := []rune(s)
	if len(r) <= MaxMemoryFileChars {
		return s
	}
	head := string(r[:MaxMemoryFileChars])
	if r[MaxMemoryFileChars] != '\n' {
		if i := strings.LastIndexByte(head, '\n'); i > 0 {
			head = head[:i]
		}
	}
	return strings.TrimSpace(head)
}

// MemoryFilePath returns the MEMORY.md path next to the database, or "" for an
// in-memory database.
func (s *Store) MemoryFilePath() string {
	if s == nil {
		return ""
	}
	fsPath, ok := sqliteFSPath(s.path)
	if !ok {
		return ""
	}
	return filepath.Join(filepath.Dir(fsPath), memoryFileName)
}

// ReadMemoryFile returns the normalized contents of MEMORY.md, or "" if it does not exist.
func (s *Store) ReadMemoryFile() (string, error) {
	memoryFileMu.Lock()
	defer memoryFileMu.Unlock()
	return s.readMemoryFileLocked()
}

func (s *Store) readMemoryFileLocked() (string, error) {
	path := s.MemoryFilePath()
	if path == "" {
		return "", nil
	}
	f, err := openNoFollow(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("open MEMORY.md: %w", err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("stat MEMORY.md: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("MEMORY.md must be a regular file")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxMemoryFileReadBytes))
	if err != nil {
		return "", fmt.Errorf("read MEMORY.md: %w", err)
	}
	return NormalizeMemory(string(raw)), nil
}

// WriteMemoryFile atomically replaces MEMORY.md with the normalized content (0600).
func (s *Store) WriteMemoryFile(content string) error {
	memoryFileMu.Lock()
	defer memoryFileMu.Unlock()
	return s.writeMemoryFileLocked(content)
}

func (s *Store) writeMemoryFileLocked(content string) error {
	path := s.MemoryFilePath()
	if path == "" {
		return ErrNoMemoryFile
	}
	if err := writeFileAtomic(path, []byte(NormalizeMemory(content))); err != nil {
		return fmt.Errorf("write MEMORY.md: %w", err)
	}
	return nil
}

// ReplaceMemoryFile writes next only if MEMORY.md still reads as prev, so a
// slow background update never overwrites an edit the user made meanwhile.
func (s *Store) ReplaceMemoryFile(prev, next string) (bool, error) {
	memoryFileMu.Lock()
	defer memoryFileMu.Unlock()
	cur, err := s.readMemoryFileLocked()
	if err != nil || cur != prev {
		return false, err
	}
	if err := s.writeMemoryFileLocked(next); err != nil {
		return false, err
	}
	return true, nil
}
