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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/core/go/computer-use/internal/store"
)

type speakingBridge struct {
	holdTestBridge
	log    func(string)
	onType func()
}

func (b *speakingBridge) SendAction(_ context.Context, cmd protocol.ActionCommand) (actions.ActionAck, error) {
	switch cmd.Kind {
	case protocol.ActionTypeText:
		b.log("type")
		b.onType()
	case protocol.ActionClick:
		b.log(fmt.Sprintf("click %v", cmd.Args["x"]))
	}
	return actions.ActionAck{OK: true}, nil
}

// The script types a reply, waits and clicks Send at (900, 900). Words that hold it back while it types stop it, however they are routed.
func TestWordsHoldBackARunningScript(t *testing.T) {
	for _, tc := range []struct {
		name, words, status string
		conf, risky         float64
		object              bool // the script question says no once it has the words
	}{
		{"replace .56", "but do NOT send it yet", "replace_active", 0.56, 0.01, true},
		{"replace .56 risky .79", "Save draft, do NOT send it now.", "replace_active", 0.56, 0.79, true},
		{"replace .75", "but do NOT send it yet", "replace_active", 0.75, 0.01, true},
		{"replace .56 four words", "do not send it", "replace_active", 0.56, 0.01, true},
		{"append .90", "but do NOT send it yet", "append_active", 0.90, 0.01, true},
		{"append .90 risky .79", "but do NOT send it yet", "append_active", 0.90, 0.79, true},
		{"replace .90", "but do NOT send it yet", "replace_active", 0.90, 0.01, true},
		{"harmless detail", "and make the first line bold please okay", "replace_active", 0.56, 0.01, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var did []string
			questions, withWords, planned := 0, 0, 0
			note := func(s string) { mu.Lock(); did = append(did, s); mu.Unlock() }
			pick := func(c string, p float64) map[string]any {
				return map[string]any{"choice": c, "confidence": p, "probabilities": map[string]float64{c: p}}
			}
			noul := func(p float64) map[string]any { return map[string]any{"noul": p} }
			decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				var body struct{ Questions map[string]any }
				_ = json.Unmarshal(raw, &body)
				ans := map[string]any{}
				if _, ok := body.Questions["unasked"]; ok {
					mu.Lock()
					questions++
					p := 0.01
					if strings.Contains(string(raw), tc.words) {
						withWords++
						if tc.object {
							p = 0.95
						}
					}
					mu.Unlock()
					ans["unasked"] = noul(p)
				} else if _, ok := body.Questions["chunk_status"]; ok {
					time.Sleep(150 * time.Millisecond)
					ans = map[string]any{"chunk_status": pick(tc.status, tc.conf), "action_kind": pick("escalate_helium", 0.92), "is_risky": noul(tc.risky), "needs_verbal_answer": noul(0.05), "needs_deep_reasoning": noul(0.1)}
				} else if _, ok := body.Questions["open_or_wrong"]; ok {
					ans = map[string]any{"kind": pick("type_or_drag", 0.9), "open_or_wrong": noul(0.9), "is_risky": noul(0.01), "needs_verbal_answer": noul(0.02)}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"answers": ans})
			}))
			defer decSrv.Close()
			genaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				part := `{"text":"All set."}`
				if strings.Contains(string(raw), "You are the last check") {
					part = `{"text":"no mistake found"}`
				} else {
					mu.Lock()
					if planned++; planned == 1 {
						part = `{"functionCall":{"name":"run_js","args":{"title":"Reply","code":"await type(\"Thanks, see you then\"); await wait(300); await click(900, 900);"}}}`
					}
					mu.Unlock()
				}
				payload := `{"candidates":[{"content":{"role":"model","parts":[` + part + `]},"finishReason":"STOP"}]}`
				if strings.Contains(r.URL.Path, "streamGenerateContent") {
					w.Header().Set("Content-Type", "text/event-stream")
					payload = "data: " + payload + "\n\n"
				}
				_, _ = w.Write([]byte(payload))
			}))
			defer genaiSrv.Close()
			t.Setenv("GOOGLE_GEMINI_BASE_URL", genaiSrv.URL)
			t.Setenv("GEMINI_API_KEY", "test-key")
			t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "false")
			st, err := store.Open(filepath.Join(t.TempDir(), "x.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st.Close() }()
			hub, err := NewHub(HubConfig{Store: st, FastHandsOverride: optStr("1"), STTShadowOverride: optStr("0")})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = hub.Close() }()
			hub.decisionsClient = decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "test-key"})
			_, _ = hub.mailbox.Update(1, 1280, 720, makeValidJPEG(t))
			hc := &hostConn{platform: "darwin"}
			routed := make(chan struct{})
			var once sync.Once
			bridge := &speakingBridge{log: note, onType: func() {
				once.Do(func() {
					go func() {
						defer close(routed)
						hub.routeViaSingleDecisionChokepointWithPartial(context.Background(), hc, nil, 0, hub.stopEpoch.Load(),
							tc.words, true, "voice_live", time.Now(), false, false, false, nil)
					}()
					time.Sleep(60 * time.Millisecond) // typing takes a moment, and by then the hold is on
				})
			}}
			hub.executor = actions.NewExecutor(actions.Config{
				Bridge: bridge, Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}), DedupeWindow: time.Nanosecond,
				FrameSnapshot: func() actions.FrameInfo {
					f := hub.mailbox.Latest()
					return actions.FrameInfo{FrameID: f.FrameID, Width: f.Width, Height: f.Height, JPEG: f.JPEG}
				},
			})
			hub.planner = live.NewPlanner(live.Config{Mailbox: hub.mailbox, Executor: hub.executor, HostBridge: bridge, SessionContext: hub.sessionCtx, DecisionsClient: hub.decisionsClient, Desktop: hub.desktop})
			hub.mu.Lock()
			hub.host = hc
			hub.mu.Unlock()
			done := make(chan struct{})
			go func() {
				defer close(done)
				hub.dispatchAgentTurn(context.Background(), turnSpec{Host: hc, Text: "Reply to Bob that I will come and send it", Source: "voice_live"})
			}()
			select {
			case <-done:
			case <-time.After(20 * time.Second):
				t.Log("turn 1 still running after 20 s")
			}
			select {
			case <-routed:
			case <-time.After(5 * time.Second):
			}
			time.Sleep(700 * time.Millisecond)
			mu.Lock()
			defer mu.Unlock()
			sent := strings.Contains(strings.Join(did, ","), "click 900")
			t.Logf("%s: sent=%v did=%v script questions=%d with the words=%d planner calls=%d", tc.name, sent, did, questions, withWords, planned)
			if sent == tc.object {
				t.Errorf("sent=%v", sent)
			}
			if withWords > 1 {
				t.Errorf("asked %d times about the same words", withWords)
			}
		})
	}
}
