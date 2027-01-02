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

	"bytes"
	"cmp"

	"github.com/coder/websocket"
	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/core/go/computer-use/internal/fastpath"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/core/go/computer-use/internal/store"
)

// startOfTurn sends one request through the hub and records what the models were asked. With held set, the check on the words
// answers only after the planner was called, so a turn that waits for the check fails.
type startOfTurn struct {
	words        string
	status, kind string
	deep, risky  float64
	quick, click float64 // the shortcut and a click on "Vol"
	shortcut     string  // "volume_down" when empty
	api, voice   bool
	held         bool
}

type startRecord struct {
	mu     sync.Mutex
	checks []string // Decision requests: "words" or "round"
	models []string // planner calls
	bodies []string
	hub    *Hub
}

func (c startOfTurn) run(t *testing.T) *startRecord {
	t.Helper()
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "1")
	r := &startRecord{}
	drafted := make(chan struct{}, 8)
	prob := func(c string, p float64) map[string]any {
		return map[string]any{"choice": c, "probabilities": map[string]float64{c: p}}
	}
	choice := func(c string) map[string]any { return prob(c, 0.97) }
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct{ Questions map[string]any }
		_ = json.NewDecoder(req.Body).Decode(&body)
		kind := "round"
		if _, ok := body.Questions["action_kind"]; ok {
			kind = "words"
		}
		r.mu.Lock()
		r.checks = append(r.checks, kind)
		r.mu.Unlock()
		if kind == "words" && c.held {
			select {
			case <-drafted:
			case <-time.After(5 * time.Second):
				t.Error("the planner did not draft beside the check on the words")
			}
			time.Sleep(50 * time.Millisecond) // the draft is complete by now
			r.mu.Lock()
			if got := strings.Join(r.checks, " "); got != "words" {
				t.Errorf("Decision was asked %q before the check on the words had answered", got)
			}
			r.mu.Unlock()
			r.untouched(t)
		}
		answers := map[string]any{
			"chunk_status": choice(c.status), "action_kind": choice(c.kind), "kind": choice("finished"),
			"open_or_wrong": map[string]any{"noul": 0.03}, "is_risky": map[string]any{"noul": max(c.risky, 0.01)},
			"needs_verbal_answer": map[string]any{"noul": 0.01}, "needs_deep_reasoning": map[string]any{"noul": c.deep},
		}
		if c.quick > 0 {
			answers["action_kind"], answers["target_item"], answers["quick_action"] = prob("click_item", c.click), prob("01", 0.99), prob(cmp.Or(c.shortcut, "volume_down"), c.quick)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"answers": answers})
	}))
	t.Cleanup(decSrv.Close)
	genaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		if strings.Contains(string(body), "You are the last check") {
			<-req.Context().Done()
			return
		}
		_, model, _ := strings.Cut(req.URL.Path, "/models/")
		model, _, _ = strings.Cut(model, ":")
		r.mu.Lock()
		r.models, r.bodies = append(r.models, model), append(r.bodies, string(body))
		r.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Here is the draft."}]},"finishReason":"STOP"}]}` + "\n\n"))
		drafted <- struct{}{}
	}))
	t.Cleanup(genaiSrv.Close)
	t.Setenv("GOOGLE_GEMINI_BASE_URL", genaiSrv.URL)
	t.Setenv("GEMINI_API_KEY", "test-key")
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "false")

	st, err := store.Open(filepath.Join(t.TempDir(), "one-gate.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	client := decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "test-key", Timeout: 10 * time.Second})
	hub, err := NewHub(HubConfig{
		Store: st, FastHandsOverride: optStr("1"), STTShadowOverride: optStr("0"),
		DecisionsRouter: fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{Client: client}),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hub.Close() })
	r.hub, hub.decisionsClient = hub, client
	_, _ = hub.mailbox.Update(1, 1280, 720, makeValidJPEG(t))
	hub.sessionCtx.SetGoal(1, startOldGoal, false, nil) // the last request was never finished
	if c.quick > 0 {
		hub.desktop.ApplyControlsSnapshot("Player", []desktop.Control{
			{ID: 1, Label: "Play", Role: "button", X: 100, Y: 600, W: 40, H: 40}, {ID: 2, Label: "Vol", Role: "button", X: 200, Y: 600, W: 40, H: 40},
		}, nil, "", "")
	}
	hc := &hostConn{hostID: "one-gate-host", platform: "darwin"}
	hub.mu.Lock()
	hub.host = hc
	hub.mu.Unlock()

	words := c.words
	if words == "" {
		words = "Draft a short note about the quarterly budget review"
	}
	if c.api {
		if _, err := hub.RunTextCommand(context.Background(), words, RunCommandOptions{}); err != nil {
			t.Fatal(err)
		}
		return r
	}
	u := utterance{Host: hc, StartStopEpoch: hub.stopEpoch.Load(), Text: words, Started: time.Now(), Phase: phaseFinal}
	if c.voice {
		u.Source, u.FilterAmbient = "voice_stt", true
	}
	hub.routeUtterance(context.Background(), u)
	for deadline := time.Now().Add(8 * time.Second); hub.isUserPlannerTurnActive() && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	return r
}

const startOldGoal = "Plan the team offsite"

// untouched checks that nothing of a request is visible outside its turn.
func (r *startRecord) untouched(t *testing.T) {
	t.Helper()
	if s := r.hub.sessionCtx.Snapshot(); s.ActiveGoal != startOldGoal || len(s.Turns) != 0 || r.hub.ActiveCount() != 0 {
		t.Errorf("a turn that nobody wants yet left goal %q, turns %v, %d active", s.ActiveGoal, s.Turns, r.hub.ActiveCount())
	}
}

// One request gets one Decision check at its start. The planner drafts beside it, and the turn goes on with that draft.
func TestOneGateAsksOnceAtTheStart(t *testing.T) {
	const fast, strong = live.FlashLiteMiddleModel, live.DefaultComplexModel
	for name, tc := range map[string]struct {
		startOfTurn
		checks, models string
	}{
		"typed":         {startOfTurn{status: "act_now", kind: "escalate_helium", held: true}, "words round", fast},
		"voice":         {startOfTurn{status: "act_now", kind: "escalate_helium", held: true, voice: true}, "words round", fast},
		"asked":         {startOfTurn{words: "Can you open a new document?", status: "act_now", kind: "escalate_helium", held: true}, "words round", fast},
		"api":           {startOfTurn{status: "act_now", kind: "escalate_helium", api: true}, "words round", fast},
		"strong model":  {startOfTurn{status: "act_now", kind: "escalate_helium", held: true, deep: 0.9}, "words round", fast + " " + strong},
		"risky step":    {startOfTurn{status: "act_now", kind: "escalate_helium", held: true, risky: 0.95}, "words round", fast + " " + strong},
		"chatter":       {startOfTurn{status: "ambient_ignore", kind: "done", held: true, voice: true}, "words", fast},
		"wait for more": {startOfTurn{status: "wait_more", kind: "escalate_helium", held: true, voice: true}, "words", fast},
		"stop":          {startOfTurn{status: "cancel_stop", kind: "escalate_helium", held: true, voice: true}, "words", fast},
	} {
		t.Run(name, func(t *testing.T) {
			r := tc.run(t)
			r.mu.Lock()
			defer r.mu.Unlock()
			if checks, models := strings.Join(r.checks, " "), strings.Join(r.models, " "); checks != tc.checks || models != tc.models {
				t.Fatalf("Decision checks %q, planner calls %q; want %q and %q", checks, models, tc.checks, tc.models)
			}
			if tc.checks == "words" {
				r.untouched(t)
			}
		})
	}
}

// "Lower the volume" on a player with a "Vol" button: the surer answer wins, whatever the click scores.
func TestOneGateShortcutBesideASimilarControl(t *testing.T) {
	for name, tc := range map[string]struct {
		quick, click float64
		shortcut     bool
		name         string
	}{
		"surer than the click":   {0.94, 0.85, true, ""},
		"named control":          {0.86, 0.97, false, ""},
		"a step back":            {0.99, 0.85, false, "browser_back"},
		"a reload":               {0.99, 0.85, false, "reload"},
		"undo":                   {0.99, 0.85, false, "undo"},
		"zoom":                   {0.99, 0.85, false, "zoom_in"},
		"play":                   {0.99, 0.85, false, "play_pause"},
		"a step back, no button": {0.99, 0.40, true, "browser_back"},
	} {
		t.Run(name, func(t *testing.T) {
			r := startOfTurn{words: "Lower the volume a bit", status: "act_now", quick: tc.quick, shortcut: tc.name, click: tc.click, held: true}.run(t)
			r.mu.Lock()
			defer r.mu.Unlock()
			if turn := len(r.checks) > 1; turn == tc.shortcut {
				t.Fatalf("Decision checks %q, planner calls %q", r.checks, r.models)
			}
		})
	}
}

// The draft is the call that the turn would have made after the check: same model, same prompt. Above all it names the new request
// as the goal. With the unfinished one still in its place, the planner did the request before.
func TestOneGateDraftsWhatTheTurnWouldSend(t *testing.T) {
	for _, voice := range []bool{false, true} {
		t.Run(fmt.Sprintf("voice=%v", voice), func(t *testing.T) {
			c := startOfTurn{words: "Open the calendar please", status: "act_now", kind: "escalate_helium", voice: voice, held: true}
			draft := c.run(t)
			t.Setenv("ADK_COMPUTER_USE_PARALLEL_SPEC_FLASH", "0")
			c.held = false
			later := c.run(t)
			t.Setenv("ADK_COMPUTER_USE_PARALLEL_SPEC_FLASH", "1")
			after := strings.ReplaceAll(later.bodies[0], "user(voice_stt):", "user:") // the source of the words is all that differs
			if fmt.Sprint(draft.models) != fmt.Sprint(later.models) || draft.bodies[0] != after {
				t.Fatalf("models %v and %v\ndraft %s\n\nlater %s", draft.models, later.models, draft.bodies[0], later.bodies[0])
			}
			if !strings.Contains(draft.bodies[0], `Active goal: \"Open the calendar please\" [supersedes prior goal]`) || strings.Contains(draft.bodies[0], startOldGoal) {
				t.Fatalf("the draft still works on the old request: %s", draft.bodies[0])
			}
		})
	}
}

// A host numbers its frames from 1 again when its app restarts, and another host has numbers of its own. The mark of the last
// action stays, so the numbers that the server gives out must never fall behind it: the executor would refuse every action as
// stale, and no picture would count as proof that a turn is finished.
func TestFrameNumbersOutliveTheHost(t *testing.T) {
	for name, tc := range map[string]struct {
		host      string
		closeOld  bool   // the old app is gone before the new one connects
		firstNext uint32 // the first frame number after the reconnect
	}{
		"app restarted": {"host-a", true, 1},
		"app restarted, old socket not yet noticed": {"host-a", false, 1},
		"connection lost and back":                  {"host-a", true, 105},
		"replaced by its own new connection":        {"host-a", false, 105},
		"another host takes over":                   {"host-b", false, 1},
		"another host after the first has left":     {"host-b", true, 1},
	} {
		t.Run(name, func(t *testing.T) {
			st, err := store.Open(filepath.Join(t.TempDir(), "frames.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			hub, err := NewHub(HubConfig{Store: st, Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true})})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = hub.Close() })
			for _, id := range []string{"host-a", "host-b"} {
				if _, err := st.SavePairedHost(id, id, "darwin", "secret-"+id); err != nil {
					t.Fatal(err)
				}
			}
			ts := httptest.NewServer(hub.Handler())
			t.Cleanup(ts.Close)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			t.Cleanup(cancel)
			connect := func(id string) (host, frames *websocket.Conn) {
				host, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), id, "secret-"+id)
				if err != nil {
					t.Fatal(err)
				}
				go func() {
					for {
						_, raw, err := host.Read(ctx)
						if err != nil {
							return
						}
						var msg struct {
							Type    string         `json:"type"`
							Command map[string]any `json:"command"`
						}
						if json.Unmarshal(raw, &msg) == nil && msg.Type == "action" {
							ack, _ := json.Marshal(map[string]any{"type": "action_ack", "action_id": msg.Command["id"], "ok": true})
							_ = host.Write(ctx, websocket.MessageText, ack)
						}
					}
				}()
				if frames, err = dialAndAuth(t, ctx, wsURL(ts.URL, "/frames"), id, "secret-"+id); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _, _ = host.CloseNow(), frames.CloseNow() })
				return host, frames
			}
			pictures := 0
			show := func(frames *websocket.Conn, n uint32) {
				pictures++
				jpeg := makeDistinctPatternJPEG(t, pictures)
				if err := frames.Write(ctx, websocket.MessageBinary, makeBinaryFramePacket(n, 320, 200, jpeg)); err != nil {
					t.Fatal(err)
				}
				waitForCondition(t, 5*time.Second, "the frame", func() bool {
					f := hub.mailbox.Latest()
					return f != nil && bytes.Equal(f.JPEG, jpeg)
				})
			}
			click := func(x int) {
				t.Helper()
				res := hub.executor.Execute(ctx, protocol.ActionCommand{
					ID: fmt.Sprintf("click-%d", x), Kind: protocol.ActionClick, FrameID: hub.mailbox.Latest().FrameID, Args: map[string]any{"x": x, "y": 200},
				})
				if !res.OK {
					t.Fatalf("a click on frame %d was refused: %s %s", hub.mailbox.Latest().FrameID, res.Status, res.Error)
				}
			}

			host, frames := connect("host-a")
			show(frames, 104)
			click(100)
			mark := hub.executor.LastCommittedFrameID()
			if tc.closeOld {
				_, _ = frames.CloseNow(), host.CloseNow()
				waitForCondition(t, 5*time.Second, "the old host to be gone", func() bool { return !hub.IsConnected() })
			}
			_, frames = connect(tc.host)
			show(frames, tc.firstNext)
			if got := hub.mailbox.Latest().FrameID; got <= mark {
				t.Fatalf("the first picture after the reconnect is number %d, and the last action was at %d", got, mark)
			}
			click(300)
		})
	}
}

// lastCheckPasses answers the deep check of a turn, for tests about something else.
func lastCheckPasses(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if bytes.Contains(body, []byte("You are the last check")) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"no mistake found"}]},"finishReason":"STOP"}]}`+"\n\n")
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		next(w, r)
	}
}

func TestRequestFrameAsksForControlsToo(t *testing.T) {
	hc := &hostConn{hostID: "h", conn: new(websocket.Conn), writerStarted: true, writeWake: make(chan struct{}, 1)}
	if err := (&Hub{host: hc}).RequestFrame(t.Context()); err != nil {
		t.Fatal(err)
	}
	var sent []string
	for _, m := range hc.normalQueue {
		var msg map[string]any
		if err := json.Unmarshal(m.data, &msg); err != nil || len(msg) != 1 {
			t.Fatalf("%s: %v", m.data, err)
		}
		sent = append(sent, fmt.Sprint(msg["type"]))
	}
	if got := strings.Join(sent, " "); got != "request_controls request_frame" {
		t.Fatalf("sent %q", got)
	}
}

// A turn that began beside the check stays with the host that asked, like every other turn.
func TestOneGateDraftBelongsToTheHostThatAsked(t *testing.T) {
	r := startOfTurn{status: "act_now", kind: "escalate_helium", held: true}.run(t)
	r.hub.mu.RLock()
	hc := r.hub.host
	r.hub.mu.RUnlock()
	spec := r.hub.launchSpeculativeTurn(context.Background(), hc, "Open the calendar", true)
	defer spec.reject(r.hub, "test")
	if b, ok := hostBindingFromContext(spec.ctx); !ok || b.hostID != hc.hostID {
		t.Fatalf("bound to %+v, want %s", b, hc.hostID)
	}
}
