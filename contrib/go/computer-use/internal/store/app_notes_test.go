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
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestAppNotesCRUDPermissionsCapAndRace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "app_notes.json")

	// Missing file loads cleanly as empty map.
	got, err := LoadAppNotes(path)
	if err != nil {
		t.Fatalf("LoadAppNotes(missing): %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("expected empty notes for missing file, got %v", got)
	}

	// Save truncates to <=200 runes and sets 0600 permissions.
	longNote := strings.Repeat("x", 260)
	updated, err := SaveAppNote(path, "com.apple.Safari", longNote)
	if err != nil {
		t.Fatalf("SaveAppNote: %v", err)
	}
	if n := utf8.RuneCountInString(updated["com.apple.Safari"]); n != MaxAppNoteRunes {
		t.Fatalf("expected note capped to %d runes, got %d", MaxAppNoteRunes, n)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat app_notes.json: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected 0600 perms on app_notes.json, got %04o", perm)
	}

	// Save second note and reload from disk.
	if _, err := SaveAppNote(path, "com.google.Chrome", "Use triple-click to select lines in Docs"); err != nil {
		t.Fatalf("SaveAppNote(Chrome): %v", err)
	}
	reloaded, err := LoadAppNotes(path)
	if err != nil {
		t.Fatalf("LoadAppNotes: %v", err)
	}
	if len(reloaded) != 2 || reloaded["com.google.Chrome"] != "Use triple-click to select lines in Docs" {
		t.Fatalf("unexpected reloaded notes: %+v", reloaded)
	}

	// Delete removes the entry cleanly.
	afterDel, err := DeleteAppNote(path, "com.apple.Safari")
	if err != nil {
		t.Fatalf("DeleteAppNote: %v", err)
	}
	if _, exists := afterDel["com.apple.Safari"]; exists || len(afterDel) != 1 {
		t.Fatalf("expected Safari note deleted, got %+v", afterDel)
	}

	// Validation rejects empty bundle_id or note.
	if _, err := SaveAppNote(path, "", "valid"); err == nil {
		t.Fatal("expected error on empty bundle_id")
	}
	if _, err := SaveAppNote(path, "com.example.App", "   "); err == nil {
		t.Fatal("expected error on empty note")
	}

	// Concurrent read/write race safety.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			b := fmt.Sprintf("com.example.App%d", i)
			_, _ = SaveAppNote(path, b, fmt.Sprintf("tip %d", i))
			_, _ = LoadAppNotes(path)
		}()
	}
	wg.Wait()
}
