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
	"hash/fnv"
	"log"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/core/go/computer-use/internal/host/cdp"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/recorder"
	"github.com/google/adk-recipes/core/go/computer-use/internal/vision"
)

const (
	decisionHandsSource           = "decision_hands"
	decisionHandsMaxSteps         = 14
	bitmapCropZoomMaxDisplacement = 120
	decisionHandsMaxNoOps         = 2
	decisionHandsObservePoll      = 8 * time.Millisecond
	decisionHandsObserveMaxWait   = 120 * time.Millisecond
	decisionHandsFallbackSettle   = 50 * time.Millisecond

	postJSChokepointMaxChain       = 4
	postJSChokepointTimeout        = 2500 * time.Millisecond
	postJSChokepointVerifyDoneNote = "[POST-JS DECISION]: Verify on this screenshot whether the goal is already complete before taking any duplicate irreversible action."
)

// DecisionBrowserInspector is an optional fast-path extension implemented by
// *cdp.AttachedInspector that captures occluded-filtered controls, deduplicated
// page text, focus, active tab, scrollability, and DOMHash in ONE eval.
type DecisionBrowserInspector interface {
	InspectDecisionSnapshot(ctx context.Context, tabIdx, maxItems, maxTextChars int) (cdp.DecisionDOMSnapshot, error)
}

type decisionPerception struct {
	Boxes                 []clickdriver.Box
	PageText              string
	FocusedID             string
	FocusedField          string
	FocusedValue          string
	FocusedValueTruncated bool
	ActiveTab             string
	CanScrollDown         bool
	DOMHash               string
	Source                string
}

// CollectDecisionBoxes reads visible interactive DOM/AX controls, page text,
// scroll state, DOMHash, and source for the single Decision chokepoint.
func CollectDecisionBoxes(
	ctx context.Context,
	bi BrowserInspector,
	rawAX, activeApp string,
) ([]clickdriver.Box, string, bool, string, string) {
	p := collectDecisionPerceptionFull(ctx, bi, rawAX, activeApp)
	return p.Boxes, p.PageText, p.CanScrollDown, p.DOMHash, p.Source
}

type decisionHandsStepRunner struct {
	agent *Planner
}

func (d *decisionHandsStepRunner) Name() string {
	return decisionHandsSource
}

func (d *decisionHandsStepRunner) Run(req StepRunRequest) (TurnResult, error) {
	return d.agent.runDecisionHandsTurn(req)
}

func isNavigationControlRole(role string) bool {
	r := strings.ToLower(strings.TrimSpace(role))
	switch r {
	case "tab", "tabbutton", "axtab", "axtabbutton", "menuitem", "menubaritem", "axmenuitem", "axmenubaritem":
		return true
	default:
		return false
	}
}

func isTextInputRole(role string) bool {
	return clickdriver.IsEditableTextRole(role)
}

func isFrontmostBrowserApp(activeApp string) bool {
	a := strings.ToLower(strings.TrimSpace(activeApp))
	if a == "" {
		// Headless Chrome CDP host leaves ActiveApp empty.
		return true
	}
	// Exact/token match so "Archive Utility" never matches "arc".
	tokens := strings.FieldsFunc(a, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	})
	for _, tok := range tokens {
		switch tok {
		case "chrome", "chromium", "brave", "edge", "arc", "comet", "vivaldi", "opera":
			return true
		}
	}
	return false
}

func isSessionPrivacyPaused(sc *SessionContext) bool {
	return sc.PrivacyPaused()
}

func mapDOMItemsToBoxes(items []cdp.InspectedDOMItem) []clickdriver.Box {
	boxes := make([]clickdriver.Box, 0, len(items))
	for _, it := range items {
		if it.Disabled || it.Offscreen {
			continue
		}
		w := it.W
		if w < 8 {
			w = 8
		}
		h := it.H
		if h < 8 {
			h = 8
		}
		x1 := clampCoord(it.X - w/2)
		y1 := clampCoord(it.Y - h/2)
		x2 := clampCoord(it.X + w/2)
		y2 := clampCoord(it.Y + h/2)
		role := strings.TrimSpace(it.Role)
		if role == "" {
			role = strings.TrimSpace(it.Tag)
			if role == "input" && it.Type != "" {
				role = "input_" + it.Type
			}
		}
		label := strings.TrimSpace(it.Text)
		if label == "" {
			label = strings.TrimSpace(it.Selector)
		}
		id := strings.TrimSpace(it.Selector)
		if id == "" {
			id = fmt.Sprintf("dom_%d", it.Index)
		}
		b := clickdriver.Box{
			ID:             id,
			Label:          label,
			Role:           role,
			Value:          strings.TrimSpace(it.Value),
			ValueTruncated: it.ValueTruncated,
			Checked:        it.Checked,
			Selected:       it.Selected,
			IsSubmit:       it.IsSubmit,
			IsSearch:       it.IsSearch,
			Secret:         it.Secret,
			Focused:        it.Focused,
			SubmitsField:   strings.TrimSpace(it.SubmitsField),
			X1:             x1,
			Y1:             y1,
			X2:             x2,
			Y2:             y2,
		}
		// Fail-closed secret masking before values reach Decisions.
		if clickdriver.IsSensitiveControl(b) {
			b.Secret = true
			b.Value = ""
		}
		boxes = append(boxes, b)
	}
	return clickdriver.SortBoxesReadingOrder(boxes)
}

// summarizeDOMDiff computes a <10us deterministic before/after UI diff line
// so Decisions sees exact state deltas at 0ms LLM cost.
func summarizeDOMDiff(before, after decisionPerception) string {
	if after.Source == "" {
		return ""
	}
	prev := make(map[string]struct{}, len(before.Boxes))
	for _, b := range before.Boxes {
		prev[b.ID+"|"+b.Label] = struct{}{}
	}
	var added []string
	for _, b := range after.Boxes {
		if _, ok := prev[b.ID+"|"+b.Label]; !ok {
			lbl := strings.TrimSpace(b.Label)
			if lbl != "" {
				added = append(added, lbl)
			}
		}
	}
	var parts []string
	if after.ActiveTab != "" && after.ActiveTab != before.ActiveTab {
		parts = append(parts, "tab->"+after.ActiveTab)
	}
	if len(added) > 0 {
		capN := len(added)
		if capN > 3 {
			capN = 3
		}
		parts = append(parts, fmt.Sprintf("+%d controls (%s)", len(added), strings.Join(added[:capN], ", ")))
	}
	if after.FocusedField != "" && after.FocusedField != before.FocusedField {
		parts = append(parts, "focused "+after.FocusedField)
	}
	return strings.Join(parts, "; ")
}

func (r *Planner) collectDecisionPerception(ctx context.Context, bi BrowserInspector) decisionPerception {
	if isSessionPrivacyPaused(r.cfg.SessionContext) {
		return decisionPerception{CanScrollDown: false, Source: "privacy_paused"}
	}
	var rawAX, activeApp string
	if r.cfg.DecisionAXControlsProvider != nil {
		rawAX = strings.TrimSpace(r.cfg.DecisionAXControlsProvider())
	} else if r.cfg.AXControlsProvider != nil {
		rawAX = strings.TrimSpace(r.cfg.AXControlsProvider())
	}
	if r.cfg.SessionContext != nil {
		snap := r.cfg.SessionContext.Snapshot()
		activeApp = snap.ActiveApp
		if rawAX == "" {
			rawAX = strings.TrimSpace(snap.AXControlsSummary)
		}
	}
	return collectDecisionPerceptionFull(ctx, bi, rawAX, activeApp)
}

func collectDecisionPerceptionFull(
	ctx context.Context,
	bi BrowserInspector,
	rawAX, activeApp string,
) decisionPerception {
	// Only read Chrome CDP DOM when Chrome/Chromium is actually frontmost (or headless CDP).
	if bi != nil && isFrontmostBrowserApp(activeApp) {
		if dbi, ok := bi.(DecisionBrowserInspector); ok && dbi != nil {
			domCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
			snap, err := dbi.InspectDecisionSnapshot(domCtx, -1, 160, 2400)
			cancel()
			if err == nil && len(snap.Items) > 0 {
				focID := strings.TrimSpace(snap.FocusedID)
				focField := strings.TrimSpace(snap.FocusedField)
				focVal := strings.TrimSpace(snap.FocusedValue)
				if clickdriver.IsSensitiveFieldLabel(focField) || clickdriver.IsSensitiveFieldLabel(focID) {
					focID = ""
					focField = ""
					focVal = ""
				}
				return decisionPerception{
					Boxes:                 mapDOMItemsToBoxes(snap.Items),
					PageText:              strings.TrimSpace(snap.PageText),
					FocusedID:             focID,
					FocusedField:          focField,
					FocusedValue:          focVal,
					FocusedValueTruncated: snap.FocusedValueTruncated && focID != "",
					ActiveTab:             strings.TrimSpace(snap.ActiveTab),
					CanScrollDown:         snap.CanScrollDown,
					DOMHash:               snap.DOMHash,
					Source:                "cdp_snap",
				}
			}
			// Skip the two legacy InspectDOM/InspectText RPCs when InspectDecisionSnapshot
			// already succeeded with 0 DOM items, while still allowing rawAX fallback below.
			if err == nil {
				goto axFallback
			}
		}

		domCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, items, err := bi.InspectDOM(domCtx, -1, "", 160)
		_, txt, txtErr := bi.InspectText(domCtx, -1, 2400)
		cancel()
		if err == nil && len(items) > 0 {
			pt := ""
			if txtErr == nil {
				pt = strings.TrimSpace(txt)
			}
			return decisionPerception{
				Boxes:         mapDOMItemsToBoxes(items),
				PageText:      pt,
				CanScrollDown: true,
				Source:        "cdp_dom",
			}
		}
	}

axFallback:
	rawAX = strings.TrimSpace(rawAX)
	if rawAX != "" {
		parsed := parseAXControlsSummary(rawAX)
		boxes := make([]clickdriver.Box, 0, len(parsed))
		for i, c := range parsed {
			b := clickdriver.Box{
				ID:     fmt.Sprintf("ax_%d", i),
				Label:  c.Label,
				Role:   c.Role,
				Secret: strings.Contains(strings.ToLower(c.Role), "secure"),
				X1:     clampCoord(c.X - 18),
				Y1:     clampCoord(c.Y - 14),
				X2:     clampCoord(c.X + 18),
				Y2:     clampCoord(c.Y + 14),
			}
			b.Secret = clickdriver.IsSensitiveControl(b)
			boxes = append(boxes, b)
		}
		return decisionPerception{
			Boxes:         clickdriver.SortBoxesReadingOrder(boxes),
			CanScrollDown: true,
			DOMHash:       axSnapshotHash(activeApp, rawAX),
			Source:        "ax_snapshot",
		}
	}
	return decisionPerception{CanScrollDown: true, Source: "pixels_only"}
}

// axSnapshotHash returns a binding hash of activeApp + rawAX prefixed with "ax:"
// so native macOS clicks reuse the chokepoint PrecomputedDecision in 0ms without
// triggering CDP DOM polling in observeUntilChanged.
func axSnapshotHash(activeApp, rawAX string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(strings.ToLower(strings.TrimSpace(activeApp))))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(rawAX))
	return fmt.Sprintf("ax:%016x", h.Sum64())
}

func (r *Planner) observeUntilChanged(
	ctx context.Context,
	bi BrowserInspector,
	beforeHash, beforeFocus string,
) *decisionPerception {
	if _, ok := bi.(DecisionBrowserInspector); !ok || bi == nil || beforeHash == "" ||
		strings.HasPrefix(beforeHash, "ax:") {
		time.Sleep(decisionHandsFallbackSettle)
		return nil
	}
	deadline := time.Now().Add(decisionHandsObserveMaxWait)
	var latest decisionPerception
	for time.Now().Before(deadline) && ctx.Err() == nil {
		time.Sleep(decisionHandsObservePoll)
		p := r.collectDecisionPerception(ctx, bi)
		if p.Source == "cdp_snap" {
			latest = p
			if p.DOMHash != beforeHash || p.FocusedField != beforeFocus {
				return &latest
			}
		}
	}
	if latest.Source == "cdp_snap" {
		return &latest
	}
	return nil
}

// RenderSharedDecisionContext formats the single shared SessionContext
// (conversation turns, recent actions, and insights) for Decision Chokepoint
// and DecisionHands.
func RenderSharedDecisionContext(sc *SessionContext) string {
	if sc == nil {
		return ""
	}
	return strings.TrimSpace(sc.RenderPromptContext(ContextRenderOptions{
		IncludeTurns:    true,
		IncludeActions:  true,
		IncludeInsights: true,
		IncludeAX:       false,
		IncludeCursor:   false,
		MaxChars:        800,
	}))
}

func (r *Planner) buildConversationMemorySnippet(goal string) string {
	sc := r.cfg.SessionContext
	if sc == nil {
		return ""
	}
	if g := strings.TrimSpace(goal); g != "" && strings.TrimSpace(sc.Snapshot().ActiveGoal) == g {
		return strings.TrimSpace(sc.renderPromptContext(ContextRenderOptions{
			IncludeTurns:    true,
			IncludeActions:  true,
			IncludeInsights: true,
			MaxChars:        800,
		}, true, false, ""))
	}
	return RenderSharedDecisionContext(sc)
}

func decisionOpKindName(kind jscanvas.OpKind) string {
	switch kind {
	case jscanvas.OpRun:
		return "run_slot"
	case jscanvas.OpClick:
		return "click"
	case jscanvas.OpScroll:
		return "scroll"
	case jscanvas.OpIgnore:
		return "ignore_item"
	default:
		return "tick"
	}
}

func decodedFrameForLatest(f *LatestFrame) *vision.DecodedFrame {
	if f == nil || len(f.JPEG) == 0 {
		return nil
	}
	if f.Decoded != nil {
		return f.Decoded
	}
	return vision.NewDecodedFrame(f.JPEG)
}

// ComputeBitmapFrameSig computes the perceptual frame hash, 4x4 coarse luma
// signature (pooled from vision.BlockLumaSignature), and 96x96 local crop dHash
// around normalized (x, y) for stale-bitmap verification.
func ComputeBitmapFrameSig(f *LatestFrame, x, y int) (hash uint64, luma [16]uint8, cropHash uint64, ok bool) {
	if f == nil {
		return 0, [16]uint8{}, 0, false
	}
	hash = f.Hash
	if df := decodedFrameForLatest(f); df != nil {
		if sig, err := vision.ComputeBitmapSigFromDecoded(
			df,
			vision.CenteredROI(x, y, vision.BitmapRetryCropSize),
		); err == nil {
			return hash, sig.Luma4x4, sig.CropHash, true
		}
	}
	return hash, luma, cropHash, true
}

// bitmapFrameChanged detects stale bitmap frames between prediction and click
// execution via vision.PolicyBitmapRetry.
func bitmapFrameChanged(
	refJPEG []byte,
	refHasSig bool,
	refHash uint64,
	refLuma [16]uint8,
	refCropHash uint64,
	x, y int,
	cur *LatestFrame,
) bool {
	if cur == nil {
		return false
	}
	if !refHasSig {
		return refHash != 0 && cur.Hash != refHash
	}
	if vision.Changed(
		vision.FrameHashFingerprint(refHash),
		vision.FrameHashFingerprint(cur.Hash),
		vision.PolicyBitmapRetry,
	) {
		return true
	}
	if len(cur.JPEG) == 0 {
		return false
	}
	before := vision.BitmapSig{
		FrameHash:    refHash,
		HasFrameHash: true,
		Luma4x4:      refLuma,
		HasLuma4x4:   true,
		CropHash:     refCropHash,
		HasCropHash:  true,
	}
	if len(refJPEG) > 0 {
		if refFullLuma, err := vision.BlockLumaSignatureFromJPEG(refJPEG); err == nil {
			before.BlockLuma = refFullLuma
			before.HasBlockLuma = true
		}
	}
	after := vision.BitmapSig{
		FrameHash:    cur.Hash,
		HasFrameHash: true,
	}
	if df := decodedFrameForLatest(cur); df != nil {
		if sig, err := vision.ComputeBitmapSigFromDecoded(
			df,
			vision.CenteredROI(x, y, vision.BitmapRetryCropSize),
		); err == nil {
			sig.FrameHash = cur.Hash
			sig.HasFrameHash = true
			after = sig
		}
	}
	return vision.Changed(before.Fingerprint(), after.Fingerprint(), vision.PolicyBitmapRetry)
}

type postJSChokepointInput struct {
	Goal                 string
	TurnGen              uint64
	Options              TurnOptions
	StepModel            string
	StepDeclaredDone     bool
	AllOK                bool
	HasVisualNoChange    bool
	AllowDoneFastExit    bool
	AllowWatchHandoff    bool
	VoiceReplyNeeded     bool
	HasGroundedReply     bool
	HasUnresolvedWait    bool
	PlanPending          int
	StepSummary          string
	SpokenReply          string
	History              []string
	InitialFrame         []byte
	PostMutateFrameID    int64
	StepHighRes          bool
	PostJSClickedTargets map[string]int
}

type postJSChokepointOutcome = decisionHubOutcome

// runPostJSChokepoint closes the loop between run_js and gemini-decision-2 via
// the shared Decision Hub in post-JS mode.
func (r *Planner) runPostJSChokepoint(ctx context.Context, in postJSChokepointInput) postJSChokepointOutcome {
	return r.runDecisionHub(ctx, decisionHubConfig{
		Mode:                  decisionHubModePostJS,
		postJSChokepointInput: in,
	})
}

type decisionHubMode int

const (
	decisionHubModeEntry decisionHubMode = iota
	decisionHubModePostJS
)

type decisionHubConfig struct {
	Mode decisionHubMode
	postJSChokepointInput

	// Entry-mode fields.
	DeepReasoning bool
	PointOnly     bool
	OnCommit      func()
}

type decisionHubOutcome struct {
	Steps           int
	ActionsExecuted int
	HadMutation     bool
	ToolsRun        []string
	TotalLLMMs      float64
	TotalExecMs     float64
	FirstTTFTMs     float64
	LatencyMs       float64
	FinalText       string
	LatestFrame     []byte

	Evaluated        bool
	ConfirmedDone    bool
	LastVerdictDone  bool
	DoneExitPath     string
	IgnoredNOOP      bool
	Cancelled        bool
	Err              error
	StoppedForGate   bool
	AskUser          bool
	AskQuestion      string
	Infeasible       bool
	InfeasibleReason string

	Handoff *liveActorHandoffError

	WatchedUnresolved          bool
	LastStageExecuted          bool
	LastStageWatchedUnresolved bool
	OnlyNeedsVerbalReply       bool
	NeedsReplyProb             float64
	RejectedPrematureDone      bool
	EscalateToComplex          bool
	EscalateReason             string
	SummaryNote                string
	HistoryEntries             []string
}

func (r *Planner) runDecisionHandsTurn(req StepRunRequest) (TurnResult, error) {
	if r == nil || r.cfg.DecisionsClient == nil || !r.cfg.DecisionsClient.Enabled() || r.cfg.Executor == nil {
		return TurnResult{}, errLiveActorFallback
	}
	if req.Options.SkipDecisionGate || req.PointOnly || req.IsDynamicScreen || req.Options.QuestionOnly ||
		isSessionPrivacyPaused(r.cfg.SessionContext) {
		return TurnResult{}, errLiveActorFallback
	}

	out := r.runDecisionHub(req.Ctx, decisionHubConfig{
		Mode: decisionHubModeEntry,
		postJSChokepointInput: postJSChokepointInput{
			Goal:         req.Clean,
			TurnGen:      r.currentTurnGen(),
			Options:      req.Options,
			InitialFrame: req.InitialFrame,
		},
		DeepReasoning: req.DeepReasoning,
		PointOnly:     req.PointOnly,
		OnCommit:      req.OnCommit,
	})
	if out.IgnoredNOOP {
		return TurnResult{Source: decisionHandsSource, IgnoredNOOP: true}, nil
	}
	if out.Handoff != nil {
		return TurnResult{}, out.Handoff
	}
	if out.Cancelled {
		return TurnResult{
			Model:     "gemini-decision-2",
			Source:    decisionHandsSource,
			Steps:     out.Steps,
			ToolCalls: out.ActionsExecuted,
			Tools:     out.ToolsRun,
			Cancelled: true,
			LatencyMs: out.LatencyMs,
		}, out.Err
	}
	if out.Err != nil {
		return TurnResult{}, out.Err
	}
	return TurnResult{
		Model:             "gemini-decision-2",
		Source:            decisionHandsSource,
		Steps:             out.Steps,
		ToolCalls:         out.ActionsExecuted,
		Tools:             out.ToolsRun,
		Text:              out.FinalText,
		ExitPath:          out.DoneExitPath,
		LatencyMs:         out.LatencyMs,
		TTFTMs:            out.FirstTTFTMs,
		LLMMs:             out.TotalLLMMs,
		ExecMs:            out.TotalExecMs,
		MutatingSteps:     out.ActionsExecuted,
		StoppedForGate:    out.StoppedForGate,
		AskUser:           out.AskUser,
		Infeasible:        out.Infeasible,
		CompletedNormally: !out.StoppedForGate,
	}, nil
}

// runDecisionHub is the single shared Decision execution engine backing both
// turn-entry DecisionHands (decisionHubModeEntry) and closed-loop post-run_js
// verification/chaining (decisionHubModePostJS).
func (r *Planner) runDecisionHub(ctx context.Context, cfg decisionHubConfig) decisionHubOutcome {
	out := decisionHubOutcome{LatestFrame: cfg.InitialFrame}
	if r == nil || r.cfg.DecisionsClient == nil || !r.cfg.DecisionsClient.Enabled() {
		return out
	}
	canvas := r.JSCanvas()
	if canvas == nil {
		return out
	}

	isEntry := cfg.Mode == decisionHubModeEntry
	maxSteps, sourceName, debugEvent := postJSChokepointMaxChain, "post_js_chokepoint", "post_js_chokepoint_step"
	if isEntry {
		maxSteps, sourceName, debugEvent = decisionHandsMaxSteps, decisionHandsSource, "decision_hands_step"
	}

	tStart := time.Now()
	activeGoal := strings.TrimSpace(cfg.Goal)
	curFrame := cfg.InitialFrame
	history := append([]string(nil), cfg.History...)
	preCanvasOp := cfg.Options.CanvasOp
	prePred := cfg.Options.PrecomputedDecision

	var (
		spokenReplies        []string
		drainedDirectives    []TurnDirective
		notes                []string
		committed            = !isEntry
		noOpStreak           int
		scrollStreak         int
		lastActionSig        string
		repeatSigCount       int
		recentClicks         = make([][2]int, 0, 4)
		triedByScreen        = make(map[string][]string)
		noEffectByTarget     = make(map[string]int)
		needVisualNext       bool
		bitmapRefined        bool
		carriedPerc          *decisionPerception
		lastOwnCommitFrameID = cfg.PostMutateFrameID
		lastOwnCommitDOMHash string
		allOK                = cfg.AllOK
		hasVisualNoChange    = cfg.HasVisualNoChange
		stepSummary          = strings.TrimSpace(cfg.StepSummary)
	)

	finalize := func() decisionHubOutcome {
		out.LatencyMs = float64(time.Since(tStart).Microseconds()) / 1000.0
		if !isEntry && len(notes) > 0 {
			joined := "[POST-JS DECISION]: " + strings.Join(notes, "; ")
			if out.SummaryNote == "" {
				out.SummaryNote = joined
			} else if !strings.Contains(out.SummaryNote, notes[0]) {
				out.SummaryNote = joined + "\n" + out.SummaryNote
			}
		}
		return out
	}

	handoff := func(reason, detail string) decisionHubOutcome {
		summary := detail
		if len(history) > 0 {
			summary = fmt.Sprintf("DecisionHands executed: %s. Next: %s", strings.Join(history, " -> "), detail)
		}
		out.Handoff = &liveActorHandoffError{
			Reason:            reason,
			Summary:           summary,
			Steps:             len(history),
			Mutated:           out.HadMutation,
			RecentTools:       out.ToolsRun,
			DrainedDirectives: append([]TurnDirective(nil), drainedDirectives...),
		}
		return finalize()
	}

	cancelOutcome := func(steps int, err error) decisionHubOutcome {
		out.Steps, out.Cancelled, out.Err = steps, true, err
		return finalize()
	}

	entryDoneOutcome := func(step int, exitPath, fallback string) decisionHubOutcome {
		reply := firstNonEmpty(strings.TrimSpace(strings.Join(spokenReplies, " ")), strings.TrimSpace(fallback))
		if reply == "" {
			if len(history) > 0 {
				reply = fmt.Sprintf("Done (%s).", history[len(history)-1])
			} else {
				reply = "Done."
			}
		}
		out.Steps, out.ConfirmedDone, out.DoneExitPath, out.FinalText = step, true, exitPath, reply
		return finalize()
	}

	waitCommit := func() error {
		if committed {
			return nil
		}
		if cfg.Options.CommitGate != nil {
			if err := cfg.Options.CommitGate.Wait(ctx); err != nil {
				return err
			}
			if cfg.Options.CommitGate.Rejected() {
				return ErrTurnCommitRejected
			}
		}
		committed = true
		if cfg.OnCommit != nil {
			cfg.OnCommit()
		}
		return nil
	}

	drainAppends := func() bool {
		if !isEntry {
			return false
		}
		dirs := r.drainPendingDirectives(cfg.TurnGen)
		if len(dirs) == 0 {
			return false
		}
		added := false
		for _, d := range dirs {
			txt := firstNonEmpty(strings.TrimSpace(d.CleanGoalText), strings.TrimSpace(d.PromptText))
			if txt == "" {
				continue
			}
			drainedDirectives = append(drainedDirectives, d)
			history = append(history, fmt.Sprintf("[user update: %q]", txt))
			added = true
			log.Printf("[adk-computer-use] decision_hands absorbed mid-turn directive (kind=%d): %q", d.Kind, txt)
		}
		if added {
			if _, _, _, merged := applyLiveActorHandoffDirectives(
				cfg.Goal,
				drainedDirectives,
			); strings.TrimSpace(
				merged,
			) != "" {
				activeGoal = strings.TrimSpace(merged)
			}
		}
		return added
	}

	resolveFrameID := func(iter int, perc decisionPerception) int64 {
		fid := r.latestFrameID()
		if (isEntry && iter == 0) || lastOwnCommitFrameID == 0 || fid > lastOwnCommitFrameID {
			return fid
		}
		// Inside a synchronous CDP loop, a fresh DOMHash proves state advanced
		// since the previous commit even before the next periodic JPEG arrives.
		if perc.Source == "cdp_snap" && perc.DOMHash != "" && perc.DOMHash != lastOwnCommitDOMHash {
			return lastOwnCommitFrameID + 1
		}
		if r.cfg.HostBridge != nil && r.cfg.HostBridge.IsConnected() && r.cfg.Mailbox != nil {
			reqCtx, reqCancel := context.WithTimeout(ctx, 150*time.Millisecond)
			_ = r.cfg.HostBridge.RequestFrame(reqCtx)
			reqCancel()
			if f := r.cfg.Mailbox.WaitForFrameAfter(ctx, lastOwnCommitFrameID, 150*time.Millisecond); f != nil {
				return f.FrameID
			}
		}
		return fid
	}

	captureFreshPostOpFrame := func(preID int64) []byte {
		if isSessionPrivacyPaused(r.cfg.SessionContext) {
			return nil
		}
		if r.cfg.Mailbox != nil {
			if r.cfg.HostBridge != nil && r.cfg.HostBridge.IsConnected() {
				reqCtx, reqCancel := context.WithTimeout(ctx, 250*time.Millisecond)
				_ = r.cfg.HostBridge.RequestFrame(reqCtx)
				reqCancel()
			}
			if nf := r.cfg.Mailbox.WaitForFrameAfter(ctx, preID, 250*time.Millisecond); nf != nil && len(nf.JPEG) > 0 {
				if isSessionPrivacyPaused(r.cfg.SessionContext) {
					return nil
				}
				if frame := r.capturePostActionFrameBytes(cfg.StepHighRes); len(frame) > 0 {
					return frame
				}
				return nf.JPEG
			}
		}
		if isSessionPrivacyPaused(r.cfg.SessionContext) {
			return nil
		}
		if frame := r.capturePostActionFrameBytes(cfg.StepHighRes); len(frame) > 0 {
			return frame
		}
		if frame := r.captureFreshFrameBytes(); len(frame) > 0 {
			return frame
		}
		return curFrame
	}

	checkRepeatClickCycle := func(boxID string, x, y int) bool {
		sig := fmt.Sprintf("click:%s:%d,%d", boxID, x/10, y/10)
		nearRepeat := 0
		for _, pt := range recentClicks {
			dx, dy := pt[0]-x, pt[1]-y
			if dx < 0 {
				dx = -dx
			}
			if dy < 0 {
				dy = -dy
			}
			if dx <= 35 && dy <= 35 {
				nearRepeat++
			}
		}
		if sig == lastActionSig || nearRepeat >= 2 {
			repeatSigCount++
			if repeatSigCount >= 2 || nearRepeat >= 2 {
				return true
			}
		} else {
			lastActionSig, repeatSigCount = sig, 1
		}
		recentClicks = append(recentClicks, [2]int{x, y})
		if len(recentClicks) > 4 {
			recentClicks = recentClicks[len(recentClicks)-4:]
		}
		return false
	}

	// Single execution boundary: every Decision action enters the Canvas strictly
	// through ApplyDecision, sharing commit wait, telemetry, safety/ask/infeasible
	// terminal detection, and monotonic FrameID tracking.
	applyDecisionOp := func(step int, op jscanvas.DecisionCanvasOp, perc decisionPerception, pred *clickdriver.ClickPrediction) (jscanvas.BlockResult, bool, error) {
		if err := waitCommit(); err != nil {
			if errors.Is(err, ErrTurnCommitRejected) {
				out.IgnoredNOOP = true
				return jscanvas.BlockResult{}, true, nil
			}
			return jscanvas.BlockResult{}, false, err
		}

		tExec := time.Now()
		blockRes, err := canvas.ApplyDecision(ctx, op, jscanvas.UncommentOpts{
			Producer:   jscanvas.ProducerDecisions,
			CommitGate: cfg.Options.CommitGate,
			DryRun:     r.cfg.Executor != nil && r.cfg.Executor.IsDryRunContext(ctx),
			PointOnly:  cfg.PointOnly,
			Goal:       activeGoal,
			EpisodeID:  cfg.Options.EpisodeID,
		})
		execMs := float64(time.Since(tExec).Microseconds()) / 1000.0
		out.TotalExecMs += execMs
		if err != nil {
			if errors.Is(err, ErrTurnCommitRejected) {
				out.IgnoredNOOP = true
				return blockRes, true, nil
			}
			return blockRes, false, err
		}

		if op.Check.ID != "" {
			notes = append(notes, fmt.Sprintf("[x] #%s (auto)", op.Check.ID))
		}
		if isEntry {
			for _, tr := range blockRes.ActionTraces {
				if tr.Op != "" {
					out.ToolsRun = append(out.ToolsRun, tr.Op)
				}
			}
		} else {
			toolName := "decisions_click"
			if op.Do == jscanvas.OpRun {
				toolName = "decisions_uncomment:" + firstNonEmpty(
					strings.TrimPrefix(blockRes.Title, "uncomment:"),
					op.Slot.ID,
				)
			}
			out.ToolsRun = append(out.ToolsRun, toolName)
		}

		if blockRes.ActionsExecuted > 0 {
			out.ActionsExecuted += blockRes.ActionsExecuted
			out.HadMutation = true
			r.recordActiveMutation(cfg.TurnGen)
			curFID := max(r.latestFrameID(), max(blockRes.FinalState.FrameID, op.FrameID))
			if curFID > lastOwnCommitFrameID {
				lastOwnCommitFrameID = curFID
			}
			lastOwnCommitDOMHash = perc.DOMHash
		}

		if r.cfg.SessionContext != nil {
			var visPtr *bool
			if blockRes.VisualChanged || blockRes.HasVisualNoChange {
				v := blockRes.VisualChanged
				visPtr = &v
			}
			summary := firstNonEmpty(op.Label, blockRes.Summary, blockRes.Title)
			if op.Do == jscanvas.OpClick {
				summary = fmt.Sprintf("%q (%d,%d)", op.Label, op.X, op.Y)
			}
			r.cfg.SessionContext.RecordAction(ContextAction{
				Kind:           decisionOpKindName(op.Do),
				Summary:        summary,
				OK:             blockRes.OK,
				Status:         string(blockRes.Status),
				VisualChange:   visPtr,
				AXStateChanged: blockRes.AXChanged,
				Error:          blockRes.Error,
				Source:         sourceName,
				LatencyMs:      execMs,
			})
		}

		llmMs, conf, risky := 0.0, 0.0, 0.0
		if pred != nil {
			llmMs, conf, risky = pred.LatencyMs, pred.Confidence, pred.RiskyProb
		}
		evFields := map[string]any{
			"action": decisionOpKindName(op.Do), "target": firstNonEmpty(op.Label, op.Slot.ID),
			"x": op.X, "y": op.Y, "conf": conf, "risky": risky,
			"llm_ms": llmMs, "exec_ms": execMs, "ok": blockRes.OK,
			"status": string(blockRes.Status), "latency_ms": llmMs + execMs,
		}
		if isEntry {
			evFields["step"], evFields["dy"] = step, op.DY
		} else {
			evFields["iter"] = step - 1
		}
		r.emitDebugEvent(debugEvent, evFields, nil, r.latestFrameID())

		spoken := strings.TrimSpace(strings.Join(blockRes.Spoken, " "))
		if len(blockRes.Spoken) > 0 {
			spokenReplies = append(spokenReplies, blockRes.Spoken...)
			if lastSay := strings.TrimSpace(blockRes.Spoken[len(blockRes.Spoken)-1]); lastSay != "" {
				out.FinalText = lastSay
			}
		}

		if isSafetyGateStatus(string(blockRes.Status), blockRes.Error, "") && !blockRes.AskUser &&
			!blockRes.Infeasible {
			out.Steps, out.StoppedForGate, out.DoneExitPath = step, true, "decision_safety_gate"
			if isEntry {
				fallback := firstNonEmpty(
					strings.TrimSpace(blockRes.Error),
					fmt.Sprintf(
						"Action on %q was blocked by safety guard.",
						firstNonEmpty(op.Label, decisionOpKindName(op.Do)),
					),
				)
				if blockRes.Status == jscanvas.StatusAwaitingUser {
					fallback = fmt.Sprintf(
						"Paused for confirmation before %s.",
						firstNonEmpty(op.Label, decisionOpKindName(op.Do)),
					)
				}
				out.FinalText = firstNonEmpty(spoken, fallback)
			} else {
				out.FinalText = firstNonEmpty(
					out.FinalText,
					strings.TrimSpace(blockRes.Error),
					"Action stopped by safety policy.",
				)
			}
			return blockRes, true, nil
		}
		if blockRes.AskUser {
			out.Steps, out.AskUser, out.DoneExitPath = step, true, "decision_ask_user"
			defaultAsk := "Could you please provide the missing information needed to continue?"
			fallbackSay := out.FinalText
			if isEntry {
				defaultAsk, fallbackSay = "Could you clarify how to proceed?", spoken
			}
			out.AskQuestion = firstNonEmpty(strings.TrimSpace(blockRes.AskQuestion), fallbackSay, defaultAsk)
			out.FinalText = out.AskQuestion
			return blockRes, true, nil
		}
		if blockRes.Infeasible {
			out.Steps, out.Infeasible, out.DoneExitPath = step, true, "decision_infeasible"
			defaultInf := "Task is infeasible."
			fallbackSay := out.FinalText
			if isEntry {
				defaultInf, fallbackSay = "Task cannot be completed.", spoken
			}
			out.InfeasibleReason = firstNonEmpty(strings.TrimSpace(blockRes.InfeasibleReason), fallbackSay, defaultInf)
			out.FinalText = out.InfeasibleReason
			return blockRes, true, nil
		}
		return blockRes, false, nil
	}

	observePostClick := func(perc decisionPerception, op jscanvas.DecisionCanvasOp, blockRes jscanvas.BlockResult, screenSig, pickedBoxID, pickedLabel string) bool {
		afterPerc := r.observeUntilChanged(ctx, cfg.Options.BrowserInspector, perc.DOMHash, perc.FocusedField)
		domChanged := afterPerc != nil && (afterPerc.DOMHash != perc.DOMHash || afterPerc.FocusedID != perc.FocusedID)
		noEffect := !domChanged && blockRes.HasVisualNoChange && !blockRes.VisualChanged && !blockRes.AXChanged
		carriedPerc = afterPerc
		scrollStreak = 0

		entry := fmt.Sprintf("clicked %q", op.Label)
		if !isEntry {
			entry = fmt.Sprintf("clicked %q (%d,%d)", op.Label, op.X, op.Y)
		}
		if noEffect {
			noOpStreak++
			if pickedBoxID != "" {
				noEffectByTarget[screenSig+"|"+pickedBoxID]++
			}
			if isEntry {
				entry += " (NO VISUAL CHANGE)"
			} else {
				triedByScreen[screenSig] = append(triedByScreen[screenSig], firstNonEmpty(pickedLabel, pickedBoxID))
				hasVisualNoChange = true
				entry += " (no visual change)"
			}
		} else {
			noOpStreak, allOK, hasVisualNoChange = 0, true, false
			if afterPerc != nil {
				if diff := summarizeDOMDiff(perc, *afterPerc); diff != "" {
					entry += " -> " + diff
				}
			}
		}
		history = append(history, entry)
		if !isEntry {
			out.HistoryEntries = append(out.HistoryEntries, entry)
			notes = append(notes, entry)
			stepSummary = entry
		}
		return noEffect
	}

	applyTickOnly := func(iter int, manifest jscanvas.Manifest, perc decisionPerception, tickItem bool) {
		if isEntry || !tickItem || manifest.Item.ID == "" {
			return
		}
		if _, err := canvas.ApplyDecision(ctx, jscanvas.DecisionCanvasOp{
			Epoch: manifest.Epoch, FrameID: resolveFrameID(iter, perc), Check: manifest.Item, Do: jscanvas.OpNone,
		}, jscanvas.UncommentOpts{
			Producer:   jscanvas.ProducerDecisions,
			CommitGate: cfg.Options.CommitGate,
			DryRun: r.cfg.Executor != nil &&
				r.cfg.Executor.IsDryRunContext(ctx),
			Goal:      activeGoal,
			EpisodeID: cfg.Options.EpisodeID,
		}); err == nil {
			notes = append(notes, fmt.Sprintf("[x] #%s (auto)", manifest.Item.ID))
		}
	}

	// Entry-mode zero-call fast exits: DeepReasoning without a precomputed nav
	// click, or explicit precomputed need_planner, return with 0 Decisions calls.
	if isEntry {
		if cfg.DeepReasoning &&
			(prePred == nil || prePred.Action != "click" || !isNavigationControlRole(prePred.PickedRole)) {
			return handoff(
				"deep_reasoning_escalate",
				"handing complex task cleanly to gemini-helium (deep_reasoning=true)",
			)
		}
		if preCanvasOp == nil && prePred != nil && prePred.Action == "need_planner" {
			return handoff("need_planner", "decision model requested expert planner")
		}
	}

	for iter := 0; iter < maxSteps; iter++ {
		step := iter + 1
		if ctx.Err() != nil {
			if isEntry {
				return cancelOutcome(iter, ctx.Err())
			}
			break
		}
		if isSessionPrivacyPaused(r.cfg.SessionContext) {
			if isEntry {
				return handoff("privacy_paused", "workspace became private or secure input active")
			}
			break
		}
		if isEntry {
			drainAppends()
		} else if r.hasPendingDirectives(cfg.TurnGen) {
			break
		}

		var (
			perc                decisionPerception
			manifest            jscanvas.Manifest
			activeBoxes         []clickdriver.Box
			pageText            string
			screenSig           string
			pred                clickdriver.ClickPrediction
			tickItem            bool
			precomputedScroll   bool
			op                  jscanvas.DecisionCanvasOp
			canExecute          bool
			failReason          string
			fromPreCanvasOp     bool
			isWatchStageHandoff bool
		)

		// Entry-mode Step-0 precomputed CanvasOp (0 Decisions calls).
		if isEntry && iter == 0 && preCanvasOp != nil {
			preOp := *preCanvasOp
			preCanvasOp = nil
			opPred := prePred
			prePred = nil
			isBitmapPreOp := preOp.Do == jscanvas.OpClick && opPred != nil &&
				opPred.Strategy == clickdriver.BitmapStrategy32x20

			if opPred != nil {
				pred = *opPred
				out.TotalLLMMs += opPred.LatencyMs
				if out.FirstTTFTMs == 0 && opPred.LatencyMs > 0 {
					out.FirstTTFTMs = opPred.LatencyMs
				}
				if opPred.PickedSecret {
					return handoff("secret_field_refused", "refused automated interaction with credential/secret field")
				}
				if opPred.RiskyProb >= decisionActionMaxRisk(*opPred) &&
					(preOp.Do == jscanvas.OpClick || preOp.Do == jscanvas.OpRun || preOp.Do == jscanvas.OpScroll) {
					return handoff(
						"risky_boundary",
						fmt.Sprintf(
							"possible irreversible action (%s %q, risky=%.2f)",
							decisionOpKindName(preOp.Do),
							firstNonEmpty(preOp.Label, preOp.Slot.ID),
							opPred.RiskyProb,
						),
					)
				}
			}
			if isBitmapPreOp && r.cfg.Mailbox != nil && r.cfg.Mailbox.HasAutonomousMotion() {
				return handoff("bitmap_dynamic_motion", "autonomous screen motion detected before bitmap click")
			}
			if cfg.DeepReasoning &&
				(preOp.Do != jscanvas.OpClick || opPred == nil || !isNavigationControlRole(opPred.PickedRole)) {
				return handoff(
					"deep_reasoning_escalate",
					"handing complex task cleanly to gemini-helium (deep_reasoning=true)",
				)
			}

			skipPreOp := false
			if preOp.Do == jscanvas.OpClick || preOp.Do == jscanvas.OpScroll {
				perc = r.collectDecisionPerception(ctx, cfg.Options.BrowserInspector)
				if perc.Source == "privacy_paused" {
					return handoff("privacy_paused", "privacy paused during perception")
				}
				activeBoxes = perc.Boxes
				if isBitmapPreOp {
					if len(perc.Boxes) > 0 {
						// AX/DOM controls appeared since the bitmap prediction — fall through to DOM path.
						skipPreOp = true
					} else if (preOp.HasFrameSig || preOp.FrameHash != 0) && r.cfg.Mailbox != nil {
						if bitmapFrameChanged(
							nil,
							preOp.HasFrameSig,
							preOp.FrameHash,
							preOp.FrameLumaSig,
							preOp.CropHash,
							preOp.X,
							preOp.Y,
							r.cfg.Mailbox.Latest(),
						) {
							return handoff("bitmap_frame_stale", "screen changed since bitmap 32x20 prediction")
						}
					}
					if !skipPreOp && preOp.FrameID == 0 {
						preOp.FrameID = resolveFrameID(iter, perc)
					}
				} else if preOp.Do == jscanvas.OpClick {
					isCDP := perc.Source == "cdp_snap" || perc.Source == "cdp_dom"
					hashMismatch := (isCDP || cfg.Options.PrecomputedDOMHash != "") &&
						(cfg.Options.PrecomputedDOMHash == "" || perc.DOMHash == "" || cfg.Options.PrecomputedDOMHash != perc.DOMHash)
					if hashMismatch {
						skipPreOp = true
					}
				}
				if skipPreOp {
					carriedPerc = &perc
				}
			}
			if !skipPreOp && opPred != nil {
				gateManifest := canvas.DecisionManifest()
				if preOp.Do == jscanvas.OpRun && preOp.Slot.ID != "" {
					if _, ok := findManifestSlot(gateManifest, preOp.Slot.ID); !ok {
						gateManifest.Runs = append(gateManifest.Runs, preOp.Slot)
					}
				}
				if _, rejReason := GateDecision(DecisionGateInput{
					Mode:       DecisionGateEntry,
					Manifest:   gateManifest,
					FrameID:    preOp.FrameID,
					Prediction: *opPred,
					BoxCount:   len(perc.Boxes),
				}); rejReason != "" {
					return handoff(
						rejReason,
						fmt.Sprintf(
							"%s on precomputed %s %q (conf=%.2f risky=%.2f)",
							rejReason,
							decisionOpKindName(preOp.Do),
							firstNonEmpty(preOp.Label, preOp.Slot.ID),
							opPred.Confidence,
							opPred.RiskyProb,
						),
					)
				}
			}
			if !skipPreOp {
				op, canExecute, failReason, fromPreCanvasOp = preOp, true, "canvas_apply_failed", true
				precomputedScroll = preOp.Do == jscanvas.OpScroll
			}
		}

		if !canExecute {
			if carriedPerc != nil {
				perc, carriedPerc = *carriedPerc, nil
			} else {
				perc = r.collectDecisionPerception(ctx, cfg.Options.BrowserInspector)
				if perc.Source == "privacy_paused" {
					if isEntry {
						return handoff("privacy_paused", "privacy paused during perception")
					}
					break
				}
				if isEntry && step > 1 && len(perc.Boxes) == 0 {
					for waitTry := 0; waitTry < 8 && len(perc.Boxes) == 0 && ctx.Err() == nil; waitTry++ {
						time.Sleep(20 * time.Millisecond)
						perc = r.collectDecisionPerception(ctx, cfg.Options.BrowserInspector)
					}
				}
			}

			manifest = canvas.DecisionManifest()
			boxes := filterIgnoredBoxes(perc.Boxes, canvas.IgnoredObstacles())
			pageText = perc.PageText
			canScrollDown := perc.CanScrollDown && (!isEntry || scrollStreak < 2)

			focusedField := perc.FocusedField
			if focusedField != "" {
				for _, b := range boxes {
					if b.ID == perc.FocusedID || b.Focused {
						if b.Secret {
							focusedField = ""
						}
						break
					}
				}
			}

			screenSig = clickdriver.ScreenSignature(boxes, focusedField)
			activeBoxes = boxes
			if len(boxes) > 1 && len(noEffectByTarget) > 0 {
				filtered := make([]clickdriver.Box, 0, len(boxes))
				for _, b := range boxes {
					if noEffectByTarget[screenSig+"|"+b.ID] < 2 {
						filtered = append(filtered, b)
					}
				}
				if len(filtered) > 0 {
					activeBoxes = filtered
				}
			}

			stepHistory := history
			if tried := triedByScreen[screenSig]; len(tried) > 0 {
				stepHistory = append(
					append([]string(nil), history...),
					"ALREADY TRIED ON THIS SCREEN (do NOT repeat): "+strings.Join(tried, ", "),
				)
			}

			slotIDs := make([]string, 0, len(manifest.Runs))
			for _, ref := range manifest.Runs {
				slotIDs = append(slotIDs, ref.ID)
			}

			pendingCanvasWork := cfg.PlanPending > 0 || manifest.OpenItemCount > 0
			watchStageBase := !isEntry && cfg.StepDeclaredDone && iter == 0 && manifest.PlanHeader != "" &&
				len(manifest.Runs) > 0 &&
				cfg.HasGroundedReply

			if isEntry {
				var stepSharedCtx string
				if manifest.Active && manifest.Text != "" {
					budget := clickdriver.MaxMemoryRunes - utf8.RuneCountInString(manifest.Text) - 1
					if budget > 0 && r.cfg.SessionContext != nil {
						stepSharedCtx = strings.TrimSpace(r.cfg.SessionContext.RenderPromptContext(ContextRenderOptions{
							IncludeTurns:    true,
							IncludeActions:  true,
							IncludeInsights: true,
							IncludeAX:       false,
							IncludeCursor:   false,
							MaxChars:        budget,
						}))
					}
					if stepSharedCtx != "" {
						stepSharedCtx = stepSharedCtx + "\n" + manifest.Text
					} else {
						stepSharedCtx = manifest.Text
					}
				} else {
					stepSharedCtx = r.buildConversationMemorySnippet(activeGoal)
				}
				var step1Pre *clickdriver.ClickPrediction
				if iter == 0 && prePred != nil {
					step1Pre, prePred = prePred, nil
				}
				preNonDOMOK := false
				if step1Pre != nil && !cfg.DeepReasoning &&
					(step1Pre.Action == "run_slot" || step1Pre.Action == "ignore_item" || step1Pre.Action == "scroll_down" || step1Pre.Action == "scroll_up") {
					_, rej := GateDecision(DecisionGateInput{
						Mode:       DecisionGateEntry,
						Manifest:   manifest,
						Prediction: *step1Pre,
					})
					preNonDOMOK = rej == ""
				}
				precomputedScroll = preNonDOMOK && (step1Pre.Action == "scroll_down" || step1Pre.Action == "scroll_up")
				usePrecomputed := preNonDOMOK ||
					(step1Pre != nil && cfg.Options.PrecomputedDOMHash != "" && perc.DOMHash != "" && cfg.Options.PrecomputedDOMHash == perc.DOMHash)

				if usePrecomputed {
					pred = *step1Pre
				} else if cfg.DeepReasoning {
					return handoff(
						"deep_reasoning_escalate",
						fmt.Sprintf(
							"handing complex task cleanly to gemini-helium (deep_reasoning=true, step=%d)",
							step,
						),
					)
				} else if len(activeBoxes) > 0 {
					var visualFrame []byte
					if needVisualNext && pageText == "" {
						visualFrame = r.captureFreshFrameBytes()
						if len(visualFrame) == 0 {
							visualFrame = cfg.InitialFrame
						}
					}
					needVisualNext = false
					pred = clickdriver.PredictDOMChoiceWithPlan(
						ctx, r.cfg.DecisionsClient, visualFrame, activeGoal, "",
						stepSharedCtx, activeBoxes, pageText, focusedField, stepHistory,
						len(visualFrame) > 0, canScrollDown,
					)
				} else {
					return handoff("no_ax_controls_pixels_only", "pure-bitmap UI needs gemini-helium")
				}

				out.TotalLLMMs += pred.LatencyMs
				if out.FirstTTFTMs == 0 && pred.LatencyMs > 0 {
					out.FirstTTFTMs = pred.LatencyMs
				}
				if pred.Err != nil {
					return handoff("decision_error", pred.Err.Error())
				}
				out.Evaluated = true
				out.LastVerdictDone = pred.Action == "done"
				log.Printf(
					"[adk-computer-use] decision_hands step=%d src=%s boxes=%d action=%s target=%q slot=%q (%d,%d) conf=%.2f risky=%.2f lat=%.0fms tok=%d | %s",
					step,
					perc.Source,
					len(boxes),
					pred.Action,
					pred.PickedLabel,
					pred.PickedSlot,
					pred.X,
					pred.Y,
					pred.Confidence,
					pred.RiskyProb,
					pred.LatencyMs,
					pred.InputTokens,
					pred.RawDetail,
				)
			} else {
				hasDialog := false
				if r.cfg.Desktop != nil {
					ds := r.cfg.Desktop.Snapshot()
					hasDialog = ds.DialogText != "" || ds.Layer != ""
					if pageText == "" && len(curFrame) == 0 {
						pageText = recorder.ScrubSecrets(r.cfg.Desktop.ControlsSummary())
					}
				}
				callCtx, callCancel := context.WithTimeout(ctx, postJSChokepointTimeout)
				spokenReply := recorder.ScrubSecrets(
					firstNonEmpty(strings.TrimSpace(out.FinalText), strings.TrimSpace(cfg.SpokenReply)),
				)
				pjPred := clickdriver.PredictPostJSChoice(
					callCtx,
					r.cfg.DecisionsClient,
					clickdriver.PostJSChoiceRequest{
						Goal: activeGoal, SharedContext: r.buildConversationMemorySnippet(activeGoal),
						CanvasTail: manifest.Text, SlotIDs: slotIDs, HasItem: manifest.Item.ID != "",
						Boxes: activeBoxes, PageText: pageText, FocusedField: focusedField,
						History: stepHistory, StepSummary: stepSummary, SpokenReply: spokenReply,
						StepDeclaredDone: cfg.StepDeclaredDone && iter == 0,
						FrameJPEG:        curFrame, HasDialog: hasDialog, CanScrollDown: canScrollDown,
					},
				)
				callCancel()
				out.TotalLLMMs += pjPred.LatencyMs
				if pjPred.Err != nil || pjPred.Confidence == 0 {
					if iter == 0 {
						out.Evaluated = false
					}
					break
				}
				out.Evaluated = true
				pred, tickItem = pjPred.AsClickPrediction(), pjPred.TickItem
				if pred.NeedsReplyP > out.NeedsReplyProb {
					out.NeedsReplyProb = pred.NeedsReplyP
				}
				out.LastVerdictDone = pred.Action == "done"
				isWatchStageHandoff = watchStageBase && (cfg.HasUnresolvedWait ||
					(pred.Action == "wait_stage" && pred.Confidence >= DecisionPostJSDoneMinConf && pred.RiskyProb < DecisionPostJSDoneMaxRisk))
				log.Printf(
					"[adk-computer-use] post_js_chokepoint iter=%d action=%s target=%q slot=%q (%d,%d) conf=%.2f risky=%.2f reply=%.2f tick=%v pending=%v lat=%.0fms | %s",
					iter,
					pred.Action,
					pred.PickedLabel,
					pred.PickedSlot,
					pred.X,
					pred.Y,
					pred.Confidence,
					pred.RiskyProb,
					pred.NeedsReplyP,
					tickItem,
					pendingCanvasWork,
					pred.LatencyMs,
					pred.RawDetail,
				)
			}

			// Entry-mode orchestration pre-gates (non-Canvas verdicts).
			if isEntry {
				if cfg.DeepReasoning &&
					(step > 1 || pred.Action != "click" || !isNavigationControlRole(pred.PickedRole)) {
					return handoff(
						"deep_reasoning_escalate",
						fmt.Sprintf(
							"handing complex task cleanly to gemini-helium (deep_reasoning=true, step=%d)",
							step,
						),
					)
				}
				if pred.Action == "need_planner" {
					return handoff("need_planner", "decision model requested expert planner")
				}
			}

			// Branch 1: Done confirmation.
			if pred.Action == "done" {
				if isEntry {
					if pred.Confidence < DecisionClickMinConf {
						return handoff("low_confidence", fmt.Sprintf("low confidence %.2f on done", pred.Confidence))
					}
					if out.ActionsExecuted == 0 && pred.Confidence < DecisionEntryZeroActionDoneConf {
						return handoff(
							"zero_action_low_conf_done",
							fmt.Sprintf("done at %.2f with 0 actions executed", pred.Confidence),
						)
					}
					if pred.NeedsReplyP >= DecisionPostJSReplyMinProb {
						return handoff(
							"needs_verbal_reply",
							fmt.Sprintf("done requires grounded verbal reply (needs_reply=%.2f)", pred.NeedsReplyP),
						)
					}
					if drainAppends() {
						continue
					}
					if err := waitCommit(); err != nil {
						if errors.Is(err, ErrTurnCommitRejected) {
							out.IgnoredNOOP = true
							return finalize()
						}
						out.Err = err
						return finalize()
					}
					return entryDoneOutcome(step, "decision_done", "")
				}

				doneMinConf := DecisionPostJSOmittedDoneMinConf
				if cfg.StepDeclaredDone {
					doneMinConf = DecisionPostJSDoneMinConf
				}
				autoTickedSingleItem := false
				if !isEntry && cfg.AllowDoneFastExit && cfg.StepDeclaredDone && pred.Confidence >= 0.92 &&
					pred.RiskyProb < DecisionPostJSDoneMaxRisk &&
					allOK &&
					!hasVisualNoChange &&
					manifest.OpenItemCount == 1 &&
					cfg.PlanPending <= manifest.OpenItemCount {
					if tickedID, err := canvas.CompleteSingleOpenItem(ctx, manifest.Epoch, jscanvas.UncommentOpts{
						Producer:   jscanvas.ProducerDecisions,
						CommitGate: cfg.Options.CommitGate,
						DryRun: r.cfg.Executor != nil &&
							r.cfg.Executor.IsDryRunContext(ctx),
						Goal:      activeGoal,
						EpisodeID: cfg.Options.EpisodeID,
					}); err == nil {
						notes = append(notes, fmt.Sprintf("[x] #%s (auto)", tickedID))
						autoTickedSingleItem = true
						pendingCanvasWork = false
					}
				}
				if pred.Confidence >= doneMinConf && pred.RiskyProb < DecisionPostJSDoneMaxRisk && !pendingCanvasWork &&
					allOK &&
					!hasVisualNoChange {
					if !cfg.AllowDoneFastExit && (!isWatchStageHandoff || !cfg.AllowWatchHandoff) {
						if !autoTickedSingleItem {
							applyTickOnly(iter, manifest, perc, tickItem)
						}
						if cfg.StepDeclaredDone {
							out.RejectedPrematureDone = true
						}
						break
					}
					hasReply := cfg.HasGroundedReply || strings.TrimSpace(out.FinalText) != ""
					if (pred.NeedsReplyP < DecisionPostJSReplyMinProb || hasReply) &&
						(!cfg.VoiceReplyNeeded || hasReply) {
						if r.hasPendingDirectives(cfg.TurnGen) {
							out.ConfirmedDone = false
							out.LastVerdictDone = true
							return finalize()
						}
						out.ConfirmedDone, out.WatchedUnresolved = true, isWatchStageHandoff
						return finalize()
					}
					if !autoTickedSingleItem {
						applyTickOnly(iter, manifest, perc, tickItem)
					}
					out.OnlyNeedsVerbalReply = true
					out.SummaryNote = "[POST-JS DECISION]: Task appears visually complete; reply concisely to the user with the requested facts/confirmation from the screen."
					break
				}
			} else {
				// Branch 2: Build gated Canvas operation via single pure GateDecision.
				gateMode := DecisionGatePostJS
				if isEntry {
					gateMode = DecisionGateEntry
				}
				gatedOp, rejReason := GateDecision(DecisionGateInput{
					Mode:             gateMode,
					Manifest:         manifest,
					Prediction:       pred,
					BoxCount:         len(activeBoxes),
					StepDeclaredDone: cfg.StepDeclaredDone,
					TickItem:         !isEntry && tickItem,
				})
				if gatedOp == nil {
					if isEntry {
						return handoff(
							rejReason,
							fmt.Sprintf(
								"%s on %s %q (conf=%.2f risky=%.2f)",
								rejReason,
								pred.Action,
								firstNonEmpty(pred.PickedLabel, pred.PickedSlot),
								pred.Confidence,
								pred.RiskyProb,
							),
						)
					}
				} else if gatedOp.Do == jscanvas.OpClick && checkRepeatClickCycle(pred.PickedBoxID, pred.X, pred.Y) {
					if isEntry {
						return handoff(
							"repeat_click_cycle",
							fmt.Sprintf("repeated click near (%d,%d) %q", pred.X, pred.Y, pred.PickedLabel),
						)
					}
				} else {
					if isEntry && gatedOp.Do == jscanvas.OpClick {
						triedByScreen[screenSig] = append(
							triedByScreen[screenSig],
							fmt.Sprintf("click %q", pred.PickedLabel),
						)
					}
					gatedOp.FrameID = resolveFrameID(iter, perc)
					op, canExecute = *gatedOp, true
					switch gatedOp.Do {
					case jscanvas.OpRun:
						failReason = "stage_run_failed"
					case jscanvas.OpClick:
						failReason = "click_exec_failed"
					case jscanvas.OpIgnore:
						failReason = "ignore_failed"
					case jscanvas.OpScroll:
						failReason = "scroll_exec_failed"
					}
				}
			}
		}

		// Execute gated Canvas op (shared by precomputed CanvasOp, Entry, and Post-JS).
		if canExecute {
			if !isEntry && r.hasPendingDirectives(cfg.TurnGen) {
				return finalize()
			}
			// Cross-step repeat-target circuit breaker: never let post_js_chokepoint
			// auto-click the exact same control across consecutive planner steps
			// (e.g. a recurring Revert/Retry banner) — hand back to deep Planner.
			postJSClickKey := ""
			if !isEntry && op.Do == jscanvas.OpClick && cfg.PostJSClickedTargets != nil {
				postJSClickKey = fmt.Sprintf("%d,%d|%s", op.X/16, op.Y/16, strings.ToLower(strings.TrimSpace(op.Label)))
				if cfg.PostJSClickedTargets[postJSClickKey] >= 1 {
					applyTickOnly(iter, manifest, perc, tickItem)
					out.SummaryNote = fmt.Sprintf(
						"[POST-JS DECISION]: Skipped repeated auto-click on %q (%d,%d) — inspect the screen and click it yourself if it is still the right next step.",
						op.Label,
						op.X,
						op.Y,
					)
					break
				}
			}
			preID := r.latestFrameID()
			var predPtr *clickdriver.ClickPrediction
			if !fromPreCanvasOp || pred.Action != "" || pred.Confidence > 0 || pred.LatencyMs > 0 {
				predPtr = &pred
			}
			blockRes, terminal, err := applyDecisionOp(step, op, perc, predPtr)
			if err == nil && blockRes.OK && postJSClickKey != "" && cfg.PostJSClickedTargets != nil {
				cfg.PostJSClickedTargets[postJSClickKey]++
			}
			if terminal {
				return finalize()
			}
			if err != nil {
				if isEntry {
					if ctx.Err() != nil {
						cancelStep := step
						if fromPreCanvasOp {
							cancelStep = 0
						}
						return cancelOutcome(cancelStep, ctx.Err())
					}
					return handoff(failReason, err.Error())
				}
				if ctx.Err() != nil {
					return finalize()
				}
				notes = append(notes, fmt.Sprintf("%s skipped (%v)", decisionOpKindName(op.Do), err))
				if cfg.StepDeclaredDone {
					out.RejectedPrematureDone = true
					if cfg.StepModel == FlashLiteMiddleModel {
						out.EscalateToComplex, out.EscalateReason = true, "post_js_chokepoint_apply_failed"
					}
				}
				break
			}
			if !blockRes.OK {
				if isEntry {
					return handoff(
						failReason,
						firstNonEmpty(
							strings.TrimSpace(blockRes.Error),
							fmt.Sprintf("canvas %s failed (%s)", decisionOpKindName(op.Do), blockRes.Status),
						),
					)
				}
				allOK = false
				entry := fmt.Sprintf(
					"post_js %s %q failed (%s)",
					decisionOpKindName(op.Do),
					firstNonEmpty(op.Label, op.Slot.ID),
					firstNonEmpty(strings.TrimSpace(blockRes.Error), string(blockRes.Status)),
				)
				notes = append(notes, entry)
				out.HistoryEntries = append(out.HistoryEntries, entry)
				if cfg.StepDeclaredDone {
					out.RejectedPrematureDone = true
				}
				if cfg.StepModel == FlashLiteMiddleModel {
					out.EscalateToComplex, out.EscalateReason = true, "post_js_chokepoint_exec_failed"
				}
				if blockRes.ActionsExecuted > 0 {
					curFrame = captureFreshPostOpFrame(preID)
					out.LatestFrame = curFrame
				}
				break
			}

			switch op.Do {
			case jscanvas.OpRun, jscanvas.OpIgnore, jscanvas.OpNone:
				if isEntry {
					entry := firstNonEmpty(blockRes.Summary, decisionOpKindName(op.Do))
					if !fromPreCanvasOp && op.Do == jscanvas.OpRun {
						entry = fmt.Sprintf("ran stage %s", op.Slot.ID)
					} else if !fromPreCanvasOp && op.Do == jscanvas.OpIgnore {
						entry = fmt.Sprintf("ignored %q", op.Label)
					}
					history = append(history, entry)
					if drainAppends() {
						continue
					}
					return entryDoneOutcome(step, "decision_done", blockRes.Summary)
				}
				if op.Do == jscanvas.OpRun {
					out.LastStageExecuted = true
					out.LastStageWatchedUnresolved = blockRes.UnresolvedWaitForChange
				}
				if blockRes.Done {
					out.FinalText = firstNonEmpty(out.FinalText, strings.TrimSpace(blockRes.Summary), "Done.")
					if r.hasPendingDirectives(cfg.TurnGen) {
						out.ConfirmedDone = false
						out.LastVerdictDone = true
						return finalize()
					}
					out.ConfirmedDone = true
					if blockRes.UnresolvedWaitForChange {
						out.WatchedUnresolved = true
					}
					return finalize()
				}
				allOK = true
				hasVisualNoChange = blockRes.HasVisualNoChange && !blockRes.VisualChanged && !blockRes.AXChanged
				entry := fmt.Sprintf(
					"ran stage %s",
					firstNonEmpty(strings.TrimPrefix(blockRes.Title, "uncomment:"), op.Slot.ID),
				)
				if blockRes.Summary != "" {
					entry += " (" + blockRes.Summary + ")"
				}
				history = append(history, entry)
				out.HistoryEntries = append(out.HistoryEntries, entry)
				notes = append(notes, entry)
				stepSummary = entry
				if blockRes.ActionsExecuted > 0 {
					curFrame = captureFreshPostOpFrame(preID)
					out.LatestFrame = curFrame
				}
				continue

			case jscanvas.OpClick:
				if isTextInputRole(pred.PickedRole) {
					fieldName := firstNonEmpty(pred.PickedLabel, op.Label, pred.PickedBoxID)
					if isEntry {
						history = append(history, fmt.Sprintf("clicked input %q", fieldName))
						return handoff(
							"text_input_handoff",
							fmt.Sprintf(
								"focused editable input %q; handing off to gemini-helium for text entry",
								fieldName,
							),
						)
					}
					curFrame = captureFreshPostOpFrame(preID)
					out.LatestFrame = curFrame
					entry := fmt.Sprintf("clicked input %q (focused; ready for text entry)", fieldName)
					notes = append(notes, entry)
					out.HistoryEntries = append(out.HistoryEntries, entry)
					if cfg.StepDeclaredDone {
						out.RejectedPrematureDone = true
					}
					break
				}
				if !isEntry && blockRes.ActionsExecuted > 0 && out.LastStageExecuted {
					out.LastStageWatchedUnresolved = false
				}
				noEffect := observePostClick(perc, op, blockRes, screenSig, pred.PickedBoxID, pred.PickedLabel)
				if isEntry &&
					(pred.Strategy == clickdriver.BitmapStrategy32x20 || pred.Strategy == clickdriver.BitmapStrategy8x8) {
					domChanged := carriedPerc != nil &&
						(carriedPerc.DOMHash != perc.DOMHash || carriedPerc.FocusedID != perc.FocusedID)
					positiveChange := blockRes.VisualChanged || blockRes.AXChanged || domChanged
					afterBoxes := 0
					if carriedPerc != nil {
						afterBoxes = len(carriedPerc.Boxes)
					}
					if !noEffect {
						if positiveChange && afterBoxes == 0 && !drainAppends() && len(drainedDirectives) == 0 {
							return entryDoneOutcome(step, "bitmap_click_done", fmt.Sprintf("Clicked %q.", op.Label))
						}
						if afterBoxes > 0 {
							continue
						}
						return handoff(
							"bitmap_unverified_change",
							fmt.Sprintf("bitmap click (%d,%d) on %q needs planner follow-up", op.X, op.Y, op.Label),
						)
					}
					if !bitmapRefined {
						bitmapRefined = true
						waitAfterID := max(preID, lastOwnCommitFrameID)
						var (
							freshFrame   *LatestFrame
							freshJPEG    []byte
							retryFrameID int64
						)
						if isSessionPrivacyPaused(r.cfg.SessionContext) {
							return handoff("privacy_paused", "privacy paused before 8x8 crop-zoom refinement")
						}
						if r.cfg.Mailbox != nil {
							if r.cfg.HostBridge != nil && r.cfg.HostBridge.IsConnected() {
								reqCtx, reqCancel := context.WithTimeout(ctx, 250*time.Millisecond)
								_ = r.cfg.HostBridge.RequestFrame(reqCtx)
								reqCancel()
							}
							if nf := r.cfg.Mailbox.WaitForFrameAfter(
								ctx,
								waitAfterID,
								250*time.Millisecond,
							); nf != nil &&
								len(nf.JPEG) > 0 {
								freshFrame = nf
								freshJPEG = nf.JPEG
								retryFrameID = nf.FrameID
							} else if lf := r.cfg.Mailbox.Latest(); lf != nil &&
								len(lf.JPEG) > 0 {
								freshFrame = lf
								freshJPEG = lf.JPEG
								retryFrameID = lf.FrameID
							}
						}
						if isSessionPrivacyPaused(r.cfg.SessionContext) {
							return handoff("privacy_paused", "privacy paused before 8x8 crop-zoom refinement")
						}
						if len(freshJPEG) == 0 {
							freshJPEG = captureFreshPostOpFrame(waitAfterID)
							retryFrameID = r.latestFrameID()
						}
						if len(freshJPEG) > 0 && retryFrameID > lastOwnCommitFrameID && r.cfg.DecisionsClient != nil &&
							r.cfg.DecisionsClient.Enabled() {
							if r.cfg.Mailbox != nil && r.cfg.Mailbox.HasAutonomousMotion() {
								return handoff(
									"bitmap_cropzoom_dynamic_screen",
									fmt.Sprintf(
										"screen started animating before 8x8 crop-zoom refinement on %q",
										op.Label,
									),
								)
							}
							freshHash, freshLuma, _, freshHasSig := ComputeBitmapFrameSig(freshFrame, op.X, op.Y)
							if !freshHasSig && len(freshJPEG) > 0 {
								if fullLuma, lErr := vision.BlockLumaSignatureFromJPEG(freshJPEG); lErr == nil {
									freshLuma = vision.PoolBlockLuma4x4(fullLuma)
									freshHasSig = true
								}
							}
							refCtx, refCancel := context.WithTimeout(ctx, plannerBitmapLocateTimeout)
							refPred := clickdriver.RefineBitmapCropZoom8x8(
								refCtx,
								r.cfg.DecisionsClient,
								freshJPEG,
								op.X,
								op.Y,
								activeGoal,
							)
							refCancel()
							out.TotalLLMMs += refPred.LatencyMs
							dx := refPred.X - op.X
							if dx < 0 {
								dx = -dx
							}
							dy := refPred.Y - op.Y
							if dy < 0 {
								dy = -dy
							}
							if refPred.Err == nil && refPred.Action == "click_target" {
								retryX, retryY := clampCoord(refPred.X), clampCoord(refPred.Y)
								retryClickPred := clickdriver.ClickPrediction{
									Strategy:    clickdriver.BitmapStrategy8x8,
									Action:      "click",
									X:           retryX,
									Y:           retryY,
									Confidence:  refPred.Confidence,
									RiskyProb:   math.Max(pred.RiskyProb, refPred.RiskyProb),
									XConf:       refPred.ColConf,
									YConf:       refPred.RowConf,
									PickedLabel: op.Label,
									LatencyMs:   refPred.LatencyMs,
									RenderMs:    refPred.RenderMs,
									InputTokens: refPred.InputTokens,
									Calls:       refPred.Calls,
									RawDetail:   refPred.RawDetail,
								}
								retryMan := canvas.DecisionManifest()
								gatedRetryOp, retryRej := GateDecision(DecisionGateInput{
									Mode:       DecisionGateEntry,
									Manifest:   retryMan,
									FrameID:    retryFrameID,
									Prediction: retryClickPred,
								})
								if retryRej == "risky_boundary" {
									return handoff(
										"risky_boundary",
										fmt.Sprintf(
											"possible irreversible action on 8x8 crop-zoom (%q, risky=%.2f)",
											op.Label,
											retryClickPred.RiskyProb,
										),
									)
								}
								if gatedRetryOp != nil && dx+dy >= 2 && dx <= bitmapCropZoomMaxDisplacement &&
									dy <= bitmapCropZoomMaxDisplacement {
									if r.cfg.Mailbox != nil && r.cfg.Mailbox.HasAutonomousMotion() {
										return handoff(
											"bitmap_cropzoom_dynamic_screen",
											fmt.Sprintf(
												"screen started animating before 8x8 crop-zoom click (%d,%d) on %q",
												retryX,
												retryY,
												op.Label,
											),
										)
									}
									retryCropHash := uint64(0)
									if df := decodedFrameForLatest(freshFrame); df != nil {
										retryCropHash, _ = df.CropDHashUint64(
											retryX,
											retryY,
											vision.BitmapRetryCropSize,
										)
									} else if len(freshJPEG) > 0 {
										retryCropHash, _ = vision.CropDHashUint64(
											freshJPEG,
											retryX,
											retryY,
											vision.BitmapRetryCropSize,
										)
									}
									if freshHasSig && r.cfg.Mailbox != nil &&
										bitmapFrameChanged(
											freshJPEG,
											true,
											freshHash,
											freshLuma,
											retryCropHash,
											retryX,
											retryY,
											r.cfg.Mailbox.Latest(),
										) {
										return handoff(
											"bitmap_cropzoom_frame_stale",
											fmt.Sprintf(
												"screen changed during 8x8 crop-zoom refinement on %q",
												op.Label,
											),
										)
									}
									retryOp := *gatedRetryOp
									retryOp.FrameHash = freshHash
									retryOp.HasFrameSig = freshHasSig
									retryOp.FrameLumaSig = freshLuma
									retryOp.CropHash = retryCropHash
									retryRes, retryTerm, retryErr := applyDecisionOp(
										step+1,
										retryOp,
										perc,
										&retryClickPred,
									)
									if retryTerm {
										return finalize()
									}
									if retryErr != nil {
										if ctx.Err() != nil {
											return cancelOutcome(step+1, ctx.Err())
										}
										return handoff("bitmap_cropzoom_failed", retryErr.Error())
									}
									if !retryRes.OK {
										history = append(
											history,
											fmt.Sprintf(
												"clicked %q (%d,%d) (cropzoom failed)",
												retryOp.Label,
												retryOp.X,
												retryOp.Y,
											),
										)
										return handoff(
											"bitmap_cropzoom_failed",
											firstNonEmpty(strings.TrimSpace(retryRes.Error), string(retryRes.Status)),
										)
									}
									retryNoEffect := observePostClick(
										perc,
										retryOp,
										retryRes,
										screenSig,
										"",
										retryOp.Label,
									)
									retryDomChanged := carriedPerc != nil &&
										(carriedPerc.DOMHash != perc.DOMHash || carriedPerc.FocusedID != perc.FocusedID)
									retryPositive := retryRes.VisualChanged || retryRes.AXChanged || retryDomChanged
									retryAfterBoxes := 0
									if carriedPerc != nil {
										retryAfterBoxes = len(carriedPerc.Boxes)
									}
									if !retryNoEffect {
										if retryPositive {
											if retryAfterBoxes == 0 && !drainAppends() && len(drainedDirectives) == 0 {
												return entryDoneOutcome(
													step+1,
													"bitmap_cropzoom_done",
													fmt.Sprintf("Clicked %q.", retryOp.Label),
												)
											}
											if retryAfterBoxes > 0 {
												continue
											}
											return handoff(
												"bitmap_cropzoom_followup",
												fmt.Sprintf(
													"bitmap 8x8 crop-zoom click (%d,%d) on %q succeeded; continuing with live voice follow-up",
													retryOp.X,
													retryOp.Y,
													retryOp.Label,
												),
											)
										}
										if retryAfterBoxes > 0 {
											continue
										}
										return handoff(
											"bitmap_cropzoom_unverified_change",
											fmt.Sprintf(
												"bitmap 8x8 crop-zoom click (%d,%d) on %q needs planner follow-up",
												retryOp.X,
												retryOp.Y,
												retryOp.Label,
											),
										)
									}
									return handoff(
										"bitmap_cropzoom_no_effect",
										fmt.Sprintf(
											"bitmap 32x20 (%d,%d) and 8x8 crop-zoom (%d,%d) clicks had no visual effect on %q",
											op.X,
											op.Y,
											retryOp.X,
											retryOp.Y,
											op.Label,
										),
									)
								}
							}
						}
					}
					return handoff(
						"bitmap_no_effect",
						fmt.Sprintf("bitmap click (%d,%d) on %q had no visual effect", op.X, op.Y, op.Label),
					)
				}
				if noEffect && isEntry && noOpStreak >= decisionHandsMaxNoOps {
					return handoff(
						"dead_click_stall",
						fmt.Sprintf("2 consecutive no-effect clicks (last: %q)", pred.PickedLabel),
					)
				}
				if !isEntry && blockRes.ActionsExecuted > 0 {
					curFrame = captureFreshPostOpFrame(preID)
					out.LatestFrame = curFrame
				}
				continue

			case jscanvas.OpScroll:
				scrollStreak++
				if pageText == "" && !fromPreCanvasOp {
					needVisualNext = true
				}
				if fromPreCanvasOp && len(perc.Boxes) == 0 && !drainAppends() {
					return entryDoneOutcome(step, "precomputed_scroll_done", "Done.")
				}
				carriedPerc = r.observeUntilChanged(ctx, cfg.Options.BrowserInspector, perc.DOMHash, perc.FocusedField)
				scrollHitEdge := !fromPreCanvasOp && blockRes.HasVisualNoChange && !blockRes.VisualChanged &&
					(carriedPerc == nil || carriedPerc.DOMHash == perc.DOMHash)
				label := firstNonEmpty(pred.Action, op.Label, "scroll")
				if scrollHitEdge {
					history = append(history, label+" (REACHED END OF PAGE)")
					scrollStreak = 2
				} else {
					history = append(history, label)
				}
				if precomputedScroll && len(activeBoxes) == 0 && !drainAppends() {
					return entryDoneOutcome(step, "precomputed_scroll_done", "Done.")
				}
				continue
			}
			break
		}

		// Branch 3 (post-JS only): need_planner, scroll_down, wait_stage, or low-conf/risky/cycled gate.
		applyTickOnly(iter, manifest, perc, tickItem)
		if isWatchStageHandoff && (cfg.AllowWatchHandoff || cfg.AllowDoneFastExit) {
			if r.hasPendingDirectives(cfg.TurnGen) {
				out.ConfirmedDone = false
				out.LastVerdictDone = true
				return finalize()
			}
			out.ConfirmedDone, out.WatchedUnresolved = true, true
			return finalize()
		}
		if pred.Action == "done" {
			if out.SummaryNote == "" {
				out.SummaryNote = postJSChokepointVerifyDoneNote
			}
			if cfg.StepDeclaredDone {
				out.RejectedPrematureDone = true
				if cfg.StepModel == FlashLiteMiddleModel {
					out.EscalateToComplex, out.EscalateReason = true, "post_js_chokepoint_uncertain_done"
				}
			}
		} else if cfg.StepDeclaredDone {
			out.RejectedPrematureDone = true
			if cfg.StepModel == FlashLiteMiddleModel {
				out.EscalateToComplex, out.EscalateReason = true, "post_js_chokepoint_premature_done"
				if out.SummaryNote == "" {
					out.SummaryNote = plannerFlashLiteVerifyIncompleteNote
				}
			} else if out.SummaryNote == "" {
				out.SummaryNote = "[POST-JS DECISION]: Previous run_js declared done, but the goal is not yet visibly complete — inspect the fresh screenshot and finish any remaining items."
			}
		}
		break
	}

	if isEntry {
		return handoff("step_limit", fmt.Sprintf("reached %d fast decision steps", decisionHandsMaxSteps))
	}
	if out.Evaluated && cfg.StepDeclaredDone && !out.ConfirmedDone && !out.OnlyNeedsVerbalReply &&
		!out.StoppedForGate &&
		!out.AskUser &&
		!out.Infeasible {
		out.RejectedPrematureDone = true
		if cfg.StepModel == FlashLiteMiddleModel {
			out.EscalateToComplex = true
			if out.EscalateReason == "" {
				out.EscalateReason = "post_js_chokepoint_premature_done"
			}
		}
	}
	return finalize()
}
