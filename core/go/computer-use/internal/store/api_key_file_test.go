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
	"testing"
)

func TestAPIKeyFileRoundTripAndPermissions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "api_key")

	got, err := ReadAPIKeyFile(path)
	if err != nil || got != "" {
		t.Fatalf("missing ReadAPIKeyFile = (%q, %v), want (\"\", nil)", got, err)
	}

	if err := WriteAPIKeyFile(path, "  AIzaTestKey123456  \n"); err != nil {
		t.Fatalf("WriteAPIKeyFile: %v", err)
	}
	got, err = ReadAPIKeyFile(path)
	if err != nil || got != "AIzaTestKey123456" {
		t.Fatalf("ReadAPIKeyFile = (%q, %v), want AIzaTestKey123456", got, err)
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		if perms := info.Mode().Perm(); perms != 0o600 {
			t.Fatalf("api_key perms = %o, want 0600", perms)
		}
	}

	if err := DeleteAPIKeyFile(path); err != nil {
		t.Fatalf("DeleteAPIKeyFile: %v", err)
	}
	got, err = ReadAPIKeyFile(path)
	if err != nil || got != "" {
		t.Fatalf("after delete ReadAPIKeyFile = (%q, %v), want (\"\", nil)", got, err)
	}
}

func TestAPIKeyFileRejectsInvalidAndSymlinks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "api_key")

	for _, bad := range []string{"", "   ", "AIza bad key", "AIza\ninjected"} {
		if err := WriteAPIKeyFile(path, bad); err == nil {
			t.Fatalf("expected WriteAPIKeyFile(%q) to fail", bad)
		}
	}

	if runtime.GOOS != "windows" {
		target := filepath.Join(dir, "target")
		if err := os.WriteFile(target, []byte("AIzaTargetKey\n"), 0o600); err != nil {
			t.Fatalf("write target: %v", err)
		}
		link := filepath.Join(dir, "link_api_key")
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if _, err := ReadAPIKeyFile(link); err == nil {
			t.Fatal("expected ReadAPIKeyFile to reject symlink")
		}
		if err := WriteAPIKeyFile(link, "AIzaNewKey"); err == nil {
			t.Fatal("expected WriteAPIKeyFile to reject symlink")
		}
		if err := DeleteAPIKeyFile(link); err == nil {
			t.Fatal("expected DeleteAPIKeyFile to reject symlink")
		}
	}
}
