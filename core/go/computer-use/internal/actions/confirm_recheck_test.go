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

package actions

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
)

func TestDialogTextMatchesNormalizationAndTruncation(t *testing.T) {
	t.Parallel()

	// macOS ax_info (" ") vs ax_controls_snapshot (" — ") separator variants.
	if !dialogTextMatches(
		"Delete 'Report 12'? This cannot be undone.",
		"Delete 'Report 12'? — This cannot be undone.",
	) {
		t.Fatal("expected em-dash vs space producer variants to match")
	}

	// Real dialog swap must NOT match.
	if dialogTextMatches(
		"Delete 'Report 12'? This cannot be undone.",
		"Delete 'Report 13'? This cannot be undone.",
	) {
		t.Fatal("expected different report numbers not to match")
	}

	// Closed dialog must NOT match.
	if dialogTextMatches("Delete 'Report 12'? This cannot be undone.", "") {
		t.Fatal("expected closed dialog not to match")
	}

	// Truncation near 200-char desktop.State cap: " — " hits 200 runes slightly earlier than " ".
	basePrefix := "Confirm permanent deletion of archive 'Q4-2026-Final-Backup-Production-Database-Snapshot' from shared workspace?"
	tail := "This action removes all 1,420 historical snapshots and cannot be undone once started."
	spaceVariant := basePrefix + " " + tail
	emDashVariant := basePrefix + " — " + tail
	truncSpace := string([]rune(spaceVariant)[:200])
	truncEmDash := string([]rune(emDashVariant)[:200])
	if !dialogTextMatches(truncSpace, truncEmDash) {
		t.Fatalf("expected 200-char truncated variants to match:\nA=%q\nB=%q", truncSpace, truncEmDash)
	}

	// Short prefix must NEVER match a 200-char dialog.
	if dialogTextMatches("Confirm permanent deletion", truncSpace) {
		t.Fatal("expected short prefix not to match truncated 200-char dialog")
	}

	// Two different 200-char dialogs must NOT match.
	otherPrefix := "Confirm permanent deletion of archive 'Q3-2025-Final-Backup-Production-Database-Snapshot' from shared workspace?"
	otherTrunc := string([]rune(otherPrefix + " " + tail)[:200])
	if dialogTextMatches(truncSpace, otherTrunc) {
		t.Fatal("expected different 200-char dialogs not to match")
	}
}

func TestRespondConfirmKeyboardFocusShiftAndHardDenyRecheck(t *testing.T) {
	t.Parallel()

	t.Run("HotkeyAppFocusShiftAborts", func(t *testing.T) {
		var cur atomic.Pointer[FrameInfo]
		cur.Store(&FrameInfo{FrameID: 1, FocusedApp: "Finder", FocusedWindow: "Desktop"})
		br := newFakeBridge()
		exec := NewExecutor(Config{
			Bridge:        br,
			Safety:        safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
			FrameSnapshot: func() FrameInfo { return *cur.Load() },
		})

		res := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:      "kb-app-shift",
			Kind:    protocol.ActionHotkey,
			FrameID: 1,
			Args:    map[string]any{"keys": []string{"cmd", "q"}},
		})
		if res.Status != "awaiting_user" {
			t.Fatalf("expected awaiting_user, got %+v", res)
		}

		// Focus shifts to a different app before physical Allow.
		cur.Store(&FrameInfo{FrameID: 2, FocusedApp: "Final Cut Pro", FocusedWindow: "Timeline"})
		confRes, err := exec.RespondConfirm(context.Background(), "kb-app-shift", true, true)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if confRes.OK || confRes.Status != "screen_changed" || !strings.Contains(confRes.Error, "focus_changed") {
			t.Fatalf("expected screen_changed/focus_changed abort, got %+v", confRes)
		}
		if len(br.actions) != 0 {
			t.Fatalf("expected 0 committed actions after focus shift, got %d", len(br.actions))
		}
	})

	t.Run("HotkeyFocusShiftIntoVaultBlockedByHardDeny", func(t *testing.T) {
		var cur atomic.Pointer[FrameInfo]
		cur.Store(&FrameInfo{FrameID: 1, FocusedApp: "Finder", FocusedWindow: "Desktop"})
		br := newFakeBridge()
		exec := NewExecutor(Config{
			Bridge:        br,
			Safety:        safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
			FrameSnapshot: func() FrameInfo { return *cur.Load() },
		})

		res := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:      "kb-vault",
			Kind:    protocol.ActionHotkey,
			FrameID: 1,
			Args:    map[string]any{"keys": []string{"cmd", "q"}},
		})
		if res.Status != "awaiting_user" {
			t.Fatalf("expected awaiting_user, got %+v", res)
		}

		cur.Store(&FrameInfo{FrameID: 2, FocusedApp: "1Password", FocusedWindow: "Vault"})
		confRes, err := exec.RespondConfirm(context.Background(), "kb-vault", true, true)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if confRes.OK || confRes.Status != "blocked" || confRes.Verdict == nil || confRes.Verdict.Tier != protocol.TierBlock {
			t.Fatalf("expected TierBlock hard-deny on vault shift, got %+v", confRes)
		}
		if len(br.actions) != 0 {
			t.Fatalf("expected 0 committed actions on vault shift, got %d", len(br.actions))
		}
	})

	t.Run("PressKeyReturnSecureInputBlockedByHardDeny", func(t *testing.T) {
		var cur atomic.Pointer[FrameInfo]
		cur.Store(&FrameInfo{
			FrameID:       1,
			FocusedApp:    "Finder",
			FocusedWindow: "Delete Report",
			DialogText:    "Delete 'Report 12'? This cannot be undone.",
			Layer:         "dialog",
		})
		br := newFakeBridge()
		exec := NewExecutor(Config{
			Bridge:        br,
			Safety:        safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			FrameSnapshot: func() FrameInfo { return *cur.Load() },
		})

		res := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:      "kb-secure-input",
			Kind:    protocol.ActionPressKey,
			FrameID: 1,
			Args:    map[string]any{"key": "Return"},
		})
		if res.Status != "awaiting_user" {
			t.Fatalf("expected awaiting_user, got %+v", res)
		}

		// Same app, but SecureInput becomes active before Allow.
		cur.Store(&FrameInfo{
			FrameID:       2,
			FocusedApp:    "Finder",
			FocusedWindow: "Delete Report",
			DialogText:    "Delete 'Report 12'? This cannot be undone.",
			Layer:         "dialog",
			SecureInput:   true,
		})
		confRes, err := exec.RespondConfirm(context.Background(), "kb-secure-input", true, true)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if confRes.OK || confRes.Status != "blocked" || confRes.Verdict == nil || confRes.Verdict.Tier != protocol.TierBlock {
			t.Fatalf("expected TierBlock hard-deny when SecureInput=true at commit, got %+v", confRes)
		}
		if len(br.actions) != 0 {
			t.Fatalf("expected 0 committed actions when SecureInput=true, got %d", len(br.actions))
		}
	})

	t.Run("TypeTextAXSecureTextFieldBlockedByHardDeny", func(t *testing.T) {
		var cur atomic.Pointer[FrameInfo]
		cur.Store(&FrameInfo{FrameID: 1, FocusedApp: "Safari", FocusedWindow: "Checkout"})
		br := newFakeBridge()
		eng := safety.NewEngine(safety.EngineConfig{
			ProbeEnabled: true,
			Probe: funcSafetyBackend{
				fn: func(_ context.Context, _ safety.Context) protocol.SafetyVerdict {
					return protocol.SafetyVerdict{
						Tier:   protocol.TierConfirmRequired,
						Source: protocol.SourceDecisionsAPI,
						Reason: "sensitive checkout form",
					}
				},
			},
		})
		exec := NewExecutor(Config{
			Bridge:        br,
			Safety:        eng,
			FrameSnapshot: func() FrameInfo { return *cur.Load() },
		})

		res := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:      "kb-ax-secure",
			Kind:    protocol.ActionTypeText,
			FrameID: 1,
			Args:    map[string]any{"text": "alice@example.com"},
		})
		if res.Status != "awaiting_user" {
			t.Fatalf("expected awaiting_user, got %+v", res)
		}

		cur.Store(&FrameInfo{
			FrameID:       2,
			FocusedApp:    "Safari",
			FocusedWindow: "Checkout",
			AXRole:        "AXSecureTextField",
		})
		confRes, err := exec.RespondConfirm(context.Background(), "kb-ax-secure", true, true)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if confRes.OK || confRes.Status != "blocked" || confRes.Verdict == nil || confRes.Verdict.Tier != protocol.TierBlock {
			t.Fatalf("expected TierBlock on AXSecureTextField at commit, got %+v", confRes)
		}
		if len(br.actions) != 0 {
			t.Fatalf("expected 0 committed actions on AXSecureTextField, got %d", len(br.actions))
		}
	})

	t.Run("DialogProducerVariantsEmDashVsSpaceCommitCleanly", func(t *testing.T) {
		var cur atomic.Pointer[FrameInfo]
		// Proposed from ax_controls_snapshot (" — " join).
		cur.Store(&FrameInfo{
			FrameID:       1,
			FocusedApp:    "Finder",
			FocusedWindow: "Delete Report",
			DialogText:    "Delete 'Report 12'? — This cannot be undone.",
			Layer:         "dialog",
		})
		br := newFakeBridge()
		exec := NewExecutor(Config{
			Bridge:        br,
			Safety:        safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			FrameSnapshot: func() FrameInfo { return *cur.Load() },
		})

		res := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:      "kb-dialog-emdash",
			Kind:    protocol.ActionPressKey,
			FrameID: 1,
			Args:    map[string]any{"key": "Return"},
		})
		if res.Status != "awaiting_user" {
			t.Fatalf("expected awaiting_user, got %+v", res)
		}

		// Commit sees ax_info (" " join) for the exact same macOS alert.
		cur.Store(&FrameInfo{
			FrameID:       2,
			FocusedApp:    "Finder",
			FocusedWindow: "Delete Report",
			DialogText:    "Delete 'Report 12'? This cannot be undone.",
			Layer:         "dialog",
		})
		confRes, err := exec.RespondConfirm(context.Background(), "kb-dialog-emdash", true, true)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !confRes.OK || confRes.Status != "ok" {
			t.Fatalf("expected ok across ax_controls_snapshot/ax_info separator variants, got %+v", confRes)
		}
		if len(br.actions) != 1 {
			t.Fatalf("expected 1 committed action, got %d", len(br.actions))
		}
	})

	t.Run("TransientEmptyDialogRecoveredByRefreshCommitsCleanly", func(t *testing.T) {
		var cur atomic.Pointer[FrameInfo]
		cur.Store(&FrameInfo{
			FrameID:       1,
			FocusedApp:    "Finder",
			FocusedWindow: "Delete Report",
			DialogText:    "Delete 'Report 12'? — This cannot be undone.",
			Layer:         "dialog",
		})
		br := newFakeBridge()
		br.requestFrameFn = func(_ context.Context) error {
			// Simulate host delivering refreshed dialog snapshot shortly after RequestFrame.
			go func() {
				time.Sleep(20 * time.Millisecond)
				cur.Store(&FrameInfo{
					FrameID:       3,
					FocusedApp:    "Finder",
					FocusedWindow: "Delete Report",
					DialogText:    "Delete 'Report 12'? This cannot be undone.",
					Layer:         "dialog",
				})
			}()
			return nil
		}
		exec := NewExecutor(Config{
			Bridge:        br,
			Safety:        safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			FrameSnapshot: func() FrameInfo { return *cur.Load() },
		})

		res := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:      "kb-transient-empty",
			Kind:    protocol.ActionPressKey,
			FrameID: 1,
			Args:    map[string]any{"key": "Return"},
		})
		if res.Status != "awaiting_user" {
			t.Fatalf("expected awaiting_user, got %+v", res)
		}

		// ax_info transiently omits DialogText while app and window are unchanged.
		cur.Store(&FrameInfo{
			FrameID:       2,
			FocusedApp:    "Finder",
			FocusedWindow: "Delete Report",
			DialogText:    "",
			Layer:         "",
		})
		confRes, err := exec.RespondConfirm(context.Background(), "kb-transient-empty", true, true)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !confRes.OK || confRes.Status != "ok" {
			t.Fatalf("expected ok after transient empty DialogText recovered by refresh, got %+v", confRes)
		}
		br.mu.Lock()
		frameReqs := br.frameReqs
		sent := len(br.actions)
		br.mu.Unlock()
		if frameReqs == 0 {
			t.Fatal("expected RequestFrame called to refresh transient empty DialogText")
		}
		if sent != 1 {
			t.Fatalf("expected 1 committed action, got %d", sent)
		}
	})

	t.Run("MacOSScreenshotFilenameMismatchResolvedByRefresh", func(t *testing.T) {
		const (
			scannerText = "You can't undo this action."
			axInfoText  = "Are you sure you want to delete 'Screenshot 2026-12-29 at 09.13.22.png'? You can't undo this action."
			swappedText = "Are you sure you want to delete 'Quarterly-Taxes-2026.pdf'? You can't undo this action."
		)

		for _, tc := range []struct {
			name       string
			proposal   string
			initialCur string
			refreshed  string
			wantOK     bool
			wantStatus string
		}{
			{
				name:       "ScannerToAXInfoResolvesViaRefresh",
				proposal:   scannerText,
				initialCur: axInfoText,
				refreshed:  scannerText,
				wantOK:     true,
				wantStatus: "ok",
			},
			{
				name:       "AXInfoToScannerResolvesViaRefresh",
				proposal:   axInfoText,
				initialCur: scannerText,
				refreshed:  axInfoText,
				wantOK:     true,
				wantStatus: "ok",
			},
			{
				name:       "GenuineSameWindowDialogSwapStillAborts",
				proposal:   axInfoText,
				initialCur: swappedText,
				refreshed:  swappedText,
				wantOK:     false,
				wantStatus: "screen_changed",
			},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var cur atomic.Pointer[FrameInfo]
				cur.Store(&FrameInfo{
					FrameID:       1,
					FocusedApp:    "Finder",
					FocusedWindow: "Delete",
					DialogText:    tc.proposal,
					Layer:         "dialog",
				})
				br := newFakeBridge()
				br.requestFrameFn = func(_ context.Context) error {
					go func() {
						time.Sleep(20 * time.Millisecond)
						cur.Store(&FrameInfo{
							FrameID:       3,
							FocusedApp:    "Finder",
							FocusedWindow: "Delete",
							DialogText:    tc.refreshed,
							Layer:         "dialog",
						})
					}()
					return nil
				}
				exec := NewExecutor(Config{
					Bridge: br,
					Safety: safety.NewEngine(safety.EngineConfig{
						ProbeEnabled: true,
						Probe: funcSafetyBackend{
							fn: func(_ context.Context, _ safety.Context) protocol.SafetyVerdict {
								return protocol.SafetyVerdict{
									Tier:   protocol.TierConfirmRequired,
									Source: protocol.SourceDecisionsAPI,
									Reason: "destructive delete alert",
								}
							},
						},
					}),
					FrameSnapshot: func() FrameInfo { return *cur.Load() },
				})

				actionID := "kb-mac-mismatch-" + tc.name
				res := exec.Execute(context.Background(), protocol.ActionCommand{
					ID:      actionID,
					Kind:    protocol.ActionPressKey,
					FrameID: 1,
					Args:    map[string]any{"key": "Return"},
				})
				if res.Status != "awaiting_user" {
					t.Fatalf("expected awaiting_user, got %+v", res)
				}

				cur.Store(&FrameInfo{
					FrameID:       2,
					FocusedApp:    "Finder",
					FocusedWindow: "Delete",
					DialogText:    tc.initialCur,
					Layer:         "dialog",
				})
				confRes, err := exec.RespondConfirm(context.Background(), actionID, true, true)
				if err != nil {
					t.Fatalf("unexpected err: %v", err)
				}
				if confRes.OK != tc.wantOK || confRes.Status != tc.wantStatus {
					t.Fatalf("got ok=%v status=%q (err=%q), want ok=%v status=%q", confRes.OK, confRes.Status, confRes.Error, tc.wantOK, tc.wantStatus)
				}
				br.mu.Lock()
				frameReqs := br.frameReqs
				sent := len(br.actions)
				br.mu.Unlock()
				if frameReqs == 0 {
					t.Fatal("expected RequestFrame called on non-empty DialogText mismatch")
				}
				wantSent := 0
				if tc.wantOK {
					wantSent = 1
				}
				if sent != wantSent {
					t.Fatalf("expected %d committed actions, got %d", wantSent, sent)
				}
			})
		}
	})

	t.Run("GenuinelyClosedDialogAbortsEvenWithCmdDialogText", func(t *testing.T) {
		var cur atomic.Pointer[FrameInfo]
		cur.Store(&FrameInfo{
			FrameID:       1,
			FocusedApp:    "Finder",
			FocusedWindow: "Delete Report",
			DialogText:    "Delete 'Report 12'? This cannot be undone.",
			Layer:         "dialog",
		})
		br := newFakeBridge()
		exec := NewExecutor(Config{
			Bridge:        br,
			Safety:        safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			FrameSnapshot: func() FrameInfo { return *cur.Load() },
		})

		res := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:         "kb-dialog-closed",
			Kind:       protocol.ActionPressKey,
			FrameID:    1,
			Args:       map[string]any{"key": "Return"},
			DialogText: "Delete 'Report 12'? This cannot be undone.",
		})
		if res.Status != "awaiting_user" {
			t.Fatalf("expected awaiting_user, got %+v", res)
		}

		// Dialog genuinely closed before Allow; cmd.DialogText must NOT hide the empty frame.
		cur.Store(&FrameInfo{
			FrameID:       2,
			FocusedApp:    "Finder",
			FocusedWindow: "Delete Report",
			DialogText:    "",
		})
		confRes, err := exec.RespondConfirm(context.Background(), "kb-dialog-closed", true, true)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if confRes.OK || confRes.Status != "screen_changed" || !strings.Contains(confRes.Error, "focus_changed") {
			t.Fatalf("expected screen_changed/focus_changed when dialog genuinely closed, got %+v", confRes)
		}
		if len(br.actions) != 0 {
			t.Fatalf("expected 0 committed actions on closed dialog, got %d", len(br.actions))
		}
	})

	t.Run("DialogChangeInSameAppAborts", func(t *testing.T) {
		var cur atomic.Pointer[FrameInfo]
		cur.Store(&FrameInfo{
			FrameID:       1,
			FocusedApp:    "Finder",
			FocusedWindow: "Delete Report",
			DialogText:    "Delete 'Report 12'? This cannot be undone.",
			Layer:         "dialog",
		})
		br := newFakeBridge()
		exec := NewExecutor(Config{
			Bridge:        br,
			Safety:        safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			FrameSnapshot: func() FrameInfo { return *cur.Load() },
		})

		res := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:      "kb-dialog-swap",
			Kind:    protocol.ActionPressKey,
			FrameID: 1,
			Args:    map[string]any{"key": "Return"},
		})
		if res.Status != "awaiting_user" {
			t.Fatalf("expected awaiting_user, got %+v", res)
		}

		cur.Store(&FrameInfo{
			FrameID:       2,
			FocusedApp:    "Finder",
			FocusedWindow: "Empty Trash",
			DialogText:    "Permanently erase all items in the Trash? This cannot be undone.",
			Layer:         "dialog",
		})
		confRes, err := exec.RespondConfirm(context.Background(), "kb-dialog-swap", true, true)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if confRes.OK || confRes.Status != "screen_changed" || !strings.Contains(confRes.Error, "focus_changed") {
			t.Fatalf("expected screen_changed/focus_changed on dialog swap, got %+v", confRes)
		}
		if len(br.actions) != 0 {
			t.Fatalf("expected 0 committed actions on dialog swap, got %d", len(br.actions))
		}
	})

	t.Run("SameFocusAndDialogCommitsCleanly", func(t *testing.T) {
		var cur atomic.Pointer[FrameInfo]
		cur.Store(&FrameInfo{
			FrameID:       1,
			FocusedApp:    "Finder",
			FocusedWindow: "Delete Report",
			DialogText:    "Delete 'Report 12'? This cannot be undone.",
			Layer:         "dialog",
		})
		br := newFakeBridge()
		exec := NewExecutor(Config{
			Bridge:        br,
			Safety:        safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			FrameSnapshot: func() FrameInfo { return *cur.Load() },
		})

		res := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:      "kb-same-ok",
			Kind:    protocol.ActionPressKey,
			FrameID: 1,
			Args:    map[string]any{"key": "Return"},
		})
		if res.Status != "awaiting_user" {
			t.Fatalf("expected awaiting_user, got %+v", res)
		}

		confRes, err := exec.RespondConfirm(context.Background(), "kb-same-ok", true, true)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !confRes.OK || confRes.Status != "ok" {
			t.Fatalf("expected ok when focus and dialog unchanged, got %+v", confRes)
		}
		if len(br.actions) != 1 {
			t.Fatalf("expected 1 committed action, got %d", len(br.actions))
		}
	})
}

func TestReviewPauseKeyboardFocusShiftAndHardDenyRecheck(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name               string
		nextFrame          FrameInfo
		wantStatus         string
		wantTier           protocol.SafetyTier
		wantPendingConfirm bool
	}{
		{
			name:       "AppFocusShiftAborts",
			nextFrame:  FrameInfo{FrameID: 2, FocusedApp: "Final Cut Pro", FocusedWindow: "Timeline"},
			wantStatus: "screen_changed",
		},
		{
			name: "DifferentAppDestructiveDialogAbortsNotEscalate",
			nextFrame: FrameInfo{
				FrameID:       2,
				FocusedApp:    "Finder",
				FocusedWindow: "Empty Trash",
				DialogText:    "Empty Trash? This cannot be undone.",
				Layer:         "dialog",
			},
			wantStatus: "screen_changed",
		},
		{
			name:       "VaultFocusShiftBlocked",
			nextFrame:  FrameInfo{FrameID: 2, FocusedApp: "1Password", FocusedWindow: "Vault"},
			wantStatus: "blocked",
			wantTier:   protocol.TierBlock,
		},
		{
			name:       "SecureInputBlocked",
			nextFrame:  FrameInfo{FrameID: 2, FocusedApp: "Slack", FocusedWindow: "#general", SecureInput: true},
			wantStatus: "blocked",
			wantTier:   protocol.TierBlock,
		},
		{
			name: "DestructiveDialogAppearedEscalatesToRealPendingConfirm",
			nextFrame: FrameInfo{
				FrameID:       2,
				FocusedApp:    "Slack",
				FocusedWindow: "#general",
				DialogText:    "Permanently delete this channel? This cannot be undone.",
				Layer:         "dialog",
			},
			wantStatus:         "awaiting_user",
			wantTier:           protocol.TierConfirmRequired,
			wantPendingConfirm: true,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var cur atomic.Pointer[FrameInfo]
			cur.Store(&FrameInfo{FrameID: 1, FocusedApp: "Slack", FocusedWindow: "#general"})
			br := newFakeBridge()
			ctrl := safety.NewReviewPauseController(30 * time.Millisecond)
			eng := safety.NewEngine(safety.EngineConfig{
				ProbeEnabled: false,
				ReviewPauseS: 0.03,
			})
			var (
				evMu            sync.Mutex
				confirmEventIDs []string
				exec            *Executor
			)
			exec = NewExecutor(Config{
				Bridge:        br,
				Safety:        eng,
				Controller:    ctrl,
				FrameSnapshot: func() FrameInfo { return *cur.Load() },
				OnSafetyEvent: func(v protocol.SafetyVerdict, cmd *protocol.ActionCommand) {
					if v.Tier == protocol.TierReviewPause {
						next := tc.nextFrame
						cur.Store(&next)
					}
					if v.Tier == protocol.TierConfirmRequired && cmd != nil {
						// Invariant: every emitted confirm_required event must already
						// have a matching entry in PendingConfirmIDs().
						if !slices.Contains(exec.PendingConfirmIDs(), cmd.ID) {
							t.Errorf("emitted confirm_required for %q without matching pendingConfirm", cmd.ID)
						}
						evMu.Lock()
						confirmEventIDs = append(confirmEventIDs, cmd.ID)
						evMu.Unlock()
					}
				},
			})

			res := exec.Execute(context.Background(), protocol.ActionCommand{
				Kind:    protocol.ActionPressKey,
				FrameID: 1,
				Args:    map[string]any{"key": "Return"},
			})
			if res.OK || res.Status != tc.wantStatus {
				t.Fatalf("expected status=%q, got %+v", tc.wantStatus, res)
			}
			if tc.wantTier != "" && (res.Verdict == nil || res.Verdict.Tier != tc.wantTier) {
				t.Fatalf("expected verdict tier=%q, got %+v", tc.wantTier, res.Verdict)
			}
			if len(br.actions) != 0 {
				t.Fatalf("expected 0 committed actions before confirmation, got %d", len(br.actions))
			}

			pendingIDs := exec.PendingConfirmIDs()
			evMu.Lock()
			emittedConfirmIDs := append([]string(nil), confirmEventIDs...)
			evMu.Unlock()
			if tc.wantPendingConfirm {
				if !slices.Contains(pendingIDs, res.ActionID) || !slices.Contains(emittedConfirmIDs, res.ActionID) {
					t.Fatalf("expected pendingConfirm + confirm_required event for %q; pending=%v emitted=%v", res.ActionID, pendingIDs, emittedConfirmIDs)
				}
				// Physical confirmation must succeed cleanly on the escalated pendingConfirm.
				confRes, err := exec.RespondConfirm(context.Background(), res.ActionID, true, true)
				if err != nil || !confRes.OK || confRes.Status != "ok" {
					t.Fatalf("expected RespondConfirm ok on escalated pending confirm, got res=%+v err=%v", confRes, err)
				}
				if len(br.actions) != 1 {
					t.Fatalf("expected 1 committed action after RespondConfirm, got %d", len(br.actions))
				}
			} else {
				if len(pendingIDs) != 0 || len(emittedConfirmIDs) != 0 {
					t.Fatalf("expected zero orphan confirm_required events or pending confirms; pending=%v emitted=%v", pendingIDs, emittedConfirmIDs)
				}
			}
		})
	}
}
