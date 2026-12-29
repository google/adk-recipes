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

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/adk-recipes/core/go/computer-use/internal/host/linux"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/store"
)

func makeTestDoctorDeps(t *testing.T, goos, home string, env map[string]string) (doctorDeps, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	return doctorDeps{
		goos:        goos,
		stdout:      &buf,
		homeDir:     func() (string, error) { return home, nil },
		getenv:      func(k string) string { return env[k] },
		resolveNode: func(string) (string, error) { return "/usr/bin/node", nil },
		runCmd: func(_ context.Context, name string, args ...string) (string, error) {
			if name == "/usr/bin/node" && len(args) > 0 && args[0] == "--version" {
				return "v22.14.0", nil
			}
			return "", nil
		},
		findChrome: func() (string, error) { return "/usr/bin/google-chrome", nil },
		resolveBackend: func(_ protocol.Settings) (protocol.BackendInfo, error) {
			if mode := env["ADK_COMPUTER_USE_BACKEND"]; mode != "" && mode != "auto" && mode != "aistudio" && mode != "vertex" {
				return protocol.BackendInfo{Backend: "unconfigured"}, errors.New("invalid ADK_COMPUTER_USE_BACKEND")
			}
			if isTruthyEnv(env["GOOGLE_GENAI_USE_VERTEXAI"]) || env["ADK_COMPUTER_USE_PROJECT"] != "" {
				proj := firstNonEmptyStr(env["ADK_COMPUTER_USE_PROJECT"], env["GOOGLE_CLOUD_PROJECT"])
				return protocol.BackendInfo{
					Backend:         live.BackendVertex,
					Configured:      proj != "",
					Project:         proj,
					LiveLocation:    "us",
					PlannerLocation: "global",
				}, nil
			}
			if key := firstNonEmptyStr(env["GEMINI_API_KEY"], env["GOOGLE_API_KEY"]); key != "" {
				return protocol.BackendInfo{Backend: live.BackendAIStudio, Configured: true}, nil
			}
			return protocol.BackendInfo{Backend: "unconfigured", Configured: false}, nil
		},
		probePlanner: func(_ context.Context, _ protocol.Settings, _ doctorBackendResolution, _ time.Duration) (string, error) {
			return "gemini-helium", nil
		},
		probeDecision: func(_ context.Context, _ protocol.Settings, _ doctorBackendResolution, _ time.Duration) (string, error) {
			return "gemini-decision-2", nil
		},
		probeLive: func(_ context.Context, _ protocol.Settings, _ doctorBackendResolution, _ time.Duration) (string, error) {
			return "gemini-transcribe-live-1", nil
		},
		linuxDoctor: func(_ string) []linux.DoctorCheck {
			return []linux.DoctorCheck{{Name: "display", OK: true, Detail: "X11 :0"}}
		},
	}, &buf
}

func TestDoctorDryRunAndApplyMacOSPersistsAndTightensAPIKey(t *testing.T) {
	home := t.TempDir()
	env := map[string]string{
		"GEMINI_API_KEY": "AIza-test-key-123456",
	}

	// 1. Dry-run must be read-only (does not create dirs or write api_key).
	deps, buf := makeTestDoctorDeps(t, "darwin", home, env)
	if err := runDoctorWithDeps(context.Background(), []string{"--json"}, deps); err != nil {
		t.Fatalf("dry-run doctor failed: %v\n%s", err, buf.String())
	}
	var dryReport doctorReport
	if err := json.Unmarshal(buf.Bytes(), &dryReport); err != nil {
		t.Fatalf("decode dry-run report: %v", err)
	}
	if dryReport.Mode != "dry-run" || !dryReport.OK {
		t.Fatalf("unexpected dry-run report: %+v", dryReport)
	}
	apiKeyPath := filepath.Join(home, ".config", "adk-computer-use", "api_key")
	if _, err := os.Stat(apiKeyPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry-run must not create api_key file, stat err=%v", err)
	}

	// 2. --apply on darwin creates dirs (0700) and persists GEMINI_API_KEY (0600).
	deps2, buf2 := makeTestDoctorDeps(t, "darwin", home, env)
	if err := runDoctorWithDeps(context.Background(), []string{"--apply", "--json"}, deps2); err != nil {
		t.Fatalf("apply doctor failed: %v\n%s", err, buf2.String())
	}
	info, err := os.Stat(apiKeyPath)
	if err != nil {
		t.Fatalf("expected api_key created by --apply on darwin: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("api_key mode = %04o, want 0600", info.Mode().Perm())
	}

	// 3. Relax mode to 0644 -> --apply tightens back to 0600 via fd.Chmod.
	if runtime.GOOS != "windows" {
		if err := os.Chmod(apiKeyPath, 0o644); err != nil {
			t.Fatalf("chmod 0644: %v", err)
		}
		deps3, buf3 := makeTestDoctorDeps(t, "darwin", home, env)
		if err := runDoctorWithDeps(context.Background(), []string{"--apply"}, deps3); err != nil {
			t.Fatalf("apply chmod tighten failed: %v\n%s", err, buf3.String())
		}
		info3, err := os.Stat(apiKeyPath)
		if err != nil {
			t.Fatalf("stat api_key: %v", err)
		}
		if info3.Mode().Perm() != 0o600 {
			t.Fatalf("tightened api_key mode = %04o, want 0600", info3.Mode().Perm())
		}
	}

	// 4. --apply on linux ALSO persists ~/.config/adk-computer-use/api_key (0600) because
	// `adk-computer-use serve` reads the saved key file on all platforms.
	linuxHome := t.TempDir()
	depsLinux, bufLinux := makeTestDoctorDeps(t, "linux", linuxHome, env)
	if err := runDoctorWithDeps(context.Background(), []string{"--apply"}, depsLinux); err != nil {
		t.Fatalf("linux apply doctor failed: %v\n%s", err, bufLinux.String())
	}
	linuxKeyPath := filepath.Join(linuxHome, ".config", "adk-computer-use", "api_key")
	linuxInfo, err := os.Stat(linuxKeyPath)
	if err != nil {
		t.Fatalf("expected api_key created by --apply on linux: %v", err)
	}
	if runtime.GOOS != "windows" && linuxInfo.Mode().Perm() != 0o600 {
		t.Fatalf("linux api_key mode = %04o, want 0600", linuxInfo.Mode().Perm())
	}
}

func TestDoctorLinuxAndWindowsSavedAPIKeyFilePasses(t *testing.T) {
	for _, goos := range []string{"linux", "windows"} {
		t.Run(goos, func(t *testing.T) {
			home := t.TempDir()
			cfgDir := filepath.Join(home, ".config", "adk-computer-use")
			if err := os.MkdirAll(cfgDir, 0o700); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			savedKey := "AIza-saved-cross-platform-key-999"
			if err := os.WriteFile(filepath.Join(cfgDir, "api_key"), []byte(savedKey+"\n"), 0o600); err != nil {
				t.Fatalf("write api_key: %v", err)
			}

			var plannerKey, decKey, liveKey string
			deps, buf := makeTestDoctorDeps(t, goos, home, map[string]string{})
			deps.probePlanner = func(_ context.Context, _ protocol.Settings, res doctorBackendResolution, _ time.Duration) (string, error) {
				plannerKey = res.EffectiveAPIKey
				return "gemini-helium", nil
			}
			deps.probeDecision = func(_ context.Context, _ protocol.Settings, res doctorBackendResolution, _ time.Duration) (string, error) {
				decKey = res.EffectiveAPIKey
				return "gemini-decision-2", nil
			}
			deps.probeLive = func(_ context.Context, _ protocol.Settings, res doctorBackendResolution, _ time.Duration) (string, error) {
				liveKey = res.EffectiveAPIKey
				return "gemini-transcribe-live-1", nil
			}

			if err := runDoctorWithDeps(context.Background(), []string{"--json"}, deps); err != nil {
				t.Fatalf("doctor on %s with saved api_key failed: %v\n%s", goos, err, buf.String())
			}
			var rep doctorReport
			if err := json.Unmarshal(buf.Bytes(), &rep); err != nil {
				t.Fatalf("decode report: %v", err)
			}
			if !rep.OK {
				t.Fatalf("expected OK=true on %s, got %+v", goos, rep)
			}
			if plannerKey != savedKey || decKey != savedKey || liveKey != savedKey {
				t.Fatalf("probes did not receive saved key: planner=%q dec=%q live=%q", plannerKey, decKey, liveKey)
			}
			raw := buf.String()
			if strings.Contains(raw, "macOS app only") || strings.Contains(raw, "macOS desktop app only") {
				t.Fatalf("doctor emitted stale macOS-only message on %s:\n%s", goos, raw)
			}
			wantKeyPath := filepath.Join(cfgDir, "api_key")
			var sawBackendPass, sawLivePass bool
			for _, chk := range rep.Checks {
				if chk.Name == "backend" {
					if chk.Status != doctorPass || !strings.Contains(chk.Detail, wantKeyPath) {
						t.Fatalf("unexpected backend check on %s: %+v", goos, chk)
					}
					sawBackendPass = true
				}
				if chk.Name == "llm_auth_live" {
					if chk.Status != doctorPass {
						t.Fatalf("unexpected llm_auth_live check on %s: %+v", goos, chk)
					}
					sawLivePass = true
				}
			}
			if !sawBackendPass || !sawLivePass {
				t.Fatalf("expected backend and llm_auth_live pass checks, got %+v", rep.Checks)
			}
		})
	}
}

func TestDoctorKeyPrecedenceWarningSavedFileOverEnv(t *testing.T) {
	home := t.TempDir()
	cfgDir := filepath.Join(home, ".config", "adk-computer-use")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	savedKey := "AIza-saved-key-takes-precedence"
	envKey := "AIza-env-key-lower-precedence"
	if err := os.WriteFile(filepath.Join(cfgDir, "api_key"), []byte(savedKey+"\n"), 0o600); err != nil {
		t.Fatalf("write api_key: %v", err)
	}

	var usedKey string
	deps, buf := makeTestDoctorDeps(t, "linux", home, map[string]string{
		"GEMINI_API_KEY": envKey,
	})
	deps.probePlanner = func(_ context.Context, _ protocol.Settings, res doctorBackendResolution, _ time.Duration) (string, error) {
		usedKey = res.EffectiveAPIKey
		return "gemini-helium", nil
	}

	if err := runDoctorWithDeps(context.Background(), []string{"--json"}, deps); err != nil {
		t.Fatalf("doctor failed: %v\n%s", err, buf.String())
	}
	if usedKey != savedKey {
		t.Fatalf("effective key = %q, want saved key %q (saved file takes precedence over env)", usedKey, savedKey)
	}
	var rep doctorReport
	if err := json.Unmarshal(buf.Bytes(), &rep); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	var foundKeyWarn, foundBackend bool
	for _, chk := range rep.Checks {
		if chk.Name == "api_key_file" {
			foundKeyWarn = true
			if chk.Status != doctorWarn {
				t.Fatalf("expected api_key_file warn when saved != env, got %+v", chk)
			}
			if !strings.Contains(chk.Detail, "prefers the saved key file over GEMINI_API_KEY env") {
				t.Fatalf("expected accurate precedence warning, got %q", chk.Detail)
			}
			if strings.Contains(chk.Detail, "CLI `serve` uses env") {
				t.Fatalf("found backwards precedence warning: %q", chk.Detail)
			}
		}
		if chk.Name == "backend" {
			foundBackend = true
			wantKeyPath := filepath.Join(cfgDir, "api_key")
			if chk.Status != doctorPass || !strings.Contains(chk.Detail, wantKeyPath) {
				t.Fatalf("expected backend check to report saved key file source %q, got %+v", wantKeyPath, chk)
			}
		}
	}
	if !foundKeyWarn || !foundBackend {
		t.Fatalf("missing expected checks: foundKeyWarn=%v foundBackend=%v checks=%+v", foundKeyWarn, foundBackend, rep.Checks)
	}
}

func TestDoctorSanitizesAPIKeyFromLiveAuthFailure(t *testing.T) {
	home := t.TempDir()
	secretKey := "AIzaSyLiveProbeSecretKey123456789"
	deps, buf := makeTestDoctorDeps(t, "linux", home, map[string]string{"GEMINI_API_KEY": secretKey})
	deps.probeLive = func(_ context.Context, _ protocol.Settings, _ doctorBackendResolution, _ time.Duration) (string, error) {
		return "gemini-transcribe-live-1", errors.New("401 unauthorized key=" + secretKey)
	}
	if err := runDoctorWithDeps(context.Background(), []string{"--json"}, deps); err != nil {
		t.Fatalf("expected doctor OK with live auth warn, got %v", err)
	}
	if strings.Contains(buf.String(), secretKey) {
		t.Fatalf("live auth probe leaked secret key:\n%s", buf.String())
	}
	var rep doctorReport
	if err := json.Unmarshal(buf.Bytes(), &rep); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	found := false
	for _, chk := range rep.Checks {
		if chk.Name == "llm_auth_live" {
			found = true
			if chk.Status != doctorWarn {
				t.Fatalf("expected llm_auth_live warn on failure, got %+v", chk)
			}
		}
	}
	if !found {
		t.Fatalf("expected llm_auth_live check in report: %+v", rep.Checks)
	}
}

func TestDoctorRejectsSymlinkAPIKeyFileAndStillEmitsJSON(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require admin on Windows")
	}
	home := t.TempDir()
	cfgDir := filepath.Join(home, ".config", "adk-computer-use")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	target := filepath.Join(home, "outside.txt")
	if err := os.WriteFile(target, []byte("secret\n"), 0o644); err != nil {
		t.Fatalf("write target: %v", err)
	}
	if err := os.Symlink(target, filepath.Join(cfgDir, "api_key")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	deps, buf := makeTestDoctorDeps(t, "darwin", home, map[string]string{"GEMINI_API_KEY": "AIza-test-key-123456"})
	err := runDoctorWithDeps(context.Background(), []string{"--apply", "--json"}, deps)
	if err == nil {
		t.Fatal("expected symlink rejection error")
	}
	var rep doctorReport
	if decErr := json.Unmarshal(buf.Bytes(), &rep); decErr != nil {
		t.Fatalf("--apply --json must still emit valid JSON report on error: %v\nraw=%s", decErr, buf.String())
	}
	if rep.OK {
		t.Fatalf("expected OK=false on symlink error, got %+v", rep)
	}
}

func TestDoctorSanitizesAPIKeyFromAuthFailureOutput(t *testing.T) {
	home := t.TempDir()
	secretKey := "AIzaSySuperSecretDoctorKey987654321"
	deps, buf := makeTestDoctorDeps(t, "linux", home, map[string]string{"GEMINI_API_KEY": secretKey})
	deps.probePlanner = func(_ context.Context, _ protocol.Settings, _ doctorBackendResolution, _ time.Duration) (string, error) {
		return "gemini-helium", errors.New("Error 400: Invalid API key: " + secretKey + " Consumer 'api_key:" + secretKey + "'")
	}
	err := runDoctorWithDeps(context.Background(), []string{"--json"}, deps)
	if err == nil {
		t.Fatal("expected doctor failure on bad API key")
	}
	if strings.Contains(buf.String(), secretKey) {
		t.Fatalf("doctor output leaked raw API key:\n%s", buf.String())
	}
}

func TestDoctorDecisionsProbeSendsObjectQuestionsSchema(t *testing.T) {
	var gotQuestions any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode decisions probe body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		gotQuestions = body["questions"]
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"ok":{"choice":"yes","confidence":0.99}}}`))
	}))
	defer srv.Close()

	resolved := doctorBackendResolution{
		Info:            protocol.BackendInfo{Backend: live.BackendAIStudio, Configured: true},
		EffectiveAPIKey: "AIza-test-decisions",
	}
	if _, err := probeDecisionsAuthWithEndpoint(
		context.Background(),
		protocol.DefaultSettings(),
		resolved,
		2*time.Second,
		srv.URL,
	); err != nil {
		t.Fatalf("probeDecisionsAuthWithEndpoint: %v", err)
	}
	qMap, ok := gotQuestions.(map[string]any)
	if !ok {
		t.Fatalf("decisions probe questions must be a JSON object, got %T (%#v)", gotQuestions, gotQuestions)
	}
	okQ, ok := qMap["ok"].(map[string]any)
	if !ok || okQ["type"] != "noul" {
		t.Fatalf("unexpected ok question schema: %#v", qMap["ok"])
	}
}

func TestDoctorRejectsExtraPositionalArgs(t *testing.T) {
	home := t.TempDir()
	deps, _ := makeTestDoctorDeps(t, "linux", home, map[string]string{"GEMINI_API_KEY": "AIza-test-key"})
	if err := runDoctorWithDeps(context.Background(), []string{"--apply", "permissions"}, deps); err == nil {
		t.Fatal("expected error when extra positional args are passed after flags")
	}
	if err := runDoctorWithDeps(context.Background(), []string{"permissions", "extra"}, deps); err == nil {
		t.Fatal("expected error for extra positional args on doctor permissions")
	}
}

func TestDoctorPermissionsMacOSDryRunAndApply(t *testing.T) {
	home := t.TempDir()
	appDir := filepath.Join(home, "Applications", "adk-computer-use.app")
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatalf("mkdir app bundle: %v", err)
	}

	var cmds []string
	deps, buf := makeTestDoctorDeps(t, "darwin", home, map[string]string{})
	deps.runCmd = func(_ context.Context, name string, args ...string) (string, error) {
		cmds = append(cmds, name+" "+strings.Join(args, " "))
		return "", nil
	}

	// Dry-run must run ZERO external commands (never invokes osascript or open).
	if err := runDoctorWithDeps(context.Background(), []string{"permissions"}, deps); err != nil {
		t.Fatalf("darwin doctor permissions dry-run failed: %v\n%s", err, buf.String())
	}
	if len(cmds) != 0 {
		t.Fatalf("darwin dry-run must not invoke external commands, ran: %v", cmds)
	}

	// --apply launches app --permissions and opens the 3 Privacy panes.
	buf.Reset()
	if err := runDoctorWithDeps(context.Background(), []string{"permissions", "--apply"}, deps); err != nil {
		t.Fatalf("darwin doctor permissions --apply failed: %v\n%s", err, buf.String())
	}
	joined := strings.Join(cmds, "\n")
	for _, want := range []string{"--permissions", "Privacy_ScreenCapture", "Privacy_Accessibility", "Privacy_Microphone"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected %q in applied commands, got:\n%s", want, joined)
		}
	}
}

func TestDoctorReadPersistedSettingsIsStrictlyReadOnly(t *testing.T) {
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "adk-computer-use.db")

	// Seed a real SQLite DB with a custom planner model and 5 audit rows, then close it.
	st, err := store.OpenWithMaxAuditRows(dbPath, 0)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if _, err := st.UpdateSettings(map[string]any{"planner_model": "gemini-custom-test"}); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}
	for i := 0; i < 5; i++ {
		if _, err := st.RecordAudit("test_event", "doctor-ro", map[string]any{"idx": i}); err != nil {
			t.Fatalf("RecordAudit: %v", err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}

	// Set a distinct file mode (0640) so we can verify dry-run does NOT chmod it.
	if runtime.GOOS != "windows" {
		if err := os.Chmod(dbPath, 0o640); err != nil {
			t.Fatalf("chmod 0640: %v", err)
		}
	}

	got := loadPersistedSettingsReadOnly(dataDir)
	if got.PlannerModel != "gemini-custom-test" {
		t.Fatalf("PlannerModel = %q, want %q", got.PlannerModel, "gemini-custom-test")
	}
	if runtime.GOOS != "windows" {
		info, err := os.Lstat(dbPath)
		if err != nil {
			t.Fatalf("Lstat: %v", err)
		}
		if info.Mode().Perm() != 0o640 {
			t.Fatalf("dry-run modified DB permissions to %04o, want 0640", info.Mode().Perm())
		}
	}

	// Verify audit rows were preserved completely untouched.
	st2, err := store.OpenWithMaxAuditRows(dbPath, 0)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	entries, err := st2.ListAudit(20, 0)
	_ = st2.Close()
	if err != nil || len(entries) != 5 {
		t.Fatalf("audit rows after dry-run = %d (err=%v), want 5", len(entries), err)
	}

	// Verify symlinks are refused without writing anything to the target.
	if runtime.GOOS != "windows" {
		symDir := t.TempDir()
		emptyTarget := filepath.Join(symDir, "empty.txt")
		if err := os.WriteFile(emptyTarget, nil, 0o644); err != nil {
			t.Fatalf("write empty target: %v", err)
		}
		if err := os.Symlink(emptyTarget, filepath.Join(symDir, "adk-computer-use.db")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		_ = loadPersistedSettingsReadOnly(symDir)
		info, err := os.Stat(emptyTarget)
		if err != nil {
			t.Fatalf("stat emptyTarget: %v", err)
		}
		if info.Size() != 0 {
			t.Fatalf("dry-run wrote %d bytes through symlinked DB", info.Size())
		}
	}
}
