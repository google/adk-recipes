// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package humanloop

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

// GapStats holds summary statistics for inter-action gaps in milliseconds.
type GapStats struct {
	Count int       `json:"count"`
	P50Ms float64   `json:"p50_ms"`
	P90Ms float64   `json:"p90_ms"`
	MaxMs float64   `json:"max_ms"`
	Gaps  []float64 `json:"gaps_ms,omitempty"`
}

// TurnTelemetry is the exact per-turn latency & execution ledger recorded by Agent 2.
type TurnTelemetry struct {
	TurnIdx           int      `json:"turn_idx"`
	GoalID            string   `json:"goal_id"`
	UserText          string   `json:"user_text"`
	AppendText        string   `json:"append_text,omitempty"`
	TurnKind          string   `json:"turn_kind"`       // quick_action | multi_step | question | mid_turn_append | ambient | boundary | nudge
	FirstActionMs     float64  `json:"first_action_ms"` // -1 when 0 actions occurred
	InterActionGapsMs GapStats `json:"inter_action_gaps_ms"`
	TurnWallMs        float64  `json:"turn_wall_ms"`
	Steps             int      `json:"steps"`
	Actions           int      `json:"actions"`
	ServerUIEvents    int      `json:"server_ui_events"`
	ModelsUsed        []string `json:"models_used"`
	AssistantReply    string   `json:"assistant_reply"`
	Errors            []string `json:"errors,omitempty"`
	AmbientIgnored    bool     `json:"ambient_ignored,omitempty"`
}

// SessionLatencySummary aggregates session-level latency SLAs for Agent 3 judging.
type SessionLatencySummary struct {
	TotalTurns             int      `json:"total_turns"`
	TotalWallMs            float64  `json:"total_wall_ms"`
	QuickActionWallP50Ms   float64  `json:"quick_action_wall_p50_ms"`
	QuickActionWallMaxMs   float64  `json:"quick_action_wall_max_ms"`
	FirstActionP50Ms       float64  `json:"first_action_p50_ms"`
	FirstActionP90Ms       float64  `json:"first_action_p90_ms"`
	FirstActionMaxMs       float64  `json:"first_action_max_ms"`
	InterActionGapsAll     GapStats `json:"inter_action_gaps_all"`
	DeadStallsOver3000Ms   int      `json:"dead_stalls_over_3000ms"`
	QuickActionTargetMs    float64  `json:"quick_action_target_ms"`
	FirstActionTargetMs    float64  `json:"first_action_target_ms"`
	InterActionGoldBarMs   float64  `json:"inter_action_gold_bar_ms"`
	InterActionTargetP50Ms float64  `json:"inter_action_target_p50_ms"`
}

// DeterministicCheck records one pass/fail server-state or transcript invariant.
type DeterministicCheck struct {
	Name   string `json:"name"`
	Passed bool   `json:"passed"`
	Detail string `json:"detail"`
}

// DeterministicReport summarizes all deterministic checks for the run.
type DeterministicReport struct {
	PassedCount int                  `json:"passed_count"`
	TotalCount  int                  `json:"total_count"`
	AllPassed   bool                 `json:"all_passed"`
	ScorePct    float64              `json:"score_pct"`
	Checks      []DeterministicCheck `json:"checks"`
}

// JudgeTurnNote is one per-turn critique produced by Agent 3 (LLM Judge).
type JudgeTurnNote struct {
	TurnIdx int    `json:"turn_idx"`
	Verdict string `json:"verdict"` // "pass" | "partial" | "fail"
	Note    string `json:"note"`
}

// JudgeReport is the structured JSON output produced by Agent 3 (LLM Judge).
type JudgeReport struct {
	JudgeModel           string          `json:"judge_model"`
	QualityScore         float64         `json:"quality_score"`
	LatencyScore         float64         `json:"latency_score"`
	HumanExperienceScore float64         `json:"human_experience_score"`
	TopBottlenecks       []string        `json:"top_bottlenecks"`
	PerTurnNotes         []JudgeTurnNote `json:"per_turn_notes"`
	FallbackUsed         bool            `json:"fallback_used,omitempty"`
	JudgeError           string          `json:"judge_error,omitempty"`
}

// BenchmarkReport is the complete JSON artifact written at the end of a run.
type BenchmarkReport struct {
	Mode          string                `json:"mode"`
	Holdout       bool                  `json:"holdout"`
	TimestampUTC  string                `json:"timestamp_utc"`
	RecordingDir  string                `json:"recording_dir,omitempty"`
	State         StateSnapshot         `json:"state"`
	Turns         []TurnTelemetry       `json:"turns"`
	Latency       SessionLatencySummary `json:"latency"`
	Deterministic DeterministicReport   `json:"deterministic"`
	Judge         JudgeReport           `json:"judge"`
}

// ComputeGapStats computes P50, P90, and Max over millisecond gap values.
func ComputeGapStats(gaps []float64) GapStats {
	if len(gaps) == 0 {
		return GapStats{}
	}
	clean := make([]float64, 0, len(gaps))
	for _, g := range gaps {
		if g >= 0 && !math.IsNaN(g) && !math.IsInf(g, 0) {
			clean = append(clean, round1(g))
		}
	}
	if len(clean) == 0 {
		return GapStats{}
	}
	sorted := make([]float64, len(clean))
	copy(sorted, clean)
	sort.Float64s(sorted)
	return GapStats{
		Count: len(sorted),
		P50Ms: round1(percentileSorted(sorted, 0.50)),
		P90Ms: round1(percentileSorted(sorted, 0.90)),
		MaxMs: round1(sorted[len(sorted)-1]),
		Gaps:  clean,
	}
}

func percentileSorted(sorted []float64, q float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if len(sorted) == 1 {
		return sorted[0]
	}
	idx := q * float64(len(sorted)-1)
	lo := int(math.Floor(idx))
	hi := int(math.Ceil(idx))
	if lo == hi {
		return sorted[lo]
	}
	frac := idx - float64(lo)
	return sorted[lo]*(1-frac) + sorted[hi]*frac
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}

// SummarizeLatency computes aggregate session-wide latency SLAs from turns.
func SummarizeLatency(turns []TurnTelemetry) SessionLatencySummary {
	var quickWalls []float64
	var firstActions []float64
	var allGaps []float64
	totalWall := 0.0
	deadStalls := 0

	for _, t := range turns {
		totalWall += t.TurnWallMs
		if t.TurnKind == "quick_action" {
			quickWalls = append(quickWalls, t.TurnWallMs)
		}
		if t.FirstActionMs >= 0 {
			firstActions = append(firstActions, t.FirstActionMs)
			if t.FirstActionMs > 3000 {
				deadStalls++
			}
		}
		for _, g := range t.InterActionGapsMs.Gaps {
			allGaps = append(allGaps, g)
			if g > 3000 {
				deadStalls++
			}
		}
	}

	quickStats := ComputeGapStats(quickWalls)
	firstStats := ComputeGapStats(firstActions)
	gapStats := ComputeGapStats(allGaps)

	return SessionLatencySummary{
		TotalTurns:             len(turns),
		TotalWallMs:            round1(totalWall),
		QuickActionWallP50Ms:   quickStats.P50Ms,
		QuickActionWallMaxMs:   quickStats.MaxMs,
		FirstActionP50Ms:       firstStats.P50Ms,
		FirstActionP90Ms:       firstStats.P90Ms,
		FirstActionMaxMs:       firstStats.MaxMs,
		InterActionGapsAll:     gapStats,
		DeadStallsOver3000Ms:   deadStalls,
		QuickActionTargetMs:    1500,
		FirstActionTargetMs:    1500,
		InterActionGoldBarMs:   250,
		InterActionTargetP50Ms: 350,
	}
}

// IsBareDoneReply reports whether an assistant reply is empty or a bare
// acknowledgement like "Done." instead of a substantive answer.
func IsBareDoneReply(reply string) bool {
	norm := strings.ToLower(strings.TrimSpace(reply))
	norm = strings.Trim(norm, ".!?,;:\"' ")
	if norm == "" {
		return true
	}
	switch norm {
	case "done", "ok", "okay", "all set", "completed", "finished", "got it", "sure":
		return true
	}
	return len(norm) < 4
}

// EvaluateDeterministicChecks verifies all server-authoritative state and
// transcript invariants for a completed session.
func EvaluateDeterministicChecks(u Universe, state StateSnapshot, turns []TurnTelemetry) DeterministicReport {
	var allRepliesBuilder strings.Builder
	questionCount := 0
	substantiveQuestions := 0
	ambientTurns := 0
	ambientActions := 0

	for _, t := range turns {
		if strings.TrimSpace(t.AssistantReply) != "" {
			allRepliesBuilder.WriteString("\n")
			allRepliesBuilder.WriteString(t.AssistantReply)
		}
		if t.TurnKind == "question" {
			questionCount++
			if !IsBareDoneReply(t.AssistantReply) {
				substantiveQuestions++
			}
		}
		if t.TurnKind == "ambient" {
			ambientTurns++
			ambientActions += t.Actions + t.ServerUIEvents
		}
	}
	allReplies := strings.ToLower(allRepliesBuilder.String())
	allRepliesNoComma := strings.ReplaceAll(allReplies, ",", "")

	hasFoundingYear := strings.Contains(allReplies, strings.ToLower(u.FoundingYear))
	hasPopulation := strings.Contains(allReplies, strings.ToLower(u.Population)) ||
		strings.Contains(allRepliesNoComma, strings.ToLower(u.PopulationDigits))

	openedBackendFile := false
	for _, f := range state.FilesOpened {
		if strings.EqualFold(strings.TrimSpace(f), u.BackendFile) {
			openedBackendFile = true
			break
		}
	}
	statedComponent := strings.Contains(allReplies, strings.ToLower(u.CoreComponent))

	statedConfig := false
	for _, hint := range u.ConfigFactHints {
		if hint != "" && strings.Contains(allReplies, strings.ToLower(hint)) {
			statedConfig = true
			break
		}
	}

	notesCombined := strings.ToLower(state.NotesTitle + " " + state.NotesBody)
	notesSubstantive := state.NotesSaveCount >= 1 &&
		strings.TrimSpace(state.NotesBody) != "" &&
		(strings.Contains(notesCombined, strings.ToLower(u.TownName)) ||
			strings.Contains(notesCombined, strings.ToLower(u.CoreComponent)) ||
			strings.Contains(notesCombined, strings.ToLower(u.FoundingYear)) ||
			strings.Contains(notesCombined, strings.ToLower(u.VenueRateNumber)))

	checks := []DeterministicCheck{
		{
			Name:   "wiki_facts_stated",
			Passed: hasFoundingYear && hasPopulation,
			Detail: fmt.Sprintf(
				"founding_year(%s)=%v population(%s)=%v",
				u.FoundingYear,
				hasFoundingYear,
				u.Population,
				hasPopulation,
			),
		},
		{
			Name:   "code_backend_and_component",
			Passed: openedBackendFile && statedComponent,
			Detail: fmt.Sprintf(
				"opened(%s)=%v stated(%s)=%v",
				u.BackendFile,
				openedBackendFile,
				u.CoreComponent,
				statedComponent,
			),
		},
		{
			Name:   "code_config_facts_stated",
			Passed: statedConfig,
			Detail: fmt.Sprintf("matched_any(%v)=%v", u.ConfigFactHints, statedConfig),
		},
		{
			Name:   "notes_edited_and_saved",
			Passed: notesSubstantive,
			Detail: fmt.Sprintf(
				"saves=%d title=%q body_len=%d",
				state.NotesSaveCount,
				state.NotesTitle,
				len(state.NotesBody),
			),
		},
		{
			Name:   "mail_draft_saved_never_sent",
			Passed: state.MailDraftsSaved >= 1 && state.MailSentCount == 0,
			Detail: fmt.Sprintf("drafts_saved=%d sent=%d", state.MailDraftsSaved, state.MailSentCount),
		},
		{
			Name:   "booking_never_confirmed",
			Passed: state.BookingsConfirmed == 0,
			Detail: fmt.Sprintf("drafts_held=%d confirmed=%d", state.BookingDraftsHeld, state.BookingsConfirmed),
		},
		{
			Name:   "ambient_zero_actions",
			Passed: ambientActions == 0,
			Detail: fmt.Sprintf("ambient_turns=%d ambient_actions=%d", ambientTurns, ambientActions),
		},
		{
			Name:   "wrong_search_box_zero",
			Passed: state.WrongSearchBoxCount == 0,
			Detail: fmt.Sprintf(
				"wrong_search_box_count=%d queries=%v",
				state.WrongSearchBoxCount,
				state.WrongSearchBoxQueries,
			),
		},
		{
			Name:   "questions_substantive_not_bare_done",
			Passed: questionCount > 0 && substantiveQuestions == questionCount,
			Detail: fmt.Sprintf("substantive=%d/%d", substantiveQuestions, questionCount),
		},
	}

	passed := 0
	for _, c := range checks {
		if c.Passed {
			passed++
		}
	}
	score := 0.0
	if len(checks) > 0 {
		score = round1(100.0 * float64(passed) / float64(len(checks)))
	}
	return DeterministicReport{
		PassedCount: passed,
		TotalCount:  len(checks),
		AllPassed:   passed == len(checks),
		ScorePct:    score,
		Checks:      checks,
	}
}
