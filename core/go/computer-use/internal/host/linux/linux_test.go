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

package linux

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/google/adk-recipes/core/go/computer-use/internal/host/hostcore"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/vision"
)

func makeFakeLookPath(bins ...string) func(string) (string, error) {
	set := make(map[string]struct{}, len(bins))
	for _, b := range bins {
		set[b] = struct{}{}
	}
	return func(name string) (string, error) {
		if _, ok := set[name]; ok {
			return "/usr/bin/" + name, nil
		}
		return "", errors.New("not found")
	}
}

func makeFakeGetenv(kv map[string]string) func(string) string {
	return func(k string) string { return kv[k] }
}

func TestDetectTools(t *testing.T) {
	t.Run("wayland gnome", func(t *testing.T) {
		ts := DetectTools(
			makeFakeGetenv(map[string]string{
				"WAYLAND_DISPLAY":     "wayland-0",
				"XDG_CURRENT_DESKTOP": "ubuntu:GNOME",
			}),
			makeFakeLookPath("gdbus", "grim", "ydotool", "google-chrome"),
		)
		if ts.DisplayServer != DisplayWayland {
			t.Fatalf("DisplayServer = %q, want %q", ts.DisplayServer, DisplayWayland)
		}
		if ts.CaptureTool != "gdbus" {
			t.Fatalf("CaptureTool = %q, want gdbus", ts.CaptureTool)
		}
		if ts.InputTool != "ydotool" {
			t.Fatalf("InputTool = %q, want ydotool", ts.InputTool)
		}
		if ts.WindowTool != "" {
			t.Fatalf("WindowTool = %q, want empty (gdbus has no working focused-window query)", ts.WindowTool)
		}
		if ts.BrowserBin != "/usr/bin/google-chrome" {
			t.Fatalf("BrowserBin = %q, want /usr/bin/google-chrome", ts.BrowserBin)
		}
	})

	t.Run("wayland wlroots", func(t *testing.T) {
		ts := DetectTools(
			makeFakeGetenv(map[string]string{
				"WAYLAND_DISPLAY":     "wayland-1",
				"XDG_CURRENT_DESKTOP": "sway",
			}),
			makeFakeLookPath("grim", "wtype", "swaymsg", "chromium"),
		)
		if ts.DisplayServer != DisplayWayland {
			t.Fatalf("DisplayServer = %q, want wayland", ts.DisplayServer)
		}
		if ts.CaptureTool != "grim" {
			t.Fatalf("CaptureTool = %q, want grim", ts.CaptureTool)
		}
		if ts.InputTool != "wtype" {
			t.Fatalf("InputTool = %q, want wtype", ts.InputTool)
		}
		if ts.WindowTool != "swaymsg" {
			t.Fatalf("WindowTool = %q, want swaymsg", ts.WindowTool)
		}
		if ts.BrowserBin != "/usr/bin/chromium" {
			t.Fatalf("BrowserBin = %q, want /usr/bin/chromium", ts.BrowserBin)
		}
	})

	t.Run("x11", func(t *testing.T) {
		ts := DetectTools(
			makeFakeGetenv(map[string]string{"DISPLAY": ":0"}),
			makeFakeLookPath("scrot", "xdotool"),
		)
		if ts.DisplayServer != DisplayX11 {
			t.Fatalf("DisplayServer = %q, want x11", ts.DisplayServer)
		}
		if ts.CaptureTool != "scrot" {
			t.Fatalf("CaptureTool = %q, want scrot", ts.CaptureTool)
		}
		if ts.InputTool != "xdotool" {
			t.Fatalf("InputTool = %q, want xdotool", ts.InputTool)
		}
		if ts.WindowTool != "xdotool" {
			t.Fatalf("WindowTool = %q, want xdotool", ts.WindowTool)
		}
	})

	t.Run("x11 imagemagick fallback", func(t *testing.T) {
		ts := DetectTools(
			makeFakeGetenv(map[string]string{"DISPLAY": ":99"}),
			makeFakeLookPath("import", "xdotool"),
		)
		if ts.CaptureTool != "import" {
			t.Fatalf("CaptureTool = %q, want import", ts.CaptureTool)
		}
	})
}

func TestScaleCoord(t *testing.T) {
	tests := []struct {
		nx, ny, w, h int
		wantX, wantY int
	}{
		{0, 0, 1280, 720, 0, 0},
		{1000, 1000, 1280, 720, 1279, 719},
		{500, 500, 1280, 720, 640, 360},
		{-50, 1500, 1920, 1080, 0, 1079},
	}
	for _, tc := range tests {
		gotX, gotY := ScaleCoord(tc.nx, tc.ny, tc.w, tc.h)
		if gotX != tc.wantX || gotY != tc.wantY {
			t.Errorf("ScaleCoord(%d,%d,%d,%d) = (%d,%d), want (%d,%d)",
				tc.nx, tc.ny, tc.w, tc.h, gotX, gotY, tc.wantX, tc.wantY)
		}
	}
}

func TestBezierPath(t *testing.T) {
	speeds := []struct {
		speed     protocol.ActionSpeed
		wantSteps int
	}{
		{protocol.ActionSpeedDeliberate, 20},
		{protocol.ActionSpeedBalanced, 12},
		{protocol.ActionSpeedFast, 6},
	}
	for _, tc := range speeds {
		pts, delay := BezierPath(100, 100, 700, 400, tc.speed)
		if len(pts) != tc.wantSteps {
			t.Fatalf("speed %q: got %d points, want %d", tc.speed, len(pts), tc.wantSteps)
		}
		if delay <= 0 {
			t.Fatalf("speed %q: expected positive per-step delay", tc.speed)
		}
		last := pts[len(pts)-1]
		if last.X != 700 || last.Y != 400 {
			t.Fatalf("speed %q: final point = %+v, want (700,400)", tc.speed, last)
		}
		// Ensure curve actually bows slightly off the straight chord.
		mid := pts[len(pts)/2]
		chordY := 100 + (400-100)*float64(mid.X-100)/float64(700-100)
		if float64(mid.Y) == chordY {
			t.Fatalf("speed %q: expected curved Bezier midpoint, got collinear %+v", tc.speed, mid)
		}
	}

	shortPts, shortDelay := BezierPath(50, 50, 50, 51, protocol.ActionSpeedBalanced)
	if len(shortPts) != 1 || shortDelay != 0 {
		t.Fatalf("short move got %d pts / %v delay, want 1 pt / 0 delay", len(shortPts), shortDelay)
	}
}

func TestIsDenylistedWindow(t *testing.T) {
	blocked := []struct{ app, title string }{
		{"1Password", "Unlock Vault"},
		{"Bitwarden", "Bitwarden"},
		{"org.keepassxc.KeePassXC", "Passwords.kdbx"},
		{"polkit-gnome-authentication-agent-1", "Authenticate"},
		{"gcr-prompter", "Unlock Login Keyring"},
		{"pinentry-gtk-2", "GPG Passphrase"},
		{"seahorse", "Passwords and Keys"},
	}
	for _, tc := range blocked {
		ok, match := IsDenylistedWindow(tc.app, tc.title)
		if !ok || match == "" {
			t.Errorf("IsDenylistedWindow(%q, %q) = false, want true", tc.app, tc.title)
		}
	}

	allowed := []struct{ app, title string }{
		{"firefox", "ADK Computer Use Control Center"},
		{"code", "main.go - Visual Studio Code"},
		{"gnome-terminal", "bash"},
	}
	for _, tc := range allowed {
		if ok, match := IsDenylistedWindow(tc.app, tc.title); ok {
			t.Errorf("IsDenylistedWindow(%q, %q) unexpectedly matched %q", tc.app, tc.title, match)
		}
	}
}

func TestCredentialPersistencePermissions(t *testing.T) {
	dir := t.TempDir()
	h := New(Config{ServerURL: "http://127.0.0.1:4848", DataDir: dir, Name: "workstation"})
	want := Credential{HostID: "host-abc", Secret: "super-secret-hex", HostName: "workstation"}
	if err := h.SaveCredential(want); err != nil {
		t.Fatalf("SaveCredential: %v", err)
	}

	info, err := os.Stat(h.CredentialPath())
	if err != nil {
		t.Fatalf("stat cred: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("credential permissions = %o, want 0600", perm)
	}

	got, err := h.LoadCredential()
	if err != nil {
		t.Fatalf("LoadCredential: %v", err)
	}
	if got.HostID != want.HostID || got.Secret != want.Secret {
		t.Fatalf("loaded cred = %+v, want %+v", got, want)
	}
}

type fakeRunner struct {
	mu          sync.Mutex
	calls       [][]string
	activeApp   string
	activeTitle string
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	call := append([]string{name}, args...)
	f.calls = append(f.calls, call)
	if name == "xdotool" && len(args) >= 2 && args[0] == "getactivewindow" {
		if args[1] == "getwindowname" {
			return []byte(f.activeTitle + "\n"), nil
		}
		if args[1] == "getwindowclassname" {
			return []byte(f.activeApp + "\n"), nil
		}
	}
	if name == "hyprctl" && len(args) >= 2 && args[0] == "activewindow" {
		b, _ := json.Marshal(map[string]string{"class": f.activeApp, "title": f.activeTitle})
		return b, nil
	}
	if name == "swaymsg" && len(args) >= 2 && args[0] == "-t" && args[1] == "get_tree" {
		b, _ := json.Marshal(map[string]any{"focused": true, "app_id": f.activeApp, "name": f.activeTitle})
		return b, nil
	}
	return nil, nil
}

func makeTestJPEG(t *testing.T, w, h int, c1, c2 color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	row := make([]byte, w*4)
	halfW := w / 2
	for x := 0; x < w; x++ {
		c := c1
		if x >= halfW {
			c = c2
		}
		off := x * 4
		row[off+0], row[off+1], row[off+2], row[off+3] = c.R, c.G, c.B, 255
	}
	for y := 0; y < h; y++ {
		copy(img.Pix[y*img.Stride:], row)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("encode test jpeg: %v", err)
	}
	return buf.Bytes()
}

func TestExecuteActionDenylistAndDHash(t *testing.T) {
	runner := &fakeRunner{activeApp: "Firefox", activeTitle: "CloudMail"}
	h := New(Config{DataDir: t.TempDir(), Runner: runner})
	h.SetTools(ToolSet{DisplayServer: DisplayX11, InputTool: "xdotool", WindowTool: "xdotool"})

	blueRed := makeTestJPEG(t, 320, 180, color.RGBA{20, 80, 220, 255}, color.RGBA{220, 40, 40, 255})
	greenYellow := makeTestJPEG(t, 320, 180, color.RGBA{30, 210, 60, 255}, color.RGBA{240, 230, 20, 255})
	h.SetLastFrame(blueRed, 320, 180)

	expectedHash, err := vision.CropDHash(blueRed, 500, 500, 128)
	if err != nil {
		t.Fatalf("CropDHash: %v", err)
	}

	// 1. Matching dHash executes Bezier move + click.
	postHash, err := h.ExecuteAction(context.Background(), protocol.ActionCommand{
		ID:              "act-1",
		Kind:            protocol.ActionClick,
		Speed:           protocol.ActionSpeedFast,
		VerifyCropPHash: expectedHash,
		Args:            map[string]any{"x": 500, "y": 500},
	})
	if err != nil {
		t.Fatalf("ExecuteAction click failed: %v", err)
	}
	if len(postHash) != 16 {
		t.Fatalf("expected 16-char post_phash, got %q", postHash)
	}

	// 2. Mismatched dHash aborts before clicking.
	staleHash, _ := vision.CropDHash(greenYellow, 500, 500, 128)
	_, err = h.ExecuteAction(context.Background(), protocol.ActionCommand{
		ID:              "act-2",
		Kind:            protocol.ActionClick,
		Speed:           protocol.ActionSpeedFast,
		VerifyCropPHash: staleHash,
		Args:            map[string]any{"x": 500, "y": 500},
	})
	if err == nil || !strings.Contains(err.Error(), "target changed before commit") {
		t.Fatalf("expected dHash abort error, got: %v", err)
	}

	// 3. Denylisted window blocks execution immediately.
	runner.mu.Lock()
	runner.activeApp = "1Password"
	runner.activeTitle = "Unlock Vault"
	runner.mu.Unlock()

	_, err = h.ExecuteAction(context.Background(), protocol.ActionCommand{
		ID:   "act-3",
		Kind: protocol.ActionTypeText,
		Args: map[string]any{"text": "secret"},
	})
	if err == nil || !strings.Contains(err.Error(), "denylisted") {
		t.Fatalf("expected denylist error, got: %v", err)
	}
}

func TestPairingAndAuthenticatedWS(t *testing.T) {
	const (
		pairID = "pair-123"
		code   = "482910"
		hostID = "host-linux-1"
		secret = "deadbeefcafebabe0123456789abcdef"
		nonce  = "00112233445566778899aabbccddeeff"
	)

	var approved sync.Mutex
	isApproved := false

	mux := http.NewServeMux()
	mux.HandleFunc("/api/pair/start", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"pair_id": pairID,
			"code":    code,
		})
	})
	mux.HandleFunc("/api/pair/approve", func(w http.ResponseWriter, r *http.Request) {
		approved.Lock()
		isApproved = true
		approved.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "approved"})
	})
	mux.HandleFunc("/api/pair/poll/"+pairID, func(w http.ResponseWriter, r *http.Request) {
		approved.Lock()
		ok := isApproved
		approved.Unlock()
		if !ok {
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "pending"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"status":  "paired",
			"host_id": hostID,
			"secret":  secret,
		})
	})
	mux.HandleFunc("/host", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		_, _, _ = c.Read(ctx) // hello
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"challenge","challenge":"`+nonce+`"}`))
		_, authRaw, err := c.Read(ctx)
		if err != nil {
			return
		}
		var auth struct {
			HostID    string `json:"host_id"`
			Signature string `json:"signature"`
		}
		_ = json.Unmarshal(authRaw, &auth)
		if !protocol.VerifyChallenge(auth.HostID, secret, nonce, auth.Signature) {
			_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"auth_error"}`))
			return
		}
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"auth_ok","session_id":"s1"}`))
		time.Sleep(100 * time.Millisecond)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	var stdout bytes.Buffer
	h := New(Config{
		ServerURL:        srv.URL,
		Name:             "test-linux",
		DataDir:          t.TempDir(),
		AutoApproveLocal: true,
		Stdout:           &stdout,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cred, err := h.Pair(ctx)
	if err != nil {
		t.Fatalf("Pair failed: %v", err)
	}
	if cred.HostID != hostID || cred.Secret != secret {
		t.Fatalf("unexpected cred: %+v", cred)
	}
	if !strings.Contains(stdout.String(), code) {
		t.Fatalf("expected pairing code %q in stdout, got:\n%s", code, stdout.String())
	}

	wsURL, err := hostcore.HTTPToWSURL(h.cfg.ServerURL, "/host")
	if err != nil {
		t.Fatalf("HTTPToWSURL failed: %v", err)
	}
	conn, err := hostcore.DialAuthenticatedWS(ctx, wsURL, *cred, (*linuxDriver)(h).Hello())
	if err != nil {
		t.Fatalf("DialAuthenticatedWS failed: %v", err)
	}
	_ = conn.CloseNow()
}

type captureFakeRunner struct {
	fakeRunner
	shotBytes []byte
}

func (c *captureFakeRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	out, err := c.fakeRunner.Run(ctx, name, args...)
	if name == "scrot" && len(args) >= 2 {
		outPath := args[len(args)-1]
		if err := os.WriteFile(outPath, c.shotBytes, 0o600); err != nil {
			return nil, err
		}
	}
	if name == "gdbus" && len(args) >= 2 && args[0] == "call" {
		tmp, err := os.CreateTemp("", "adk-computer-use-portal-*.jpg")
		if err != nil {
			return nil, err
		}
		path := tmp.Name()
		_ = tmp.Close()
		if err := os.WriteFile(path, c.shotBytes, 0o600); err != nil {
			return nil, err
		}
		return []byte("('file://" + path + "',)\n"), nil
	}
	return out, err
}

func TestHiResNativePointerScaling(t *testing.T) {
	hiResJPEG := makeTestJPEG(t, 640, 360, color.RGBA{40, 80, 160, 255}, color.RGBA{200, 120, 40, 255})
	runner := &captureFakeRunner{
		fakeRunner: fakeRunner{activeApp: "Firefox", activeTitle: "Docs"},
		shotBytes:  hiResJPEG,
	}
	h := New(Config{
		DataDir:       t.TempDir(),
		Runner:        runner,
		MaxFrameWidth: 320,
	})
	h.SetTools(ToolSet{
		DisplayServer: DisplayX11,
		CaptureTool:   "scrot",
		InputTool:     "xdotool",
		WindowTool:    "xdotool",
	})

	_, w, hgt, err := h.CaptureScreen(context.Background())
	if err != nil {
		t.Fatalf("CaptureScreen: %v", err)
	}
	if w != 320 || hgt != 180 {
		t.Fatalf("downscaled frame = %dx%d, want 320x180", w, hgt)
	}
	nw, nh := h.NativeSize()
	if nw != 640 || nh != 360 {
		t.Fatalf("NativeSize() = %dx%d, want 640x360", nw, nh)
	}

	// Normalized (1000, 1000) must map to native (639, 359), NOT downscaled (319, 179).
	if err := h.movePointerSmooth(context.Background(), 1000, 1000, protocol.ActionSpeedFast); err != nil {
		t.Fatalf("movePointerSmooth: %v", err)
	}

	runner.mu.Lock()
	defer runner.mu.Unlock()
	var lastMove []string
	for _, call := range runner.calls {
		if len(call) >= 4 && call[0] == "xdotool" && call[1] == "mousemove" {
			lastMove = call
		}
	}
	if len(lastMove) < 5 {
		t.Fatalf("expected xdotool mousemove calls, got %v", runner.calls)
	}
	gotX, gotY := lastMove[len(lastMove)-2], lastMove[len(lastMove)-1]
	if gotX != "639" || gotY != "359" {
		t.Fatalf("final pointer move = (%s, %s), want (639, 359)", gotX, gotY)
	}
}

func TestPressKeyModifierCombos(t *testing.T) {
	t.Run("xdotool combos", func(t *testing.T) {
		runner := &fakeRunner{activeApp: "Code", activeTitle: "editor"}
		h := New(Config{DataDir: t.TempDir(), Runner: runner})
		h.SetTools(ToolSet{DisplayServer: DisplayX11, InputTool: "xdotool", WindowTool: "xdotool"})

		cases := []struct {
			args map[string]any
			want string
		}{
			{map[string]any{"key": "ctrl+c"}, "ctrl+c"},
			{map[string]any{"key": "alt+tab"}, "alt+Tab"},
			{map[string]any{"key": "shift+Return"}, "shift+Return"},
			{map[string]any{"key": "t", "modifiers": []any{"ctrl", "shift"}}, "ctrl+shift+t"},
		}
		for _, tc := range cases {
			runner.mu.Lock()
			runner.calls = nil
			runner.mu.Unlock()

			_, err := h.ExecuteAction(context.Background(), protocol.ActionCommand{
				ID:   "pk-" + tc.want,
				Kind: protocol.ActionPressKey,
				Args: tc.args,
			})
			if err != nil {
				t.Fatalf("press_key %v failed: %v", tc.args, err)
			}
			runner.mu.Lock()
			found := false
			for _, call := range runner.calls {
				if len(call) == 5 && call[0] == "xdotool" && call[1] == "key" && call[2] == "--clearmodifiers" &&
					call[3] == "--" &&
					call[4] == tc.want {
					found = true
				}
			}
			calls := append([][]string(nil), runner.calls...)
			runner.mu.Unlock()
			if !found {
				t.Fatalf("press_key %v: expected xdotool key --clearmodifiers -- %q, got %v", tc.args, tc.want, calls)
			}
		}
	})

	t.Run("rejects_invalid_keysym_flags", func(t *testing.T) {
		runner := &fakeRunner{activeApp: "Code", activeTitle: "editor"}
		h := New(Config{DataDir: t.TempDir(), Runner: runner})
		h.SetTools(ToolSet{DisplayServer: DisplayX11, InputTool: "xdotool", WindowTool: "xdotool"})
		_, err := h.ExecuteAction(context.Background(), protocol.ActionCommand{
			ID:   "bad-key",
			Kind: protocol.ActionPressKey,
			Args: map[string]any{"key": "--window"},
		})
		if err == nil || !strings.Contains(err.Error(), "invalid keysym") {
			t.Fatalf("expected flag-like keysym --window to be rejected, got: %v", err)
		}
	})

	t.Run("ydotool evdev combos", func(t *testing.T) {
		runner := &fakeRunner{activeApp: "Code", activeTitle: "editor"}
		h := New(Config{DataDir: t.TempDir(), Runner: runner})
		h.SetTools(ToolSet{DisplayServer: DisplayWayland, InputTool: "ydotool", WindowTool: "swaymsg"})

		_, err := h.ExecuteAction(context.Background(), protocol.ActionCommand{
			ID:   "yd-1",
			Kind: protocol.ActionPressKey,
			Args: map[string]any{"key": "ctrl+c"},
		})
		if err != nil {
			t.Fatalf("ydotool ctrl+c failed: %v", err)
		}
		runner.mu.Lock()
		defer runner.mu.Unlock()
		want := []string{"ydotool", "key", "--", "29:1", "46:1", "46:0", "29:0"}
		var ydotoolCalls [][]string
		for _, c := range runner.calls {
			if len(c) > 0 && c[0] == "ydotool" {
				ydotoolCalls = append(ydotoolCalls, c)
			}
		}
		if len(ydotoolCalls) != 1 || strings.Join(ydotoolCalls[0], " ") != strings.Join(want, " ") {
			t.Fatalf("ydotool calls = %v, want [%v]", ydotoolCalls, want)
		}
	})
}

func TestOpenAppSecurityAndPortalCapture(t *testing.T) {
	hiResJPEG := makeTestJPEG(t, 320, 180, color.RGBA{10, 20, 30, 255}, color.RGBA{40, 50, 60, 255})
	runner := &captureFakeRunner{
		fakeRunner: fakeRunner{activeApp: "Firefox", activeTitle: "Docs"},
		shotBytes:  hiResJPEG,
	}
	h := New(Config{DataDir: t.TempDir(), Runner: runner})
	h.SetTools(ToolSet{DisplayServer: DisplayWayland, CaptureTool: "gdbus", InputTool: "ydotool", WindowTool: "swaymsg"})

	// 1. Valid desktop app launches via gtk-launch (never xdg-open).
	_, err := h.ExecuteAction(context.Background(), protocol.ActionCommand{
		ID:   "oa-ok",
		Kind: protocol.ActionOpenApp,
		Args: map[string]any{"app_name": "org.mozilla.firefox.desktop"},
	})
	if err != nil {
		t.Fatalf("valid open_app failed: %v", err)
	}
	runner.mu.Lock()
	sawGtkLaunch := false
	for _, call := range runner.calls {
		if call[0] == "xdg-open" {
			t.Fatalf("open_app must never call xdg-open: %v", call)
		}
		if len(call) == 2 && call[0] == "gtk-launch" && call[1] == "org.mozilla.firefox.desktop" {
			sawGtkLaunch = true
		}
	}
	runner.mu.Unlock()
	if !sawGtkLaunch {
		t.Fatalf("expected gtk-launch org.mozilla.firefox.desktop, got %v", runner.calls)
	}

	// 2. Reject URLs, paths, shell metacharacters, and denylisted apps.
	badNames := []string{
		"https://evil.example/payload",
		"file:///etc/passwd",
		"/usr/bin/sh",
		"../etc/passwd",
		"-rf",
		"firefox;id",
		"firefox && curl evil",
		"1password.desktop",
		"bitwarden",
	}
	for _, bad := range badNames {
		_, err := h.ExecuteAction(context.Background(), protocol.ActionCommand{
			ID:   "oa-bad-" + bad,
			Kind: protocol.ActionOpenApp,
			Args: map[string]any{"app_name": bad},
		})
		if err == nil {
			t.Errorf("open_app(%q) unexpectedly succeeded; must be rejected", bad)
		}
	}

	// 3. Portal screenshot uses org.freedesktop.portal.Screenshot (never org.gnome.Shell.Screenshot).
	runner.mu.Lock()
	runner.calls = nil
	runner.mu.Unlock()
	_, _, _, err = h.CaptureScreen(context.Background())
	if err != nil {
		t.Fatalf("portal CaptureScreen failed: %v", err)
	}
	runner.mu.Lock()
	sawPortal := false
	for _, call := range runner.calls {
		joined := strings.Join(call, " ")
		if strings.Contains(joined, "org.gnome.Shell.Screenshot") {
			t.Fatalf("must not use restricted org.gnome.Shell.Screenshot: %s", joined)
		}
		if strings.Contains(joined, "org.freedesktop.portal.Screenshot.Screenshot") {
			sawPortal = true
		}
	}
	runner.mu.Unlock()
	if !sawPortal {
		t.Fatalf("expected org.freedesktop.portal.Screenshot.Screenshot call, got %v", runner.calls)
	}
}

func TestDoctorChecks(t *testing.T) {
	h := New(Config{DataDir: t.TempDir()})
	h.SetTools(ToolSet{
		DisplayServer: DisplayX11,
		CaptureTool:   "scrot",
		InputTool:     "xdotool",
		WindowTool:    "xdotool",
	})
	checks := h.Doctor()
	byName := make(map[string]DoctorCheck, len(checks))
	for _, c := range checks {
		byName[c.Name] = c
	}
	for _, req := range []string{"display_server", "capture_tool", "input_tool", "window_tool", "permissions", "tty_confirm"} {
		if _, ok := byName[req]; !ok {
			t.Errorf("Doctor() missing check %q", req)
		}
	}
	if !byName["display_server"].OK || !byName["capture_tool"].OK || !byName["input_tool"].OK {
		t.Fatalf("expected core checks to pass, got %+v", byName)
	}
}

func TestControlLoopHandlersCapabilitiesAutoStartAndConfirm(t *testing.T) {
	const (
		hostID = "host-linux-ctrl"
		secret = "deadbeefcafebabe0123456789abcdef"
		nonce  = "11223344556677889900aabbccddeeff"
	)

	frameJPEG := makeTestJPEG(t, 640, 360, color.RGBA{20, 80, 220, 255}, color.RGBA{220, 40, 40, 255})
	wantCropHash, err := vision.CropDHash(frameJPEG, 500, 500, 128)
	if err != nil {
		t.Fatalf("CropDHash: %v", err)
	}

	var (
		mu              sync.Mutex
		helloCaps       []string
		sawSessionStart bool
		gotCropPHash    string
		gotCancelRes    bool
		gotCancelAllRes bool
		gotConfirmAllow bool
		gotConfirmPhys  bool
		frameCount      int
	)
	doneCh := make(chan struct{})
	checkReady := func() bool {
		ready := sawSessionStart && gotCropPHash != "" && gotCancelRes && gotCancelAllRes && gotConfirmAllow &&
			gotConfirmPhys &&
			frameCount >= 2
		if ready {
			select {
			case <-doneCh:
			default:
				close(doneCh)
			}
		}
		return ready
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/host", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()

		_, helloRaw, err := c.Read(ctx)
		if err != nil {
			return
		}
		var hello struct {
			Capabilities []string `json:"capabilities"`
		}
		_ = json.Unmarshal(helloRaw, &hello)
		mu.Lock()
		helloCaps = hello.Capabilities
		mu.Unlock()

		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"challenge","challenge":"`+nonce+`"}`))
		_, authRaw, err := c.Read(ctx)
		if err != nil {
			return
		}
		var auth struct {
			HostID    string `json:"host_id"`
			Signature string `json:"signature"`
		}
		_ = json.Unmarshal(authRaw, &auth)
		if !protocol.VerifyChallenge(auth.HostID, secret, nonce, auth.Signature) {
			_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"auth_error"}`))
			return
		}
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"auth_ok","session_id":"s-ctrl"}`))

		// Trigger all control-loop features:
		// 1) capture_crop_phash
		_ = c.Write(
			ctx,
			websocket.MessageText,
			[]byte(`{"type":"capture_crop_phash","request_id":"req-1","x":500,"y":500}`),
		)
		// 2) request_frame (forces a 2nd frame even though the image is static)
		time.Sleep(15 * time.Millisecond)
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"request_frame"}`))
		// 3) long wait action followed by cancel_action
		_ = c.Write(
			ctx,
			websocket.MessageText,
			[]byte(`{"type":"action","command":{"id":"wait-1","kind":"wait","args":{"duration_ms":5000}}}`),
		)
		time.Sleep(15 * time.Millisecond)
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"cancel_action","action_id":"wait-1"}`))
		// 4) long wait action followed by cancel_actions
		_ = c.Write(
			ctx,
			websocket.MessageText,
			[]byte(`{"type":"action","command":{"id":"wait-2","kind":"wait","args":{"duration_ms":5000}}}`),
		)
		time.Sleep(15 * time.Millisecond)
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"cancel_actions"}`))
		// 5) confirm_required wrapped in hud payload (exact server format)
		_ = c.Write(
			ctx,
			websocket.MessageText,
			[]byte(
				`{"type":"hud","payload":{"type":"safety","verdict":{"tier":"confirm_required","action_id":"conf-1","summary":"Send email","reason":"external send"}}}`,
			),
		)

		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var msg map[string]any
			if json.Unmarshal(data, &msg) != nil {
				continue
			}
			mu.Lock()
			switch msg["type"] {
			case "session_start":
				sawSessionStart = true
			case "crop_phash":
				if msg["request_id"] == "req-1" {
					gotCropPHash, _ = msg["phash"].(string)
				}
			case "action_result":
				if msg["action_id"] == "wait-1" && msg["ok"] == false {
					gotCancelRes = true
				}
				if msg["action_id"] == "wait-2" && msg["ok"] == false {
					gotCancelAllRes = true
				}
			case "confirm_respond":
				if msg["action_id"] == "conf-1" {
					gotConfirmAllow, _ = msg["allow"].(bool)
					gotConfirmPhys, _ = msg["physical"].(bool)
				}
			}
			ready := checkReady()
			mu.Unlock()
			if ready {
				return
			}
		}
	})
	mux.HandleFunc("/frames", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		_, _, _ = c.Read(ctx) // hello
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"challenge","challenge":"`+nonce+`"}`))
		_, _, _ = c.Read(ctx) // auth
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"auth_ok"}`))
		for {
			mt, _, err := c.Read(ctx)
			if err != nil {
				return
			}
			if mt == websocket.MessageBinary {
				mu.Lock()
				frameCount++
				checkReady()
				mu.Unlock()
			}
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	runner := &captureFakeRunner{shotBytes: frameJPEG}
	h := New(Config{
		ServerURL:     srv.URL,
		Name:          "test-ctrl",
		DataDir:       t.TempDir(),
		AutoStart:     true,
		FrameInterval: 10 * time.Second,
		Runner:        runner,
		ConfirmPrompt: func(_ context.Context, actionID, summary, reason string) (bool, error) {
			return actionID == "conf-1" && summary == "Send email", nil
		},
	})
	h.SetTools(ToolSet{DisplayServer: DisplayX11, CaptureTool: "scrot", InputTool: "xdotool"})
	h.cred = &Credential{HostID: hostID, Secret: secret, ServerURL: srv.URL, HostName: "test-ctrl"}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	go func() {
		_ = h.runSession(ctx)
	}()

	select {
	case <-doneCh:
		cancel()
	case <-ctx.Done():
		mu.Lock()
		t.Fatalf(
			"timed out waiting for control loop assertions: caps=%v start=%v crop=%q cancel=%v confirmAllow=%v confirmPhys=%v frames=%d",
			helloCaps,
			sawSessionStart,
			gotCropPHash,
			gotCancelRes,
			gotConfirmAllow,
			gotConfirmPhys,
			frameCount,
		)
		mu.Unlock()
	}

	mu.Lock()
	defer mu.Unlock()
	capsStr := strings.Join(helloCaps, ",")
	for _, capName := range []string{"capture_crop_phash", "request_frame", "tty_confirm"} {
		if !strings.Contains(capsStr, capName) {
			t.Errorf("hello capabilities = %v, missing %q", helloCaps, capName)
		}
	}
	if gotCropPHash != wantCropHash {
		t.Errorf("crop_phash = %q, want %q", gotCropPHash, wantCropHash)
	}
	if !gotConfirmAllow || !gotConfirmPhys {
		t.Errorf("confirm_respond = (allow=%v, physical=%v), want (true, true)", gotConfirmAllow, gotConfirmPhys)
	}
}

func TestParseXdotoolMouseLocation(t *testing.T) {
	pt, err := parseXdotoolMouseLocation([]byte("X=640\nY=360\nSCREEN=0\nWINDOW=123456\n"))
	if err != nil {
		t.Fatalf("parseXdotoolMouseLocation valid: %v", err)
	}
	if pt != (Point{X: 640, Y: 360}) {
		t.Fatalf("got %+v, want (640,360)", pt)
	}

	ptCRLF, err := parseXdotoolMouseLocation([]byte("X=12\r\nY=34\r\n"))
	if err != nil || ptCRLF != (Point{X: 12, Y: 34}) {
		t.Fatalf("CRLF parse = (%+v, %v), want ((12,34), nil)", ptCRLF, err)
	}

	if _, err := parseXdotoolMouseLocation([]byte("SCREEN=0\n")); err == nil {
		t.Fatal("expected error when X/Y missing")
	}
	if _, err := parseXdotoolMouseLocation([]byte("X=abc\nY=10\n")); err == nil {
		t.Fatal("expected error on non-integer X")
	}
}

func TestParseHyprctlCursorPos(t *testing.T) {
	pt, err := parseHyprctlCursorPos([]byte(`{"x": 1280, "y": 720}`))
	if err != nil {
		t.Fatalf("parseHyprctlCursorPos valid: %v", err)
	}
	if pt != (Point{X: 1280, Y: 720}) {
		t.Fatalf("got %+v, want (1280,720)", pt)
	}

	ptFloat, err := parseHyprctlCursorPos([]byte(`{"x": 100.6, "y": 200.2}`))
	if err != nil || ptFloat != (Point{X: 101, Y: 200}) {
		t.Fatalf("fractional parse = (%+v, %v), want ((101,200), nil)", ptFloat, err)
	}

	if _, err := parseHyprctlCursorPos([]byte(`{"x": 10}`)); err == nil {
		t.Fatal("expected error when y is missing")
	}
	if _, err := parseHyprctlCursorPos([]byte(`not json`)); err == nil {
		t.Fatal("expected error on malformed json")
	}
}

type pointerFakeRunner struct {
	mu      sync.Mutex
	x11Out  string
	hyprOut string
}

func (r *pointerFakeRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if name == "xdotool" && len(args) >= 2 && args[0] == "getmouselocation" && args[1] == "--shell" {
		return []byte(r.x11Out), nil
	}
	if name == "hyprctl" && len(args) >= 2 && args[0] == "-j" && args[1] == "cursorpos" {
		return []byte(r.hyprOut), nil
	}
	return nil, nil
}

func TestPointerPositionAndPollIntervals(t *testing.T) {
	runner := &pointerFakeRunner{
		x11Out:  "X=321\nY=654\nSCREEN=0\n",
		hyprOut: `{"x": 987, "y": 432}`,
	}
	h := New(Config{DataDir: t.TempDir(), Runner: runner})

	h.SetTools(ToolSet{DisplayServer: DisplayX11, InputTool: "xdotool", WindowTool: "xdotool"})
	if got := h.pointerPollInterval(); got != 45*time.Millisecond {
		t.Fatalf("X11 poll interval = %v, want 45ms", got)
	}
	pt, err := h.PointerPosition(context.Background())
	if err != nil || pt != (Point{X: 321, Y: 654}) {
		t.Fatalf("X11 PointerPosition = (%+v, %v), want ((321,654), nil)", pt, err)
	}

	h.SetTools(ToolSet{DisplayServer: DisplayWayland, InputTool: "ydotool", WindowTool: "hyprctl"})
	if got := h.pointerPollInterval(); got != 140*time.Millisecond {
		t.Fatalf("Hyprland poll interval = %v, want 140ms", got)
	}
	pt, err = h.PointerPosition(context.Background())
	if err != nil || pt != (Point{X: 987, Y: 432}) {
		t.Fatalf("Hyprland PointerPosition = (%+v, %v), want ((987,432), nil)", pt, err)
	}
}

func TestPointerToleranceParsing(t *testing.T) {
	if ParsePointerTolerance("sensitive").ThresholdPx() != 5.0 {
		t.Fatalf("sensitive threshold = %v, want 5", ParsePointerTolerance("sensitive").ThresholdPx())
	}
	if ParsePointerTolerance("standard").ThresholdPx() != 28.0 {
		t.Fatalf("standard threshold = %v, want 28", ParsePointerTolerance("standard").ThresholdPx())
	}
	if ParsePointerTolerance("controller").ThresholdPx() != 36.0 {
		t.Fatalf("controller threshold = %v, want 36", ParsePointerTolerance("controller").ThresholdPx())
	}
	if ParsePointerTolerance("unknown") != PointerToleranceStandard {
		t.Fatalf("unknown tolerance did not default to standard")
	}
}

func TestMonitorPointerYieldEmitsWSYieldAndAutoResume(t *testing.T) {
	const (
		hostID = "host-yield-1"
		secret = "00112233445566778899aabbccddeeff" //gitleaks:allow
		nonce  = "ffeeddccbbaa99887766554433221100"
	)

	var (
		mu             sync.Mutex
		sawYield       bool
		sawYieldReason string
		sawResume      bool
	)
	yieldCh := make(chan struct{}, 1)
	resumeCh := make(chan struct{}, 1)

	mux := http.NewServeMux()
	mux.HandleFunc("/host", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		_, _, _ = c.Read(ctx) // hello
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"challenge","challenge":"`+nonce+`"}`))
		_, _, _ = c.Read(ctx) // auth
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"auth_ok","session_id":"s-yield"}`))
		// Push live pointer_tolerance setting and active session_state.
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"settings","pointer_tolerance":"sensitive"}`))
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"session_state","active":true}`))

		for {
			mt, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			if mt != websocket.MessageText {
				continue
			}
			var msg map[string]any
			if json.Unmarshal(data, &msg) != nil {
				continue
			}
			mu.Lock()
			switch msg["type"] {
			case "user_yield":
				sawYield = true
				sawYieldReason, _ = msg["reason"].(string)
				select {
				case yieldCh <- struct{}{}:
				default:
				}
			case "safety_state":
				if msg["state"] == "active" {
					sawResume = true
					select {
					case resumeCh <- struct{}{}:
					default:
					}
				}
			}
			mu.Unlock()
		}
	})
	mux.HandleFunc("/frames", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		_, _, _ = c.Read(ctx)
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"challenge","challenge":"`+nonce+`"}`))
		_, _, _ = c.Read(ctx)
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"auth_ok"}`))
		<-ctx.Done()
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	runner := &pointerFakeRunner{x11Out: "X=100\nY=100\n"}
	h := New(Config{
		ServerURL:     srv.URL,
		Name:          "test-yield",
		DataDir:       t.TempDir(),
		FrameInterval: 10 * time.Second,
		Runner:        runner,
	})
	h.SetTools(ToolSet{DisplayServer: DisplayX11, InputTool: "xdotool", WindowTool: "xdotool"})
	h.cred = &Credential{HostID: hostID, Secret: secret, ServerURL: srv.URL, HostName: "test-yield"}
	// Speed up poll & idle resume for deterministic fast unit test.
	h.mu.Lock()
	h.pointerPoll = 5 * time.Millisecond
	h.yieldTracker = hostcore.NewYieldTracker(PointerToleranceStandard, hostcore.WithIdleResume(20*time.Millisecond))
	h.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	go func() {
		_ = h.runSession(ctx)
	}()

	// Wait until settings frame sets sensitive mode and initial anchor is captured.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		active := h.sessionActive
		tr := h.yieldTracker
		h.mu.Unlock()
		if active && tr.Tolerance() == PointerToleranceSensitive && tr.HasAnchor() {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Move cursor by 8px (>5px sensitive threshold).
	runner.mu.Lock()
	runner.x11Out = "X=108\nY=100\n"
	runner.mu.Unlock()

	select {
	case <-yieldCh:
	case <-ctx.Done():
		t.Fatal("timed out waiting for user_yield over WebSocket")
	}

	// Keep cursor stationary -> wait for idle auto-resume.
	select {
	case <-resumeCh:
		cancel()
	case <-ctx.Done():
		t.Fatal("timed out waiting for safety_state=active auto-resume over WebSocket")
	}

	mu.Lock()
	defer mu.Unlock()
	if !sawYield || sawYieldReason != "physical_mouse" {
		t.Fatalf("yield = (%v, %q), want (true, physical_mouse)", sawYield, sawYieldReason)
	}
	if !sawResume {
		t.Fatal("expected safety_state=active auto-resume message")
	}
}

func TestOpenURLTypingCadenceAndCaptureClip(t *testing.T) {
	clipDir := t.TempDir()
	runner := &fakeRunner{activeApp: "Firefox", activeTitle: "Docs"}
	h := New(Config{DataDir: t.TempDir(), ClipDir: clipDir, Runner: runner})
	h.SetTools(ToolSet{DisplayServer: DisplayX11, InputTool: "xdotool", WindowTool: "xdotool"})

	frame := makeTestJPEG(t, 640, 360, color.RGBA{20, 90, 220, 255}, color.RGBA{230, 80, 40, 255})
	h.SetLastFrame(frame, 640, 360)

	// 1. Safe open_url runs xdg-open directly with clean argv.
	if _, err := h.ExecuteAction(context.Background(), protocol.ActionCommand{
		ID:   "url-ok",
		Kind: protocol.ActionOpenURL,
		Args: map[string]any{"url": "https://example.com/path?a=1&b=2"},
	}); err != nil {
		t.Fatalf("ExecuteAction open_url failed: %v", err)
	}
	runner.mu.Lock()
	foundXdg := false
	for _, call := range runner.calls {
		if len(call) == 2 && call[0] == "xdg-open" && call[1] == "https://example.com/path?a=1&b=2" {
			foundXdg = true
		}
	}
	runner.mu.Unlock()
	if !foundXdg {
		t.Fatalf("expected xdg-open clean argv call, got %v", runner.calls)
	}

	// Unsafe scheme is rejected before running xdg-open.
	if _, err := h.ExecuteAction(context.Background(), protocol.ActionCommand{
		ID:   "url-bad",
		Kind: protocol.ActionOpenURL,
		Args: map[string]any{"url": "file:///etc/passwd"},
	}); err == nil {
		t.Fatal("expected error for file:// open_url")
	}

	// 2. Typing cadence: fast uses 0 delay single chunk; deliberate chunks with 35ms delay.
	longText := "abcdefghijklmnopqrstuvwxyz0123456789"
	runner.mu.Lock()
	runner.calls = nil
	runner.mu.Unlock()
	if _, err := h.ExecuteAction(context.Background(), protocol.ActionCommand{
		ID:    "type-fast",
		Kind:  protocol.ActionTypeText,
		Speed: protocol.ActionSpeedFast,
		Args:  map[string]any{"text": longText},
	}); err != nil {
		t.Fatalf("type_text fast: %v", err)
	}
	runner.mu.Lock()
	fastTypeCalls := 0
	for _, call := range runner.calls {
		if len(call) >= 2 && call[0] == "xdotool" && call[1] == "type" {
			fastTypeCalls++
		}
	}
	runner.calls = nil
	runner.mu.Unlock()
	if fastTypeCalls != 1 {
		t.Fatalf("expected 1 xdotool type call in fast mode, got %d", fastTypeCalls)
	}

	t0 := time.Now()
	if _, err := h.ExecuteAction(context.Background(), protocol.ActionCommand{
		ID:    "type-delib",
		Kind:  protocol.ActionTypeText,
		Speed: protocol.ActionSpeedDeliberate,
		Args:  map[string]any{"text": longText},
	}); err != nil {
		t.Fatalf("type_text deliberate: %v", err)
	}
	delibElapsed := time.Since(t0)
	runner.mu.Lock()
	delibTypeCalls := 0
	for _, call := range runner.calls {
		if len(call) >= 2 && call[0] == "xdotool" && call[1] == "type" {
			delibTypeCalls++
		}
	}
	runner.mu.Unlock()
	if delibTypeCalls < 2 || delibElapsed < 35*time.Millisecond {
		t.Fatalf(
			"expected chunked deliberate typing (>=2 calls, >=35ms), got calls=%d elapsed=%v",
			delibTypeCalls,
			delibElapsed,
		)
	}

	// 3. capture_clip region PNG and 1s GIF recording.
	regionAck, err := h.ExecuteActionAck(context.Background(), protocol.ActionCommand{
		ID:   "clip-region",
		Kind: protocol.ActionCaptureClip,
		Args: map[string]any{"kind": "region", "x": 100, "y": 100, "w": 500, "h": 500},
	})
	if err != nil || !regionAck.OK || regionAck.ClipPath == "" || regionAck.ClipB64 == "" {
		t.Fatalf("capture_clip region = (%+v, %v)", regionAck, err)
	}
	if _, err := os.Stat(regionAck.ClipPath); err != nil {
		t.Fatalf("region clip file missing: %v", err)
	}

	recAck, err := h.ExecuteActionAck(context.Background(), protocol.ActionCommand{
		ID:   "clip-rec",
		Kind: protocol.ActionCaptureClip,
		Args: map[string]any{"kind": "recording", "duration_s": 1.0},
	})
	if err != nil || !recAck.OK || !strings.HasSuffix(recAck.ClipPath, ".gif") {
		t.Fatalf("capture_clip recording = (%+v, %v)", recAck, err)
	}
	if _, err := os.Stat(recAck.ClipPath); err != nil {
		t.Fatalf("recording gif file missing: %v", err)
	}
}

type stdinSpyRunner struct {
	mu            sync.Mutex
	calls         [][]string
	ctxs          []error
	stdinPayloads []string
	cancelOnMove  context.CancelFunc
}

func (s *stdinSpyRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	s.mu.Lock()
	s.calls = append(s.calls, append([]string{name}, args...))
	s.ctxs = append(s.ctxs, ctx.Err())
	cancel := s.cancelOnMove
	s.mu.Unlock()
	if name == "xdotool" && len(args) >= 1 && args[0] == "mousedown" && cancel != nil {
		cancel()
	}
	if name == "xdotool" && len(args) >= 2 && args[0] == "getactivewindow" {
		if args[1] == "getwindowname" {
			return []byte("Editor\n"), nil
		}
		if args[1] == "getwindowclassname" {
			return []byte("Code\n"), nil
		}
	}
	return nil, nil
}

func (s *stdinSpyRunner) RunWithStdin(
	ctx context.Context,
	stdin io.Reader,
	name string,
	args ...string,
) ([]byte, error) {
	data, _ := io.ReadAll(stdin)
	s.mu.Lock()
	s.calls = append(s.calls, append([]string{name}, args...))
	s.ctxs = append(s.ctxs, ctx.Err())
	s.stdinPayloads = append(s.stdinPayloads, string(data))
	s.mu.Unlock()
	return nil, nil
}

func TestLinuxDragReleasesMouseOnCancelAndTypeTextUsesStdin(t *testing.T) {
	// 1. Mid-drag cancellation MUST still run `xdotool mouseup 1` with a fresh non-cancelled context.
	dragCtx, cancelDrag := context.WithCancel(context.Background())
	spy := &stdinSpyRunner{cancelOnMove: cancelDrag}
	h := New(Config{
		DataDir: t.TempDir(),
		Runner:  spy,
	})
	h.SetTools(ToolSet{DisplayServer: DisplayX11, InputTool: "xdotool"})
	h.SetLastFrame(nil, 1280, 720)

	_ = h.dispatchDrag(dragCtx, 100, 100, 500, 500, protocol.ActionSpeedDeliberate)

	spy.mu.Lock()
	sawMouseUpWithFreshCtx := false
	for i, call := range spy.calls {
		if len(call) == 3 && call[0] == "xdotool" && call[1] == "mouseup" && call[2] == "1" {
			if spy.ctxs[i] == nil {
				sawMouseUpWithFreshCtx = true
			}
		}
	}
	spy.mu.Unlock()
	if !sawMouseUpWithFreshCtx {
		t.Fatalf(
			"expected xdotool mouseup 1 to run with fresh non-cancelled context after abort, calls=%v ctxs=%v",
			spy.calls,
			spy.ctxs,
		)
	}

	// 2. type_text pipes sensitive text via stdin (--file - / - / -f -) and NEVER puts text on argv.
	secretText := "top-secret-typed-text"
	for _, tc := range []struct {
		tool     string
		wantFlag string
	}{
		{"xdotool", "--file"},
		{"wtype", "-"},
		{"ydotool", "-f"},
	} {
		typeSpy := &stdinSpyRunner{}
		ht := New(Config{DataDir: t.TempDir(), Runner: typeSpy})
		ht.SetTools(ToolSet{DisplayServer: DisplayWayland, InputTool: tc.tool})
		if err := ht.dispatchTypeText(context.Background(), secretText, protocol.ActionSpeedFast); err != nil {
			t.Fatalf("%s dispatchTypeText: %v", tc.tool, err)
		}
		typeSpy.mu.Lock()
		if len(typeSpy.calls) != 1 || len(typeSpy.stdinPayloads) != 1 {
			typeSpy.mu.Unlock()
			t.Fatalf(
				"%s expected 1 stdin call, got calls=%v payloads=%v",
				tc.tool,
				typeSpy.calls,
				typeSpy.stdinPayloads,
			)
		}
		argv := strings.Join(typeSpy.calls[0], " ")
		if strings.Contains(argv, secretText) {
			typeSpy.mu.Unlock()
			t.Fatalf("%s leaked typed text onto argv: %q", tc.tool, argv)
		}
		if !strings.Contains(argv, tc.wantFlag) || typeSpy.stdinPayloads[0] != secretText {
			typeSpy.mu.Unlock()
			t.Fatalf(
				"%s expected stdin flag %q and payload %q, got argv=%q payload=%q",
				tc.tool,
				tc.wantFlag,
				secretText,
				argv,
				typeSpy.stdinPayloads[0],
			)
		}
		typeSpy.mu.Unlock()
	}
}

type portalMockRunner struct {
	mu      sync.Mutex
	calls   [][]string
	kwinImg []byte
}

func (p *portalMockRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	p.mu.Lock()
	p.calls = append(p.calls, append([]string{name}, args...))
	img := p.kwinImg
	p.mu.Unlock()

	joined := strings.Join(args, " ")
	switch {
	case strings.Contains(joined, "RemoteDesktop.CreateSession"):
		return []byte("(objectpath '/org/freedesktop/portal/desktop/session/1_42/computer_use_test',)"), nil
	case strings.Contains(joined, "RemoteDesktop.SelectDevices"):
		return []byte("(objectpath '/org/freedesktop/portal/desktop/request/1_42/dev',)"), nil
	case strings.Contains(joined, "ScreenCast.SelectSources"):
		return []byte("(objectpath '/org/freedesktop/portal/desktop/request/1_42/src',)"), nil
	case strings.Contains(joined, "RemoteDesktop.Start"):
		return []byte(
			"{'restore_token': <'tok-persist-v2'>, 'streams': <[(uint32 77, {'size': <(1920, 1080)>})]>}",
		), nil
	case strings.Contains(joined, "org.kde.KWin.ScreenShot2.CaptureWorkspace"):
		if len(args) > 0 && len(img) > 0 {
			outPath := args[len(args)-1]
			if err := os.WriteFile(outPath, img, 0o600); err != nil {
				return nil, err
			}
		}
		return []byte("({'width': <uint32 640>, 'height': <uint32 360>},)"), nil
	default:
		return nil, nil
	}
}

func TestLinuxCombinedWaylandPortalPersistMode2KWinAndATSPI(t *testing.T) {
	dataDir := t.TempDir()
	store := NewPortalRestoreTokenStore(dataDir)
	mock := &portalMockRunner{
		kwinImg: makeTestJPEG(
			t,
			640,
			360,
			color.RGBA{R: 30, G: 80, B: 200, A: 255},
			color.RGBA{R: 220, G: 220, B: 220, A: 255},
		),
	}

	// 1. First portal negotiation sends persist_mode=2 and saves restore_token (0600).
	info, err := StartCombinedWaylandPortal(context.Background(), mock, store)
	if err != nil {
		t.Fatalf("StartCombinedWaylandPortal 1: %v", err)
	}
	if info.RestoreToken != "tok-persist-v2" || info.PipeWireNode != 77 {
		t.Fatalf("unexpected portal info: %+v", info)
	}
	if got := store.Load(); got != "tok-persist-v2" {
		t.Fatalf("expected persisted restore token tok-persist-v2, got %q", got)
	}
	st, err := os.Stat(filepath.Join(dataDir, portalRestoreTokenFile))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 restore token file, got mode=%v err=%v", st.Mode().Perm(), err)
	}

	// 2. Second portal negotiation reuses saved restore_token with persist_mode=2.
	mock.mu.Lock()
	mock.calls = nil
	mock.mu.Unlock()
	if _, err := StartCombinedWaylandPortal(context.Background(), mock, store); err != nil {
		t.Fatalf("StartCombinedWaylandPortal 2: %v", err)
	}
	mock.mu.Lock()
	sawPersist := false
	sawRestore := false
	for _, c := range mock.calls {
		line := strings.Join(c, " ")
		if strings.Contains(line, "'persist_mode': <uint32 2>") {
			sawPersist = true
		}
		if strings.Contains(line, "'restore_token': <'tok-persist-v2'>") {
			sawRestore = true
		}
	}
	mock.mu.Unlock()
	if !sawPersist || !sawRestore {
		t.Fatalf(
			"expected persist_mode=2 and saved restore_token in portal calls, sawPersist=%v sawRestore=%v",
			sawPersist,
			sawRestore,
		)
	}

	// 3. KDE KWin ScreenShot2 capture path when XDG_CURRENT_DESKTOP=KDE.
	t.Setenv("XDG_CURRENT_DESKTOP", "KDE")
	h := New(Config{DataDir: dataDir, Runner: mock})
	h.SetTools(ToolSet{DisplayServer: DisplayWayland, CaptureTool: "gdbus"})
	jpg, w, hgt, err := h.CaptureScreen(context.Background())
	if err != nil || len(jpg) == 0 || w != 640 || hgt != 360 {
		t.Fatalf("KDE KWin ScreenShot2 CaptureScreen = (len=%d, %dx%d, err=%v)", len(jpg), w, hgt, err)
	}

	// 4. AT-SPI2 parser normalizes coords to 0..1000 and strictly skips password fields.
	rawATSPI := strings.Join([]string{
		"push button\tSave Draft\t400\t200\t100\t40\t",
		"password text\tMaster Password\t400\t300\t200\t40\t",
		"menu item\tExport PDF\t100\t50\t120\t30\tmenu",
	}, "\n")
	controls := ParseATSPIControlsLines(rawATSPI, 1000, 1000)
	if len(controls) != 2 {
		t.Fatalf("expected 2 non-password AT-SPI controls, got %d: %+v", len(controls), controls)
	}
	if controls[0].ID != 1 || controls[0].Label != "Save Draft" || controls[0].X != 450 || controls[0].Y != 220 {
		t.Fatalf("unexpected control[0]: %+v", controls[0])
	}
	if controls[1].ID != 2 || controls[1].Layer != "menu" {
		t.Fatalf("unexpected control[1]: %+v", controls[1])
	}
}

func TestLinuxActionTripleClick(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		tool       string
		wantSubstr string
	}{
		{tool: "xdotool", wantSubstr: "xdotool click --repeat 3 --delay 40 1"},
		{tool: "ydotool", wantSubstr: "ydotool click --repeat 3 --next-delay 40 0xC0"},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			spy := &stdinSpyRunner{}
			h := New(Config{DataDir: t.TempDir(), Runner: spy})
			h.SetTools(ToolSet{DisplayServer: DisplayX11, InputTool: tc.tool, WindowTool: "xdotool"})
			h.SetLastFrame(nil, 1280, 720)

			ack, err := h.ExecuteActionAck(context.Background(), protocol.ActionCommand{
				ID:    "linux-triple-" + tc.tool,
				Kind:  protocol.ActionTripleClick,
				Speed: protocol.ActionSpeedFast,
				Args:  map[string]any{"x": 500, "y": 500},
			})
			if err != nil || !ack.OK {
				t.Fatalf("ExecuteActionAck(%s): ack=%+v err=%v", tc.tool, ack, err)
			}
			spy.mu.Lock()
			found := false
			for _, call := range spy.calls {
				if strings.Join(call, " ") == tc.wantSubstr {
					found = true
					break
				}
			}
			calls := append([][]string(nil), spy.calls...)
			spy.mu.Unlock()
			if !found {
				t.Fatalf("expected %q in calls, got %v", tc.wantSubstr, calls)
			}
		})
	}
}

func TestLinuxActionHover(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		tool       string
		wantPrefix string
	}{
		{tool: "xdotool", wantPrefix: "xdotool mousemove --sync"},
		{tool: "ydotool", wantPrefix: "ydotool mousemove --absolute"},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			spy := &stdinSpyRunner{}
			h := New(Config{DataDir: t.TempDir(), Runner: spy})
			h.SetTools(ToolSet{DisplayServer: DisplayX11, InputTool: tc.tool, WindowTool: "xdotool"})
			h.SetLastFrame(nil, 1280, 720)

			ack, err := h.ExecuteActionAck(context.Background(), protocol.ActionCommand{
				ID:    "linux-hover-" + tc.tool,
				Kind:  protocol.ActionHover,
				Speed: protocol.ActionSpeedFast,
				Args:  map[string]any{"x": 500, "y": 500},
			})
			if err != nil || !ack.OK {
				t.Fatalf("ExecuteActionAck hover(%s): ack=%+v err=%v", tc.tool, ack, err)
			}
			spy.mu.Lock()
			foundMove := false
			sawClick := false
			for _, call := range spy.calls {
				joined := strings.Join(call, " ")
				if strings.HasPrefix(joined, tc.wantPrefix) {
					foundMove = true
				}
				if len(call) >= 2 && call[1] == "click" {
					sawClick = true
				}
			}
			calls := append([][]string(nil), spy.calls...)
			spy.mu.Unlock()
			if !foundMove || sawClick {
				t.Fatalf("expected %q with 0 clicks, got %v", tc.wantPrefix, calls)
			}
		})
	}
}

type scrotCaptureRunner struct {
	fakeRunner
	shotBytes []byte
}

func (s *scrotCaptureRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	out, err := s.fakeRunner.Run(ctx, name, args...)
	if name == "scrot" && len(args) > 0 && len(s.shotBytes) > 0 {
		_ = os.WriteFile(args[len(args)-1], s.shotBytes, 0o600)
	}
	return out, err
}

func TestLinuxFastMoveAndPostActionVisualVerify(t *testing.T) {
	frame := makeTestJPEG(
		t,
		320,
		180,
		color.RGBA{R: 240, G: 240, B: 240, A: 255},
		color.RGBA{R: 20, G: 20, B: 20, A: 255},
	)
	runner := &scrotCaptureRunner{
		fakeRunner: fakeRunner{
			activeApp:   "Chrome",
			activeTitle: "Docs",
		},
		shotBytes: frame,
	}
	h := New(Config{DataDir: t.TempDir(), Runner: runner})
	h.SetTools(ToolSet{DisplayServer: DisplayX11, InputTool: "xdotool", CaptureTool: "scrot", WindowTool: "xdotool"})
	h.SetLastFrame(frame, 320, 180)

	// 1. ActionSpeedFast snaps directly with 1 xdotool mousemove (no 6-step Bezier).
	ack, err := h.ExecuteActionAck(context.Background(), protocol.ActionCommand{
		ID:    "fast-click",
		Kind:  protocol.ActionClick,
		Speed: protocol.ActionSpeedFast,
		Args:  map[string]any{"x": 800, "y": 600},
	})
	if err != nil || !ack.OK {
		t.Fatalf("fast click failed: ack=%+v err=%v", ack, err)
	}
	if ack.PostBytes == 0 || ack.PostDiffHash == 0 || len(ack.PostPHash) != 16 {
		t.Fatalf("expected PostBytes, PostDiffHash, and 16-char PostPHash, got %+v", ack)
	}
	runner.mu.Lock()
	moveCount := 0
	scrotCount := 0
	for _, call := range runner.calls {
		if len(call) >= 2 && call[0] == "xdotool" && call[1] == "mousemove" {
			moveCount++
		}
		if len(call) >= 1 && call[0] == "scrot" {
			scrotCount++
		}
	}
	runner.calls = nil
	runner.mu.Unlock()
	if moveCount != 1 {
		t.Fatalf("expected 1 direct xdotool mousemove in ActionSpeedFast, got %d", moveCount)
	}
	if scrotCount != 1 {
		t.Fatalf("expected 1 post-action capture, got %d", scrotCount)
	}

	// 1b. Fast drag jumps in 1 approach move before mousedown, then steps through
	// Bezier intermediate points while button 1 is held so DnD thresholds trigger.
	dragAck, err := h.ExecuteActionAck(context.Background(), protocol.ActionCommand{
		ID:               "fast-drag",
		Kind:             protocol.ActionDrag,
		Speed:            protocol.ActionSpeedFast,
		SkipVisualVerify: true,
		Args:             map[string]any{"x": 100, "y": 100, "to_x": 800, "to_y": 600},
	})
	if err != nil || !dragAck.OK {
		t.Fatalf("fast drag failed: ack=%+v err=%v", dragAck, err)
	}
	runner.mu.Lock()
	approachMoves := 0
	dragMoves := 0
	buttonHeld := false
	for _, call := range runner.calls {
		if len(call) >= 2 && call[0] == "xdotool" {
			switch call[1] {
			case "mousedown":
				buttonHeld = true
			case "mouseup":
				buttonHeld = false
			case "mousemove":
				if buttonHeld {
					dragMoves++
				} else {
					approachMoves++
				}
			}
		}
	}
	runner.calls = nil
	runner.mu.Unlock()
	if approachMoves != 1 {
		t.Fatalf("expected 1 approach mousemove in fast drag, got %d", approachMoves)
	}
	if dragMoves < 2 {
		t.Fatalf("expected multiple intermediate mousemoves while button is held in fast drag, got %d", dragMoves)
	}

	// 2. SkipVisualVerify, wait, and pre_move skip post-action capture completely.
	for _, cmd := range []protocol.ActionCommand{
		{ID: "skip-click", Kind: protocol.ActionClick, Speed: protocol.ActionSpeedFast, SkipVisualVerify: true, Args: map[string]any{"x": 500, "y": 500}},
		{ID: "wait-1ms", Kind: protocol.ActionWait, Args: map[string]any{"duration_ms": 1}},
		{ID: "pre-move", Kind: protocol.ActionKind("pre_move"), Speed: protocol.ActionSpeedFast, Args: map[string]any{"x": 400, "y": 400}},
	} {
		res, err := h.ExecuteActionAck(context.Background(), cmd)
		if err != nil || !res.OK {
			t.Fatalf("cmd %s failed: ack=%+v err=%v", cmd.ID, res, err)
		}
		if res.PostBytes != 0 || res.PostDiffHash != 0 || res.PostPHash != "" {
			t.Fatalf("cmd %s should skip post-action capture, got %+v", cmd.ID, res)
		}
	}
	runner.mu.Lock()
	scrotAfterSkip := 0
	for _, call := range runner.calls {
		if len(call) >= 1 && call[0] == "scrot" {
			scrotAfterSkip++
		}
	}
	runner.mu.Unlock()
	if scrotAfterSkip != 0 {
		t.Fatalf("expected 0 scrot captures when skipped, got %d", scrotAfterSkip)
	}
}

type blockingWindowRunner struct {
	mu           sync.Mutex
	titleCalls   int
	firstStarted chan struct{}
	releaseFirst chan struct{}
}

func (r *blockingWindowRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name == "xdotool" && len(args) >= 2 && args[1] == "getwindowname" {
		r.mu.Lock()
		r.titleCalls++
		callNum := r.titleCalls
		r.mu.Unlock()
		if callNum == 1 {
			close(r.firstStarted)
			select {
			case <-r.releaseFirst:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return []byte("Stale Window\n"), nil
		}
		return []byte("Fresh Window\n"), nil
	}
	if name == "xdotool" && len(args) >= 2 && args[1] == "getwindowclassname" {
		return []byte("Chrome\n"), nil
	}
	return nil, nil
}

func TestLinuxPushDecodedFrameDropsStaleFrame(t *testing.T) {
	t.Parallel()

	frameMetaCh := make(chan protocol.HostFrameMeta, 8)
	frameBinCh := make(chan uint32, 8)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /host", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		for {
			_, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			var meta protocol.HostFrameMeta
			if json.Unmarshal(data, &meta) == nil && meta.Type == "frame_meta" {
				frameMetaCh <- meta
			}
		}
	})
	mux.HandleFunc("GET /frames", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		for {
			mt, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if mt == websocket.MessageBinary {
				if fid, _, _, _, err := protocol.ParseBinaryVideoFrame(data); err == nil {
					frameBinCh <- fid
				}
			}
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")
	hostConn, _, err := websocket.Dial(ctx, wsBase+"/host", nil)
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}
	defer func() { _ = hostConn.CloseNow() }()
	framesConn, _, err := websocket.Dial(ctx, wsBase+"/frames", nil)
	if err != nil {
		t.Fatalf("dial /frames: %v", err)
	}
	defer func() { _ = framesConn.CloseNow() }()

	runner := &blockingWindowRunner{
		firstStarted: make(chan struct{}),
		releaseFirst: make(chan struct{}),
	}
	h := New(Config{DataDir: t.TempDir(), Runner: runner})
	h.SetTools(ToolSet{DisplayServer: DisplayX11, WindowTool: "xdotool"})
	h.rt.AttachSession(ctx, hostConn, framesConn)

	frameA := makeTestJPEG(
		t,
		320,
		180,
		color.RGBA{R: 240, G: 240, B: 240, A: 255},
		color.RGBA{R: 20, G: 20, B: 20, A: 255},
	)
	frameB := makeTestJPEG(
		t,
		320,
		180,
		color.RGBA{R: 20, G: 20, B: 20, A: 255},
		color.RGBA{R: 240, G: 240, B: 240, A: 255},
	)

	// 1. Periodic capture starts frame 1 and stalls inside FocusedWindow.
	staleErrCh := make(chan error, 1)
	go func() {
		staleErrCh <- h.pushDecodedFrame(ctx, frameA, 320, 180, 0x1111, true)
	}()

	select {
	case <-runner.firstStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for frame 1 to enter FocusedWindow")
	}

	// 2. Forced post-action push emits newer frame 2 while frame 1 is blocked.
	if err := h.pushDecodedFrame(ctx, frameB, 320, 180, 0x2222, true); err != nil {
		t.Fatalf("pushDecodedFrame (frame 2): %v", err)
	}

	select {
	case meta := <-frameMetaCh:
		if meta.FrameID != 2 || meta.FocusedWindow != "Fresh Window" {
			t.Fatalf("expected frame_meta 2 Fresh Window, got %+v", meta)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for frame 2 frame_meta")
	}
	select {
	case fid := <-frameBinCh:
		if fid != 2 {
			t.Fatalf("expected binary frame 2, got %d", fid)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for frame 2 binary payload")
	}

	// 3. Unblock stale frame 1 and verify it is dropped without emitting.
	close(runner.releaseFirst)
	select {
	case err := <-staleErrCh:
		if err != nil {
			t.Fatalf("stale pushDecodedFrame returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for stale pushDecodedFrame to finish")
	}

	_, gotEmitted := h.rt.FrameIDs()
	if gotEmitted != 2 {
		t.Fatalf("expected lastEmittedFrameID=2, got %d", gotEmitted)
	}
	select {
	case meta := <-frameMetaCh:
		t.Fatalf("unexpected stale frame_meta emitted after frame 2: %+v", meta)
	case fid := <-frameBinCh:
		t.Fatalf("unexpected stale binary frame %d emitted after frame 2", fid)
	case <-time.After(50 * time.Millisecond):
	}
}

type synthCheckRunner struct {
	mu          sync.Mutex
	host        *Host
	calls       int
	activeCount int
}

func (r *synthCheckRunner) Run(_ context.Context, _ string, _ ...string) ([]byte, error) {
	r.mu.Lock()
	r.calls++
	if r.host.isSyntheticInputActive() {
		r.activeCount++
	}
	r.mu.Unlock()
	return nil, nil
}

func (r *synthCheckRunner) RunWithStdin(_ context.Context, _ io.Reader, _ string, _ ...string) ([]byte, error) {
	r.mu.Lock()
	r.calls++
	if r.host.isSyntheticInputActive() {
		r.activeCount++
	}
	r.mu.Unlock()
	return nil, nil
}

func TestLinuxSyntheticInputGuardsXI2MonitorAcrossAllActions(t *testing.T) {
	t.Parallel()

	runner := &synthCheckRunner{}
	h := New(Config{DataDir: t.TempDir(), Runner: runner})
	h.SetTools(ToolSet{DisplayServer: DisplayX11, InputTool: "xdotool"})
	h.SetLastFrame(
		makeTestJPEG(t, 100, 100, color.RGBA{R: 10, G: 20, B: 30, A: 255}, color.RGBA{R: 40, G: 50, B: 60, A: 255}),
		100,
		100,
	)
	runner.host = h

	ctx := context.Background()
	if err := h.dispatchClick(ctx, string(protocol.ActionClick)); err != nil {
		t.Fatalf("dispatchClick: %v", err)
	}
	if err := h.dispatchDrag(ctx, 100, 100, 500, 500, protocol.ActionSpeedFast); err != nil {
		t.Fatalf("dispatchDrag: %v", err)
	}
	if err := h.dispatchScroll(ctx, 300); err != nil {
		t.Fatalf("dispatchScroll: %v", err)
	}
	if err := h.dispatchTypeText(
		ctx,
		"hello world 1234567890 extra chunk",
		protocol.ActionSpeedDeliberate,
	); err != nil {
		t.Fatalf("dispatchTypeText: %v", err)
	}
	if err := h.dispatchKey(ctx, "Return", []string{"ctrl"}); err != nil {
		t.Fatalf("dispatchKey: %v", err)
	}

	runner.mu.Lock()
	calls, active := runner.calls, runner.activeCount
	runner.mu.Unlock()
	if calls == 0 || active != calls {
		t.Fatalf("expected synthetic input active during every input command, got active=%d/%d", active, calls)
	}
	if got := h.syntheticInFlight.Load(); got != 0 {
		t.Fatalf("syntheticInFlight leaked non-zero count: %d", got)
	}
}

func TestLinuxActionCancelDoesNotCloseSharedSessionWebSockets(t *testing.T) {
	t.Parallel()

	frameMetaCh := make(chan protocol.HostFrameMeta, 8)
	frameBinCh := make(chan uint32, 8)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /host", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		for {
			_, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			var meta protocol.HostFrameMeta
			if json.Unmarshal(data, &meta) == nil && meta.Type == "frame_meta" {
				frameMetaCh <- meta
			}
		}
	})
	mux.HandleFunc("GET /frames", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		for {
			mt, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if mt == websocket.MessageBinary {
				if fid, _, _, _, err := protocol.ParseBinaryVideoFrame(data); err == nil {
					frameBinCh <- fid
				}
			}
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

	sessionCtx, sessionCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer sessionCancel()

	hostConn, _, err := websocket.Dial(sessionCtx, wsBase+"/host", nil)
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}
	defer func() { _ = hostConn.CloseNow() }()
	framesConn, _, err := websocket.Dial(sessionCtx, wsBase+"/frames", nil)
	if err != nil {
		t.Fatalf("dial /frames: %v", err)
	}
	defer func() { _ = framesConn.CloseNow() }()

	h := New(Config{DataDir: t.TempDir(), Runner: &fakeRunner{}})
	h.SetTools(ToolSet{DisplayServer: DisplayX11, InputTool: "xdotool", WindowTool: "xdotool"})
	h.rt.AttachSession(sessionCtx, hostConn, framesConn)

	jpegA := makeTestJPEG(
		t,
		64,
		64,
		color.RGBA{R: 30, G: 120, B: 200, A: 255},
		color.RGBA{R: 200, G: 120, B: 30, A: 255},
	)
	dhA, err := vision.NewDecodedFrame(jpegA).FrameDiffHash()
	if err != nil {
		t.Fatalf("FrameDiffHash: %v", err)
	}

	// Cancelled per-action context must return early without tearing down /host or /frames WS.
	actCtx, actCancel := context.WithCancel(sessionCtx)
	actCancel()
	if err := h.pushDecodedFrame(actCtx, jpegA, 64, 64, dhA, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on cancelled actCtx, got %v", err)
	}

	// Subsequent push on the same shared WebSockets must succeed.
	if err := h.pushDecodedFrame(sessionCtx, jpegA, 64, 64, dhA, true); err != nil {
		t.Fatalf("shared /host or /frames WS was closed after per-action cancel: %v", err)
	}
	select {
	case meta := <-frameMetaCh:
		if meta.FrameID == 0 {
			t.Fatalf("expected non-zero frame_id, got %+v", meta)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for frame_meta on live session WS")
	}
	select {
	case <-frameBinCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for binary frame on live session WS")
	}
}

func TestDefaultMaxFrameBytesMatchesProtocolCap(t *testing.T) {
	if defaultMaxFrameBytes != protocol.MaxJPEGFrameBytes {
		t.Fatalf(
			"defaultMaxFrameBytes = %d, want protocol.MaxJPEGFrameBytes (%d)",
			defaultMaxFrameBytes,
			protocol.MaxJPEGFrameBytes,
		)
	}
	h := New(Config{DataDir: t.TempDir(), Runner: &fakeRunner{}})
	if h.cfg.MaxFrameBytes != protocol.MaxJPEGFrameBytes {
		t.Fatalf("New().cfg.MaxFrameBytes = %d, want %d", h.cfg.MaxFrameBytes, protocol.MaxJPEGFrameBytes)
	}
}

func makeSolidRGBA(w, h int, c color.RGBA) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i+0] = c.R
		img.Pix[i+1] = c.G
		img.Pix[i+2] = c.B
		img.Pix[i+3] = 0xFF
	}
	return img
}

func paintPatchRGBA(base *image.RGBA, x0, y0, x1, y1 int, c color.RGBA) *image.RGBA {
	cp := image.NewRGBA(base.Rect)
	copy(cp.Pix, base.Pix)
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			cp.SetRGBA(x, y, c)
		}
	}
	return cp
}

func TestWaitForChangeRegionPollingThenClickKeyStepAndGuards(t *testing.T) {
	baseImg := makeSolidRGBA(400, 400, color.RGBA{20, 40, 60, 255})
	outsideChangeImg := paintPatchRGBA(baseImg, 320, 320, 390, 390, color.RGBA{250, 250, 250, 255})
	insideChangeImg := paintPatchRGBA(baseImg, 10, 10, 80, 80, color.RGBA{240, 220, 30, 255})

	t.Run("region polling ignores outside change and executes then_click on inside change", func(t *testing.T) {
		runner := &fakeRunner{activeApp: "Firefox", activeTitle: "App"}
		h := New(Config{DataDir: t.TempDir(), Runner: runner})
		h.SetTools(ToolSet{DisplayServer: DisplayX11, InputTool: "xdotool", WindowTool: "xdotool"})

		var sample atomic.Int32
		h.mu.Lock()
		h.waitPollInterval = 5 * time.Millisecond
		h.frameCapturer = func(_ context.Context) (image.Image, error) {
			n := sample.Add(1)
			switch {
			case n <= 1:
				return baseImg, nil
			case n == 2:
				return outsideChangeImg, nil // outside watched region (100,100)
			default:
				return insideChangeImg, nil // inside watched region (100,100)
			}
		}
		h.mu.Unlock()

		start := time.Now()
		ack, err := h.ExecuteActionAck(context.Background(), protocol.ActionCommand{
			ID:    "wfc-click",
			Kind:  protocol.ActionWaitForChange,
			Speed: protocol.ActionSpeedFast,
			Args: map[string]any{
				"x":          100,
				"y":          100,
				"radius":     40,
				"timeout_ms": 2000,
				"then_click": true,
				"click_x":    500,
				"click_y":    500,
			},
		})
		elapsed := time.Since(start)
		if err != nil || !ack.OK {
			t.Fatalf("wait_for_change then_click failed: ack=%+v err=%v", ack, err)
		}
		if elapsed > 1*time.Second {
			t.Fatalf("wait_for_change should exit promptly on change, took %v", elapsed)
		}
		if sample.Load() < 3 {
			t.Fatalf("expected >=3 captures (base, outside, inside), got %d", sample.Load())
		}

		runner.mu.Lock()
		defer runner.mu.Unlock()
		sawClick := false
		for _, c := range runner.calls {
			if len(c) >= 3 && c[0] == "xdotool" && c[1] == "click" && c[2] == "1" {
				sawClick = true
			}
		}
		if !sawClick {
			t.Fatalf("expected xdotool click 1 from then_click, calls=%v", runner.calls)
		}
	})

	t.Run("then_key supports spacebar after region change", func(t *testing.T) {
		runner := &fakeRunner{activeApp: "Firefox", activeTitle: "App"}
		h := New(Config{DataDir: t.TempDir(), Runner: runner})
		h.SetTools(ToolSet{DisplayServer: DisplayX11, InputTool: "xdotool", WindowTool: "xdotool"})

		var sample atomic.Int32
		h.mu.Lock()
		h.waitPollInterval = 5 * time.Millisecond
		h.frameCapturer = func(_ context.Context) (image.Image, error) {
			if sample.Add(1) == 1 {
				return baseImg, nil
			}
			return insideChangeImg, nil
		}
		h.mu.Unlock()

		ack, err := h.ExecuteActionAck(context.Background(), protocol.ActionCommand{
			ID:   "wfc-key",
			Kind: protocol.ActionWaitForChange,
			Args: map[string]any{
				"x":          100,
				"y":          100,
				"radius":     40,
				"timeout_ms": 1000,
				"then_key":   " ",
			},
		})
		if err != nil || !ack.OK {
			t.Fatalf("wait_for_change then_key failed: ack=%+v err=%v", ack, err)
		}

		runner.mu.Lock()
		defer runner.mu.Unlock()
		sawSpace := false
		for _, c := range runner.calls {
			if len(c) >= 5 && c[0] == "xdotool" && c[1] == "key" && c[4] == "space" {
				sawSpace = true
			}
		}
		if !sawSpace {
			t.Fatalf("expected xdotool key space from then_key, calls=%v", runner.calls)
		}
	})

	t.Run("step_click steps until region changes and triggers distinct then_click", func(t *testing.T) {
		runner := &fakeRunner{activeApp: "Firefox", activeTitle: "Wizard"}
		h := New(Config{DataDir: t.TempDir(), Runner: runner})
		h.SetTools(ToolSet{DisplayServer: DisplayX11, InputTool: "xdotool", WindowTool: "xdotool"})

		var sample atomic.Int32
		h.mu.Lock()
		h.waitPollInterval = 5 * time.Millisecond
		h.frameCapturer = func(_ context.Context) (image.Image, error) {
			if sample.Add(1) < 3 {
				return baseImg, nil
			}
			return insideChangeImg, nil
		}
		h.mu.Unlock()

		ack, err := h.ExecuteActionAck(context.Background(), protocol.ActionCommand{
			ID:    "wfc-step",
			Kind:  protocol.ActionWaitForChange,
			Speed: protocol.ActionSpeedFast,
			Args: map[string]any{
				"x":            100,
				"y":            100,
				"radius":       40,
				"timeout_ms":   2000,
				"step_click_x": 800,
				"step_click_y": 800,
				"then_click":   true,
				"click_x":      100,
				"click_y":      100,
			},
		})
		if err != nil || !ack.OK {
			t.Fatalf("wait_for_change step_click failed: ack=%+v err=%v", ack, err)
		}

		runner.mu.Lock()
		defer runner.mu.Unlock()
		clicks := 0
		for _, c := range runner.calls {
			if len(c) >= 3 && c[0] == "xdotool" && c[1] == "click" && c[2] == "1" {
				clicks++
			}
		}
		// 2 step clicks + 1 distinct then_click = 3 clicks.
		if clicks != 3 {
			t.Fatalf("expected 3 clicks (2 step + 1 then_click), got %d (calls=%v)", clicks, runner.calls)
		}
	})

	t.Run("re-checks ctx cancellation before then_click", func(t *testing.T) {
		runner := &fakeRunner{activeApp: "Firefox", activeTitle: "App"}
		h := New(Config{DataDir: t.TempDir(), Runner: runner})
		h.SetTools(ToolSet{DisplayServer: DisplayX11, InputTool: "xdotool", WindowTool: "xdotool"})

		ctx, cancel := context.WithCancel(context.Background())
		var sample atomic.Int32
		h.mu.Lock()
		h.waitPollInterval = 5 * time.Millisecond
		h.frameCapturer = func(_ context.Context) (image.Image, error) {
			if sample.Add(1) == 1 {
				return baseImg, nil
			}
			// Cancel ctx right as the changed frame is returned.
			cancel()
			return insideChangeImg, nil
		}
		h.mu.Unlock()

		_, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
			ID:    "wfc-cancel",
			Kind:  protocol.ActionWaitForChange,
			Speed: protocol.ActionSpeedFast,
			Args: map[string]any{
				"x":          100,
				"y":          100,
				"radius":     40,
				"timeout_ms": 1000,
				"then_click": true,
			},
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}

		runner.mu.Lock()
		defer runner.mu.Unlock()
		for _, c := range runner.calls {
			if len(c) >= 2 && c[0] == "xdotool" && (c[1] == "click" || c[1] == "mousemove") {
				t.Fatalf("cancelled wait_for_change must not emit pointer input, saw %v", c)
			}
		}
	})

	t.Run("re-checks denylisted window before then_click", func(t *testing.T) {
		runner := &fakeRunner{activeApp: "Firefox", activeTitle: "App"}
		h := New(Config{DataDir: t.TempDir(), Runner: runner})
		h.SetTools(ToolSet{DisplayServer: DisplayX11, InputTool: "xdotool", WindowTool: "xdotool"})

		var sample atomic.Int32
		h.mu.Lock()
		h.waitPollInterval = 5 * time.Millisecond
		h.frameCapturer = func(_ context.Context) (image.Image, error) {
			if sample.Add(1) == 1 {
				return baseImg, nil
			}
			// Denylisted vault window steals focus while waiting.
			runner.mu.Lock()
			runner.activeApp = "Bitwarden"
			runner.activeTitle = "Bitwarden Vault"
			runner.mu.Unlock()
			return insideChangeImg, nil
		}
		h.mu.Unlock()

		_, err := h.ExecuteActionAck(context.Background(), protocol.ActionCommand{
			ID:    "wfc-deny",
			Kind:  protocol.ActionWaitForChange,
			Speed: protocol.ActionSpeedFast,
			Args: map[string]any{
				"x":          100,
				"y":          100,
				"radius":     40,
				"timeout_ms": 1000,
				"then_click": true,
			},
		})
		if err == nil || !strings.Contains(err.Error(), "denylisted") {
			t.Fatalf("expected denylist block before then_click, got %v", err)
		}

		runner.mu.Lock()
		defer runner.mu.Unlock()
		for _, c := range runner.calls {
			if len(c) >= 2 && c[0] == "xdotool" && (c[1] == "click" || c[1] == "mousemove") {
				t.Fatalf("denylisted window must block then_click, saw %v", c)
			}
		}
	})

	t.Run("headless backend without capturer returns unsupported status when then_*/step_* is set", func(t *testing.T) {
		runner := &fakeRunner{activeApp: "Terminal", activeTitle: "Shell"}
		h := New(Config{DataDir: t.TempDir(), Runner: runner})
		// Non-X11 headless stub with no CaptureTool.
		h.SetTools(ToolSet{DisplayServer: DisplayUnknown, CaptureTool: "", InputTool: "xdotool"})

		for _, tc := range []struct {
			name string
			args map[string]any
		}{
			{"then_click", map[string]any{"x": 500, "y": 500, "timeout_ms": 200, "then_click": true}},
			{"then_key", map[string]any{"x": 500, "y": 500, "timeout_ms": 200, "then_key": "Return"}},
			{"step_click", map[string]any{"x": 500, "y": 500, "timeout_ms": 200, "step_click_x": 100, "step_click_y": 200}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, err := h.ExecuteActionAck(context.Background(), protocol.ActionCommand{
					ID:   "wfc-unsup-" + tc.name,
					Kind: protocol.ActionWaitForChange,
					Args: tc.args,
				})
				if !errors.Is(err, ErrUnsupported) {
					t.Fatalf("expected ErrUnsupported for %s without capturer, got %v", tc.name, err)
				}
			})
		}

		// Verify /host action_result carries status="unsupported" and ok=false.
		resultCh := make(chan map[string]any, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = c.CloseNow() }()
			for {
				_, data, err := c.Read(r.Context())
				if err != nil {
					return
				}
				var msg map[string]any
				if json.Unmarshal(data, &msg) == nil && msg["type"] == "action_result" {
					resultCh <- msg
					return
				}
			}
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
		if err != nil {
			t.Fatalf("dial ws: %v", err)
		}
		defer func() { _ = conn.CloseNow() }()

		rawCmd, _ := json.Marshal(map[string]any{
			"type": "action",
			"id":   "wfc-ws-unsup",
			"kind": "wait_for_change",
			"args": map[string]any{
				"x":          500,
				"y":          500,
				"timeout_ms": 200,
				"then_click": true,
			},
		})
		h.rt.AttachSession(ctx, conn, nil)
		h.handleControlMessage(ctx, rawCmd)

		select {
		case res := <-resultCh:
			if ok, _ := res["ok"].(bool); ok {
				t.Fatalf("expected ok=false on unsupported wait_for_change, got %+v", res)
			}
			if status, _ := res["status"].(string); status != "unsupported" {
				t.Fatalf("expected status=\"unsupported\" in action_result, got %+v", res)
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for unsupported action_result")
		}
	})
}

func TestXI2TakeoverJitterToleranceAndSingleTransitionResume(t *testing.T) {
	var (
		mu             sync.Mutex
		userYieldCount int
		yieldedStates  int
		activeStates   int
		canceledIDs    []string
		confirmAllowed bool
	)
	yieldCh := make(chan string, 8)
	resumeCh := make(chan struct{}, 8)
	confirmCh := make(chan bool, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		for {
			_, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			var msg map[string]any
			if json.Unmarshal(data, &msg) != nil {
				continue
			}
			mu.Lock()
			switch msg["type"] {
			case "user_yield":
				userYieldCount++
				yieldCh <- "user_yield"
			case "safety_state":
				switch msg["state"] {
				case "yielded":
					yieldedStates++
					yieldCh <- "safety_state:yielded"
				case "active":
					activeStates++
					resumeCh <- struct{}{}
				}
			case "action_result":
				if ok, _ := msg["ok"].(bool); !ok {
					if id, _ := msg["action_id"].(string); id != "" {
						canceledIDs = append(canceledIDs, id)
					}
				}
			case "confirm_respond":
				confirmAllowed, _ = msg["allow"].(bool)
				select {
				case confirmCh <- confirmAllowed:
				default:
				}
			}
			mu.Unlock()
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer func() { _ = conn.CloseNow() }()

	runner := &pointerFakeRunner{x11Out: "X=200\nY=200\n"}
	confirmRelease := make(chan struct{})
	h := New(Config{
		DataDir: t.TempDir(),
		Runner:  runner,
		ConfirmPrompt: func(pctx context.Context, _ string, _ string, _ string) (bool, error) {
			select {
			case <-confirmRelease:
				return true, nil
			case <-pctx.Done():
				return false, pctx.Err()
			}
		},
	})
	h.SetTools(ToolSet{DisplayServer: DisplayX11, InputTool: "xdotool", WindowTool: "xdotool"})

	wakeCh := make(chan struct{}, 1)
	h.rt.AttachSession(ctx, conn, nil)
	h.mu.Lock()
	h.sessionActive = true
	h.pointerWakeCh = wakeCh
	h.pointerPoll = 10 * time.Millisecond
	h.yieldTracker = hostcore.NewYieldTracker(PointerToleranceStandard, hostcore.WithIdleResume(40*time.Millisecond))
	h.mu.Unlock()

	go h.monitorPointerYield(ctx)

	// Wait for initial anchor at (200, 200).
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if h.yieldTracker.HasAnchor() {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !h.yieldTracker.HasAnchor() {
		t.Fatal("pointer yield monitor did not establish initial anchor")
	}

	// Register a pending confirm prompt that must survive yields.
	h.handleSafetyEnvelope(ctx, map[string]any{
		"type": "safety",
		"verdict": map[string]any{
			"tier":      string(protocol.TierConfirmRequired),
			"action_id": "confirm-keep-1",
			"summary":   "Click Save",
		},
	})

	// 1. Jitter of 1px..4px (< 28px standard tolerance) with raw motion events must NOT yield.
	for dx := 1; dx <= 4; dx++ {
		runner.mu.Lock()
		runner.x11Out = "X=" + string(rune('0'+2)) + "0" + string(rune('0'+dx)) + "\nY=200\n"
		runner.mu.Unlock()
		h.handleXI2TakeoverEvent(ctx, xi2ReasonRawMotion)
		time.Sleep(8 * time.Millisecond)
	}
	mu.Lock()
	if userYieldCount != 0 || yieldedStates != 0 {
		mu.Unlock()
		t.Fatalf("sub-tolerance jitter unexpectedly yielded (user_yield=%d, yielded=%d)", userYieldCount, yieldedStates)
	}
	mu.Unlock()

	// 2. Real human move (30px > 28px standard tolerance) via raw motion yields ONCE,
	// further motion while yielded does not flood, and idle resumes ONCE.
	runner.mu.Lock()
	runner.x11Out = "X=230\nY=200\n"
	runner.mu.Unlock()
	h.handleXI2TakeoverEvent(ctx, xi2ReasonRawMotion)

	select {
	case got := <-yieldCh:
		if got != "user_yield" {
			t.Fatalf("expected user_yield on real mouse move, got %q", got)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for user_yield on real mouse move")
	}

	// Additional raw motion while already yielded must not flood yield messages.
	runner.mu.Lock()
	runner.x11Out = "X=250\nY=200\n"
	runner.mu.Unlock()
	h.handleXI2TakeoverEvent(ctx, xi2ReasonRawMotion)
	time.Sleep(15 * time.Millisecond)

	select {
	case <-resumeCh:
	case <-ctx.Done():
		t.Fatal("timed out waiting for auto-resume after real mouse move")
	}

	mu.Lock()
	if userYieldCount != 1 || activeStates != 1 {
		mu.Unlock()
		t.Fatalf("after real move+resume: userYieldCount=%d activeStates=%d, want (1, 1)", userYieldCount, activeStates)
	}
	mu.Unlock()

	// 3. Synthetic input suppresses instant yield on raw button/key events.
	endSynth := h.beginSyntheticInput()
	h.handleXI2TakeoverEvent(ctx, xi2ReasonRawButton)
	h.handleXI2TakeoverEvent(ctx, xi2ReasonRawKey)
	endSynth()
	time.Sleep(15 * time.Millisecond)
	mu.Lock()
	if yieldedStates != 0 {
		mu.Unlock()
		t.Fatalf("synthetic input must be filtered, got yieldedStates=%d", yieldedStates)
	}
	mu.Unlock()

	// Clear synthetic grace window cleanly by resetting tracker clock window.
	h.mu.Lock()
	h.lastSyntheticAt = time.Time{}
	h.yieldTracker.Reset()
	h.mu.Unlock()

	// Enqueue an in-flight wait action to verify physical click cancels it.
	rawWait, _ := json.Marshal(map[string]any{
		"type": "action",
		"command": map[string]any{
			"id":   "act-click-1",
			"kind": "wait",
			"args": map[string]any{"duration_ms": 5000},
		},
	})
	h.handleControlMessage(ctx, rawWait)

	// 4. Physical click yields immediately ONCE; rapid repeat clicks/keys do NOT flood;
	// and idle auto-resumes ONCE (never stuck in yielded).
	h.handleXI2TakeoverEvent(ctx, xi2ReasonRawButton)
	h.handleXI2TakeoverEvent(ctx, xi2ReasonRawButton)
	h.handleXI2TakeoverEvent(ctx, xi2ReasonRawKey)

	select {
	case got := <-yieldCh:
		if got != "safety_state:yielded" {
			t.Fatalf("expected safety_state:yielded on physical button, got %q", got)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for safety_state:yielded")
	}
	h.rt.WaitActionWorker()

	select {
	case <-resumeCh:
	case <-ctx.Done():
		t.Fatal("timed out waiting for auto-resume after physical button/key yield (stuck yielded!)")
	}

	// Release pending confirm after yields to verify it survived untouched.
	close(confirmRelease)
	select {
	case ok := <-confirmCh:
		if !ok {
			t.Fatal("expected preserved pending confirmation to complete with allow=true")
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for preserved confirm_respond")
	}

	mu.Lock()
	defer mu.Unlock()
	if yieldedStates != 1 {
		t.Fatalf("expected exactly 1 yielded broadcast across burst of button/key events, got %d", yieldedStates)
	}
	if activeStates != 2 {
		t.Fatalf("expected 2 total active resume broadcasts (1 motion + 1 button/key), got %d", activeStates)
	}
	if len(canceledIDs) != 1 || canceledIDs[0] != "act-click-1" {
		t.Fatalf("expected in-flight act-click-1 cancelled, got %v", canceledIDs)
	}
}

// The server can ask for the control list. A plain frame request, which is all that it sends without the one-gate loop, scans nothing.
func TestRequestControlsScansControls(t *testing.T) {
	h := New(Config{DataDir: t.TempDir(), Runner: &fakeRunner{activeApp: "Files", activeTitle: "Home"}})
	h.SetTools(ToolSet{DisplayServer: DisplayX11, InputTool: "xdotool", WindowTool: "xdotool"})
	h.nativeW, h.nativeH = 1280, 800
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	scans := make(chan struct{}, 8)
	go h.scanControls(ctx, time.Hour, func(context.Context, int, int) ([]LinuxControl, error) {
		scans <- struct{}{}
		return nil, nil
	})
	h.rt.HandleControl(ctx, []byte(`{"type":"request_frame"}`))
	select {
	case <-scans:
		t.Fatal("a frame request started a scan")
	case <-time.After(50 * time.Millisecond):
	}
	for i := range 2 {
		h.rt.HandleControl(ctx, []byte(`{"type":"request_controls"}`))
		select {
		case <-scans:
		case <-time.After(3 * time.Second):
			t.Fatalf("no scan after request %d", i+1)
		}
	}
}
