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

package live

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/host/cdp"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
)

type multiTabBrowserActor struct {
	tabs      []cdp.InspectedTab
	tabsErr   error
	tabsCalls atomic.Int32
	actCalls  atomic.Int32
}

func (m *multiTabBrowserActor) InspectTabs(context.Context) ([]cdp.InspectedTab, error) {
	m.tabsCalls.Add(1)
	if m.tabsErr != nil {
		return nil, m.tabsErr
	}
	return m.tabs, nil
}

func (m *multiTabBrowserActor) InspectText(context.Context, int, int) (cdp.InspectedTab, string, error) {
	if len(m.tabs) > 0 {
		return m.tabs[0], "tab text", nil
	}
	return cdp.InspectedTab{}, "", nil
}

func (m *multiTabBrowserActor) InspectDOM(
	context.Context,
	int,
	string,
	int,
) (cdp.InspectedTab, []cdp.InspectedDOMItem, error) {
	if len(m.tabs) > 0 {
		return m.tabs[0], nil, nil
	}
	return cdp.InspectedTab{}, nil, nil
}

func (m *multiTabBrowserActor) ExecuteDOMBatch(
	ctx context.Context,
	tabIdx int,
	ops []cdp.BrowserActOp,
) (cdp.BrowserActResult, error) {
	m.actCalls.Add(1)
	return cdp.BrowserActResult{OK: true, Completed: len(ops), Total: len(ops)}, nil
}

// Item 1 (P0): browser_act must ALWAYS resolve target tab Title+URL before
// EvaluateHardDenyFloor even when SafetyProbe is false (ChecksDisabled=true),
// and pick the Visible tab when tab_index is omitted (< 0).
func TestHandleBrowserActHardDeniesPasswordVaultWithSafetyProbeOffAndVisibleTab1(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		title string
		url   string
	}{
		{"onepassword_visible_tab1", "1Password Vault", "https://my.1password.com/vault"},
		{"chrome_passwords_visible_tab1", "Passwords", "chrome://settings/passwords"},
		{"edge_wallet_passwords_visible_tab1", "Wallet Passwords", "edge://wallet/passwords"},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bi := &multiTabBrowserActor{
				tabs: []cdp.InspectedTab{
					{Index: 0, Title: "Release Notes", URL: "https://docs.example.test/notes", Visible: false},
					{Index: 1, Title: tc.title, URL: tc.url, Visible: true},
				},
			}
			bridge := &fakePlannerBridge{}
			// SafetyProbe: false -> ChecksDisabled: true; hard-deny floor must still fire.
			eng := safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true})
			exec := actions.NewExecutor(actions.Config{Bridge: bridge, Safety: eng})
			r := NewPlanner(Config{Executor: exec, Safety: eng})

			out, mutated := r.handleBrowserActTool(context.Background(), bi, map[string]any{
				"ops": []any{
					map[string]any{"op": "fill", "selector": "#search", "value": "secret"},
				},
			})
			if ok, _ := out["ok"].(bool); ok {
				t.Fatalf("expected password vault browser_act fill to be hard-denied, got %+v", out)
			}
			if blocked, _ := out["blocked"].(bool); !blocked {
				t.Fatalf("expected blocked=true on password vault tab, got %+v", out)
			}
			if mutated || bi.actCalls.Load() != 0 {
				t.Fatalf(
					"expected 0 DOM mutations/calls on blocked vault tab, mutated=%v calls=%d",
					mutated,
					bi.actCalls.Load(),
				)
			}

			// Click op on the same visible vault tab must also be refused.
			outClick, mutatedClick := r.handleBrowserActTool(context.Background(), bi, map[string]any{
				"ops": []any{
					map[string]any{"op": "click", "selector": "button.reveal", "text": "Reveal"},
				},
			})
			if ok, _ := outClick["ok"].(bool); ok || outClick["blocked"] != true {
				t.Fatalf("expected password vault browser_act click to be hard-denied, got %+v", outClick)
			}
			if mutatedClick || bi.actCalls.Load() != 0 {
				t.Fatalf("expected 0 DOM calls after blocked click, calls=%d", bi.actCalls.Load())
			}
		})
	}

	// Fix #7: Fail-closed when InspectTabs errors/times out on mutating ops.
	t.Run("fail_closed_when_inspect_tabs_errors", func(t *testing.T) {
		t.Parallel()
		bi := &multiTabBrowserActor{
			tabsErr: context.DeadlineExceeded,
		}
		bridge := &fakePlannerBridge{}
		eng := safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true})
		exec := actions.NewExecutor(actions.Config{Bridge: bridge, Safety: eng})
		r := NewPlanner(Config{Executor: exec, Safety: eng})

		out, mutated := r.handleBrowserActTool(context.Background(), bi, map[string]any{
			"ops": []any{
				map[string]any{"op": "fill", "selector": "#pw", "value": "secret"},
			},
		})
		if ok, _ := out["ok"].(bool); ok || out["blocked"] != true || mutated || bi.actCalls.Load() != 0 {
			t.Fatalf(
				"expected fail-closed block when InspectTabs errors on mutating op, got out=%+v mutated=%v calls=%d",
				out,
				mutated,
				bi.actCalls.Load(),
			)
		}
		// Read-only scroll/wait_for is allowed even if InspectTabs fails.
		outRO, _ := r.handleBrowserActTool(context.Background(), bi, map[string]any{
			"ops": []any{
				map[string]any{"op": "wait_for", "selector": "#ready", "timeout_ms": 100},
			},
		})
		if ok, _ := outRO["ok"].(bool); !ok {
			t.Fatalf("expected read-only wait_for allowed despite InspectTabs error, got %+v", outRO)
		}
	})
}

// Item 4 (P1): run_shell enforces safety hard-deny and derives allowSudo from
// safetyEng.AllowSudo() && SafetyModeMinimal.
func TestRunShellAllowSudoGating(t *testing.T) {
	t.Parallel()

	t.Run("run_shell_denies_sudo_when_not_minimal_allow_sudo", func(t *testing.T) {
		t.Parallel()
		bridge := &fakePlannerBridge{}
		eng := safety.NewEngine(safety.EngineConfig{
			ProbeEnabled: false,
			SafetyMode:   protocol.SafetyModeStandard,
		})
		eng.SetAllowSudo(true) // AllowSudo=true but Mode!=Minimal -> sudo must remain blocked!
		exec := actions.NewExecutor(actions.Config{Bridge: bridge, Safety: eng})
		r := NewPlanner(Config{Executor: exec, Safety: eng})

		out, mutated, gated := r.dispatchToolCallWithMemory(context.Background(), "run_shell", map[string]any{
			"command": "sudo apt-get update",
		}, "Update packages", false, 1, &turnWorkingMemory{})
		if ok, _ := out["ok"].(bool); ok || !gated {
			t.Fatalf("expected sudo blocked in Standard mode, got out=%+v gated=%v", out, gated)
		}
		if mutated || len(bridge.cmds) != 0 {
			t.Fatalf("expected 0 host commands when sudo blocked, got %d", len(bridge.cmds))
		}
	})

	t.Run("run_shell_allows_sudo_only_when_minimal_and_allow_sudo", func(t *testing.T) {
		t.Parallel()
		bridge := &fakePlannerBridge{}
		eng := safety.NewEngine(safety.EngineConfig{
			ProbeEnabled:   false,
			ChecksDisabled: true,
			SafetyMode:     protocol.SafetyModeMinimal,
		})
		eng.SetAllowSudo(true)
		exec := actions.NewExecutor(actions.Config{Bridge: bridge, Safety: eng})
		r := NewPlanner(Config{Executor: exec, Safety: eng})

		out, _, gated := r.dispatchToolCallWithMemory(context.Background(), "run_shell", map[string]any{
			"command": "sudo echo ok",
		}, "Run echo", false, 1, &turnWorkingMemory{})
		if gated {
			t.Fatalf("expected sudo permitted in Minimal+AllowSudo mode, got out=%+v", out)
		}
		if len(bridge.cmds) != 1 {
			t.Fatalf("expected 1 run_shell command dispatched, got %d", len(bridge.cmds))
		}
	})
}

// Item 7 (P1): StepRunner handoff must drain pending directives on ANY handoff
// reason and apply replacement/retraction semantics rather than blindly concatenating.
func TestStepRunnerHandoffDirectivesCorrectionAndRetraction(t *testing.T) {
	t.Run("helper_replacement_and_retraction_semantics", func(t *testing.T) {
		t.Parallel()
		dirs := []TurnDirective{
			{Kind: DirectiveAppend, CleanGoalText: "open built", PromptText: "open built"},
			{
				Kind:          DirectiveCorrection,
				OriginalText:  "open built",
				CleanGoalText: "open build",
				PromptText:    "[LIVE ASR CORRECTION] \"open build\"",
			},
			{Kind: DirectiveAppend, CleanGoalText: "background chatter", PromptText: "background chatter"},
			{
				Kind:         DirectiveRetraction,
				OriginalText: "background chatter",
				PromptText:   "[LIVE ASR RETRACTION] \"background chatter\"",
			},
		}
		base, revs, notes, merged := applyLiveActorHandoffDirectives("start task", dirs)
		if base != "start task" {
			t.Fatalf("unexpected baseGoal %q", base)
		}
		if len(revs) != 1 || revs[0] != "open build" {
			t.Fatalf("expected revisions=[open build], got %v", revs)
		}
		if merged != "start task open build" {
			t.Fatalf("expected clean merged goal without retracted/uncorrected tokens, got %q", merged)
		}
		if len(notes) != 2 {
			t.Fatalf("expected 2 prompt notes for correction+retraction, got %v", notes)
		}
	})

	t.Run("helper_replaces_base_goal_directly", func(t *testing.T) {
		t.Parallel()
		dirs := []TurnDirective{
			{
				Kind:          DirectiveCorrection,
				OriginalText:  "open built",
				CleanGoalText: "open build",
				PromptText:    "[LIVE ASR CORRECTION]",
			},
		}
		base, revs, _, merged := applyLiveActorHandoffDirectives("open built", dirs)
		if base != "open build" || len(revs) != 0 || merged != "open build" {
			t.Fatalf(
				"expected baseGoal directly replaced without concatenation, got base=%q revs=%v merged=%q",
				base,
				revs,
				merged,
			)
		}
	})
}

// Item 12 & Bug #2: Step-1 open_url must not prematurely short-circuit to "Done."
// without Decisions outcome confirmation, and QuestionOnly suppresses step_done /
// monitor->COMPLETE / done=true until a text answer is emitted.
func TestOpenURLStep1NoPrematureExitAndQuestionOnlySuppressesDone(t *testing.T) {
	t.Parallel()

	t.Run("step1_open_url_advances_to_step2_without_confirmed_outcome", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 640, 400, makeTestPatternJPEG(t, 160, 100, 1))
		var fseq atomic.Int64
		fseq.Store(1)
		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				n := fseq.Add(1)
				_, _ = mb.Update(n, 640, 400, makeTestPatternJPEG(t, 160, 100, 10+int(n%20)))
			},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		r := NewPlanner(Config{Mailbox: mb, Executor: exec})
		var calls atomic.Int32
		r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			if calls.Add(1) == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{
								FunctionCall: &genai.FunctionCall{
									Name: "run_js",
									Args: map[string]any{
										"code": `await openUrl("https://github.com/google/adk-go");`,
										"done": true,
									},
								},
							}},
						},
					}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("It uses RunLive in internal/live.")},
					},
				}},
			}, nil
		}

		res, err := r.RunTurnWithOptions(
			context.Background(),
			"Go to github.com and find how it uses ADK",
			TurnOptions{},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if calls.Load() != 2 {
			t.Fatalf(
				"expected Step-1 open_url without verifier confirmation to advance to Step 2, got calls=%d res=%+v",
				calls.Load(),
				res,
			)
		}
		if !strings.Contains(res.Text, "RunLive") {
			t.Fatalf("expected Step-2 text answer, got %q", res.Text)
		}
	})

	t.Run("step1_open_url_fast_exits_when_verifier_confirms_achieved", func(t *testing.T) {
		t.Parallel()
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(
				[]byte(
					`{"answers":{"goal_visibly_achieved":{"noul":0.96},"action_missed_or_no_effect":{"noul":0.02},"needs_stronger_model":{"noul":0.05}}}`,
				),
			)
		}))
		defer decSrv.Close()

		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 640, 400, makeTestPatternJPEG(t, 160, 100, 1))
		var fseq atomic.Int64
		fseq.Store(1)
		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				n := fseq.Add(1)
				_, _ = mb.Update(n, 640, 400, makeTestPatternJPEG(t, 160, 100, 10+int(n%20)))
			},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		r := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			DecisionsClient: decisions.NewClient(decisions.Config{
				APIKey:   "test-key",
				Endpoint: decSrv.URL,
			}),
		})
		var calls atomic.Int32
		r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			calls.Add(1)
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{
							FunctionCall: &genai.FunctionCall{
								Name: "run_js",
								Args: map[string]any{"code": `await openUrl("https://github.com");`, "done": true},
							},
						}},
					},
				}},
			}, nil
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Open github.com", TurnOptions{})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if calls.Load() != 1 || !res.CompletedNormally {
			t.Fatalf(
				"expected verified single-goal open_url to fast-exit in 1 step, got calls=%d res=%+v",
				calls.Load(),
				res,
			)
		}
	})

	t.Run("question_only_suppresses_step_done_and_open_url_done", func(t *testing.T) {
		t.Parallel()
		var stepDoneCalls atomic.Int32
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Questions map[string]any `json:"questions"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			if _, ok := req.Questions["step_done"]; ok {
				stepDoneCalls.Add(1)
				_, _ = w.Write(
					[]byte(
						`{"answers":{"step_done":{"noul":0.99},"goal_progress":{"score":2},"obstacle_visible":{"choice":"none","choice_probability":0.99}}}`,
					),
				)
				return
			}
			_, _ = w.Write(
				[]byte(
					`{"answers":{"goal_visibly_achieved":{"noul":0.99},"action_missed_or_no_effect":{"noul":0.01},"needs_stronger_model":{"noul":0.01}}}`,
				),
			)
		}))
		defer decSrv.Close()

		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 640, 400, makeTestPatternJPEG(t, 160, 100, 1))
		var fseq atomic.Int64
		fseq.Store(1)
		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				n := fseq.Add(1)
				_, _ = mb.Update(n, 640, 400, makeTestPatternJPEG(t, 160, 100, 10+int(n%20)))
			},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		r := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			DecisionsClient: decisions.NewClient(decisions.Config{
				APIKey:   "test-key",
				Endpoint: decSrv.URL,
			}),
		})
		var calls atomic.Int32
		r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			if calls.Add(1) == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{
								FunctionCall: &genai.FunctionCall{
									Name: "run_js",
									Args: map[string]any{
										"code": `await openUrl("https://github.com/google/adk-go");`,
										"done": true,
									},
								},
							}},
						},
					}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("The repo has 42 open PRs.")},
					},
				}},
			}, nil
		}

		res, err := r.RunTurnWithOptions(
			context.Background(),
			"Go into github.com and check open PR count",
			TurnOptions{QuestionOnly: true},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if calls.Load() != 2 {
			t.Fatalf("expected QuestionOnly turn to reach Step 2 text answer, got calls=%d res=%+v", calls.Load(), res)
		}
		if stepDoneCalls.Load() != 0 {
			t.Fatalf("expected 0 step_done calls on QuestionOnly turn, got %d", stepDoneCalls.Load())
		}
		if !strings.Contains(res.Text, "42 open PRs") {
			t.Fatalf("expected text answer on Step 2, got %q", res.Text)
		}
	})

	t.Run("ai_rubrics_reject_unanswered_info_finding", func(t *testing.T) {
		t.Parallel()
		for _, payload := range [][]byte{plannerStepDoneQuestionsCompact, plannerStepOutcomeQuestionsCompact} {
			var parsed map[string]any
			if err := json.Unmarshal(payload, &parsed); err != nil {
				t.Fatalf("invalid Decisions JSON rubric: %v\n%s", err, string(payload))
			}
		}
		if !strings.Contains(string(plannerStepDoneQuestionsCompact), "answered in text") {
			t.Fatal("expected step_done rubric to instruct AI not to complete unanswered info-finding requests")
		}
		monSys, _ := buildSupervisorSystemAndUser("monitor", "Find the release tag", "")
		if !strings.Contains(monSys, "answered in text") {
			t.Fatal("expected monitor prompt to instruct AI not to emit COMPLETE for unanswered info-finding requests")
		}
	})
}

// Fix #10: Retraction stripping on baseGoal in both applyLiveActorHandoffDirectives
// and absorbLiveDirectives handles startup-buffered noise retractions cleanly.
func TestRetractionStripsLastOccurrenceFromBaseGoal(t *testing.T) {
	t.Parallel()

	// Unit tests for stripLastDirectiveOccurrence (including word-boundary safety).
	if got, ok := stripLastDirectiveOccurrence(
		"open settings background noise",
		"background noise",
	); !ok ||
		got != "open settings" {
		t.Fatalf("strip suffix = (%q, %v), want (%q, true)", got, ok, "open settings")
	}
	if got, ok := stripLastDirectiveOccurrence("hey open settings hey", "hey"); !ok || got != "hey open settings" {
		t.Fatalf("strip last duplicate = (%q, %v), want (%q, true)", got, ok, "hey open settings")
	}
	if got, ok := stripLastDirectiveOccurrence("open document", "um"); ok || got != "open document" {
		t.Fatalf("must not strip inside word 'document': got (%q, %v)", got, ok)
	}

	// applyLiveActorHandoffDirectives strips startup-buffered noise from baseGoal.
	newBase, revs, notes, merged := applyLiveActorHandoffDirectives(
		"open settings random hallway chatter",
		[]TurnDirective{{
			Kind:         DirectiveRetraction,
			OriginalText: "random hallway chatter",
			PromptText:   "[LIVE ASR RETRACTION] Ignore noise.",
		}},
	)
	if newBase != "open settings" || merged != "open settings" || len(revs) != 0 || len(notes) != 1 {
		t.Fatalf("unexpected handoff retraction: base=%q merged=%q revs=%v notes=%v", newBase, merged, revs, notes)
	}

	// absorbLiveDirectives strips startup-buffered noise from baseGoal mid-turn and updates SessionContext.
	sctx := NewSessionContext()
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestPatternJPEG(t, 320, 200, 1))
	bridge := &fakePlannerBridge{
		onSend: func(_ protocol.ActionCommand) {
			_, _ = mb.Update(2, 320, 200, makeTestPatternJPEG(t, 320, 200, 25))
		},
	}
	exec := actions.NewExecutor(actions.Config{
		Bridge:       bridge,
		Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
	})
	var (
		retractMu        sync.Mutex
		retractedCumGoal string
	)
	r := NewPlanner(Config{
		Mailbox:        mb,
		HostBridge:     bridge,
		Executor:       exec,
		SessionContext: sctx,
		OnDebugEvent: func(kind string, detail map[string]any, _ []byte, _ int64) {
			if kind == "live_voice_retraction" {
				retractMu.Lock()
				retractedCumGoal, _ = detail["cumulative_goal"].(string)
				retractMu.Unlock()
			}
		},
	})
	r.skipFastCleanAuditInTest = true

	var step atomic.Int32
	r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		if step.Add(1) == 1 {
			// Inject retraction for noise that was merged into baseGoal at startup.
			r.RetractDirectiveForGen(r.currentTurnGen(), "random hallway chatter")
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{
							FunctionCall: &genai.FunctionCall{Name: "click", Args: map[string]any{"x": 200, "y": 200}},
						}},
					},
				}},
			}, nil
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{
				Content: genai.NewContentFromText("Opened settings.", genai.RoleModel),
			}},
		}, nil
	}

	if _, err := r.RunTurnWithOptions(
		context.Background(),
		"open settings random hallway chatter",
		TurnOptions{},
	); err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	retractMu.Lock()
	gotGoal := retractedCumGoal
	retractMu.Unlock()
	if gotGoal != "open settings" {
		t.Fatalf("expected absorbLiveDirectives retraction to strip baseGoal to %q, got %q", "open settings", gotGoal)
	}
}
