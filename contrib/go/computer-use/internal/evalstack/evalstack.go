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

// Package evalstack owns the isolated evaluation stack lifecycle: temp
// workspace, SQLite store, server.Hub, loopback HTTP server, optional
// WebSocket proxy, ephemeral headless Chrome CDP host, pairing, session start,
// and clean reverse-order teardown.
package evalstack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/host/cdp"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/server"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/store"
)

const (
	defaultDBName      = "eval.db"
	defaultHostName    = "eval-cdp"
	defaultWidth       = 1280
	defaultHeight      = 826
	defaultPairTimeout = 15 * time.Second
)

// Config configures an isolated evaluation stack started via Start.
type Config struct {
	// TempDir is the workspace directory for the SQLite DB (and optional
	// recordings). When empty, Start creates a temp dir and Close removes it;
	// when non-empty (e.g. t.TempDir()), the caller owns directory cleanup.
	TempDir string

	// DBName is the SQLite filename inside TempDir (default "eval.db").
	DBName string

	// RecordingsDir enables Flight Recorder output at this explicit path.
	RecordingsDir string

	// AutoRecordings puts Flight Recorder output under <TempDir>/recordings
	// when RecordingsDir is empty.
	AutoRecordings bool

	// SettingsPatch is optionally applied to the store before server.NewHub.
	SettingsPatch map[string]any

	// SkipHost starts only Store, Hub, and HubURL without launching Chrome CDP.
	SkipHost bool

	// Chrome CDP host settings (ignored when SkipHost is true).
	HostName      string
	Width         int
	Height        int
	FrameInterval time.Duration

	// HostContext is the parent context for cdp.Host.PairAndRun. Defaults to
	// ctx when nil; pass context.Background() when Start uses a shorter boot
	// timeout than the stack's lifetime.
	HostContext context.Context

	// PairTimeout caps how long Start waits for host pairing (default 15s).
	PairTimeout time.Duration

	// WaitInitialFrame also waits for Hub.Mailbox().Latest() != nil.
	WaitInitialFrame bool

	// StartSession calls Hub.StartSession(ctx, false) and populates SessionRecDir.
	StartSession bool

	// WrapHub optionally puts a custom HTTP/WebSocket proxy handler between
	// the Hub HTTP server and the CDP host. Mutually exclusive with ActionProxy.
	WrapHub func(hubURL string, hubHandler http.Handler) http.Handler

	// ActionProxy enables the built-in simulated-macOS InputInjector latency,
	// frame_meta, and telemetry proxy between Hub and CDP host.
	// Mutually exclusive with WrapHub.
	ActionProxy *ActionProxyConfig
}

// Stack owns the resources for one isolated evaluation run.
type Stack struct {
	TempDir       string
	Store         *store.Store
	Settings      protocol.Settings
	Hub           *server.Hub
	HubURL        string
	ProxyURL      string
	Host          *cdp.Host
	SessionRecDir string

	ownsTempDir bool
	hubSrv      *httptest.Server
	proxySrv    *httptest.Server
	actionProxy *actionProxy
	hostCancel  context.CancelFunc
	hostDone    chan error
	closeOnce   sync.Once
}

// Start bootstraps an isolated SQLite store, server.Hub, loopback HTTP server,
// optional WebSocket proxy, and optional headless Chrome CDP host, waiting for
// host pairing (and optional initial frame / live session start). Any partial
// initialization failure automatically cleans up all allocated resources.
func Start(ctx context.Context, cfg Config) (*Stack, error) {
	if cfg.WrapHub != nil && cfg.ActionProxy != nil {
		return nil, errors.New("evalstack: WrapHub and ActionProxy are mutually exclusive")
	}

	s := &Stack{}
	fail := func(err error) (*Stack, error) {
		s.Close()
		return nil, err
	}

	tempDir := cfg.TempDir
	if tempDir == "" {
		dir, err := os.MkdirTemp("", "adk-cu-eval-*")
		if err != nil {
			return nil, fmt.Errorf("evalstack: mkdirtemp: %w", err)
		}
		tempDir = dir
		s.ownsTempDir = true
	}
	s.TempDir = tempDir

	dbName := cfg.DBName
	if dbName == "" {
		dbName = defaultDBName
	}
	st, err := store.Open(filepath.Join(tempDir, dbName))
	if err != nil {
		return fail(fmt.Errorf("evalstack: store.Open: %w", err))
	}
	s.Store = st

	if len(cfg.SettingsPatch) > 0 {
		settings, err := st.UpdateSettings(cfg.SettingsPatch)
		if err != nil {
			return fail(fmt.Errorf("evalstack: UpdateSettings: %w", err))
		}
		s.Settings = settings
	} else {
		settings, err := st.GetSettings()
		if err != nil {
			return fail(fmt.Errorf("evalstack: GetSettings: %w", err))
		}
		s.Settings = settings
	}

	recDir := cfg.RecordingsDir
	if recDir == "" && cfg.AutoRecordings {
		recDir = filepath.Join(tempDir, "recordings")
	}

	hub, err := server.NewHub(server.HubConfig{
		Store:         st,
		RecordingsDir: recDir,
	})
	if err != nil {
		return fail(fmt.Errorf("evalstack: server.NewHub: %w", err))
	}
	s.Hub = hub

	s.hubSrv = httptest.NewServer(hub.Handler())
	s.HubURL = s.hubSrv.URL

	width := cfg.Width
	if width <= 0 {
		width = defaultWidth
	}
	height := cfg.Height
	if height <= 0 {
		height = defaultHeight
	}

	cdpServerURL := s.HubURL
	if cfg.WrapHub != nil {
		s.proxySrv = httptest.NewServer(cfg.WrapHub(s.HubURL, hub.Handler()))
		s.ProxyURL = s.proxySrv.URL
		cdpServerURL = s.ProxyURL
	} else if cfg.ActionProxy != nil {
		ap, err := newActionProxy(s.HubURL, st, hub, width, height, *cfg.ActionProxy)
		if err != nil {
			return fail(fmt.Errorf("evalstack: newActionProxy: %w", err))
		}
		s.actionProxy = ap
		s.proxySrv = httptest.NewServer(ap)
		s.ProxyURL = s.proxySrv.URL
		cdpServerURL = s.ProxyURL
	}

	if !cfg.SkipHost {
		hostName := cfg.HostName
		if hostName == "" {
			hostName = defaultHostName
		}
		headless := true
		host, err := cdp.Launch(ctx, cdp.Config{
			ServerURL:        cdpServerURL,
			Name:             hostName,
			Width:            width,
			Height:           height,
			Headless:         &headless,
			FrameInterval:    cfg.FrameInterval,
			AutoApproveLocal: true,
		})
		if err != nil {
			return fail(fmt.Errorf("evalstack: cdp.Launch: %w", err))
		}
		s.Host = host
		if s.actionProxy != nil {
			s.actionProxy.attachHost(host)
		}

		parentHostCtx := cfg.HostContext
		if parentHostCtx == nil {
			parentHostCtx = ctx
		}
		hostCtx, hostCancel := context.WithCancel(parentHostCtx)
		s.hostCancel = hostCancel
		s.hostDone = make(chan error, 1)
		go func() { s.hostDone <- host.PairAndRun(hostCtx) }()

		pairTimeout := cfg.PairTimeout
		if pairTimeout <= 0 {
			pairTimeout = defaultPairTimeout
		}
		ready := WaitUntil(ctx, pairTimeout, func() bool {
			if !hub.IsConnected() {
				return false
			}
			if cfg.WaitInitialFrame {
				return hub.Mailbox().Latest() != nil
			}
			return true
		})
		if !ready {
			return fail(fmt.Errorf("evalstack: %s CDP host failed to pair within %s", hostName, pairTimeout))
		}
	}

	if cfg.StartSession {
		if err := hub.StartSession(ctx, false); err != nil {
			return fail(fmt.Errorf("evalstack: hub.StartSession: %w", err))
		}
		s.SessionRecDir = FetchRecordingDir(s.HubURL)
	}

	return s, nil
}

// StopAndClose stops the active live session with reason (when non-empty) and
// tears down all stack resources in reverse order. Safe to call multiple times.
func (s *Stack) StopAndClose(reason string) {
	if s == nil {
		return
	}
	if reason != "" && s.Hub != nil {
		s.Hub.StopSession(reason)
	}
	s.Close()
}

// Close releases all host, proxy, HTTP server, Hub, SQLite store, and owned
// temp directory resources in reverse initialization order. Safe to call
// multiple times.
func (s *Stack) Close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		if s.hostCancel != nil {
			s.hostCancel()
		}
		if s.hostDone != nil {
			select {
			case <-s.hostDone:
			case <-time.After(3 * time.Second):
			}
		}
		if s.Host != nil {
			_ = s.Host.Close()
		}
		if s.proxySrv != nil {
			s.proxySrv.Close()
		}
		if s.hubSrv != nil {
			s.hubSrv.Close()
		}
		if s.Hub != nil {
			_ = s.Hub.Close()
		}
		if s.Store != nil {
			_ = s.Store.Close()
		}
		if s.ownsTempDir && s.TempDir != "" {
			_ = os.RemoveAll(s.TempDir)
		}
	})
}

// SendHostControl writes a JSON host control message (e.g. frame_meta or
// ax_controls_snapshot) onto the proxied upstream /host WebSocket. No-op when
// ActionProxy is disabled or no host connection is active.
func (s *Stack) SendHostControl(ctx context.Context, msg map[string]any) {
	if s == nil || s.actionProxy == nil {
		return
	}
	s.actionProxy.sendHostControl(ctx, msg)
}

// NavigateAndSync navigates the stack's CDP host to targetURL and waits for a
// freshly captured frame to land in the Hub mailbox.
func (s *Stack) NavigateAndSync(ctx context.Context, targetURL string) error {
	if s == nil || s.Hub == nil || s.Host == nil {
		return errors.New("evalstack: NavigateAndSync requires an active Hub and CDP host")
	}
	return NavigateAndSyncFrame(ctx, s.Hub, s.Host, targetURL)
}

// PushAndWaitFrame pushes a fresh frame from the stack's CDP host and waits
// until the Hub mailbox observes a higher FrameID.
func (s *Stack) PushAndWaitFrame(ctx context.Context) error {
	if s == nil || s.Hub == nil || s.Host == nil {
		return errors.New("evalstack: PushAndWaitFrame requires an active Hub and CDP host")
	}
	return PushAndWaitFrame(ctx, s.Hub, s.Host)
}

// RefreshRecordingDir queries Hub /api/status for the active recording_dir,
// caches it on SessionRecDir, and returns it.
func (s *Stack) RefreshRecordingDir() string {
	if s == nil || s.HubURL == "" {
		return ""
	}
	s.SessionRecDir = FetchRecordingDir(s.HubURL)
	return s.SessionRecDir
}

// WaitUntil polls check until it returns true, timeout elapses, or ctx is done.
func WaitUntil(ctx context.Context, timeout time.Duration, check func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if check() {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(30 * time.Millisecond):
		}
	}
	return check()
}

// NavigateAndSyncFrame navigates host to targetURL and pushes a fresh frame
// into hub's mailbox.
func NavigateAndSyncFrame(ctx context.Context, hub *server.Hub, host *cdp.Host, targetURL string) error {
	if err := host.Navigate(ctx, targetURL); err != nil {
		return err
	}
	select {
	case <-time.After(250 * time.Millisecond):
	case <-ctx.Done():
		return ctx.Err()
	}
	return PushAndWaitFrame(ctx, hub, host)
}

// PushAndWaitFrame triggers an immediate frame capture on host and waits up to
// 4s for hub.Mailbox() to advance past its previous FrameID.
func PushAndWaitFrame(ctx context.Context, hub *server.Hub, host *cdp.Host) error {
	var prevID int64
	if f := hub.Mailbox().Latest(); f != nil {
		prevID = f.FrameID
	}
	if err := host.PushFrame(ctx); err != nil {
		return err
	}
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if f := hub.Mailbox().Latest(); f != nil && f.FrameID > prevID {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
	return nil
}

// FetchRecordingDir queries <hubURL>/api/status and returns its recording_dir.
func FetchRecordingDir(hubURL string) string {
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(hubURL + "/api/status")
	if err != nil {
		return ""
	}
	defer func() { _ = resp.Body.Close() }()
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return ""
	}
	rd, _ := body["recording_dir"].(string)
	return rd
}

// NormBox is a DOM element bounding box normalized to the 0..1000 screen grid.
type NormBox struct {
	X  float64 `json:"x"`
	Y  float64 `json:"y"`
	W  float64 `json:"w"`
	H  float64 `json:"h"`
	CX float64 `json:"cx"`
	CY float64 `json:"cy"`
}

// QueryNormBox resolves a CSS selector's bounding box on host in 0..1000 coords.
func QueryNormBox(ctx context.Context, host *cdp.Host, selector string) (NormBox, error) {
	selJSON, _ := json.Marshal(selector)
	expr := fmt.Sprintf(`(() => {
		const el = document.querySelector(%s);
		if (!el) return null;
		const r = el.getBoundingClientRect();
		const W = window.innerWidth || 1280;
		const H = window.innerHeight || 720;
		return {
			x: r.left / W * 1000,
			y: r.top / H * 1000,
			w: r.width / W * 1000,
			h: r.height / H * 1000,
			cx: (r.left + r.width / 2) / W * 1000,
			cy: (r.top + r.height / 2) / H * 1000
		};
	})()`, string(selJSON))
	val, err := host.Eval(ctx, expr)
	if err != nil {
		return NormBox{}, err
	}
	if val == nil {
		return NormBox{}, fmt.Errorf("selector %q not found", selector)
	}
	raw, _ := json.Marshal(val)
	var box NormBox
	if err := json.Unmarshal(raw, &box); err != nil {
		return NormBox{}, err
	}
	box.X = round1(box.X)
	box.Y = round1(box.Y)
	box.W = round1(box.W)
	box.H = round1(box.H)
	box.CX = round1(box.CX)
	box.CY = round1(box.CY)
	return box, nil
}

// PointInNormBox reports whether (x, y) falls on or inside box.
func PointInNormBox(x, y float64, box NormBox) bool {
	return x >= box.X && x <= box.X+box.W && y >= box.Y && y <= box.Y+box.H
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}
