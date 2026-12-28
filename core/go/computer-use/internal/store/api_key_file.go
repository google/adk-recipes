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
	"unicode"
)

const maxAPIKeyFileReadBytes = 4096

var apiKeyFileMu sync.Mutex

// DefaultAPIKeyFilePath returns the default per-user Google AI Studio API key
// file path (~/.config/adk-computer-use/api_key), matching the macOS app.
func DefaultAPIKeyFilePath() string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, ".config", "adk-computer-use", "api_key")
}

// ValidateAPIKey checks that raw is a non-empty single-line key without
// control characters or whitespace.
func ValidateAPIKey(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("API key must not be empty")
	}
	if len(trimmed) > maxAPIKeyFileReadBytes {
		return "", errors.New("API key exceeds maximum length")
	}
	for _, r := range trimmed {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return "", errors.New("API key must not contain whitespace or control characters")
		}
	}
	return trimmed, nil
}

// ReadAPIKeyFile loads a Google AI Studio API key from path without following
// symlinks. Returns ("", nil) when the file does not exist.
func ReadAPIKeyFile(path string) (string, error) {
	p := strings.TrimSpace(path)
	if p == "" {
		return "", nil
	}
	apiKeyFileMu.Lock()
	defer apiKeyFileMu.Unlock()

	f, err := openNoFollow(p)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("open API key file: %w", err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("stat API key file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("API key file must be a regular file")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxAPIKeyFileReadBytes+64))
	if err != nil {
		return "", fmt.Errorf("read API key file: %w", err)
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return "", nil
	}
	return ValidateAPIKey(trimmed)
}

// WriteAPIKeyFile validates and atomically writes key to path with 0600
// permissions inside a 0700 parent directory.
func WriteAPIKeyFile(path, key string) error {
	p := strings.TrimSpace(path)
	if p == "" {
		return errors.New("API key file path is not configured")
	}
	clean, err := ValidateAPIKey(key)
	if err != nil {
		return err
	}
	apiKeyFileMu.Lock()
	defer apiKeyFileMu.Unlock()

	if info, statErr := os.Lstat(p); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
		return errors.New("refusing to overwrite symlink API key file")
	}
	dir := filepath.Dir(p)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create API key directory: %w", err)
		}
		_ = os.Chmod(dir, 0o700)
	}
	if err := writeFileAtomic(p, []byte(clean+"\n")); err != nil {
		return fmt.Errorf("write API key file: %w", err)
	}
	return nil
}

// DeleteAPIKeyFile removes the saved API key file at path if it exists.
func DeleteAPIKeyFile(path string) error {
	p := strings.TrimSpace(path)
	if p == "" {
		return nil
	}
	apiKeyFileMu.Lock()
	defer apiKeyFileMu.Unlock()

	info, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat API key file: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return errors.New("refusing to delete symlink API key file")
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove API key file: %w", err)
	}
	return nil
}
