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
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/vision"
)

const (
	postMutateAuditPaintSettle           = 150 * time.Millisecond
	plannerMaxPromotedMonitorAuditVetoes = 2
)

// supervisorTurnState encapsulates all mutex-guarded supervisor, quick_check,
// and shadow_verifier state shared across the turn loop and async workers.
type supervisorTurnState struct {
	mu                          sync.Mutex
	inFlight                    bool
	quickMoves                  string
	quickCheckSilent            atomic.Bool
	quickCheckFails             atomic.Int32
	quickApprovedMutateSeq      int
	quickApprovedFrame          *LatestFrame
	quickApprovedGoalEpoch      int64
	quickMonitorDue             bool
	quickAuditDue               bool
	quickCheckedSeq             int
	quickCheckedEpoch           int64
	monitorCancel               context.CancelFunc
	monitorDone                 chan struct{}
	monitorMode                 string
	monitorMutateSeq            int
	monitorGoalEpoch            int64
	cachedComplete              bool
	completeFrameID             int64
	completeMutateSeq           int
	completeGoalEpoch           int64
	awaitingActorAfterDirective bool
	pendingGuidance             string
	pendingMutateSeq            int
	pendingIsSynthetic          bool
	lastMonitorGuidance         string
	lastGuidanceAt              time.Time
	lastGuidanceStep            int
	sawUnresolvedGuidance       bool
	continueVetoed              bool
	staleDiscardStreak          int
	planPending                 int
	stepAbort                   func(completedMutateSeq int) bool
	auditAbort                  func(completedMutateSeq int) bool
	shadowMismatchStreak        int
}

func (s *supervisorTurnState) clearMonitorGuidanceLocked() {
	s.sawUnresolvedGuidance = false
	s.lastMonitorGuidance = ""
	s.lastGuidanceAt = time.Time{}
	s.lastGuidanceStep = 0
}

func (s *supervisorTurnState) clearPendingGuidanceLocked() {
	s.pendingGuidance = ""
	s.pendingMutateSeq = 0
	s.pendingIsSynthetic = false
	s.lastMonitorGuidance = ""
	s.lastGuidanceAt = time.Time{}
	s.lastGuidanceStep = 0
}

func (s *supervisorTurnState) resetMonitorComplete() {
	s.mu.Lock()
	s.cachedComplete = false
	s.completeMutateSeq = 0
	s.completeFrameID = 0
	s.completeGoalEpoch = 0
	s.quickApprovedMutateSeq = 0
	s.quickApprovedFrame = nil
	s.quickApprovedGoalEpoch = 0
	s.mu.Unlock()
}

func (s *supervisorTurnState) resetOnDirective(requireActorStep bool) {
	s.mu.Lock()
	s.cachedComplete = false
	s.completeFrameID = 0
	s.completeMutateSeq = 0
	s.completeGoalEpoch = 0
	s.quickApprovedMutateSeq = 0
	s.quickApprovedFrame = nil
	s.quickApprovedGoalEpoch = 0
	if requireActorStep {
		s.awaitingActorAfterDirective = true
	}
	s.clearPendingGuidanceLocked()
	s.sawUnresolvedGuidance = false
	s.continueVetoed = false
	s.staleDiscardStreak = 0
	cancelMonitor := s.monitorCancel
	s.monitorCancel = nil
	s.mu.Unlock()
	if cancelMonitor != nil {
		cancelMonitor()
	}
}

func (s *supervisorTurnState) clearAwaitingActorAfterDirective() {
	s.mu.Lock()
	s.awaitingActorAfterDirective = false
	s.mu.Unlock()
}

func (s *supervisorTurnState) isAwaitingActorAfterDirective() bool {
	s.mu.Lock()
	v := s.awaitingActorAfterDirective
	s.mu.Unlock()
	return v
}

func (s *supervisorTurnState) isCompleteForMutateSeqLocked(mutateSeq int, prevVisualMutated bool) bool {
	return s.completeMutateSeq > 0 &&
		(s.completeMutateSeq == mutateSeq || (!prevVisualMutated && mutateSeq-s.completeMutateSeq >= 0 && mutateSeq-s.completeMutateSeq <= 1))
}

func (s *supervisorTurnState) hasCachedCompleteLocked(mutateSeq int, goalEpoch int64) bool {
	return !s.awaitingActorAfterDirective &&
		s.cachedComplete &&
		s.completeMutateSeq > 0 &&
		s.completeMutateSeq == mutateSeq &&
		s.completeGoalEpoch == goalEpoch
}

func (s *supervisorTurnState) drainFreshGuidance(isDynamicScreen bool, targetStepNum int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingGuidance == "" {
		return ""
	}
	guidance := ""
	if !isDynamicScreen || s.lastGuidanceAt.IsZero() ||
		isFreshStrategicGuidance(s.lastGuidanceAt, s.lastGuidanceStep, targetStepNum, time.Now()) {
		guidance = s.pendingGuidance
	}
	s.pendingGuidance = ""
	s.pendingMutateSeq = 0
	s.pendingIsSynthetic = false
	return guidance
}

type supervisorVerdictSource string

const (
	verdictSourcePostSuperBatch   supervisorVerdictSource = "post_super_batch"
	verdictSourceQuickCheck       supervisorVerdictSource = "quick_check"
	verdictSourceAsyncMonitor     supervisorVerdictSource = "async_monitor"
	verdictSourceAgileTactician   supervisorVerdictSource = "agile_tactician"
	verdictSourceDiagnosticRescue supervisorVerdictSource = "diagnostic_rescue"
	verdictSourcePostSettleAudit  supervisorVerdictSource = "post_settle_audit"
	verdictSourcePreExitAudit     supervisorVerdictSource = "pre_exit_audit"
)

type supervisorVerdictInput struct {
	Source                  supervisorVerdictSource
	Mode                    string
	ExitSource              string
	Reply                   string
	DegradedFallback        bool
	AwaitingVerbal          bool
	Step                    int
	StepNum                 int
	CapturedStep            int
	CapturedMutateSeq       int
	CapturedGoalEpoch       int64
	CapturedFrameID         int64
	LaunchedAt              time.Time
	AuditFrame              []byte
	QuickApprovedFrame      *LatestFrame
	StrictFallbackAudit     bool
	PromotedMonitorGuidance bool
}

type supervisorVerdictOutcome struct {
	Verdict        string
	Detail         string
	Complete       bool
	Continue       bool
	SupervisorVeto bool
	Rescued        bool
	Escalated      bool
	LiveDirs       []TurnDirective
	Note           string
}

type postSettleTickResult struct {
	Continue       bool
	SupervisorVeto bool
	Cancelled      bool
	TerminalReason string
	Frame          []byte
	Note           string
	LiveDirs       []TurnDirective
}

func (e *TurnEngine) isTurnCancelled() bool {
	return e.turnCtx.Err() != nil &&
		!errors.Is(e.turnCtx.Err(), context.DeadlineExceeded) &&
		!errors.Is(e.parentCtx.Err(), context.DeadlineExceeded)
}

func (e *TurnEngine) extendBudgetOnSupervisorVeto(step int) {
	if !e.opts.QuestionOnly && e.maxSteps < 48 && e.opts.HostMaxSteps == 0 &&
		strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_MAX_STEPS")) == "" {
		e.maxSteps = 48
		log.Printf("[adk-computer-use] fast_hands expanded budget -> 48 steps (supervisor_veto)")
	}
	if !e.longHorizon && time.Until(e.turnDeadline) < 35*time.Second {
		maxDeadline := e.maxHealthyTurnDeadline()
		extended := time.Now().Add(45 * time.Second)
		if extended.After(maxDeadline) {
			extended = maxDeadline
		}
		extended = clampTurnDeadline(e.parentCtx, extended)
		if extended.After(e.turnDeadline) {
			e.turnDeadline = extended
			log.Printf(
				"[adk-computer-use] fast_hands auto-extended deadline on supervisor_veto -> +%s (step=%d mutating=%d)",
				time.Until(e.turnDeadline).Round(time.Second),
				step+1,
				e.tl.MutatingSteps,
			)
		}
	}
}

func (e *TurnEngine) recordAuditVeto(step int, detail string) int32 {
	newVetoes := e.totalSupervisorVetoes.Add(1)
	e.consecutiveSupervisorVeto++
	e.tl.TurnHadTrouble = true
	e.extendBudgetOnSupervisorVeto(step)
	e.sup.resetMonitorComplete()
	if e.r.cfg.SessionContext != nil {
		e.r.cfg.SessionContext.RecordInsight(ContextInsight{
			Source:  "supervisor",
			Summary: detail,
		})
	}
	return newVetoes
}

// applySupervisorVerdict is the single unified verdict router for all
// OK / COMPLETE / CONTINUE / GUIDANCE supervisor outcomes across sync/async
// monitors, quick_check fallbacks, diagnostic rescue, post-settle checks, and
// pre-exit completion audits.
func (e *TurnEngine) applySupervisorVerdict(in supervisorVerdictInput) supervisorVerdictOutcome {
	verdict, detail := parseSupervisorReply(in.Reply)

	// Pre-exit audit COMPLETE must not override fresh in-flight monitor guidance
	// or a degraded fallback while an earlier monitor warning is unresolved.
	if in.Source == verdictSourcePreExitAudit && verdict == "COMPLETE" {
		var overriddenByMonitor bool
		verdict, detail, overriddenByMonitor = e.checkPreExitCompleteOverride(in.DegradedFallback, verdict, detail)
		if overriddenByMonitor {
			in.PromotedMonitorGuidance = true
		}
	}

	out := supervisorVerdictOutcome{Verdict: verdict, Detail: detail}
	switch verdict {
	case "OK":
		e.applySupervisorOK(in)
	case "COMPLETE":
		return e.applySupervisorComplete(in, out)
	case "CONTINUE", "GUIDANCE":
		return e.applySupervisorGuidanceOrContinue(in, out)
	default:
		if in.Source == verdictSourcePostSettleAudit {
			if in.StrictFallbackAudit {
				e.sup.resetMonitorComplete()
				out.Continue = true
				out.Note = "[POST-SETTLE CHECK]: Inspect the settled screenshot carefully and fix any remaining visual or completeness issues before finishing."
			} else {
				log.Printf("[adk-computer-use] supervisor -> %s (src=%s)", verdict, in.ExitSource)
			}
		}
	}
	return out
}

func (e *TurnEngine) checkPreExitCompleteOverride(degradedFallback bool, verdict, detail string) (string, string, bool) {
	e.sup.mu.Lock()
	lateMonGuidance := ""
	if !e.sup.pendingIsSynthetic && (e.sup.pendingMutateSeq == 0 || e.sup.pendingMutateSeq >= e.tl.MutateSeq) {
		lateMonGuidance = strings.TrimSpace(e.sup.pendingGuidance)
	}
	if e.sup.pendingGuidance != "" {
		e.sup.clearPendingGuidanceLocked()
	}
	stillUnresolved := e.sup.sawUnresolvedGuidance
	fallbackMonGuidance := strings.TrimSpace(e.sup.lastMonitorGuidance)
	if lateMonGuidance == "" && degradedFallback && stillUnresolved && e.totalSupervisorVetoes.Load() == 0 {
		e.sup.clearMonitorGuidanceLocked()
	}
	e.sup.mu.Unlock()
	if lateMonGuidance != "" && e.promotedMonitorVetoes < plannerMaxPromotedMonitorAuditVetoes {
		e.promotedMonitorVetoes++
		log.Printf(
			"[adk-computer-use] supervisor -> overriding audit COMPLETE with fresh in-flight monitor GUIDANCE (%d/%d): %q",
			e.promotedMonitorVetoes,
			plannerMaxPromotedMonitorAuditVetoes,
			lateMonGuidance,
		)
		e.awaitingUserInput = false
		return "CONTINUE", lateMonGuidance, true
	}
	if degradedFallback && stillUnresolved && e.totalSupervisorVetoes.Load() == 0 {
		if fallbackMonGuidance == "" {
			fallbackMonGuidance = "An earlier background supervisor check flagged unresolved work and the primary completion audit timed out — inspect the current screenshot carefully and complete any remaining requested item or ordering before finishing."
		}
		log.Printf(
			"[adk-computer-use] supervisor -> blocking degraded fallback COMPLETE while monitor guidance unresolved: %q",
			fallbackMonGuidance,
		)
		e.awaitingUserInput = false
		return "CONTINUE", fallbackMonGuidance, true
	}
	return verdict, detail, false
}

func (e *TurnEngine) applySupervisorOK(in supervisorVerdictInput) {
	switch in.Source {
	case verdictSourcePostSuperBatch:
		e.sup.mu.Lock()
		e.sup.sawUnresolvedGuidance = false
		e.sup.mu.Unlock()
	case verdictSourceQuickCheck:
		if e.tl.MutateSeqAtomic.Load() != int64(in.CapturedMutateSeq) {
			return
		}
		e.sup.mu.Lock()
		if e.goalEpoch.Load() == in.CapturedGoalEpoch {
			e.sup.sawUnresolvedGuidance = false
			e.sup.lastMonitorGuidance = ""
		}
		e.sup.mu.Unlock()
	case verdictSourceAsyncMonitor, verdictSourceAgileTactician:
		e.sup.mu.Lock()
		if e.goalEpoch.Load() == in.CapturedGoalEpoch {
			e.sup.clearMonitorGuidanceLocked()
		}
		e.sup.mu.Unlock()
	case verdictSourcePostSettleAudit:
		if !in.StrictFallbackAudit {
			log.Printf("[adk-computer-use] supervisor -> OK (src=%s)", in.ExitSource)
		}
	}
}

func (e *TurnEngine) applySupervisorComplete(
	in supervisorVerdictInput,
	out supervisorVerdictOutcome,
) supervisorVerdictOutcome {
	switch in.Source {
	case verdictSourcePostSuperBatch:
		e.sup.mu.Lock()
		e.sup.sawUnresolvedGuidance = false
		e.sup.mu.Unlock()
		if e.totalSupervisorVetoes.Load() == 0 && !in.AwaitingVerbal {
			if e.turnCtx.Err() == nil {
				if liveDirs := e.r.finishTurnAcceptingAppend(e.myGen); len(liveDirs) > 0 && in.Step+1 < e.maxSteps {
					out.Continue = true
					out.LiveDirs = liveDirs
					return out
				}
			}
			log.Printf(
				"[adk-computer-use] supervisor monitor (post_super_batch=%d) -> COMPLETE (stopping cleanly)",
				e.postSuperBatchSteps,
			)
			e.tl.CompletedNormally = true
			out.Complete = true
			return out
		}
		log.Printf(
			"[adk-computer-use] supervisor monitor (post_super_batch=%d) -> COMPLETE ignored mid-recovery (vetoes=%d; deferring to actor+audit)",
			e.postSuperBatchSteps,
			e.totalSupervisorVetoes.Load(),
		)

	case verdictSourceQuickCheck:
		if e.tl.MutateSeqAtomic.Load() != int64(in.CapturedMutateSeq) {
			return out
		}
		var auditAbort func(int) bool
		e.sup.mu.Lock()
		if e.goalEpoch.Load() != in.CapturedGoalEpoch || e.sup.awaitingActorAfterDirective {
			e.sup.mu.Unlock()
			return out
		}
		e.sup.sawUnresolvedGuidance = false
		e.sup.lastMonitorGuidance = ""
		if e.totalSupervisorVetoes.Load() == 0 {
			e.sup.quickApprovedMutateSeq = in.CapturedMutateSeq
			e.sup.quickApprovedFrame = in.QuickApprovedFrame
			e.sup.quickApprovedGoalEpoch = in.CapturedGoalEpoch
			if in.Mode == "audit" && in.CapturedMutateSeq > 0 {
				e.sup.cachedComplete = true
				e.sup.completeMutateSeq = in.CapturedMutateSeq
				e.sup.completeGoalEpoch = in.CapturedGoalEpoch
				if in.QuickApprovedFrame != nil && in.QuickApprovedFrame.FrameID > 0 {
					e.sup.completeFrameID = in.QuickApprovedFrame.FrameID
				}
			}
			auditAbort = e.sup.auditAbort
		}
		e.sup.mu.Unlock()
		if auditAbort != nil {
			auditAbort(in.CapturedMutateSeq)
		}

	case verdictSourceAsyncMonitor, verdictSourceAgileTactician:
		if e.totalSupervisorVetoes.Load() > 0 {
			return out
		}
		if curMutSeq := e.tl.MutateSeqAtomic.Load(); int64(in.CapturedMutateSeq) != curMutSeq {
			log.Printf(
				"[adk-computer-use] supervisor %s -> COMPLETE stale_discarded (monitor_mutate_seq=%d current_mutate_seq=%d)",
				in.Mode,
				in.CapturedMutateSeq,
				curMutSeq,
			)
			return out
		}
		var (
			abortFn      func(int) bool
			auditAbortFn func(int) bool
		)
		e.sup.mu.Lock()
		if e.goalEpoch.Load() != in.CapturedGoalEpoch || e.sup.awaitingActorAfterDirective {
			e.sup.mu.Unlock()
			return out
		}
		e.sup.clearMonitorGuidanceLocked()
		if in.CapturedFrameID > 0 {
			e.sup.completeFrameID = in.CapturedFrameID
		}
		if in.CapturedMutateSeq > 0 {
			e.sup.cachedComplete = true
			e.sup.completeMutateSeq = in.CapturedMutateSeq
		}
		if in.CapturedFrameID > 0 || in.CapturedMutateSeq > 0 {
			e.sup.completeGoalEpoch = in.CapturedGoalEpoch
		}
		if !e.opts.EnableRunShell && !e.r.hasActiveCanvasPlan() && e.sup.planPending == 0 && e.sup.stepAbort != nil &&
			in.CapturedMutateSeq > 0 {
			abortFn = e.sup.stepAbort
		}
		if e.sup.auditAbort != nil && in.CapturedMutateSeq > 0 {
			auditAbortFn = e.sup.auditAbort
		}
		e.sup.mu.Unlock()
		if abortFn != nil && abortFn(in.CapturedMutateSeq) {
			log.Printf(
				"[adk-computer-use] supervisor %s -> COMPLETE (cancelled redundant in-flight step at mutateSeq=%d)",
				in.Mode,
				in.CapturedMutateSeq,
			)
		}
		if auditAbortFn != nil && auditAbortFn(in.CapturedMutateSeq) {
			log.Printf(
				"[adk-computer-use] supervisor %s -> COMPLETE (cancelled redundant in-flight audit at mutateSeq=%d)",
				in.Mode,
				in.CapturedMutateSeq,
			)
		}

	case verdictSourceDiagnosticRescue:
		log.Printf("[adk-computer-use] fast_hands diagnostic_rescue (step=%d) -> COMPLETE (stopping cleanly)", e.steps)
		if e.tl.FinalText == "" {
			e.tl.FinalText = "Done."
		}
		e.tl.ExitPath = "diagnostic_rescue_complete"
		e.tl.CompletedNormally = true
		out.Complete = true

	case verdictSourcePostSettleAudit:
		if !in.StrictFallbackAudit {
			if isDoneAwaitingUserReply(in.Reply) {
				e.awaitingUserInput = true
			}
			if in.CapturedMutateSeq > 0 && e.tl.MutateSeqAtomic.Load() == int64(in.CapturedMutateSeq) {
				e.sup.mu.Lock()
				if e.goalEpoch.Load() == in.CapturedGoalEpoch && !e.sup.awaitingActorAfterDirective &&
					e.totalSupervisorVetoes.Load() == 0 {
					e.sup.cachedComplete = true
					e.sup.completeMutateSeq = in.CapturedMutateSeq
					e.sup.completeGoalEpoch = in.CapturedGoalEpoch
				}
				e.sup.mu.Unlock()
			}
			log.Printf("[adk-computer-use] supervisor -> COMPLETE (src=%s)", in.ExitSource)
		}

	case verdictSourcePreExitAudit:
		if liveDirs := e.r.finishTurnAcceptingAppend(e.myGen); len(liveDirs) > 0 && in.Step+1 < e.maxSteps {
			out.Continue = true
			out.LiveDirs = liveDirs
			return out
		}
		if isDoneAwaitingUserReply(in.Reply) {
			e.awaitingUserInput = true
		}
		log.Printf("[adk-computer-use] supervisor -> COMPLETE")
		e.tl.ExitPath = "supervisor_complete"
		e.tl.CompletedNormally = true
		out.Complete = true
	}
	return out
}

func (e *TurnEngine) maybeEscalateOnRealAuditVeto(in supervisorVerdictInput) {
	if in.PromotedMonitorGuidance || strings.TrimSpace(in.Reply) == plannerShellUnfinishedAutoVetoReply {
		return
	}
	e.realAuditVetoes++
	if e.realAuditVetoes >= 2 {
		e.escalateHard("audit_veto_2")
	}
}

func (e *TurnEngine) applySupervisorGuidanceOrContinue(
	in supervisorVerdictInput,
	out supervisorVerdictOutcome,
) supervisorVerdictOutcome {
	verdict, detail := out.Verdict, out.Detail
	switch in.Source {
	case verdictSourcePostSuperBatch:
		if detail != "" {
			log.Printf(
				"[adk-computer-use] supervisor monitor (post_super_batch=%d) -> %s: %s",
				e.postSuperBatchSteps,
				verdict,
				detail,
			)
			e.sup.mu.Lock()
			e.sup.pendingGuidance = detail
			e.sup.pendingMutateSeq = e.tl.MutateSeq
			e.sup.pendingIsSynthetic = false
			e.sup.sawUnresolvedGuidance = true
			if verdict == "CONTINUE" {
				e.sup.continueVetoed = true
			}
			e.sup.mu.Unlock()
		}

	case verdictSourceDiagnosticRescue:
		if detail != "" {
			log.Printf("[adk-computer-use] fast_hands diagnostic_rescue (step=%d) -> %s: %s", e.steps, verdict, detail)
			e.noVisualChangeStreak = 0
			e.repeatBatchStrikes = 0
			e.tl.TurnHadTrouble = true
			e.sup.mu.Lock()
			e.sup.pendingGuidance = "[DIAGNOSTIC RESCUE — previous clicks/region did not respond; pivot approach NOW]: " + detail
			e.sup.pendingMutateSeq = e.tl.MutateSeq
			e.sup.pendingIsSynthetic = false
			e.sup.mu.Unlock()
			out.Rescued = true
			if e.modelName != e.complexModel && e.totalComplexFails < 2 {
				e.modelName = e.complexModel
				out.Escalated = true
			}
		}

	case verdictSourceAgileTactician:
		if detail != "" {
			curStep := int(e.curStepAtomic.Load())
			if !isFreshStrategicGuidance(in.LaunchedAt, in.CapturedStep, curStep, time.Now()) {
				return out
			}
			delivered := fmt.Sprintf(
				"[SYSTEM-2 STRATEGIC PRIORITY (from step %d, verify against live frame)]: %s",
				in.CapturedStep,
				detail,
			)
			log.Printf("[adk-computer-use] agile_tactician -> PLAN (step %d->%d): %q", in.CapturedStep, curStep, detail)
			e.sup.mu.Lock()
			if e.goalEpoch.Load() == in.CapturedGoalEpoch {
				e.sup.staleDiscardStreak = 0
				e.sup.pendingGuidance = delivered
				e.sup.pendingMutateSeq = in.CapturedMutateSeq
				e.sup.pendingIsSynthetic = false
				e.sup.lastMonitorGuidance = detail
				e.sup.lastGuidanceAt = in.LaunchedAt
				e.sup.lastGuidanceStep = in.CapturedStep
			}
			e.sup.mu.Unlock()
		}

	case verdictSourceQuickCheck, verdictSourceAsyncMonitor:
		e.applyAsyncMonitorGuidance(in, verdict, detail)

	case verdictSourcePostSettleAudit:
		if in.StrictFallbackAudit {
			e.sup.resetMonitorComplete()
			if detail == "" {
				detail = "Inspect the settled screenshot carefully and fix any remaining visual or completeness issues before finishing."
			}
			out.Continue = true
			out.Note = "[POST-SETTLE CHECK]: " + detail
			return out
		}
		if verdict == "CONTINUE" && detail != "" {
			newVetoes := e.recordAuditVeto(in.Step, detail)
			log.Printf(
				"[adk-computer-use] supervisor -> CONTINUE: %q (src=%s veto %d/%d)",
				detail,
				in.ExitSource,
				newVetoes,
				plannerMaxSupervisorVetoes,
			)
			e.maybeEscalateOnRealAuditVeto(in)
			out.Continue = true
			out.SupervisorVeto = true
			out.Note = "[SUPERVISOR AUDIT VETO]: " + detail
			return out
		}
		log.Printf("[adk-computer-use] supervisor -> %s (src=%s)", verdict, in.ExitSource)

	case verdictSourcePreExitAudit:
		if verdict == "CONTINUE" && detail != "" {
			newVetoes := e.recordAuditVeto(in.Step, detail)
			log.Printf(
				"[adk-computer-use] supervisor -> CONTINUE: %q (veto %d/%d)",
				detail,
				newVetoes,
				plannerMaxSupervisorVetoes,
			)
			vetoParts := make([]*genai.Part, 0, 3)
			if len(in.AuditFrame) > 0 {
				vetoParts = append(vetoParts, genai.NewPartFromBytes(in.AuditFrame, "image/jpeg"))
			}
			vetoParts = append(vetoParts, genai.NewPartFromText("[SUPERVISOR AUDIT — NOT DONE YET]: "+detail))
			e.contents = append(e.contents, &genai.Content{
				Role:  genai.RoleUser,
				Parts: vetoParts,
			})
			e.maybeEscalateOnRealAuditVeto(in)
			if !e.explicitOverride && e.totalComplexFails < 2 && e.modelName != e.complexModel {
				log.Printf(
					"[adk-computer-use] fast_hands escalating after supervisor veto model=%s -> %s",
					e.modelName,
					e.complexModel,
				)
				e.r.emitDebugEvent("model_failover", map[string]any{
					"event":      "escalate_supervisor_veto",
					"step":       e.steps + 1,
					"from_model": e.modelName,
					"to_model":   e.complexModel,
					"reason":     detail,
				}, nil, e.r.latestFrameID())
				e.modelName = e.complexModel
				if e.tl.FlashLiteMiddleActive {
					e.tl.FlashLiteMiddleEscalated = true
				}
				e.contents = e.r.flattenForModelSwitch(e.contents)
				e.sentTurns = 0
				out.Escalated = true
			}
			e.tl.FinalText = ""
			e.prevStepRichShellOutput = false
			out.Continue = true
			out.SupervisorVeto = true
		}
	}
	return out
}

func (e *TurnEngine) applyAsyncMonitorGuidance(in supervisorVerdictInput, verdict, detail string) {
	if detail == "" {
		return
	}
	curStep := int(e.curStepAtomic.Load())
	curMutSeq := e.tl.MutateSeqAtomic.Load()
	if verdict == "CONTINUE" &&
		isStaleAsyncSupervisorContinue(in.CapturedStep, curStep, int64(in.CapturedMutateSeq), curMutSeq) {
		e.logStaleMonitorDiscard(in, verdict, detail, curStep, curMutSeq)
		return
	}
	if isStaleMonitorGuidanceForMutateSeq(in.CapturedStep, curStep, int64(in.CapturedMutateSeq), curMutSeq, detail) {
		e.logStaleMonitorDiscard(in, verdict, detail, curStep, curMutSeq)
		if in.Source == verdictSourceAsyncMonitor {
			e.sup.mu.Lock()
			if e.goalEpoch.Load() == in.CapturedGoalEpoch {
				e.sup.staleDiscardStreak++
				if e.sup.staleDiscardStreak >= 2 && e.sup.pendingGuidance == "" {
					e.sup.sawUnresolvedGuidance = true
					e.sup.pendingGuidance = "Two consecutive background supervisor checks flagged an unresolved error, 503/409 retry, or missed step — pause, inspect the current screen and your plan checklist carefully, and resolve any uncompleted item before moving on."
					e.sup.pendingMutateSeq = 0
					e.sup.pendingIsSynthetic = true
					e.sup.staleDiscardStreak = 0
				}
			}
			e.sup.mu.Unlock()
		}
		return
	}
	delivered := formatDelayedMonitorGuidance(detail, in.CapturedStep, curStep, int64(in.CapturedMutateSeq), curMutSeq)
	if in.Source == verdictSourceAsyncMonitor {
		log.Printf("[adk-computer-use] supervisor monitor -> %s: %q", verdict, delivered)
		if e.r.cfg.SessionContext != nil {
			e.r.cfg.SessionContext.RecordInsight(ContextInsight{
				Source:  "supervisor",
				Summary: delivered,
			})
		}
	}
	e.sup.mu.Lock()
	if e.goalEpoch.Load() == in.CapturedGoalEpoch {
		if in.Source == verdictSourceAsyncMonitor {
			e.sup.staleDiscardStreak = 0
			e.sup.lastGuidanceAt = in.LaunchedAt
			e.sup.lastGuidanceStep = in.CapturedStep
			if verdict == "CONTINUE" {
				e.sup.continueVetoed = true
			}
		}
		e.sup.pendingGuidance = delivered
		e.sup.pendingMutateSeq = in.CapturedMutateSeq
		e.sup.pendingIsSynthetic = false
		e.sup.lastMonitorGuidance = delivered
		e.sup.sawUnresolvedGuidance = true
	}
	e.sup.mu.Unlock()
}

func (e *TurnEngine) logStaleMonitorDiscard(
	in supervisorVerdictInput,
	verdict, detail string,
	curStep int,
	curMutSeq int64,
) {
	if in.Source == verdictSourceQuickCheck {
		log.Printf(
			"[adk-computer-use] quick_check supervisor mode=%s -> %s stale_discarded (captured_step=%d current_step=%d captured_mutate_seq=%d current_mutate_seq=%d)",
			in.Mode,
			verdict,
			in.CapturedStep,
			curStep,
			in.CapturedMutateSeq,
			curMutSeq,
		)
		return
	}
	log.Printf(
		"[adk-computer-use] supervisor monitor -> %s stale_discarded (launched_step=%d current_step=%d monitor_mutate_seq=%d current_mutate_seq=%d): %q",
		verdict,
		in.CapturedStep,
		curStep,
		in.CapturedMutateSeq,
		curMutSeq,
		detail,
	)
	e.r.emitDebugEvent("supervisor_audit", map[string]any{
		"mode":               "monitor",
		"verdict":            verdict,
		"detail":             detail,
		"stale_discarded":    true,
		"launched_step":      in.CapturedStep,
		"current_step":       curStep,
		"monitor_mutate_seq": in.CapturedMutateSeq,
		"current_mutate_seq": curMutSeq,
	}, nil, in.CapturedFrameID)
}

// checkPostSuperBatchGuard enforces structural post-super-batch anti-thrashing
// and runs periodic synchronous supervisor checks at postSuperBatchSteps == 2, 5, 8, ...
func (e *TurnEngine) checkPostSuperBatchGuard(step int, awaitingVerbalAnswer bool) (shouldBreak bool) {
	if !e.tl.DidSuperBatch {
		return false
	}
	e.sup.mu.Lock()
	hasUnresolvedGuidance := e.sup.sawUnresolvedGuidance
	monInFlight := e.sup.inFlight
	e.sup.mu.Unlock()
	vetoRecovering := e.totalSupervisorVetoes.Load() > 0 && e.postSuperBatchNonBatch == 0
	if e.postSuperBatchSteps >= 24 ||
		(!hasUnresolvedGuidance && (e.postSuperBatchNonBatch >= 4 || (e.postSuperBatchSteps >= 16 && !vetoRecovering))) {
		log.Printf(
			"[adk-computer-use] fast_hands post_super_batch anti-thrash cap reached (steps=%d non_batch=%d) — stopping cleanly",
			e.postSuperBatchSteps,
			e.postSuperBatchNonBatch,
		)
		e.tl.StoppedAbnormally = true
		e.tl.CompletedNormally = true
		return true
	}
	if e.postSuperBatchSteps < 2 || (e.postSuperBatchSteps-2)%3 != 0 ||
		e.lastSyncMonitorPostBatchSteps == e.postSuperBatchSteps ||
		monInFlight ||
		!e.r.supervisorEnabled() ||
		isSessionPrivacyPaused(e.r.cfg.SessionContext) ||
		e.turnCtx.Err() != nil {
		return false
	}
	e.lastSyncMonitorPostBatchSteps = e.postSuperBatchSteps
	checkFrame := e.r.captureSupervisorFrameBytes()
	if len(checkFrame) == 0 {
		checkFrame = e.lastPostActionFrame
	}
	if len(checkFrame) == 0 {
		checkFrame = e.r.captureFreshFrameBytes()
	}
	checkTimeout := plannerSupervisorPrimaryTimeout
	if rem := time.Until(e.turnDeadline); rem > 0 && rem < checkTimeout {
		checkTimeout = rem
	}
	chkCtx, chkCancel := context.WithTimeout(e.turnCtx, checkTimeout)
	chkCtxBlock := e.r.renderSupervisorContextWithMemory(e.tl.RecentStepHistory, e.workingMem)
	if e.opts.EnableRunShell {
		chkCtxBlock += "\nHost mode: EnableRunShell (runShell/viewFile/recallDoc inside run_js are available)"
	}
	reply, chkErr := e.r.callSupervisor(chkCtx, "monitor", e.formatStructuredGoal(), checkFrame, chkCtxBlock, false)
	chkCancel()
	if chkErr != nil {
		return false
	}
	vOut := e.applySupervisorVerdict(supervisorVerdictInput{
		Source:         verdictSourcePostSuperBatch,
		Mode:           "monitor",
		Reply:          reply,
		AwaitingVerbal: awaitingVerbalAnswer,
		Step:           step,
	})
	if len(vOut.LiveDirs) > 0 {
		e.absorbLiveDirectivesIntoContents(vOut.LiveDirs)
	}
	return vOut.Complete
}

func (e *TurnEngine) hasPaintSettleBudget() bool {
	if dl, ok := e.turnCtx.Deadline(); ok && time.Until(dl) < time.Second {
		return false
	}
	if !e.turnDeadline.IsZero() && time.Until(e.turnDeadline) < time.Second {
		return false
	}
	return true
}

// runPostSettleAudit executes the bounded 1-shot time-based post-settle tick
// for multi-step spatial/drag turns plus the generative supervisor audit before
// multi-step early_exit / monitor_complete / js_done_audit exits.
func (e *TurnEngine) isDryRun() bool {
	return e.r != nil && e.r.cfg.Executor != nil && e.r.cfg.Executor.IsDryRunContext(e.turnCtx)
}

func (e *TurnEngine) buildAuditContextBlock(history []string, proposedSummary string) string {
	supCtxBlock := e.r.renderSupervisorContextWithMemory(history, e.workingMem)
	if e.opts.EnableRunShell {
		if supCtxBlock != "" {
			supCtxBlock += "\n"
		}
		supCtxBlock += "Host mode: EnableRunShell (run_js with ask(question)/infeasible(reason) and runShell/viewFile/recallDoc are available)"
		if evBlock := e.tl.renderHostToolEvidenceBlock(); evBlock != "" {
			supCtxBlock += "\n" + evBlock
		}
		if canvasBlock := e.r.livingCanvasBlock(1500); canvasBlock != "" {
			supCtxBlock += "\n" + canvasBlock
		}
	}
	if trimmedSummary := strings.TrimSpace(proposedSummary); trimmedSummary != "" {
		summaryCap := 800
		if e.opts.EnableRunShell {
			summaryCap = 2000
		}
		if len(trimmedSummary) > summaryCap {
			trimmedSummary = trimmedSummary[:summaryCap] + "..."
		}
		if supCtxBlock != "" {
			supCtxBlock += "\n"
		}
		supCtxBlock += "Actor's proposed summary: " + trimmedSummary
	}
	return supCtxBlock
}

func (e *TurnEngine) runPostSettleAudit(sc *stepRunCtx, exitSource string, voiceReplyNeeded bool) postSettleTickResult {
	if e.isTurnCancelled() {
		return postSettleTickResult{Cancelled: true}
	}
	if e.r.skipFastCleanAuditInTest || e.opts.QuestionOnly || e.pointOnly || e.opts.Autonomous ||
		e.isDryRun() ||
		isSessionPrivacyPaused(e.r.cfg.SessionContext) ||
		sc.step+1 >= e.maxSteps || e.turnCtx.Err() != nil {
		return postSettleTickResult{}
	}
	hasDecisions := e.r.cfg.DecisionsClient != nil && e.r.cfg.DecisionsClient.Enabled()
	pendingTotal := e.r.canvasOpenItemCount(e.clean, e.opts.QuestionOnly)
	curEpoch := e.goalEpoch.Load()
	checkCachedComplete := func() bool {
		e.sup.mu.Lock()
		defer e.sup.mu.Unlock()
		return !e.opts.DisablePointOnlyAutoDetect &&
			!e.opts.EnableRunShell &&
			!e.sup.sawUnresolvedGuidance &&
			pendingTotal == 0 &&
			e.consecutiveSupervisorVeto == 0 &&
			e.sup.hasCachedCompleteLocked(e.tl.MutateSeq, curEpoch)
	}
	cachedAlreadyComplete := checkCachedComplete()
	wantDragPostSettle := e.tl.DidDrag && e.tl.MutatingSteps >= 2 && !e.tl.PostSettleVisualAuditRan &&
		(hasDecisions || e.r.supervisorEnabled())
	eligibleMultiStepAudit := (e.deepReasoning || e.opts.EnableRunShell || e.tl.MutatingSteps >= 2 || e.steps >= 2 || e.tl.FlashLiteMiddleEscalated || e.tl.TurnHadTrouble) &&
		e.r.supervisorEnabled() &&
		!e.tl.AskedUser &&
		!e.tl.ReportedInfeasible &&
		!e.tl.StoppedForGate &&
		!sc.sl.StoppedForYield &&
		!e.tl.WatchedUnresolved &&
		int(e.totalSupervisorVetoes.Load()) < plannerMaxSupervisorVetoes &&
		e.consecutiveSupervisorVeto < plannerMaxConsecutiveVetoes
	wantMultiStepAudit := eligibleMultiStepAudit && (!cachedAlreadyComplete || wantDragPostSettle)
	if !wantDragPostSettle && !wantMultiStepAudit {
		if eligibleMultiStepAudit && cachedAlreadyComplete {
			log.Printf(
				"[adk-computer-use] supervisor -> COMPLETE (cached src=%s mutateSeq=%d)",
				exitSource,
				e.tl.MutateSeq,
			)
		}
		return postSettleTickResult{}
	}

	var auditFrame []byte
	if wantDragPostSettle {
		e.tl.PostSettleVisualAuditRan = true
		settleTimer := time.NewTimer(700 * time.Millisecond)
		defer settleTimer.Stop()
		wakeCh := e.inbox.Wake()
	waitSettle:
		for {
			select {
			case <-settleTimer.C:
				break waitSettle
			case <-wakeCh:
				if liveDirs := e.r.drainPendingDirectives(e.myGen); len(liveDirs) > 0 {
					e.sup.resetMonitorComplete()
					return postSettleTickResult{Continue: true, LiveDirs: liveDirs}
				}
			case <-e.turnCtx.Done():
				return postSettleTickResult{Cancelled: e.isTurnCancelled()}
			}
		}
		if isSessionPrivacyPaused(e.r.cfg.SessionContext) {
			return postSettleTickResult{}
		}
		if e.r.cfg.HostBridge != nil && e.r.cfg.HostBridge.IsConnected() && e.r.cfg.Mailbox != nil {
			preID := e.r.latestFrameID()
			reqCtx, reqCancel := context.WithTimeout(e.turnCtx, 250*time.Millisecond)
			_ = e.r.cfg.HostBridge.RequestFrame(reqCtx)
			reqCancel()
			_ = e.r.cfg.Mailbox.WaitForFrameAfter(e.turnCtx, preID, 250*time.Millisecond)
		}
		if e.isTurnCancelled() {
			return postSettleTickResult{Cancelled: true}
		}
		if isSessionPrivacyPaused(e.r.cfg.SessionContext) {
			return postSettleTickResult{}
		}
		auditFrame = e.r.capturePostActionFrameBytes(true)
		if len(auditFrame) == 0 {
			return postSettleTickResult{}
		}
		aStart := time.Now()
		if hasDecisions && !wantMultiStepAudit {
			cpCtx, cpCancel := context.WithTimeout(e.turnCtx, 5*time.Second)
			e.inbox.SetAuditCancel(cpCancel)
			cpOut := e.r.runPostJSChokepoint(cpCtx, postJSChokepointInput{
				Goal:                 e.formatStructuredGoal(),
				TurnGen:              e.myGen,
				Options:              e.opts,
				StepModel:            e.modelName,
				StepDeclaredDone:     true,
				AllOK:                true,
				AllowDoneFastExit:    true,
				AllowWatchHandoff:    false,
				VoiceReplyNeeded:     voiceReplyNeeded,
				HasGroundedReply:     sc.sl.StepSpokeReply,
				PlanPending:          pendingTotal,
				StepSummary:          "post-settle visual verification tick",
				SpokenReply:          strings.TrimSpace(firstNonEmpty(sc.sl.SpokenReplyText, e.tl.FinalText)),
				History:              e.tl.RecentStepHistory,
				InitialFrame:         auditFrame,
				PostMutateFrameID:    e.r.latestFrameID(),
				StepHighRes:          true,
				PostJSClickedTargets: e.tl.PostJSClickedTargets,
			})
			cpCancel()
			e.inbox.SetAuditCancel(nil)
			if e.isTurnCancelled() {
				return postSettleTickResult{Cancelled: true}
			}
			if cpOut.Cancelled || e.turnCtx.Err() != nil {
				return postSettleTickResult{}
			}
			if termReason := sc.sl.absorbPostJSOutcome(
				cpOut,
				&e.tl,
				e.modelName,
				e.evaluateInfeasibleRefusal,
			); termReason != "" {
				return postSettleTickResult{TerminalReason: termReason}
			}
			if liveDirs := e.r.drainPendingDirectives(e.myGen); len(liveDirs) > 0 {
				e.sup.resetMonitorComplete()
				return postSettleTickResult{Continue: true, LiveDirs: liveDirs}
			}
			if cpOut.ConfirmedDone || !cpOut.Evaluated {
				log.Printf(
					"[adk-computer-use] post_settle_decision_tick (src=%s step=%d lat=%.0fms actions=%d) -> DONE",
					exitSource,
					sc.stepNum,
					float64(time.Since(aStart).Microseconds())/1000.0,
					cpOut.ActionsExecuted,
				)
				if len(cpOut.LatestFrame) > 0 {
					auditFrame = cpOut.LatestFrame
				}
				if !wantMultiStepAudit {
					return postSettleTickResult{}
				}
			} else {
				log.Printf(
					"[adk-computer-use] post_settle_decision_tick (src=%s step=%d lat=%.0fms actions=%d) -> NEED_PLANNER",
					exitSource,
					sc.stepNum,
					float64(time.Since(aStart).Microseconds())/1000.0,
					cpOut.ActionsExecuted,
				)
				e.sup.resetMonitorComplete()
				frameForPlanner := cpOut.LatestFrame
				if len(frameForPlanner) == 0 {
					frameForPlanner = auditFrame
				}
				note := "[POST-SETTLE CHECK]: Inspect the settled screenshot carefully and fix any remaining visual or completeness issues before finishing."
				if cpOut.OnlyNeedsVerbalReply {
					note = "[POST-SETTLE CHECK]: The task appears complete — give the user a concise grounded verbal confirmation."
				}
				return postSettleTickResult{Continue: true, Frame: frameForPlanner, Note: note}
			}
		} else if !wantMultiStepAudit {
			supCtx, supCancel := context.WithTimeout(e.turnCtx, plannerSupervisorAuditTimeout)
			e.inbox.SetAuditCancel(supCancel)
			supCtxBlock := e.r.renderSupervisorContextWithMemory(e.tl.RecentStepHistory, e.workingMem)
			reply, _, supErr := e.r.callSupervisorDetailedWithMediumAudit(
				supCtx,
				"audit",
				e.formatStructuredGoal(),
				auditFrame,
				supCtxBlock,
				false,
				true,
			)
			supCancel()
			e.inbox.SetAuditCancel(nil)
			if e.isTurnCancelled() {
				return postSettleTickResult{Cancelled: true}
			}
			if liveDirs := e.r.drainPendingDirectives(e.myGen); len(liveDirs) > 0 {
				e.sup.resetMonitorComplete()
				return postSettleTickResult{Continue: true, LiveDirs: liveDirs}
			}
			if supErr != nil || e.turnCtx.Err() != nil {
				return postSettleTickResult{}
			}
			vOut := e.applySupervisorVerdict(supervisorVerdictInput{
				Source:              verdictSourcePostSettleAudit,
				Mode:                "audit",
				ExitSource:          exitSource,
				Reply:               reply,
				Step:                sc.step,
				StrictFallbackAudit: true,
			})
			log.Printf("[adk-computer-use] post_settle_visual_audit (src=%s step=%d lat=%.0fms) -> %s",
				exitSource, sc.stepNum, float64(time.Since(aStart).Microseconds())/1000.0, vOut.Verdict)
			if vOut.Continue {
				return postSettleTickResult{Continue: true, Frame: auditFrame, Note: vOut.Note}
			}
			return postSettleTickResult{}
		}
	}

	if !wantMultiStepAudit {
		return postSettleTickResult{}
	}
	// A COMPLETE captured before the 700ms drag settle cannot vouch for the settled frame.
	if !wantDragPostSettle && checkCachedComplete() {
		log.Printf("[adk-computer-use] supervisor -> COMPLETE (cached src=%s mutateSeq=%d)", exitSource, e.tl.MutateSeq)
		return postSettleTickResult{}
	}
	// If an audit for the exact (mutateSeq, goalEpoch) is already in flight
	// (e.g. quick_check's audit started during this step), join it before launching another.
	if !wantDragPostSettle && !e.opts.DisablePointOnlyAutoDetect && !e.opts.EnableRunShell && pendingTotal == 0 &&
		e.consecutiveSupervisorVeto == 0 &&
		e.tl.MutateSeq > 0 {
		e.sup.mu.Lock()
		joinDone := e.sup.monitorDone
		joinAudit := e.sup.inFlight && e.sup.monitorMode == "audit" && joinDone != nil &&
			e.sup.monitorMutateSeq == e.tl.MutateSeq && e.sup.monitorGoalEpoch == curEpoch &&
			!e.sup.awaitingActorAfterDirective
		e.sup.mu.Unlock()
		if joinAudit {
			waitLimit := plannerSupervisorLongAuditTimeout
			if rem := time.Until(e.turnDeadline); rem > 0 && rem < waitLimit {
				waitLimit = rem
			}
			joinTimer := time.NewTimer(waitLimit)
			wakeCh := e.inbox.Wake()
		waitInFlightAudit:
			for {
				select {
				case <-joinDone:
					break waitInFlightAudit
				case <-joinTimer.C:
					break waitInFlightAudit
				case <-wakeCh:
					if liveDirs := e.r.drainPendingDirectives(e.myGen); len(liveDirs) > 0 {
						joinTimer.Stop()
						e.sup.resetMonitorComplete()
						return postSettleTickResult{Continue: true, LiveDirs: liveDirs}
					}
				case <-e.turnCtx.Done():
					joinTimer.Stop()
					return postSettleTickResult{Cancelled: e.isTurnCancelled()}
				}
			}
			joinTimer.Stop()
			if e.isTurnCancelled() {
				return postSettleTickResult{Cancelled: true}
			}
			if liveDirs := e.r.drainPendingDirectives(e.myGen); len(liveDirs) > 0 {
				e.sup.resetMonitorComplete()
				return postSettleTickResult{Continue: true, LiveDirs: liveDirs}
			}
			curEpoch = e.goalEpoch.Load()
			if checkCachedComplete() {
				log.Printf(
					"[adk-computer-use] supervisor -> COMPLETE (cached src=%s mutateSeq=%d)",
					exitSource,
					e.tl.MutateSeq,
				)
				return postSettleTickResult{}
			}
			// Consume a fresh CONTINUE/guidance veto produced by the joined audit rather than
			// launching a second audit whose COMPLETE could exit with pendingGuidance set.
			e.sup.mu.Lock()
			joinedGuidance := ""
			if e.sup.pendingGuidance != "" && !e.sup.pendingIsSynthetic &&
				e.sup.pendingMutateSeq == e.tl.MutateSeq && e.goalEpoch.Load() == curEpoch {
				joinedGuidance = e.sup.pendingGuidance
				e.sup.pendingGuidance = ""
				e.sup.pendingMutateSeq = 0
				e.sup.pendingIsSynthetic = false
			}
			e.sup.mu.Unlock()
			if joinedGuidance != "" {
				newVetoes := e.recordAuditVeto(sc.step, joinedGuidance)
				log.Printf(
					"[adk-computer-use] supervisor -> CONTINUE (joined in-flight audit src=%s veto %d/%d): %q",
					exitSource,
					newVetoes,
					plannerMaxSupervisorVetoes,
					joinedGuidance,
				)
				return postSettleTickResult{
					Continue:       true,
					SupervisorVeto: true,
					Note:           "[SUPERVISOR AUDIT VETO]: " + joinedGuidance,
				}
			}
		}
	}
	if len(auditFrame) == 0 {
		didPaintSettle := false
		if sc.sl.MutateCalls > 0 && !e.r.skipSettleDelayInTest &&
			e.r.cfg.HostBridge != nil && e.r.cfg.HostBridge.IsConnected() &&
			e.hasPaintSettleBudget() {
			paintTimer := time.NewTimer(postMutateAuditPaintSettle)
			wakeCh := e.inbox.Wake()
		waitPaintSettle:
			for {
				select {
				case <-paintTimer.C:
					didPaintSettle = true
					break waitPaintSettle
				case <-wakeCh:
					if liveDirs := e.r.drainPendingDirectives(e.myGen); len(liveDirs) > 0 {
						paintTimer.Stop()
						e.sup.resetMonitorComplete()
						return postSettleTickResult{Continue: true, LiveDirs: liveDirs}
					}
				case <-e.turnCtx.Done():
					paintTimer.Stop()
					return postSettleTickResult{Cancelled: e.isTurnCancelled()}
				}
			}
			paintTimer.Stop()
		}
		if e.isTurnCancelled() {
			return postSettleTickResult{Cancelled: true}
		}
		if isSessionPrivacyPaused(e.r.cfg.SessionContext) {
			return postSettleTickResult{}
		}
		if e.r.cfg.HostBridge != nil && e.r.cfg.HostBridge.IsConnected() && e.r.cfg.Mailbox != nil &&
			(didPaintSettle || e.r.latestFrameAge() >= 500*time.Millisecond) {
			preID := e.r.latestFrameID()
			reqCtx, reqCancel := context.WithTimeout(e.turnCtx, 220*time.Millisecond)
			_ = e.r.cfg.HostBridge.RequestFrame(reqCtx)
			reqCancel()
			_ = e.r.cfg.Mailbox.WaitForFrameAfter(e.turnCtx, preID, 220*time.Millisecond)
		}
		if e.isTurnCancelled() {
			return postSettleTickResult{Cancelled: true}
		}
		if isSessionPrivacyPaused(e.r.cfg.SessionContext) {
			return postSettleTickResult{}
		}
		auditFrame = e.r.captureSupervisorFrameBytes()
		if len(auditFrame) == 0 {
			auditFrame = e.r.capturePostActionFrameBytes(true)
		}
		if len(auditFrame) == 0 {
			return postSettleTickResult{}
		}
	}
	mediumAudit := e.opts.EnableRunShell && !e.tl.ReportedInfeasible
	auditTimeout := 2 * plannerSupervisorLongAuditTimeout
	if mediumAudit {
		auditTimeout = plannerSupervisorPrimaryTimeout + plannerSupervisorLongAuditTimeout
	}
	if rem := time.Until(e.turnDeadline); rem > 0 && rem < auditTimeout {
		auditTimeout = rem
	}
	supCtx, supCancel := context.WithTimeout(e.turnCtx, auditTimeout)
	e.curPhaseAtomic.Store("Verifying…")
	e.emitProgress(int(e.curStepAtomic.Load()), "Verifying…")
	e.inbox.SetAuditCancel(supCancel)
	auditHistory := e.tl.RecentStepHistory
	if len(sc.sl.ActionSummaries) > 0 {
		auditHistory = append(
			append([]string(nil), e.tl.RecentStepHistory...),
			fmt.Sprintf("step %d: %s", sc.stepNum, strings.Join(sc.sl.ActionSummaries, "; ")),
		)
	}
	supCtxBlock := e.buildAuditContextBlock(auditHistory, firstNonEmpty(sc.sl.SpokenReplyText, e.tl.FinalText))
	reply, _, supErr := e.r.callSupervisorWithDeltaOpts(
		supCtx,
		"audit",
		e.formatStructuredGoal(),
		nil,
		auditFrame,
		supCtxBlock,
		false,
		mediumAudit,
	)
	supCancel()
	e.inbox.SetAuditCancel(nil)
	e.curPhaseAtomic.Store("")
	if e.isTurnCancelled() {
		log.Printf(
			"[adk-computer-use] fast_hands turn canceled during post-settle audit (src=%s step=%d)",
			exitSource,
			e.steps,
		)
		return postSettleTickResult{Cancelled: true}
	}
	if liveDirs := e.r.drainPendingDirectives(e.myGen); len(liveDirs) > 0 {
		e.sup.resetMonitorComplete()
		return postSettleTickResult{Continue: true, LiveDirs: liveDirs}
	}
	if supErr != nil || e.turnCtx.Err() != nil {
		if errors.Is(supErr, context.DeadlineExceeded) || errors.Is(supCtx.Err(), context.DeadlineExceeded) {
			log.Printf(
				"[adk-computer-use] supervisor audit_timeout (src=%s limit=%s err=%v) — finishing gracefully",
				exitSource,
				auditTimeout,
				supErr,
			)
		} else if supErr != nil {
			log.Printf(
				"[adk-computer-use] supervisor audit error (src=%s err=%v) — finishing gracefully",
				exitSource,
				supErr,
			)
		}
		return postSettleTickResult{}
	}
	e.awaitingUserInput = false
	vOut := e.applySupervisorVerdict(supervisorVerdictInput{
		Source:            verdictSourcePostSettleAudit,
		Mode:              "audit",
		ExitSource:        exitSource,
		Reply:             reply,
		Step:              sc.step,
		CapturedMutateSeq: e.tl.MutateSeq,
		CapturedGoalEpoch: curEpoch,
	})
	if vOut.Continue {
		return postSettleTickResult{
			Continue:       true,
			SupervisorVeto: vOut.SupervisorVeto,
			Frame:          auditFrame,
			Note:           vOut.Note,
		}
	}
	return postSettleTickResult{}
}

// runPreExitCompletionAudit runs the structural pre-exit supervisor completion
// audit when the model exits with tools=[] (text-only).
func (e *TurnEngine) runPreExitCompletionAudit(
	sc *stepRunCtx,
) (handledExit bool, continueLoop bool, earlyOut *stepOutcome) {
	if e.isTurnCancelled() {
		out := stepOutcome{
			action: stepActionReturn,
			res:    e.buildCancelledResult(firstNonEmpty(sc.stepModel, e.modelName)),
			err:    e.turnCtx.Err(),
		}
		return false, false, &out
	}
	if e.isDryRun() || isSessionPrivacyPaused(e.r.cfg.SessionContext) {
		return false, false, nil
	}
	e.sup.mu.Lock()
	unresolvedMonitor := e.sup.sawUnresolvedGuidance
	e.sup.mu.Unlock()
	pendingTotal := e.r.canvasOpenItemCount(e.clean, e.opts.QuestionOnly)
	skipAtomicSingleStepAudit := e.tl.TotalToolCalls == 1 && e.tl.MutatingSteps == 1 &&
		pendingTotal == 0 && !unresolvedMonitor && !e.tl.TurnHadTrouble &&
		!e.hadMutatedHandoff && !e.hadBargeInSupersede &&
		isAtomicShortcutOrSimpleAction(e.clean)
	supVetoesCur := int(e.totalSupervisorVetoes.Load())
	shouldAudit := e.r.supervisorEnabled() &&
		!e.tl.StoppedForGate && !sc.sl.StoppedForYield && e.turnCtx.Err() == nil &&
		!skipAtomicSingleStepAudit &&
		(e.opts.DisablePointOnlyAutoDetect ||
			shouldRunStructuralPreExitAudit(e.deepReasoning, e.tl.TotalToolCalls, e.tl.MutatingSteps, pendingTotal, unresolvedMonitor) ||
			((e.tl.TurnHadTrouble || e.hadMutatedHandoff || e.hadBargeInSupersede) && e.tl.MutatingSteps >= 1) ||
			(e.isDynamicScreen && e.tl.TotalToolCalls >= 1 && e.tl.MutatingSteps >= 1)) &&
		supVetoesCur < plannerMaxSupervisorVetoes &&
		e.consecutiveSupervisorVeto < plannerMaxConsecutiveVetoes &&
		sc.step+1 < e.maxSteps
	if !shouldAudit {
		return false, false, nil
	}

	var curFrameID int64
	if e.r.cfg.Mailbox != nil {
		if f := e.r.cfg.Mailbox.Latest(); f != nil {
			curFrameID = f.FrameID
		}
	}
	curEpoch := e.goalEpoch.Load()
	e.sup.mu.Lock()
	cachedComplete := !e.opts.DisablePointOnlyAutoDetect && !e.opts.EnableRunShell && !unresolvedMonitor && pendingTotal == 0 &&
		e.consecutiveSupervisorVeto == 0 &&
		!e.sup.awaitingActorAfterDirective &&
		e.sup.completeFrameID > 0 &&
		e.sup.completeGoalEpoch == curEpoch &&
		(curFrameID == e.sup.completeFrameID || e.sup.isCompleteForMutateSeqLocked(e.tl.MutateSeq, e.tl.PrevStepVisualMutated))
	quickApproved := !e.opts.EnableRunShell && !e.sup.awaitingActorAfterDirective && e.sup.quickApprovedGoalEpoch == curEpoch &&
		quickApprovalHolds(quickApprovalState{
			ApprovedSeq:        e.sup.quickApprovedMutateSeq,
			MutateSeq:          e.tl.MutateSeq,
			PendingPlan:        pendingTotal,
			Vetoes:             int(e.totalSupervisorVetoes.Load()),
			UnresolvedGuidance: e.sup.sawUnresolvedGuidance || e.sup.pendingGuidance != "",
			AlwaysAudit:        e.opts.DisablePointOnlyAutoDetect,
			DynamicScreen:      e.isDynamicScreen,
		}) &&
		!e.r.screenChangedSince(e.sup.quickApprovedFrame)
	cachedComplete = cachedComplete || quickApproved
	e.sup.mu.Unlock()

	if cachedComplete {
		if liveDirs := e.r.finishTurnAcceptingAppend(e.myGen); len(liveDirs) > 0 && sc.step+1 < e.maxSteps {
			e.appendFreshFrameAndDirectives(liveDirs)
			e.tl.FinalText = ""
			return false, true, nil
		}
		log.Printf(
			"[adk-computer-use] supervisor -> COMPLETE (cached frame=%d mutateSeq=%d)",
			curFrameID,
			e.tl.MutateSeq,
		)
		e.tl.CompletedNormally = true
		return true, false, nil
	}

	if e.r.cfg.HostBridge != nil && e.r.cfg.HostBridge.IsConnected() && e.r.cfg.Mailbox != nil &&
		!isSessionPrivacyPaused(e.r.cfg.SessionContext) {
		preAuditAge := e.r.latestFrameAge()
		if preAuditAge >= 500*time.Millisecond {
			waitBudget := 220 * time.Millisecond
			if preAuditAge > preAuditStaleFrameThreshold && (e.tl.MutatingSteps > 0 || e.usedBrowserInspect) {
				waitBudget = 1500 * time.Millisecond
			}
			freshStart := time.Now()
			reqCtx, reqCancel := context.WithTimeout(e.turnCtx, waitBudget)
			_ = e.r.cfg.HostBridge.RequestFrame(reqCtx)
			reqCancel()
			if remWait := waitBudget - time.Since(freshStart); remWait > 0 {
				if f := e.r.cfg.Mailbox.WaitForFrameAfter(e.turnCtx, curFrameID, remWait); f != nil {
					curFrameID = f.FrameID
				}
			}
		}
	}
	if e.isTurnCancelled() {
		log.Printf("[adk-computer-use] fast_hands turn canceled during pre-exit frame wait (step=%d)", e.steps)
		out := stepOutcome{
			action: stepActionReturn,
			res:    e.buildCancelledResult(firstNonEmpty(sc.stepModel, e.modelName)),
			err:    e.turnCtx.Err(),
		}
		return false, false, &out
	}
	if isSessionPrivacyPaused(e.r.cfg.SessionContext) {
		return false, false, nil
	}

	auditFrame := e.r.captureSupervisorFrameBytes()
	if len(auditFrame) == 0 {
		auditFrame = e.lastPostActionFrame
	}
	if len(auditFrame) == 0 {
		auditFrame = e.r.captureFreshFrameBytes()
	}
	isInfeasibleRefusal := e.tl.ReportedInfeasible
	mediumAudit := !isInfeasibleRefusal && e.opts.EnableRunShell
	openCanvasItems := (!e.opts.QuestionOnly && e.r.hasActiveCanvasPlan()) ||
		e.r.canvasOpenItemCount(e.clean, e.opts.QuestionOnly) > 0
	longHorizonAudit := !isInfeasibleRefusal &&
		(mediumAudit || e.opts.DisablePointOnlyAutoDetect || e.deepReasoning || e.tl.TotalToolCalls >= 6 || unresolvedMonitor || openCanvasItems)
	fastAudit := !longHorizonAudit
	auditTimeout := plannerSupervisorLongAuditTimeout + plannerSupervisorAuditTimeout
	if mediumAudit {
		auditTimeout = plannerSupervisorPrimaryTimeout + plannerSupervisorLongAuditTimeout
	} else if longHorizonAudit {
		auditTimeout = 2 * plannerSupervisorLongAuditTimeout
	}
	if rem := time.Until(e.turnDeadline); rem > 0 && rem < auditTimeout {
		auditTimeout = rem
	}

	if fastAudit && !e.deepReasoning && !e.opts.EnableRunShell && !e.opts.DisablePointOnlyAutoDetect &&
		e.consecutiveSupervisorVeto == 0 &&
		e.totalSupervisorVetoes.Load() == 0 &&
		e.tl.MutateSeq > 0 {
		var joinCont bool
		auditTimeout, joinCont, earlyOut = e.joinInFlightMonitorForAudit(sc, auditTimeout)
		if earlyOut != nil {
			return false, false, earlyOut
		}
		if joinCont {
			return false, true, nil
		}
	}

	supCtx, supCancel := context.WithTimeout(e.turnCtx, auditTimeout)
	e.curPhaseAtomic.Store("Verifying…")
	e.emitProgress(int(e.curStepAtomic.Load()), "Verifying…")
	e.inbox.SetAuditCancel(supCancel)
	supCtxBlock := e.buildAuditContextBlock(e.tl.RecentStepHistory, e.tl.FinalText)

	var (
		reply                   string
		degradedFallback        bool
		supErr                  error
		promotedMonitorGuidance bool
	)
	e.sup.mu.Lock()
	pendingMonGuidance := ""
	if !e.sup.pendingIsSynthetic && (e.sup.pendingMutateSeq == 0 || e.sup.pendingMutateSeq >= e.tl.MutateSeq) {
		cand := strings.TrimSpace(e.sup.pendingGuidance)
		if !strings.Contains(cand, "(observed 2-3 steps ago") {
			pendingMonGuidance = cand
		}
	}
	if e.sup.pendingGuidance != "" {
		e.sup.clearPendingGuidanceLocked()
	}
	e.sup.mu.Unlock()
	if pendingMonGuidance != "" && e.promotedMonitorVetoes < plannerMaxPromotedMonitorAuditVetoes {
		e.promotedMonitorVetoes++
		promotedMonitorGuidance = true
		log.Printf(
			"[adk-computer-use] supervisor (audit) <- promoted pending monitor GUIDANCE to CONTINUE veto (%d/%d): %q",
			e.promotedMonitorVetoes,
			plannerMaxPromotedMonitorAuditVetoes,
			pendingMonGuidance,
		)
		e.r.emitDebugEvent("supervisor_audit", map[string]any{
			"mode":    "audit",
			"source":  "pending_monitor_guidance",
			"verdict": "CONTINUE",
			"detail":  pendingMonGuidance,
		}, auditFrame, curFrameID)
		reply = "CONTINUE: " + pendingMonGuidance
	} else if pendingMonGuidance != "" {
		log.Printf(
			"[adk-computer-use] supervisor (audit) <- skipping pending monitor GUIDANCE promotion (%d/%d cap reached); running real audit",
			e.promotedMonitorVetoes,
			plannerMaxPromotedMonitorAuditVetoes,
		)
	}
	if reply == "" && e.opts.EnableRunShell && !isInfeasibleRefusal && !e.tl.ReportedInfeasible && !e.tl.AskedUser &&
		shouldAutoVetoUnfinishedShellExit(e.tl.FinalText) {
		log.Printf(
			"[adk-computer-use] supervisor (audit) <- auto-veto unfinished/paused EnableRunShell exit without ask_user/report_infeasible",
		)
		e.r.emitDebugEvent("supervisor_audit", map[string]any{
			"mode":    "audit",
			"source":  "shell_unfinished_auto_veto",
			"verdict": "CONTINUE",
			"detail":  plannerShellUnfinishedAutoVetoReply,
		}, auditFrame, curFrameID)
		reply = plannerShellUnfinishedAutoVetoReply
	}
	if reply == "" && !e.opts.DisablePointOnlyAutoDetect && !e.opts.EnableRunShell && !unresolvedMonitor && pendingTotal == 0 &&
		e.consecutiveSupervisorVeto == 0 &&
		e.tl.MutateSeq > 0 {
		e.sup.mu.Lock()
		alreadyComplete := !e.sup.awaitingActorAfterDirective && e.sup.completeGoalEpoch == e.goalEpoch.Load() &&
			e.sup.completeMutateSeq == e.tl.MutateSeq &&
			pendingTotal == 0
		e.sup.mu.Unlock()
		if alreadyComplete {
			reply = "COMPLETE"
			log.Printf(
				"[adk-computer-use] supervisor (audit) <- short-circuited by concurrent monitor COMPLETE (mutateSeq=%d)",
				e.tl.MutateSeq,
			)
		}
	}

	e.awaitingUserInput = false
	usePrescreen := !e.opts.DisablePointOnlyAutoDetect && !e.opts.EnableRunShell && reply == "" && pendingTotal == 0 && !unresolvedMonitor &&
		e.tl.TotalToolCalls < 6
	if usePrescreen {
		if fastVerdict, handled := e.r.prescreenSupervisorWithDecisions(
			supCtx,
			"audit",
			e.formatStructuredGoal(),
			auditFrame,
			supCtxBlock,
		); handled {
			log.Printf("[adk-computer-use] supervisor (audit, prescreen) -> %s", fastVerdict)
			e.r.emitDebugEvent("supervisor_audit", map[string]any{
				"mode":    "audit_prescreen",
				"model":   "decisions_api",
				"verdict": fastVerdict,
			}, auditFrame, curFrameID)
			if fastVerdict == plannerSupervisorVerdictDoneAwaitingUser {
				e.awaitingUserInput = true
				reply = "DONE"
			} else {
				reply = fastVerdict
			}
		}
	}
	if reply == "" {
		var monShortCircuit atomic.Bool
		if !e.opts.DisablePointOnlyAutoDetect && !e.opts.EnableRunShell && !unresolvedMonitor && pendingTotal == 0 &&
			e.consecutiveSupervisorVeto == 0 &&
			e.tl.MutateSeq > 0 {
			expectedMutSeq := e.tl.MutateSeq
			e.sup.mu.Lock()
			if !e.sup.awaitingActorAfterDirective && e.sup.completeGoalEpoch == e.goalEpoch.Load() &&
				e.sup.completeMutateSeq == expectedMutSeq {
				monShortCircuit.Store(true)
			} else {
				e.sup.auditAbort = func(completedMutateSeq int) bool {
					if completedMutateSeq != expectedMutSeq {
						return false
					}
					monShortCircuit.Store(true)
					supCancel()
					return true
				}
			}
			e.sup.mu.Unlock()
		}
		if monShortCircuit.Load() {
			reply = "COMPLETE"
			log.Printf(
				"[adk-computer-use] supervisor (audit) <- short-circuited by concurrent monitor COMPLETE (mutateSeq=%d)",
				e.tl.MutateSeq,
			)
		} else {
			reply, degradedFallback, supErr = e.r.callSupervisorDetailedWithMediumAudit(
				supCtx,
				"audit",
				e.formatStructuredGoal(),
				auditFrame,
				supCtxBlock,
				fastAudit,
				mediumAudit,
			)
			if monShortCircuit.Load() {
				reply = "COMPLETE"
				degradedFallback = false
				supErr = nil
				log.Printf(
					"[adk-computer-use] supervisor (audit) <- short-circuited by in-flight monitor COMPLETE (mutateSeq=%d)",
					e.tl.MutateSeq,
				)
			}
		}
		e.sup.mu.Lock()
		e.sup.auditAbort = nil
		e.sup.mu.Unlock()
	}
	supCancel()
	e.inbox.SetAuditCancel(nil)
	e.curPhaseAtomic.Store("")

	if e.isTurnCancelled() {
		log.Printf("[adk-computer-use] fast_hands turn canceled during pre-exit audit (step=%d)", e.steps)
		out := stepOutcome{
			action: stepActionReturn,
			res:    e.buildCancelledResult(firstNonEmpty(sc.stepModel, e.modelName)),
			err:    e.turnCtx.Err(),
		}
		return false, false, &out
	}

	if liveDirs := e.r.drainPendingDirectives(e.myGen); len(liveDirs) > 0 && sc.step+1 < e.maxSteps {
		e.appendFreshFrameAndDirectives(liveDirs)
		e.awaitingUserInput = false
		e.tl.FinalText = ""
		return false, true, nil
	}

	if supErr != nil {
		if errors.Is(supErr, context.DeadlineExceeded) || errors.Is(supCtx.Err(), context.DeadlineExceeded) {
			log.Printf(
				"[adk-computer-use] supervisor audit_timeout (limit=%s err=%v) — finishing gracefully",
				auditTimeout,
				supErr,
			)
			e.r.emitDebugEvent("supervisor_audit", map[string]any{
				"mode":          "audit",
				"audit_timeout": true,
				"error":         supErr.Error(),
			}, auditFrame, curFrameID)
		} else {
			log.Printf("[adk-computer-use] supervisor audit error (err=%v) — finishing gracefully", supErr)
		}
		return false, false, nil
	}

	vOut := e.applySupervisorVerdict(supervisorVerdictInput{
		Source:                  verdictSourcePreExitAudit,
		Mode:                    "audit",
		Reply:                   reply,
		DegradedFallback:        degradedFallback,
		Step:                    sc.step,
		AuditFrame:              auditFrame,
		PromotedMonitorGuidance: promotedMonitorGuidance,
	})
	if vOut.Complete {
		return true, false, nil
	}
	if len(vOut.LiveDirs) > 0 {
		e.appendFreshFrameAndDirectives(vOut.LiveDirs)
		e.awaitingUserInput = false
		e.tl.FinalText = ""
		return false, true, nil
	}
	if vOut.Continue {
		return false, true, nil
	}
	return false, false, nil
}

// joinInFlightMonitorForAudit waits briefly for a concurrent background monitor
// already inspecting the same final mutateSeq before running a duplicate audit.
func (e *TurnEngine) joinInFlightMonitorForAudit(
	sc *stepRunCtx,
	auditTimeout time.Duration,
) (time.Duration, bool, *stepOutcome) {
	e.sup.mu.Lock()
	joinDone := e.sup.monitorDone
	joinMatches := e.sup.inFlight && e.sup.monitorMode != "audit" && e.sup.monitorDone != nil &&
		e.sup.monitorMutateSeq == e.tl.MutateSeq
	e.sup.mu.Unlock()
	if !joinMatches || joinDone == nil {
		return auditTimeout, false, nil
	}
	joinStart := time.Now()
	joinLimit := 1800 * time.Millisecond
	if auditTimeout < joinLimit {
		joinLimit = auditTimeout
	}
	joinTimer := time.NewTimer(joinLimit)
	select {
	case <-joinDone:
	case <-e.turnCtx.Done():
	case <-e.inbox.Wake():
	case <-joinTimer.C:
	}
	joinTimer.Stop()
	if e.turnCtx.Err() != nil {
		if (errors.Is(e.turnCtx.Err(), context.DeadlineExceeded) || errors.Is(e.parentCtx.Err(), context.DeadlineExceeded)) &&
			e.steps >= 1 &&
			!e.tl.StoppedForGate &&
			!sc.sl.StoppedForYield {
			log.Printf("[adk-computer-use] fast_hands turn deadline reached during monitor join (step=%d)", e.steps)
			e.turnDeadlineReached = true
			e.emitTerminalStep(sc, "deadline")
			out := stepOutcome{action: stepActionBreak}
			return auditTimeout, false, &out
		}
		log.Printf("[adk-computer-use] fast_hands turn canceled during monitor join (step=%d)", e.steps)
		out := stepOutcome{
			action: stepActionReturn,
			res:    e.buildCancelledResult(sc.stepModel),
			err:    e.turnCtx.Err(),
		}
		return auditTimeout, false, &out
	}
	if liveDirs := e.r.drainPendingDirectives(e.myGen); len(liveDirs) > 0 && sc.step+1 < e.maxSteps {
		e.appendFreshFrameAndDirectives(liveDirs)
		e.tl.FinalText = ""
		return auditTimeout, true, nil
	}
	auditTimeout -= time.Since(joinStart)
	if auditTimeout < 300*time.Millisecond {
		auditTimeout = 300 * time.Millisecond
	}
	if rem := time.Until(e.turnDeadline); rem > 0 && rem < auditTimeout {
		auditTimeout = rem
	}
	return auditTimeout, false, nil
}

// runDiagnosticRescue invokes the one-shot supervisor rescue check before the
// stuck circuit breaker hard-stops a turn.
func (e *TurnEngine) runDiagnosticRescue(sc *stepRunCtx) (complete bool, escalated bool) {
	if e.totalRecoveryRescues != 0 || !e.r.supervisorEnabled() || e.turnCtx.Err() != nil || e.explicitOverride ||
		isSessionPrivacyPaused(e.r.cfg.SessionContext) {
		return false, false
	}
	e.totalRecoveryRescues++
	diagFrame := e.r.captureSupervisorFrameBytes()
	if len(diagFrame) == 0 {
		diagFrame = e.r.captureFreshFrameBytes()
	}
	diagTimeout := 3500 * time.Millisecond
	if plannerSupervisorPrimaryTimeout < diagTimeout {
		diagTimeout = plannerSupervisorPrimaryTimeout
	}
	diagCtx, diagCancel := context.WithTimeout(e.turnCtx, diagTimeout)
	diagCtxBlock := e.r.renderSupervisorContextWithMemory(e.tl.RecentStepHistory, e.workingMem)
	if e.opts.EnableRunShell {
		diagCtxBlock += "\nHost mode: EnableRunShell (runShell/viewFile/recallDoc inside run_js are available)"
	}
	diagReply, _, diagErr := e.r.callSupervisorWithDelta(
		diagCtx,
		"monitor",
		e.formatStructuredGoal(),
		e.lastMonitorBaseline,
		diagFrame,
		diagCtxBlock,
		false,
	)
	diagCancel()
	if diagErr != nil {
		return false, false
	}
	vOut := e.applySupervisorVerdict(supervisorVerdictInput{
		Source: verdictSourceDiagnosticRescue,
		Mode:   "monitor",
		Reply:  diagReply,
		Step:   sc.step,
	})
	if vOut.Complete {
		e.emitTerminalStep(sc, "diagnostic_rescue_complete")
		return true, false
	}
	return false, vOut.Escalated
}

// launchBackgroundMonitor schedules the concurrent System-2 monitor or
// agile_tactician goroutine when due after a step finishes.
func (e *TurnEngine) launchBackgroundMonitor(
	sc *stepRunCtx,
	stepIsSuperBatch bool,
	repeatWarning, coordLoopWarning string,
	visualStateLoopDetected bool,
) {
	if isSessionPrivacyPaused(e.r.cfg.SessionContext) {
		return
	}
	troubleTrigger := sc.step >= 1 && !e.tl.DidSuperBatch &&
		((sc.sl.HasVisualNoChange && !sc.sl.PostJSEvaluated) || repeatWarning != "" || coordLoopWarning != "" || sc.driftDetected || visualStateLoopDetected)
	// Skip routine pre-directive checks before the actor runs a step for the new goal,
	// but allow trouble supervision (COMPLETE verdicts stay rejected while awaiting).
	if e.sup.isAwaitingActorAfterDirective() && !troubleTrigger {
		return
	}
	agileTacticianMode := e.isDynamicScreen && e.totalComplexFails == 0 && e.r.cfg.HostBridge != nil &&
		e.r.cfg.HostBridge.IsConnected()
	monitorInterval := plannerSupervisorIntervalSteps
	if e.modelName == e.complexModel && e.r.cfg.HostBridge != nil && e.r.cfg.HostBridge.IsConnected() {
		monitorInterval = plannerSupervisorIntervalSteps * 2
	}
	periodicMonitor := (e.deepReasoning || sc.step >= 2) && sc.stepNum%monitorInterval == 0
	modelDeclaredDoneMonitor := sc.sl.StepDeclaredDone && sc.step >= 2 && !sc.sl.PostJSEvaluated

	quickCheckOwnsMonitor := !sc.sl.PostJSEvaluated && !e.sup.quickCheckSilent.Load() && !troubleTrigger &&
		e.r.quickCheckAvailable() &&
		e.sup.quickMoves != "" &&
		e.tl.PrevStepMutated &&
		!e.isDynamicScreen &&
		!e.pointOnly &&
		!e.opts.QuestionOnly &&
		len(e.lastPostActionFrame) > 0
	e.sup.quickAuditDue = quickCheckOwnsMonitor && (stepIsSuperBatch || modelDeclaredDoneMonitor)
	e.sup.quickMonitorDue = e.sup.quickAuditDue || (quickCheckOwnsMonitor && periodicMonitor)
	shouldRunMonitor := !quickCheckOwnsMonitor &&
		e.r.supervisorEnabled() &&
		(agileTacticianMode || stepIsSuperBatch || troubleTrigger || periodicMonitor || modelDeclaredDoneMonitor) &&
		e.turnCtx.Err() == nil
	if !shouldRunMonitor {
		return
	}

	var monitorFrameID int64
	if e.r.cfg.Mailbox != nil {
		if f := e.r.cfg.Mailbox.Latest(); f != nil {
			monitorFrameID = f.FrameID
		}
	}
	var monitorFrame []byte
	if agileTacticianMode {
		monitorFrame = e.lastPostActionFrame
		if len(monitorFrame) == 0 {
			monitorFrame = e.r.captureCompactPostActionFrameBytes()
		}
	} else if stepIsSuperBatch || e.tl.DidSuperBatch || troubleTrigger || modelDeclaredDoneMonitor {
		monitorFrame = e.r.captureSupervisorFrameBytes()
	}
	if len(monitorFrame) == 0 {
		monitorFrame = e.lastPostActionFrame
	}
	if len(monitorFrame) == 0 {
		monitorFrame = e.r.captureCompactPostActionFrameBytes()
	}
	if len(monitorFrame) == 0 {
		return
	}

	monitorMutateSeq := e.tl.MutateSeq
	monitorGoalEpoch := e.goalEpoch.Load()
	supMode := "monitor"
	verdictSrc := verdictSourceAsyncMonitor
	if agileTacticianMode {
		supMode = "agile_tactician"
		verdictSrc = verdictSourceAgileTactician
	}

	var monDone chan struct{}
	e.sup.mu.Lock()
	canLaunch := !e.sup.inFlight
	prevGuidance := e.sup.lastMonitorGuidance
	if canLaunch {
		e.sup.inFlight = true
		monDone = make(chan struct{})
		e.sup.monitorDone = monDone
		e.sup.monitorMode = supMode
		e.sup.monitorMutateSeq = monitorMutateSeq
		e.sup.monitorGoalEpoch = monitorGoalEpoch
	}
	e.sup.mu.Unlock()
	if !canLaunch {
		return
	}

	frameCopy := append([]byte(nil), monitorFrame...)
	baselineCopy := append([]byte(nil), e.lastMonitorBaseline...)
	if ds, errDS := vision.DownscaleJPEG(frameCopy, 480, 300, 50); errDS == nil && len(ds) > 0 {
		e.lastMonitorBaseline = ds
	}
	ctxBlock := e.r.renderSupervisorContextWithMemory(e.tl.RecentStepHistory, e.workingMem)
	if e.opts.EnableRunShell {
		ctxBlock += "\nHost mode: EnableRunShell (runShell/viewFile/recallDoc inside run_js are available)"
	}
	if prevGuidance != "" && !agileTacticianMode {
		ctxBlock = ctxBlock + "\nPrevious supervisor finding (verify if now resolved): " + prevGuidance
	}
	monitorGoal := e.formatStructuredGoal()
	launchedAtStep := sc.stepNum
	launchedAtTime := time.Now()
	skipDecisionsPrescreen := agileTacticianMode || stepIsSuperBatch || e.tl.DidSuperBatch || troubleTrigger ||
		modelDeclaredDoneMonitor ||
		sc.sl.PostJSEvaluated
	mCtx, mCancel := context.WithTimeout(e.turnCtx, plannerSupervisorTimeout)
	e.sup.mu.Lock()
	e.sup.monitorCancel = mCancel
	e.sup.mu.Unlock()

	e.supWg.Add(1)
	go func() {
		defer func() {
			mCancel()
			e.sup.mu.Lock()
			e.sup.inFlight = false
			e.sup.monitorCancel = nil
			if e.sup.monitorDone == monDone {
				e.sup.monitorDone = nil
				e.sup.monitorMode = ""
				e.sup.monitorMutateSeq = 0
				e.sup.monitorGoalEpoch = 0
			}
			e.sup.mu.Unlock()
			close(monDone)
			e.supWg.Done()
		}()
		if isSessionPrivacyPaused(e.r.cfg.SessionContext) {
			return
		}
		if !skipDecisionsPrescreen {
			if _, handled := e.r.prescreenSupervisorWithDecisions(
				mCtx,
				"monitor",
				monitorGoal,
				frameCopy,
				ctxBlock,
			); handled {
				e.sup.mu.Lock()
				if e.goalEpoch.Load() != monitorGoalEpoch {
					e.sup.mu.Unlock()
					return
				}
				e.sup.sawUnresolvedGuidance = false
				e.sup.mu.Unlock()
				log.Printf("[adk-computer-use] supervisor monitor -> OK (decisions prescreen)")
				return
			}
		}
		if isSessionPrivacyPaused(e.r.cfg.SessionContext) {
			return
		}
		supBaseline := baselineCopy
		if supMode == "agile_tactician" {
			supBaseline = nil
		}
		reply, _, mErr := e.r.callSupervisorWithDelta(
			mCtx,
			supMode,
			monitorGoal,
			supBaseline,
			frameCopy,
			ctxBlock,
			false,
		)
		if mErr != nil || e.turnCtx.Err() != nil || e.goalEpoch.Load() != monitorGoalEpoch {
			return
		}
		e.applySupervisorVerdict(supervisorVerdictInput{
			Source:            verdictSrc,
			Mode:              supMode,
			Reply:             reply,
			CapturedStep:      launchedAtStep,
			CapturedMutateSeq: monitorMutateSeq,
			CapturedGoalEpoch: monitorGoalEpoch,
			CapturedFrameID:   monitorFrameID,
			LaunchedAt:        launchedAtTime,
		})
	}()
}
