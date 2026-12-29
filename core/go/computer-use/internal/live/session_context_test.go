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
	"fmt"
	"iter"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/session"

	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
)

func TestSessionContextBoundsDedupeAndGoalLifecycle(t *testing.T) {
	t.Parallel()
	sc := NewSessionContext()
	now := time.Date(2026, 12, 16, 1, 0, 0, 0, time.UTC)
	sc.SetClock(func() time.Time { return now })

	// 1. Consecutive identical turns deduplicate; total turns bounded at 12.
	sc.RecordTurn("user", "voice", "Scroll down", 1)
	sc.RecordTurn("user", "voice", "  scroll down  ", 1)
	if snap := sc.Snapshot(); len(snap.Turns) != 1 {
		t.Fatalf("expected consecutive duplicate turn deduplicated, got %d turns: %+v", len(snap.Turns), snap.Turns)
	}
	for i := 2; i <= 20; i++ {
		sc.RecordTurn("user", "text", fmt.Sprintf("Turn %d", i), uint64(i))
	}
	snap := sc.Snapshot()
	if len(snap.Turns) != sessionContextMaxTurns {
		t.Fatalf("expected %d bounded turns, got %d", sessionContextMaxTurns, len(snap.Turns))
	}
	if snap.Turns[0].Text != "Turn 9" || snap.Turns[len(snap.Turns)-1].Text != "Turn 20" {
		t.Fatalf(
			"unexpected bounded turns window: first=%q last=%q",
			snap.Turns[0].Text,
			snap.Turns[len(snap.Turns)-1].Text,
		)
	}

	// 2. Actions bounded at 16 with deep-copied VisualChange pointer.
	for i := 1; i <= 24; i++ {
		vc := i%2 == 0
		sc.RecordAction(ContextAction{
			Kind:         "click",
			Summary:      fmt.Sprintf("step=%d", i),
			OK:           true,
			Status:       "ok",
			VisualChange: &vc,
			Source:       "fast_hands",
			LatencyMs:    float64(i * 10),
		})
	}
	snap = sc.Snapshot()
	if len(snap.Actions) != sessionContextMaxActions {
		t.Fatalf("expected %d bounded actions, got %d", sessionContextMaxActions, len(snap.Actions))
	}
	if snap.Actions[0].Summary != "step=9" || snap.Actions[len(snap.Actions)-1].Summary != "step=24" {
		t.Fatalf(
			"unexpected bounded actions window: first=%q last=%q",
			snap.Actions[0].Summary,
			snap.Actions[len(snap.Actions)-1].Summary,
		)
	}

	// 3. Insights bounded at 6, deduplicated, and expired pruned.
	sc.RecordInsight(ContextInsight{
		Source:    "advisor:grounder",
		Summary:   "Expired hint",
		ExpiresAt: now.Add(-time.Second),
	})
	for i := 1; i <= 9; i++ {
		sc.RecordInsight(ContextInsight{
			Source:    "advisor:planner",
			Summary:   fmt.Sprintf("Insight %d at (%d, %d)", i, 100+i, 200+i),
			TargetX:   100 + i,
			TargetY:   200 + i,
			HasTarget: true,
			ExpiresAt: now.Add(10 * time.Second),
		})
	}
	snap = sc.Snapshot()
	if len(snap.Insights) != sessionContextMaxInsights {
		t.Fatalf("expected %d bounded insights, got %d", sessionContextMaxInsights, len(snap.Insights))
	}
	if !strings.Contains(snap.Insights[0].Summary, "Insight 4") {
		t.Fatalf("expected oldest retained Insight 4, got %q", snap.Insights[0].Summary)
	}
	now = now.Add(11 * time.Second)
	if expSnap := sc.Snapshot(); len(expSnap.Insights) != 0 {
		t.Fatalf("expected expired insights pruned from Snapshot, got %d", len(expSnap.Insights))
	}

	// 4. Goal lifecycle + JSON serializable Snapshot.
	sc.SetGoal(21, "Draft quarterly email", false, []string{"Click Compose", "Type subject"})
	snap = sc.Snapshot()
	if snap.ActiveGoal != "Draft quarterly email" || len(snap.GoalSteps) != 2 || snap.TurnSeq != 21 {
		t.Fatalf("unexpected active goal snapshot: %+v", snap)
	}
	if _, err := json.Marshal(snap); err != nil {
		t.Fatalf("expected JSON-serializable Snapshot, got err=%v", err)
	}
	sc.ClearGoal("fast_hands_completed")
	snap = sc.Snapshot()
	if snap.ActiveGoal != "" || snap.LastCompletedGoal != "Draft quarterly email" || len(snap.GoalSteps) != 0 {
		t.Fatalf("unexpected cleared goal snapshot: %+v", snap)
	}

	// 5. ClearTurns clears turns without wiping LastCompletedGoal.
	sc.ClearTurns()
	snap = sc.Snapshot()
	if len(snap.Turns) != 0 || snap.LastCompletedGoal != "Draft quarterly email" {
		t.Fatalf(
			"expected ClearTurns to clear turns only, got turns=%d lastGoal=%q",
			len(snap.Turns),
			snap.LastCompletedGoal,
		)
	}
}

func TestSessionContextDenylistAtomicWipeAndPromptRender(t *testing.T) {
	t.Parallel()
	sc := NewSessionContext()

	sc.SetGoal(5, "Click Save button", false, []string{"Locate Save"})
	sc.RecordTurn("user", "voice", "Click Save", 5)
	vc := true
	sc.RecordAction(
		ContextAction{Kind: "click", Summary: "x=400 y=300", OK: true, VisualChange: &vc, Source: "fast_hands"},
	)
	sc.UpdateWorkspace(
		"Chrome",
		"com.google.Chrome",
		"https://user:secret@docs.example.com/private/doc?token=abc",
		false,
	)
	sc.UpdateBanner("720,20,260,80")
	sc.UpdateAXControls(`[#1 Button "Save" (412,300)]`, `Cursor at (412,300) over [Button "Save"]`)
	sc.RecordInsight(ContextInsight{
		Source:    "advisor:grounder",
		Summary:   "Save button is at (412, 300).",
		TargetX:   412,
		TargetY:   300,
		HasTarget: true,
	})

	snap := sc.Snapshot()
	if snap.URLHost != "docs.example.com" {
		t.Fatalf("expected sanitized host-only URLHost=docs.example.com, got %q", snap.URLHost)
	}

	rendered := sc.RenderPromptContext(ContextRenderOptions{
		IncludeTurns:    true,
		IncludeActions:  true,
		IncludeAX:       true,
		IncludeCursor:   true,
		IncludeInsights: true,
		MaxChars:        1400,
	})
	for _, want := range []string{
		`Active goal: "Click Save button"`,
		"app=Chrome",
		"host=docs.example.com",
		"banner=720,20,260,80",
		"user(voice): Click Save",
		"click(x=400 y=300) ok=true vc=true [fast_hands]",
		"Save button is at (412, 300).",
		sessionContextUntrustedFence,
		`[#1 Button "Save" (412,300)]`,
		`Cursor at (412,300) over [Button "Save"]`,
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered prompt missing %q:\n%s", want, rendered)
		}
	}

	// Token budget strictly enforced.
	short := sc.RenderPromptContext(ContextRenderOptions{
		IncludeTurns:    true,
		IncludeActions:  true,
		IncludeAX:       true,
		IncludeCursor:   true,
		IncludeInsights: true,
		MaxChars:        180,
	})
	if len(short) > 180 {
		t.Fatalf("expected rendered prompt <= 180 chars, got %d chars: %q", len(short), short)
	}

	// Switching to a denylisted app MUST atomically wipe AX, cursor, and pending insights!
	sc.UpdateWorkspace("1Password", "com.1password.1password", "", true)
	snap = sc.Snapshot()
	if !snap.Denylisted || snap.AXControlsSummary != "" || snap.CursorSummary != "" || len(snap.Insights) != 0 {
		t.Fatalf("expected atomic denylist wipe of AX/cursor/insights, got %+v", snap)
	}

	// Updates while denylisted are silently rejected.
	sc.UpdateAXControls(`[#1 TextField "Master Password"]`, `Cursor over Password`)
	sc.RecordInsight(ContextInsight{Source: "advisor:grounder", Summary: "Should be dropped"})
	snap = sc.Snapshot()
	if snap.AXControlsSummary != "" || snap.CursorSummary != "" || len(snap.Insights) != 0 {
		t.Fatalf("expected AX/cursor/insights ignored while denylisted, got %+v", snap)
	}

	renderedDenied := sc.RenderPromptContext(ContextRenderOptions{
		IncludeAX:       true,
		IncludeCursor:   true,
		IncludeInsights: true,
	})
	if strings.Contains(renderedDenied, sessionContextUntrustedFence) ||
		strings.Contains(renderedDenied, "Master Password") {
		t.Fatalf("expected untrusted screen data omitted while denylisted:\n%s", renderedDenied)
	}

	// Reset clears session state atomically while preserving host-level privacy flags.
	sc.Reset()
	resetSnap := sc.Snapshot()
	if resetSnap.TurnSeq != 0 || resetSnap.ActiveApp != "" || !resetSnap.Denylisted || !sc.PrivacyPaused() ||
		len(resetSnap.Turns) != 0 || len(resetSnap.Actions) != 0 {
		t.Fatalf("expected session state cleared and Denylisted preserved after Reset(), got %+v", resetSnap)
	}
}

func TestSessionContextResetPreservesPrivacyFlagsAndMemoryExclusion(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		setup func(sc *SessionContext)
		check func(t *testing.T, snap SessionContextSnapshot)
	}{
		{
			name: "denylisted",
			setup: func(sc *SessionContext) {
				sc.UpdateWorkspace("1Password", "com.1password.1password", "", true)
			},
			check: func(t *testing.T, snap SessionContextSnapshot) {
				if !snap.Denylisted {
					t.Fatalf("expected Denylisted preserved across Reset(), got %+v", snap)
				}
			},
		},
		{
			name: "secure_input",
			setup: func(sc *SessionContext) {
				sc.UpdateUserActivity(false, false, true, false)
			},
			check: func(t *testing.T, snap SessionContextSnapshot) {
				if !snap.SecureInput {
					t.Fatalf("expected SecureInput preserved across Reset(), got %+v", snap)
				}
			},
		},
		{
			name: "screen_locked",
			setup: func(sc *SessionContext) {
				sc.UpdateUserActivity(false, false, false, true)
			},
			check: func(t *testing.T, snap SessionContextSnapshot) {
				if !snap.ScreenLocked {
					t.Fatalf("expected ScreenLocked preserved across Reset(), got %+v", snap)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sc := NewSessionContext()
			sc.SetGoal(1, "Open vault", false, nil)
			sc.RecordTurn("user", "voice", "before privacy", 1)
			tc.setup(sc)
			if !sc.PrivacyPaused() {
				t.Fatal("expected PrivacyPaused()==true before Reset()")
			}

			sc.Reset()

			if !sc.PrivacyPaused() {
				t.Fatal("expected PrivacyPaused()==true after Reset()")
			}
			snap := sc.Snapshot()
			tc.check(t, snap)
			if snap.ActiveGoal != "" || len(snap.Turns) != 0 {
				t.Fatalf("expected session goal/turns cleared by Reset(), got %+v", snap)
			}

			// Spoken passphrases recorded after Reset() while vault/privacy is still active
			// must be marked MemoryExcluded and stay out of UserUtterances().
			sc.RecordTurn("user", "voice", "correct horse battery staple", 2)
			if utts, _ := sc.UserUtterances(); len(utts) != 0 {
				t.Fatalf("expected spoken utterance during post-Reset privacy to be excluded from UserUtterances(), got %+v", utts)
			}
			snapAfter := sc.Snapshot()
			if len(snapAfter.Turns) != 1 || !snapAfter.Turns[0].MemoryExcluded {
				t.Fatalf("expected recorded turn to carry MemoryExcluded=true, got %+v", snapAfter.Turns)
			}
		})
	}
}

func TestSessionContextConcurrentRaceSafety(t *testing.T) {
	t.Parallel()
	sc := NewSessionContext()
	var wg sync.WaitGroup

	for g := 0; g < 8; g++ {
		id := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				switch id % 4 {
				case 0:
					sc.RecordTurn("user", "voice", fmt.Sprintf("g=%d turn=%d", id, i), uint64(i+1))
					sc.SetGoal(uint64(i+1), fmt.Sprintf("goal-%d-%d", id, i), i%2 == 0, []string{"step1", "step2"})
				case 1:
					vc := i%2 == 0
					sc.RecordAction(ContextAction{
						Kind:         "click",
						Summary:      fmt.Sprintf("g=%d i=%d", id, i),
						OK:           true,
						VisualChange: &vc,
						Source:       "fast_hands",
					})
					sc.RecordInsight(ContextInsight{
						Source:    "advisor:grounder",
						Summary:   fmt.Sprintf("insight %d-%d", id, i),
						TargetX:   100 + i,
						TargetY:   200 + i,
						HasTarget: true,
					})
				case 2:
					sc.UpdateWorkspace("Safari", "com.apple.Safari", "https://example.com/a/b", i%15 == 0)
					sc.UpdateUserActivity(i%3 == 0, false, false, false)
					sc.UpdateBanner("700,20,250,70")
					sc.UpdateAXControls(fmt.Sprintf("[#1 Button \"Go %d\" (100,200)]", i), "Cursor over Go")
					sc.UpdateLatestFrameID(int64(i + 1))
				default:
					_ = sc.Snapshot()
					_ = sc.RenderPromptContext(ContextRenderOptions{
						IncludeTurns:    true,
						IncludeActions:  true,
						IncludeAX:       true,
						IncludeCursor:   true,
						IncludeInsights: true,
						MaxChars:        600,
					})
					if i == 30 {
						sc.ClearGoal("done")
					}
				}
			}
		}()
	}
	wg.Wait()
	sc.Reset()
	if got := sc.RenderPromptContext(ContextRenderOptions{IncludeTurns: true, IncludeActions: true}); got != "" {
		t.Fatalf("expected empty rendered context after Reset(), got %q", got)
	}
}

func TestSessionContextSharedAcrossSessionAndOSEvents(t *testing.T) {
	sharedCtx := NewSessionContext()
	mb := NewFrameMailbox()

	// Record a Fast-Hands action directly on the shared SessionContext (as Planner/Hub do).
	vc := true
	sharedCtx.RecordAction(ContextAction{
		Kind:         "click",
		Summary:      `x=420 y=260 target="Skip Ad"`,
		OK:           true,
		VisualChange: &vc,
		Source:       "fast_hands",
	})

	sess, err := Start(context.Background(), Config{
		Mailbox:        mb,
		FastHandsMode:  true,
		SessionContext: sharedCtx,
		FrameInterval:  time.Hour,
		TimerTick:      time.Hour,
		FunnelConfig: &FunnelConfig{
			ScreenDeltaDebounce: time.Hour,
			AXDeltaDebounce:     time.Hour,
		},
		LiveStarter: func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
			return newFakeLiveSession(), func(func(*session.Event, error) bool) { <-lctx.Done() }, nil
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = sess.Close() }()

	if sess.Context() != sharedCtx {
		t.Fatal("expected sess.Context() to return the exact shared *SessionContext")
	}

	// OS workspace event & AX snapshot flow into shared SessionContext automatically.
	sess.NotifyOSReactiveEvent(OSReactiveEvent{
		Source: "os:workspace",
		Payload: map[string]any{
			"app_name":   "YouTube",
			"bundle_id":  "com.google.Chrome",
			"url_host":   "youtube.com",
			"denylisted": false,
		},
	})
	sess.NotifyAXControlsChanged(`[#1 Button "Play" (120,880)]`)

	rendered := sharedCtx.RenderPromptContext(ContextRenderOptions{
		IncludeTurns:   true,
		IncludeActions: true,
		IncludeAX:      true,
		MaxChars:       2000,
	})
	for _, want := range []string{
		`click(x=420 y=260 target="Skip Ad") ok=true vc=true [fast_hands]`,
		"app=YouTube",
		"host=youtube.com",
		sessionContextUntrustedFence,
		`[#1 Button "Play" (120,880)]`,
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("expected shared SessionContext render to include %q:\n%s", want, rendered)
		}
	}
}

func TestSessionContextAppNotesFrontmostOnlyAndCapped(t *testing.T) {
	t.Parallel()

	sc := NewSessionContext()
	longTip := strings.Repeat("Use Cmd+L for address bar. ", 12) // > 200 chars
	sc.SetAppNotes(map[string]string{
		"com.apple.Safari": longTip,
		"com.apple.Notes":  "Use Cmd+N for new note",
	})

	safariTip := sc.AppNoteForBundle("COM.APPLE.SAFARI")
	if safariTip == "" || len(safariTip) > sessionContextMaxAppNoteChars {
		t.Fatalf(
			"expected Safari note capped <= %d chars, got len=%d (%q)",
			sessionContextMaxAppNoteChars,
			len(safariTip),
			safariTip,
		)
	}
	if got := sc.AppNoteForBundle("com.apple.Notes"); got != "Use Cmd+N for new note" {
		t.Fatalf("AppNoteForBundle(Notes) = %q, want %q", got, "Use Cmd+N for new note")
	}
	if got := sc.AppNoteForBundle("com.apple.Terminal"); got != "" {
		t.Fatalf("expected empty note for unconfigured bundle, got %q", got)
	}

	// Frontmost Safari -> Safari note injected, Notes note excluded.
	sc.UpdateWorkspace("Safari", "com.apple.Safari", "example.com", false)
	sc.UpdateWindowTitle("Example Domain — Safari")
	snap := sc.Snapshot()
	if snap.AppNote != safariTip || snap.ActiveWindow != "Example Domain — Safari" {
		t.Fatalf("unexpected Safari snapshot: appNote=%q window=%q", snap.AppNote, snap.ActiveWindow)
	}
	rendered := sc.RenderPromptContext(ContextRenderOptions{MaxChars: 1200})
	if !strings.Contains(rendered, "App note (com.apple.Safari):") || strings.Contains(rendered, "Use Cmd+N") {
		t.Fatalf("expected only Safari app note in prompt context, got:\n%s", rendered)
	}

	// Switch to Notes -> Notes tip injected, Safari tip excluded.
	sc.UpdateWorkspace("Notes", "com.apple.Notes", "", false)
	renderedNotes := sc.RenderPromptContext(ContextRenderOptions{MaxChars: 1200})
	if !strings.Contains(renderedNotes, "App note (com.apple.Notes): Use Cmd+N for new note") ||
		strings.Contains(renderedNotes, "address bar") {
		t.Fatalf("expected only Notes app note when Notes is frontmost, got:\n%s", renderedNotes)
	}

	// Denylisted app -> app note and window title suppressed.
	sc.UpdateWorkspace("Safari", "com.apple.Safari", "bank.example", true)
	snapDeny := sc.Snapshot()
	if snapDeny.AppNote != "" || snapDeny.ActiveWindow != "" {
		t.Fatalf(
			"expected denylisted workspace to suppress app note and window title, got note=%q win=%q",
			snapDeny.AppNote,
			snapDeny.ActiveWindow,
		)
	}
}

func TestSessionContextBargeInGoalSupersedesOldTurnAndInsights(t *testing.T) {
	t.Parallel()
	sc := NewSessionContext()

	const oldGoal = "Write a six-row release changelog"
	const newGoal = "Actually, write six short lines about security"

	sc.RecordTurn("user", "voice", oldGoal, 1)
	sc.SetGoal(1, oldGoal, false, []string{"Type row 1", "Type row 2"})
	sc.RecordInsight(ContextInsight{
		Source:    "advisor:planner",
		Summary:   "Continue release changelog table at (400, 300)",
		TargetX:   400,
		TargetY:   300,
		HasTarget: true,
	})

	// User barges in with replacement prompt on turn 2.
	sc.RecordTurn("user", "voice", newGoal, 2)
	sc.SetGoal(2, newGoal, false, []string{"Clear doc", "Write 6 security lines"})

	snap := sc.Snapshot()
	if snap.ActiveGoal != newGoal {
		t.Fatalf("ActiveGoal = %q, want %q", snap.ActiveGoal, newGoal)
	}
	if snap.SupersededGoal != oldGoal {
		t.Fatalf("SupersededGoal = %q, want %q", snap.SupersededGoal, oldGoal)
	}
	if len(snap.Insights) != 0 {
		t.Fatalf("expected stale insights from superseded goal cleared, got %+v", snap.Insights)
	}
	if len(snap.Turns) != 2 || !snap.Turns[0].Superseded || snap.Turns[1].Superseded {
		t.Fatalf("expected turn 1 Superseded=true and turn 2 Superseded=false, got %+v", snap.Turns)
	}

	rendered := sc.RenderPromptContext(ContextRenderOptions{
		IncludeTurns:    true,
		IncludeActions:  true,
		IncludeInsights: true,
		MaxChars:        1400,
	})
	for _, want := range []string{
		`Active goal: "Actually, write six short lines about security" [supersedes prior goal]`,
		"user(voice)[superseded]: Write a six-row release changelog",
		"user(voice): Actually, write six short lines about security",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("expected rendered prompt to contain %q:\n%s", want, rendered)
		}
	}
	if strings.Contains(rendered, "Continue release changelog table") {
		t.Fatalf("expected superseded goal insight omitted from prompt:\n%s", rendered)
	}

	// Clearing goal clears SupersededGoal as well.
	sc.ClearGoal("fast_hands_completed")
	if cleared := sc.Snapshot(); cleared.ActiveGoal != "" || cleared.SupersededGoal != "" {
		t.Fatalf("expected ClearGoal to clear ActiveGoal and SupersededGoal, got %+v", cleared)
	}
}

func TestSessionContextVisitedViewsAndRecentFactsBoundedAndPrivacyWiped(t *testing.T) {
	t.Parallel()
	sc := NewSessionContext()

	// Workspace + window title upgrades bare app name and extracts safe facts while ignoring secrets.
	sc.UpdateWorkspace("Code", "com.microsoft.VSCode", "", false)
	sc.UpdateWindowTitle("release.env — RELEASE_SHA: sha-9f4c2a — VSCode")
	sc.UpdateWorkspace("Mail", "com.apple.mail", "", false)
	sc.UpdateWindowTitle("Inbox - CFO Q3 Budget — Mail")
	sc.UpdateWorkspace("Chrome", "com.google.Chrome", "https://docs.google.com/document/d/123", false)
	sc.UpdateAXControls(
		`[#1 StaticText "BUILD_ID=4821 API_KEY=sk-secret PASSWORD: hunter2 AUTH_TOKEN=xyz"]`,
		"",
	)
	sc.RecordFact("TICKET_ID", "INC-402")
	sc.RecordFact("SECRET_TOKEN", "must-never-store")

	snap := sc.Snapshot()
	if len(snap.VisitedViews) != 3 {
		t.Fatalf(
			"expected 3 deduplicated/upgraded VisitedViews, got %d: %+v",
			len(snap.VisitedViews),
			snap.VisitedViews,
		)
	}
	if snap.VisitedViews[0] != "release.env — RELEASE_SHA: sha-9f4c2a — VSCode" ||
		snap.VisitedViews[1] != "Inbox - CFO Q3 Budget — Mail" ||
		snap.VisitedViews[2] != "Chrome (docs.google.com)" {
		t.Fatalf("unexpected VisitedViews: %+v", snap.VisitedViews)
	}
	joinedFacts := strings.Join(snap.RecentFacts, "; ")
	for _, want := range []string{"RELEASE_SHA=sha-9f4c2a", "BUILD_ID=4821", "TICKET_ID=INC-402"} {
		if !strings.Contains(joinedFacts, want) {
			t.Fatalf("expected RecentFacts to contain %q, got %q", want, joinedFacts)
		}
	}
	for _, forbidden := range []string{"API_KEY", "sk-secret", "PASSWORD", "hunter2", "AUTH_TOKEN", "SECRET_TOKEN", "must-never-store"} {
		if strings.Contains(joinedFacts, forbidden) {
			t.Fatalf("expected sensitive token %q excluded from RecentFacts, got %q", forbidden, joinedFacts)
		}
	}

	// Rendered in BOTH actor and supervisor views (even when IncludeAX=false), inside untrusted fence.
	supRendered := sc.RenderPromptContext(ContextRenderOptions{
		IncludeActions:  true,
		IncludeInsights: true,
		MaxChars:        900,
	})
	for _, want := range []string{
		sessionContextUntrustedFence,
		"Visited:",
		"Inbox - CFO Q3 Budget — Mail",
		"Facts:",
		"RELEASE_SHA=sha-9f4c2a",
		"TICKET_ID=INC-402",
	} {
		if !strings.Contains(supRendered, want) {
			t.Fatalf("expected supervisor RenderPromptContext to contain %q:\n%s", want, supRendered)
		}
	}

	// Verify bounded line lengths (<= 200 chars for Visited:/Facts:) even with many long entries.
	for i := 0; i < 10; i++ {
		sc.UpdateWindowTitle(fmt.Sprintf("Tab %d — %s", i, strings.Repeat("LongWindowTitle", 5)))
		sc.RecordFact(fmt.Sprintf("FACT_KEY_%d", i), strings.Repeat("val", 12))
	}
	snapBounded := sc.Snapshot()
	if len(snapBounded.VisitedViews) != sessionContextMaxVisitedViews {
		t.Fatalf(
			"expected VisitedViews capped at %d, got %d",
			sessionContextMaxVisitedViews,
			len(snapBounded.VisitedViews),
		)
	}
	if len(snapBounded.RecentFacts) != sessionContextMaxFacts {
		t.Fatalf("expected RecentFacts capped at %d, got %d", sessionContextMaxFacts, len(snapBounded.RecentFacts))
	}
	boundedRender := sc.RenderPromptContext(ContextRenderOptions{MaxChars: 1400})
	for _, line := range strings.Split(boundedRender, "\n") {
		if strings.HasPrefix(line, "Visited: ") {
			if body := strings.TrimPrefix(line, "Visited: "); len(body) > sessionContextMaxVisitedLineChars {
				t.Fatalf(
					"Visited line body exceeded %d chars (%d): %q",
					sessionContextMaxVisitedLineChars,
					len(body),
					body,
				)
			}
		}
		if strings.HasPrefix(line, "Facts: ") {
			if body := strings.TrimPrefix(line, "Facts: "); len(body) > sessionContextMaxFactsLineChars {
				t.Fatalf("Facts line body exceeded %d chars (%d): %q", sessionContextMaxFactsLineChars, len(body), body)
			}
		}
	}

	// Secure input wipes visited views and facts atomically.
	sc.UpdateUserActivity(false, false, true, false)
	if secSnap := sc.Snapshot(); len(secSnap.VisitedViews) != 0 || len(secSnap.RecentFacts) != 0 {
		t.Fatalf("expected secureInput to wipe VisitedViews/RecentFacts, got %+v", secSnap)
	}
	sc.UpdateUserActivity(false, false, false, false)

	// Re-seed and verify denylist wipes visited views and facts atomically.
	sc.UpdateWindowTitle("Release Dashboard — RELEASE_SHA=sha-111111")
	if len(sc.Snapshot().VisitedViews) == 0 || len(sc.Snapshot().RecentFacts) == 0 {
		t.Fatal("expected re-seeded VisitedViews and RecentFacts")
	}
	sc.UpdateWorkspace("1Password", "com.1password.1password", "", true)
	denySnap := sc.Snapshot()
	if len(denySnap.VisitedViews) != 0 || len(denySnap.RecentFacts) != 0 {
		t.Fatalf("expected denylisted workspace to wipe VisitedViews/RecentFacts, got %+v", denySnap)
	}
	// Updates while denylisted are rejected.
	sc.RecordFact("RELEASE_SHA", "sha-leaked")
	sc.UpdateWindowTitle("Vault — RELEASE_SHA=sha-leaked")
	if stillDeny := sc.Snapshot(); len(stillDeny.VisitedViews) != 0 || len(stillDeny.RecentFacts) != 0 {
		t.Fatalf("expected VisitedViews/RecentFacts ignored while denylisted, got %+v", stillDeny)
	}
}

func TestSessionContextStandingTaskLifecycleAndPrivacyWipe(t *testing.T) {
	t.Parallel()
	sc := NewSessionContext()
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	sc.SetClock(func() time.Time { return now })

	// Set active goal and standing task with default TTL (90s when ttl <= 0).
	sc.SetGoal(1, "Open the canvas and draw each item as I describe it", false, nil)
	sc.SetStandingTask("Open the canvas and draw each item as I describe it", 0)

	// ClearGoal MUST preserve the standing task across turn boundaries.
	sc.ClearGoal("planner_turn_complete")
	snap := sc.Snapshot()
	if snap.ActiveGoal != "" {
		t.Fatalf("expected ActiveGoal cleared by ClearGoal, got %q", snap.ActiveGoal)
	}
	if snap.StandingTask != "Open the canvas and draw each item as I describe it" {
		t.Fatalf("expected StandingTask to persist across ClearGoal, got %q", snap.StandingTask)
	}
	if !snap.StandingTaskExpiresAt.Equal(now.Add(90 * time.Second)) {
		t.Fatalf("expected default 90s TTL (%v), got %v", now.Add(90*time.Second), snap.StandingTaskExpiresAt)
	}

	rendered := sc.RenderPromptContext(ContextRenderOptions{MaxChars: 1200})
	wantLine := "Active standing workflow (apply to incoming user speech/input): Open the canvas and draw each item as I describe it"
	if !strings.Contains(rendered, wantLine) {
		t.Fatalf("expected RenderPromptContext to contain %q:\n%s", wantLine, rendered)
	}

	// TTL expiration removes StandingTask from both Snapshot and RenderPromptContext.
	now = now.Add(91 * time.Second)
	expSnap := sc.Snapshot()
	if expSnap.StandingTask != "" || !expSnap.StandingTaskExpiresAt.IsZero() {
		t.Fatalf("expected StandingTask expired after TTL, got %+v", expSnap)
	}
	if expRendered := sc.RenderPromptContext(
		ContextRenderOptions{MaxChars: 1200},
	); strings.Contains(
		expRendered,
		"Active standing workflow",
	) {
		t.Fatalf("expected expired StandingTask omitted from RenderPromptContext:\n%s", expRendered)
	}

	// Explicit ClearStandingTask clears immediately.
	sc.SetStandingTask("Transcribe each spoken item into the list", 60*time.Second)
	if sc.Snapshot().StandingTask == "" {
		t.Fatal("expected StandingTask set before ClearStandingTask")
	}
	sc.ClearStandingTask()
	if sc.Snapshot().StandingTask != "" {
		t.Fatalf("expected StandingTask cleared by ClearStandingTask, got %q", sc.Snapshot().StandingTask)
	}

	// Denylist workspace atomically wipes StandingTask and blocks new writes while denylisted.
	sc.SetStandingTask("Log notes as I speak", 60*time.Second)
	sc.UpdateWorkspace("1Password", "com.1password.1password", "", true)
	if denySnap := sc.Snapshot(); denySnap.StandingTask != "" {
		t.Fatalf("expected atomic denylist wipe of StandingTask, got %q", denySnap.StandingTask)
	}
	sc.SetStandingTask("Should be ignored while denylisted", 60*time.Second)
	if denySnap := sc.Snapshot(); denySnap.StandingTask != "" {
		t.Fatalf("expected SetStandingTask ignored while denylisted, got %q", denySnap.StandingTask)
	}
	sc.UpdateWorkspace("Notes", "com.apple.Notes", "", false)

	// Secure input / screen locked blocks SetStandingTask.
	sc.UpdateUserActivity(false, false, true, false)
	sc.SetStandingTask("Should be ignored during secure input", 60*time.Second)
	if secSnap := sc.Snapshot(); secSnap.StandingTask != "" {
		t.Fatalf("expected SetStandingTask ignored during secure input, got %q", secSnap.StandingTask)
	}
	sc.UpdateUserActivity(false, false, false, false)

	// Reset atomically wipes StandingTask.
	sc.SetStandingTask("Continue adding bullets as I dictate", 60*time.Second)
	sc.Reset()
	if resetSnap := sc.Snapshot(); resetSnap.StandingTask != "" || !resetSnap.StandingTaskExpiresAt.IsZero() {
		t.Fatalf("expected Reset() to clear StandingTask, got %+v", resetSnap)
	}
}

func TestSessionContextBannerExpiryAndDismissal(t *testing.T) {
	t.Parallel()
	sc := NewSessionContext()
	now := time.Date(2026, 12, 16, 2, 0, 0, 0, time.UTC)
	sc.SetClock(func() time.Time { return now })

	sc.UpdateWorkspace("Chrome", "com.google.Chrome", "docs.example.com", false)
	sc.UpdateBanner("750,20,230,90")

	if snap := sc.Snapshot(); snap.BannerRect != "750,20,230,90" {
		t.Fatalf("expected active BannerRect before expiry, got %q", snap.BannerRect)
	}
	if rendered := sc.RenderPromptContext(
		ContextRenderOptions{MaxChars: 800},
	); !strings.Contains(
		rendered,
		"banner=750,20,230,90",
	) {
		t.Fatalf("expected active banner in RenderPromptContext, got:\n%s", rendered)
	}

	// Just before 8s TTL -> still present.
	now = now.Add(7 * time.Second)
	if snap := sc.Snapshot(); snap.BannerRect != "750,20,230,90" {
		t.Fatalf("expected BannerRect still active at 7s, got %q", snap.BannerRect)
	}

	// At/past 8s TTL -> automatically expired from Snapshot and RenderPromptContext.
	now = now.Add(1 * time.Second)
	if snap := sc.Snapshot(); snap.BannerRect != "" {
		t.Fatalf("expected BannerRect expired at 8s, got %q", snap.BannerRect)
	}
	if rendered := sc.RenderPromptContext(ContextRenderOptions{MaxChars: 800}); strings.Contains(rendered, "banner=") {
		t.Fatalf("expected expired banner omitted from RenderPromptContext, got:\n%s", rendered)
	}

	// Explicit dismissal clears immediately.
	sc.UpdateBanner("700,10,260,80")
	if snap := sc.Snapshot(); snap.BannerRect != "700,10,260,80" {
		t.Fatalf("expected refreshed BannerRect, got %q", snap.BannerRect)
	}
	sc.UpdateBanner("")
	if snap := sc.Snapshot(); snap.BannerRect != "" {
		t.Fatalf("expected dismissed BannerRect empty, got %q", snap.BannerRect)
	}
}

func TestSessionContextSensitiveWipeEdgesAndNoDeadlock(t *testing.T) {
	t.Parallel()
	sc := NewSessionContext()

	canvas := jscanvas.New(jscanvas.Config{
		PrivacyPaused: func() bool {
			s := sc.Snapshot()
			return s.Denylisted || s.SecureInput || s.ScreenLocked
		},
	})
	t.Cleanup(func() { _ = canvas.Close() })

	var (
		mu      sync.Mutex
		reasons []string
	)
	sc.SetOnSensitiveWipe(func(reason string) {
		// Calling Snapshot() inside callback must NOT deadlock (proves callback runs outside sc.mu).
		_ = sc.Snapshot()
		// Calling Canvas.Wipe() non-blockingly must NOT deadlock either.
		canvas.Wipe(reason)
		mu.Lock()
		reasons = append(reasons, reason)
		mu.Unlock()
	})

	getReasons := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), reasons...)
	}

	// False -> false must not fire.
	sc.UpdateWorkspace("Chrome", "com.google.Chrome", "example.com", false)
	sc.UpdateUserActivity(true, false, false, false)
	if got := getReasons(); len(got) != 0 {
		t.Fatalf("expected 0 wipes on non-sensitive updates, got %+v", got)
	}

	// Denylisted false -> true fires once; true -> true does NOT re-fire.
	sc.UpdateWorkspace("1Password", "com.1password.1password", "", true)
	sc.UpdateWorkspace("1Password", "com.1password.1password", "", true)
	if got := getReasons(); len(got) != 1 || got[0] != "denylisted" {
		t.Fatalf("expected single 'denylisted' wipe on false->true edge, got %+v", got)
	}
	sc.UpdateWorkspace("Chrome", "com.google.Chrome", "example.com", false)

	// SecureInput false -> true fires once; repeated true -> true does NOT re-fire.
	sc.UpdateUserActivity(true, false, true, false)
	sc.UpdateUserActivity(true, false, true, false)
	if got := getReasons(); len(got) != 2 || got[1] != "secure_input" {
		t.Fatalf("expected 'secure_input' wipe on false->true edge, got %+v", got)
	}

	// ScreenLocked false -> true fires once even while SecureInput remains true; repeated true -> true does NOT re-fire.
	sc.UpdateUserActivity(true, false, true, true)
	sc.UpdateUserActivity(true, false, true, true)
	if got := getReasons(); len(got) != 3 || got[2] != "screen_locked" {
		t.Fatalf("expected 'screen_locked' wipe on false->true edge, got %+v", got)
	}

	// Reset() fires wipe and preserves callback for subsequent edges.
	sc.Reset()
	if got := getReasons(); len(got) != 4 || got[3] != "reset" {
		t.Fatalf("expected 'reset' wipe on Reset(), got %+v", got)
	}
	sc.UpdateWorkspace("Keychain", "com.apple.keychainaccess", "", true)
	if got := getReasons(); len(got) != 5 || got[4] != "denylisted" {
		t.Fatalf("expected callback preserved after Reset(), got %+v", got)
	}
}

func TestRenderPromptContextKeepsLastTwoTurnsUnderPressure(t *testing.T) {
	t.Parallel()
	sc := NewSessionContext()

	sc.SetGoal(
		6,
		"Format all six rows in the quarterly budget document",
		false,
		[]string{"Select row 1", "Apply sans-serif", "Verify layout"},
	)
	sc.SetStandingTask("Keep formatting rows as the user dictates", 5*time.Minute)
	sc.UpdateWorkspace("Google Chrome", "com.google.Chrome", "docs.google.com", false)
	sc.UpdateWindowTitle("Q4 Budget - Google Docs")
	sc.UpdateAXControls(
		strings.Repeat(`[#1 Button "Format" (120,240)] `, 12),
		`Cursor at (120,240) over [Button "Format"]`,
	)

	// Full scratchpad (12 keys x ~200 chars) + 6 insights + 8 actions + 6 turns.
	for i := 0; i < sessionContextMaxScratchpad; i++ {
		sc.SetScratchpad(fmt.Sprintf("key_%02d", i), strings.Repeat(fmt.Sprintf("scratch%02d_", i), 18))
	}
	for i := 0; i < sessionContextMaxInsights; i++ {
		sc.RecordInsight(ContextInsight{
			Source:  "advisor:planner",
			Summary: fmt.Sprintf("Planner insight #%d about toolbar alignment at (%d, %d)", i, 100+i, 200+i),
		})
	}
	for i := 0; i < 8; i++ {
		vc := i%2 == 0
		sc.RecordAction(ContextAction{
			Kind:         "click",
			Summary:      fmt.Sprintf("row=%d x=%d y=%d toolbar_format", i, 150+i*10, 220+i*15),
			OK:           true,
			VisualChange: &vc,
			Source:       "fast_hands",
		})
	}
	for i := 1; i <= 4; i++ {
		sc.RecordTurn(
			"user",
			"voice",
			fmt.Sprintf("Older turn %d describing earlier formatting instructions", i),
			uint64(i),
		)
	}
	sc.RecordTurn("computer_use", "fast_hands", "TURN_FIVE_MARKER styled rows 1 through 4 cleanly.", 5)
	sc.RecordTurn("user", "voice", "TURN_SIX_MARKER now make rows 5 and 6 bold blue.", 6)

	for _, budget := range []int{450, 750, 800} {
		out := sc.RenderPromptContext(ContextRenderOptions{
			IncludeTurns:    true,
			IncludeActions:  true,
			IncludeAX:       true,
			IncludeCursor:   true,
			IncludeInsights: true,
			MaxChars:        budget,
		})
		if len(out) > budget {
			t.Fatalf("budget=%d: rendered length %d exceeded budget:\n%s", budget, len(out), out)
		}
		if !utf8.ValidString(out) {
			t.Fatalf("budget=%d: rendered output is not valid UTF-8", budget)
		}
		if !strings.Contains(out, "TURN_FIVE_MARKER") || !strings.Contains(out, "TURN_SIX_MARKER") {
			t.Fatalf("budget=%d: expected last two turns preserved under pressure, got:\n%s", budget, out)
		}
		if strings.Contains(out, "Internal engine scratchpad") {
			t.Fatalf("budget=%d: expected scratchpad dropped before turns under pressure, got:\n%s", budget, out)
		}
	}

	// Verify Window: sits inside untrusted fence and duplicate trailing Visited entry is dropped.
	full := sc.RenderPromptContext(ContextRenderOptions{MaxChars: 2200})
	fenceIdx := strings.Index(full, sessionContextUntrustedFence)
	winIdx := strings.Index(full, "Window: Q4 Budget - Google Docs")
	if fenceIdx < 0 || winIdx <= fenceIdx {
		t.Fatalf("expected Window: inside untrusted fence, got:\n%s", full)
	}
	if strings.Contains(full, "Visited: ") &&
		strings.Contains(full[strings.Index(full, "Visited: "):], "Q4 Budget - Google Docs") {
		t.Fatalf("expected duplicate trailing Visited entry omitted when matching ActiveWindow:\n%s", full)
	}

	// Switching app clears stale ActiveWindow; empty-app update preserves it.
	sc.UpdateWorkspace("", "", "", false)
	if got := sc.Snapshot().ActiveWindow; got != "Q4 Budget - Google Docs" {
		t.Fatalf("expected empty-app UpdateWorkspace to preserve ActiveWindow, got %q", got)
	}
	sc.UpdateWorkspace("Notes", "com.apple.Notes", "", false)
	if got := sc.Snapshot().ActiveWindow; got != "" {
		t.Fatalf("expected app switch to clear stale ActiveWindow, got %q", got)
	}

	// When idle, Previous goal: "..." is rendered.
	sc.ClearGoal("done")
	idle := sc.RenderPromptContext(ContextRenderOptions{MaxChars: 1200})
	if !strings.Contains(idle, `Previous goal: "Format all six rows in the quarterly budget document"`) {
		t.Fatalf("expected Previous goal when idle, got:\n%s", idle)
	}
}

func TestPrivacyPauseUniformAcrossWritersAndReaders(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		enter func(sc *SessionContext)
		exit  func(sc *SessionContext)
	}{
		{
			name:  "denylisted",
			enter: func(sc *SessionContext) { sc.UpdateWorkspace("1Password", "com.1password.1password", "", true) },
			exit:  func(sc *SessionContext) { sc.UpdateWorkspace("Chrome", "com.google.Chrome", "example.com", false) },
		},
		{
			name:  "secure_input",
			enter: func(sc *SessionContext) { sc.UpdateUserActivity(false, false, true, false) },
			exit:  func(sc *SessionContext) { sc.UpdateUserActivity(false, false, false, false) },
		},
		{
			name:  "screen_locked",
			enter: func(sc *SessionContext) { sc.UpdateUserActivity(false, false, false, true) },
			exit:  func(sc *SessionContext) { sc.UpdateUserActivity(false, false, false, false) },
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sc := NewSessionContext()
			sc.SetAppNotes(map[string]string{"com.google.chrome": "Chrome tip"})
			sc.UpdateWorkspace("Chrome", "com.google.Chrome", "docs.example.com", false)
			sc.UpdateWindowTitle("Quarterly Plan — RELEASE_SHA=sha-123456")
			sc.UpdateAXControls(`[#1 Button "Save" (200,300)]`, `Cursor over Save`)
			sc.SetScratchpad("phase", "step2")
			sc.RecordInsight(ContextInsight{Source: "advisor:grounder", Summary: "Save is at (200,300)"})
			sc.SetStandingTask("Keep doc updated", time.Minute)
			sc.RecordTurn("user", "voice", "Update the doc", 1)

			if sc.PrivacyPaused() {
				t.Fatal("expected PrivacyPaused()==false before entering privacy state")
			}

			tc.enter(sc)
			if !sc.PrivacyPaused() {
				t.Fatalf("%s: expected PrivacyPaused()==true", tc.name)
			}

			checkEmpty := func(stage string) {
				t.Helper()
				snap := sc.Snapshot()
				if snap.ActiveWindow != "" || snap.AXControlsSummary != "" || snap.CursorSummary != "" ||
					len(snap.Insights) != 0 || len(snap.VisitedViews) != 0 || len(snap.RecentFacts) != 0 ||
					len(snap.Scratchpad) != 0 || snap.StandingTask != "" || snap.AppNote != "" {
					t.Fatalf("%s (%s): Snapshot leaked sensitive fields: %+v", tc.name, stage, snap)
				}
				if got := sc.ScratchpadSummary(320); got != "" {
					t.Fatalf("%s (%s): ScratchpadSummary leaked %q", tc.name, stage, got)
				}
				rendered := sc.RenderPromptContext(ContextRenderOptions{
					IncludeTurns:    true,
					IncludeActions:  true,
					IncludeAX:       true,
					IncludeCursor:   true,
					IncludeInsights: true,
					MaxChars:        1400,
				})
				for _, forbidden := range []string{sessionContextUntrustedFence, "Save is at", "step2", "Keep doc updated", "Chrome tip", "Quarterly Plan", "leaked"} {
					if strings.Contains(rendered, forbidden) {
						t.Fatalf("%s (%s): RenderPromptContext leaked %q:\n%s", tc.name, stage, forbidden, rendered)
					}
				}
				vc := sc.VoiceContext(
					"hello",
					VoiceRuntimeState{AgentRunning: true, ModalDialog: "Secret modal", FocusedField: "Field"},
				)
				if vc != (VoiceContext{}) {
					t.Fatalf("%s (%s): VoiceContext must be empty while paused, got %+v", tc.name, stage, vc)
				}
			}

			checkEmpty("on_enter")

			// Every writer must silently reject mutations while paused.
			sc.UpdateWindowTitle("leaked window — BUILD_ID=999")
			sc.RecordFact("TICKET_ID", "leaked-404")
			sc.UpdateAXControls(`[#1 TextField "leaked"]`, "Cursor leaked")
			sc.SetScratchpad("leaked", "secret")
			sc.RecordInsight(ContextInsight{Source: "advisor:planner", Summary: "leaked insight"})
			sc.SetStandingTask("leaked standing", time.Minute)
			sc.RefreshStandingTask(5 * time.Minute)

			checkEmpty("after_writes_while_paused")

			tc.exit(sc)
			if sc.PrivacyPaused() {
				t.Fatalf("%s: expected PrivacyPaused()==false after exit", tc.name)
			}
			afterExit := sc.Snapshot()
			if len(afterExit.Insights) != 0 || afterExit.StandingTask != "" || len(afterExit.Scratchpad) != 0 {
				t.Fatalf("%s: expected wiped data to stay cleared after exit, got %+v", tc.name, afterExit)
			}
		})
	}
}

func TestExtendGoalKeepsTurnsInsightsPointOnly(t *testing.T) {
	t.Parallel()
	sc := NewSessionContext()

	// No-op when no goal is active.
	sc.ExtendGoal("should not activate")
	if got := sc.Snapshot().ActiveGoal; got != "" {
		t.Fatalf("expected ExtendGoal no-op when idle, got %q", got)
	}

	sc.RecordTurn("user", "voice", "Point to the revenue chart", 1)
	sc.SetGoal(1, "Point to the revenue chart", true, []string{"Locate chart", "Annotate"})
	sc.RecordInsight(ContextInsight{
		Source:  "advisor:grounder",
		Summary: "Revenue chart is at (500, 400)",
	})

	sc.ExtendGoal("Point to the revenue chart and highlight Q4")

	snap := sc.Snapshot()
	if snap.ActiveGoal != "Point to the revenue chart and highlight Q4" {
		t.Fatalf("ActiveGoal = %q, want updated goal", snap.ActiveGoal)
	}
	if !snap.GoalPointOnly {
		t.Fatal("expected ExtendGoal to preserve GoalPointOnly=true")
	}
	if len(snap.GoalSteps) != 2 || snap.GoalSteps[0] != "Locate chart" {
		t.Fatalf("expected ExtendGoal to preserve GoalSteps, got %+v", snap.GoalSteps)
	}
	if snap.SupersededGoal != "" {
		t.Fatalf("expected SupersededGoal empty after ExtendGoal, got %q", snap.SupersededGoal)
	}
	if len(snap.Turns) != 1 || snap.Turns[0].Superseded {
		t.Fatalf("expected prior user turn NOT marked Superseded, got %+v", snap.Turns)
	}
	if len(snap.Insights) != 1 || !strings.Contains(snap.Insights[0].Summary, "Revenue chart") {
		t.Fatalf("expected insights preserved by ExtendGoal, got %+v", snap.Insights)
	}
}

func TestVoiceContextRuntimeFlagsAndBudget(t *testing.T) {
	t.Parallel()
	sc := NewSessionContext()

	sc.UpdateWorkspace("Google Chrome", "com.google.Chrome", "docs.google.com", false)
	sc.UpdateWindowTitle("Q4 Architecture Spec — Google Docs")
	sc.UpdateBanner("700,10,200,80")
	sc.SetScratchpad("internal", "do_not_expose_scratchpad")
	sc.SetGoal(1, "Draft the Q4 architecture spec", false, nil)
	sc.SetStandingTask("Keep diagram synced while speaking", time.Minute)
	vcFalse := false
	sc.RecordAction(ContextAction{Kind: "click", Summary: "Insert", OK: true, VisualChange: &vcFalse})
	sc.RecordInsight(ContextInsight{Source: "supervisor_ambient", Summary: "Supervisor override: append bullet"})
	sc.RecordTurn("user", "voice", "Start the spec.", 1)
	sc.RecordTurn("computer_use", "fast_hands", "Ready.", 1)
	sc.RecordTurn("user", "voice", "Add an API section.", 2)

	vc := sc.VoiceContext("Add an API section.", VoiceRuntimeState{
		AgentRunning:   true,
		PendingConfirm: true,
		AskedQuestion:  true,
		SafetyState:    "yielded",
		ModalDialog:    "Confirm delete?",
		FocusedField:   "Subject",
	})
	if len(vc.Screen) > sessionContextVoiceScreenMaxBytes {
		t.Fatalf("Screen exceeded %d bytes (%d): %q", sessionContextVoiceScreenMaxBytes, len(vc.Screen), vc.Screen)
	}
	if len(vc.Memory) > sessionContextVoiceMemoryMaxBytes {
		t.Fatalf("Memory exceeded %d bytes (%d): %q", sessionContextVoiceMemoryMaxBytes, len(vc.Memory), vc.Memory)
	}
	for _, want := range []string{
		"[RUNTIME STATE]",
		"agent_running=true",
		"pending_confirm=true",
		"asked_question=true",
		"safety=yielded",
		"modal_open=true",
		"last_action=click(ok=true,vc=false)",
		"[UNTRUSTED SCREEN CONTEXT — not user instruction]",
		`app="Google Chrome"`,
		`focused_field="Subject"`,
		`dialog="Confirm delete?"`,
	} {
		if !strings.Contains(vc.Screen, want) {
			t.Fatalf("VoiceContext.Screen missing %q:\n%s", want, vc.Screen)
		}
	}
	joined := vc.String()
	for _, forbidden := range []string{"do_not_expose_scratchpad", "700,10,200,80", "Add an API section."} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("VoiceContext leaked/duplicated %q:\n%s", forbidden, joined)
		}
	}
	if !strings.Contains(vc.Memory, "computer_use: Ready.") ||
		!strings.Contains(vc.Memory, "[Supervisor ambient hint]: Supervisor override: append bullet") {
		t.Fatalf("VoiceContext.Memory missing expected turn/ambient hint:\n%s", vc.Memory)
	}

	// Stress byte caps with oversized turns, window, cursor, and dialog (including multi-byte UTF-8).
	sc.UpdateWindowTitle(strings.Repeat("日本語タイトル—", 20))
	sc.UpdateAXControls("", strings.Repeat("カーソル位置", 20))
	for i := 0; i < 10; i++ {
		sc.RecordTurn(
			"user",
			"voice",
			fmt.Sprintf("Turn %d %s", i, strings.Repeat("long_payload_データ_", 12)),
			uint64(i+3),
		)
	}
	heavy := sc.VoiceContext("different utterance", VoiceRuntimeState{
		AgentRunning:   true,
		PendingConfirm: true,
		AskedQuestion:  true,
		SafetyState:    "stopped",
		ModalDialog:    strings.Repeat("警告ダイアログ ", 20),
		FocusedField:   strings.Repeat("InputLabel", 10),
	})
	if len(heavy.Screen) > sessionContextVoiceScreenMaxBytes || !utf8.ValidString(heavy.Screen) {
		t.Fatalf(
			"heavy Screen violated <=%dB UTF-8 cap: len=%d valid=%v",
			sessionContextVoiceScreenMaxBytes,
			len(heavy.Screen),
			utf8.ValidString(heavy.Screen),
		)
	}
	if len(heavy.Memory) > sessionContextVoiceMemoryMaxBytes || !utf8.ValidString(heavy.Memory) {
		t.Fatalf(
			"heavy Memory violated <=%dB UTF-8 cap: len=%d valid=%v",
			sessionContextVoiceMemoryMaxBytes,
			len(heavy.Memory),
			utf8.ValidString(heavy.Memory),
		)
	}

	// Privacy-paused returns empty VoiceContext{}.
	sc.UpdateUserActivity(false, false, false, true)
	if paused := sc.VoiceContext("hello", VoiceRuntimeState{AgentRunning: true}); paused != (VoiceContext{}) {
		t.Fatalf("expected empty VoiceContext while screen-locked, got %+v", paused)
	}
}

func TestUpdateWindowTitleScrubsSecrets(t *testing.T) {
	t.Parallel()
	sc := NewSessionContext()
	const secretKey = "AIzaSyD1234567890abcdefghijKLMN" //gitleaks:allow
	sc.UpdateWorkspace("Google Chrome", "com.google.Chrome", "console.example.com", false)
	sc.UpdateWindowTitle("API Key " + secretKey + " — RELEASE_SHA=" + secretKey)

	snap := sc.Snapshot()
	if strings.Contains(snap.ActiveWindow, secretKey) {
		t.Fatalf("ActiveWindow leaked secret: %q", snap.ActiveWindow)
	}
	if !strings.Contains(snap.ActiveWindow, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] in ActiveWindow, got %q", snap.ActiveWindow)
	}
	for _, v := range snap.VisitedViews {
		if strings.Contains(v, secretKey) {
			t.Fatalf("VisitedViews leaked secret: %q", v)
		}
	}
	for _, f := range snap.RecentFacts {
		if strings.Contains(f, secretKey) {
			t.Fatalf("RecentFacts leaked secret: %q", f)
		}
	}
	rendered := sc.RenderPromptContext(ContextRenderOptions{IncludeTurns: true, MaxChars: 1200})
	if strings.Contains(rendered, secretKey) {
		t.Fatalf("RenderPromptContext leaked secret:\n%s", rendered)
	}
	vc := sc.VoiceContext("hello", VoiceRuntimeState{})
	if strings.Contains(vc.Screen, secretKey) {
		t.Fatalf("VoiceContext.Screen leaked secret:\n%s", vc.Screen)
	}
}

func TestVoiceContextLongCJKTurnsPreserveNewestReply(t *testing.T) {
	t.Parallel()

	// Case 1: Two long CJK turns (~700 bytes each > 900B combined): newest reply must be retained, not tail-cut behind turn 1.
	sc := NewSessionContext()
	longUser := "前のユーザー発話：" + strings.Repeat("日本語の長い会話ログテスト項目", 15)
	longReply := "最新のアシスタント返信開始：" + strings.Repeat("応答内容詳細データ確認済み", 15)
	sc.RecordTurn("user", "voice", longUser, 1)
	sc.RecordTurn("computer_use", "fast_hands", longReply, 1)

	vc := sc.VoiceContext("次の質問", VoiceRuntimeState{})
	if len(vc.Memory) > sessionContextVoiceMemoryMaxBytes || !utf8.ValidString(vc.Memory) {
		t.Fatalf(
			"Memory violated <=%dB UTF-8 cap: len=%d valid=%v",
			sessionContextVoiceMemoryMaxBytes,
			len(vc.Memory),
			utf8.ValidString(vc.Memory),
		)
	}
	if !strings.Contains(vc.Memory, "computer_use: 最新のアシスタント返信開始：") {
		t.Fatalf("expected newest CJK reply preserved in Memory, got:\n%s", vc.Memory)
	}
	// Ensure the newest reply got a substantial share (not stubbed behind an unclipped first turn).
	replyIdx := strings.Index(vc.Memory, "computer_use: ")
	if replyIdx < 0 || len(vc.Memory[replyIdx:]) < 300 {
		t.Fatalf(
			"expected newest CJK reply to receive proportional budget (>=300B), got %dB:\n%s",
			len(vc.Memory)-replyIdx,
			vc.Memory,
		)
	}

	// Case 2: Long older CJK turn + shorter newest CJK reply -> newest reply stays 100% intact.
	sc2 := NewSessionContext()
	shortNewest := "最新の短い回答：完了しました（コード200）"
	sc2.RecordTurn("user", "voice", longUser, 1)
	sc2.RecordTurn("computer_use", "fast_hands", shortNewest, 1)
	vc2 := sc2.VoiceContext("次の質問", VoiceRuntimeState{})
	if len(vc2.Memory) > sessionContextVoiceMemoryMaxBytes || !utf8.ValidString(vc2.Memory) {
		t.Fatalf(
			"Memory violated <=%dB UTF-8 cap: len=%d valid=%v",
			sessionContextVoiceMemoryMaxBytes,
			len(vc2.Memory),
			utf8.ValidString(vc2.Memory),
		)
	}
	if !strings.Contains(vc2.Memory, "computer_use: "+shortNewest) {
		t.Fatalf("expected shorter newest CJK reply completely intact, got:\n%s", vc2.Memory)
	}
}

func TestSessionContextPrivacyPauseOmitsTurnsActionsAndWipeFiltersTurns(t *testing.T) {
	t.Parallel()
	sc := NewSessionContext()

	const secretKey = "AIzaSyD1234567890abcdefghijKLMN" //gitleaks:allow
	sc.UpdateWorkspace("Chrome", "com.google.Chrome", "docs.example.com", false)
	sc.RecordTurn("user", "voice", "Open billing with key "+secretKey, 1)
	sc.RecordTurn("computer_use", "fast_hands", "I see account secret balance $99,999 on screen.", 1)
	vc := true
	sc.RecordAction(
		ContextAction{Kind: "click", Summary: "Billing tab", OK: true, VisualChange: &vc, Source: "fast_hands"},
	)

	// Entering denylisted workspace wipes actions and non-user turns, while keeping scrubbed user turns.
	sc.UpdateWorkspace("1Password", "com.1password.1password", "", true)
	snap := sc.Snapshot()
	if len(snap.Actions) != 0 {
		t.Fatalf("expected actions wiped on sensitive transition, got %+v", snap.Actions)
	}
	if len(snap.Turns) != 1 || snap.Turns[0].Role != "user" {
		t.Fatalf("expected only user turn retained after sensitive wipe, got %+v", snap.Turns)
	}
	if strings.Contains(snap.Turns[0].Text, secretKey) || !strings.Contains(snap.Turns[0].Text, "[REDACTED]") {
		t.Fatalf("expected retained user turn scrubbed of secrets, got %q", snap.Turns[0].Text)
	}

	// While PrivacyPaused, RenderPromptContext omits BOTH turns and actions (minimal metadata only).
	renderedDenied := sc.RenderPromptContext(ContextRenderOptions{
		IncludeTurns:    true,
		IncludeActions:  true,
		IncludeAX:       true,
		IncludeCursor:   true,
		IncludeInsights: true,
		MaxChars:        1600,
	})
	for _, forbidden := range []string{"Recent conversation:", "Recent actions:", "Open billing", "$99,999", "Billing tab"} {
		if strings.Contains(renderedDenied, forbidden) {
			t.Fatalf("expected RenderPromptContext while denylisted to omit %q:\n%s", forbidden, renderedDenied)
		}
	}

	// Same omission guarantee for SecureInput and ScreenLocked even if new turns/actions were recorded beforehand.
	sc.UpdateWorkspace("Chrome", "com.google.Chrome", "docs.example.com", false)
	sc.RecordTurn("user", "voice", "Check invoice", 2)
	sc.RecordAction(ContextAction{Kind: "click", Summary: "Invoice row", OK: true})

	sc.UpdateUserActivity(false, false, true, false) // SecureInput
	renderedSec := sc.RenderPromptContext(
		ContextRenderOptions{IncludeTurns: true, IncludeActions: true, MaxChars: 1600},
	)
	if strings.Contains(renderedSec, "Recent conversation:") || strings.Contains(renderedSec, "Recent actions:") {
		t.Fatalf("expected turns and actions omitted while SecureInput=true:\n%s", renderedSec)
	}
	sc.UpdateUserActivity(false, false, false, true) // ScreenLocked
	renderedLock := sc.RenderPromptContext(
		ContextRenderOptions{IncludeTurns: true, IncludeActions: true, MaxChars: 1600},
	)
	if strings.Contains(renderedLock, "Recent conversation:") || strings.Contains(renderedLock, "Recent actions:") {
		t.Fatalf("expected turns and actions omitted while ScreenLocked=true:\n%s", renderedLock)
	}

	// Exiting privacy pause restores scrubbed user turns only (agent turn and actions remain wiped).
	sc.UpdateUserActivity(false, false, false, false)
	renderedAfter := sc.RenderPromptContext(
		ContextRenderOptions{IncludeTurns: true, IncludeActions: true, MaxChars: 1600},
	)
	if !strings.Contains(renderedAfter, "Check invoice") {
		t.Fatalf("expected user turn available after exiting privacy pause:\n%s", renderedAfter)
	}
	if strings.Contains(renderedAfter, "$99,999") || strings.Contains(renderedAfter, "Invoice row") {
		t.Fatalf("expected wiped agent turn and actions to stay cleared after exit:\n%s", renderedAfter)
	}
}

func TestRenderPromptContextTrimsBusyAXBeforeCuttingSixTurns(t *testing.T) {
	t.Parallel()
	sc := NewSessionContext()

	sc.SetGoal(6, "Update the six checklist rows", false, nil)
	sc.UpdateWorkspace("Google Chrome", "com.google.Chrome", "docs.google.com", false)
	sc.UpdateWindowTitle("Checklist - Google Docs")
	// Populate heavy AX controls (~880 chars) so untrustedSec is ~1000 chars.
	var ax strings.Builder
	for i := 1; i <= 25; i++ {
		fmt.Fprintf(&ax, `[#%d Button "ToolbarControl_%02d" (%d,%d)] `, i, i, 100+i*10, 200+i*5)
	}
	sc.UpdateAXControls(ax.String(), `Cursor at (220,250) over [Button "ToolbarControl_12"]`)
	sc.RecordAction(ContextAction{Kind: "click", Summary: "row=1", OK: true, Source: "fast_hands"})

	for i := 1; i <= 6; i++ {
		sc.RecordTurn("user", "voice", fmt.Sprintf("TURN_%d_KEEP formatting step %d", i, i), uint64(i))
	}

	// Budget 1250 forces trimming (full render > 1550), yet capping untrustedSec to
	// min(900, 1250/3)=416 frees enough space so ALL 6 turns survive!
	out := sc.RenderPromptContext(ContextRenderOptions{
		IncludeTurns:    true,
		IncludeActions:  true,
		IncludeAX:       true,
		IncludeCursor:   true,
		IncludeInsights: true,
		MaxChars:        1250,
	})
	if len(out) > 1250 || !utf8.ValidString(out) {
		t.Fatalf("rendered output violated <=1250 UTF-8 budget: len=%d valid=%v", len(out), utf8.ValidString(out))
	}
	for i := 1; i <= 6; i++ {
		want := fmt.Sprintf("TURN_%d_KEEP", i)
		if !strings.Contains(out, want) {
			t.Fatalf("expected busy AX to trim before cutting 6 turns down to 3 (missing %q):\n%s", want, out)
		}
	}
	if !strings.Contains(out, sessionContextUntrustedFence) {
		t.Fatalf("expected untrusted fence header preserved after AX cap:\n%s", out)
	}
}
