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
	"bytes"
	"context"
	"fmt"
	"io"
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
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
)

type quickGateCfg struct {
	quickAns func(n int32) (int, string, time.Duration) // status, body, delay
	otherAns string
	sup      func(ctx context.Context, n int32, mode string, frame []byte) string
	plan     func(n int32, contents []*genai.Content, mb *FrameMailbox) []*genai.Part
	onSend   func(protocol.ActionCommand)
	deep     bool
	goal     string
	session  *SessionContext
}

type quickGateOut struct {
	res      TurnResult
	supModes []string
	supAt    []time.Duration
	quickN   int32
	planN    int32
	took     time.Duration
}

func runQuickGate(t *testing.T, c quickGateCfg) quickGateOut {
	t.Helper()
	var qn atomic.Int32
	if c.otherAns == "" {
		c.otherAns = `{"answers":{"on_track":{"noul":0.5},"wrong_window_or_stuck":{"noul":0.05}}}`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(string(body), `"moves_ok"`) {
			st, ans, d := c.quickAns(qn.Add(1))
			time.Sleep(d)
			w.WriteHeader(st)
			_, _ = w.Write([]byte(ans))
			return
		}
		_, _ = w.Write([]byte(c.otherAns))
	}))
	defer srv.Close()
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))
	var seq atomic.Int64
	seq.Store(1)
	bridge := &fakePlannerBridge{onSend: func(cmd protocol.ActionCommand) {
		if c.onSend != nil {
			c.onSend(cmd)
		}
		n := seq.Add(1)
		mb.TriggerPushAfter(n - 1)
		_, _ = mb.Update(n, 160, 100, makeTestPatternJPEG(t, 160, 100, int(n%90)+1))
	}}
	r := NewPlanner(Config{
		Mailbox: mb, HostBridge: bridge, SessionContext: c.session,
		Executor: actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		}),
		DecisionsClient: decisions.NewClient(decisions.Config{APIKey: "test-key", Endpoint: srv.URL}),
	})
	var out quickGateOut
	var mu sync.Mutex
	var sn, pn atomic.Int32
	start := time.Now()
	r.supervisorFn = func(ctx context.Context, mode, _ string, frame []byte, _ string) (string, error) {
		mu.Lock()
		out.supModes = append(out.supModes, mode)
		out.supAt = append(out.supAt, time.Since(start).Round(10*time.Millisecond))
		mu.Unlock()
		return c.sup(ctx, sn.Add(1), mode, frame), ctx.Err()
	}
	r.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		parts := c.plan(pn.Add(1), contents, mb)
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: parts}}},
		}, nil
	}
	if c.goal == "" {
		c.goal = "Draw four boxes and label them"
	}
	res, err := r.RunTurnWithOptions(context.Background(), c.goal, TurnOptions{DeepReasoning: c.deep})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	out.res, out.quickN, out.planN, out.took = res, qn.Load(), pn.Load(), time.Since(start).Round(10*time.Millisecond)
	return out
}

func quickGateQuick(moves, fin string) string {
	return `{"answers":{"moves_ok":{"noul":` + moves + `},"finished":{"noul":` + fin + `},"kind":{"choice":"missing"}}}`
}

func quickGateSleep(ctx context.Context, d time.Duration) {
	select {
	case <-time.After(d):
	case <-ctx.Done():
	}
}

func quickGateClick(n int32) []*genai.Part {
	x := 40 + int(n)*90
	return []*genai.Part{clickBatch(fmt.Sprintf("await click(%d, 200); await click(%d, 600);", x, x))}
}

func quickGateHasText(contents []*genai.Content, s string) bool {
	for _, c := range contents {
		for _, p := range c.Parts {
			if strings.Contains(p.Text, s) {
				return true
			}
		}
	}
	return false
}

// 1. Guidance is dropped whenever the planner acts before the supervisor answers.
func TestQuickGateGuidanceLost(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("slow: scripted model delays")
	}
	var seen atomic.Bool
	var firstAt atomic.Int32
	o := runQuickGate(t, quickGateCfg{
		deep: true,
		quickAns: func(int32) (int, string, time.Duration) {
			return 200, quickGateQuick("0.02", "0.02"), 100 * time.Millisecond
		},
		sup: func(ctx context.Context, _ int32, mode string, _ []byte) string {
			quickGateSleep(ctx, 900*time.Millisecond)
			if mode == "audit" {
				return "COMPLETE"
			}
			return "GUIDANCE: use the rectangle tool instead"
		},
		plan: func(n int32, contents []*genai.Content, _ *FrameMailbox) []*genai.Part {
			if quickGateHasText(contents, "rectangle tool instead") {
				firstAt.CompareAndSwap(0, n)
				seen.Store(true)
			}
			time.Sleep(600 * time.Millisecond)
			if n <= 8 {
				return quickGateClick(n)
			}
			return []*genai.Part{genai.NewPartFromText("Done drawing.")}
		},
	})
	t.Logf(
		"guidance_first_seen_by_planner_call=%d (reply is call 9) reached=%v supervisor=%v at=%v quick=%d steps=%d",
		firstAt.Load(),
		seen.Load(),
		o.supModes,
		o.supAt,
		o.quickN,
		o.res.Steps,
	)
	if !seen.Load() {
		t.Error("supervisor guidance never reached the planner")
	}
}

// 2. Decision API down: supervisor call on every step.
func TestQuickGateDecisionsDown(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("slow: scripted model delays")
	}
	o := runQuickGate(t, quickGateCfg{
		deep:     true,
		quickAns: func(int32) (int, string, time.Duration) { return 503, `{}`, 20 * time.Millisecond },
		sup: func(ctx context.Context, _ int32, mode string, _ []byte) string {
			quickGateSleep(ctx, 500*time.Millisecond)
			if mode == "audit" {
				return "COMPLETE"
			}
			return "OK"
		},
		plan: func(n int32, _ []*genai.Content, _ *FrameMailbox) []*genai.Part {
			time.Sleep(600 * time.Millisecond)
			if n <= 9 {
				return quickGateClick(n)
			}
			return []*genai.Part{genai.NewPartFromText("Done drawing.")}
		},
	})
	t.Logf("supervisor calls=%d %v steps=%d", len(o.supModes), o.supModes, o.res.Steps)
	if len(o.supModes) > 4 {
		t.Error("supervisor ran on almost every step while the decision model was down")
	}
}

// 3. Resolved guidance never clears: approval refused, audit repeated on the same screen.
func TestQuickGateStickyGuidance(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("slow: scripted model delays")
	}
	for _, fin := range []string{"0.99", "0.92"} {
		o := runQuickGate(t, quickGateCfg{
			deep: true,
			quickAns: func(n int32) (int, string, time.Duration) {
				if n <= 2 {
					return 200, quickGateQuick("0.02", "0.02"), 20 * time.Millisecond
				}
				return 200, quickGateQuick("0.99", fin), 20 * time.Millisecond
			},
			sup: func(ctx context.Context, _ int32, mode string, _ []byte) string {
				if mode == "monitor" {
					quickGateSleep(ctx, 100*time.Millisecond)
					return "GUIDANCE: box 3 is missing"
				}
				quickGateSleep(ctx, 1500*time.Millisecond)
				return "COMPLETE"
			},
			plan: func(n int32, _ []*genai.Content, _ *FrameMailbox) []*genai.Part {
				time.Sleep(400 * time.Millisecond)
				switch {
				case n <= 3:
					return quickGateClick(n)
				}
				time.Sleep(1600 * time.Millisecond) // the overlapped audit answers first
				return []*genai.Part{genai.NewPartFromText("All four boxes are drawn.")}
			},
		})
		t.Logf("finished=%s supervisor=%v at=%v took=%v steps=%d", fin, o.supModes, o.supAt, o.took, o.res.Steps)
		if len(o.supModes) > 3 {
			t.Error("resolved guidance kept triggering audits")
		}
	}
}

// 4. After one veto the audit runs on every finished-looking step though its COMPLETE is ignored.
func TestQuickGateAuditAfterVeto(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("slow: scripted model delays")
	}
	o := runQuickGate(t, quickGateCfg{
		deep: true,
		quickAns: func(n int32) (int, string, time.Duration) {
			if n == 1 {
				return 200, quickGateQuick("0.97", "0.50"), 20 * time.Millisecond
			}
			return 200, quickGateQuick("0.99", "0.92"), 20 * time.Millisecond
		},
		sup: func(ctx context.Context, n int32, mode string, _ []byte) string {
			quickGateSleep(ctx, 300*time.Millisecond)
			if n == 1 {
				return "CONTINUE: label box 4"
			}
			return "COMPLETE"
		},
		plan: func(n int32, _ []*genai.Content, _ *FrameMailbox) []*genai.Part {
			time.Sleep(500 * time.Millisecond)
			switch n {
			case 1, 3, 4, 5:
				return quickGateClick(n)
			}
			return []*genai.Part{genai.NewPartFromText("All four boxes are labelled.")}
		},
	})
	t.Logf("supervisor=%v at=%v took=%v steps=%d", o.supModes, o.supAt, o.took, o.res.Steps)
	if len(o.supModes) < 2 {
		t.Error("no audit after the veto")
	}
}

// 5. Screen changes after the approval: exit audit is skipped on the old frame.
func TestQuickGateScreenChangedAfterApproval(t *testing.T) {
	t.Parallel()
	banner := makeTestJPEG(t, 160, 100, 7)
	var sawBanner atomic.Bool
	o := runQuickGate(t, quickGateCfg{
		deep: true, goal: "Submit the expense form",
		quickAns: func(int32) (int, string, time.Duration) {
			return 200, quickGateQuick("0.99", "0.99"), 20 * time.Millisecond
		},
		sup: func(ctx context.Context, _ int32, _ string, frame []byte) string {
			if bytes.Equal(frame, banner) {
				sawBanner.Store(true)
				return "CONTINUE: a 503 error banner is visible, click Retry"
			}
			return "COMPLETE"
		},
		plan: func(n int32, _ []*genai.Content, mb *FrameMailbox) []*genai.Part {
			if n == 1 {
				return quickGateClick(1)
			}
			if n == 2 {
				time.Sleep(700 * time.Millisecond) // the save fails while the planner is writing
				_, _ = mb.Update(1000, 160, 100, banner)
				time.Sleep(100 * time.Millisecond)
			}
			return []*genai.Part{genai.NewPartFromText("The form is submitted.")}
		},
	})
	t.Logf(
		"audit_saw_error_banner=%v supervisor=%v text=%q steps=%d normal=%v",
		sawBanner.Load(),
		o.supModes,
		o.res.Text,
		o.res.Steps,
		o.res.CompletedNormally,
	)
	if !sawBanner.Load() {
		t.Error("an approval of an old screen skipped the audit")
	}
}

// 6. The quick check answers after the planner started its batch: the supervisor judges a half-done screen.
func TestQuickGateHalfDoneFrame(t *testing.T) {
	t.Parallel()
	var inBatch atomic.Bool
	var judged, wrongFrame atomic.Int32
	var plannerFrame atomic.Pointer[[]byte]
	var vetoLike atomic.Bool
	o := runQuickGate(t, quickGateCfg{
		deep: true,
		quickAns: func(n int32) (int, string, time.Duration) {
			return 200, quickGateQuick("0.99", "0.92"), 1000 * time.Millisecond
		},
		onSend: func(cmd protocol.ActionCommand) {
			if cmd.Kind == protocol.ActionClick {
				inBatch.Store(true)
				time.Sleep(700 * time.Millisecond)
			}
		},
		sup: func(ctx context.Context, _ int32, mode string, frame []byte) string {
			if pf := plannerFrame.Load(); pf != nil && !bytes.Equal(frame, *pf) {
				wrongFrame.Add(1)
			}
			if inBatch.Load() {
				judged.Add(1)
				quickGateSleep(ctx, 300*time.Millisecond)
				return "CONTINUE: box 4 is missing, draw it"
			}
			return "COMPLETE"
		},
		plan: func(n int32, contents []*genai.Content, mb *FrameMailbox) []*genai.Part {
			pf := append([]byte(nil), mb.Latest().JPEG...)
			plannerFrame.Store(&pf)
			if quickGateHasText(contents, "box 4 is missing, draw it") {
				vetoLike.Store(true)
			}
			inBatch.Store(false)
			time.Sleep(150 * time.Millisecond)
			if n <= 2 {
				return quickGateClick(n)
			}
			time.Sleep(400 * time.Millisecond)
			return []*genai.Part{genai.NewPartFromText("All four boxes are drawn.")}
		},
	})
	t.Logf(
		"asked_mid_batch=%d judged_other_frame_than_planner=%d stale_guidance_reached_planner=%v supervisor=%v at=%v steps=%d took=%v",
		judged.Load(),
		wrongFrame.Load(),
		vetoLike.Load(),
		o.supModes,
		o.supAt,
		o.res.Steps,
		o.took,
	)
	if wrongFrame.Load() != 0 {
		t.Error("the supervisor judged a half-done batch")
	}
}

// 7. Unsure-finished turns: the audit no longer overlaps the last step.
func TestQuickGateUnsureLatency(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("slow: scripted model delays")
	}
	var replyAt atomic.Int64
	start := time.Now()
	o := runQuickGate(t, quickGateCfg{
		deep: true,
		quickAns: func(int32) (int, string, time.Duration) {
			return 200, quickGateQuick("0.97", "0.80"), 100 * time.Millisecond
		},
		sup: func(ctx context.Context, _ int32, _ string, _ []byte) string {
			quickGateSleep(ctx, 1500*time.Millisecond)
			return "COMPLETE"
		},
		plan: func(n int32, _ []*genai.Content, _ *FrameMailbox) []*genai.Part {
			time.Sleep(1000 * time.Millisecond)
			if n < 3 {
				return quickGateClick(n)
			}
			if n == 3 {
				p := quickGateClick(n)
				p[0].FunctionCall.Args["done"] = true
				return p
			}
			replyAt.Store(int64(time.Since(start)))
			return []*genai.Part{genai.NewPartFromText("All four boxes are drawn.")}
		},
	})
	t.Logf(
		"supervisor=%v at=%v took=%v reply_at=%v steps=%d",
		o.supModes,
		o.supAt,
		o.took,
		time.Duration(replyAt.Load()).Round(10*time.Millisecond),
		o.res.Steps,
	)
}

// 8. Ongoing instruction: approval bypasses DONE_AWAITING_USER.
func TestQuickGateAwaitingUser(t *testing.T) {
	t.Parallel()
	sc := NewSessionContext()
	o := runQuickGate(t, quickGateCfg{
		deep:    false,
		session: sc,
		goal:    "Open the whiteboard and draw what I describe as I talk",
		quickAns: func(int32) (int, string, time.Duration) {
			return 200, strings.Replace(
				quickGateQuick("0.99", "0.97"),
				`{"answers":{`,
				`{"answers":{"awaiting_user_input":{"noul":0.95},`,
				1,
			), 20 * time.Millisecond
		},
		otherAns: `{"answers":{"on_track":{"noul":0.9},"task_complete":{"noul":0.9},"needs_deep_supervisor":{"noul":0.05},"awaiting_user_input":{"noul":0.95},"wrong_window_or_stuck":{"noul":0.05},"done":{"noul":0.1}}}`,
		sup:      func(context.Context, int32, string, []byte) string { return "COMPLETE" },
		plan: func(n int32, _ []*genai.Content, _ *FrameMailbox) []*genai.Part {
			if n <= 3 {
				return quickGateClick(n)
			}
			time.Sleep(300 * time.Millisecond)
			return []*genai.Part{genai.NewPartFromText("Whiteboard is open, go ahead.")}
		},
	})
	t.Logf(
		"still_watching=%v supervisor=%v steps=%d tools=%d text=%q",
		o.res.StillWatching,
		o.supModes,
		o.res.Steps,
		o.res.ToolCalls,
		o.res.Text,
	)
	if !o.res.StillWatching {
		t.Error("an ongoing task ended early")
	}
}

// 9. Turn end must not wait for an in-flight supervisor.
func TestQuickGateTurnEndNotBlocked(t *testing.T) {
	t.Parallel()
	o := runQuickGate(t, quickGateCfg{
		deep: false,
		quickAns: func(int32) (int, string, time.Duration) {
			return 200, quickGateQuick("0.99", "0.92"), 20 * time.Millisecond
		},
		otherAns: `{"answers":{"on_track":{"noul":0.9},"wrong_window_or_stuck":{"noul":0.05},"task_complete":{"noul":0.95},"needs_deep_supervisor":{"noul":0.05},"awaiting_user_input":{"noul":0.01},"done":{"noul":0.1}}}`,
		sup: func(ctx context.Context, _ int32, _ string, _ []byte) string {
			quickGateSleep(ctx, 5*time.Second)
			return "COMPLETE"
		},
		plan: func(n int32, _ []*genai.Content, _ *FrameMailbox) []*genai.Part {
			if n == 1 {
				return quickGateClick(1)
			}
			time.Sleep(300 * time.Millisecond)
			return []*genai.Part{genai.NewPartFromText("ok")}
		},
	})
	t.Logf("supervisor=%v took=%v", o.supModes, o.took)
	if o.took > 3*time.Second {
		t.Error("turn end waited for the supervisor")
	}
}
