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

package server

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/core/go/computer-use/internal/store"
)

func TestComposerFocusFreshServerKeepsMicMuted(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "composer-focus-fresh.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var muteCallbacks atomic.Int32
	hub, err := NewHub(HubConfig{
		Store: st,
		SessionFactory: func(ctx context.Context, cfg live.Config) (*live.Session, error) {
			return live.Start(ctx, live.Config{
				TextOnly:      cfg.TextOnly,
				FastHandsMode: true,
				FrameInterval: time.Hour,
				TimerTick:     time.Hour,
				OnMuteChanged: func(muted bool) {
					if !muted {
						muteCallbacks.Add(1)
					}
					if cfg.OnMuteChanged != nil {
						cfg.OnMuteChanged(muted)
					}
				},
				LiveStarter: func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
					seq := func(yield func(*session.Event, error) bool) { <-lctx.Done() }
					return &noopServerLiveSession{}, seq, nil
				},
			})
		},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	if !hub.desiredMuted.Load() {
		t.Fatal("expected fresh Hub.desiredMuted to default to true (muted)")
	}

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := st.SavePairedHost("host-cf", "Mac", "darwin", "secret-cf"); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), "host-cf", "secret-cf")
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}
	t.Cleanup(func() { _ = hostWS.CloseNow() })

	var unmuteFrames atomic.Int32
	go func() {
		for {
			_, raw, readErr := hostWS.Read(ctx)
			if readErr != nil {
				return
			}
			var env map[string]any
			if json.Unmarshal(raw, &env) != nil {
				continue
			}
			if env["type"] == "mic_state" {
				if muted, ok := env["muted"].(bool); ok && !muted {
					unmuteFrames.Add(1)
				}
			}
		}
	}()

	if err := hostWS.Write(ctx, websocket.MessageText, []byte(`{"type":"composer_focus"}`)); err != nil {
		t.Fatalf("write composer_focus: %v", err)
	}

	waitForCondition(t, 2*time.Second, "composer_focus session active", func() bool {
		return hub.Session() != nil
	})
	time.Sleep(50 * time.Millisecond)

	sess := hub.Session()
	if sess == nil {
		t.Fatal("expected active text-only session")
	}
	if !sess.IsMuted() {
		t.Fatal("composer_focus unmuted the microphone on a fresh server")
	}
	if !hub.desiredMuted.Load() {
		t.Fatal("expected desiredMuted=true after composer_focus")
	}
	if got := muteCallbacks.Load(); got != 0 {
		t.Fatalf("expected 0 unmute callbacks on composer_focus, got %d", got)
	}
	if got := unmuteFrames.Load(); got != 0 {
		t.Fatalf("expected 0 mic_state(muted:false) frames on composer_focus, got %d", got)
	}
}

func TestComposerFocusAfterNonIdleLiveSessionDropKeepsMicMuted(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "composer-focus-after-drop.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	dropFirst := make(chan error, 1)
	var starts atomic.Int32
	hub, err := NewHub(HubConfig{
		Store: st,
		SessionFactory: func(ctx context.Context, cfg live.Config) (*live.Session, error) {
			n := starts.Add(1)
			return live.Start(ctx, live.Config{
				TextOnly:      cfg.TextOnly,
				FastHandsMode: true,
				FrameInterval: time.Hour,
				TimerTick:     time.Hour,
				OnMuteChanged: cfg.OnMuteChanged,
				OnClosed:      cfg.OnClosed,
				LiveStarter: func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
					seq := func(yield func(*session.Event, error) bool) {
						if n == 1 {
							select {
							case derr := <-dropFirst:
								yield(nil, derr)
								return
							case <-lctx.Done():
								return
							}
						}
						<-lctx.Done()
					}
					return &noopServerLiveSession{}, seq, nil
				},
			})
		},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := st.SavePairedHost("host-drop", "Mac", "darwin", "secret-drop"); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), "host-drop", "secret-drop")
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}
	t.Cleanup(func() { _ = hostWS.CloseNow() })

	var preDropUnmutes atomic.Int32
	var sawSessionClosed atomic.Bool
	var trackPostDrop atomic.Bool
	var postDropUnmutes atomic.Int32
	go func() {
		for {
			_, raw, readErr := hostWS.Read(ctx)
			if readErr != nil {
				return
			}
			var env map[string]any
			if json.Unmarshal(raw, &env) != nil {
				continue
			}
			if env["type"] == "session_state" {
				if active, ok := env["active"].(bool); ok && !active {
					sawSessionClosed.Store(true)
				}
			}
			if env["type"] == "mic_state" {
				if muted, ok := env["muted"].(bool); ok && !muted {
					if trackPostDrop.Load() {
						postDropUnmutes.Add(1)
					} else {
						preDropUnmutes.Add(1)
					}
				}
			}
		}
	}()

	// 1. User unmutes -> active voice session and initial mic_state(muted:false) delivered.
	if err := hostWS.Write(ctx, websocket.MessageText, []byte(`{"type":"mic_toggle","muted":false}`)); err != nil {
		t.Fatalf("write mic_toggle: %v", err)
	}
	waitForCondition(t, 2*time.Second, "voice session active and unmuted", func() bool {
		s := hub.Session()
		return s != nil && !s.IsMuted() && preDropUnmutes.Load() >= 1
	})

	// 2. Non-idle Live session drop (1006 abnormal closure) while unmuted.
	// Wait until hostWS has drained the OnClosed session_state(active:false) frame
	// so no pre-drop mic_state(muted:false) frame can race into postDropUnmutes.
	dropFirst <- errors.New("websocket: close 1006 (abnormal closure): unexpected EOF")
	waitForCondition(t, 2*time.Second, "dropped session cleared and closed frame received", func() bool {
		return hub.Session() == nil && sawSessionClosed.Load()
	})
	if !hub.desiredMuted.Load() {
		t.Fatal("expected desiredMuted reset to true after non-idle Live session drop")
	}
	trackPostDrop.Store(true)

	// 3. User focuses composer -> must start muted and never emit mic_state muted:false.
	if err := hostWS.Write(ctx, websocket.MessageText, []byte(`{"type":"composer_focus"}`)); err != nil {
		t.Fatalf("write composer_focus: %v", err)
	}
	waitForCondition(t, 2*time.Second, "post-drop composer_focus session active", func() bool {
		return hub.Session() != nil
	})
	time.Sleep(50 * time.Millisecond)

	sess := hub.Session()
	if !sess.IsMuted() {
		t.Fatal("composer_focus leaked stale unmuted state after prior Live session drop")
	}
	if !hub.desiredMuted.Load() {
		t.Fatal("expected desiredMuted=true after post-drop composer_focus")
	}
	if got := postDropUnmutes.Load(); got != 0 {
		t.Fatalf("expected 0 post-drop mic_state(muted:false) frames, got %d", got)
	}
}

func TestComposerFocusThenImmediateMicToggleNeverDropsUnmute(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "composer-focus-mic-race.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub, err := NewHub(HubConfig{
		Store: st,
		SessionFactory: func(ctx context.Context, cfg live.Config) (*live.Session, error) {
			return live.Start(ctx, live.Config{
				TextOnly:      cfg.TextOnly,
				FastHandsMode: true,
				FrameInterval: time.Hour,
				TimerTick:     time.Hour,
				OnMuteChanged: cfg.OnMuteChanged,
				OnClosed:      cfg.OnClosed,
				LiveStarter: func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
					seq := func(yield func(*session.Event, error) bool) { <-lctx.Done() }
					return &noopServerLiveSession{}, seq, nil
				},
			})
		},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	if _, err := st.SavePairedHost("host-race", "Mac", "darwin", "secret-race"); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), "host-race", "secret-race")
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}
	t.Cleanup(func() { _ = hostWS.CloseNow() })
	go func() {
		for {
			if _, _, rerr := hostWS.Read(ctx); rerr != nil {
				return
			}
		}
	}()

	// 1. Back-to-back composer_focus + mic_toggle(false) across tight gaps must never drop unmute.
	for _, gap := range []time.Duration{0, 50 * time.Microsecond, 250 * time.Microsecond, time.Millisecond} {
		for i := 0; i < 20; i++ {
			if err := hostWS.Write(ctx, websocket.MessageText, []byte(`{"type":"composer_focus"}`)); err != nil {
				t.Fatalf("write composer_focus: %v", err)
			}
			for t0 := time.Now(); time.Since(t0) < gap; {
			}
			if err := hostWS.Write(ctx, websocket.MessageText, []byte(`{"type":"mic_toggle","muted":false}`)); err != nil {
				t.Fatalf("write mic_toggle: %v", err)
			}
			waitForCondition(t, 3*time.Second, "session active and unmuted", func() bool {
				s := hub.Session()
				return s != nil && !s.IsMuted() && !hub.desiredMuted.Load()
			})
			hub.StopAll("reset")
		}
	}

	// 2. Rapid session_start -> session_stop -> session_start must converge to active unmuted session.
	for i := 0; i < 25; i++ {
		for _, m := range []string{`{"type":"session_start"}`, `{"type":"session_stop"}`, `{"type":"session_start"}`} {
			if err := hostWS.Write(ctx, websocket.MessageText, []byte(m)); err != nil {
				t.Fatalf("write %s: %v", m, err)
			}
			time.Sleep(time.Duration(i%10) * 20 * time.Microsecond)
		}
		waitForCondition(t, 3*time.Second, "restarted voice session active and unmuted", func() bool {
			s := hub.Session()
			return s != nil && !s.IsMuted() && !hub.desiredMuted.Load()
		})
		hub.StopAll("reset")
	}

	// 3. Reverse order: mic_toggle(false) or voice session_start immediately followed
	// by composer_focus across tight gaps must never drop the pending unmute.
	for _, startMsg := range []string{`{"type":"mic_toggle","muted":false}`, `{"type":"session_start"}`} {
		for _, gap := range []time.Duration{0, 50 * time.Microsecond, 250 * time.Microsecond, time.Millisecond} {
			for i := 0; i < 15; i++ {
				if err := hostWS.Write(ctx, websocket.MessageText, []byte(startMsg)); err != nil {
					t.Fatalf("write %s: %v", startMsg, err)
				}
				for t0 := time.Now(); time.Since(t0) < gap; {
				}
				if err := hostWS.Write(ctx, websocket.MessageText, []byte(`{"type":"composer_focus"}`)); err != nil {
					t.Fatalf("write composer_focus: %v", err)
				}
				waitForCondition(t, 3*time.Second, "voice session active and unmuted after composer_focus", func() bool {
					s := hub.Session()
					return s != nil && !s.IsMuted() && !hub.desiredMuted.Load()
				})
				hub.StopAll("reset")
			}
		}
	}
}

func TestHostTakeoverInvalidatesPendingSTTShadowRestartTurn(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "host-takeover-stt-shadow.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	sttOn := "1"
	hub, err := NewHub(HubConfig{
		Store:             st,
		Safety:            safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		STTShadowOverride: &sttOn,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	for _, id := range []string{"host-a", "host-b"} {
		if _, err := st.SavePairedHost(id, id, "darwin", "secret-"+id); err != nil {
			t.Fatalf("SavePairedHost %s: %v", id, err)
		}
	}

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	hostAWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), "host-a", "secret-host-a")
	if err != nil {
		t.Fatalf("dial host-a: %v", err)
	}
	t.Cleanup(func() { _ = hostAWS.CloseNow() })
	go func() {
		for {
			if _, _, rerr := hostAWS.Read(ctx); rerr != nil {
				return
			}
		}
	}()

	hub.mu.RLock()
	hcA := hub.host
	hub.mu.RUnlock()

	trA, err := hub.beginTurn(ctx, turnSpec{
		Origin: originUserFastHands,
		Host:   hcA,
		Text:   "open acmo tool",
	})
	if err != nil {
		t.Fatalf("beginTurn on host-a: %v", err)
	}
	defer trA.release()
	turnGenA := hub.CurrentGen()

	shadowEntered := make(chan struct{}, 1)
	releaseShadow := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseShadow) }) }
	t.Cleanup(release)

	var compareCalls atomic.Int32
	hub.sttShadowMu.Lock()
	hub.sttShadowVerifyFn = func(_ context.Context, _ []byte, _ string, _ []string) (sttShadowVerdict, error) {
		select {
		case shadowEntered <- struct{}{}:
		default:
		}
		<-releaseShadow
		return sttShadowVerdict{Verdict: "CORRECT", Text: "open AcmeTool billing"}, nil
	}
	hub.sttShadowCompareFn = func(_ context.Context, _, _ string, _ []string, _ bool) (sttShadowCorrectionAction, bool) {
		compareCalls.Add(1)
		return sttShadowActionRestartTurn, true
	}
	hub.sttShadowMu.Unlock()

	shadowGen := hub.sttShadowGen.Add(1)
	run := hub.startSTTShadowEarly(ctx, make([]byte, 64), sttShadowMinAudioB, shadowGen, "open acmo tool", nil)
	if run == nil {
		t.Fatal("expected startSTTShadowEarly to return non-nil run")
	}
	run.CommitWithGen(1, turnGenA, false, false, false)

	select {
	case <-shadowEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Host A Shadow STT verify to start")
	}

	// Host B takes over /host while Host A's Shadow STT is still in flight.
	hostBWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), "host-b", "secret-host-b")
	if err != nil {
		t.Fatalf("dial host-b: %v", err)
	}
	t.Cleanup(func() { _ = hostBWS.CloseNow() })
	go func() {
		for {
			if _, _, rerr := hostBWS.Read(ctx); rerr != nil {
				return
			}
		}
	}()

	waitForCondition(t, 2*time.Second, "host-b connected", func() bool {
		hub.mu.RLock()
		defer hub.mu.RUnlock()
		return hub.host != nil && hub.host.hostID == "host-b"
	})

	select {
	case <-trA.ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("expected Host A turn to be cancelled on Host B takeover")
	}
	// Simulate Host A's turn goroutine unwinding its lease on cancellation.
	trA.release()

	if hub.sttShadowGen.Load() == shadowGen {
		t.Fatal("expected host takeover to advance sttShadowGen")
	}

	// Release Host A's Shadow STT CORRECT verdict -> must NOT launch restart_turn on Host B!
	genBeforeRelease := hub.CurrentGen()
	release()
	time.Sleep(120 * time.Millisecond)

	if got := compareCalls.Load(); got != 0 {
		t.Fatalf("expected stale Host A Shadow STT verdict to be dropped before compare, got %d compare call(s)", got)
	}
	if got := hub.CurrentGen(); got != genBeforeRelease {
		t.Fatalf("pending Host A Shadow STT CORRECT verdict launched a turn on Host B (gen %d -> %d)", genBeforeRelease, got)
	}
	if hub.Active() {
		t.Fatal("expected no active turn on Host B after Host A Shadow STT finished")
	}
}

func TestHostTakeoverClosesPriorLiveSessionAndPreventsUtteranceCarryover(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		viaDisconnect bool
	}{
		{name: "live_takeover_replaces_host_a", viaDisconnect: false},
		{name: "host_a_disconnects_before_host_b_connects", viaDisconnect: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			events := make(chan *session.Event, 8)
			st, err := store.Open(filepath.Join(t.TempDir(), "live-carryover.db"))
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			t.Cleanup(func() { _ = st.Close() })

			hub, err := NewHub(HubConfig{
				Store:  st,
				Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
				SessionFactory: func(ctx context.Context, cfg live.Config) (*live.Session, error) {
					cfg.FrameInterval = time.Hour
					cfg.TimerTick = time.Hour
					cfg.LiveStarter = func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
						seq := func(yield func(*session.Event, error) bool) {
							for {
								select {
								case <-lctx.Done():
									return
								case ev := <-events:
									if !yield(ev, nil) {
										return
									}
								}
							}
						}
						return &noopServerLiveSession{}, seq, nil
					}
					return live.Start(ctx, cfg)
				},
			})
			if err != nil {
				t.Fatalf("NewHub: %v", err)
			}
			t.Cleanup(func() { _ = hub.Close() })

			for _, id := range []string{"host-a", "host-b"} {
				if _, err := st.SavePairedHost(id, id, "darwin", "secret-"+id); err != nil {
					t.Fatalf("SavePairedHost %s: %v", id, err)
				}
			}

			ts := httptest.NewServer(hub.Handler())
			t.Cleanup(ts.Close)

			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			hostAWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), "host-a", "secret-host-a")
			if err != nil {
				t.Fatalf("dial host-a: %v", err)
			}
			t.Cleanup(func() { _ = hostAWS.CloseNow() })
			go func() {
				for {
					if _, _, rerr := hostAWS.Read(ctx); rerr != nil {
						return
					}
				}
			}()

			// 1. Host A unmutes Live session and starts an in-flight utterance ("scroll" partial).
			if err := hostAWS.Write(ctx, websocket.MessageText, []byte(`{"type":"mic_toggle","muted":false}`)); err != nil {
				t.Fatalf("write host-a unmute: %v", err)
			}
			waitForCondition(t, 3*time.Second, "host-a Live session active and unmuted", func() bool {
				s := hub.Session()
				return s != nil && !s.IsMuted()
			})

			events <- &session.Event{
				LLMResponse: model.LLMResponse{
					InputTranscription: &genai.Transcription{Text: "scroll", Finished: false},
				},
			}
			time.Sleep(50 * time.Millisecond)

			if tc.viaDisconnect {
				_ = hostAWS.CloseNow()
				waitForCondition(t, 3*time.Second, "host-a disconnected", func() bool {
					return !hub.IsConnected()
				})
			}

			// 2. Host B connects and takes over /host.
			hostBWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), "host-b", "secret-host-b")
			if err != nil {
				t.Fatalf("dial host-b: %v", err)
			}
			t.Cleanup(func() { _ = hostBWS.CloseNow() })

			var actionsB atomic.Int32
			var sawMutedTrueB atomic.Bool
			var sawMutedFalseB atomic.Bool
			go func() {
				for {
					_, raw, rerr := hostBWS.Read(ctx)
					if rerr != nil {
						return
					}
					var env map[string]any
					if json.Unmarshal(raw, &env) != nil {
						continue
					}
					if env["type"] == "mic_state" {
						if muted, ok := env["muted"].(bool); ok {
							if muted {
								sawMutedTrueB.Store(true)
							} else {
								sawMutedFalseB.Store(true)
							}
						}
					}
					if env["type"] == "action" {
						actionsB.Add(1)
						cmd, _ := env["command"].(map[string]any)
						ack, _ := json.Marshal(map[string]any{"type": "action_ack", "action_id": cmd["id"], "ok": true})
						_ = hostBWS.Write(ctx, websocket.MessageText, ack)
					}
				}
			}()

			// Host A's Live session must be closed and Host B must receive mic_state muted:true.
			waitForCondition(t, 3*time.Second, "host-b received mic_state muted:true", func() bool {
				return sawMutedTrueB.Load()
			})
			if hub.Session() != nil {
				t.Fatal("expected Host A's Live session to be closed when Host B took over")
			}
			if !hub.desiredMuted.Load() {
				t.Fatal("expected desiredMuted=true after different-host takeover")
			}

			// 3. Even if Live emits the final transcript chunk for Host A's utterance,
			// it must NEVER execute on Host B.
			select {
			case events <- &session.Event{
				LLMResponse: model.LLMResponse{
					InputTranscription: &genai.Transcription{Text: " down", Finished: true},
				},
			}:
			default:
			}
			time.Sleep(150 * time.Millisecond)

			if sawMutedFalseB.Load() {
				t.Fatal("Host B received mic_state(muted:false) copied from Host A's Live session")
			}
			if got := actionsB.Load(); got != 0 {
				t.Fatalf("Host A's finalizing Live utterance executed %d action(s) on Host B", got)
			}
		})
	}
}

func TestHostTakeoverBlocksCanvasAndFastpathActionsOnNewHost(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "host-takeover-canvas.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	for _, id := range []string{"host-a", "host-b"} {
		if _, err := st.SavePairedHost(id, id, "darwin", "secret-"+id); err != nil {
			t.Fatalf("SavePairedHost %s: %v", id, err)
		}
	}

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	dialActionHost := func(id string) (*websocket.Conn, *atomic.Int32) {
		c, derr := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), id, "secret-"+id)
		if derr != nil {
			t.Fatalf("dial %s: %v", id, derr)
		}
		t.Cleanup(func() { _ = c.CloseNow() })
		var count atomic.Int32
		go func() {
			for {
				_, raw, rerr := c.Read(ctx)
				if rerr != nil {
					return
				}
				var env map[string]any
				if json.Unmarshal(raw, &env) != nil || env["type"] != "action" {
					continue
				}
				count.Add(1)
				cmd, _ := env["command"].(map[string]any)
				ack, _ := json.Marshal(map[string]any{"type": "action_ack", "action_id": cmd["id"], "ok": true})
				_ = c.Write(ctx, websocket.MessageText, ack)
			}
		}()
		return c, &count
	}

	_, actionsA := dialActionHost("host-a")
	waitForCondition(t, 2*time.Second, "host-a connected", func() bool {
		hub.mu.RLock()
		defer hub.mu.RUnlock()
		return hub.host != nil && hub.host.hostID == "host-a"
	})
	hub.mu.RLock()
	hcA := hub.host
	hub.mu.RUnlock()

	trA, err := hub.beginTurn(ctx, turnSpec{
		Origin: originUserFastHands,
		Host:   hcA,
		Text:   "scroll on host A",
	})
	if err != nil {
		t.Fatalf("beginTurn on host-a: %v", err)
	}
	defer trA.release()

	// 1. Run a real JS Canvas block looping actions on Host A while Host B takes over.
	blockDone := make(chan struct{})
	go func() {
		defer close(blockDone)
		_, _ = hub.planner.JSCanvas().RunOneShot(trA.ctx, jscanvas.BlockSpec{
			Producer:   jscanvas.ProducerPlanner,
			MaxActions: 80,
			Code:       `for (let i = 0; i < 60; i++) { try { await scroll("down", 1); } catch (e) {} }`,
			Timeout:    10 * time.Second,
		})
	}()
	waitForCondition(t, 5*time.Second, "host-a executing canvas actions", func() bool {
		return actionsA.Load() >= 2
	})

	_, actionsB := dialActionHost("host-b")
	waitForCondition(t, 2*time.Second, "host-b connected", func() bool {
		hub.mu.RLock()
		defer hub.mu.RUnlock()
		return hub.host != nil && hub.host.hostID == "host-b"
	})
	<-blockDone

	// 2. Late Tier-0 fastpath bound to stale Host A must not execute on Host B.
	hit, ok := hub.fastpath.Match("scroll down")
	if !ok {
		t.Fatal("expected fastpath match for 'scroll down'")
	}
	hub.handleFastpathMatch(ctx, hcA, hit, "scroll down", time.Now())

	// 3. Late beginTurn with stale Host A must be rejected.
	if _, berr := hub.beginTurn(ctx, turnSpec{
		Origin: originUserFastHands,
		Host:   hcA,
		Text:   "stale turn for host A",
	}); berr == nil {
		t.Fatal("expected beginTurn with stale Host A to fail after Host B takeover")
	}

	// 4. Even if JSCanvas().RunAction is invoked directly with Host A's bound ctx
	// (with cancellation detached), Canvas must preserve host binding so Host B gets 0 actions.
	res, _, _ := hub.planner.JSCanvas().RunAction(
		context.WithoutCancel(trA.ctx),
		protocol.ActionCommand{
			Kind:             protocol.ActionClick,
			Args:             map[string]any{"x": 500, "y": 500},
			SkipVisualVerify: true,
		},
		jscanvas.ActionExecOpts{Producer: jscanvas.ProducerPlanner},
	)
	if res.OK {
		t.Fatalf("expected Canvas RunAction with Host A context to fail on Host B, got %+v", res)
	}

	time.Sleep(100 * time.Millisecond)
	if got := actionsB.Load(); got != 0 {
		t.Fatalf("expected 0 Host A actions on Host B via Canvas/fastpath, got %d", got)
	}
}

func TestHostTakeoverClearsDirectVoiceVADBuffer(t *testing.T) {
	sttSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawBody, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if !strings.Contains(string(rawBody), "audio/") {
			_, _ = io.WriteString(w, `{}`)
			return
		}
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"Next tab."}]}}]}`)
	}))
	t.Cleanup(sttSrv.Close)

	t.Setenv("ADK_COMPUTER_USE_AGENT_MODE", "direct")
	t.Setenv("GEMINI_API_KEY", "test-vad-takeover-key")
	t.Setenv("GOOGLE_GEMINI_BASE_URL", sttSrv.URL)

	st, err := store.Open(filepath.Join(t.TempDir(), "vad-takeover.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	for _, id := range []string{"host-a", "host-b"} {
		if _, err := st.SavePairedHost(id, id, "darwin", "secret-"+id); err != nil {
			t.Fatalf("SavePairedHost %s: %v", id, err)
		}
	}

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	hostAWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), "host-a", "secret-host-a")
	if err != nil {
		t.Fatalf("dial host-a: %v", err)
	}
	t.Cleanup(func() { _ = hostAWS.CloseNow() })
	go func() {
		for {
			if _, _, rerr := hostAWS.Read(ctx); rerr != nil {
				return
			}
		}
	}()

	// 1. Host A unmutes in direct-voice mode and buffers speech (without trailing silence yet).
	if err := hostAWS.Write(ctx, websocket.MessageText, []byte(`{"type":"mic_toggle","muted":false}`)); err != nil {
		t.Fatalf("write host-a unmute: %v", err)
	}
	waitForCondition(t, 2*time.Second, "host-a direct voice listening", hub.isDirectVoiceListening)
	speech := append([]byte{protocol.FrameAudioPCM}, makePCMChunk(640, 1400)...)
	for i := 0; i < 20; i++ {
		if err := hostAWS.Write(ctx, websocket.MessageBinary, speech); err != nil {
			t.Fatalf("write host-a speech: %v", err)
		}
	}
	waitForCondition(t, 2*time.Second, "host-a speech buffered in VAD", func() bool {
		hub.vadMu.Lock()
		defer hub.vadMu.Unlock()
		return len(hub.vadBuf) >= directVoiceVADMinSpeechBytes
	})

	// 2. Host B takes over /host -> VAD buffer and listening state MUST be cleared.
	hostBWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), "host-b", "secret-host-b")
	if err != nil {
		t.Fatalf("dial host-b: %v", err)
	}
	t.Cleanup(func() { _ = hostBWS.CloseNow() })

	var actionsB atomic.Int32
	go func() {
		for {
			_, raw, rerr := hostBWS.Read(ctx)
			if rerr != nil {
				return
			}
			var env map[string]any
			if json.Unmarshal(raw, &env) != nil || env["type"] != "action" {
				continue
			}
			actionsB.Add(1)
			cmd, _ := env["command"].(map[string]any)
			ack, _ := json.Marshal(map[string]any{"type": "action_ack", "action_id": cmd["id"], "ok": true})
			_ = hostBWS.Write(ctx, websocket.MessageText, ack)
		}
	}()

	waitForCondition(t, 2*time.Second, "host-b active and VAD cleared", func() bool {
		hub.mu.RLock()
		isB := hub.host != nil && hub.host.hostID == "host-b"
		hub.mu.RUnlock()
		return isB && !hub.isDirectVoiceListening()
	})

	// Host B sends silence -> must NOT flush Host A's buffered speech onto Host B!
	quiet := append([]byte{protocol.FrameAudioPCM}, makePCMChunk(640, 10)...)
	for i := 0; i < 40; i++ {
		if err := hostBWS.Write(ctx, websocket.MessageBinary, quiet); err != nil {
			t.Fatalf("write host-b silence: %v", err)
		}
	}
	time.Sleep(150 * time.Millisecond)
	if got := actionsB.Load(); got != 0 {
		t.Fatalf("Host A's buffered VAD speech leaked and executed %d action(s) on Host B", got)
	}

	// 3. When Host B explicitly unmutes and speaks, direct voice STT works normally on Host B.
	if err := hostBWS.Write(ctx, websocket.MessageText, []byte(`{"type":"mic_toggle","muted":false}`)); err != nil {
		t.Fatalf("write host-b unmute: %v", err)
	}
	waitForCondition(t, 2*time.Second, "host-b direct voice listening", hub.isDirectVoiceListening)
	for i := 0; i < 20; i++ {
		if err := hostBWS.Write(ctx, websocket.MessageBinary, speech); err != nil {
			t.Fatalf("write host-b speech: %v", err)
		}
	}
	for i := 0; i < 40; i++ {
		if err := hostBWS.Write(ctx, websocket.MessageBinary, quiet); err != nil {
			t.Fatalf("write host-b trailing silence: %v", err)
		}
	}
	waitForCondition(t, 3*time.Second, "host-b own utterance executed", func() bool {
		return actionsB.Load() == 1
	})
}

func makeBinaryFramePacket(frameID uint32, width, height uint16, jpeg []byte) []byte {
	pkt := make([]byte, 1+4+2+2+len(jpeg))
	pkt[0] = protocol.FrameVideoJPEG
	binary.BigEndian.PutUint32(pkt[1:5], frameID)
	binary.BigEndian.PutUint16(pkt[5:7], width)
	binary.BigEndian.PutUint16(pkt[7:9], height)
	copy(pkt[9:], jpeg)
	return pkt
}

func TestHostTakeoverCancelsInFlightTurnAndIsolatesFrames(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "host-takeover.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	if _, err := st.SavePairedHost("host-a", "Mac A", "darwin", "secret-host-a"); err != nil {
		t.Fatalf("SavePairedHost host-a: %v", err)
	}
	if _, err := st.SavePairedHost("host-b", "Mac B", "darwin", "secret-host-b"); err != nil {
		t.Fatalf("SavePairedHost host-b: %v", err)
	}

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	// 1. Connect Host A on /host and /frames, push a frame into mailbox.
	hostAWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), "host-a", "secret-host-a")
	if err != nil {
		t.Fatalf("dial host-a /host: %v", err)
	}
	t.Cleanup(func() { _ = hostAWS.CloseNow() })

	framesAWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/frames"), "host-a", "secret-host-a")
	if err != nil {
		t.Fatalf("dial host-a /frames: %v", err)
	}
	t.Cleanup(func() { _ = framesAWS.CloseNow() })

	frameAJPEG := makeDistinctPatternJPEG(t, 1)
	if err := framesAWS.Write(ctx, websocket.MessageBinary, makeBinaryFramePacket(1, 320, 200, frameAJPEG)); err != nil {
		t.Fatalf("write host-a frame: %v", err)
	}
	waitForCondition(t, 2*time.Second, "host-a frame in mailbox", func() bool {
		return hub.mailbox.Latest() != nil
	})

	// Record Host A's active hostConn and start an in-flight turn bound to Host A.
	hub.mu.RLock()
	hcA := hub.host
	hub.mu.RUnlock()
	if hcA == nil || hcA.hostID != "host-a" {
		t.Fatalf("expected active host-a, got %+v", hcA)
	}

	tr, err := hub.beginTurn(ctx, turnSpec{
		Origin: originUserFastHands,
		Host:   hcA,
		Text:   "click button on host A",
	})
	if err != nil {
		t.Fatalf("beginTurn on host-a: %v", err)
	}
	defer tr.release()

	// Drain Host A WS so writes don't block.
	go func() {
		for {
			if _, _, rerr := hostAWS.Read(ctx); rerr != nil {
				return
			}
		}
	}()

	// 2. Host B authenticates on /host and takes over from Host A!
	hostBWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), "host-b", "secret-host-b")
	if err != nil {
		t.Fatalf("dial host-b /host: %v", err)
	}
	t.Cleanup(func() { _ = hostBWS.CloseNow() })

	var hostBActions atomic.Int32
	go func() {
		for {
			_, raw, rerr := hostBWS.Read(ctx)
			if rerr != nil {
				return
			}
			var env map[string]any
			if json.Unmarshal(raw, &env) != nil {
				continue
			}
			if env["type"] == "action" {
				hostBActions.Add(1)
				cmd, _ := env["command"].(map[string]any)
				id, _ := cmd["id"].(string)
				ack, _ := json.Marshal(map[string]any{
					"type":      "action_ack",
					"action_id": id,
					"ok":        true,
				})
				_ = hostBWS.Write(ctx, websocket.MessageText, ack)
			}
		}
	}()

	// 3. Host A's in-flight turn MUST be cancelled promptly on Host B takeover.
	select {
	case <-tr.ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight turn on Host A was NOT cancelled when Host B took over /host")
	}

	// 4. Even if Host A's turn code tries SendAction with a detached cancel context
	// (preserving only context values), host binding MUST reject it and Host B must
	// receive ZERO actions.
	_, sendErr := hub.SendAction(context.WithoutCancel(tr.ctx), protocol.ActionCommand{
		ID:   "act-from-host-a",
		Kind: protocol.ActionClick,
		Args: map[string]any{"x": 500, "y": 500},
	})
	if sendErr == nil || !strings.Contains(sendErr.Error(), "host replaced") {
		t.Fatalf("expected SendAction from Host A turn to fail with 'host replaced', got %v", sendErr)
	}
	time.Sleep(40 * time.Millisecond)
	if got := hostBActions.Load(); got != 0 {
		t.Fatalf("Host A's coordinates leaked onto Host B: got %d action(s)", got)
	}

	// 5. Stale Host A frame MUST be cleared from mailbox, and Host A's /frames must not feed Host B.
	waitForCondition(t, 2*time.Second, "stale host-a frame cleared", func() bool {
		return hub.mailbox.Latest() == nil
	})

	// Host A's old /frames socket must be closed (writing or reading fails).
	framesAReadErr := make(chan error, 1)
	go func() {
		_, _, rerr := framesAWS.Read(ctx)
		framesAReadErr <- rerr
	}()
	select {
	case rerr := <-framesAReadErr:
		if rerr == nil {
			t.Fatal("expected Host A /frames connection to close on Host B takeover")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Host A /frames connection remained open after Host B takeover")
	}

	// Re-dialing /frames as Host A while Host B is active on /host must be rejected
	// and never populate the mailbox.
	staleFramesA, dialErr := dialAndAuth(t, ctx, wsURL(ts.URL, "/frames"), "host-a", "secret-host-a")
	if dialErr == nil {
		_ = staleFramesA.Write(ctx, websocket.MessageBinary, makeBinaryFramePacket(2, 320, 200, frameAJPEG))
		_, _, rerr := staleFramesA.Read(ctx)
		_ = staleFramesA.CloseNow()
		if rerr == nil {
			t.Fatal("expected Host A /frames dial while Host B is active to be closed")
		}
	}
	time.Sleep(40 * time.Millisecond)
	if hub.mailbox.Latest() != nil {
		t.Fatal("Host A frame leaked into mailbox while Host B is active")
	}

	// 6. Host B's own /frames and actions work cleanly.
	framesBWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/frames"), "host-b", "secret-host-b")
	if err != nil {
		t.Fatalf("dial host-b /frames: %v", err)
	}
	t.Cleanup(func() { _ = framesBWS.CloseNow() })

	frameBJPEG := makeDistinctPatternJPEG(t, 2)
	if err := framesBWS.Write(ctx, websocket.MessageBinary, makeBinaryFramePacket(1, 320, 200, frameBJPEG)); err != nil {
		t.Fatalf("write host-b frame: %v", err)
	}
	waitForCondition(t, 2*time.Second, "host-b frame received", func() bool {
		return hub.mailbox.Latest() != nil
	})

	hub.mu.RLock()
	hcB := hub.host
	hub.mu.RUnlock()
	trB, err := hub.beginTurn(ctx, turnSpec{
		Origin: originUserFastHands,
		Host:   hcB,
		Text:   "click button on host B",
	})
	if err != nil {
		t.Fatalf("beginTurn on host-b: %v", err)
	}
	defer trB.release()

	ack, err := hub.SendAction(trB.ctx, protocol.ActionCommand{
		ID:   "act-from-host-b",
		Kind: protocol.ActionClick,
		Args: map[string]any{"x": 200, "y": 200},
	})
	if err != nil || !ack.OK {
		t.Fatalf("expected Host B action to succeed, got ack=%+v err=%v", ack, err)
	}
	if got := hostBActions.Load(); got != 1 {
		t.Fatalf("expected 1 action on Host B, got %d", got)
	}
}

func TestStopAllCancelsAndDropsInFlightDirectVoiceSTT(t *testing.T) {
	cases := []struct {
		name           string
		ignoreSTTCtx   bool
		triggerStop    func(t *testing.T, tsURL string, hub *Hub, hostWS *websocket.Conn)
		triggerViaMute bool
	}{
		{
			name:         "api_stop_cancels_inflight_stt",
			ignoreSTTCtx: false,
			triggerStop: func(t *testing.T, tsURL string, _ *Hub, _ *websocket.Conn) {
				resp, err := http.Post(tsURL+"/api/stop", "application/json", strings.NewReader(`{"reason":"api_stop"}`))
				if err != nil {
					t.Fatalf("POST /api/stop: %v", err)
				}
				_ = resp.Body.Close()
			},
		},
		{
			name:         "stop_all_drops_transcript_even_if_stt_ignores_cancel",
			ignoreSTTCtx: true,
			triggerStop: func(_ *testing.T, _ string, hub *Hub, _ *websocket.Conn) {
				hub.StopAll("user_stop")
			},
		},
		{
			name:           "host_session_stop_drops_mute_flushed_stt",
			ignoreSTTCtx:   true,
			triggerViaMute: true,
			triggerStop: func(t *testing.T, _ string, _ *Hub, hostWS *websocket.Conn) {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				if err := hostWS.Write(ctx, websocket.MessageText, []byte(`{"type":"session_stop"}`)); err != nil {
					t.Fatalf("write session_stop: %v", err)
				}
			},
		},
		{
			name:         "observer_stop_cancels_inflight_stt",
			ignoreSTTCtx: false,
			triggerStop: func(t *testing.T, tsURL string, _ *Hub, _ *websocket.Conn) {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				obsWS, _, err := websocket.Dial(ctx, wsURL(tsURL, "/ws"), nil)
				if err != nil {
					t.Fatalf("dial /ws: %v", err)
				}
				defer func() { _ = obsWS.CloseNow() }()
				if err := obsWS.Write(ctx, websocket.MessageText, []byte(`{"type":"stop","reason":"observer_stop"}`)); err != nil {
					t.Fatalf("write observer stop: %v", err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sttEntered := make(chan struct{}, 1)
			sttCtxCanceled := make(chan struct{}, 1)
			releaseSTT := make(chan struct{})
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(releaseSTT) }) }
			t.Cleanup(release)

			sttSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rawBody, _ := io.ReadAll(r.Body)
				// Let non-STT requests (e.g. planner lane prewarm pings) return immediately.
				if !strings.Contains(string(rawBody), "audio/") {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{}`)
					return
				}
				select {
				case sttEntered <- struct{}{}:
				default:
				}
				if tc.ignoreSTTCtx {
					<-releaseSTT
				} else {
					select {
					case <-r.Context().Done():
						select {
						case sttCtxCanceled <- struct{}{}:
						default:
						}
						return
					case <-releaseSTT:
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"Next tab."}]}}]}`)
			}))
			t.Cleanup(sttSrv.Close)

			t.Setenv("ADK_COMPUTER_USE_AGENT_MODE", "direct")
			t.Setenv("GEMINI_API_KEY", "test-direct-voice-stop-key")
			t.Setenv("GOOGLE_GEMINI_BASE_URL", sttSrv.URL)

			st, err := store.Open(filepath.Join(t.TempDir(), "direct-voice-stop.db"))
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			t.Cleanup(func() { _ = st.Close() })

			const localID = "local-direct-stop"
			const localSecret = "direct-stop-secret-0123456789abcdef"

			hub, err := NewHub(HubConfig{
				Store:           st,
				Safety:          safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
				LocalHostID:     localID,
				LocalHostSecret: localSecret,
			})
			if err != nil {
				t.Fatalf("NewHub: %v", err)
			}
			t.Cleanup(func() { _ = hub.Close() })

			ts := httptest.NewServer(hub.Handler())
			t.Cleanup(ts.Close)

			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()

			hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), localID, localSecret)
			if err != nil {
				t.Fatalf("dial /host: %v", err)
			}
			t.Cleanup(func() { _ = hostWS.CloseNow() })

			var actionCount atomic.Int32
			go func() {
				for {
					_, raw, rerr := hostWS.Read(ctx)
					if rerr != nil {
						return
					}
					var env map[string]any
					if json.Unmarshal(raw, &env) != nil {
						continue
					}
					if env["type"] == "action" {
						actionCount.Add(1)
						cmd, _ := env["command"].(map[string]any)
						id, _ := cmd["id"].(string)
						ack, _ := json.Marshal(map[string]any{
							"type":      "action_ack",
							"action_id": id,
							"ok":        true,
						})
						_ = hostWS.Write(ctx, websocket.MessageText, ack)
					}
				}
			}()

			// Start direct voice listening and feed an utterance into VAD.
			if err := hostWS.Write(ctx, websocket.MessageText, []byte(`{"type":"mic_toggle","muted":false}`)); err != nil {
				t.Fatalf("write unmute: %v", err)
			}
			waitForCondition(t, 2*time.Second, "direct voice listening", func() bool {
				return hub.isDirectVoiceListening()
			})

			speech20ms := makePCMChunk(640, 1400)
			speechFrame := append([]byte{protocol.FrameAudioPCM}, speech20ms...)
			for i := 0; i < 20; i++ {
				if err := hostWS.Write(ctx, websocket.MessageBinary, speechFrame); err != nil {
					t.Fatalf("write speech chunk %d: %v", i, err)
				}
			}

			if tc.triggerViaMute {
				if err := hostWS.Write(ctx, websocket.MessageText, []byte(`{"type":"mic_toggle","muted":true}`)); err != nil {
					t.Fatalf("write mute flush: %v", err)
				}
			} else {
				// Trigger VAD end-of-speech silence flush (ingestDirectVoicePCM path: 22400B = 35x640B).
				quiet20ms := makePCMChunk(640, 10)
				quietFrame := append([]byte{protocol.FrameAudioPCM}, quiet20ms...)
				for i := 0; i < 40; i++ {
					if err := hostWS.Write(ctx, websocket.MessageBinary, quietFrame); err != nil {
						t.Fatalf("write quiet chunk %d: %v", i, err)
					}
				}
			}

			select {
			case <-sttEntered:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for direct voice STT request to start")
			}

			epochBefore := hub.stopEpoch.Load()
			tc.triggerStop(t, ts.URL, hub, hostWS)
			waitForCondition(t, 2*time.Second, "stopEpoch advanced", func() bool {
				return hub.stopEpoch.Load() > epochBefore
			})

			if !tc.ignoreSTTCtx {
				select {
				case <-sttCtxCanceled:
				case <-time.After(2 * time.Second):
					t.Fatal("expected Stop to cancel in-flight direct-voice STT HTTP request")
				}
			}

			// Release STT response (in ignoreSTTCtx mode, STT returns "Next tab." AFTER Stop finished).
			release()
			time.Sleep(120 * time.Millisecond)

			if got := actionCount.Load(); got != 0 {
				t.Fatalf("direct-voice STT dispatched %d action(s) after Stop", got)
			}
		})
	}
}
