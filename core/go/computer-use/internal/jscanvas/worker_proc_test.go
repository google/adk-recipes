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

package jscanvas

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func writeFakeNodeBinary(t *testing.T, path string, executable bool) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	mode := os.FileMode(0o644)
	if executable {
		mode = 0o755
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestResolveNodeBinaryVersionManagerFallbackOrdering(t *testing.T) {
	t.Parallel()

	noLookPath := func(string) (string, error) {
		return "", errors.New("not on PATH")
	}

	t.Run("nvm_numeric_semver_beats_lexicographic_and_ignores_invalid", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		nvmRoot := filepath.Join(home, ".nvm", "versions", "node")

		v20 := filepath.Join(nvmRoot, "v20.18.1", "bin", "node")
		v22_9 := filepath.Join(nvmRoot, "v22.9.0", "bin", "node")
		v22_14 := filepath.Join(nvmRoot, "v22.14.0", "bin", "node")
		invalidName := filepath.Join(nvmRoot, "v99.0.0-bad", "bin", "node")
		nonExecHigher := filepath.Join(nvmRoot, "v24.0.0", "bin", "node")

		writeFakeNodeBinary(t, v20, true)
		writeFakeNodeBinary(t, v22_9, true)
		writeFakeNodeBinary(t, v22_14, true)
		writeFakeNodeBinary(t, invalidName, true)
		if runtime.GOOS != "windows" {
			writeFakeNodeBinary(t, nonExecHigher, false)
		}

		// Plain file directly under ~/.nvm/versions/node must be ignored.
		if err := os.WriteFile(filepath.Join(nvmRoot, "v98.0.0"), []byte("not a dir"), 0o644); err != nil {
			t.Fatalf("write plain file: %v", err)
		}
		// Symlinked directory with higher semver must be ignored.
		if runtime.GOOS != "windows" {
			outside := filepath.Join(home, "outside-node")
			writeFakeNodeBinary(t, filepath.Join(outside, "bin", "node"), true)
			if err := os.Symlink(outside, filepath.Join(nvmRoot, "v99.1.0")); err != nil {
				t.Fatalf("symlink nvm dir: %v", err)
			}
		}

		got, err := resolveNodeBinaryWith("", "", noLookPath, nil, home)
		if err != nil {
			t.Fatalf("resolveNodeBinaryWith: %v", err)
		}
		if got != v22_14 {
			t.Fatalf("resolved node = %q, want %q (v22.14.0 must beat v22.9.0 and ignore invalid/symlink/non-exec)", got, v22_14)
		}
	})

	t.Run("volta_fnm_mise_asdf_nvm_precedence", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()

		nvmBin := filepath.Join(home, ".nvm", "versions", "node", "v22.14.0", "bin", "node")
		asdfBin := filepath.Join(home, ".asdf", "shims", "node")
		miseBin := filepath.Join(home, ".local", "share", "mise", "shims", "node")
		fnmBin := filepath.Join(home, ".fnm", "current", "bin", "node")
		voltaBin := filepath.Join(home, ".volta", "bin", "node")
		localBin := filepath.Join(home, ".local", "bin", "node")

		// Start with only nvm present.
		writeFakeNodeBinary(t, nvmBin, true)
		if got, err := resolveNodeBinaryWith("", "", noLookPath, nil, home); err != nil || got != nvmBin {
			t.Fatalf("nvm only: got (%q, %v), want %q", got, err, nvmBin)
		}

		// Adding asdf takes precedence over nvm.
		writeFakeNodeBinary(t, asdfBin, true)
		if got, err := resolveNodeBinaryWith("", "", noLookPath, nil, home); err != nil || got != asdfBin {
			t.Fatalf("asdf over nvm: got (%q, %v), want %q", got, err, asdfBin)
		}

		// Adding mise takes precedence over asdf and nvm.
		writeFakeNodeBinary(t, miseBin, true)
		if got, err := resolveNodeBinaryWith("", "", noLookPath, nil, home); err != nil || got != miseBin {
			t.Fatalf("mise over asdf: got (%q, %v), want %q", got, err, miseBin)
		}

		// Adding fnm takes precedence over mise.
		writeFakeNodeBinary(t, fnmBin, true)
		if got, err := resolveNodeBinaryWith("", "", noLookPath, nil, home); err != nil || got != fnmBin {
			t.Fatalf("fnm over mise: got (%q, %v), want %q", got, err, fnmBin)
		}

		// Adding volta takes precedence over fnm/mise/nvm.
		writeFakeNodeBinary(t, voltaBin, true)
		if got, err := resolveNodeBinaryWith("", "", noLookPath, nil, home); err != nil || got != voltaBin {
			t.Fatalf("volta over fnm/mise/nvm: got (%q, %v), want %q", got, err, voltaBin)
		}

		// Adding ~/.local/bin/node takes precedence over volta.
		writeFakeNodeBinary(t, localBin, true)
		if got, err := resolveNodeBinaryWith("", "", noLookPath, nil, home); err != nil || got != localBin {
			t.Fatalf("local bin over volta: got (%q, %v), want %q", got, err, localBin)
		}
	})

	t.Run("missing_returns_error", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		if got, err := resolveNodeBinaryWith("", "", noLookPath, nil, home); err == nil {
			t.Fatalf("expected error when no node binary exists, got %q", got)
		}
	})
}
