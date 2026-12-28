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
	"strings"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
)

func (r *Planner) handleRunShellTool(
	ctx context.Context,
	args map[string]any,
	pointOnly bool,
	workingMem *turnWorkingMemory,
) (map[string]any, bool, bool) {
	if pointOnly {
		return map[string]any{
			"ok":     false,
			"status": "point_only_turn",
			"error":  "user asked only to point/highlight; use draw() instead of running shell commands",
		}, false, false
	}
	if r.cfg.Executor == nil {
		return map[string]any{"ok": false, "error": "action executor not configured"}, false, false
	}
	command := argString(args, "command")
	if strings.TrimSpace(command) == "" {
		return map[string]any{"ok": false, "error": "run_shell requires non-empty command"}, false, false
	}
	rawArgs, err := json.Marshal(args)
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, false, false
	}
	var capturedOut map[string]any
	ht := &jscanvas.HostTools{
		AllowShell: true,
		OnArchiveDoc: func(cmd, stdout string) string {
			if workingMem == nil {
				return ""
			}
			return workingMem.ArchiveDoc(cmd, stdout)
		},
		OnShellResult: func(cmd string, out map[string]any, ok bool, _ int, latMs float64) {
			capturedOut = out
			if r.cfg.SessionContext != nil {
				r.cfg.SessionContext.RecordAction(ContextAction{
					Kind:      string(protocol.ActionRunShell),
					Summary:   summarizePlannerAction(protocol.ActionRunShell, map[string]any{"command": cmd}, ""),
					OK:        ok,
					Status:    argString(out, "status"),
					Error:     argString(out, "error"),
					Source:    "fast_hands",
					LatencyMs: latMs,
				})
			}
		},
	}
	timeoutS := 30
	if ts, ok := argIntOK(args, "timeout_s"); ok && ts > 0 {
		timeoutS = min(ts, protocol.MaxRunShellTimeoutS)
	}
	res, runErr := r.JSCanvas().RunOneShot(ctx, jscanvas.BlockSpec{
		Producer:  jscanvas.ProducerPlanner,
		Title:     "run_shell",
		Code:      fmt.Sprintf("return await runShell(%s);", string(rawArgs)),
		Timeout:   time.Duration(timeoutS+protocol.RunShellAckGraceS+2) * time.Second,
		DryRun:    r.cfg.Executor.IsDryRunContext(ctx),
		PointOnly: pointOnly,
		HostTools: ht,
	})
	gated := res.Blocked || isSafetyGateStatus(string(res.Status), res.Error, "")
	if capturedOut != nil {
		return capturedOut, false, gated
	}
	if m, ok := res.Result.(map[string]any); ok && m != nil {
		return m, false, gated
	}
	errMsg := res.Error
	if errMsg == "" && runErr != nil {
		errMsg = runErr.Error()
	}
	out := map[string]any{
		"ok":     res.OK,
		"status": string(res.Status),
		"error":  errMsg,
	}
	if res.LastActionResult != nil && res.LastActionResult.Status != "" {
		out["status"] = res.LastActionResult.Status
	}
	return out, false, gated
}

func (r *Planner) handleViewFileTool(
	ctx context.Context,
	args map[string]any,
	pointOnly bool,
	workingMem *turnWorkingMemory,
) (map[string]any, bool, bool) {
	if pointOnly {
		return map[string]any{
			"ok":     false,
			"status": "point_only_turn",
			"error":  "user asked only to point/highlight; use draw() instead of inspecting files",
		}, false, false
	}
	if r.cfg.Executor == nil {
		return map[string]any{"ok": false, "error": "action executor not configured"}, false, false
	}
	filePath := strings.TrimSpace(argString(args, "path"))
	if filePath == "" {
		return map[string]any{"ok": false, "error": "view_file requires non-empty path"}, false, false
	}
	rawArgs, err := json.Marshal(args)
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, false, false
	}
	ht := &jscanvas.HostTools{
		AllowShell: true,
		HasViewedPage: func(path string, page int) bool {
			return workingMem != nil && workingMem.HasViewedFilePage(path, page)
		},
		MarkViewedPage: func(path string, page int) {
			if workingMem != nil {
				workingMem.MarkViewedFilePage(path, page)
			}
		},
		OnInlineImage: func(img jscanvas.InlineImage) {
			if workingMem != nil {
				workingMem.AddPendingInlineImage(inlineImageAttachment{
					Path:     img.Path,
					Page:     img.Page,
					MIMEType: img.MIMEType,
					Data:     img.Data,
				})
			}
		},
		OnViewFileDone: func(path string, page int, res actions.Result, latMs float64) {
			if r.cfg.SessionContext != nil {
				r.cfg.SessionContext.RecordAction(ContextAction{
					Kind: string(protocol.ActionViewFile),
					Summary: summarizePlannerAction(
						protocol.ActionViewFile,
						map[string]any{"path": path, "page": page},
						"",
					),
					OK:        res.OK,
					Status:    res.Status,
					Error:     res.Error,
					Source:    "fast_hands",
					LatencyMs: latMs,
				})
			}
		},
	}
	res, runErr := r.JSCanvas().RunOneShot(ctx, jscanvas.BlockSpec{
		Producer:  jscanvas.ProducerPlanner,
		Title:     "view_file",
		Code:      fmt.Sprintf("return await viewFile(%s);", string(rawArgs)),
		Timeout:   45 * time.Second,
		DryRun:    r.cfg.Executor.IsDryRunContext(ctx),
		PointOnly: pointOnly,
		HostTools: ht,
	})
	gated := res.Blocked || isSafetyGateStatus(string(res.Status), res.Error, "")
	if m, ok := res.Result.(map[string]any); ok && m != nil {
		return m, false, gated
	}
	errMsg := res.Error
	if errMsg == "" && runErr != nil {
		errMsg = runErr.Error()
	}
	out := map[string]any{
		"ok":     res.OK,
		"path":   filePath,
		"status": string(res.Status),
		"error":  errMsg,
	}
	return out, false, gated
}

func truncateShellOutput(s string, maxChars int) string {
	return jscanvas.TruncateShellOutput(s, maxChars)
}
