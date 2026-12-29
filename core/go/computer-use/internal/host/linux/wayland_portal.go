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
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	portalPersistModeExplicit = 2 // XDG portal persist_mode=2 (persist until explicitly revoked)
	portalRestoreTokenFile    = "portal_restore_token"
	linuxMaxAXControls        = 32
)

// LinuxControl represents one sanitized, non-password AT-SPI2 UI control.
type LinuxControl struct {
	ID         int    `json:"id"`
	Role       string `json:"role"`
	Label      string `json:"label"`
	X          int    `json:"x"`
	Y          int    `json:"y"`
	Layer      string `json:"layer,omitempty"`
	DialogText string `json:"dialog_text,omitempty"`
}

// PortalSessionInfo holds the negotiated Wayland XDG combined
// RemoteDesktop + ScreenCast portal session handle, restore token, and PipeWire node ID.
type PortalSessionInfo struct {
	SessionHandle string
	RestoreToken  string
	PipeWireNode  uint32
}

// PortalRestoreTokenStore persists XDG portal persist_mode=2 restore tokens
// with 0600 permissions inside the host data directory.
type PortalRestoreTokenStore struct {
	path string
}

// NewPortalRestoreTokenStore returns a restore-token store rooted in dataDir.
func NewPortalRestoreTokenStore(dataDir string) *PortalRestoreTokenStore {
	if strings.TrimSpace(dataDir) == "" {
		return &PortalRestoreTokenStore{}
	}
	return &PortalRestoreTokenStore{path: filepath.Join(dataDir, portalRestoreTokenFile)}
}

// Load returns the saved restore token, or "" if none exists.
func (s *PortalRestoreTokenStore) Load() string {
	if s == nil || s.path == "" {
		return ""
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// Save writes token atomically with mode 0600.
func (s *PortalRestoreTokenStore) Save(token string) error {
	if s == nil || s.path == "" {
		return nil
	}
	clean := strings.TrimSpace(token)
	if clean == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(s.path, []byte(clean+"\n"), 0o600)
}

var (
	portalSessionHandleRe = regexp.MustCompile(`/org/freedesktop/portal/desktop/session/[^\s'",<>)}]+`)
	portalRestoreTokenRe  = regexp.MustCompile(`'restore_token':\s*<\s*'([^']+)'\s*>`)
	portalPipeWireNodeRe  = regexp.MustCompile(`'streams':\s*<\s*\[\s*\(\s*(?:uint32\s+)?(\d+)`)
)

func randomPortalToken() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return "computer_use_" + hex.EncodeToString(b)
}

// StartCombinedWaylandPortal negotiates a combined Wayland XDG
// RemoteDesktop + ScreenCast portal session with persist_mode=2 and
// automatic restore_token persistence so users approve permission once.
func StartCombinedWaylandPortal(
	ctx context.Context,
	runner CommandRunner,
	tokenStore *PortalRestoreTokenStore,
) (*PortalSessionInfo, error) {
	if runner == nil {
		return nil, errors.New("nil CommandRunner")
	}
	existingToken := ""
	if tokenStore != nil {
		existingToken = tokenStore.Load()
	}

	// 1. RemoteDesktop.CreateSession
	sessTok := randomPortalToken()
	createOpts := fmt.Sprintf("{'handle_token': <'%s'>, 'session_handle_token': <'%s'>}", randomPortalToken(), sessTok)
	out, err := runner.Run(ctx, "gdbus", "call", "--session",
		"--dest", "org.freedesktop.portal.Desktop",
		"--object-path", "/org/freedesktop/portal/desktop",
		"--method", "org.freedesktop.portal.RemoteDesktop.CreateSession",
		createOpts)
	if err != nil {
		return nil, fmt.Errorf("RemoteDesktop.CreateSession: %w", err)
	}
	sessHandle := portalSessionHandleRe.FindString(string(out))
	if sessHandle == "" {
		if reqPath := portalObjectPathRe.FindString(string(out)); reqPath != "" {
			monCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			monOut, _ := runner.Run(monCtx, "gdbus", "monitor", "--session",
				"--dest", "org.freedesktop.portal.Desktop",
				"--object-path", reqPath)
			cancel()
			sessHandle = portalSessionHandleRe.FindString(string(monOut))
		}
	}
	if sessHandle == "" {
		return nil, fmt.Errorf(
			"RemoteDesktop.CreateSession returned no session handle: %s",
			strings.TrimSpace(string(out)),
		)
	}

	// 2. RemoteDesktop.SelectDevices (keyboard+pointer = 3, persist_mode = 2).
	devOpts := fmt.Sprintf("{'handle_token': <'%s'>, 'types': <uint32 3>, 'persist_mode': <uint32 %d>",
		randomPortalToken(), portalPersistModeExplicit)
	if existingToken != "" {
		devOpts += fmt.Sprintf(", 'restore_token': <'%s'>", existingToken)
	}
	devOpts += "}"
	if _, err := runner.Run(ctx, "gdbus", "call", "--session",
		"--dest", "org.freedesktop.portal.Desktop",
		"--object-path", "/org/freedesktop/portal/desktop",
		"--method", "org.freedesktop.portal.RemoteDesktop.SelectDevices",
		sessHandle, devOpts); err != nil {
		return nil, fmt.Errorf("RemoteDesktop.SelectDevices: %w", err)
	}

	// 3. ScreenCast.SelectSources (monitor = 1, persist_mode = 2).
	srcOpts := fmt.Sprintf("{'handle_token': <'%s'>, 'types': <uint32 1>, 'persist_mode': <uint32 %d>",
		randomPortalToken(), portalPersistModeExplicit)
	if existingToken != "" {
		srcOpts += fmt.Sprintf(", 'restore_token': <'%s'>", existingToken)
	}
	srcOpts += "}"
	if _, err := runner.Run(ctx, "gdbus", "call", "--session",
		"--dest", "org.freedesktop.portal.Desktop",
		"--object-path", "/org/freedesktop/portal/desktop",
		"--method", "org.freedesktop.portal.ScreenCast.SelectSources",
		sessHandle, srcOpts); err != nil {
		return nil, fmt.Errorf("ScreenCast.SelectSources: %w", err)
	}

	// 4. RemoteDesktop.Start -> extract persist_mode=2 restore_token + PipeWire stream node.
	startOpts := fmt.Sprintf("{'handle_token': <'%s'>}", randomPortalToken())
	startOut, err := runner.Run(ctx, "gdbus", "call", "--session",
		"--dest", "org.freedesktop.portal.Desktop",
		"--object-path", "/org/freedesktop/portal/desktop",
		"--method", "org.freedesktop.portal.RemoteDesktop.Start",
		sessHandle, "", startOpts)
	if err != nil {
		return nil, fmt.Errorf("RemoteDesktop.Start: %w", err)
	}
	respText := string(startOut)
	if !portalRestoreTokenRe.MatchString(respText) && !portalPipeWireNodeRe.MatchString(respText) {
		if reqPath := portalObjectPathRe.FindString(respText); reqPath != "" {
			monCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			monOut, _ := runner.Run(monCtx, "gdbus", "monitor", "--session",
				"--dest", "org.freedesktop.portal.Desktop",
				"--object-path", reqPath)
			cancel()
			respText += "\n" + string(monOut)
		}
	}

	info := &PortalSessionInfo{
		SessionHandle: sessHandle,
		RestoreToken:  existingToken,
	}
	if m := portalRestoreTokenRe.FindStringSubmatch(respText); len(m) == 2 && m[1] != "" {
		info.RestoreToken = m[1]
		if tokenStore != nil {
			_ = tokenStore.Save(info.RestoreToken)
		}
	}
	if m := portalPipeWireNodeRe.FindStringSubmatch(respText); len(m) == 2 {
		if nid, parseErr := strconv.ParseUint(m[1], 10, 32); parseErr == nil {
			info.PipeWireNode = uint32(nid)
		}
	}
	return info, nil
}

// isKDEDesktop reports whether XDG_CURRENT_DESKTOP indicates KDE Plasma.
func isKDEDesktop(getenv func(string) string) bool {
	if getenv == nil {
		getenv = os.Getenv
	}
	d := strings.ToLower(strings.TrimSpace(getenv("XDG_CURRENT_DESKTOP")))
	return strings.Contains(d, "kde") || strings.Contains(d, "plasma")
}

// captureViaKWinScreenShot2 captures the KDE Plasma desktop via
// org.kde.KWin.ScreenShot2 (falling back cleanly if KWin is not active).
func (h *Host) captureViaKWinScreenShot2(ctx context.Context, outPath string) error {
	// CaptureWorkspace writes a screenshot via KWin's ScreenShot2 D-Bus interface
	// when running under KDE Plasma on Wayland/X11.
	out, err := h.runner.Run(ctx, "gdbus", "call", "--session",
		"--dest", "org.kde.KWin",
		"--object-path", "/org/kde/KWin/ScreenShot2",
		"--method", "org.kde.KWin.ScreenShot2.CaptureWorkspace",
		"{'include-cursor': <false>, 'native-resolution': <true>}",
		outPath)
	if err != nil {
		return fmt.Errorf("KWin.ScreenShot2: %w", err)
	}
	if _, statErr := os.Stat(outPath); statErr == nil {
		return nil
	}
	if p, ok := extractPortalFilePath(string(out)); ok {
		raw, readErr := os.ReadFile(p)
		if readErr == nil && len(raw) > 0 {
			_ = os.Remove(p)
			return os.WriteFile(outPath, raw, 0o600)
		}
	}
	return errors.New("KWin.ScreenShot2 did not produce a screenshot file")
}

// ParseATSPIControlsLines parses sanitized tab-separated AT-SPI2 lines
// ("role\tlabel\tx\ty\tw\th\tlayer") into normalized 0..1000 LinuxControls,
// strictly skipping password inputs and capping at 32 items.
func ParseATSPIControlsLines(raw string, screenW, screenH int) []LinuxControl {
	if screenW <= 0 || screenH <= 0 {
		return nil
	}
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	out := make([]LinuxControl, 0, linuxMaxAXControls)
	for _, line := range lines {
		if len(out) >= linuxMaxAXControls {
			break
		}
		fields := strings.Split(line, "\t")
		if len(fields) < 6 {
			continue
		}
		role := strings.TrimSpace(fields[0])
		lowRole := strings.ToLower(role)
		if lowRole == "" || strings.Contains(lowRole, "password") {
			continue
		}
		label := strings.Join(strings.Fields(strings.TrimSpace(fields[1])), " ")
		if label == "" {
			continue
		}
		if len(label) > 64 {
			label = label[:64]
		}
		x, errX := strconv.Atoi(strings.TrimSpace(fields[2]))
		y, errY := strconv.Atoi(strings.TrimSpace(fields[3]))
		w, errW := strconv.Atoi(strings.TrimSpace(fields[4]))
		h, errH := strconv.Atoi(strings.TrimSpace(fields[5]))
		if errX != nil || errY != nil || errW != nil || errH != nil || w <= 0 || h <= 0 {
			continue
		}
		cx := x + w/2
		cy := y + h/2
		nx := int(float64(cx)*1000.0/float64(screenW) + 0.5)
		ny := int(float64(cy)*1000.0/float64(screenH) + 0.5)
		if nx < 0 || nx > 1000 || ny < 0 || ny > 1000 {
			continue
		}
		layer := ""
		if len(fields) >= 7 {
			layer = strings.TrimSpace(fields[6])
		}
		out = append(out, LinuxControl{
			ID:    len(out) + 1,
			Role:  role,
			Label: label,
			X:     nx,
			Y:     ny,
			Layer: layer,
		})
	}
	return out
}
