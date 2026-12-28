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
	"google.golang.org/adk/v2/session"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/fastpath"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/live"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/store"
)

func attachTestLiveSessionWithFunnel(t *testing.T, hub *Hub) *live.Session {
	t.Helper()
	proactiveOn := true
	zeroSlots := 0
	sess, err := live.Start(context.Background(), live.Config{
		Mailbox:        hub.mailbox,
		FastHandsMode:  true,
		SessionContext: hub.sessionCtx,
		FunnelConfig: &live.FunnelConfig{
			ProactiveIdle:       &proactiveOn,
			ScreenDeltaDebounce: time.Hour,
			AXDeltaDebounce:     time.Hour,
		},
		VisionRingConfig: &live.VisionRingConfig{
			Slots: &zeroSlots,
		},
		ActivePlanProvider: hub.activeCanvasPlanHeader,
		LiveStarter: func(ctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
			return &directAudioLiveSession{hub: hub}, func(yield func(*session.Event, error) bool) {
				<-ctx.Done()
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("live.Start: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	hub.mu.Lock()
	hub.session = sess
	hub.mu.Unlock()
	return sess
}

func assertAllPlanHomesRetired(t *testing.T, hub *Hub, canvas *jscanvas.Canvas, fnl *live.ReactiveFunnel) {
	t.Helper()
	// 1. Canvas cleared.
	if man := canvas.DecisionManifest(); man.Active || man.PlanHeader != "" {
		t.Fatalf("expected Canvas retired, got %+v", man)
	}
	// 2. Watcher disarmed.
	hub.canvasWatcher.mu.Lock()
	watcherArmed := hub.canvasWatcher.armed
	hub.canvasWatcher.mu.Unlock()
	if watcherArmed {
		t.Fatal("expected CanvasStageWatcher disarmed after retirement")
	}
	// 3. StandingTask cleared and stays empty on RefreshStandingTask.
	if got := hub.sessionCtx.Snapshot().StandingTask; got != "" {
		t.Fatalf("expected StandingTask cleared, got %q", got)
	}
	hub.sessionCtx.RefreshStandingTask(10 * time.Minute)
	if got := hub.sessionCtx.Snapshot().StandingTask; got != "" {
		t.Fatalf("expected RefreshStandingTask after retirement to stay empty, got %q", got)
	}
	// 4. Funnel goal cleared.
	if g := fnl.GoalSnapshot(); g.Active {
		t.Fatalf("expected Funnel goal cleared, got %+v", g)
	}
	// 5. SessionContext ActiveGoal cleared.
	if got := hub.sessionCtx.Snapshot().ActiveGoal; got != "" {
		t.Fatalf("expected ActiveGoal cleared, got %q", got)
	}
}

func TestChokepointPreservesLongStandingWorkflowWithSixTurns(t *testing.T) {
	var (
		mu       sync.Mutex
		captured string
	)
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		for _, b := range req.Input {
			if b.Type == "text" {
				captured = b.Text
			}
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"chunk_status": map[string]any{
					"choice":        "wait_more",
					"probabilities": map[string]float64{"wait_more": 0.95},
				},
				"action_kind": map[string]any{
					"choice":        "done",
					"probabilities": map[string]float64{"done": 0.95},
				},
				"is_risky":             map[string]any{"probabilities": map[string]float64{"true": 0.01}},
				"needs_verbal_answer":  map[string]any{"probabilities": map[string]float64{"true": 0.01}},
				"needs_deep_reasoning": map[string]any{"probabilities": map[string]float64{"true": 0.01}},
			},
			"usage": map[string]any{"total_input_tokens": 120},
		})
	}))
	t.Cleanup(decSrv.Close)

	decClient := decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "test-key"})
	router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{Client: decClient})
	st, err := store.Open(filepath.Join(t.TempDir(), "chokepoint-goal.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub, err := NewHub(HubConfig{
		Store:             st,
		Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		DecisionsRouter:   router,
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	const longStandingTask = "Monitor Q4 production deployment pipeline across staging and EU clusters, retry transient 503 health checks, and summarize anomalies"
	hub.sessionCtx.SetStandingTask(longStandingTask, 5*time.Minute)
	for i := 1; i <= 6; i++ {
		role := "user"
		if i%2 == 0 {
			role = "computer_use"
		}
		hub.sessionCtx.RecordTurn(
			role,
			"voice",
			fmt.Sprintf("Turn %d detailed status update %s", i, strings.Repeat("alpha_beta_gamma_", 8)),
			uint64(i),
		)
	}

	_ = hub.routeViaSingleDecisionChokepoint(
		context.Background(),
		nil,
		nil,
		0,
		hub.stopEpoch.Load(),
		"check the latest alert",
		true,
		"voice_live",
		time.Now(),
	)

	mu.Lock()
	prompt := captured
	mu.Unlock()

	wantLine := "Standing workflow: " + longStandingTask
	if !strings.Contains(prompt, wantLine) {
		t.Fatalf("expected full standing workflow line preserved in chokepoint prompt, got:\n%s", prompt)
	}
	goalIdx := strings.Index(prompt, wantLine)
	memIdx := strings.Index(prompt, "\nMemory:\n")
	if memIdx < 0 || goalIdx > memIdx {
		t.Fatalf(
			"expected Standing workflow printed above Memory:\\n, got goalIdx=%d memIdx=%d:\n%s",
			goalIdx,
			memIdx,
			prompt,
		)
	}
}

func TestRetireActivePlanEndToEnd(t *testing.T) {
	t.Run("firePartialVoiceStop", func(t *testing.T) {
		env := newCanvasStageWatcherTestEnv(t)
		hub := env.hub
		sess := attachTestLiveSessionWithFunnel(t, hub)
		fnl := sess.Funnel()
		canvas := hub.planner.JSCanvas()

		seedCode := `// PLAN: Watch inbox and dismiss notifications
// @stage:dismiss [risk=low] [repeatable=1] when: banner appears
// await click(300, 200);
return done("Watching inbox");
`
		if res, err := canvas.RunOneShot(context.Background(), jscanvas.BlockSpec{
			Producer: jscanvas.ProducerPlanner,
			Code:     seedCode,
		}); err != nil || !res.OK {
			t.Fatalf("seed canvas failed: err=%v res=%+v", err, res)
		}
		hub.sessionCtx.SetStandingTask("Watch inbox and dismiss notifications", 5*time.Minute)
		fnl.SetGoal(1, "Watch inbox and dismiss notifications", false)

		hub.canvasWatcher.mu.Lock()
		hub.canvasWatcher.armed = true
		hub.canvasWatcher.armedPlanKey = "armed-voice-stop"
		hub.canvasWatcher.mu.Unlock()

		hub.partialMu.Lock()
		hub.partialSpec.stopGen = 7
		hub.partialMu.Unlock()

		hub.firePartialVoiceStop(sess, 7, sess.TurnSeq(), hub.stopEpoch.Load())
		assertAllPlanHomesRetired(t, hub, canvas, fnl)
	})

	t.Run("canvas_watcher_idle_ttl", func(t *testing.T) {
		env := newCanvasStageWatcherTestEnv(t)
		hub := env.hub
		sess := attachTestLiveSessionWithFunnel(t, hub)
		fnl := sess.Funnel()
		canvas := hub.planner.JSCanvas()

		seedCode := `// PLAN: Watch build status and retry flakes
// @stage:retry [risk=low] [repeatable=1] when: flake appears
// await click(320, 210);
return done("Watching build");
`
		if res, err := canvas.RunOneShot(context.Background(), jscanvas.BlockSpec{
			Producer: jscanvas.ProducerPlanner,
			Code:     seedCode,
		}); err != nil || !res.OK {
			t.Fatalf("seed canvas failed: err=%v res=%+v", err, res)
		}
		hub.sessionCtx.SetStandingTask("Watch build status and retry flakes", 5*time.Minute)
		fnl.SetGoal(1, "Watch build status and retry flakes", false)

		var clockMu sync.Mutex
		now := time.Now()
		hub.clock = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}
		hub.canvasWatcher.setTimingsForTest(10*time.Millisecond, 20*time.Millisecond, 100*time.Millisecond)

		if _, err := hub.mailbox.Update(1, 320, 180, makeDistinctPatternJPEG(t, 1)); err != nil {
			t.Fatalf("mailbox.Update(1): %v", err)
		}
		// Arm the watcher on baseline frame 1.
		hub.canvasWatcher.inspect(context.Background(), false)
		hub.canvasWatcher.mu.Lock()
		armed := hub.canvasWatcher.armed
		hub.canvasWatcher.mu.Unlock()
		if !armed {
			t.Fatal("expected watcher armed on baseline frame")
		}

		// Advance clock past idleTTL and run real inspect() -> triggers canvas_stage_watcher.go:651.
		clockMu.Lock()
		now = now.Add(250 * time.Millisecond)
		clockMu.Unlock()
		hub.canvasWatcher.inspect(context.Background(), true)

		assertAllPlanHomesRetired(t, hub, canvas, fnl)
	})
}

func TestPlanDoneKeepsHeaderlessArmedStages(t *testing.T) {
	var (
		tickCalls atomic.Int32
		allowFire atomic.Bool
	)
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		tickCalls.Add(1)
		applies := 0.10
		if allowFire.CompareAndSwap(true, false) {
			applies = 0.95
		}
		answers := map[string]any{
			"is_risky":     map[string]any{"noul": 0.01},
			"slot_applies": map[string]any{"noul": applies},
		}
		if qs, ok := req["questions"].(map[string]any); ok {
			if ts, ok := qs["target_slot"].(map[string]any); ok {
				if crit, ok := ts["criteria"].(map[string]any); ok {
					var firstSlot string
					for k := range crit {
						if firstSlot == "" || k < firstSlot {
							firstSlot = k
						}
					}
					if firstSlot != "" {
						answers["target_slot"] = map[string]any{
							"choice":        firstSlot,
							"probabilities": map[string]float64{firstSlot: 0.96},
						}
					}
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": answers,
			"usage":   map[string]any{"total_input_tokens": 120},
		})
	}))
	t.Cleanup(decSrv.Close)

	decClient := decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "test-key"})
	router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{Client: decClient})
	st, err := store.Open(filepath.Join(t.TempDir(), "headerless-stages.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const localID = "headerless-host"
	const localSecret = "headerless-secret-0123456789abcdef" //gitleaks:allow
	hub, err := NewHub(HubConfig{
		Store:             st,
		Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		DecisionsRouter:   router,
		LocalHostID:       localID,
		LocalHostSecret:   localSecret,
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), localID, localSecret)
	if err != nil {
		t.Fatalf("dialAndAuth: %v", err)
	}
	t.Cleanup(func() { _ = hostWS.CloseNow() })

	go func() {
		for {
			_, raw, err := hostWS.Read(ctx)
			if err != nil {
				return
			}
			var msg map[string]any
			if json.Unmarshal(raw, &msg) != nil || msg["type"] != "action" {
				continue
			}
			cmd, _ := msg["command"].(map[string]any)
			id, _ := cmd["id"].(string)
			ack, _ := json.Marshal(map[string]any{"type": "action_ack", "action_id": id, "ok": true, "latency_ms": 1.0})
			_ = hostWS.Write(ctx, websocket.MessageText, ack)
		}
	}()
	waitForCondition(t, 2*time.Second, "host connected", func() bool {
		hub.mu.RLock()
		defer hub.mu.RUnlock()
		return hub.host != nil
	})

	sess := attachTestLiveSessionWithFunnel(t, hub)
	fnl := sess.Funnel()
	canvas := hub.planner.JSCanvas()

	// Seed a headerless Canvas (NO // PLAN: line) with TWO armed [risk=low] stages!
	seedCode := `// @stage:step_one [risk=low] [repeatable=1] when: first trigger appears
// await click(200, 200);
// @stage:step_two [risk=low] [repeatable=1] when: second trigger appears
// await click(400, 300);
return done("Armed two headerless stages");
`
	if res, err := canvas.RunOneShot(context.Background(), jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Code:     seedCode,
	}); err != nil || !res.OK {
		t.Fatalf("seed headerless stages failed: err=%v res=%+v", err, res)
	}
	if man := canvas.DecisionManifest(); man.PlanHeader != "" || !man.Active || len(man.Runs) != 2 {
		t.Fatalf("expected headerless active manifest with 2 runs, got %+v", man)
	}

	hub.sessionCtx.SetStandingTask("Handle both triggers", 5*time.Minute)
	fnl.SetGoal(1, "Handle both triggers", false)
	hub.canvasWatcher.setTimingsForTest(10*time.Millisecond, 20*time.Millisecond, 5*time.Minute)

	// Baseline frame 1 arms the watcher.
	if _, err := hub.mailbox.Update(1, 320, 180, makeDistinctPatternJPEG(t, 1)); err != nil {
		t.Fatalf("mailbox.Update(1): %v", err)
	}
	hub.canvasWatcher.inspect(ctx, false)

	// Push distinct frame 2 -> allow exactly one fire (step_one), leaving step_two armed (PlanHeader is still ""!).
	time.Sleep(15 * time.Millisecond)
	allowFire.Store(true)
	if _, err := hub.mailbox.Update(2, 320, 180, makeDistinctPatternJPEG(t, 2)); err != nil {
		t.Fatalf("mailbox.Update(2): %v", err)
	}
	waitForCondition(t, 2*time.Second, "step_one fired leaving 1 armed stage", func() bool {
		hub.canvasWatcher.inspect(ctx, false)
		return len(canvas.DecisionManifest().Runs) == 1
	})

	manAfterFirst := canvas.DecisionManifest()
	if !manAfterFirst.Active || len(manAfterFirst.Runs) != 1 {
		t.Fatalf("expected 1 remaining armed stage after first tick, got %+v", manAfterFirst)
	}
	if got := hub.sessionCtx.Snapshot().StandingTask; got != "Handle both triggers" {
		t.Fatalf("headerless remaining armed stage must NOT retire StandingTask, got %q", got)
	}
	if !fnl.GoalSnapshot().Active {
		t.Fatal("headerless remaining armed stage must NOT clear Funnel goal")
	}

	// Push distinct frame 3 -> allow second fire (step_two) -> now !DecisionManifest().Active -> retireActivePlan runs!
	time.Sleep(15 * time.Millisecond)
	allowFire.Store(true)
	if _, err := hub.mailbox.Update(3, 320, 180, makeDistinctPatternJPEG(t, 3)); err != nil {
		t.Fatalf("mailbox.Update(3): %v", err)
	}
	waitForCondition(t, 2*time.Second, "step_two fired retiring plan", func() bool {
		hub.canvasWatcher.inspect(ctx, false)
		return !canvas.DecisionManifest().Active
	})

	assertAllPlanHomesRetired(t, hub, canvas, fnl)
}

func TestFinishAdoptsCanvasPlanWithoutSuperseding(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "adopt-plan.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub, err := NewHub(HubConfig{
		Store:             st,
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	sess := attachTestLiveSessionWithFunnel(t, hub)
	fnl := sess.Funnel()
	canvas := hub.planner.JSCanvas()

	const userUtterance = "Point out anomalies and keep watching the dashboard"
	const canvasPlan = "Watch dashboard for red alerts"
	if res, err := canvas.RunOneShot(context.Background(), jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Code:     "// PLAN: " + canvasPlan + "\n",
	}); err != nil || !res.OK {
		t.Fatalf("seed canvas plan failed: err=%v res=%+v", err, res)
	}

	hub.sessionCtx.RecordTurn("user", "voice", userUtterance, 1)
	fnl.SetGoal(1, userUtterance, true) // sets PointOnly=true on both funnel and SessionContext
	hub.sessionCtx.RecordInsight(live.ContextInsight{
		Source:  "advisor:grounder",
		Summary: "Alert badge at (880, 120)",
	})

	// Finish a user-initiated turn with a standing Canvas plan.
	lease, turnCtx, ok := hub.TryBeginIdleTurn(1, userUtterance, context.Background(), time.Minute, nil)
	if !ok {
		t.Fatal("expected idle turn lease")
	}
	tr := &turnRun{
		hub:       hub,
		spec:      turnSpec{Origin: originUserFastHands, Text: userUtterance, TurnSeq: 1},
		lease:     lease,
		ctx:       turnCtx,
		startSess: sess,
		funnel:    fnl,
		turnSeq:   1,
		pointOnly: true,
	}
	tr.setCleanText(userUtterance)
	tr.finish(live.TurnResult{CompletedNormally: true, StillWatching: true}, nil)

	// 1. Funnel adopted the Canvas plan while preserving PointOnly=true.
	fg := fnl.GoalSnapshot()
	if !fg.Active || fg.Objective != canvasPlan || !fg.PointOnly || fg.ProactiveWakes != 0 {
		t.Fatalf("unexpected funnel goal after user turn finish: %+v", fg)
	}

	// 2. SessionContext user turn was NOT marked Superseded, insights NOT wiped, GoalPointOnly preserved.
	snap := hub.sessionCtx.Snapshot()
	if len(snap.Turns) == 0 || snap.Turns[0].Superseded {
		t.Fatalf("expected user turn NOT superseded by Canvas plan adoption, got %+v", snap.Turns)
	}
	if len(snap.Insights) != 1 || !strings.Contains(snap.Insights[0].Summary, "Alert badge") {
		t.Fatalf("expected SessionContext insight preserved on Canvas plan adoption, got %+v", snap.Insights)
	}
	if !snap.GoalPointOnly {
		t.Fatal("expected SessionContext.GoalPointOnly preserved")
	}

	// User-initiated AdoptCanvasPlan keeps PointOnly=true.
	fnl.AdoptCanvasPlan(3, canvasPlan, true)
	if got := fnl.GoalSnapshot(); got.ProactiveWakes != 0 || !got.PointOnly {
		t.Fatalf("expected user-initiated AdoptCanvasPlan to keep PointOnly=true, got %+v", got)
	}
}

func TestIsPassiveCanvasWatchTable(t *testing.T) {
	tests := []struct {
		name string
		code string
		want bool
	}{
		{
			name: "empty canvas",
			code: "",
			want: false,
		},
		{
			name: "header only",
			code: "// PLAN: Watch metrics dashboard passively\n",
			want: true,
		},
		{
			name: "runnable stage",
			code: "// PLAN: Watch inbox\n// @stage:dismiss [risk=low] [repeatable=1] when: banner appears\n// await click(100, 100);\nreturn done(\"armed\");\n",
			want: false,
		},
		{
			name: "two open checklist items",
			code: "// PLAN: Complete checklist\n// [ ] First step\n// [ ] Second step\n",
			want: false,
		},
		{
			name: "one open checklist item",
			code: "// PLAN: Complete checklist\n// [ ] Final step\n",
			want: true,
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			st, err := store.Open(filepath.Join(t.TempDir(), "passive-watch.db"))
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			t.Cleanup(func() { _ = st.Close() })

			hub, err := NewHub(HubConfig{
				Store:             st,
				FastHandsOverride: optStr("1"),
				STTShadowOverride: optStr("0"),
			})
			if err != nil {
				t.Fatalf("NewHub: %v", err)
			}
			t.Cleanup(func() { _ = hub.Close() })

			if tc.code != "" {
				canvas := hub.planner.JSCanvas()
				if res, err := canvas.RunOneShot(context.Background(), jscanvas.BlockSpec{
					Producer: jscanvas.ProducerPlanner,
					Code:     tc.code,
				}); err != nil || !res.OK {
					t.Fatalf("seed canvas failed: err=%v res=%+v", err, res)
				}
			}
			if got := hub.isPassiveCanvasWatch(); got != tc.want {
				t.Fatalf("isPassiveCanvasWatch() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestHubVoiceContextSecretAndSecureInputGuards(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "voice-ctx-secrets.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub, err := NewHub(HubConfig{
		Store:             st,
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	const (
		dialogSecret = "AIzaSyDialogSecret1234567890abcd" //gitleaks:allow
		windowSecret = "AIzaSyWindowSecret0987654321zyxw"
	)
	hub.sessionCtx.UpdateWorkspace("Google Chrome", "com.google.Chrome", "console.example.com", false)
	hub.sessionCtx.UpdateWindowTitle("Console " + windowSecret)

	dlg := "Confirm rotate " + dialogSecret
	hub.desktop.ApplyMeta("ax_info", desktop.MetaUpdate{
		FocusedApp: optStr("Google Chrome"),
		DialogText: &dlg,
	})

	secretBoxes := []clickdriver.Box{
		{Label: "API Secret Token", Role: "textbox", Focused: true, Secret: true},
	}
	vc := hub.voiceContext("hello", false, secretBoxes)

	// 1. Secret dialog is scrubbed.
	if strings.Contains(vc.Screen, dialogSecret) {
		t.Fatalf("VoiceContext.Screen leaked dialog secret:\n%s", vc.Screen)
	}
	if !strings.Contains(vc.Screen, `dialog="Confirm rotate [REDACTED]"`) {
		t.Fatalf("expected scrubbed dialog in VoiceContext.Screen, got:\n%s", vc.Screen)
	}
	// 2. Secret window title is scrubbed everywhere.
	if strings.Contains(vc.Screen, windowSecret) {
		t.Fatalf("VoiceContext.Screen leaked window title secret:\n%s", vc.Screen)
	}
	if !strings.Contains(vc.Screen, `window_title="Console [REDACTED]"`) {
		t.Fatalf("expected scrubbed window_title in VoiceContext.Screen, got:\n%s", vc.Screen)
	}
	// 3. Secret focused box is withheld from FocusedField.
	if strings.Contains(vc.Screen, "focused_field=") || strings.Contains(vc.Screen, "API Secret Token") {
		t.Fatalf("expected secret focused box withheld from FocusedField:\n%s", vc.Screen)
	}

	// 4. desktop.SecureInput == true withholds dialog text even before SessionContext privacy pause sync.
	secTrue := true
	plainDlg := "Enter hardware 2FA code 441299"
	hub.desktop.ApplyMeta("ax_info", desktop.MetaUpdate{
		FocusedApp:  optStr("Google Chrome"),
		DialogText:  &plainDlg,
		SecureInput: &secTrue,
	})
	vcSec := hub.voiceContext("hello", false, nil)
	if strings.Contains(vcSec.Screen, "441299") || strings.Contains(vcSec.Screen, "dialog=") ||
		strings.Contains(vcSec.Screen, "modal_open=true") {
		t.Fatalf("expected desktop SecureInput=true to withhold dialog text, got:\n%s", vcSec.Screen)
	}
}

func TestSessionLifecycleContextHooks(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "vr-wiring.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var hubRef *Hub
	hub, err := NewHub(HubConfig{
		Store:             st,
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
		SessionFactory: func(ctx context.Context, cfg live.Config) (*live.Session, error) {
			cfg.LiveStarter = func(ctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
				return &directAudioLiveSession{hub: hubRef}, func(yield func(*session.Event, error) bool) {
					<-ctx.Done()
				}, nil
			}
			return live.Start(ctx, cfg)
		},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	hubRef = hub
	t.Cleanup(func() { _ = hub.Close() })

	if err := hub.StartSession(context.Background(), false); err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	// 1. Header-only Canvas reports isPassiveCanvasWatch() == true.
	canvas := hub.planner.JSCanvas()
	if res, err := canvas.RunOneShot(context.Background(), jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Code:     "// PLAN: Watch metrics dashboard passively\n",
	}); err != nil || !res.OK {
		t.Fatalf("seed passive canvas failed: err=%v res=%+v", err, res)
	}
	if !hub.isPassiveCanvasWatch() {
		t.Fatal("expected isPassiveCanvasWatch() == true for header-only Canvas")
	}

	// 2. tryAppendLiveVoiceDirective calls ExtendGoal on SessionContext without wiping insights.
	hub.sessionCtx.SetGoal(2, "Open the Q4 report", false, nil)
	hub.sessionCtx.RecordInsight(live.ContextInsight{Source: "advisor:grounder", Summary: "Row 3 button at (400, 300)"})
	hub.setUserIntent("Open the Q4 report")
	lease, _ := hub.BeginTurn(2, "Open the Q4 report", context.Background(), time.Minute, true, nil)
	defer lease.Release()
	if !hub.tryAppendLiveVoiceDirective("and highlight row 3") {
		t.Fatal("expected tryAppendLiveVoiceDirective to succeed")
	}
	snapAfterAppend := hub.sessionCtx.Snapshot()
	if !strings.Contains(snapAfterAppend.ActiveGoal, "Open the Q4 report") ||
		!strings.Contains(snapAfterAppend.ActiveGoal, "and highlight row 3") {
		t.Fatalf("expected SessionContext.ActiveGoal extended via ExtendGoal, got %q", snapAfterAppend.ActiveGoal)
	}
	if len(snapAfterAppend.Insights) != 1 || !strings.Contains(snapAfterAppend.Insights[0].Summary, "Row 3") {
		t.Fatalf("expected ExtendGoal to preserve SessionContext insights, got %+v", snapAfterAppend.Insights)
	}

	// 3. emitAssistantTranscript records a "computer_use" turn in SessionContext.
	const notice = "Confirmation required — please approve on screen."
	hub.emitAssistantTranscript(notice)
	turns := hub.sessionCtx.Snapshot().Turns
	if len(turns) == 0 {
		t.Fatal("expected emitAssistantTranscript to record a turn in SessionContext")
	}
	lastTurn := turns[len(turns)-1]
	if lastTurn.Role != "computer_use" || lastTurn.Source != "proactive" || lastTurn.Text != notice {
		t.Fatalf("unexpected recorded assistant turn: %+v", lastTurn)
	}
}
