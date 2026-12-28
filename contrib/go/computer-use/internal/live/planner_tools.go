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
	"math"
	"strconv"
	"strings"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/actions"
)

// isDefiniteNonExecutionFailure reports whether a failed action definitely did
// NOT click/act (e.g. target drifted/stale/screen changed), as opposed to an
// uncertain timeout where retrying could double-click.
func isDefiniteNonExecutionFailure(res actions.Result) bool {
	if res.OK {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(res.Status)) {
	case "stale_frame", "screen_changed", "screen_unverified":
		return true
	}
	lowErr := strings.ToLower(res.Error)
	return strings.Contains(lowErr, "target moved") ||
		strings.Contains(lowErr, "drifted") ||
		strings.Contains(lowErr, "rescan needed") ||
		strings.Contains(lowErr, "screen_changed") ||
		strings.Contains(lowErr, "stale frame")
}

func formatDryRunToolText(res actions.Result, fallbackSummary string) string {
	switch res.Status {
	case "previewed", "dry_run":
		preview := strings.TrimSpace(res.Hint)
		if preview == "" {
			preview = strings.TrimSpace(fallbackSummary)
		}
		return "Previewed (dry-run): " + preview
	case "awaiting_user":
		return "Awaiting physical confirmation: " + strings.TrimSpace(fallbackSummary)
	case "blocked":
		if msg := strings.TrimSpace(res.Error); msg != "" {
			return "Blocked: " + msg
		}
		return "Blocked: " + strings.TrimSpace(fallbackSummary)
	case "denied":
		return "Denied: " + strings.TrimSpace(fallbackSummary)
	default:
		if !res.OK {
			if msg := strings.TrimSpace(res.Error); msg != "" {
				return "Action uncertain (" + msg + "); skipped duplicate click."
			}
			return "Action uncertain; skipped duplicate click."
		}
		return ""
	}
}

// buildPlannerToolsWithFullOptions builds the optional non-GUI host tool
// declarations (run_shell, view_file, recall_doc, wait_seconds,
// browser_inspect, browser_act) combined with run_js and uncomment_stage by
// applyJSActionsToToolsAndPrompt.
func buildPlannerToolsWithFullOptions(pointOnly, enableRunShell, enableBrowserInspect bool) []*genai.Tool {
	intSchema := func(desc string) *genai.Schema {
		return &genai.Schema{Type: genai.TypeInteger, Description: desc}
	}
	strSchema := func(desc string) *genai.Schema {
		return &genai.Schema{Type: genai.TypeString, Description: desc}
	}

	var decls []*genai.FunctionDeclaration
	if enableRunShell {
		const waitMaxS = 60
		decls = append(decls,
			&genai.FunctionDeclaration{
				Name:        "run_shell",
				Description: "Execute a shell command directly on the host and return {exit_code, stdout, stderr}. Use for file inspection, reading/editing closed Office/text/code/config files (openpyxl/python-docx/python-pptx/jq/gsettings), installing packages, curl/wget downloads, ffmpeg media ops, running tests, and verifying saved artifacts on disk. Do NOT use to bypass an explicit GUI-only constraint (e.g. the task says to do it within a specific image editor or code editor), and close any open office-suite window BEFORE editing its file on disk.",
				Parameters: &genai.Schema{
					Type: genai.TypeObject,
					Properties: map[string]*genai.Schema{
						"command": strSchema("shell command to execute on the host"),
						"timeout_s": intSchema(
							"optional command timeout in seconds (1..240, default 30; raise it for long builds, simulations or encodes); the whole process group is killed at the limit",
						),
						"cwd": strSchema("optional working directory path"),
					},
					Required: []string{"command"},
				},
			},
			&genai.FunctionDeclaration{
				Name:        "view_file",
				Description: "Render and visually inspect a local image (.png/.jpg/.webp), PDF page(s) (.pdf), or Office document page(s) (.docx/.pptx) directly inline at high resolution without opening GUI windows. Pass pages:[1,2,3,4] to inspect up to 4 pages in one call. Save key extracted facts with store(k, v) in run_js before moving to later pages.",
				Parameters: &genai.Schema{
					Type: genai.TypeObject,
					Properties: map[string]*genai.Schema{
						"path": strSchema("local file path to visually inspect (.png/.jpg/.webp/.pdf/.docx/.pptx)"),
						"page": intSchema(
							"optional 1-based page number for multi-page PDF/Office documents (1..500, default 1)",
						),
						"pages": {
							Type:        genai.TypeArray,
							Items:       intSchema("1-based page number"),
							Description: "optional array of up to 4 page numbers to inspect in a single call (e.g. [1,2,3,4])",
						},
					},
					Required: []string{"path"},
				},
			},
			&genai.FunctionDeclaration{
				Name:        "recall_doc",
				Description: "Recall the full archived stdout (up to 8000 chars) of an earlier run_shell command by its doc ID (e.g. 'doc#1') without re-running the command or re-reading the file.",
				Parameters: &genai.Schema{
					Type: genai.TypeObject,
					Properties: map[string]*genai.Schema{
						"id": strSchema("archived document ID returned by run_shell (e.g. 'doc#1')"),
					},
					Required: []string{"id"},
				},
			},
			&genai.FunctionDeclaration{
				Name: "wait_seconds",
				Description: fmt.Sprintf(
					"Wait passively (1..%d seconds) for an async reply, incoming email, build, or export job without clicking the desktop, then capture a fresh screenshot.",
					waitMaxS,
				),
				Parameters: &genai.Schema{
					Type: genai.TypeObject,
					Properties: map[string]*genai.Schema{
						"seconds": intSchema(fmt.Sprintf("number of seconds to wait, clamped to 1..%d", waitMaxS)),
					},
					Required: []string{"seconds"},
				},
			},
		)
	}
	if !pointOnly && enableBrowserInspect {
		decls = append(decls,
			&genai.FunctionDeclaration{
				Name:        "browser_inspect",
				Description: "Read-only inspection of the open Chrome browser via DevTools Protocol: list tabs ('tabs'), read visible rendered page text ('text'), or dump visible interactive DOM controls with exact normalized 0..1000 screen click coordinates plus visible form validation_errors ('dom', optional 'filter'). Use the returned (x, y) coordinates in run_js click(x, y) instead of blind scrolling.",
				Parameters: &genai.Schema{
					Type: genai.TypeObject,
					Properties: map[string]*genai.Schema{
						"action": strSchema("one of: 'tabs', 'text', 'dom'"),
						"tab_index": intSchema(
							"optional 0-based tab index from action='tabs' (omit or -1 for the currently visible tab)",
						),
						"filter": strSchema(
							"optional case-insensitive substring filter for action='dom' (e.g. 'submit', 'seat', 'plan')",
						),
					},
					Required: []string{"action"},
				},
			},
			&genai.FunctionDeclaration{
				Name:        "browser_act",
				Description: "Execute a fast batch of 1-20 user-equivalent DOM operations ('fill', 'click', 'select', 'press', 'wait_for', 'scroll', 'replace_text') directly on the open Chrome tab via DevTools Protocol in one ~200ms roundtrip, firing native React/DOM input/change/mouse/key events and returning the updated URL, visible text diff, interactive DOM controls, and visible form validation_errors. Prefer browser_act over 10-30 single pixel clicks on web forms, dropdowns, tables, and portals. 'replace_text' swaps the whole content of an input, textarea, contenteditable or in-page code editor (select-all + insert) and returns readback_match / readback_first_diff, since editors may auto-indent or auto-close brackets.",
				Parameters: &genai.Schema{
					Type: genai.TypeObject,
					Properties: map[string]*genai.Schema{
						"tab_index": intSchema(
							"optional 0-based tab index from browser_inspect(action='tabs') (omit or -1 for visible tab)",
						),
						"ops": {
							Type:        genai.TypeArray,
							Description: "ordered list of 1-20 DOM operations to run sequentially (stops on first error)",
							Items: &genai.Schema{
								Type: genai.TypeObject,
								Properties: map[string]*genai.Schema{
									"op": strSchema(
										"one of: 'fill', 'click', 'select', 'press', 'wait_for', 'scroll', 'replace_text'",
									),
									"selector": strSchema(
										"optional CSS selector (e.g. '#email', 'input[name=surname]', 'button[type=submit]')",
									),
									"text": strSchema(
										"optional visible label/button/placeholder/aria-label text match",
									),
									"value": strSchema(
										"text to fill, full new content for replace_text (<=64KB), option text/value to select, key to press ('Enter','Tab','Escape'), or scroll direction ('down','up')",
									),
									"nth": intSchema(
										"optional 0-based match index when multiple elements match (default 0)",
									),
									"timeout_ms": intSchema(
										"optional wait_for timeout in ms (100..8000, default 3000)",
									),
								},
								Required: []string{"op"},
							},
						},
					},
					Required: []string{"ops"},
				},
			},
		)
	}
	return []*genai.Tool{{FunctionDeclarations: decls}}
}

func (r *Planner) dispatchToolCall(
	ctx context.Context,
	name string,
	args map[string]any,
	userIntent string,
	pointOnly bool,
	turnSeq uint64,
) (map[string]any, bool, bool) {
	return r.dispatchToolCallWithMemory(ctx, name, args, userIntent, pointOnly, turnSeq, nil)
}

func (r *Planner) dispatchToolCallWithMemory(
	ctx context.Context,
	name string,
	args map[string]any,
	_ string,
	pointOnly bool,
	_ uint64,
	workingMem *turnWorkingMemory,
) (map[string]any, bool, bool) {
	if args == nil {
		args = map[string]any{}
	}
	switch name {
	case "report_infeasible":
		reason := strings.TrimSpace(argString(args, "reason"))
		if reason == "" {
			reason = "Task is infeasible."
		}
		return map[string]any{
			"ok":         true,
			"infeasible": true,
			"reason":     reason,
		}, false, false

	case "ask_user":
		question := strings.TrimSpace(argString(args, "question"))
		if question == "" {
			question = "Could you please provide the missing information needed to continue?"
		}
		return map[string]any{
			"ok":       true,
			"ask_user": true,
			"question": question,
		}, false, false

	case "wait_seconds":
		sec := 1
		if s, ok := argIntOK(args, "seconds"); ok {
			sec = s
		}
		maxSec := 60
		if sec < 1 {
			sec = 1
		} else if sec > maxSec {
			sec = maxSec
		}
		waitDur := time.Duration(sec) * time.Second
		if r.waitSecondsSleepFn != nil {
			if err := r.waitSecondsSleepFn(ctx, waitDur); err != nil {
				return map[string]any{
					"ok":       false,
					"waited_s": 0,
					"error":    err.Error(),
				}, false, false
			}
		} else {
			timer := time.NewTimer(waitDur)
			select {
			case <-ctx.Done():
				timer.Stop()
				return map[string]any{
					"ok":       false,
					"waited_s": 0,
					"error":    ctx.Err().Error(),
				}, false, false
			case <-timer.C:
			}
		}
		return map[string]any{
			"ok":       true,
			"waited_s": sec,
		}, false, false

	case "run_shell":
		return r.handleRunShellTool(ctx, args, pointOnly, workingMem)

	case "view_file":
		return r.handleViewFileTool(ctx, args, pointOnly, workingMem)

	default:
		return map[string]any{
			"ok":    false,
			"error": fmt.Sprintf("unknown tool %q — use run_js(...) for desktop GUI actions", name),
		}, false, false
	}
}

func extractStringSliceArg(args map[string]any, key string) []string {
	if args == nil {
		return nil
	}
	switch raw := args[key].(type) {
	case []string:
		out := make([]string, 0, len(raw))
		for _, s := range raw {
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(raw))
		for _, item := range raw {
			if s, ok := item.(string); ok {
				if t := strings.TrimSpace(s); t != "" {
					out = append(out, t)
				}
			}
		}
		return out
	default:
		return nil
	}
}

func argBoolTrue(args map[string]any, key string) bool {
	if args == nil {
		return false
	}
	v, ok := args[key]
	if !ok || v == nil {
		return false
	}
	switch b := v.(type) {
	case bool:
		return b
	case string:
		return strings.EqualFold(strings.TrimSpace(b), "true")
	case int:
		return b != 0
	case float64:
		return b != 0
	default:
		return false
	}
}

func argString(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}

func argInt(m map[string]any, key string) int {
	v, _ := argIntOK(m, key)
	return v
}

func argIntOK(m map[string]any, key string) (int, bool) {
	raw, exists := m[key]
	if !exists || raw == nil {
		return 0, false
	}
	return anyToInt(raw)
}

func argFloatOK(m map[string]any, key string) (float64, bool) {
	raw, exists := m[key]
	if !exists || raw == nil {
		return 0, false
	}
	switch v := raw.(type) {
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, false
		}
		return v, true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case json.Number:
		if f, err := v.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return f, true
		}
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return f, true
		}
	}
	return 0, false
}

func isSafetyGateStatus(status, errMsg, hint string) bool {
	if status == "awaiting_user" {
		return true
	}
	if status != "blocked" {
		return false
	}
	// Recoverable dedupe/no-effect blocks should feed back to the model so it can
	// adjust coordinates instead of aborting the turn as "Confirmation required".
	combined := strings.ToLower(errMsg + " " + hint)
	return !strings.Contains(combined, "repeated no-effect")
}

func anyToInt(raw any) (int, bool) {
	switch v := raw.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, false
		}
		if v < 0 {
			return int(v - 0.5), true
		}
		return int(v + 0.5), true
	case json.Number:
		if f, err := v.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			if f < 0 {
				return int(f - 0.5), true
			}
			return int(f + 0.5), true
		}
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			if f < 0 {
				return int(f - 0.5), true
			}
			return int(f + 0.5), true
		}
	}
	return 0, false
}
