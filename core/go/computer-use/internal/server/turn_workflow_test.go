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
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/core/go/computer-use/internal/store"
)

type serverSwappableTracerProvider struct {
	noop.TracerProvider
	mu     sync.RWMutex
	active *serverSpanRecorder
}

func (s *serverSwappableTracerProvider) Tracer(name string, opts ...trace.TracerOption) trace.Tracer {
	return &serverSwappableTracer{hub: s}
}

type serverSwappableTracer struct {
	noop.Tracer
	hub *serverSwappableTracerProvider
}

func (t *serverSwappableTracer) Start(
	ctx context.Context,
	name string,
	opts ...trace.SpanStartOption,
) (context.Context, trace.Span) {
	t.hub.mu.RLock()
	active := t.hub.active
	t.hub.mu.RUnlock()
	if active != nil {
		active.mu.Lock()
		active.spans = append(active.spans, name)
		active.mu.Unlock()
	}
	span := noop.Span{}
	return trace.ContextWithSpan(ctx, span), span
}

var (
	serverTestTracerOnce sync.Once
	serverTestTracerHub  = &serverSwappableTracerProvider{}
)

func installServerTestTracer(t *testing.T) *serverSpanRecorder {
	t.Helper()
	serverTestTracerOnce.Do(func() {
		otel.SetTracerProvider(serverTestTracerHub)
	})
	rec := &serverSpanRecorder{}
	serverTestTracerHub.mu.Lock()
	serverTestTracerHub.active = rec
	serverTestTracerHub.mu.Unlock()
	t.Cleanup(func() {
		serverTestTracerHub.mu.Lock()
		if serverTestTracerHub.active == rec {
			serverTestTracerHub.active = nil
		}
		serverTestTracerHub.mu.Unlock()
	})
	return rec
}

type serverSpanRecorder struct {
	mu    sync.Mutex
	spans []string
}

func (p *serverSpanRecorder) names() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, len(p.spans))
	copy(out, p.spans)
	return out
}

func newTurnWorkflowTestHub(t *testing.T, geminiHandler http.HandlerFunc) (*Hub, func()) {
	t.Helper()

	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const (
		localID     = "wf-host-1"
		localSecret = "wf-host-secret-0123456789abcdef"
	)
	hub, err := NewHub(HubConfig{
		Store:           st,
		Safety:          safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		LocalHostID:     localID,
		LocalHostSecret: localSecret,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	geminiSrv := httptest.NewServer(geminiHandler)
	t.Cleanup(geminiSrv.Close)

	gClient, err := genai.NewClient(context.Background(), &genai.ClientConfig{
		APIKey:      "test-key",
		Backend:     genai.BackendGeminiAPI,
		HTTPClient:  geminiSrv.Client(),
		HTTPOptions: genai.HTTPOptions{BaseURL: geminiSrv.URL},
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}
	hub.planner = live.NewPlanner(live.Config{
		GenAIClient:    gClient,
		Mailbox:        hub.mailbox,
		Executor:       hub.executor,
		Safety:         hub.safety,
		SessionContext: hub.sessionCtx,
		HostBridge:     hub,
		Settings: func() protocol.Settings {
			s, err := st.GetSettings()
			if err != nil {
				return protocol.DefaultSettings()
			}
			return s
		},
	})
	_, _ = hub.mailbox.Update(1, 160, 100, makeValidJPEG(t))

	connectHost := func() {
		ts := httptest.NewServer(hub.Handler())
		t.Cleanup(ts.Close)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		conn, _, err := websocket.Dial(ctx, wsURL(ts.URL, "/host"), nil)
		if err != nil {
			t.Fatalf("dial /host: %v", err)
		}
		t.Cleanup(func() { _ = conn.CloseNow() })

		_, rawChal, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read challenge: %v", err)
		}
		var chal struct {
			Challenge string `json:"challenge"`
		}
		_ = json.Unmarshal(rawChal, &chal)

		helloRaw, _ := json.Marshal(map[string]any{
			"type":         "hello",
			"host_id":      localID,
			"capabilities": []string{"run_shell"},
		})
		if err := conn.Write(ctx, websocket.MessageText, helloRaw); err != nil {
			t.Fatalf("write hello: %v", err)
		}
		authRaw, _ := json.Marshal(map[string]any{
			"type":      "auth",
			"host_id":   localID,
			"signature": protocol.SignChallenge(localID, localSecret, chal.Challenge),
		})
		if err := conn.Write(ctx, websocket.MessageText, authRaw); err != nil {
			t.Fatalf("write auth: %v", err)
		}
		_, rawAck, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read auth_ok: %v", err)
		}
		if !strings.Contains(string(rawAck), "auth_ok") {
			t.Fatalf("expected auth_ok, got %s", rawAck)
		}
		waitForHostConnected(t, hub)

		var frameSeq atomic.Int64
		frameSeq.Store(1)
		go func() {
			for {
				_, raw, err := conn.Read(context.Background())
				if err != nil {
					return
				}
				var env map[string]any
				if json.Unmarshal(raw, &env) != nil {
					continue
				}
				if env["type"] == "request_frame" {
					_, _ = hub.mailbox.Update(frameSeq.Add(1), 160, 100, makeValidJPEG(t))
				}
			}
		}()
	}

	return hub, connectHost
}

func TestHubTurnWorkflowAgentEndToEndAndNoRecursion(t *testing.T) {
	// Not t.Parallel(): binds package-level swappable OTel TracerProvider to assert zero nested invoke_workflow spans.
	rec := installServerTestTracer(t)

	const secretLeak = "sk-proj-DO_NOT_LEAK_TOKEN_9876543210abcdef"
	hub, connectHost := newTurnWorkflowTestHub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(
			[]byte(
				"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Done with key " + secretLeak + "\"}]}}]}\n\n",
			),
		)
	})

	wf1 := hub.TurnWorkflowAgent()
	wf2 := hub.TurnWorkflowAgent()
	if wf1 == nil || wf1 != wf2 {
		t.Fatalf("expected cached non-nil TurnWorkflowAgent, got %v / %v", wf1, wf2)
	}
	if wf1.Name() != live.TurnWorkflowName {
		t.Fatalf("workflow name=%q, want %q", wf1.Name(), live.TurnWorkflowName)
	}

	rn, err := runner.New(runner.Config{
		AppName:           "computer_use_test",
		Agent:             wf1,
		SessionService:    session.InMemoryService(),
		AutoCreateSession: true,
	})
	if err != nil {
		t.Fatalf("runner.New: %v", err)
	}

	// 1. Without a connected host, external runner must fail cleanly with ErrNoHostConnected.
	var noHostErr error
	for _, runErr := range rn.Run(context.Background(), "u1", "s-nohost", genai.NewContentFromText("open notes", genai.RoleUser), agent.RunConfig{}) {
		if runErr != nil {
			noHostErr = runErr
		}
	}
	if !errors.Is(noHostErr, ErrNoHostConnected) {
		t.Fatalf("without host: err=%v, want ErrNoHostConnected", noHostErr)
	}

	// 2. With a connected host, execute full turn via external ADK runner.
	connectHost()
	rec.mu.Lock()
	rec.spans = nil
	rec.mu.Unlock()

	var summaries []live.TurnNodeSummary
	var finalText string
	for ev, runErr := range rn.Run(context.Background(), "u1", "s-connected", genai.NewContentFromText("summarize the screen", genai.RoleUser), agent.RunConfig{}) {
		if runErr != nil {
			t.Fatalf("runner.Run err=%v", runErr)
		}
		if ev == nil {
			continue
		}
		if s, ok := ev.Output.(live.TurnNodeSummary); ok {
			summaries = append(summaries, s)
		}
		if ev.Content != nil {
			for _, p := range ev.Content.Parts {
				if p != nil && p.Text != "" {
					finalText += p.Text
				}
			}
		}
	}

	if len(summaries) != 2 {
		t.Fatalf("expected 2 node summaries (decision_gate + helium_canvas), got %+v", summaries)
	}
	if summaries[0].Node != live.NodeDecisionGate || summaries[0].Route != live.RouteEscalateHelium {
		t.Fatalf("unexpected first summary: %+v", summaries[0])
	}
	if summaries[1].Node != live.NodeHeliumCanvas || summaries[1].Source != "planner" {
		t.Fatalf("unexpected second summary: %+v", summaries[1])
	}
	if !strings.Contains(finalText, "Done with key") {
		t.Fatalf("expected final scrubbed text content, got %q", finalText)
	}
	if strings.Contains(finalText, secretLeak) {
		t.Fatalf("unredacted secret leaked into workflow event Content: %q", finalText)
	}

	// Verify TurnLease was released cleanly.
	if snap := hub.Snapshot(); snap.Active || snap.ActiveCount != 0 {
		t.Fatalf("TurnLease not released after workflow completion: %+v", snap)
	}

	// Verify ZERO nested invoke_workflow recursion.
	spans := rec.names()
	wfCount := 0
	var hasDecision, hasHelium bool
	for _, s := range spans {
		if s == "invoke_workflow "+live.TurnWorkflowName {
			wfCount++
		}
		if s == "invoke_node "+live.NodeDecisionGate {
			hasDecision = true
		}
		if s == "invoke_node "+live.NodeHeliumCanvas {
			hasHelium = true
		}
	}
	if wfCount != 1 {
		t.Fatalf("expected exactly 1 invoke_workflow span (zero recursion), got %d in %v", wfCount, spans)
	}
	if !hasDecision || !hasHelium {
		t.Fatalf("expected both decision_gate and helium_canvas spans, got %v", spans)
	}
}

func TestHubTurnWorkflowCancelMidNode(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		interrupt func(h *Hub)
	}{
		{
			name: "StopAll_emergency_stop",
			interrupt: func(h *Hub) {
				h.StopAll("emergency_stop")
			},
		},
		{
			name: "safety_state_stopped",
			interrupt: func(h *Hub) {
				h.mu.Lock()
				h.hostSafetyState = "stopped"
				h.mu.Unlock()
				h.clearSoftYieldHold()
				h.interrupt("host_safety_stopped", scopeDropConfirms)
			},
		},
		{
			name: "handleUserYield_timeout",
			interrupt: func(h *Hub) {
				h.softYieldMu.Lock()
				h.softYieldMaxWait = 60 * time.Millisecond
				h.softYieldMu.Unlock()
				h.handleUserYield("user_yielded")
			},
		},
		{
			name: "barge_in_CancelActive",
			interrupt: func(h *Hub) {
				h.CancelActive("barge_in")
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			entered := make(chan struct{})
			releaseSrv := make(chan struct{})
			var enteredOnce sync.Once
			hub, connectHost := newTurnWorkflowTestHub(t, func(w http.ResponseWriter, r *http.Request) {
				enteredOnce.Do(func() { close(entered) })
				select {
				case <-r.Context().Done():
				case <-releaseSrv:
				}
			})
			t.Cleanup(func() { close(releaseSrv) })
			connectHost()

			rn, err := runner.New(runner.Config{
				AppName:           "computer_use_cancel_test",
				Agent:             hub.TurnWorkflowAgent(),
				SessionService:    session.InMemoryService(),
				AutoCreateSession: true,
			})
			if err != nil {
				t.Fatalf("runner.New: %v", err)
			}

			done := make(chan error, 1)
			go func() {
				var lastErr error
				for _, runErr := range rn.Run(context.Background(), "u1", "s-"+tc.name, genai.NewContentFromText("do slow task", genai.RoleUser), agent.RunConfig{}) {
					if runErr != nil {
						lastErr = runErr
					}
				}
				done <- lastErr
			}()

			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for helium_canvas to enter model call")
			}

			tc.interrupt(hub)

			select {
			case err := <-done:
				// Planner may return either context.Canceled or Cancelled=true with nil err.
				if err != nil && !errors.Is(err, context.Canceled) {
					t.Fatalf("unexpected error after %s: %v", tc.name, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("timed out waiting for workflow run to exit after %s", tc.name)
			}

			if snap := hub.Snapshot(); snap.Active || snap.ActiveCount != 0 {
				t.Fatalf("TurnLease leaked after %s: %+v", tc.name, snap)
			}
			if got := hub.executor.HoldCount(); got != 0 {
				t.Fatalf("HoldMutations leaked after %s: count=%d", tc.name, got)
			}
		})
	}
}

func TestHubTurnWorkflowPanicSafetyReleasesLeaseAndRecovers(t *testing.T) {
	t.Parallel()

	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const (
		localID     = "wf-panic-host"
		localSecret = "wf-panic-secret-0123456789abcdef" //gitleaks:allow
	)
	hub, err := NewHub(HubConfig{
		Store:           st,
		Safety:          safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		LocalHostID:     localID,
		LocalHostSecret: localSecret,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(
			[]byte(
				"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Healthy turn succeeded.\"}]}}]}\n\n",
			),
		)
	}))
	t.Cleanup(geminiSrv.Close)

	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{},"usage":{"total_input_tokens":10}}`))
	}))
	t.Cleanup(decSrv.Close)

	gClient, err := genai.NewClient(context.Background(), &genai.ClientConfig{
		APIKey:      "test-key",
		Backend:     genai.BackendGeminiAPI,
		HTTPClient:  geminiSrv.Client(),
		HTTPOptions: genai.HTTPOptions{BaseURL: geminiSrv.URL},
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}
	decClient := decisions.NewClient(decisions.Config{
		Endpoint: decSrv.URL,
		APIKey:   "test-key",
	})

	var panicSetup, panicDecision, panicHelium atomic.Bool
	hub.planner = live.NewPlanner(live.Config{
		GenAIClient:     gClient,
		DecisionsClient: decClient,
		Mailbox:         hub.mailbox,
		Executor:        hub.executor,
		Safety:          hub.safety,
		SessionContext:  hub.sessionCtx,
		HostBridge:      hub,
		Settings: func() protocol.Settings {
			s, err := st.GetSettings()
			if err != nil {
				return protocol.DefaultSettings()
			}
			return s
		},
		AXControlsProvider: func() string {
			if panicSetup.Load() {
				panic("prepare setup panic")
			}
			return ""
		},
		DecisionAXControlsProvider: func() string {
			if panicDecision.Load() {
				panic("decision_gate boom")
			}
			return ""
		},
		OnDebugEvent: func(kind string, detail map[string]any, frame []byte, frameID int64) {
			if kind == "planner_start" && panicHelium.Load() {
				panic("helium_canvas boom")
			}
		},
	})
	_, _ = hub.mailbox.Update(1, 160, 100, makeValidJPEG(t))

	// Connect host WITHOUT run_shell so decision_gate is enabled on normal turns.
	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)
	dialCtx, dialCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer dialCancel()
	conn, err := dialAndAuth(t, dialCtx, wsURL(ts.URL, "/host"), localID, localSecret)
	if err != nil {
		t.Fatalf("dialAndAuth: %v", err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	waitForHostConnected(t, hub)

	var frameSeq atomic.Int64
	frameSeq.Store(1)
	go func() {
		for {
			_, raw, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			var env map[string]any
			if json.Unmarshal(raw, &env) != nil {
				continue
			}
			if env["type"] == "request_frame" {
				_, _ = hub.mailbox.Update(frameSeq.Add(1), 160, 100, makeValidJPEG(t))
			}
		}
	}()

	rn, err := runner.New(runner.Config{
		AppName:           "computer_use_panic_test",
		Agent:             hub.TurnWorkflowAgent(),
		SessionService:    session.InMemoryService(),
		AutoCreateSession: true,
	})
	if err != nil {
		t.Fatalf("runner.New: %v", err)
	}

	assertIdleLeaseFree := func(t *testing.T, label string) {
		t.Helper()
		if snap := hub.Snapshot(); snap.Active || snap.ActiveCount != 0 {
			t.Fatalf("%s: TurnController leaked active lease: %+v", label, snap)
		}
		idleLease, _, ok := hub.TryBeginIdleTurn(
			0,
			"post_panic_probe",
			context.Background(),
			time.Second,
			nil,
		)
		if !ok {
			t.Fatalf("%s: TryBeginIdleTurn failed after panic", label)
		}
		idleLease.Release()
	}

	// 1. Setup panic inside prepareExternalWorkflowTurn -> PrepareTurn.
	panicSetup.Store(true)
	var setupErr error
	for _, runErr := range rn.Run(context.Background(), "u1", "s-setup-panic", genai.NewContentFromText("click save", genai.RoleUser), agent.RunConfig{}) {
		if runErr != nil {
			setupErr = runErr
		}
	}
	panicSetup.Store(false)
	if setupErr == nil || setupErr.Error() != "workflow node decision_gate panicked" {
		t.Fatalf("setup panic err=%v, want generic decision_gate panicked", setupErr)
	}
	assertIdleLeaseFree(t, "after setup panic")

	// 2. Panic inside decision_gate node.
	panicDecision.Store(true)
	var decErr error
	for _, runErr := range rn.Run(context.Background(), "u1", "s-dec-panic", genai.NewContentFromText("click save", genai.RoleUser), agent.RunConfig{}) {
		if runErr != nil {
			decErr = runErr
		}
	}
	panicDecision.Store(false)
	if decErr == nil || decErr.Error() != "workflow node decision_gate panicked" {
		t.Fatalf("decision_gate panic err=%v, want generic decision_gate panicked", decErr)
	}
	assertIdleLeaseFree(t, "after decision_gate panic")

	// 3. Panic inside helium_canvas node.
	panicHelium.Store(true)
	var helErr error
	for _, runErr := range rn.Run(context.Background(), "u1", "s-hel-panic", genai.NewContentFromText("summarize the screen", genai.RoleUser), agent.RunConfig{}) {
		if runErr != nil {
			helErr = runErr
		}
	}
	panicHelium.Store(false)
	if helErr == nil || helErr.Error() != "workflow node helium_canvas panicked" {
		t.Fatalf("helium_canvas panic err=%v, want generic helium_canvas panicked", helErr)
	}
	assertIdleLeaseFree(t, "after helium_canvas panic")

	// 4. Subsequent healthy turn succeeds cleanly.
	var finalText string
	for ev, runErr := range rn.Run(context.Background(), "u1", "s-healthy", genai.NewContentFromText("summarize the screen", genai.RoleUser), agent.RunConfig{}) {
		if runErr != nil {
			t.Fatalf("healthy turn err=%v", runErr)
		}
		if ev != nil && ev.Content != nil {
			for _, p := range ev.Content.Parts {
				if p != nil {
					finalText += p.Text
				}
			}
		}
	}
	if !strings.Contains(finalText, "Healthy turn succeeded.") {
		t.Fatalf("subsequent healthy turn text=%q, want Healthy turn succeeded.", finalText)
	}
	assertIdleLeaseFree(t, "after healthy turn")
}
