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
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"
)

func openMemoryTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestEstimateMemoryTokens(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]int{
		"": 0, "  \n": 0, "a": 1, "abcd": 1, "abcde": 2, "éééé": 1,
		strings.Repeat("x", MaxMemoryFileChars): MaxMemoryFileTokens,
	} {
		if got := EstimateMemoryTokens(in); got != want {
			t.Errorf("EstimateMemoryTokens(%d bytes) = %d, want %d", len(in), got, want)
		}
	}
}

func TestMemoryFileRoundTrip(t *testing.T) {
	t.Parallel()
	st := openMemoryTestStore(t)
	path := st.MemoryFilePath()
	if want := filepath.Join(filepath.Dir(st.Path()), "MEMORY.md"); path != want {
		t.Fatalf("MemoryFilePath = %q, want %q", path, want)
	}
	if got, err := st.ReadMemoryFile(); got != "" || err != nil {
		t.Fatalf("missing file = %q, %v; want empty, nil", got, err)
	}
	if err := st.WriteMemoryFile("\r\n- Dark mode\r\n- Key " + "AIza" + strings.Repeat("x", 35) + "\r\n"); err != nil {
		t.Fatalf("WriteMemoryFile: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if want := "- Dark mode\n- Key [REDACTED]"; string(raw) != want {
		t.Fatalf("on disk = %q, want %q", raw, want)
	}
	if info, _ := os.Stat(path); runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600", info.Mode().Perm())
	}
	// Edits made on disk are picked up, normalized, and scrubbed.
	if err := os.WriteFile(path, []byte("- Hand edit\r\n- password: hunter22\n\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := st.ReadMemoryFile(); err != nil || got != "- Hand edit\n- [REDACTED]" {
		t.Fatalf("hand-edited read = %q, %v", got, err)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "*.tmp")); len(left) > 0 {
		t.Fatalf("temp files left behind: %v", left)
	}
}

func TestMemoryFileHardCap(t *testing.T) {
	t.Parallel()
	st := openMemoryTestStore(t)
	line := "- " + strings.Repeat("é", 97) // 99 runes + newline
	if err := st.WriteMemoryFile(strings.Repeat(line+"\n", 40)); err != nil {
		t.Fatal(err)
	}
	got, err := st.ReadMemoryFile()
	if err != nil {
		t.Fatal(err)
	}
	if n := utf8.RuneCountInString(got); n > MaxMemoryFileChars || EstimateMemoryTokens(got) > MaxMemoryFileTokens {
		t.Fatalf("%d runes, over the cap", n)
	}
	lines := strings.Split(got, "\n")
	if len(lines) != 20 || lines[19] != line {
		t.Fatalf("want 20 whole lines, got %d ending in %q", len(lines), lines[len(lines)-1])
	}
	// One oversized line has no boundary to cut on.
	if n := utf8.RuneCountInString(NormalizeMemory(strings.Repeat("é", 5000))); n != MaxMemoryFileChars {
		t.Fatalf("single long line = %d runes, want %d", n, MaxMemoryFileChars)
	}
	// A huge file on disk is read within bounds.
	if err := os.WriteFile(st.MemoryFilePath(), []byte(strings.Repeat("- big\n", 1<<18)), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := st.ReadMemoryFile(); err != nil || utf8.RuneCountInString(got) > MaxMemoryFileChars {
		t.Fatalf("huge file: %d runes, %v", utf8.RuneCountInString(got), err)
	}
}

func TestMemoryFileRejectsSymlink(t *testing.T) {
	t.Parallel()
	st := openMemoryTestStore(t)
	target := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(target, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, st.MemoryFilePath()); err != nil {
		t.Skipf("symlink: %v", err)
	}
	if got, err := st.ReadMemoryFile(); err == nil || got != "" {
		t.Fatalf("symlink read = %q, %v; want an error", got, err)
	}
	if err := st.WriteMemoryFile("- mine"); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(target); string(raw) != "outside" {
		t.Fatalf("write followed the symlink: %q", raw)
	}
}

func TestReplaceMemoryFileKeepsConcurrentEdit(t *testing.T) {
	t.Parallel()
	st := openMemoryTestStore(t)
	if ok, err := st.ReplaceMemoryFile("", "- first"); !ok || err != nil {
		t.Fatalf("Replace on missing file = %v, %v", ok, err)
	}
	if err := st.WriteMemoryFile("- user edit"); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.ReplaceMemoryFile("- first", "- stale"); ok || err != nil {
		t.Fatalf("Replace over a newer edit = %v, %v; want false, nil", ok, err)
	}
	if got, _ := st.ReadMemoryFile(); got != "- user edit" {
		t.Fatalf("user edit lost: %q", got)
	}
}

func TestMemoryFileInMemoryDatabase(t *testing.T) {
	t.Parallel()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if p := st.MemoryFilePath(); p != "" {
		t.Fatalf("MemoryFilePath = %q, want empty", p)
	}
	if got, err := st.ReadMemoryFile(); got != "" || err != nil {
		t.Fatalf("Read = %q, %v", got, err)
	}
	if err := st.WriteMemoryFile("- x"); err != ErrNoMemoryFile {
		t.Fatalf("Write = %v, want ErrNoMemoryFile", err)
	}
}
