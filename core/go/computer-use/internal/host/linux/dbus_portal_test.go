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
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
)

type errWindowRunner struct {
	mu      sync.Mutex
	calls   [][]string
	winOut  []byte
	winErr  error
	failAll bool
}

func (r *errWindowRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, append([]string{name}, args...))
	if r.failAll {
		return nil, errors.New("boom")
	}
	if (name == "xdotool" && len(args) >= 1 && args[0] == "getactivewindow") ||
		(name == "hyprctl" && len(args) >= 1 && args[0] == "activewindow") ||
		(name == "swaymsg" && len(args) >= 2 && args[0] == "-t" && args[1] == "get_tree") {
		return r.winOut, r.winErr
	}
	return nil, nil
}

func (r *errWindowRunner) hasInputMutationCall() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.calls {
		if len(c) == 0 {
			continue
		}
		if c[0] == "ydotool" || c[0] == "wtype" || c[0] == "gtk-launch" || c[0] == "xdg-open" {
			return true
		}
		if c[0] == "xdotool" && len(c) >= 2 && c[1] != "getactivewindow" {
			return true
		}
	}
	return false
}

func TestDetectToolsAndDoctorRejectGDBusWindowTool(t *testing.T) {
	// Wayland without Sway/Hyprland and without DISPLAY must not advertise gdbus as WindowTool.
	ts := DetectTools(
		makeFakeGetenv(map[string]string{
			"WAYLAND_DISPLAY":     "wayland-0",
			"XDG_CURRENT_DESKTOP": "GNOME",
		}),
		makeFakeLookPath("gdbus", "ydotool"),
	)
	if ts.WindowTool != "" {
		t.Fatalf("DetectTools().WindowTool = %q, want empty on GNOME Wayland without X11", ts.WindowTool)
	}

	// Doctor must report window_tool OK=false for both "" and unsupported "gdbus".
	for _, wt := range []string{"", "gdbus"} {
		h := New(Config{DataDir: t.TempDir()})
		h.SetTools(ToolSet{
			DisplayServer: DisplayWayland,
			CaptureTool:   "gdbus",
			InputTool:     "ydotool",
			WindowTool:    wt,
		})
		var got *DoctorCheck
		for _, c := range h.Doctor() {
			if c.Name == "window_tool" {
				cc := c
				got = &cc
				break
			}
		}
		if got == nil {
			t.Fatalf("WindowTool=%q: Doctor() missing window_tool check", wt)
		}
		if got.OK {
			t.Fatalf("WindowTool=%q: expected window_tool OK=false, got %+v", wt, *got)
		}
		if !strings.Contains(strings.ToLower(got.Detail), "fail closed") {
			t.Fatalf("WindowTool=%q: expected detail to mention fail closed, got %q", wt, got.Detail)
		}
	}

	// Supported window tools report OK=true.
	for _, wt := range []string{"xdotool", "swaymsg", "hyprctl"} {
		h := New(Config{DataDir: t.TempDir()})
		h.SetTools(ToolSet{DisplayServer: DisplayWayland, WindowTool: wt})
		for _, c := range h.Doctor() {
			if c.Name == "window_tool" && !c.OK {
				t.Fatalf("WindowTool=%q: expected window_tool OK=true, got %+v", wt, c)
			}
		}
	}
}

func TestDenylistFailsClosedOnWindowLookupFailure(t *testing.T) {
	mutatingCmds := []protocol.ActionCommand{
		{ID: "m-type", Kind: protocol.ActionTypeText, Args: map[string]any{"text": "hunter2"}},
		{ID: "m-click", Kind: protocol.ActionClick, Speed: protocol.ActionSpeedFast, Args: map[string]any{"x": 500, "y": 500}},
		{ID: "m-key", Kind: protocol.ActionPressKey, Args: map[string]any{"key": "Return"}},
	}

	t.Run("unsupported gdbus window tool fails closed", func(t *testing.T) {
		runner := &errWindowRunner{}
		h := New(Config{DataDir: t.TempDir(), Runner: runner})
		h.SetTools(ToolSet{DisplayServer: DisplayWayland, InputTool: "ydotool", WindowTool: "gdbus"})
		h.SetLastFrame(nil, 1280, 720)

		for _, cmd := range mutatingCmds {
			_, err := h.ExecuteAction(context.Background(), cmd)
			if err == nil || !strings.Contains(err.Error(), "cannot verify focused window") {
				t.Fatalf("cmd %s: expected fail-closed error, got %v", cmd.ID, err)
			}
		}
		if runner.hasInputMutationCall() {
			t.Fatalf("expected zero mutating input commands when WindowTool=gdbus, got %v", runner.calls)
		}
	})

	t.Run("missing window tool blocks mutations but allows non-mutating wait", func(t *testing.T) {
		runner := &errWindowRunner{}
		h := New(Config{DataDir: t.TempDir(), Runner: runner})
		h.SetTools(ToolSet{DisplayServer: DisplayWayland, InputTool: "ydotool", WindowTool: ""})

		if _, err := h.ExecuteAction(context.Background(), mutatingCmds[0]); err == nil {
			t.Fatal("expected type_text to fail closed with empty WindowTool")
		}
		if runner.hasInputMutationCall() {
			t.Fatalf("expected zero input calls, got %v", runner.calls)
		}
		if _, err := h.ExecuteAction(context.Background(), protocol.ActionCommand{
			ID:   "w-ok",
			Kind: protocol.ActionWait,
			Args: map[string]any{"duration_ms": 1},
		}); err != nil {
			t.Fatalf("non-mutating wait should still succeed without WindowTool: %v", err)
		}
	})

	t.Run("xdotool lookup error and empty identity fail closed", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			winOut []byte
			winErr error
		}{
			{"xdotool error", nil, errors.New("XGetInputFocus failed")},
			{"empty title and class", []byte("\n"), nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				runner := &errWindowRunner{winOut: tc.winOut, winErr: tc.winErr}
				h := New(Config{DataDir: t.TempDir(), Runner: runner})
				h.SetTools(ToolSet{DisplayServer: DisplayX11, InputTool: "xdotool", WindowTool: "xdotool"})
				h.SetLastFrame(nil, 1280, 720)

				for _, cmd := range mutatingCmds {
					_, err := h.ExecuteAction(context.Background(), cmd)
					if err == nil || !strings.Contains(err.Error(), "cannot verify focused window") {
						t.Fatalf("cmd %s: expected fail-closed error, got %v", cmd.ID, err)
					}
				}
				if runner.hasInputMutationCall() {
					t.Fatalf("expected zero input calls on xdotool failure, got %v", runner.calls)
				}
			})
		}
	})

	t.Run("hyprctl empty or error fails closed and safe succeeds", func(t *testing.T) {
		runner := &errWindowRunner{winOut: []byte(`{}`)}
		h := New(Config{DataDir: t.TempDir(), Runner: runner})
		h.SetTools(ToolSet{DisplayServer: DisplayWayland, InputTool: "ydotool", WindowTool: "hyprctl"})

		if _, err := h.ExecuteAction(context.Background(), mutatingCmds[0]); err == nil {
			t.Fatal("expected hyprctl {} to fail closed")
		}
		runner.winOut = []byte(`{"class":"Bitwarden","title":"Vault"}`)
		if _, err := h.ExecuteAction(context.Background(), mutatingCmds[0]); err == nil ||
			!strings.Contains(err.Error(), "denylisted") {
			t.Fatalf("expected Bitwarden denylist block, got %v", err)
		}
		runner.winOut = []byte(`{"class":"firefox","title":"Docs"}`)
		if _, err := h.ExecuteAction(context.Background(), mutatingCmds[2]); err != nil {
			t.Fatalf("expected known safe hyprctl window to succeed, got %v", err)
		}
	})

	t.Run("swaymsg missing focused node fails closed", func(t *testing.T) {
		runner := &errWindowRunner{winOut: []byte(`{"nodes":[{"name":"bg","app_id":"firefox","focused":false}]}`)}
		h := New(Config{DataDir: t.TempDir(), Runner: runner})
		h.SetTools(ToolSet{DisplayServer: DisplayWayland, InputTool: "ydotool", WindowTool: "swaymsg"})

		if _, err := h.ExecuteAction(context.Background(), mutatingCmds[0]); err == nil ||
			!strings.Contains(err.Error(), "cannot verify focused window") {
			t.Fatalf("expected swaymsg without focused node to fail closed, got %v", err)
		}
	})

	t.Run("wait_for_change then_click fails closed when window lookup fails", func(t *testing.T) {
		runner := &errWindowRunner{winErr: errors.New("xdotool failed")}
		h := New(Config{DataDir: t.TempDir(), Runner: runner})
		h.SetTools(ToolSet{DisplayServer: DisplayX11, InputTool: "xdotool", WindowTool: "xdotool"})
		h.mu.Lock()
		h.frameCapturer = func(_ context.Context) (image.Image, error) {
			return makeSolidRGBA(100, 100, color.RGBA{10, 20, 30, 255}), nil
		}
		h.mu.Unlock()

		_, err := h.ExecuteActionAck(context.Background(), protocol.ActionCommand{
			ID:   "wfc-fail-closed",
			Kind: protocol.ActionWaitForChange,
			Args: map[string]any{"x": 500, "y": 500, "timeout_ms": 500, "then_click": true},
		})
		if err == nil || !strings.Contains(err.Error(), "cannot verify focused window") {
			t.Fatalf("expected wait_for_change then_click to fail closed, got %v", err)
		}
		if runner.hasInputMutationCall() {
			t.Fatalf("expected zero input calls, got %v", runner.calls)
		}
	})
}

func TestFrameMetaSecureInputFailsClosedOnUnknownWindow(t *testing.T) {
	metaCh := make(chan protocol.HostFrameMeta, 8)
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
				metaCh <- meta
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
			if _, _, err := c.Read(r.Context()); err != nil {
				return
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

	runner := &errWindowRunner{winErr: errors.New("xdotool failed")}
	h := New(Config{DataDir: t.TempDir(), Runner: runner})
	h.rt.AttachSession(ctx, hostConn, framesConn)
	jpg := makeTestJPEG(t, 64, 64, color.RGBA{10, 20, 30, 255}, color.RGBA{40, 50, 60, 255})

	cases := []struct {
		name       string
		windowTool string
		winOut     []byte
		winErr     error
		wantSecure bool
	}{
		{"gdbus unsupported", "gdbus", nil, nil, true},
		{"empty window tool", "", nil, nil, true},
		{"xdotool error", "xdotool", nil, errors.New("no active window"), true},
		{"xdotool known safe", "xdotool", []byte("Docs\n"), nil, false},
	}

	for i, tc := range cases {
		runner.mu.Lock()
		runner.winOut = tc.winOut
		runner.winErr = tc.winErr
		runner.mu.Unlock()
		h.SetTools(ToolSet{DisplayServer: DisplayX11, WindowTool: tc.windowTool})
		if err := h.pushDecodedFrame(ctx, jpg, 64, 64, uint64(i+1), true); err != nil {
			t.Fatalf("%s: pushDecodedFrame: %v", tc.name, err)
		}
		select {
		case meta := <-metaCh:
			if meta.SecureInput != tc.wantSecure {
				t.Fatalf("%s: SecureInput = %v, want %v (meta=%+v)", tc.name, meta.SecureInput, tc.wantSecure, meta)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s: timed out waiting for frame_meta", tc.name)
		}
	}
}

func TestResolveDBusSessionUnixAddr(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		env     map[string]string
		want    string
		wantErr bool
	}{
		{
			name: "unix path with guid",
			raw:  "unix:path=/run/user/1000/bus,guid=deadbeef",
			want: "/run/user/1000/bus",
		},
		{
			name: "unix abstract socket",
			raw:  "unix:abstract=/tmp/dbus-abc,guid=1234",
			want: "@/tmp/dbus-abc",
		},
		{
			name: "skips non-unix and unescapes path",
			raw:  "tcp:host=127.0.0.1,port=9999;unix:path=/tmp/my%20bus/sock",
			want: "/tmp/my bus/sock",
		},
		{
			name: "unix runtime=yes",
			raw:  "unix:runtime=yes",
			env:  map[string]string{"XDG_RUNTIME_DIR": "/run/user/1000"},
			want: "/run/user/1000/bus",
		},
		{
			name: "env fallback to XDG_RUNTIME_DIR",
			env:  map[string]string{"XDG_RUNTIME_DIR": "/run/user/1001"},
			want: "/run/user/1001/bus",
		},
		{
			name:    "empty env errors",
			env:     map[string]string{},
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveDBusSessionUnixAddr(tc.raw, makeFakeGetenv(tc.env))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// fakePortalDBusServer simulates a D-Bus session bus + xdg-desktop-portal
// Screenshot backend over a real Unix socket.
type fakePortalDBusServer struct {
	sockPath          string
	ln                net.Listener
	acceptCount       atomic.Int32
	sawAddMatchBefore atomic.Bool
	signalBeforeReply bool
	emptyReqPath      bool
	replySender       string
	spoofSender       string
	spoofURI          string
	responseCode      uint32
	screenshotErr     string
	dropResponse      bool
	shotURI           string
	wg                sync.WaitGroup
}

func startFakePortalDBusServer(t *testing.T, shotURI string) *fakePortalDBusServer {
	t.Helper()
	sockPath := filepath.Join(t.TempDir(), "dbus.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sockPath, err)
	}
	s := &fakePortalDBusServer{
		sockPath: sockPath,
		ln:       ln,
		shotURI:  shotURI,
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			s.acceptCount.Add(1)
			s.wg.Add(1)
			go func(c net.Conn) {
				defer s.wg.Done()
				defer func() { _ = c.Close() }()
				s.serveConn(c)
			}(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		s.wg.Wait()
	})
	return s
}

func (s *fakePortalDBusServer) serveConn(conn net.Conn) {
	br := bufio.NewReader(conn)
	// Leading NUL byte.
	nul, err := br.ReadByte()
	if err != nil || nul != 0 {
		return
	}
	// SASL EXTERNAL line.
	authLine, err := br.ReadString('\n')
	if err != nil || !strings.HasPrefix(authLine, "AUTH EXTERNAL ") {
		return
	}
	if _, err := io.WriteString(conn, "OK 0123456789abcdef0123456789abcdef\r\n"); err != nil {
		return
	}
	beginLine, err := br.ReadString('\n')
	if err != nil || strings.TrimSpace(beginLine) != "BEGIN" {
		return
	}

	var serverSerial uint32 = 100
	nextSerial := func() uint32 {
		serverSerial++
		return serverSerial
	}

	const uniqueSender = ":1.77"
	sawAddMatch := false

	for {
		msg, err := dbusReadMessage(br)
		if err != nil {
			return
		}
		if msg.msgType != dbusMsgTypeMethodCall {
			continue
		}
		switch msg.iface + "." + msg.member {
		case "org.freedesktop.DBus.Hello":
			reply := dbusMarshalServerReply(nextSerial(), msg.serial, uniqueSender, "s", dbusEncodeStringBody(uniqueSender))
			_, _ = conn.Write(reply)

		case "org.freedesktop.DBus.AddMatch":
			rule, _, decErr := dbusDecodeString(msg.body, 0, msg.byteOrder)
			if decErr == nil && strings.Contains(rule, "org.freedesktop.portal.Request") &&
				strings.Contains(rule, "Response") {
				sawAddMatch = true
			}
			reply := dbusMarshalServerReply(nextSerial(), msg.serial, uniqueSender, "", nil)
			_, _ = conn.Write(reply)

		case "org.freedesktop.portal.Screenshot.Screenshot":
			s.sawAddMatchBefore.Store(sawAddMatch)
			if s.screenshotErr != "" {
				errMsg := dbusMarshalServerError(
					nextSerial(),
					msg.serial,
					uniqueSender,
					"org.freedesktop.DBus.Error.AccessDenied",
					s.screenshotErr,
				)
				_, _ = conn.Write(errMsg)
				continue
			}
			// Decode parent_window ("") + handle_token from sa{sv}.
			parent, off, decErr := dbusDecodeString(msg.body, 0, msg.byteOrder)
			if decErr != nil || parent != "" {
				return
			}
			tok := extractHandleTokenFromScreenshotBody(msg.body, off, msg.byteOrder)
			if tok == "" {
				tok = "fallback"
			}
			reqPath := "/org/freedesktop/portal/desktop/request/1_77/" + tok
			if s.emptyReqPath {
				reqPath = ""
			}

			reply := dbusMarshalServerReplyWithSender(
				nextSerial(), msg.serial, uniqueSender, s.replySender, "o", dbusEncodeStringBody(reqPath),
			)
			sig := dbusMarshalPortalResponseSignalWithSender(
				nextSerial(), reqPath, uniqueSender, s.replySender, s.responseCode, s.shotURI,
			)
			var spoofSig []byte
			if s.spoofSender != "" {
				spoofSig = dbusMarshalPortalResponseSignalWithSender(
					nextSerial(), reqPath, uniqueSender, s.spoofSender, 0, s.spoofURI,
				)
			}

			if s.signalBeforeReply {
				if len(spoofSig) > 0 {
					_, _ = conn.Write(spoofSig)
				}
				if !s.dropResponse {
					_, _ = conn.Write(sig)
				}
				_, _ = conn.Write(reply)
			} else {
				_, _ = conn.Write(reply)
				if len(spoofSig) > 0 {
					_, _ = conn.Write(spoofSig)
				}
				if !s.dropResponse {
					_, _ = conn.Write(sig)
				}
			}
		}
	}
}

func extractHandleTokenFromScreenshotBody(body []byte, off int, bo binary.ByteOrder) string {
	dictLen, off, err := dbusDecodeUint32(body, off, bo)
	if err != nil {
		return ""
	}
	off = dbusAlignUp(off, 8)
	dictEnd := off + int(dictLen)
	if dictEnd > len(body) {
		return ""
	}
	for off < dictEnd {
		off = dbusAlignUp(off, 8)
		if off >= dictEnd {
			break
		}
		k, nextOff, err := dbusDecodeString(body, off, bo)
		if err != nil {
			return ""
		}
		sig, nextOff, err := dbusDecodeSig(body, nextOff)
		if err != nil {
			return ""
		}
		if k == "handle_token" && sig == "s" {
			v, _, err := dbusDecodeString(body, nextOff, bo)
			if err == nil {
				return v
			}
			return ""
		}
		nextOff, err = dbusSkipValue(body, nextOff, sig, bo, 0)
		if err != nil {
			return ""
		}
		off = nextOff
	}
	return ""
}

func dbusWriteHeaderFieldUint32(b *bytes.Buffer, code byte, val uint32) {
	dbusPadBuf(b, 8)
	b.WriteByte(code)
	dbusWriteSig(b, "u")
	dbusPadBuf(b, 4)
	var u [4]byte
	binary.LittleEndian.PutUint32(u[:], val)
	b.Write(u[:])
}

func dbusMarshalServerReply(serial, replySerial uint32, dest, sig string, body []byte) []byte {
	return dbusMarshalServerReplyWithSender(serial, replySerial, dest, "", sig, body)
}

func dbusMarshalServerReplyWithSender(serial, replySerial uint32, dest, sender, sig string, body []byte) []byte {
	var fields bytes.Buffer
	dbusWriteHeaderFieldUint32(&fields, dbusFieldReplySerial, replySerial)
	if dest != "" {
		dbusWriteHeaderFieldString(&fields, dbusFieldDestination, "s", dest)
	}
	if sender != "" {
		dbusWriteHeaderFieldString(&fields, dbusFieldSender, "s", sender)
	}
	if sig != "" {
		dbusWriteHeaderFieldString(&fields, dbusFieldSignature, "g", sig)
	}
	return dbusWrapMessage(dbusMsgTypeMethodReturn, serial, fields.Bytes(), body)
}

func dbusMarshalServerError(serial, replySerial uint32, dest, errName, text string) []byte {
	body := dbusEncodeStringBody(text)
	var fields bytes.Buffer
	dbusWriteHeaderFieldString(&fields, dbusFieldErrorName, "s", errName)
	dbusWriteHeaderFieldUint32(&fields, dbusFieldReplySerial, replySerial)
	if dest != "" {
		dbusWriteHeaderFieldString(&fields, dbusFieldDestination, "s", dest)
	}
	dbusWriteHeaderFieldString(&fields, dbusFieldSignature, "g", "s")
	return dbusWrapMessage(dbusMsgTypeError, serial, fields.Bytes(), body)
}

func dbusMarshalPortalResponseSignal(serial uint32, reqPath, dest string, code uint32, uri string) []byte {
	return dbusMarshalPortalResponseSignalWithSender(serial, reqPath, dest, "", code, uri)
}

func dbusMarshalPortalResponseSignalWithSender(
	serial uint32,
	reqPath, dest, sender string,
	code uint32,
	uri string,
) []byte {
	var body bytes.Buffer
	var u [4]byte
	binary.LittleEndian.PutUint32(u[:], code)
	body.Write(u[:])

	// a{sv} with an extra non-uri key first to exercise variant skipping, plus "uri".
	dbusPadBuf(&body, 4)
	lenOff := body.Len()
	body.Write([]byte{0, 0, 0, 0})
	dbusPadBuf(&body, 8)
	elemStart := body.Len()

	dbusPadBuf(&body, 8)
	dbusWriteString(&body, "extra_count")
	dbusWriteSig(&body, "u")
	dbusPadBuf(&body, 4)
	binary.LittleEndian.PutUint32(u[:], 42)
	body.Write(u[:])

	if uri != "" {
		dbusPadBuf(&body, 8)
		dbusWriteString(&body, "uri")
		dbusWriteSig(&body, "s")
		dbusWriteString(&body, uri)
	}

	rawBody := body.Bytes()
	binary.LittleEndian.PutUint32(rawBody[lenOff:lenOff+4], uint32(len(rawBody)-elemStart))

	var fields bytes.Buffer
	dbusWriteHeaderFieldString(&fields, dbusFieldPath, "o", reqPath)
	dbusWriteHeaderFieldString(&fields, dbusFieldInterface, "s", "org.freedesktop.portal.Request")
	dbusWriteHeaderFieldString(&fields, dbusFieldMember, "s", "Response")
	if dest != "" {
		dbusWriteHeaderFieldString(&fields, dbusFieldDestination, "s", dest)
	}
	if sender != "" {
		dbusWriteHeaderFieldString(&fields, dbusFieldSender, "s", sender)
	}
	dbusWriteHeaderFieldString(&fields, dbusFieldSignature, "g", "ua{sv}")
	return dbusWrapMessage(dbusMsgTypeSignal, serial, fields.Bytes(), rawBody)
}

func dbusWrapMessage(msgType byte, serial uint32, fields, body []byte) []byte {
	var out bytes.Buffer
	var fixed [16]byte
	fixed[0] = 'l'
	fixed[1] = msgType
	fixed[2] = 0
	fixed[3] = 1
	binary.LittleEndian.PutUint32(fixed[4:8], uint32(len(body)))
	binary.LittleEndian.PutUint32(fixed[8:12], serial)
	binary.LittleEndian.PutUint32(fixed[12:16], uint32(len(fields)))
	out.Write(fixed[:])
	out.Write(fields)
	dbusPadBuf(&out, 8)
	out.Write(body)
	return out.Bytes()
}

func TestCapturePortalScreenshotSingleDBusConnection(t *testing.T) {
	shotBytes := makeTestJPEG(t, 320, 180, color.RGBA{10, 90, 210, 255}, color.RGBA{210, 90, 10, 255})
	shotFile := filepath.Join(t.TempDir(), "Screenshot from 2026.jpg")
	if err := os.WriteFile(shotFile, shotBytes, 0o600); err != nil {
		t.Fatalf("write shot file: %v", err)
	}
	// Percent-encode space like real xdg-desktop-portal file:// URIs.
	shotURI := "file://" + strings.ReplaceAll(shotFile, " ", "%20")

	srv := startFakePortalDBusServer(t, shotURI)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+srv.sockPath)
	t.Setenv("XDG_CURRENT_DESKTOP", "GNOME")

	// Default execRunner exercises the real single-connection D-Bus portal capture.
	h := New(Config{DataDir: t.TempDir()})
	h.SetTools(ToolSet{DisplayServer: DisplayWayland, CaptureTool: "gdbus"})

	gotJPEG, w, hgt, err := h.CaptureScreen(context.Background())
	if err != nil {
		t.Fatalf("CaptureScreen via portal D-Bus failed: %v", err)
	}
	if len(gotJPEG) == 0 || w != 320 || hgt != 180 {
		t.Fatalf("CaptureScreen = (len=%d, %dx%d), want non-empty 320x180", len(gotJPEG), w, hgt)
	}
	if got := srv.acceptCount.Load(); got != 1 {
		t.Fatalf("expected exactly 1 D-Bus connection for Screenshot + Response, got %d", got)
	}
	if !srv.sawAddMatchBefore.Load() {
		t.Fatal("expected AddMatch subscription BEFORE Screenshot method call")
	}
	if _, statErr := os.Stat(shotFile); !os.IsNotExist(statErr) {
		t.Fatalf("expected temporary portal screenshot file %s to be cleaned up, statErr=%v", shotFile, statErr)
	}
}

func TestCapturePortalScreenshotSignalBeforeReply(t *testing.T) {
	shotFile := filepath.Join(t.TempDir(), "early.png")
	if err := os.WriteFile(shotFile, []byte("ok"), 0o600); err != nil {
		t.Fatalf("write shot file: %v", err)
	}
	srv := startFakePortalDBusServer(t, "file://"+shotFile)
	srv.signalBeforeReply = true

	gotPath, err := capturePortalScreenshotDBus(context.Background(), "unix:path="+srv.sockPath)
	if err != nil {
		t.Fatalf("capturePortalScreenshotDBus with early signal failed: %v", err)
	}
	if gotPath != shotFile {
		t.Fatalf("gotPath = %q, want %q", gotPath, shotFile)
	}
}

func TestCapturePortalScreenshotErrorsAndTimeout(t *testing.T) {
	t.Run("cancelled by user", func(t *testing.T) {
		srv := startFakePortalDBusServer(t, "")
		srv.responseCode = 1
		_, err := capturePortalScreenshotDBus(context.Background(), "unix:path="+srv.sockPath)
		if err == nil || !strings.Contains(err.Error(), "cancelled") {
			t.Fatalf("expected cancelled error, got %v", err)
		}
	})

	t.Run("non-zero response code", func(t *testing.T) {
		srv := startFakePortalDBusServer(t, "")
		srv.responseCode = 2
		_, err := capturePortalScreenshotDBus(context.Background(), "unix:path="+srv.sockPath)
		if err == nil || !strings.Contains(err.Error(), "response code 2") {
			t.Fatalf("expected response code 2 error, got %v", err)
		}
	})

	t.Run("dbus method error", func(t *testing.T) {
		srv := startFakePortalDBusServer(t, "")
		srv.screenshotErr = "portal denied"
		_, err := capturePortalScreenshotDBus(context.Background(), "unix:path="+srv.sockPath)
		if err == nil || !strings.Contains(err.Error(), "portal denied") {
			t.Fatalf("expected D-Bus error reply, got %v", err)
		}
	})

	t.Run("respects context timeout", func(t *testing.T) {
		srv := startFakePortalDBusServer(t, "")
		srv.dropResponse = true
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
		defer cancel()
		_, err := capturePortalScreenshotDBus(ctx, "unix:path="+srv.sockPath)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}
	})

	t.Run("empty request path returns clean error without nil wrap", func(t *testing.T) {
		srv := startFakePortalDBusServer(t, "")
		srv.emptyReqPath = true
		_, err := capturePortalScreenshotDBus(context.Background(), "unix:path="+srv.sockPath)
		if err == nil || !strings.Contains(err.Error(), "empty request path") ||
			strings.Contains(err.Error(), "<nil>") {
			t.Fatalf("expected clean empty request path error, got %v", err)
		}
	})

	t.Run("ignores spoofed Response signal from different sender", func(t *testing.T) {
		dir := t.TempDir()
		realShot := filepath.Join(dir, "real.jpg")
		spoofShot := filepath.Join(dir, "spoof.jpg")
		if err := os.WriteFile(realShot, []byte("ok"), 0o600); err != nil {
			t.Fatalf("write realShot: %v", err)
		}
		if err := os.WriteFile(spoofShot, []byte("bad"), 0o600); err != nil {
			t.Fatalf("write spoofShot: %v", err)
		}
		srv := startFakePortalDBusServer(t, "file://"+realShot)
		srv.replySender = ":1.5"
		srv.spoofSender = ":1.999"
		srv.spoofURI = "file://" + spoofShot

		gotPath, err := capturePortalScreenshotDBus(context.Background(), "unix:path="+srv.sockPath)
		if err != nil {
			t.Fatalf("capturePortalScreenshotDBus failed: %v", err)
		}
		if gotPath != realShot {
			t.Fatalf("gotPath = %q, want %q (must ignore spoofed sender)", gotPath, realShot)
		}
	})
}

type xpropFallbackRunner struct {
	mu       sync.Mutex
	calls    [][]string
	title    string
	classErr error
	wid      string
	widErr   error
	xpropOut string
	xpropErr error
}

func (r *xpropFallbackRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, append([]string{name}, args...))
	if name == "xdotool" {
		if len(args) == 1 && args[0] == "getactivewindow" {
			return []byte(r.wid + "\n"), r.widErr
		}
		if len(args) >= 2 && args[0] == "getactivewindow" {
			switch args[1] {
			case "getwindowname":
				return []byte(r.title + "\n"), nil
			case "getwindowclassname":
				return nil, r.classErr
			}
		}
	}
	if name == "xprop" {
		return []byte(r.xpropOut), r.xpropErr
	}
	return nil, nil
}

func TestXdotoolXpropFallbackAndSwayXWaylandClass(t *testing.T) {
	t.Run("old xdotool falls back to xprop and blocks polkit", func(t *testing.T) {
		runner := &xpropFallbackRunner{
			title:    "Authenticate",
			classErr: errors.New("xdotool: Unknown command: getwindowclassname"),
			wid:      "41943045",
			xpropOut: `WM_CLASS(STRING) = "polkit-gnome-authentication-agent-1", "Polkit-gnome-authentication-agent-1"` + "\n",
		}
		h := New(Config{DataDir: t.TempDir(), Runner: runner})
		h.SetTools(ToolSet{DisplayServer: DisplayX11, InputTool: "xdotool", WindowTool: "xdotool"})

		_, err := h.ExecuteAction(context.Background(), protocol.ActionCommand{
			ID:   "polkit-type",
			Kind: protocol.ActionTypeText,
			Args: map[string]any{"text": "secret"},
		})
		if err == nil || !strings.Contains(err.Error(), "denylisted") || !strings.Contains(err.Error(), "polkit") {
			t.Fatalf("expected polkit denylist block via xprop fallback, got %v", err)
		}
	})

	t.Run("old xdotool falls back to xprop and allows safe app", func(t *testing.T) {
		runner := &xpropFallbackRunner{
			title:    "Docs",
			classErr: errors.New("xdotool: Unknown command: getwindowclassname"),
			wid:      "41943046",
			xpropOut: `WM_CLASS(STRING) = "Navigator", "firefox"` + "\n",
		}
		h := New(Config{DataDir: t.TempDir(), Runner: runner})
		h.SetTools(ToolSet{DisplayServer: DisplayX11, InputTool: "xdotool", WindowTool: "xdotool"})

		if _, err := h.ExecuteAction(context.Background(), protocol.ActionCommand{
			ID:   "safe-key",
			Kind: protocol.ActionPressKey,
			Args: map[string]any{"key": "Return"},
		}); err != nil {
			t.Fatalf("expected safe app via xprop fallback to succeed, got %v", err)
		}
	})

	t.Run("old xdotool with failing xprop fails closed even when title succeeds", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			xpropOut string
			xpropErr error
		}{
			{"xprop error", "", errors.New("xprop not found")},
			{"WM_CLASS not found", "WM_CLASS:  not found.\n", nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				runner := &xpropFallbackRunner{
					title:    "Authenticate",
					classErr: errors.New("xdotool: Unknown command: getwindowclassname"),
					wid:      "41943047",
					xpropOut: tc.xpropOut,
					xpropErr: tc.xpropErr,
				}
				h := New(Config{DataDir: t.TempDir(), Runner: runner})
				h.SetTools(ToolSet{DisplayServer: DisplayX11, InputTool: "xdotool", WindowTool: "xdotool"})

				_, err := h.ExecuteAction(context.Background(), protocol.ActionCommand{
					ID:   "fail-closed-xprop",
					Kind: protocol.ActionTypeText,
					Args: map[string]any{"text": "secret"},
				})
				if err == nil || !strings.Contains(err.Error(), "cannot verify focused window") {
					t.Fatalf("expected fail-closed error when xprop fallback fails, got %v", err)
				}
				runner.mu.Lock()
				for _, c := range runner.calls {
					if len(c) >= 2 && c[0] == "xdotool" && c[1] == "type" {
						runner.mu.Unlock()
						t.Fatalf("must not emit xdotool type when class lookup fails: %v", c)
					}
				}
				runner.mu.Unlock()
			})
		}
	})

	t.Run("sway XWayland window_properties.class enforces denylist and allows safe", func(t *testing.T) {
		runner := &errWindowRunner{
			winOut: []byte(`{"nodes":[{"focused":true,"name":"Unlock","app_id":"","window_properties":{"class":"Bitwarden","instance":"bitwarden"}}]}`),
		}
		h := New(Config{DataDir: t.TempDir(), Runner: runner})
		h.SetTools(ToolSet{DisplayServer: DisplayWayland, InputTool: "ydotool", WindowTool: "swaymsg"})

		_, err := h.ExecuteAction(context.Background(), protocol.ActionCommand{
			ID:   "sway-xwayland-deny",
			Kind: protocol.ActionTypeText,
			Args: map[string]any{"text": "secret"},
		})
		if err == nil || !strings.Contains(err.Error(), "denylisted") {
			t.Fatalf("expected Sway XWayland Bitwarden block, got %v", err)
		}

		runner.winOut = []byte(`{"nodes":[{"focused":true,"name":"Editor","app_id":"","window_properties":{"class":"Code","instance":"code"}}]}`)
		if _, err := h.ExecuteAction(context.Background(), protocol.ActionCommand{
			ID:   "sway-xwayland-ok",
			Kind: protocol.ActionPressKey,
			Args: map[string]any{"key": "Return"},
		}); err != nil {
			t.Fatalf("expected Sway XWayland safe window to succeed, got %v", err)
		}
	})
}

func TestOpenAppAndOpenURLAllowedOnUnknownWindowAndObservationWaitForChange(t *testing.T) {
	t.Run("open_app and open_url succeed on empty desktop while input actions still fail closed", func(t *testing.T) {
		runner := &errWindowRunner{winErr: errors.New("XGetInputFocus failed")}
		h := New(Config{DataDir: t.TempDir(), Runner: runner})
		h.SetTools(ToolSet{DisplayServer: DisplayX11, InputTool: "xdotool", WindowTool: "xdotool"})

		if _, err := h.ExecuteAction(context.Background(), protocol.ActionCommand{
			ID:   "oa-empty-desk",
			Kind: protocol.ActionOpenApp,
			Args: map[string]any{"app_name": "org.mozilla.firefox.desktop"},
		}); err != nil {
			t.Fatalf("open_app should succeed on empty desktop: %v", err)
		}
		if _, err := h.ExecuteAction(context.Background(), protocol.ActionCommand{
			ID:   "url-empty-desk",
			Kind: protocol.ActionOpenURL,
			Args: map[string]any{"url": "https://example.com"},
		}); err != nil {
			t.Fatalf("open_url should succeed on empty desktop: %v", err)
		}
		// Denylisted app name and unsafe URL remain rejected.
		if _, err := h.ExecuteAction(context.Background(), protocol.ActionCommand{
			ID:   "oa-deny",
			Kind: protocol.ActionOpenApp,
			Args: map[string]any{"app_name": "bitwarden.desktop"},
		}); err == nil {
			t.Fatal("open_app must still reject denylisted app names on empty desktop")
		}
		if _, err := h.ExecuteAction(context.Background(), protocol.ActionCommand{
			ID:   "url-deny",
			Kind: protocol.ActionOpenURL,
			Args: map[string]any{"url": "file:///etc/passwd"},
		}); err == nil {
			t.Fatal("open_url must still reject non-http(s) URLs on empty desktop")
		}
		// Input injection remains fail-closed.
		if _, err := h.ExecuteAction(context.Background(), protocol.ActionCommand{
			ID:   "type-empty-desk",
			Kind: protocol.ActionTypeText,
			Args: map[string]any{"text": "hello"},
		}); err == nil || !strings.Contains(err.Error(), "cannot verify focused window") {
			t.Fatalf("type_text must still fail closed on empty desktop, got %v", err)
		}
	})

	t.Run("observation-only wait_for_change succeeds when window lookup fails", func(t *testing.T) {
		runner := &errWindowRunner{winErr: errors.New("no active window")}
		h := New(Config{DataDir: t.TempDir(), Runner: runner})
		h.SetTools(ToolSet{DisplayServer: DisplayWayland, InputTool: "ydotool", WindowTool: ""})

		baseImg := makeSolidRGBA(200, 200, color.RGBA{20, 40, 60, 255})
		changedImg := paintPatchRGBA(baseImg, 70, 70, 130, 130, color.RGBA{240, 220, 30, 255})
		var sample atomic.Int32
		h.mu.Lock()
		h.waitPollInterval = 5 * time.Millisecond
		h.frameCapturer = func(_ context.Context) (image.Image, error) {
			if sample.Add(1) == 1 {
				return baseImg, nil
			}
			return changedImg, nil
		}
		h.mu.Unlock()

		ack, err := h.ExecuteActionAck(context.Background(), protocol.ActionCommand{
			ID:   "wfc-observe",
			Kind: protocol.ActionWaitForChange,
			Args: map[string]any{"x": 500, "y": 500, "radius": 40, "timeout_ms": 1000},
		})
		if err != nil || !ack.OK {
			t.Fatalf("observation-only wait_for_change failed on unknown window: ack=%+v err=%v", ack, err)
		}
		if sample.Load() < 2 {
			t.Fatalf("expected >=2 captures, got %d", sample.Load())
		}
	})

	t.Run("observation-only wait_for_change still blocks known denylisted window", func(t *testing.T) {
		runner := &fakeRunner{activeApp: "Firefox", activeTitle: "Docs"}
		h := New(Config{DataDir: t.TempDir(), Runner: runner})
		h.SetTools(ToolSet{DisplayServer: DisplayX11, InputTool: "xdotool", WindowTool: "xdotool"})

		baseImg := makeSolidRGBA(200, 200, color.RGBA{20, 40, 60, 255})
		changedImg := paintPatchRGBA(baseImg, 70, 70, 130, 130, color.RGBA{240, 220, 30, 255})
		var sample atomic.Int32
		h.mu.Lock()
		h.waitPollInterval = 5 * time.Millisecond
		h.frameCapturer = func(_ context.Context) (image.Image, error) {
			if sample.Add(1) == 1 {
				return baseImg, nil
			}
			runner.mu.Lock()
			runner.activeApp = "Bitwarden"
			runner.activeTitle = "Vault"
			runner.mu.Unlock()
			return changedImg, nil
		}
		h.mu.Unlock()

		_, err := h.ExecuteActionAck(context.Background(), protocol.ActionCommand{
			ID:   "wfc-observe-deny",
			Kind: protocol.ActionWaitForChange,
			Args: map[string]any{"x": 500, "y": 500, "radius": 40, "timeout_ms": 1000},
		})
		if err == nil || !strings.Contains(err.Error(), "denylisted") {
			t.Fatalf("expected denylist block on observation-only wait_for_change, got %v", err)
		}
	})
}

func TestPortalScreenshotFileURIValidationAndSafeCleanup(t *testing.T) {
	t.Run("rejects non-local file host without deleting file", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "keep.jpg")
		if err := os.WriteFile(target, makeTestJPEG(t, 64, 64, color.RGBA{1, 2, 3, 255}, color.RGBA{4, 5, 6, 255}), 0o600); err != nil {
			t.Fatalf("write target: %v", err)
		}
		srv := startFakePortalDBusServer(t, "file://evil.example"+target)
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+srv.sockPath)
		t.Setenv("XDG_CURRENT_DESKTOP", "GNOME")

		h := New(Config{DataDir: t.TempDir()})
		h.SetTools(ToolSet{DisplayServer: DisplayWayland, CaptureTool: "gdbus"})
		if _, _, _, err := h.CaptureScreen(context.Background()); err == nil || !strings.Contains(err.Error(), "non-local") {
			t.Fatalf("expected non-local host error, got %v", err)
		}
		if _, err := os.Stat(target); err != nil {
			t.Fatalf("target file must not be deleted on non-local host rejection: %v", err)
		}
	})

	t.Run("rejects invalid URI without regex fallback", func(t *testing.T) {
		srv := startFakePortalDBusServer(t, "file:///tmp/bad%ZZescape.jpg")
		if _, err := capturePortalScreenshotDBus(context.Background(), "unix:path="+srv.sockPath); err == nil ||
			!strings.Contains(err.Error(), "invalid uri") {
			t.Fatalf("expected invalid uri error, got %v", err)
		}
	})

	t.Run("rejects symlink without deleting symlink or target", func(t *testing.T) {
		dir := t.TempDir()
		realFile := filepath.Join(dir, "precious.jpg")
		if err := os.WriteFile(realFile, makeTestJPEG(t, 64, 64, color.RGBA{1, 2, 3, 255}, color.RGBA{4, 5, 6, 255}), 0o600); err != nil {
			t.Fatalf("write realFile: %v", err)
		}
		linkPath := filepath.Join(dir, "link.jpg")
		if err := os.Symlink(realFile, linkPath); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		srv := startFakePortalDBusServer(t, "file://"+linkPath)
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+srv.sockPath)
		t.Setenv("XDG_CURRENT_DESKTOP", "GNOME")

		h := New(Config{DataDir: t.TempDir()})
		h.SetTools(ToolSet{DisplayServer: DisplayWayland, CaptureTool: "gdbus"})
		if _, _, _, err := h.CaptureScreen(context.Background()); err == nil ||
			!strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("expected symlink rejection, got %v", err)
		}
		if _, err := os.Lstat(linkPath); err != nil {
			t.Fatalf("symlink must not be deleted: %v", err)
		}
		if _, err := os.Stat(realFile); err != nil {
			t.Fatalf("symlink target must not be deleted: %v", err)
		}
	})

	t.Run("non-image file fails NormalizeFrame and is NOT deleted", func(t *testing.T) {
		dir := t.TempDir()
		nonImage := filepath.Join(dir, "notes.txt")
		if err := os.WriteFile(nonImage, []byte("important user data, not a jpeg"), 0o600); err != nil {
			t.Fatalf("write nonImage: %v", err)
		}
		srv := startFakePortalDBusServer(t, "file://"+nonImage)
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+srv.sockPath)
		t.Setenv("XDG_CURRENT_DESKTOP", "GNOME")

		h := New(Config{DataDir: t.TempDir()})
		h.SetTools(ToolSet{DisplayServer: DisplayWayland, CaptureTool: "gdbus"})
		if _, _, _, err := h.CaptureScreen(context.Background()); err == nil {
			t.Fatal("expected NormalizeFrame error for non-image file")
		}
		got, err := os.ReadFile(nonImage)
		if err != nil {
			t.Fatalf("non-image file was unexpectedly deleted: %v", err)
		}
		if string(got) != "important user data, not a jpeg" {
			t.Fatalf("non-image file contents altered: %q", string(got))
		}
	})

	t.Run("file://localhost valid image succeeds and cleans up", func(t *testing.T) {
		dir := t.TempDir()
		shotFile := filepath.Join(dir, "localhost-shot.jpg")
		if err := os.WriteFile(shotFile, makeTestJPEG(t, 128, 72, color.RGBA{10, 20, 30, 255}, color.RGBA{40, 50, 60, 255}), 0o600); err != nil {
			t.Fatalf("write shotFile: %v", err)
		}
		srv := startFakePortalDBusServer(t, "file://localhost"+shotFile)
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+srv.sockPath)
		t.Setenv("XDG_CURRENT_DESKTOP", "GNOME")

		h := New(Config{DataDir: t.TempDir()})
		h.SetTools(ToolSet{DisplayServer: DisplayWayland, CaptureTool: "gdbus"})
		jpg, w, hgt, err := h.CaptureScreen(context.Background())
		if err != nil || len(jpg) == 0 || w != 128 || hgt != 72 {
			t.Fatalf("CaptureScreen(file://localhost) = (len=%d, %dx%d, err=%v)", len(jpg), w, hgt, err)
		}
		if _, err := os.Stat(shotFile); !os.IsNotExist(err) {
			t.Fatalf("expected valid screenshot %s to be removed after NormalizeFrame, statErr=%v", shotFile, err)
		}
	})
}

func TestCapturePortalScreenshotRealDBusDaemon(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("real dbus-daemon test only runs on Linux")
	}
	dbusBin, err := exec.LookPath("dbus-daemon")
	if err != nil {
		t.Skip("dbus-daemon not installed")
	}

	// Start an isolated ephemeral D-Bus session daemon.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, dbusBin, "--session", "--nofork", "--nopidfile", "--print-address=1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start dbus-daemon: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	addrLine, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("read dbus-daemon address: %v", err)
	}
	busAddr := strings.TrimSpace(addrLine)
	sockAddr, err := resolveDBusSessionUnixAddr(busAddr, os.Getenv)
	if err != nil {
		t.Fatalf("resolveDBusSessionUnixAddr(%q): %v", busAddr, err)
	}

	// Connect a mock xdg-desktop-portal service peer to the REAL dbus-daemon,
	// own org.freedesktop.portal.Desktop, and unicast Request.Response strictly
	// to the Screenshot caller's unique sender name.
	shotFile := filepath.Join(t.TempDir(), "real-daemon-shot.jpg")
	if err := os.WriteFile(shotFile, []byte("jpeg"), 0o600); err != nil {
		t.Fatalf("write shot file: %v", err)
	}

	portalConn, err := net.Dial("unix", sockAddr)
	if err != nil {
		t.Fatalf("portal peer dial: %v", err)
	}
	defer func() { _ = portalConn.Close() }()
	portalBR := bufio.NewReader(portalConn)
	if err := dbusAuthExternal(portalConn, portalBR); err != nil {
		t.Fatalf("portal peer auth: %v", err)
	}
	if _, err := portalConn.Write(dbusMarshalMethodCall(
		1, "org.freedesktop.DBus", "/org/freedesktop/DBus", "org.freedesktop.DBus", "Hello", "", nil,
	)); err != nil {
		t.Fatalf("portal Hello: %v", err)
	}
	if _, err := dbusReadReply(portalBR, 1, nil); err != nil {
		t.Fatalf("portal Hello reply: %v", err)
	}
	// RequestName("org.freedesktop.portal.Desktop", 0)
	var reqNameBody bytes.Buffer
	dbusWriteString(&reqNameBody, "org.freedesktop.portal.Desktop")
	dbusPadBuf(&reqNameBody, 4)
	reqNameBody.Write([]byte{0, 0, 0, 0})
	if _, err := portalConn.Write(dbusMarshalMethodCall(
		2, "org.freedesktop.DBus", "/org/freedesktop/DBus", "org.freedesktop.DBus", "RequestName", "su", reqNameBody.Bytes(),
	)); err != nil {
		t.Fatalf("portal RequestName: %v", err)
	}
	if _, err := dbusReadReply(portalBR, 2, nil); err != nil {
		t.Fatalf("portal RequestName reply: %v", err)
	}

	portalDone := make(chan error, 1)
	go func() {
		for {
			msg, rerr := dbusReadMessage(portalBR)
			if rerr != nil {
				portalDone <- rerr
				return
			}
			if msg.msgType == dbusMsgTypeMethodCall &&
				msg.iface == "org.freedesktop.portal.Screenshot" &&
				msg.member == "Screenshot" {
				if msg.sender == "" {
					portalDone <- errors.New("real dbus-daemon did not populate SENDER")
					return
				}
				_, off, decErr := dbusDecodeString(msg.body, 0, msg.byteOrder)
				if decErr != nil {
					portalDone <- decErr
					return
				}
				tok := extractHandleTokenFromScreenshotBody(msg.body, off, msg.byteOrder)
				senderSan := strings.ReplaceAll(strings.TrimPrefix(msg.sender, ":"), ".", "_")
				reqPath := "/org/freedesktop/portal/desktop/request/" + senderSan + "/" + tok

				reply := dbusMarshalServerReply(10, msg.serial, msg.sender, "o", dbusEncodeStringBody(reqPath))
				if _, werr := portalConn.Write(reply); werr != nil {
					portalDone <- werr
					return
				}
				// Unicast Request.Response strictly to msg.sender (exactly like xdg-desktop-portal).
				sig := dbusMarshalPortalResponseSignal(11, reqPath, msg.sender, 0, "file://"+shotFile)
				if _, werr := portalConn.Write(sig); werr != nil {
					portalDone <- werr
					return
				}
				portalDone <- nil
				return
			}
		}
	}()

	gotPath, err := capturePortalScreenshotDBus(ctx, busAddr)
	if err != nil {
		t.Fatalf("capturePortalScreenshotDBus against real dbus-daemon failed: %v", err)
	}
	if gotPath != shotFile {
		t.Fatalf("gotPath = %q, want %q", gotPath, shotFile)
	}
	if perr := <-portalDone; perr != nil {
		t.Fatalf("portal peer error: %v", perr)
	}
}
