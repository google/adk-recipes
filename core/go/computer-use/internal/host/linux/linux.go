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

// Package linux implements ADK Computer Use's native Linux desktop host.
//
// It auto-detects Wayland/GNOME vs X11 capture and input tools, persists
// HMAC-SHA256 pairing credentials with 0600 permissions, connects dual
// authenticated WebSockets (/host and /frames), streams <=1fps diff-gated JPEG
// frames capped at 1280px wide and 256KB, and executes ActionCommands with smooth
// Bezier cursor motion, password-manager/polkit denylist checks, and commit-time
// 128px crop dHash verification.
package linux

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/host/hostcore"
	"github.com/google/adk-recipes/core/go/computer-use/internal/host/overlayrender"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/core/go/computer-use/internal/vision"
)

const (
	defaultServerURL        = "http://127.0.0.1:4848"
	defaultFrameInterval    = time.Second
	defaultMaxFrameWidth    = 1280
	defaultMaxFrameBytes    = protocol.MaxJPEGFrameBytes
	defaultFrameDiffMax     = 1
	maxStaticSkipWindow     = 5 * time.Second
	hostVersion             = "0.1.0"
	x11PointerPollInterval  = 45 * time.Millisecond
	hyprPointerPollInterval = 140 * time.Millisecond

	xi2ReasonRawMotion = "xi2_raw_motion"
	xi2ReasonRawButton = "xi2_raw_button"
	xi2ReasonRawKey    = "xi2_raw_key"
)

// ErrUnsupported indicates the active Linux backend cannot fulfill an action
// or option (for example, wait_for_change with then_*/step_* when region
// capture is unavailable).
var ErrUnsupported = errors.New("unsupported")

// PointerTolerance selects how much physical pointer movement triggers auto-yield.
type PointerTolerance = hostcore.PointerTolerance

const (
	PointerToleranceSensitive  = hostcore.ToleranceSensitive
	PointerToleranceStandard   = hostcore.ToleranceStandard
	PointerToleranceController = hostcore.ToleranceController
)

// ParsePointerTolerance normalizes a pointer tolerance mode, defaulting to standard.
func ParsePointerTolerance(raw string) PointerTolerance {
	tol, _ := hostcore.ParsePointerTolerance(raw)
	return tol
}

// DisplayServer identifies the detected Linux graphical session type.
type DisplayServer string

const (
	DisplayWayland DisplayServer = "wayland"
	DisplayX11     DisplayServer = "x11"
	DisplayUnknown DisplayServer = "unknown"
)

// ToolSet records the discovered capture, input, window, and browser binaries.
type ToolSet struct {
	DisplayServer DisplayServer
	CaptureTool   string // "gdbus", "grim", "import", "scrot", or ""
	InputTool     string // "ydotool", "wtype", "xdotool", or ""
	WindowTool    string // "xdotool", "swaymsg", "hyprctl", or ""
	BrowserBin    string // Chrome/Chromium path for optional --overlay window
}

// DoctorCheck reports the result of a single host environment diagnostic check.
type DoctorCheck struct {
	Name    string `json:"name"`
	OK      bool   `json:"ok"`
	Detail  string `json:"detail"`
	FixHint string `json:"fix_hint,omitempty"`
}

// Config configures the native Linux desktop host.
type Config struct {
	ServerURL        string
	Name             string
	DataDir          string
	ClipDir          string
	AutoApproveLocal bool
	LaunchOverlay    bool
	// NativeOverlay opts into the best-effort pure-Go X11 32-bit ARGB overlay
	// (strictly OFF by default on Linux so headless/Docker/OSWorld stay untouched;
	// enable with ADK_COMPUTER_USE_NATIVE_OVERLAY=1).
	NativeOverlay bool
	AutoStart     bool

	FrameInterval time.Duration
	MaxFrameWidth int
	MaxFrameBytes int
	HTTPClient    *http.Client
	Stdout        io.Writer
	Runner        CommandRunner
	// ConfirmPrompt optionally overrides the interactive /dev/tty confirmation
	// prompt (used in tests or custom CLI frontends).
	ConfirmPrompt func(ctx context.Context, actionID, summary, reason string) (bool, error)
}

// Credential stores paired host authentication material on disk (mode 0600).
type Credential = hostcore.Creds

// Point is an integer pixel coordinate on the Linux desktop.
type Point = hostcore.Point

// CommandRunner abstracts subprocess execution for unit testing.
type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// StdinCommandRunner is optionally implemented by CommandRunner implementations
// that support piping sensitive input via stdin instead of argv (/proc/<pid>/cmdline).
type StdinCommandRunner interface {
	RunWithStdin(ctx context.Context, stdin io.Reader, name string, args ...string) ([]byte, error)
}

type execRunner struct{}

func (execRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("%s %s: %w (%s)", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func (execRunner) RunWithStdin(ctx context.Context, stdin io.Reader, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = stdin
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("%s %s: %w (%s)", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func (h *Host) runWithStdin(ctx context.Context, stdin io.Reader, name string, args ...string) ([]byte, error) {
	if sr, ok := h.runner.(StdinCommandRunner); ok {
		return sr.RunWithStdin(ctx, stdin, name, args...)
	}
	return h.runner.Run(ctx, name, args...)
}

// DetectTools inspects environment variables and PATH to select the best
// available screenshot, input injection, active-window, and overlay tools.
func DetectTools(getenv func(string) string, lookPath func(string) (string, error)) ToolSet {
	if getenv == nil {
		getenv = os.Getenv
	}
	if lookPath == nil {
		lookPath = exec.LookPath
	}

	has := func(bin string) bool {
		_, err := lookPath(bin)
		return err == nil
	}

	wayland := strings.TrimSpace(getenv("WAYLAND_DISPLAY")) != "" ||
		strings.EqualFold(strings.TrimSpace(getenv("XDG_SESSION_TYPE")), "wayland")
	x11 := strings.TrimSpace(getenv("DISPLAY")) != ""
	desktop := strings.ToLower(getenv("XDG_CURRENT_DESKTOP"))
	isGNOME := strings.Contains(desktop, "gnome") || strings.Contains(desktop, "ubuntu")

	ts := ToolSet{DisplayServer: DisplayUnknown}
	switch {
	case wayland:
		ts.DisplayServer = DisplayWayland
	case x11:
		ts.DisplayServer = DisplayX11
	}

	// Capture tool preference: prefer xdg-desktop-portal (gdbus), grim, import, scrot
	// (never restricted org.gnome.Shell.Screenshot).
	if wayland {
		switch {
		case isGNOME && has("gdbus"):
			ts.CaptureTool = "gdbus"
		case has("grim"):
			ts.CaptureTool = "grim"
		case has("gdbus"):
			ts.CaptureTool = "gdbus"
		case x11 && has("import"):
			ts.CaptureTool = "import"
		case x11 && has("scrot"):
			ts.CaptureTool = "scrot"
		}
	} else {
		switch {
		case has("scrot"):
			ts.CaptureTool = "scrot"
		case has("import"):
			ts.CaptureTool = "import"
		case has("gdbus"):
			ts.CaptureTool = "gdbus"
		case has("grim"):
			ts.CaptureTool = "grim"
		}
	}

	// Input injection tool preference.
	if wayland {
		switch {
		case has("ydotool"):
			ts.InputTool = "ydotool"
		case has("wtype"):
			ts.InputTool = "wtype"
		case x11 && has("xdotool"):
			ts.InputTool = "xdotool"
		}
	} else {
		switch {
		case has("xdotool"):
			ts.InputTool = "xdotool"
		case has("ydotool"):
			ts.InputTool = "ydotool"
		case has("wtype"):
			ts.InputTool = "wtype"
		}
	}

	// Focused window detection tool preference.
	// Only advertise tools with a working focused-window implementation so
	// denylist protection never silently fails open.
	switch {
	case wayland && has("hyprctl") && strings.Contains(desktop, "hyprland"):
		ts.WindowTool = "hyprctl"
	case wayland && has("swaymsg") && strings.Contains(desktop, "sway"):
		ts.WindowTool = "swaymsg"
	case x11 && has("xdotool"):
		ts.WindowTool = "xdotool"
	}

	// Browser binary for optional frameless --overlay HUD window.
	for _, candidate := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser"} {
		if p, err := lookPath(candidate); err == nil {
			ts.BrowserBin = p
			break
		}
	}

	return ts
}

// DenylistedPatterns lists window/application substrings where input injection
// is strictly refused (password managers, polkit prompts, keyrings).
var DenylistedPatterns = []string{
	"1password",
	"bitwarden",
	"keepass",
	"keepassxc",
	"lastpass",
	"dashlane",
	"enpass",
	"polkit",
	"pkexec",
	"gnome-keyring",
	"seahorse",
	"kwallet",
	"pinentry",
	"gcr-prompter",
	"ssh-askpass",
	"auth-dialog",
	"keyring",
}

// IsDenylistedWindow reports whether the focused app or window title matches a
// protected password manager, polkit agent, or keyring prompt.
func IsDenylistedWindow(app, title string) (bool, string) {
	combined := strings.ToLower(strings.TrimSpace(app) + " " + strings.TrimSpace(title))
	if combined == "" {
		return false, ""
	}
	for _, pat := range DenylistedPatterns {
		if strings.Contains(combined, pat) {
			return true, pat
		}
	}
	return false, ""
}

// ScaleCoord converts normalized 0..1000 coordinates to pixel coordinates on a
// screenW x screenH display.
func ScaleCoord(normX, normY, screenW, screenH int) (int, int) {
	return hostcore.ScaleNorm(normX, normY, screenW, screenH)
}

// BezierPath generates smooth cubic Bezier cursor steps between (x0, y0) and
// (x1, y1) along with the per-step sleep duration for the requested ActionSpeed.
func BezierPath(x0, y0, x1, y1 int, speed protocol.ActionSpeed) ([]Point, time.Duration) {
	return hostcore.BezierPath(Point{X: x0, Y: y0}, Point{X: x1, Y: y1}, speed)
}

// Host runs the native Linux ADK Computer Use host lifecycle.
type linuxOverlaySink interface {
	Update(snap protocol.OverlaySnapshot)
	Close() error
}

func linuxNativeOverlayEnabled(cfg Config) bool {
	if cfg.NativeOverlay {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_NATIVE_OVERLAY"))) {
	case "1", "true", "on", "yes":
		return true
	default:
		return false
	}
}

func (h *Host) updateNativeOverlay(snap protocol.OverlaySnapshot) {
	if h == nil {
		return
	}
	h.mu.Lock()
	ov := h.nativeOverlay
	h.mu.Unlock()
	if ov != nil {
		ov.Update(snap)
	}
}

type Host struct {
	cfg    Config
	tools  ToolSet
	client *http.Client
	runner CommandRunner
	stdout io.Writer
	rt     *hostcore.HostRuntime

	ttyMu sync.Mutex

	mu                sync.Mutex
	cred              *Credential
	pointerWakeCh     chan struct{}
	scanNow           chan struct{} // the server asks for the controls
	frameCapturer     func(ctx context.Context) (image.Image, error)
	waitPollInterval  time.Duration
	overlayCmd        *exec.Cmd
	nativeOverlay     linuxOverlaySink
	lastFrame         []byte
	lastW             int
	lastH             int
	nativeW           int
	nativeH           int
	lastSyntheticAt   time.Time
	syntheticInFlight atomic.Int32
	cursorX           int
	cursorY           int
	sessionActive     bool
	yieldTracker      *hostcore.YieldTracker
	pointerPoll       time.Duration
}

type linuxDriver Host

// New constructs a native Linux Host with normalized defaults and auto-detected tools.
func New(cfg Config) *Host {
	if strings.TrimSpace(cfg.ServerURL) == "" {
		cfg.ServerURL = defaultServerURL
	}
	cfg.ServerURL = strings.TrimRight(cfg.ServerURL, "/")
	if strings.TrimSpace(cfg.Name) == "" {
		if hn, err := os.Hostname(); err == nil && hn != "" {
			cfg.Name = hn
		} else {
			cfg.Name = "linux-desktop"
		}
	}
	if strings.TrimSpace(cfg.DataDir) == "" {
		cfg.DataDir = defaultConfigDir()
	}
	if cfg.FrameInterval <= 0 {
		cfg.FrameInterval = defaultFrameInterval
	}
	if cfg.MaxFrameWidth <= 0 {
		cfg.MaxFrameWidth = defaultMaxFrameWidth
	}
	if cfg.MaxFrameBytes <= 0 {
		cfg.MaxFrameBytes = defaultMaxFrameBytes
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	runner := cfg.Runner
	if runner == nil {
		runner = execRunner{}
	}
	stdout := cfg.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}

	h := &Host{
		cfg:          cfg,
		tools:        DetectTools(os.Getenv, exec.LookPath),
		client:       client,
		runner:       runner,
		stdout:       stdout,
		lastW:        defaultMaxFrameWidth,
		lastH:        720,
		yieldTracker: hostcore.NewYieldTracker(PointerToleranceStandard),
		scanNow:      make(chan struct{}, 1),
	}
	h.rt = hostcore.NewHostRuntime((*linuxDriver)(h), hostcore.RuntimeConfig{
		ServerURL:     cfg.ServerURL,
		FrameInterval: cfg.FrameInterval,
		FrameGate: hostcore.FrameGateConfig{
			MaxDiffBits:   defaultFrameDiffMax,
			MaxStaticSkip: maxStaticSkipWindow,
		},
		Creds: func() (hostcore.Creds, error) {
			h.mu.Lock()
			cred := h.cred
			h.mu.Unlock()
			if cred == nil {
				return hostcore.Creds{}, hostcore.ErrAuthRejected
			}
			return *cred, nil
		},
		OnSessionStart:   h.onSessionStart,
		OnControlMessage: h.handleCustomControl,
	})
	return h
}

// Doctor inspects the Linux desktop environment, capture/input tools, and
// required device/credential permissions for `adk-computer-use host linux --doctor`.
func (h *Host) Doctor() []DoctorCheck {
	checks := make([]DoctorCheck, 0, 6)

	// 1. Display server.
	if h.tools.DisplayServer == DisplayUnknown {
		checks = append(checks, DoctorCheck{
			Name:    "display_server",
			OK:      false,
			Detail:  "neither WAYLAND_DISPLAY nor DISPLAY is set",
			FixHint: "Run inside a graphical Wayland or X11 session, or export DISPLAY / WAYLAND_DISPLAY.",
		})
	} else {
		checks = append(checks, DoctorCheck{
			Name:   "display_server",
			OK:     true,
			Detail: string(h.tools.DisplayServer),
		})
	}

	// 2. Capture tool.
	if h.tools.CaptureTool == "" {
		checks = append(checks, DoctorCheck{
			Name:    "capture_tool",
			OK:      false,
			Detail:  "no screenshot tool found",
			FixHint: "Install grim (Wayland wlroots), xdg-desktop-portal + gdbus (GNOME), scrot, or imagemagick (import).",
		})
	} else {
		detail := h.tools.CaptureTool
		if detail == "gdbus" {
			detail = "gdbus (org.freedesktop.portal.Screenshot)"
		}
		checks = append(checks, DoctorCheck{
			Name:   "capture_tool",
			OK:     true,
			Detail: detail,
		})
	}

	// 3. Input tool.
	if h.tools.InputTool == "" {
		checks = append(checks, DoctorCheck{
			Name:    "input_tool",
			OK:      false,
			Detail:  "no input injection tool found",
			FixHint: "Install ydotool (Wayland) or xdotool (X11).",
		})
	} else {
		checks = append(checks, DoctorCheck{
			Name:   "input_tool",
			OK:     true,
			Detail: h.tools.InputTool,
		})
	}

	// 4. Focused window tool (for denylist protection).
	switch h.tools.WindowTool {
	case "xdotool", "swaymsg", "hyprctl":
		checks = append(checks, DoctorCheck{
			Name:   "window_tool",
			OK:     true,
			Detail: h.tools.WindowTool,
		})
	default:
		detail := "no focused-window detector found (mutating actions fail closed)"
		if h.tools.WindowTool != "" {
			detail = fmt.Sprintf(
				"unsupported focused-window tool %q (mutating actions fail closed)",
				h.tools.WindowTool,
			)
		}
		checks = append(checks, DoctorCheck{
			Name:    "window_tool",
			OK:      false,
			Detail:  detail,
			FixHint: "Install xdotool (X11), swaymsg (Sway), or hyprctl (Hyprland).",
		})
	}

	// 5. Input & credential permissions.
	permOK := true
	permDetails := []string{}
	permHints := []string{}
	if h.tools.InputTool == "ydotool" {
		if f, err := os.OpenFile("/dev/uinput", os.O_RDWR, 0); err == nil {
			_ = f.Close()
			permDetails = append(permDetails, "/dev/uinput accessible")
		} else {
			sockFound := false
			for _, p := range []string{
				filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), ".ydotool_socket"),
				"/tmp/.ydotool_socket",
			} {
				if p != "" && p != ".ydotool_socket" {
					if _, serr := os.Stat(p); serr == nil {
						sockFound = true
						permDetails = append(permDetails, "ydotoold socket "+p)
						break
					}
				}
			}
			if !sockFound {
				permOK = false
				permDetails = append(permDetails, "/dev/uinput not writable and no ydotoold socket")
				permHints = append(permHints, "Start ydotoold or add your user to the input group for /dev/uinput.")
			}
		}
	}
	if info, err := os.Stat(h.CredentialPath()); err == nil {
		if perm := info.Mode().Perm(); perm != 0o600 {
			permOK = false
			permDetails = append(permDetails, fmt.Sprintf("%s mode is %04o (expected 0600)", h.CredentialPath(), perm))
			permHints = append(permHints, "Run: chmod 600 "+h.CredentialPath())
		} else {
			permDetails = append(permDetails, "credential file 0600")
		}
	}
	if len(permDetails) == 0 {
		permDetails = append(permDetails, "ok")
	}
	checks = append(checks, DoctorCheck{
		Name:    "permissions",
		OK:      permOK,
		Detail:  strings.Join(permDetails, "; "),
		FixHint: strings.Join(permHints, " "),
	})

	// 6. Interactive /dev/tty confirmation availability.
	if tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0); err == nil {
		_ = tty.Close()
		checks = append(checks, DoctorCheck{
			Name:   "tty_confirm",
			OK:     true,
			Detail: "/dev/tty available for physical confirmation prompts",
		})
	} else {
		checks = append(checks, DoctorCheck{
			Name:    "tty_confirm",
			OK:      false,
			Detail:  "/dev/tty unavailable (confirm_required actions will fail closed)",
			FixHint: "Run `adk-computer-use host linux` from an interactive terminal to approve confirm_required prompts.",
		})
	}

	return checks
}

// Tools returns the auto-detected Linux capture/input/window toolset.
func (h *Host) Tools() ToolSet {
	return h.tools
}

// SetTools overrides auto-detected tools (primarily for tests).
func (h *Host) SetTools(ts ToolSet) {
	h.tools = ts
}

// SetPointerTolerance updates the physical mouse auto-yield tolerance live.
func (h *Host) SetPointerTolerance(tol PointerTolerance) {
	h.mu.Lock()
	tr := h.yieldTracker
	if tr == nil {
		tr = hostcore.NewYieldTracker(PointerToleranceStandard)
		h.yieldTracker = tr
	}
	h.mu.Unlock()
	tr.SetTolerance(tol)
}

// PointerTolerance returns the active physical pointer auto-yield tolerance.
func (h *Host) PointerTolerance() PointerTolerance {
	h.mu.Lock()
	tr := h.yieldTracker
	h.mu.Unlock()
	if tr == nil {
		return PointerToleranceStandard
	}
	return tr.Tolerance()
}

// SetSessionActive toggles whether the background pointer auto-yield monitor
// actively polls for physical mouse overrides.
func (h *Host) SetSessionActive(active bool) {
	h.mu.Lock()
	changed := h.sessionActive != active
	h.sessionActive = active
	tr := h.yieldTracker
	h.mu.Unlock()
	if changed && tr != nil {
		tr.Reset()
	}
}

func (h *Host) noteSyntheticMove() {
	h.mu.Lock()
	h.lastSyntheticAt = time.Now()
	tr := h.yieldTracker
	h.mu.Unlock()
	if tr != nil {
		tr.NoteSyntheticMove()
	}
}

func (h *Host) beginSyntheticInput() func() {
	h.syntheticInFlight.Add(1)
	h.noteSyntheticMove()
	return func() {
		h.noteSyntheticMove()
		h.syntheticInFlight.Add(-1)
	}
}

func (h *Host) isSyntheticInputActive() bool {
	if h.syntheticInFlight.Load() > 0 {
		return true
	}
	h.mu.Lock()
	recent := !h.lastSyntheticAt.IsZero() && time.Since(h.lastSyntheticAt) < 180*time.Millisecond
	h.mu.Unlock()
	return recent
}

// CredentialPath returns the path to host_cred.json inside DataDir.
func (h *Host) CredentialPath() string {
	return filepath.Join(h.cfg.DataDir, "host_cred.json")
}

// LoadCredential loads persisted host credentials for the configured server URL.
func (h *Host) LoadCredential() (*Credential, error) {
	c, err := hostcore.LoadCreds(h.CredentialPath())
	if err != nil {
		return nil, err
	}
	if c.ServerURL != "" && c.ServerURL != h.cfg.ServerURL {
		return nil, fmt.Errorf("credential is for %s, expected %s", c.ServerURL, h.cfg.ServerURL)
	}
	return &c, nil
}

// SaveCredential persists host credentials with strict 0600 file permissions.
func (h *Host) SaveCredential(c Credential) error {
	c.ServerURL = h.cfg.ServerURL
	return hostcore.SaveCreds(h.CredentialPath(), c)
}

// Pair executes the 6-digit pairing handshake against /api/pair/start and
// /api/pair/poll/{id}, printing the 6-digit code clearly to stdout.
func (h *Host) Pair(ctx context.Context) (*Credential, error) {
	cred, err := hostcore.PairWithServer(
		ctx,
		h.client,
		h.cfg.ServerURL,
		h.cfg.Name,
		"linux",
		func(code string) {
			_, _ = fmt.Fprintf(h.stdout, "\n+------------------------------------------+\n")
			_, _ = fmt.Fprintf(h.stdout, "|  ADK Computer Use Linux Host Pairing Code: %s  |\n", code)
			_, _ = fmt.Fprintf(h.stdout, "+------------------------------------------+\n")
			_, _ = fmt.Fprintf(
				h.stdout,
				"Approve this code in ADK Computer Use Control Center (%s)\n\n",
				h.cfg.ServerURL,
			)
		},
		hostcore.WithAutoApproveLocal(h.cfg.AutoApproveLocal),
		hostcore.WithHostVersion(hostVersion),
	)
	if err != nil {
		return nil, err
	}
	if err := h.SaveCredential(cred); err != nil {
		return nil, err
	}
	return &cred, nil
}

// Run pairs if needed, optionally launches the frameless HUD overlay window,
// connects dual WebSockets (/host + /frames), and runs until ctx is canceled.
func (h *Host) Run(ctx context.Context) error {
	cred, err := h.LoadCredential()
	if err != nil {
		cred, err = h.Pair(ctx)
		if err != nil {
			return err
		}
	}
	h.mu.Lock()
	h.cred = cred
	h.mu.Unlock()

	if h.cfg.LaunchOverlay {
		_ = h.startOverlayWindow()
		defer h.stopOverlayWindow()
	}
	if linuxNativeOverlayEnabled(h.cfg) {
		if ov, ovErr := startNativeX11Overlay(); ovErr == nil && ov != nil {
			h.mu.Lock()
			h.nativeOverlay = ov
			h.mu.Unlock()
			defer func() {
				h.mu.Lock()
				cur := h.nativeOverlay
				h.nativeOverlay = nil
				h.mu.Unlock()
				if cur != nil {
					_ = cur.Close()
				}
			}()
		} else if ovErr != nil {
			_, _ = fmt.Fprintf(
				h.stdout,
				"adk-computer-use linux native x11 overlay unavailable (%v); continuing without native overlay\n",
				ovErr,
			)
		}
	}

	backoff := time.Second
	for {
		err := h.runSession(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, hostcore.ErrAuthRejected) {
			_ = os.Remove(h.CredentialPath())
			newCred, pairErr := h.Pair(ctx)
			if pairErr != nil {
				return pairErr
			}
			h.mu.Lock()
			h.cred = newCred
			h.mu.Unlock()
			backoff = time.Second
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
			if backoff < 10*time.Second {
				backoff *= 2
			}
		}
	}
}

func (d *linuxDriver) Hello() map[string]any {
	h := (*Host)(d)
	return map[string]any{
		"platform":     "linux",
		"version":      hostVersion,
		"display":      string(h.tools.DisplayServer),
		"capabilities": []string{"capture_crop_phash", "request_frame", "tty_confirm"},
	}
}

func (d *linuxDriver) CaptureFrame(ctx context.Context, force bool) error {
	return (*Host)(d).captureAndSendFrame(ctx, force)
}

func (d *linuxDriver) CaptureCropPHash(ctx context.Context, x, y int) (string, error) {
	if frame := (*Host)(d).freshestFrame(ctx); len(frame) > 0 {
		return vision.CropDHash(frame, x, y, 128)
	}
	return "", nil
}

func (d *linuxDriver) ExecuteAction(ctx context.Context, cmd protocol.ActionCommand) (hostcore.ActionOutcome, error) {
	ack, err := (*Host)(d).ExecuteActionAck(ctx, cmd)
	status := ""
	if errors.Is(err, ErrUnsupported) {
		status = "unsupported"
	}
	return hostcore.ActionOutcome{Ack: ack, Status: status}, err
}

func (h *Host) runSession(ctx context.Context) error {
	return h.rt.RunSession(ctx)
}

func (h *Host) onSessionStart(sessionCtx context.Context) (func(), error) {
	pointerWakeCh := make(chan struct{}, 1)
	h.mu.Lock()
	h.pointerWakeCh = pointerWakeCh
	h.mu.Unlock()

	if h.cfg.AutoStart {
		if err := h.rt.WriteHostJSON(sessionCtx, map[string]any{
			"type": "session_start",
		}); err != nil {
			h.mu.Lock()
			if h.pointerWakeCh == pointerWakeCh {
				h.pointerWakeCh = nil
			}
			h.mu.Unlock()
			return nil, fmt.Errorf("auto-start session_start: %w", err)
		}
		h.SetSessionActive(true)
	}

	// Background physical mouse auto-yield monitor while a session is active.
	go h.monitorPointerYield(sessionCtx)

	// On X11 with real runtime, also attach pure-Go XInputExtension 2.1 raw
	// physical-takeover monitor (falls back silently to monitorPointerYield).
	var stopXI2 func()
	if h.tools.DisplayServer == DisplayX11 {
		if _, isDefault := h.runner.(execRunner); isDefault {
			if stop, xiErr := startX11XI2TakeoverMonitor(sessionCtx, func(reason string) {
				h.handleXI2TakeoverEvent(sessionCtx, reason)
			}); xiErr == nil && stop != nil {
				stopXI2 = stop
			}
		}
	}

	// Optional AT-SPI2 periodic control scanner (strictly skips denylisted apps).
	if h.tools.CaptureTool == "gdbus" || h.tools.WindowTool == "gdbus" {
		if _, isDefault := h.runner.(execRunner); isDefault {
			go h.scanControls(sessionCtx, 1500*time.Millisecond, func(ctx context.Context, w, hgt int) ([]LinuxControl, error) {
				return ScanATSPIControls(ctx, h.runner, w, hgt)
			})
		}
	}

	return func() {
		if stopXI2 != nil {
			stopXI2()
		}
		h.mu.Lock()
		if h.pointerWakeCh == pointerWakeCh {
			h.pointerWakeCh = nil
		}
		ov := h.nativeOverlay
		h.mu.Unlock()
		if ov != nil {
			ov.Update(protocol.OverlaySnapshot{})
		}
	}, nil
}

// scanControls sends the control list on every tick and whenever the server asks for it, also when nothing changed: that is
// how the server knows that the list is newer than the last action.
func (h *Host) scanControls(ctx context.Context, every time.Duration, scan func(ctx context.Context, w, h int) ([]LinuxControl, error)) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-h.scanNow:
		case <-ticker.C:
		}
		app, title, winErr := h.focusedWindow(ctx)
		if winErr != nil {
			continue
		}
		if denied, _ := IsDenylistedWindow(app, title); denied {
			continue
		}
		nw, nh := h.NativeSize()
		if nw <= 0 || nh <= 0 {
			continue
		}
		scanCtx, scanCancel := context.WithTimeout(ctx, 300*time.Millisecond)
		controls, scanErr := scan(scanCtx, nw, nh)
		scanCancel()
		if scanErr != nil || len(controls) == 0 {
			continue
		}
		_ = h.rt.WriteHostJSON(ctx, map[string]any{
			"type":     "ax_controls_snapshot",
			"app":      app,
			"controls": controls,
		})
	}
}

func (h *Host) handleControlMessage(ctx context.Context, raw []byte) {
	h.rt.HandleControl(ctx, raw)
}

func (h *Host) handleCustomControl(ctx context.Context, msgType string, env map[string]any, raw []byte) {
	switch msgType {
	case "safety":
		h.handleSafetyEnvelope(ctx, env)

	case "request_controls":
		select {
		case h.scanNow <- struct{}{}:
		default:
		}

	case "overlay":
		if snap, ok := overlayrender.ParseOverlaySnapshot(raw); ok {
			h.updateNativeOverlay(snap)
		}

	case "emergency_stop":
		h.updateNativeOverlay(protocol.OverlaySnapshot{})

	case "settings":
		h.applySettingsEnvelope(env)

	case "session_state", "state":
		h.applySessionStateEnvelope(env)

	case "hud":
		if payload, ok := env["payload"].(map[string]any); ok {
			switch pt, _ := payload["type"].(string); pt {
			case "safety":
				h.handleSafetyEnvelope(ctx, payload)
			case "settings":
				h.applySettingsEnvelope(payload)
			case "session_state", "state":
				h.applySessionStateEnvelope(payload)
			}
		}
	}
}

func (h *Host) applySettingsEnvelope(env map[string]any) {
	src := env
	if nested, ok := env["settings"].(map[string]any); ok {
		src = nested
	}
	if raw, ok := src["pointer_tolerance"].(string); ok && strings.TrimSpace(raw) != "" {
		h.SetPointerTolerance(ParsePointerTolerance(raw))
	}
}

func (h *Host) applySessionStateEnvelope(env map[string]any) {
	if active, ok := env["active"].(bool); ok {
		h.SetSessionActive(active)
		return
	}
	if active, ok := env["session_active"].(bool); ok {
		h.SetSessionActive(active)
	}
}

// PointerPosition queries the current desktop pointer position using
// `xdotool getmouselocation --shell` (X11) or `hyprctl -j cursorpos` (Hyprland).
func (h *Host) PointerPosition(ctx context.Context) (Point, error) {
	if h.tools.WindowTool == "hyprctl" {
		out, err := h.runner.Run(ctx, "hyprctl", "-j", "cursorpos")
		if err != nil {
			return Point{}, err
		}
		return parseHyprctlCursorPos(out)
	}
	if h.tools.DisplayServer == DisplayX11 || h.tools.InputTool == "xdotool" || h.tools.WindowTool == "xdotool" {
		out, err := h.runner.Run(ctx, "xdotool", "getmouselocation", "--shell")
		if err != nil {
			return Point{}, err
		}
		return parseXdotoolMouseLocation(out)
	}
	return Point{}, errors.New("pointer position query unsupported on current display server")
}

func (h *Host) canQueryPointerPosition() bool {
	return h.tools.WindowTool == "hyprctl" ||
		h.tools.DisplayServer == DisplayX11 ||
		h.tools.InputTool == "xdotool" ||
		h.tools.WindowTool == "xdotool"
}

func (h *Host) pointerPollInterval() time.Duration {
	h.mu.Lock()
	override := h.pointerPoll
	h.mu.Unlock()
	if override > 0 {
		return override
	}
	if h.tools.WindowTool == "hyprctl" {
		return hyprPointerPollInterval
	}
	return x11PointerPollInterval
}

// monitorPointerYield polls the desktop pointer while a session is active,
// ignores moves within 250ms of synthetic movePointerSmooth, sends user_yield
// on physical movement exceeding the configured PointerTolerance, and
// auto-resumes safety_state=active after 1.5s idle.
func (h *Host) monitorPointerYield(ctx context.Context) {
	if !h.canQueryPointerPosition() {
		return
	}
	h.mu.Lock()
	wakeCh := h.pointerWakeCh
	h.mu.Unlock()

	ticker := time.NewTicker(h.pointerPollInterval())
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.pollPointerYieldOnce(ctx)
		case <-wakeCh:
			h.pollPointerYieldOnce(ctx)
		}
	}
}

func (h *Host) handleXI2TakeoverEvent(ctx context.Context, reason string) {
	h.mu.Lock()
	active := h.sessionActive
	wakeCh := h.pointerWakeCh
	tr := h.yieldTracker
	if tr == nil {
		tr = hostcore.NewYieldTracker(PointerToleranceStandard)
		h.yieldTracker = tr
	}
	h.mu.Unlock()
	if !active || h.isSyntheticInputActive() {
		return
	}

	// Raw pointer motion wakes YieldTracker polling so 1-count mouse jitter
	// respects pointer_tolerance and auto-resumes cleanly.
	if reason == xi2ReasonRawMotion {
		if wakeCh != nil {
			select {
			case wakeCh <- struct{}{}:
			default:
			}
		} else {
			h.pollPointerYieldOnce(ctx)
		}
		return
	}

	// Physical clicks and key presses yield immediately, emitted once per
	// non-yielded -> yielded transition so YieldTracker can auto-resume cleanly.
	if tr.ForceYield() != hostcore.YieldYielded {
		return
	}
	h.rt.CancelAllAndNotify(ctx, "user_yielded: "+reason)
	if h.rt.ControlConnected() {
		_ = h.rt.WriteHostJSON(ctx, map[string]any{
			"type":   "safety_state",
			"state":  "yielded",
			"reason": reason,
		})
	}
}

func (h *Host) pollPointerYieldOnce(ctx context.Context) {
	h.mu.Lock()
	active := h.sessionActive
	tr := h.yieldTracker
	if tr == nil {
		tr = hostcore.NewYieldTracker(PointerToleranceStandard)
		h.yieldTracker = tr
	}
	h.mu.Unlock()
	if !active || !h.rt.ControlConnected() {
		return
	}

	pos, err := h.PointerPosition(ctx)
	if err != nil {
		if tr.CheckIdleResume() == hostcore.YieldResumed {
			_ = h.rt.WriteHostJSON(ctx, map[string]any{
				"type":  "safety_state",
				"state": "active",
			})
		}
		return
	}

	switch tr.Update(pos, false) {
	case hostcore.YieldYielded:
		h.rt.CancelAllAndNotify(ctx, "user_yielded: physical_mouse")
		_ = h.rt.WriteHostJSON(ctx, map[string]any{
			"type":   "user_yield",
			"reason": "physical_mouse",
		})
	case hostcore.YieldResumed:
		_ = h.rt.WriteHostJSON(ctx, map[string]any{
			"type":  "safety_state",
			"state": "active",
		})
	}
}

func parseXdotoolMouseLocation(raw []byte) (Point, error) {
	var x, y int
	var hasX, hasY bool
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch strings.TrimSpace(k) {
		case "X":
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				return Point{}, fmt.Errorf("parse xdotool X=%q: %w", v, err)
			}
			x = n
			hasX = true
		case "Y":
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				return Point{}, fmt.Errorf("parse xdotool Y=%q: %w", v, err)
			}
			y = n
			hasY = true
		}
	}
	if !hasX || !hasY {
		return Point{}, fmt.Errorf("xdotool mouse location missing X/Y: %q", strings.TrimSpace(string(raw)))
	}
	return Point{X: x, Y: y}, nil
}

func parseHyprctlCursorPos(raw []byte) (Point, error) {
	var payload struct {
		X *float64 `json:"x"`
		Y *float64 `json:"y"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(raw), &payload); err != nil {
		return Point{}, fmt.Errorf("parse hyprctl cursorpos: %w", err)
	}
	if payload.X == nil || payload.Y == nil {
		return Point{}, fmt.Errorf("hyprctl cursorpos missing x/y: %q", strings.TrimSpace(string(raw)))
	}
	return Point{
		X: int(math.Round(*payload.X)),
		Y: int(math.Round(*payload.Y)),
	}, nil
}

func (h *Host) handleSafetyEnvelope(ctx context.Context, env map[string]any) {
	verdict, ok := env["verdict"].(map[string]any)
	if !ok {
		return
	}
	tier, _ := verdict["tier"].(string)
	if tier != string(protocol.TierConfirmRequired) {
		return
	}
	actionID, _ := verdict["action_id"].(string)
	if actionID == "" {
		if act, ok := env["action"].(map[string]any); ok {
			actionID, _ = act["id"].(string)
		}
	}
	if actionID == "" {
		return
	}
	summary, _ := verdict["summary"].(string)
	reason, _ := verdict["reason"].(string)

	go func() {
		promptFn := h.cfg.ConfirmPrompt
		if promptFn == nil {
			promptFn = h.promptTTYConfirm
		}
		allowed, err := promptFn(ctx, actionID, summary, reason)
		if err != nil {
			allowed = false
		}
		_ = h.rt.WriteHostJSON(ctx, map[string]any{
			"type":      "confirm_respond",
			"action_id": actionID,
			"id":        actionID,
			"allow":     allowed,
			"approved":  allowed,
			"physical":  true,
			"ts_ms":     time.Now().UnixMilli(),
		})
	}()
}

// promptTTYConfirm prompts interactively on /dev/tty so confirm_required actions
// require physical terminal confirmation. Fails closed if /dev/tty is unavailable.
func (h *Host) promptTTYConfirm(ctx context.Context, actionID, summary, reason string) (bool, error) {
	h.ttyMu.Lock()
	defer h.ttyMu.Unlock()

	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return false, fmt.Errorf("open /dev/tty for confirmation: %w", err)
	}
	defer func() { _ = tty.Close() }()

	if summary == "" {
		summary = "Sensitive action " + actionID
	}
	_, _ = fmt.Fprintf(tty, "\n[ADK COMPUTER_USE CONFIRM REQUIRED] %s\n", summary)
	if reason != "" {
		_, _ = fmt.Fprintf(tty, "Reason: %s\n", reason)
	}
	_, _ = fmt.Fprintf(tty, "Allow this action? [y/N]: ")

	type readResult struct {
		line string
		err  error
	}
	ch := make(chan readResult, 1)
	go func() {
		r := bufio.NewReader(tty)
		line, rerr := r.ReadString('\n')
		ch <- readResult{line: line, err: rerr}
	}()

	select {
	case <-ctx.Done():
		_ = tty.Close()
		return false, ctx.Err()
	case res := <-ch:
		if res.err != nil && res.line == "" {
			return false, res.err
		}
		ans := strings.ToLower(strings.TrimSpace(res.line))
		return ans == "y" || ans == "yes", nil
	}
}

// CaptureScreen captures the Linux desktop as a normalized JPEG capped at
// MaxFrameWidth and MaxFrameBytes, returning the JPEG bytes and its downscaled
// dimensions while recording the original native resolution for pointer scaling.
func (h *Host) CaptureScreen(ctx context.Context) ([]byte, int, int, error) {
	out, w, hgt, _, err := h.captureScreenDecoded(ctx)
	return out, w, hgt, err
}

func (h *Host) captureScreenDecoded(ctx context.Context) ([]byte, int, int, *vision.DecodedFrame, error) {
	// Fast pure-Go X11 MIT-SHM 1.2 capture when running natively on X11 (falls
	// back seamlessly to scrot/import/grim/gdbus if unavailable or mocked).
	if h.tools.DisplayServer == DisplayX11 {
		if _, isDefault := h.runner.(execRunner); isDefault {
			if img, shmErr := captureX11MITSHM(ctx); shmErr == nil && img != nil {
				out, nativeW, nativeH, w, hgt, decoded, normErr := hostcore.NormalizeImage(
					img,
					h.cfg.MaxFrameWidth,
					h.cfg.MaxFrameBytes,
				)
				if normErr == nil {
					h.mu.Lock()
					if nativeW > 0 && nativeH > 0 {
						h.nativeW = nativeW
						h.nativeH = nativeH
					}
					h.mu.Unlock()
					return out, w, hgt, decoded, nil
				}
			}
		}
	}

	if h.tools.CaptureTool == "" {
		return nil, 0, 0, nil, errors.New(
			"no Linux screenshot tool detected (install grim, gdbus, scrot, or imagemagick)",
		)
	}
	tmpDir, err := os.MkdirTemp("", "adk-computer-use-shot-*")
	if err != nil {
		return nil, 0, 0, nil, err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	var outPath string
	var cleanupPortalFile string
	switch h.tools.CaptureTool {
	case "gdbus":
		if isKDEDesktop(os.Getenv) {
			kwinPath := filepath.Join(tmpDir, "kwin.png")
			if kErr := h.captureViaKWinScreenShot2(ctx, kwinPath); kErr == nil {
				outPath = kwinPath
				break
			}
		}
		outPath, cleanupPortalFile, err = h.captureViaPortal(ctx)
	case "grim":
		outPath = filepath.Join(tmpDir, "shot.jpg")
		_, err = h.runner.Run(ctx, "grim", "-t", "jpeg", "-q", "75", outPath)
	case "import":
		outPath = filepath.Join(tmpDir, "shot.jpg")
		_, err = h.runner.Run(ctx, "import", "-window", "root", outPath)
	case "scrot":
		outPath = filepath.Join(tmpDir, "shot.jpg")
		_, err = h.runner.Run(ctx, "scrot", "-o", outPath)
	default:
		return nil, 0, 0, nil, fmt.Errorf("unsupported capture tool %q", h.tools.CaptureTool)
	}
	if err != nil {
		return nil, 0, 0, nil, fmt.Errorf("capture screen (%s): %w", h.tools.CaptureTool, err)
	}

	raw, err := os.ReadFile(outPath)
	if err != nil {
		return nil, 0, 0, nil, err
	}
	out, nativeW, nativeH, w, hgt, decoded, err := hostcore.NormalizeFrame(
		raw,
		h.cfg.MaxFrameWidth,
		h.cfg.MaxFrameBytes,
	)
	if err != nil {
		return nil, 0, 0, nil, err
	}
	if cleanupPortalFile != "" {
		// Only remove the portal screenshot file after verifying it decodes as a valid image.
		_ = os.Remove(cleanupPortalFile)
	}
	h.mu.Lock()
	if nativeW > 0 && nativeH > 0 {
		h.nativeW = nativeW
		h.nativeH = nativeH
	}
	h.mu.Unlock()
	return out, w, hgt, decoded, nil
}

var (
	portalFileURIRe    = regexp.MustCompile(`file://[^\s'"<>)}]+`)
	portalObjectPathRe = regexp.MustCompile(`/org/freedesktop/portal/desktop/request/[^\s'"<>)}]+`)
)

// captureViaPortal uses org.freedesktop.portal.Screenshot instead of the
// restricted org.gnome.Shell.Screenshot interface. On real runtimes it uses a
// single D-Bus session connection so xdg-desktop-portal's unicast
// Request.Response signal reaches the caller's unique sender name.
func (h *Host) captureViaPortal(ctx context.Context) (filePath string, cleanupPath string, err error) {
	if _, isDefault := h.runner.(execRunner); isDefault {
		p, dbusErr := capturePortalScreenshotDBus(ctx, "")
		if dbusErr != nil {
			return "", "", dbusErr
		}
		return p, p, nil
	}
	out, err := h.runner.Run(ctx, "gdbus", "call", "--session",
		"--dest", "org.freedesktop.portal.Desktop",
		"--object-path", "/org/freedesktop/portal/desktop",
		"--method", "org.freedesktop.portal.Screenshot.Screenshot",
		"", "{'interactive': <false>}")
	if err != nil {
		return "", "", err
	}
	if p, ok := extractPortalFilePath(string(out)); ok {
		return p, p, nil
	}
	return "", "", fmt.Errorf(
		"portal Screenshot response did not contain a file URI: %s",
		strings.TrimSpace(string(out)),
	)
}

func extractPortalFilePath(output string) (string, bool) {
	rawURI := portalFileURIRe.FindString(output)
	if rawURI == "" {
		return "", false
	}
	u, err := url.Parse(rawURI)
	if err != nil || u.Scheme != "file" || u.Path == "" {
		return "", false
	}
	return u.Path, true
}

type linuxFetchedMeta struct {
	focusedApp   string
	focusedTitle string
	denied       bool
}

func (h *Host) captureAndSendFrame(ctx context.Context, force bool) error {
	jpegBytes, w, hgt, decoded, err := h.captureScreenDecoded(ctx)
	if err != nil {
		return err
	}

	diffHash, err := decoded.FrameDiffHash()
	if err != nil {
		return err
	}
	return h.pushDecodedFrame(ctx, jpegBytes, w, hgt, diffHash, force)
}

func (h *Host) pushDecodedFrame(ctx context.Context, jpegBytes []byte, w, hgt int, diffHash uint64, force bool) error {
	h.mu.Lock()
	h.lastFrame = jpegBytes
	h.lastW = w
	h.lastH = hgt
	h.mu.Unlock()

	return h.rt.PushFrame(ctx, hostcore.FrameInput{
		JPEG:        jpegBytes,
		DiffHash:    diffHash,
		HasDiffHash: true,
		Width:       w,
		Height:      hgt,
		Force:       force,
		FetchMeta: func(fctx context.Context) any {
			app, title, winErr := h.focusedWindow(fctx)
			if winErr != nil {
				// Fail closed on unknown focused window so frames never claim SecureInput=false.
				return linuxFetchedMeta{
					denied: true,
				}
			}
			denied, _ := IsDenylistedWindow(app, title)
			return linuxFetchedMeta{
				focusedApp:   app,
				focusedTitle: title,
				denied:       denied,
			}
		},
		BuildMeta: func(frameID int64, dh uint64, raw any) hostcore.FrameMeta {
			f := raw.(linuxFetchedMeta)
			return hostcore.FrameMeta{
				Message: protocol.HostFrameMeta{
					Type:          "frame_meta",
					FrameID:       frameID,
					Width:         w,
					Height:        hgt,
					FocusedApp:    f.focusedApp,
					FocusedWindow: f.focusedTitle,
					SecureInput:   f.denied,
					PHash:         fmt.Sprintf("%016x", dh),
					TS:            protocol.NowUnix(),
				},
			}
		},
	})
}

// FocusedWindow returns the active application name and window title when
// detectable on the current Linux desktop.
func (h *Host) FocusedWindow(ctx context.Context) (string, string) {
	app, title, err := h.focusedWindow(ctx)
	if err != nil {
		return "", ""
	}
	return app, title
}

func (h *Host) focusedWindow(ctx context.Context) (string, string, error) {
	switch h.tools.WindowTool {
	case "xdotool":
		out, err := h.runner.Run(ctx, "xdotool", "getactivewindow", "getwindowname")
		if err != nil {
			return "", "", fmt.Errorf("xdotool getwindowname: %w", err)
		}
		title := strings.TrimSpace(string(out))
		classOut, classErr := h.runner.Run(ctx, "xdotool", "getactivewindow", "getwindowclassname")
		var app string
		if classErr == nil {
			app = strings.TrimSpace(string(classOut))
		} else {
			// Stock Debian/Ubuntu xdotool 3.20160805.1 lacks getwindowclassname;
			// fall back to xprop WM_CLASS and fail closed if class still cannot be resolved.
			widOut, widErr := h.runner.Run(ctx, "xdotool", "getactivewindow")
			if widErr != nil {
				return "", "", fmt.Errorf(
					"xdotool getwindowclassname (%v) and getactivewindow fallback: %w",
					classErr,
					widErr,
				)
			}
			wid := strings.TrimSpace(string(widOut))
			if wid == "" {
				return "", "", fmt.Errorf("xdotool getwindowclassname (%v) and empty active window id", classErr)
			}
			xpropOut, xpropErr := h.runner.Run(ctx, "xprop", "-id", wid, "WM_CLASS")
			if xpropErr != nil {
				return "", "", fmt.Errorf(
					"xdotool getwindowclassname (%v) and xprop WM_CLASS fallback: %w",
					classErr,
					xpropErr,
				)
			}
			app = parseXpropWMClass(string(xpropOut))
			if app == "" {
				return "", "", fmt.Errorf(
					"xdotool getwindowclassname (%v) and xprop WM_CLASS empty: %q",
					classErr,
					strings.TrimSpace(string(xpropOut)),
				)
			}
		}
		if app == "" && title == "" {
			return "", "", errors.New("xdotool returned empty focused window identity")
		}
		return app, title, nil
	case "hyprctl":
		out, err := h.runner.Run(ctx, "hyprctl", "activewindow", "-j")
		if err != nil {
			return "", "", fmt.Errorf("hyprctl activewindow: %w", err)
		}
		var info struct {
			Class string `json:"class"`
			Title string `json:"title"`
		}
		if err := json.Unmarshal(out, &info); err != nil {
			return "", "", fmt.Errorf("parse hyprctl activewindow: %w", err)
		}
		app := strings.TrimSpace(info.Class)
		title := strings.TrimSpace(info.Title)
		if app == "" && title == "" {
			return "", "", errors.New("hyprctl returned empty focused window identity")
		}
		return app, title, nil
	case "swaymsg":
		out, err := h.runner.Run(ctx, "swaymsg", "-t", "get_tree")
		if err != nil {
			return "", "", fmt.Errorf("swaymsg get_tree: %w", err)
		}
		app, title, ok, parseErr := parseSwayFocusedStrict(out)
		if parseErr != nil {
			return "", "", fmt.Errorf("parse swaymsg get_tree: %w", parseErr)
		}
		if !ok || (app == "" && title == "") {
			return "", "", errors.New("swaymsg get_tree: no identifiable focused window")
		}
		return app, title, nil
	case "":
		return "", "", errors.New("no focused-window detector configured")
	default:
		return "", "", fmt.Errorf("unsupported focused-window tool %q", h.tools.WindowTool)
	}
}

// requiresFocusedWindowGuard reports whether an action injects input into the
// currently focused window and must fail closed if focused-window lookup fails.
// open_app and open_url do not inject input into the focused window and are
// independently checked by validateDesktopAppName / ValidateSafeURL.
func requiresFocusedWindowGuard(kind string) bool {
	switch kind {
	case "wait", "wait_for_change", string(protocol.ActionCaptureClip),
		string(protocol.ActionOpenApp), string(protocol.ActionOpenURL):
		return false
	default:
		return true
	}
}

// ExecuteAction runs a single ActionCommand on the Linux desktop after checking
// deadline, window denylist, and commit-time 128px crop dHash verification.
func (h *Host) ExecuteAction(ctx context.Context, cmd protocol.ActionCommand) (string, error) {
	ack, err := h.ExecuteActionAck(ctx, cmd)
	return ack.PostPHash, err
}

// ExecuteActionAck executes cmd and returns the full ActionAck including any
// captured clip metadata (clip_b64, clip_path) alongside post_phash.
func (h *Host) ExecuteActionAck(ctx context.Context, cmd protocol.ActionCommand) (actions.ActionAck, error) {
	if cmd.DeadlineMs > 0 && time.Now().UnixMilli() > cmd.DeadlineMs {
		return actions.ActionAck{}, errors.New("expired: action passed deadline_ms before execution")
	}

	kind := string(cmd.Kind)
	app, title, winErr := h.focusedWindow(ctx)
	if winErr != nil {
		if requiresFocusedWindowGuard(kind) {
			return actions.ActionAck{}, fmt.Errorf("blocked: cannot verify focused window for denylist check: %w", winErr)
		}
	} else if denied, match := IsDenylistedWindow(app, title); denied {
		return actions.ActionAck{}, fmt.Errorf("blocked: focused window matches denylisted pattern %q", match)
	}

	x, hasX := argInt(cmd.Args, "x")
	y, hasY := argInt(cmd.Args, "y")

	// Commit-time 128px crop dHash check before committing pointer actions.
	if cmd.VerifyCropPHash != "" && hasX && hasY {
		frame := h.freshestFrame(ctx)
		if len(frame) == 0 {
			return actions.ActionAck{}, errors.New("blocked: no frame available for commit-time dHash check")
		}
		actual, err := vision.CropDHash(frame, x, y, 128)
		if err != nil {
			return actions.ActionAck{}, fmt.Errorf("commit-time dHash failed: %w", err)
		}
		if err := hostcore.VerifyCropDHash(cmd.VerifyCropPHash, actual); err != nil {
			return actions.ActionAck{PostPHash: actual}, err
		}
	}

	speed := cmd.Speed
	if speed == "" {
		speed = protocol.ActionSpeedBalanced
	}

	var ack actions.ActionAck
	switch kind {
	case "wait":
		ms := 500
		if v, ok := argInt(cmd.Args, "duration_ms"); ok && v > 0 {
			ms = v
		} else if secs, ok := argFloat(cmd.Args, "seconds"); ok && secs > 0 {
			ms = int(math.Round(secs * 1000))
		}
		select {
		case <-ctx.Done():
			return actions.ActionAck{}, ctx.Err()
		case <-time.After(time.Duration(ms) * time.Millisecond):
		}

	case "wait_for_change":
		if err := h.dispatchWaitForChange(ctx, cmd.Args, x, y, hasX, hasY, speed); err != nil {
			return actions.ActionAck{}, err
		}

	case "pre_move", string(protocol.ActionMove), string(protocol.ActionHover):
		if !hasX || !hasY {
			return actions.ActionAck{}, fmt.Errorf("%s requires x and y coordinates", kind)
		}
		if err := h.movePointerSmooth(ctx, x, y, speed); err != nil {
			return actions.ActionAck{}, err
		}

	case string(protocol.ActionClick),
		string(protocol.ActionDoubleClick),
		string(protocol.ActionTripleClick),
		string(protocol.ActionRightClick):
		if !hasX || !hasY {
			return actions.ActionAck{}, fmt.Errorf("%s requires x and y coordinates", kind)
		}
		if err := h.movePointerSmooth(ctx, x, y, speed); err != nil {
			return actions.ActionAck{}, err
		}
		if err := h.dispatchClick(ctx, kind); err != nil {
			return actions.ActionAck{}, err
		}

	case string(protocol.ActionDrag):
		toX, ok1 := argInt(cmd.Args, "to_x")
		if !ok1 {
			toX, ok1 = argInt(cmd.Args, "x2")
		}
		toY, ok2 := argInt(cmd.Args, "to_y")
		if !ok2 {
			toY, ok2 = argInt(cmd.Args, "y2")
		}
		if !hasX || !hasY || !ok1 || !ok2 {
			return actions.ActionAck{}, errors.New("drag requires x, y, to_x, to_y")
		}
		if err := h.dispatchDrag(ctx, x, y, toX, toY, speed); err != nil {
			return actions.ActionAck{}, err
		}

	case string(protocol.ActionScroll):
		if hasX && hasY {
			if err := h.movePointerSmooth(ctx, x, y, speed); err != nil {
				return actions.ActionAck{}, err
			}
		}
		dy, _ := argInt(cmd.Args, "delta_y")
		if dy == 0 {
			dy, _ = argInt(cmd.Args, "dy")
		}
		if err := h.dispatchScroll(ctx, dy); err != nil {
			return actions.ActionAck{}, err
		}

	case string(protocol.ActionTypeText):
		text, _ := cmd.Args["text"].(string)
		if text == "" {
			return actions.ActionAck{}, errors.New("type_text requires non-empty text")
		}
		if err := h.dispatchTypeText(ctx, text, speed); err != nil {
			return actions.ActionAck{}, err
		}

	case string(protocol.ActionPressKey):
		key, _ := cmd.Args["key"].(string)
		if key == "" {
			return actions.ActionAck{}, errors.New("press_key requires key")
		}
		mods := argStringSlice(cmd.Args, "modifiers")
		if err := h.dispatchKey(ctx, key, mods); err != nil {
			return actions.ActionAck{}, err
		}

	case string(protocol.ActionHotkey):
		keys := argStringSlice(cmd.Args, "keys")
		if len(keys) == 0 {
			keys = argStringSlice(cmd.Args, "modifiers")
			if k, _ := cmd.Args["key"].(string); k != "" {
				keys = append(keys, k)
			}
		}
		if len(keys) == 0 {
			return actions.ActionAck{}, errors.New("hotkey requires keys")
		}
		if err := h.dispatchKey(ctx, keys[len(keys)-1], keys[:len(keys)-1]); err != nil {
			return actions.ActionAck{}, err
		}

	case string(protocol.ActionOpenApp):
		appName, _ := cmd.Args["app_name"].(string)
		if appName == "" {
			appName, _ = cmd.Args["app"].(string)
		}
		if appName == "" {
			appName, _ = cmd.Args["name"].(string)
		}
		if appName == "" {
			return actions.ActionAck{}, errors.New("open_app requires app_name")
		}
		if err := h.dispatchOpenApp(ctx, appName); err != nil {
			return actions.ActionAck{}, err
		}

	case string(protocol.ActionOpenURL):
		rawURL, _ := cmd.Args["url"].(string)
		if err := h.dispatchOpenURL(ctx, rawURL); err != nil {
			return actions.ActionAck{}, err
		}

	case string(protocol.ActionCaptureClip):
		clipB64, clipPath, err := h.dispatchCaptureClip(ctx, cmd.Args)
		if err != nil {
			return actions.ActionAck{}, err
		}
		ack.OK = true
		ack.ClipB64 = clipB64
		ack.ClipPath = clipPath
		return ack, nil

	default:
		return actions.ActionAck{}, fmt.Errorf("%w: action kind %q", ErrUnsupported, kind)
	}

	if cmd.SkipVisualVerify || kind == string(protocol.ActionWait) || hostcore.IsPreMoveCommand(cmd) {
		ack.OK = true
		return ack, nil
	}

	if frame, w, hgt, decoded, fresh := h.freshestFrameDecoded(ctx); len(frame) > 0 {
		if decoded == nil {
			decoded = vision.NewDecodedFrame(frame)
		}
		dh, dhErr := decoded.FrameDiffHash()
		if hasX && hasY {
			ack.PostPHash, _ = decoded.CropDHash(x, y, 128)
		} else if dhErr == nil {
			ack.PostPHash = fmt.Sprintf("%016x", dh)
		}
		if fresh {
			if dhErr == nil {
				ack.PostDiffHash = dh
			}
			ack.PostBytes = len(frame)
			if h.rt.Connected() && dhErr == nil && ctx.Err() == nil {
				wsCtx := h.rt.SessionContext()
				if wsCtx == nil {
					wsCtx = context.Background()
				}
				_ = h.pushDecodedFrame(wsCtx, frame, w, hgt, dh, true)
			}
		}
	}
	ack.OK = true
	return ack, nil
}

func (h *Host) freshestFrameDecoded(ctx context.Context) ([]byte, int, int, *vision.DecodedFrame, bool) {
	if h.tools.CaptureTool != "" || h.tools.DisplayServer == DisplayX11 {
		if b, w, hgt, decoded, err := h.captureScreenDecoded(ctx); err == nil && len(b) > 0 {
			h.mu.Lock()
			h.lastFrame = b
			h.lastW = w
			h.lastH = hgt
			h.mu.Unlock()
			return b, w, hgt, decoded, true
		}
	}
	h.mu.Lock()
	b, w, hgt := h.lastFrame, h.lastW, h.lastH
	h.mu.Unlock()
	if len(b) == 0 {
		return nil, 0, 0, nil, false
	}
	return b, w, hgt, vision.NewDecodedFrame(b), false
}

func (h *Host) freshestFrame(ctx context.Context) []byte {
	b, _, _, _, _ := h.freshestFrameDecoded(ctx)
	return b
}

// SetLastFrame seeds the latest captured frame (useful for tests).
func (h *Host) SetLastFrame(jpegBytes []byte, w, hgt int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lastFrame = jpegBytes
	h.lastW = w
	h.lastH = hgt
	if h.nativeW == 0 && h.nativeH == 0 {
		h.nativeW = w
		h.nativeH = hgt
	}
}

// NativeSize returns the recorded full-resolution screen dimensions used to
// scale normalized 0..1000 pointer coordinates.
func (h *Host) NativeSize() (int, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.nativeW > 0 && h.nativeH > 0 {
		return h.nativeW, h.nativeH
	}
	return h.lastW, h.lastH
}

func (h *Host) movePointerSmooth(ctx context.Context, normX, normY int, speed protocol.ActionSpeed) error {
	return h.movePointerPath(ctx, normX, normY, speed, false)
}

func (h *Host) movePointerPath(ctx context.Context, normX, normY int, speed protocol.ActionSpeed, dragging bool) error {
	endSynth := h.beginSyntheticInput()
	defer endSynth()

	h.mu.Lock()
	w, hgt := h.nativeW, h.nativeH
	if w <= 0 || hgt <= 0 {
		w, hgt = h.lastW, h.lastH
	}
	x0, y0 := h.cursorX, h.cursorY
	h.mu.Unlock()

	x1, y1 := ScaleCoord(normX, normY, w, hgt)
	if speed == protocol.ActionSpeedFast && !dragging {
		h.noteSyntheticMove()
		if err := h.movePointerAbsolute(ctx, x1, y1); err != nil {
			return err
		}
	} else {
		pts, stepDelay := BezierPath(x0, y0, x1, y1, speed)
		if speed == protocol.ActionSpeedFast {
			stepDelay = 0
		}
		for i, pt := range pts {
			h.noteSyntheticMove()
			if err := h.movePointerAbsolute(ctx, pt.X, pt.Y); err != nil {
				return err
			}
			if stepDelay > 0 && i+1 < len(pts) {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(stepDelay):
				}
			}
		}
	}

	h.mu.Lock()
	h.cursorX = x1
	h.cursorY = y1
	h.mu.Unlock()
	return nil
}

func (h *Host) movePointerAbsolute(ctx context.Context, px, py int) error {
	switch h.tools.InputTool {
	case "xdotool":
		_, err := h.runner.Run(ctx, "xdotool", "mousemove", "--sync", strconv.Itoa(px), strconv.Itoa(py))
		return err
	case "ydotool":
		_, err := h.runner.Run(
			ctx,
			"ydotool",
			"mousemove",
			"--absolute",
			"-x",
			strconv.Itoa(px),
			"-y",
			strconv.Itoa(py),
		)
		return err
	default:
		return fmt.Errorf("pointer movement requires xdotool or ydotool (detected: %q)", h.tools.InputTool)
	}
}

func (h *Host) dispatchClick(ctx context.Context, kind string) error {
	endSynth := h.beginSyntheticInput()
	defer endSynth()
	switch h.tools.InputTool {
	case "xdotool":
		switch kind {
		case string(protocol.ActionDoubleClick):
			_, err := h.runner.Run(ctx, "xdotool", "click", "--repeat", "2", "--delay", "60", "1")
			return err
		case string(protocol.ActionTripleClick):
			_, err := h.runner.Run(ctx, "xdotool", "click", "--repeat", "3", "--delay", "40", "1")
			return err
		case string(protocol.ActionRightClick):
			_, err := h.runner.Run(ctx, "xdotool", "click", "3")
			return err
		default:
			_, err := h.runner.Run(ctx, "xdotool", "click", "1")
			return err
		}
	case "ydotool":
		switch kind {
		case string(protocol.ActionDoubleClick):
			_, err := h.runner.Run(ctx, "ydotool", "click", "--repeat", "2", "--next-delay", "60", "0xC0")
			return err
		case string(protocol.ActionTripleClick):
			_, err := h.runner.Run(ctx, "ydotool", "click", "--repeat", "3", "--next-delay", "40", "0xC0")
			return err
		case string(protocol.ActionRightClick):
			_, err := h.runner.Run(ctx, "ydotool", "click", "0xC1")
			return err
		default:
			_, err := h.runner.Run(ctx, "ydotool", "click", "0xC0")
			return err
		}
	default:
		return fmt.Errorf("click requires xdotool or ydotool (detected: %q)", h.tools.InputTool)
	}
}

func (h *Host) dispatchDrag(ctx context.Context, x0, y0, x1, y1 int, speed protocol.ActionSpeed) error {
	endSynth := h.beginSyntheticInput()
	defer endSynth()
	if err := h.movePointerSmooth(ctx, x0, y0, speed); err != nil {
		return err
	}
	switch h.tools.InputTool {
	case "xdotool":
		h.noteSyntheticMove()
		if _, err := h.runner.Run(ctx, "xdotool", "mousedown", "1"); err != nil {
			return err
		}
		var upErr error
		released := false
		release := func() {
			if released {
				return
			}
			released = true
			// Always release held mouse button with a fresh background context
			// (never the potentially cancelled action ctx) so button 1 cannot stick.
			h.noteSyntheticMove()
			relCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_, upErr = h.runner.Run(relCtx, "xdotool", "mouseup", "1")
			h.noteSyntheticMove()
		}
		defer release()
		moveErr := h.movePointerPath(ctx, x1, y1, speed, true)
		release()
		if moveErr != nil {
			return moveErr
		}
		return upErr
	case "ydotool":
		h.noteSyntheticMove()
		if _, err := h.runner.Run(ctx, "ydotool", "click", "0x40"); err != nil {
			return err
		}
		var upErr error
		released := false
		release := func() {
			if released {
				return
			}
			released = true
			h.noteSyntheticMove()
			relCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_, upErr = h.runner.Run(relCtx, "ydotool", "click", "0x80")
			h.noteSyntheticMove()
		}
		defer release()
		moveErr := h.movePointerPath(ctx, x1, y1, speed, true)
		release()
		if moveErr != nil {
			return moveErr
		}
		return upErr
	default:
		return fmt.Errorf("drag requires xdotool or ydotool (detected: %q)", h.tools.InputTool)
	}
}

func (h *Host) dispatchScroll(ctx context.Context, dy int) error {
	endSynth := h.beginSyntheticInput()
	defer endSynth()
	steps := int(math.Max(1, math.Abs(float64(dy))/100))
	if steps > 10 {
		steps = 10
	}
	switch h.tools.InputTool {
	case "xdotool":
		btn := "5"
		if dy < 0 {
			btn = "4"
		}
		_, err := h.runner.Run(ctx, "xdotool", "click", "--repeat", strconv.Itoa(steps), btn)
		return err
	case "ydotool":
		dir := "-1"
		if dy < 0 {
			dir = "1"
		}
		for i := 0; i < steps; i++ {
			h.noteSyntheticMove()
			if _, err := h.runner.Run(ctx, "ydotool", "mousemove", "-w", "--", "0", dir); err != nil {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("scroll requires xdotool or ydotool (detected: %q)", h.tools.InputTool)
	}
}

func (h *Host) dispatchTypeText(ctx context.Context, text string, speed protocol.ActionSpeed) error {
	delay := hostcore.TypingChunkDelay(speed)
	chunks := []string{text}
	if delay > 0 {
		chunks = hostcore.ChunkTextRunes(text, 16)
	}
	xdotoolDelay := "0"
	if delay > 0 {
		xdotoolDelay = strconv.Itoa(int(delay.Milliseconds()))
	}
	for i, chunk := range chunks {
		if err := ctx.Err(); err != nil {
			return err
		}
		endChunk := h.beginSyntheticInput()
		var runErr error
		switch h.tools.InputTool {
		case "xdotool":
			// Pipe text via stdin (--file -) so typed text never appears in /proc/<pid>/cmdline.
			_, runErr = h.runWithStdin(
				ctx,
				strings.NewReader(chunk),
				"xdotool",
				"type",
				"--clearmodifiers",
				"--delay",
				xdotoolDelay,
				"--file",
				"-",
			)
		case "wtype":
			_, runErr = h.runWithStdin(ctx, strings.NewReader(chunk), "wtype", "-")
		case "ydotool":
			_, runErr = h.runWithStdin(ctx, strings.NewReader(chunk), "ydotool", "type", "-f", "-")
		default:
			endChunk()
			return fmt.Errorf("type_text requires xdotool, wtype, or ydotool (detected: %q)", h.tools.InputTool)
		}
		endChunk()
		if runErr != nil {
			return runErr
		}
		if delay > 0 && i+1 < len(chunks) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		}
	}
	return nil
}

func (h *Host) dispatchKey(ctx context.Context, key string, modifiers []string) error {
	endSynth := h.beginSyntheticInput()
	defer endSynth()
	mainKey, mods := parseKeyCombo(key, modifiers)
	if mainKey == "" {
		return errors.New("press_key requires non-empty key")
	}

	mapped := mapX11Key(mainKey)
	combo := make([]string, 0, len(mods)+1)
	for _, m := range mods {
		km := mapX11Key(m)
		if !validX11KeysymRe.MatchString(km) {
			return fmt.Errorf("invalid modifier keysym %q", m)
		}
		combo = append(combo, km)
	}
	if !validX11KeysymRe.MatchString(mapped) {
		return fmt.Errorf("invalid keysym %q", mainKey)
	}
	combo = append(combo, mapped)

	switch h.tools.InputTool {
	case "xdotool":
		_, err := h.runner.Run(ctx, "xdotool", "key", "--clearmodifiers", "--", strings.Join(combo, "+"))
		if err != nil && len(mods) > 0 {
			relCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			for _, m := range mods {
				_, _ = h.runner.Run(relCtx, "xdotool", "keyup", "--", mapX11Key(m))
			}
		}
		return err
	case "wtype":
		args := make([]string, 0, len(mods)*4+2)
		for _, m := range mods {
			args = append(args, "-M", mapWtypeModifier(m))
		}
		args = append(args, "-k", mapped)
		for i := len(mods) - 1; i >= 0; i-- {
			args = append(args, "-m", mapWtypeModifier(mods[i]))
		}
		_, err := h.runner.Run(ctx, "wtype", args...)
		return err
	case "ydotool":
		if evArgs, ok := buildYdotoolKeyArgs(mainKey, mods); ok {
			runArgs := append([]string{"key", "--"}, evArgs...)
			_, err := h.runner.Run(ctx, "ydotool", runArgs...)
			if err != nil && len(mods) > 0 {
				relCtx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				relArgs := []string{"key", "--"}
				for _, m := range mods {
					if code, ok := mapEvdevKeycode(m); ok {
						relArgs = append(relArgs, fmt.Sprintf("%d:0", code))
					}
				}
				if len(relArgs) > 2 {
					_, _ = h.runner.Run(relCtx, "ydotool", relArgs...)
				}
			}
			return err
		}
		_, err := h.runner.Run(ctx, "ydotool", "key", "--", strings.Join(combo, "+"))
		return err
	default:
		return fmt.Errorf("key injection requires xdotool, wtype, or ydotool (detected: %q)", h.tools.InputTool)
	}
}

var (
	validX11KeysymRe      = regexp.MustCompile(`^[A-Za-z0-9_]+$`)
	validDesktopAppNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
)

func validateDesktopAppName(appName string) (string, error) {
	clean := strings.TrimSpace(appName)
	if clean == "" {
		return "", errors.New("open_app requires non-empty desktop app name")
	}
	if strings.Contains(clean, "..") || !validDesktopAppNameRe.MatchString(clean) {
		return "", fmt.Errorf(
			"rejected invalid desktop app name %q: must match [a-zA-Z0-9._-]+ (URLs, paths, and shell metacharacters are forbidden)",
			appName,
		)
	}
	if denied, pat := IsDenylistedWindow(clean, ""); denied {
		return "", fmt.Errorf("blocked: open_app refused denylisted application %q (matched %q)", clean, pat)
	}
	return clean, nil
}

func (h *Host) canPollRegion() bool {
	h.mu.Lock()
	hasCapturer := h.frameCapturer != nil
	h.mu.Unlock()
	if hasCapturer {
		return true
	}
	if h.tools.CaptureTool != "" {
		return true
	}
	if h.tools.DisplayServer == DisplayX11 {
		if _, isDefault := h.runner.(execRunner); isDefault {
			return true
		}
	}
	return false
}

func (h *Host) captureRawImage(ctx context.Context) (image.Image, error) {
	h.mu.Lock()
	capFn := h.frameCapturer
	h.mu.Unlock()
	if capFn != nil {
		img, err := capFn(ctx)
		if err != nil {
			return nil, err
		}
		if img == nil || img.Bounds().Empty() {
			return nil, errors.New("empty capture image")
		}
		b := img.Bounds()
		h.mu.Lock()
		h.nativeW = b.Dx()
		h.nativeH = b.Dy()
		h.mu.Unlock()
		return img, nil
	}
	if h.tools.DisplayServer == DisplayX11 {
		if _, isDefault := h.runner.(execRunner); isDefault {
			if img, err := captureX11MITSHM(ctx); err == nil && img != nil && !img.Bounds().Empty() {
				b := img.Bounds()
				h.mu.Lock()
				h.nativeW = b.Dx()
				h.nativeH = b.Dy()
				h.mu.Unlock()
				return img, nil
			}
		}
	}
	if h.tools.CaptureTool == "" {
		return nil, errors.New("no active Linux region capturer")
	}
	_, _, _, decoded, err := h.captureScreenDecoded(ctx)
	if err != nil {
		return nil, err
	}
	if decoded == nil {
		return nil, errors.New("decoded capture unavailable")
	}
	return decoded.Image()
}

func (h *Host) checkWaitForChangeInputGuard(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	app, title, winErr := h.focusedWindow(ctx)
	if winErr != nil {
		return fmt.Errorf("blocked: cannot verify focused window for denylist check: %w", winErr)
	}
	if denied, match := IsDenylistedWindow(app, title); denied {
		return fmt.Errorf("blocked: focused window matches denylisted pattern %q", match)
	}
	return nil
}

func (h *Host) checkWaitForChangeObserveGuard(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	app, title, winErr := h.focusedWindow(ctx)
	if winErr != nil {
		// Observation-only wait_for_change injects no input, so lookup errors do not fail closed.
		return nil
	}
	if denied, match := IsDenylistedWindow(app, title); denied {
		return fmt.Errorf("blocked: focused window matches denylisted pattern %q", match)
	}
	return nil
}

func (h *Host) dispatchWaitKey(ctx context.Context, rawKey string) error {
	if rawKey == " " {
		return h.dispatchKey(ctx, "space", nil)
	}
	return h.dispatchKey(ctx, rawKey, nil)
}

func (h *Host) dispatchWaitForChange(
	ctx context.Context,
	args map[string]any,
	x, y int,
	hasX, hasY bool,
	speed protocol.ActionSpeed,
) error {
	spec := hostcore.ParseWaitForChangeSpec(args, x, y, hasX, hasY)
	fallbackSleep := func() error {
		dur := time.Duration(spec.TimeoutMs) * time.Millisecond
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(dur):
			return nil
		}
	}

	if !h.canPollRegion() {
		if spec.HasActionOptions() {
			return fmt.Errorf("%w: wait_for_change region polling unavailable on this Linux backend", ErrUnsupported)
		}
		return fallbackSleep()
	}
	if spec.HasActionOptions() {
		if err := h.checkWaitForChangeInputGuard(ctx); err != nil {
			return err
		}
	}

	sizePx := spec.Radius * 2
	baseImg, err := h.captureRawImage(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if spec.HasActionOptions() {
			return fmt.Errorf("%w: wait_for_change region capture unavailable: %v", ErrUnsupported, err)
		}
		return fallbackSleep()
	}
	baseStats, err := hostcore.ComputeRegionStats(baseImg, spec.WatchX, spec.WatchY, sizePx)
	if err != nil {
		return err
	}

	h.mu.Lock()
	pollInterval := h.waitPollInterval
	h.mu.Unlock()

	guardFn := h.checkWaitForChangeInputGuard
	if !spec.HasActionOptions() {
		guardFn = h.checkWaitForChangeObserveGuard
	}

	return hostcore.RunWaitForChange(ctx, spec, hostcore.WaitForChangeHooks{
		Baseline:     &baseStats,
		PollInterval: pollInterval,
		Guard:        guardFn,
		Sample: func(sctx context.Context, watchX, watchY, sampleSize int) (hostcore.RegionStats, error) {
			img, capErr := h.captureRawImage(sctx)
			if capErr != nil {
				if sctx.Err() != nil {
					return hostcore.RegionStats{}, sctx.Err()
				}
				return hostcore.RegionStats{}, capErr
			}
			return hostcore.ComputeRegionStats(img, watchX, watchY, sampleSize)
		},
		Click: func(cctx context.Context, normX, normY int) error {
			if err := h.movePointerSmooth(cctx, normX, normY, speed); err != nil {
				return err
			}
			if err := h.checkWaitForChangeInputGuard(cctx); err != nil {
				return err
			}
			return h.dispatchClick(cctx, string(protocol.ActionClick))
		},
		Key: h.dispatchWaitKey,
	})
}

func (h *Host) dispatchOpenApp(ctx context.Context, appName string) error {
	clean, err := validateDesktopAppName(appName)
	if err != nil {
		return err
	}
	_, err = h.runner.Run(ctx, "gtk-launch", clean)
	return err
}

func (h *Host) dispatchOpenURL(ctx context.Context, rawURL string) error {
	safeURL, err := safety.ValidateSafeURL(rawURL)
	if err != nil {
		return err
	}
	// Clean argv invocation (never via a shell); ValidateSafeURL guarantees an
	// http:// or https:// prefix so xdg-open cannot interpret it as a flag.
	_, err = h.runner.Run(ctx, "xdg-open", safeURL)
	return err
}

func (h *Host) dispatchCaptureClip(ctx context.Context, args map[string]any) (string, string, error) {
	return hostcore.ExecuteCaptureClip(ctx, args, h.cfg.ClipDir, h.freshestFrame)
}

func (h *Host) startOverlayWindow() error {
	if h.tools.BrowserBin == "" {
		return errors.New("no Chrome/Chromium binary found for --overlay HUD window")
	}
	hudURL := h.cfg.ServerURL + "/computer-use.html#/hud"
	cmd := exec.Command(
		h.tools.BrowserBin,
		"--app="+hudURL,
		"--new-window",
		"--window-size=440,140",
		"--no-first-run",
		"--no-default-browser-check",
	)
	if err := cmd.Start(); err != nil {
		return err
	}
	h.mu.Lock()
	h.overlayCmd = cmd
	h.mu.Unlock()
	return nil
}

func (h *Host) stopOverlayWindow() {
	h.mu.Lock()
	cmd := h.overlayCmd
	h.overlayCmd = nil
	h.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}
}

func defaultConfigDir() string {
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		return filepath.Join(dir, "adk-computer-use")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".config", "adk-computer-use")
	}
	return filepath.Join(os.TempDir(), "adk-computer-use")
}

func parseXpropWMClass(raw string) string {
	_, rhs, ok := strings.Cut(raw, "=")
	if !ok {
		return ""
	}
	var vals []string
	for i := 0; i < len(rhs); i++ {
		if rhs[i] != '"' {
			continue
		}
		var sb strings.Builder
		closed := false
		for i++; i < len(rhs); i++ {
			if rhs[i] == '\\' && i+1 < len(rhs) {
				i++
				sb.WriteByte(rhs[i])
				continue
			}
			if rhs[i] == '"' {
				closed = true
				break
			}
			sb.WriteByte(rhs[i])
		}
		if closed {
			if s := strings.TrimSpace(sb.String()); s != "" {
				vals = append(vals, s)
			}
		}
	}
	switch len(vals) {
	case 0:
		return ""
	case 1:
		return vals[0]
	default:
		if strings.EqualFold(vals[0], vals[1]) {
			return vals[1]
		}
		return vals[0] + " " + vals[1]
	}
}

func parseSwayFocused(treeJSON []byte) (string, string) {
	app, title, _, _ := parseSwayFocusedStrict(treeJSON)
	return app, title
}

func parseSwayFocusedStrict(treeJSON []byte) (string, string, bool, error) {
	type swayWindowProps struct {
		Class    string `json:"class"`
		Instance string `json:"instance"`
	}
	type swayNode struct {
		Name             string          `json:"name"`
		AppID            string          `json:"app_id"`
		WindowProperties swayWindowProps `json:"window_properties"`
		Focused          bool            `json:"focused"`
		Nodes            []swayNode      `json:"nodes"`
		Float            []swayNode      `json:"floating_nodes"`
	}
	var root swayNode
	if err := json.Unmarshal(treeJSON, &root); err != nil {
		return "", "", false, err
	}
	var walk func(n swayNode) (string, string, bool)
	walk = func(n swayNode) (string, string, bool) {
		if n.Focused {
			app := strings.TrimSpace(n.AppID)
			if app == "" {
				cls := strings.TrimSpace(n.WindowProperties.Class)
				inst := strings.TrimSpace(n.WindowProperties.Instance)
				switch {
				case cls != "" && inst != "" && !strings.EqualFold(cls, inst):
					app = inst + " " + cls
				case cls != "":
					app = cls
				default:
					app = inst
				}
			}
			return app, strings.TrimSpace(n.Name), true
		}
		for _, c := range n.Nodes {
			if a, t, ok := walk(c); ok {
				return a, t, true
			}
		}
		for _, c := range n.Float {
			if a, t, ok := walk(c); ok {
				return a, t, true
			}
		}
		return "", "", false
	}
	app, title, ok := walk(root)
	return app, title, ok, nil
}

func parseKeyCombo(key string, extraMods []string) (string, []string) {
	mods := make([]string, 0, len(extraMods)+2)
	for _, m := range extraMods {
		if t := strings.TrimSpace(m); t != "" {
			mods = append(mods, t)
		}
	}
	trimmed := strings.TrimSpace(key)
	if trimmed == "" {
		return "", mods
	}
	if trimmed == "+" {
		return "plus", mods
	}
	if strings.HasSuffix(trimmed, "++") {
		prefix := strings.TrimSuffix(trimmed, "++")
		for _, part := range strings.Split(prefix, "+") {
			if p := strings.TrimSpace(part); p != "" {
				mods = append(mods, p)
			}
		}
		return "plus", mods
	}
	if strings.Contains(trimmed, "+") {
		parts := strings.Split(trimmed, "+")
		cleanParts := make([]string, 0, len(parts))
		for _, part := range parts {
			if p := strings.TrimSpace(part); p != "" {
				cleanParts = append(cleanParts, p)
			}
		}
		if len(cleanParts) >= 2 {
			mods = append(mods, cleanParts[:len(cleanParts)-1]...)
			return cleanParts[len(cleanParts)-1], mods
		}
		if len(cleanParts) == 1 {
			return cleanParts[0], mods
		}
	}
	return trimmed, mods
}

func mapWtypeModifier(m string) string {
	switch strings.ToLower(strings.TrimSpace(m)) {
	case "ctrl", "control":
		return "ctrl"
	case "alt", "opt", "option":
		return "alt"
	case "shift":
		return "shift"
	case "cmd", "command", "meta", "super", "win", "logo":
		return "logo"
	default:
		return strings.ToLower(strings.TrimSpace(m))
	}
}

func buildYdotoolKeyArgs(mainKey string, mods []string) ([]string, bool) {
	codes := make([]int, 0, len(mods)+1)
	for _, m := range mods {
		c, ok := mapEvdevKeycode(m)
		if !ok {
			return nil, false
		}
		codes = append(codes, c)
	}
	mainCode, ok := mapEvdevKeycode(mainKey)
	if !ok {
		return nil, false
	}
	codes = append(codes, mainCode)

	args := make([]string, 0, len(codes)*2)
	for _, c := range codes {
		args = append(args, fmt.Sprintf("%d:1", c))
	}
	for i := len(codes) - 1; i >= 0; i-- {
		args = append(args, fmt.Sprintf("%d:0", codes[i]))
	}
	return args, true
}

func mapEvdevKeycode(k string) (int, bool) {
	switch strings.ToLower(strings.TrimSpace(k)) {
	case "esc", "escape":
		return 1, true
	case "1":
		return 2, true
	case "2":
		return 3, true
	case "3":
		return 4, true
	case "4":
		return 5, true
	case "5":
		return 6, true
	case "6":
		return 7, true
	case "7":
		return 8, true
	case "8":
		return 9, true
	case "9":
		return 10, true
	case "0":
		return 11, true
	case "-", "minus":
		return 12, true
	case "=", "equal":
		return 13, true
	case "backspace":
		return 14, true
	case "tab":
		return 15, true
	case "q":
		return 16, true
	case "w":
		return 17, true
	case "e":
		return 18, true
	case "r":
		return 19, true
	case "t":
		return 20, true
	case "y":
		return 21, true
	case "u":
		return 22, true
	case "i":
		return 23, true
	case "o":
		return 24, true
	case "p":
		return 25, true
	case "[", "bracketleft":
		return 26, true
	case "]", "bracketright":
		return 27, true
	case "enter", "return":
		return 28, true
	case "ctrl", "control", "lctrl":
		return 29, true
	case "a":
		return 30, true
	case "s":
		return 31, true
	case "d":
		return 32, true
	case "f":
		return 33, true
	case "g":
		return 34, true
	case "h":
		return 35, true
	case "j":
		return 36, true
	case "k":
		return 37, true
	case "l":
		return 38, true
	case ";", "semicolon":
		return 39, true
	case "'", "apostrophe":
		return 40, true
	case "`", "grave":
		return 41, true
	case "shift", "lshift":
		return 42, true
	case "\\", "backslash":
		return 43, true
	case "z":
		return 44, true
	case "x":
		return 45, true
	case "c":
		return 46, true
	case "v":
		return 47, true
	case "b":
		return 48, true
	case "n":
		return 49, true
	case "m":
		return 50, true
	case ",", "comma":
		return 51, true
	case ".", "period":
		return 52, true
	case "/", "slash":
		return 53, true
	case "rshift":
		return 54, true
	case "alt", "opt", "option", "lalt":
		return 56, true
	case "space", " ":
		return 57, true
	case "f1":
		return 59, true
	case "f2":
		return 60, true
	case "f3":
		return 61, true
	case "f4":
		return 62, true
	case "f5":
		return 63, true
	case "f6":
		return 64, true
	case "f7":
		return 65, true
	case "f8":
		return 66, true
	case "f9":
		return 67, true
	case "f10":
		return 68, true
	case "f11":
		return 87, true
	case "f12":
		return 88, true
	case "rctrl":
		return 97, true
	case "ralt":
		return 100, true
	case "home":
		return 102, true
	case "up", "arrowup":
		return 103, true
	case "pageup", "prior":
		return 104, true
	case "left", "arrowleft":
		return 105, true
	case "right", "arrowright":
		return 106, true
	case "end":
		return 107, true
	case "down", "arrowdown":
		return 108, true
	case "pagedown", "next":
		return 109, true
	case "insert":
		return 110, true
	case "delete", "del":
		return 111, true
	case "cmd", "command", "meta", "super", "win", "logo":
		return 125, true
	default:
		return 0, false
	}
}

func mapX11Key(k string) string {
	switch strings.ToLower(strings.TrimSpace(k)) {
	case "enter", "return":
		return "Return"
	case "esc", "escape":
		return "Escape"
	case "tab":
		return "Tab"
	case "space", " ":
		return "space"
	case "backspace":
		return "BackSpace"
	case "delete", "del":
		return "Delete"
	case "up", "arrowup":
		return "Up"
	case "down", "arrowdown":
		return "Down"
	case "left", "arrowleft":
		return "Left"
	case "right", "arrowright":
		return "Right"
	case "ctrl", "control":
		return "ctrl"
	case "alt", "opt", "option":
		return "alt"
	case "shift":
		return "shift"
	case "cmd", "command", "meta", "super", "win":
		return "super"
	default:
		return k
	}
}

func argInt(args map[string]any, key string) (int, bool) {
	v, ok := args[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return int(math.Round(n)), true
	case int:
		return n, true
	case int64:
		return int(n), true
	case json.Number:
		if f, err := n.Float64(); err == nil {
			return int(math.Round(f)), true
		}
	}
	return 0, false
}

func argFloat(args map[string]any, key string) (float64, bool) {
	v, ok := args[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	}
	return 0, false
}

func argStringSlice(args map[string]any, key string) []string {
	v, ok := args[key]
	if !ok || v == nil {
		return nil
	}
	switch s := v.(type) {
	case []string:
		return s
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if str, ok := item.(string); ok && str != "" {
				out = append(out, str)
			}
		}
		return out
	}
	return nil
}
