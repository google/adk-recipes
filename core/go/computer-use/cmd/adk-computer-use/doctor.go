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
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/host/cdp"
	"github.com/google/adk-recipes/core/go/computer-use/internal/host/linux"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/store"
)

type doctorStatus string

const (
	doctorPass doctorStatus = "pass"
	doctorWarn doctorStatus = "warn"
	doctorFail doctorStatus = "fail"
)

type doctorCheck struct {
	Name        string       `json:"name"`
	Status      doctorStatus `json:"status"`
	Detail      string       `json:"detail"`
	FixHint     string       `json:"fix_hint,omitempty"`
	CanApply    bool         `json:"can_apply,omitempty"`
	ApplyAction string       `json:"apply_action,omitempty"`
}

type doctorReport struct {
	Scope   string        `json:"scope"`
	Mode    string        `json:"mode"`
	OS      string        `json:"os"`
	OK      bool          `json:"ok"`
	Applied []string      `json:"applied,omitempty"`
	Checks  []doctorCheck `json:"checks"`
}

type doctorBackendResolution struct {
	Info            protocol.BackendInfo
	Err             error
	EffectiveAPIKey string
}

type doctorDeps struct {
	goos           string
	stdout         io.Writer
	homeDir        func() (string, error)
	getenv         func(string) string
	resolveNode    func(explicit string) (string, error)
	runCmd         func(ctx context.Context, name string, args ...string) (string, error)
	findChrome     func() (string, error)
	resolveBackend func(settings protocol.Settings) (protocol.BackendInfo, error)
	probePlanner   func(ctx context.Context, settings protocol.Settings, resolved doctorBackendResolution, timeout time.Duration) (string, error)
	probeDecision  func(ctx context.Context, settings protocol.Settings, resolved doctorBackendResolution, timeout time.Duration) (string, error)
	probeLive      func(ctx context.Context, settings protocol.Settings, resolved doctorBackendResolution, timeout time.Duration) (string, error)
	linuxDoctor    func(dataDir string) []linux.DoctorCheck
}

func defaultDoctorDeps() doctorDeps {
	return doctorDeps{
		goos:        runtime.GOOS,
		stdout:      os.Stdout,
		homeDir:     os.UserHomeDir,
		getenv:      os.Getenv,
		resolveNode: jscanvas.ResolveNodeBinary,
		runCmd:      defaultDoctorRunCmd,
		findChrome:  func() (string, error) { return cdp.FindChrome("") },
		resolveBackend: func(settings protocol.Settings) (protocol.BackendInfo, error) {
			info := live.ResolveBackendInfo(settings)
			if _, err := live.ResolvePlannerClientConfig(settings); err != nil {
				return info, err
			}
			return info, nil
		},
		probePlanner:  probePlannerAuth,
		probeDecision: probeDecisionsAuth,
		probeLive:     probeLiveAuth,
		linuxDoctor: func(dataDir string) []linux.DoctorCheck {
			return linux.New(linux.Config{DataDir: dataDir}).Doctor()
		},
	}
}

func defaultDoctorRunCmd(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func runDoctor(args []string) error {
	return runDoctorWithDeps(context.Background(), args, defaultDoctorDeps())
}

func runDoctorWithDeps(ctx context.Context, args []string, deps doctorDeps) error {
	if len(args) > 0 && args[0] == "permissions" {
		return runDoctorPermissions(ctx, args[1:], deps)
	}

	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	apply := fs.Bool("apply", false, "Apply safe recommended fixes and re-verify")
	offline := fs.Bool("offline", false, "Skip live Gemini / Vertex AI auth probes")
	asJSON := fs.Bool("json", false, "Print full JSON report")
	timeout := fs.Duration("timeout", 8*time.Second, "Per-probe timeout for live LLM auth checks")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected doctor argument(s): %s (did you mean `adk-computer-use doctor permissions`?)", strings.Join(fs.Args(), " "))
	}

	var (
		applied  []string
		applyErr error
	)
	if *apply {
		applied, applyErr = applyDoctorFixes(ctx, deps)
	}

	checks := evaluateDoctorChecks(ctx, deps, *offline, *timeout)
	if applyErr != nil {
		checks = append([]doctorCheck{{
			Name:   "apply",
			Status: doctorFail,
			Detail: sanitizeDoctorError(applyErr, deps.getenv("GEMINI_API_KEY"), deps.getenv("GOOGLE_API_KEY")),
		}}, checks...)
	}
	report := buildDoctorReport("all", *apply, deps.goos, checks, applied)
	if err := writeDoctorReport(deps.stdout, report, *asJSON); err != nil {
		return err
	}
	if applyErr != nil {
		return applyErr
	}
	if !report.OK {
		return fmt.Errorf("%d doctor check(s) failed", countFailedChecks(report.Checks))
	}
	return nil
}

func runDoctorPermissions(ctx context.Context, args []string, deps doctorDeps) error {
	fs := flag.NewFlagSet("doctor permissions", flag.ContinueOnError)
	apply := fs.Bool("apply", false, "Apply recommended permission setup actions")
	asJSON := fs.Bool("json", false, "Print full JSON report")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected doctor permissions argument(s): %s", strings.Join(fs.Args(), " "))
	}

	var (
		applied  []string
		applyErr error
	)
	if *apply {
		applied, applyErr = applyPermissionFixes(ctx, deps)
	}

	checks := evaluatePermissionChecks(deps)
	if applyErr != nil {
		checks = append([]doctorCheck{{
			Name:   "apply_permissions",
			Status: doctorFail,
			Detail: applyErr.Error(),
		}}, checks...)
	}
	report := buildDoctorReport("permissions", *apply, deps.goos, checks, applied)
	if err := writeDoctorReport(deps.stdout, report, *asJSON); err != nil {
		return err
	}
	if applyErr != nil {
		return applyErr
	}
	if !report.OK {
		return fmt.Errorf("%d permission check(s) failed", countFailedChecks(report.Checks))
	}
	return nil
}

func doctorConfigPaths(deps doctorDeps) (configDir, apiKeyPath, dataDir string, err error) {
	home, err := deps.homeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", "", "", fmt.Errorf("resolve home directory: %w", err)
	}
	configDir = filepath.Join(home, ".config", "adk-computer-use")
	apiKeyPath = filepath.Join(configDir, "api_key")
	if envKeyFile := strings.TrimSpace(deps.getenv("ADK_COMPUTER_USE_API_KEY_FILE")); envKeyFile != "" {
		apiKeyPath = envKeyFile
	}

	if envData := strings.TrimSpace(deps.getenv("ADK_COMPUTER_USE_DATA_DIR")); envData != "" {
		dataDir = envData
	} else if xdg := strings.TrimSpace(deps.getenv("XDG_DATA_HOME")); xdg != "" {
		dataDir = filepath.Join(xdg, "adk-computer-use")
	} else {
		dataDir = filepath.Join(home, ".local", "share", "adk-computer-use")
	}
	return configDir, apiKeyPath, dataDir, nil
}

// readSavedAPIKeyNoFollow reads a saved desktop API key through openSecretFileNoFollow
// (O_NOFOLLOW on Unix) and verifies it is a regular file on the open fd.
func readSavedAPIKeyNoFollow(path string) (key string, perm os.FileMode, exists bool, err error) {
	f, openErr := openSecretFileNoFollow(path)
	if openErr != nil {
		if errors.Is(openErr, os.ErrNotExist) {
			return "", 0, false, nil
		}
		return "", 0, true, openErr
	}
	defer f.Close()

	info, statErr := f.Stat()
	if statErr != nil {
		return "", 0, true, statErr
	}
	if !info.Mode().IsRegular() {
		return "", info.Mode(), true, errors.New("api_key must be a regular file")
	}
	raw, readErr := io.ReadAll(io.LimitReader(f, 16*1024))
	if readErr != nil {
		return "", info.Mode().Perm(), true, readErr
	}
	return strings.TrimSpace(string(raw)), info.Mode().Perm(), true, nil
}

func loadPersistedSettingsReadOnly(dataDir string) protocol.Settings {
	settings := protocol.DefaultSettings()
	if strings.TrimSpace(dataDir) == "" {
		return settings
	}
	dbPath := filepath.Join(dataDir, "adk-computer-use.db")
	if persisted, err := store.ReadSettings(dbPath); err == nil {
		return persisted
	}
	return settings
}

func evaluateDoctorChecks(ctx context.Context, deps doctorDeps, offline bool, timeout time.Duration) []doctorCheck {
	var checks []doctorCheck
	checks = append(checks, checkNodeRuntime(ctx, deps))
	checks = append(checks, checkChromeBinary(deps))

	_, apiKeyPath, dataDir, _ := doctorConfigPaths(deps)
	displayKeyPath := firstNonEmptyStr(apiKeyPath, "~/.config/adk-computer-use/api_key")
	settings := loadPersistedSettingsReadOnly(dataDir)

	storageChecks, savedKey := checkStorageAndKeyFile(deps)
	checks = append(checks, storageChecks...)

	envKey := firstNonEmptyStr(deps.getenv("GEMINI_API_KEY"), deps.getenv("GOOGLE_API_KEY"))
	resolved := resolveDoctorBackend(deps, settings, envKey, savedKey)
	backendChecks, backendReady := buildBackendChecks(deps, resolved, envKey, savedKey)
	checks = append(checks, backendChecks...)

	if offline {
		checks = append(checks, doctorCheck{
			Name:   "llm_auth",
			Status: doctorWarn,
			Detail: "Skipped live LLM auth probe (--offline).",
		})
	} else if !backendReady {
		checks = append(checks, doctorCheck{
			Name:    "llm_auth",
			Status:  doctorFail,
			Detail:  "Cannot probe LLMs without configured credentials.",
			FixHint: fmt.Sprintf("Set GEMINI_API_KEY (or save %s via Settings) or set GOOGLE_GENAI_USE_VERTEXAI=true and GOOGLE_CLOUD_PROJECT.", displayKeyPath),
		})
	} else {
		checks = append(checks, checkLLMAuth(ctx, deps, settings, resolved, timeout, envKey, savedKey)...)
	}

	if deps.goos == "darwin" {
		checks = append(checks, checkMacOSAppBundle(deps))
	}
	checks = append(checks, checkPermissionsSummary(deps, dataDir))
	return checks
}

func checkNodeRuntime(ctx context.Context, deps doctorDeps) doctorCheck {
	nodeBin, err := deps.resolveNode("")
	if err != nil {
		return doctorCheck{
			Name:    "node",
			Status:  doctorFail,
			Detail:  fmt.Sprintf("Node.js not found (%v).", err),
			FixHint: "Install Node.js 22.13+ (e.g. `brew install node` or https://nodejs.org) or set ADK_COMPUTER_USE_NODE_PATH.",
		}
	}
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ver, _ := deps.runCmd(probeCtx, nodeBin, "--version")
	if _, permErr := deps.runCmd(probeCtx, nodeBin, "--permission", "-e", ""); permErr != nil {
		return doctorCheck{
			Name:    "node",
			Status:  doctorWarn,
			Detail:  fmt.Sprintf("Found %s (%s), but `--permission` is unsupported (worker will run without --permission sandbox; upgrade to Node.js 22.13+).", nodeBin, strings.TrimSpace(ver)),
			FixHint: "Upgrade Node.js to 22.13+ for hardened `--permission` JS Canvas sandboxing.",
		}
	}
	return doctorCheck{
		Name:   "node",
		Status: doctorPass,
		Detail: fmt.Sprintf("%s (%s, --permission supported)", nodeBin, strings.TrimSpace(ver)),
	}
}

func checkChromeBinary(deps doctorDeps) doctorCheck {
	p, err := deps.findChrome()
	if err != nil {
		return doctorCheck{
			Name:    "chrome",
			Status:  doctorWarn,
			Detail:  "Chrome/Chromium not found (optional for macOS/Linux desktop, required for Chrome sandbox).",
			FixHint: "Install Google Chrome or set ADK_COMPUTER_USE_CHROME_PATH.",
		}
	}
	return doctorCheck{
		Name:   "chrome",
		Status: doctorPass,
		Detail: p,
	}
}

func checkStorageAndKeyFile(deps doctorDeps) ([]doctorCheck, string) {
	configDir, apiKeyPath, dataDir, err := doctorConfigPaths(deps)
	if err != nil {
		return []doctorCheck{{
			Name:   "storage",
			Status: doctorFail,
			Detail: err.Error(),
		}}, ""
	}

	var out []doctorCheck
	var missingDirs []string
	for _, dir := range []string{configDir, dataDir} {
		if info, statErr := os.Stat(dir); statErr != nil || !info.IsDir() {
			missingDirs = append(missingDirs, dir)
		}
	}
	if len(missingDirs) > 0 {
		out = append(out, doctorCheck{
			Name:        "storage",
			Status:      doctorWarn,
			Detail:      fmt.Sprintf("Missing directory: %s", strings.Join(missingDirs, ", ")),
			FixHint:     "Run `adk-computer-use doctor --apply` to create config/data directories with 0700 permissions.",
			CanApply:    true,
			ApplyAction: "Create missing config/data directories (0700)",
		})
	} else {
		out = append(out, doctorCheck{
			Name:   "storage",
			Status: doctorPass,
			Detail: fmt.Sprintf("config=%s data=%s", configDir, dataDir),
		})
	}

	savedKey, perm, exists, keyErr := readSavedAPIKeyNoFollow(apiKeyPath)
	if keyErr != nil {
		out = append(out, doctorCheck{
			Name:    "api_key_file",
			Status:  doctorFail,
			Detail:  fmt.Sprintf("%s: %v", apiKeyPath, keyErr),
			FixHint: fmt.Sprintf("Remove any symlink/non-regular file and store a regular 0600 file at %s.", apiKeyPath),
		})
		return out, ""
	}

	envKey := firstNonEmptyStr(deps.getenv("GEMINI_API_KEY"), deps.getenv("GOOGLE_API_KEY"))
	if exists {
		if deps.goos != "windows" && perm&0o077 != 0 {
			out = append(out, doctorCheck{
				Name:        "api_key_file",
				Status:      doctorWarn,
				Detail:      fmt.Sprintf("%s has mode %04o (should be 0600)", apiKeyPath, perm),
				FixHint:     fmt.Sprintf("Run `adk-computer-use doctor --apply` (or `chmod 600 %s`).", apiKeyPath),
				CanApply:    true,
				ApplyAction: fmt.Sprintf("Tighten %s permissions to 0600", apiKeyPath),
			})
		} else if savedKey == "" {
			chk := doctorCheck{
				Name:   "api_key_file",
				Status: doctorWarn,
				Detail: fmt.Sprintf("%s exists but is empty", apiKeyPath),
			}
			if envKey != "" {
				chk.FixHint = "Run `adk-computer-use doctor --apply` to populate it from GEMINI_API_KEY."
				chk.CanApply = true
				chk.ApplyAction = fmt.Sprintf("Populate empty %s from GEMINI_API_KEY (0600)", apiKeyPath)
			}
			out = append(out, chk)
		} else if envKey != "" && savedKey != envKey {
			out = append(out, doctorCheck{
				Name:    "api_key_file",
				Status:  doctorWarn,
				Detail:  fmt.Sprintf("Saved API key (%s) differs from GEMINI_API_KEY in environment (`adk-computer-use serve` prefers the saved key file over GEMINI_API_KEY env).", apiKeyPath),
				FixHint: fmt.Sprintf("Update or clear the saved key in Settings (or remove %s) if you want GEMINI_API_KEY from your environment to take effect.", apiKeyPath),
			})
		} else {
			out = append(out, doctorCheck{
				Name:   "api_key_file",
				Status: doctorPass,
				Detail: fmt.Sprintf("Saved API key present (%s, %04o)", apiKeyPath, perm),
			})
		}
	} else if envKey != "" {
		out = append(out, doctorCheck{
			Name:        "api_key_file",
			Status:      doctorPass,
			Detail:      fmt.Sprintf("Using GEMINI_API_KEY from environment (not yet saved to %s).", apiKeyPath),
			FixHint:     fmt.Sprintf("Run `adk-computer-use doctor --apply` to persist GEMINI_API_KEY to %s (0600).", apiKeyPath),
			CanApply:    true,
			ApplyAction: fmt.Sprintf("Persist GEMINI_API_KEY to %s (0600)", apiKeyPath),
		})
	}
	return out, savedKey
}

func resolveDoctorBackend(deps doctorDeps, settings protocol.Settings, envKey, savedKey string) doctorBackendResolution {
	mode := strings.ToLower(strings.TrimSpace(settings.Backend))
	if mode != live.BackendAIStudio && mode != live.BackendVertex {
		mode = strings.ToLower(strings.TrimSpace(deps.getenv("ADK_COMPUTER_USE_BACKEND")))
	}
	if mode != "" && mode != live.BackendAuto && mode != live.BackendAIStudio && mode != live.BackendVertex {
		info, err := deps.resolveBackend(settings)
		return doctorBackendResolution{Info: info, Err: err}
	}

	// `adk-computer-use serve` reads ~/.config/adk-computer-use/api_key on all platforms
	// and prefers the saved key file over GEMINI_API_KEY env whenever Vertex is not
	// explicitly configured (matching main.go + live.resolveAPIKey).
	if savedKey != "" {
		useVertex := isTruthyEnv(deps.getenv("GOOGLE_GENAI_USE_VERTEXAI"))
		explicitProj := firstNonEmptyStr(settings.Project, deps.getenv("ADK_COMPUTER_USE_PROJECT"))
		if mode == live.BackendAIStudio || ((mode == "" || mode == live.BackendAuto) && !useVertex && explicitProj == "") {
			return doctorBackendResolution{
				Info: protocol.BackendInfo{
					Backend:      live.BackendAIStudio,
					Configured:   true,
					HasAPIKey:    true,
					APIKeySource: "file",
				},
				EffectiveAPIKey: savedKey,
			}
		}
	}

	info, err := deps.resolveBackend(settings)
	if err != nil && info.Backend != live.BackendAIStudio {
		return doctorBackendResolution{Info: info, Err: err}
	}
	if info.Backend == live.BackendAIStudio {
		return doctorBackendResolution{
			Info:            info,
			EffectiveAPIKey: envKey,
		}
	}
	return doctorBackendResolution{Info: info}
}

func buildBackendChecks(deps doctorDeps, resolved doctorBackendResolution, envKey, savedKey string) ([]doctorCheck, bool) {
	if resolved.Err != nil {
		return []doctorCheck{{
			Name:    "backend",
			Status:  doctorFail,
			Detail:  sanitizeDoctorError(resolved.Err, envKey, savedKey),
			FixHint: "Set ADK_COMPUTER_USE_BACKEND to auto, aistudio, or vertex (or unset it).",
		}}, false
	}

	_, apiKeyPath, _, _ := doctorConfigPaths(deps)
	displayKeyPath := firstNonEmptyStr(apiKeyPath, "~/.config/adk-computer-use/api_key")

	info := resolved.Info
	switch info.Backend {
	case live.BackendAIStudio:
		if !info.Configured {
			return []doctorCheck{{
				Name:    "backend",
				Status:  doctorFail,
				Detail:  "Google AI Studio selected, but no Gemini API key is configured.",
				FixHint: fmt.Sprintf("Export GEMINI_API_KEY or save your key in Settings (%s).", displayKeyPath),
			}}, false
		}
		source := "environment"
		if savedKey != "" && resolved.EffectiveAPIKey == savedKey {
			source = displayKeyPath
		}
		return []doctorCheck{{
			Name:   "backend",
			Status: doctorPass,
			Detail: fmt.Sprintf("Google AI Studio (key from %s)", source),
		}}, true
	case live.BackendVertex:
		if !info.Configured {
			return []doctorCheck{{
				Name:    "backend",
				Status:  doctorFail,
				Detail:  "Vertex AI selected, but no Google Cloud project is set.",
				FixHint: "Set GOOGLE_CLOUD_PROJECT (or ADK_COMPUTER_USE_PROJECT) and run `gcloud auth application-default login`.",
			}}, false
		}
		return []doctorCheck{{
			Name:   "backend",
			Status: doctorPass,
			Detail: fmt.Sprintf("Vertex AI (project=%s live=%s planner=%s)", info.Project, info.LiveLocation, info.PlannerLocation),
		}}, true
	default:
		return []doctorCheck{{
			Name:    "backend",
			Status:  doctorFail,
			Detail:  "No Gemini credentials configured.",
			FixHint: "Export GEMINI_API_KEY (https://aistudio.google.com/apikey) or set GOOGLE_GENAI_USE_VERTEXAI=true + GOOGLE_CLOUD_PROJECT.",
		}}, false
	}
}

func checkLLMAuth(
	ctx context.Context,
	deps doctorDeps,
	settings protocol.Settings,
	resolved doctorBackendResolution,
	timeout time.Duration,
	secrets ...string,
) []doctorCheck {
	var out []doctorCheck

	plannerCtx, plannerCancel := context.WithTimeout(ctx, timeout)
	plannerModel, plannerErr := deps.probePlanner(plannerCtx, settings, resolved, timeout)
	plannerCancel()
	if plannerErr != nil {
		clean := sanitizeDoctorError(plannerErr, secrets...)
		out = append(out, doctorCheck{
			Name:    "llm_auth_planner",
			Status:  doctorFail,
			Detail:  fmt.Sprintf("Planner auth failed (%s): %s", plannerModel, clean),
			FixHint: authFixHint(clean),
		})
	} else {
		out = append(out, doctorCheck{
			Name:   "llm_auth_planner",
			Status: doctorPass,
			Detail: fmt.Sprintf("Authenticated to planner model %s", plannerModel),
		})
	}

	decCtx, decCancel := context.WithTimeout(ctx, timeout)
	decModel, decErr := deps.probeDecision(decCtx, settings, resolved, timeout)
	decCancel()
	if decErr != nil {
		clean := sanitizeDoctorError(decErr, secrets...)
		out = append(out, doctorCheck{
			Name:    "llm_auth_decisions",
			Status:  doctorWarn,
			Detail:  fmt.Sprintf("Decision gate probe failed (%s): %s", decModel, clean),
			FixHint: authFixHint(clean),
		})
	} else {
		out = append(out, doctorCheck{
			Name:   "llm_auth_decisions",
			Status: doctorPass,
			Detail: fmt.Sprintf("Authenticated to decision gate %s", decModel),
		})
	}

	if deps.probeLive != nil {
		liveCtx, liveCancel := context.WithTimeout(ctx, timeout)
		liveModel, liveErr := deps.probeLive(liveCtx, settings, resolved, timeout)
		liveCancel()
		if liveErr != nil {
			clean := sanitizeDoctorError(liveErr, secrets...)
			out = append(out, doctorCheck{
				Name:    "llm_auth_live",
				Status:  doctorWarn,
				Detail:  fmt.Sprintf("Live voice auth probe failed (%s): %s", liveModel, clean),
				FixHint: authFixHint(clean),
			})
		} else {
			out = append(out, doctorCheck{
				Name:   "llm_auth_live",
				Status: doctorPass,
				Detail: fmt.Sprintf("Authenticated to live model %s", liveModel),
			})
		}
	}
	return out
}

func probeLiveAuth(
	ctx context.Context,
	settings protocol.Settings,
	resolved doctorBackendResolution,
	_ time.Duration,
) (string, error) {
	var (
		model string
		cc    *genai.ClientConfig
		err   error
	)
	if resolved.Info.Backend == live.BackendAIStudio && resolved.EffectiveAPIKey != "" {
		model = firstNonEmptyStr(
			settings.LiveModel,
			os.Getenv("ADK_COMPUTER_USE_LIVE_MODEL"),
			live.DefaultAIStudioLiveModel,
		)
		cc = &genai.ClientConfig{
			Backend:     genai.BackendGeminiAPI,
			APIKey:      resolved.EffectiveAPIKey,
			HTTPOptions: genai.HTTPOptions{APIVersion: "v1beta"},
		}
	} else {
		model, cc, err = live.ResolveLiveConfig(settings)
		if err != nil {
			return model, err
		}
	}
	client, err := live.NewGenAIClient(ctx, cc)
	if err != nil {
		return model, err
	}
	sess, err := client.Live.Connect(ctx, model, &genai.LiveConnectConfig{
		ResponseModalities:      []genai.Modality{genai.ModalityText},
		InputAudioTranscription: &genai.AudioTranscriptionConfig{},
	})
	if err != nil {
		return model, err
	}
	_ = sess.Close()
	return model, nil
}

func probePlannerAuth(
	ctx context.Context,
	settings protocol.Settings,
	resolved doctorBackendResolution,
	_ time.Duration,
) (string, error) {
	model := live.ResolvePlannerModel(settings)
	var cc *genai.ClientConfig
	if resolved.Info.Backend == live.BackendAIStudio && resolved.EffectiveAPIKey != "" {
		cc = &genai.ClientConfig{
			Backend:     genai.BackendGeminiAPI,
			APIKey:      resolved.EffectiveAPIKey,
			HTTPOptions: genai.HTTPOptions{APIVersion: "v1beta"},
		}
	} else {
		var err error
		cc, err = live.ResolvePlannerClientConfig(settings)
		if err != nil {
			return model, err
		}
	}
	client, err := live.NewGenAIClient(ctx, cc)
	if err != nil {
		return model, err
	}
	_, err = client.Models.GenerateContent(ctx, model, genai.Text("ok"), &genai.GenerateContentConfig{
		MaxOutputTokens: 1,
		ThinkingConfig:  &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelMinimal},
	})
	return model, err
}

const doctorDecisionsProbeQuestionsJSON = `{"ok":{"type":"noul","instructions":"Is this a health check?"}}`

func probeDecisionsAuth(
	ctx context.Context,
	settings protocol.Settings,
	resolved doctorBackendResolution,
	timeout time.Duration,
) (string, error) {
	return probeDecisionsAuthWithEndpoint(ctx, settings, resolved, timeout, "")
}

func probeDecisionsAuthWithEndpoint(
	ctx context.Context,
	settings protocol.Settings,
	resolved doctorBackendResolution,
	timeout time.Duration,
	endpointOverride string,
) (string, error) {
	cfg := decisions.Config{
		Model:    settings.DecisionsModel,
		Endpoint: endpointOverride,
		Timeout:  timeout,
	}
	if resolved.Info.Backend == live.BackendVertex {
		cfg.VertexProject = resolved.Info.Project
		cfg.VertexLocation = resolved.Info.PlannerLocation
	} else {
		cfg.APIKey = resolved.EffectiveAPIKey
	}
	client := decisions.NewClient(cfg)
	model := client.Model()
	_, err := client.Evaluate(
		ctx,
		[]decisions.InputBlock{{Type: "text", Text: "Health check"}},
		[]byte(doctorDecisionsProbeQuestionsJSON),
		timeout,
	)
	return model, err
}

func sanitizeDoctorError(err error, secrets ...string) string {
	if err == nil {
		return ""
	}
	msg := decisions.SanitizeText(err.Error())
	for _, s := range secrets {
		clean := strings.TrimSpace(s)
		if len(clean) >= 6 {
			msg = strings.ReplaceAll(msg, clean, "[REDACTED]")
		}
	}
	return msg
}

func authFixHint(cleanErr string) string {
	msg := strings.ToLower(cleanErr)
	switch {
	case strings.Contains(msg, "401") || strings.Contains(msg, "403") || strings.Contains(msg, "permission") || strings.Contains(msg, "api key"):
		return "Verify your GEMINI_API_KEY is valid (or run `gcloud auth application-default login` for Vertex AI) and has access to the configured model."
	case strings.Contains(msg, "404") || strings.Contains(msg, "not found"):
		return "The configured model is unavailable on this key/project. Check Settings -> Advanced -> Model overrides or switch backend."
	case strings.Contains(msg, "deadline") || strings.Contains(msg, "timeout"):
		return "Network timed out reaching Google APIs. Check internet/proxy connectivity or re-run with `--timeout 15s`."
	default:
		return "Verify your credentials and network connectivity, then re-run `adk-computer-use doctor`."
	}
}

func checkMacOSAppBundle(deps doctorDeps) doctorCheck {
	if p := findMacOSAppBundle(deps); p != "" {
		return doctorCheck{
			Name:   "macos_app",
			Status: doctorPass,
			Detail: p,
		}
	}
	return doctorCheck{
		Name:    "macos_app",
		Status:  doctorWarn,
		Detail:  "adk-computer-use.app not found in ~/Applications or /Applications.",
		FixHint: "Build and install the native Mac app with `./macos/build-app.sh`.",
	}
}

func findMacOSAppBundle(deps doctorDeps) string {
	var candidates []string
	if home, err := deps.homeDir(); err == nil && home != "" {
		candidates = append(candidates, filepath.Join(home, "Applications", "adk-computer-use.app"))
	}
	candidates = append(candidates, "/Applications/adk-computer-use.app")
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			return p
		}
	}
	return ""
}

func checkPermissionsSummary(deps doctorDeps, dataDir string) doctorCheck {
	switch deps.goos {
	case "darwin":
		return doctorCheck{
			Name:    "permissions",
			Status:  doctorPass,
			Detail:  "Run `adk-computer-use doctor permissions` to review or open macOS Screen Recording, Accessibility, and Microphone setup.",
			FixHint: "Run `adk-computer-use doctor permissions --apply` to open the macOS Privacy panes.",
		}
	case "linux":
		checks := deps.linuxDoctor(dataDir)
		failed := 0
		for _, c := range checks {
			if !c.OK {
				failed++
			}
		}
		if failed > 0 {
			return doctorCheck{
				Name:    "permissions",
				Status:  doctorWarn,
				Detail:  fmt.Sprintf("%d Linux desktop host check(s) need attention.", failed),
				FixHint: "Run `adk-computer-use doctor permissions` for full Linux desktop tool & permission diagnostics.",
			}
		}
		return doctorCheck{
			Name:   "permissions",
			Status: doctorPass,
			Detail: "Linux desktop capture and input tools ready.",
		}
	default:
		return doctorCheck{
			Name:   "permissions",
			Status: doctorPass,
			Detail: fmt.Sprintf("No OS desktop permissions required on %s (server + Chrome sandbox mode).", deps.goos),
		}
	}
}

func evaluatePermissionChecks(deps doctorDeps) []doctorCheck {
	_, _, dataDir, _ := doctorConfigPaths(deps)
	switch deps.goos {
	case "linux":
		raw := deps.linuxDoctor(dataDir)
		out := make([]doctorCheck, 0, len(raw))
		for _, chk := range raw {
			st := doctorPass
			if !chk.OK {
				st = doctorFail
			}
			out = append(out, doctorCheck{
				Name:    chk.Name,
				Status:  st,
				Detail:  chk.Detail,
				FixHint: chk.FixHint,
			})
		}
		return out

	case "darwin":
		var out []doctorCheck
		appPath := findMacOSAppBundle(deps)
		if appPath == "" {
			out = append(out, doctorCheck{
				Name:    "macos_app",
				Status:  doctorFail,
				Detail:  "adk-computer-use.app not found in ~/Applications or /Applications.",
				FixHint: "Run `./macos/build-app.sh` first so macOS Privacy & Security can register the app bundle.",
			})
		} else {
			out = append(out, doctorCheck{
				Name:   "macos_app",
				Status: doctorPass,
				Detail: appPath,
			})
		}
		// Never invoke Apple Events / System Events from CLI dry-run (that can trigger an Automation TCC prompt).
		out = append(out,
			doctorCheck{
				Name:        "screen_recording",
				Status:      doctorWarn,
				Detail:      "Verify adk-computer-use.app is toggled ON in System Settings -> Privacy & Security -> Screen & System Audio Recording (or check Permissions... in the menu bar).",
				FixHint:     "Run `adk-computer-use doctor permissions --apply` to open the Screen Recording pane.",
				CanApply:    true,
				ApplyAction: "Open macOS Privacy & Security -> Screen Recording",
			},
			doctorCheck{
				Name:        "accessibility",
				Status:      doctorWarn,
				Detail:      "Verify adk-computer-use.app is toggled ON in System Settings -> Privacy & Security -> Accessibility (or check Permissions... in the menu bar).",
				FixHint:     "Run `adk-computer-use doctor permissions --apply` to open the Accessibility pane.",
				CanApply:    true,
				ApplyAction: "Open macOS Privacy & Security -> Accessibility",
			},
			doctorCheck{
				Name:        "microphone",
				Status:      doctorWarn,
				Detail:      "Verify adk-computer-use.app is allowed in System Settings -> Privacy & Security -> Microphone (required for voice).",
				FixHint:     "Run `adk-computer-use doctor permissions --apply` to open the Microphone pane.",
				CanApply:    true,
				ApplyAction: "Open macOS Privacy & Security -> Microphone",
			},
		)
		return out

	default:
		return []doctorCheck{{
			Name:   "permissions",
			Status: doctorPass,
			Detail: fmt.Sprintf("No OS desktop permissions required on %s.", deps.goos),
		}}
	}
}

func applyDoctorFixes(_ context.Context, deps doctorDeps) ([]string, error) {
	configDir, apiKeyPath, dataDir, err := doctorConfigPaths(deps)
	if err != nil {
		return nil, err
	}
	var applied []string

	for _, dir := range []string{configDir, dataDir} {
		if info, statErr := os.Stat(dir); statErr != nil || !info.IsDir() {
			if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
				return applied, fmt.Errorf("create %s: %w", dir, mkErr)
			}
			applied = append(applied, fmt.Sprintf("Created %s (0700)", dir))
		}
	}

	// Open with O_NOFOLLOW (no Lstat->Chmod race).
	f, openErr := openSecretFileNoFollow(apiKeyPath)
	if openErr == nil {
		info, statErr := f.Stat()
		if statErr != nil {
			_ = f.Close()
			return applied, fmt.Errorf("stat %s: %w", apiKeyPath, statErr)
		}
		if !info.Mode().IsRegular() {
			_ = f.Close()
			return applied, fmt.Errorf("%s must be a regular file", apiKeyPath)
		}
		raw, readErr := io.ReadAll(io.LimitReader(f, 16*1024))
		if readErr != nil {
			_ = f.Close()
			return applied, fmt.Errorf("read %s: %w", apiKeyPath, readErr)
		}
		if deps.goos != "windows" && info.Mode().Perm()&0o077 != 0 {
			if chErr := f.Chmod(0o600); chErr != nil {
				_ = f.Close()
				return applied, fmt.Errorf("chmod 0600 %s: %w", apiKeyPath, chErr)
			}
			applied = append(applied, fmt.Sprintf("Tightened %s permissions to 0600", apiKeyPath))
		}
		_ = f.Close()

		// Populate empty api_key file when GEMINI_API_KEY is in env.
		if strings.TrimSpace(string(raw)) == "" {
			if envKey := firstNonEmptyStr(deps.getenv("GEMINI_API_KEY"), deps.getenv("GOOGLE_API_KEY")); envKey != "" {
				if wrErr := writeSecretFileAtomic(apiKeyPath, []byte(envKey+"\n")); wrErr != nil {
					return applied, fmt.Errorf("write %s: %w", apiKeyPath, wrErr)
				}
				applied = append(applied, fmt.Sprintf("Populated empty %s from GEMINI_API_KEY (0600)", apiKeyPath))
			}
		}
		return applied, nil
	}

	if !errors.Is(openErr, os.ErrNotExist) {
		return applied, fmt.Errorf("api_key file: %w", openErr)
	}

	if envKey := firstNonEmptyStr(deps.getenv("GEMINI_API_KEY"), deps.getenv("GOOGLE_API_KEY")); envKey != "" {
		if wrErr := writeSecretFileAtomic(apiKeyPath, []byte(envKey+"\n")); wrErr != nil {
			return applied, fmt.Errorf("write %s: %w", apiKeyPath, wrErr)
		}
		applied = append(applied, fmt.Sprintf("Saved GEMINI_API_KEY to %s (0600)", apiKeyPath))
	}
	return applied, nil
}

func applyPermissionFixes(ctx context.Context, deps doctorDeps) ([]string, error) {
	if deps.goos != "darwin" {
		return nil, nil
	}
	var (
		applied []string
		errs    []string
	)
	if appPath := findMacOSAppBundle(deps); appPath != "" {
		openCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, err := deps.runCmd(openCtx, "open", appPath, "--args", "--permissions")
		cancel()
		if err != nil {
			errs = append(errs, fmt.Sprintf("launch %s: %v", appPath, err))
		} else {
			applied = append(applied, fmt.Sprintf("Launched %s --permissions (if already running, use Menu Bar -> Permissions...)", appPath))
		}
	}
	panes := []struct {
		label string
		url   string
	}{
		{"Screen Recording", "x-apple.systempreferences:com.apple.preference.security?Privacy_ScreenCapture"},
		{"Accessibility", "x-apple.systempreferences:com.apple.preference.security?Privacy_Accessibility"},
		{"Microphone", "x-apple.systempreferences:com.apple.preference.security?Privacy_Microphone"},
	}
	for _, pane := range panes {
		openCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, err := deps.runCmd(openCtx, "open", pane.url)
		cancel()
		if err != nil {
			errs = append(errs, fmt.Sprintf("open %s pane: %v", pane.label, err))
		} else {
			applied = append(applied, fmt.Sprintf("Opened System Settings -> Privacy & Security -> %s", pane.label))
		}
	}
	if len(errs) > 0 {
		return applied, errors.New(strings.Join(errs, "; "))
	}
	return applied, nil
}

func buildDoctorReport(scope string, apply bool, goos string, checks []doctorCheck, applied []string) doctorReport {
	mode := "dry-run"
	if apply {
		mode = "apply"
	}
	return doctorReport{
		Scope:   scope,
		Mode:    mode,
		OS:      goos,
		OK:      countFailedChecks(checks) == 0,
		Applied: applied,
		Checks:  checks,
	}
}

func countFailedChecks(checks []doctorCheck) int {
	n := 0
	for _, c := range checks {
		if c.Status == doctorFail {
			n++
		}
	}
	return n
}

func writeDoctorReport(w io.Writer, report doctorReport, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(report)
	}
	fmt.Fprintf(w, "adk-computer-use doctor (%s, %s, %s)\n\n", report.Scope, report.Mode, report.OS)
	if len(report.Applied) > 0 {
		fmt.Fprintln(w, "Applied changes:")
		for _, a := range report.Applied {
			fmt.Fprintf(w, "  + %s\n", a)
		}
		fmt.Fprintln(w)
	}
	var recommended []string
	for _, c := range report.Checks {
		tag := strings.ToUpper(string(c.Status))
		fmt.Fprintf(w, "[%s] %s: %s\n", tag, c.Name, c.Detail)
		if c.Status != doctorPass && c.FixHint != "" {
			fmt.Fprintf(w, "       hint: %s\n", c.FixHint)
		}
		if report.Mode == "dry-run" && c.CanApply && c.ApplyAction != "" {
			recommended = append(recommended, c.ApplyAction)
		}
	}
	if len(recommended) > 0 {
		cmd := "adk-computer-use doctor --apply"
		if report.Scope == "permissions" {
			cmd = "adk-computer-use doctor permissions --apply"
		}
		fmt.Fprintf(w, "\nRecommended changes (run `%s`):\n", cmd)
		for i, r := range recommended {
			fmt.Fprintf(w, "  %s. %s\n", strconv.Itoa(i+1), r)
		}
	}
	return nil
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func isTruthyEnv(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}
