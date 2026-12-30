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

package jscanvas

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
)

// InlineImage is a decoded image attachment returned by viewFile().
type InlineImage struct {
	Path     string
	Page     int
	MIMEType string
	Data     []byte
}

// HostTools configures opt-in per-block callbacks for non-GUI Screen-JS
// globals (runShell, viewFile, recallDoc, waitSeconds, browserInspect,
// browserAct). Unset flags and nil callbacks fail closed.
type HostTools struct {
	AllowShell     bool
	AllowBrowser   bool
	HasViewedPage  func(path string, page int) bool
	MarkViewedPage func(path string, page int)
	OnInlineImage  func(img InlineImage)
	OnArchiveDoc   func(command, stdout string) string
	OnShellResult  func(command string, out map[string]any, ok bool, exitCode int, latMs float64)
	OnViewFileDone func(path string, page int, res actions.Result, latMs float64)
	RecallDoc      func(docID string) map[string]any
	WaitSeconds    func(ctx context.Context, d time.Duration) error
	BrowserInspect func(ctx context.Context, args map[string]any) map[string]any
	BrowserAct     func(ctx context.Context, args map[string]any) (map[string]any, bool)
}

// ActionCmdOverrides carries single-action metadata for typed Canvas fastpath
// invocations (RunAction) without bypassing safety, dry-run, or mutation holds.
type ActionCmdOverrides struct {
	FrameID          int64
	SkipVisualVerify bool
	SkipDedupe       bool
	DialogText       string
	Layer            string
	TargetLabel      string
	SkipPreAction    bool
}

// TruncateShellOutput truncates s to at most maxChars runes, appending a marker.
func TruncateShellOutput(s string, maxChars int) string {
	if maxChars <= 0 || len(s) <= maxChars {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxChars {
		return s
	}
	const suffix = "\n...[truncated]"
	keep := maxChars - len([]rune(suffix))
	if keep < 0 {
		keep = 0
	}
	return string(runes[:keep]) + suffix
}

// ShouldAppendLibreOfficeHint reports whether a shell command writes an Office
// document directly on disk without managing a running LibreOffice process.
func ShouldAppendLibreOfficeHint(command string) bool {
	low := strings.ToLower(command)
	hasOfficeExt := false
	for _, ext := range []string{".docx", ".xlsx", ".pptx", ".ods"} {
		if strings.Contains(low, ext) {
			hasOfficeExt = true
			break
		}
	}
	if !hasOfficeExt {
		return false
	}
	for _, guard := range []string{"soffice", "libreoffice", "pkill", "wmctrl"} {
		if strings.Contains(low, guard) {
			return false
		}
	}
	for _, writeSig := range []string{
		".save(", "save_data(", "to_excel(", "xlsxwriter",
		"write_bytes(", "write_text(", ".write(",
		"shutil.copy", "shutil.move", "os.replace(", "os.rename(",
		">>", "> /", "> ~", "> .", "tee ", "cp ", "mv ", "zip ", "pandoc",
		"\"w\"", "'w'", "\"wb\"", "'wb'", "\"w+\"", "'w+'",
		"sed -i", "curl ", "wget ",
	} {
		if strings.Contains(low, writeSig) {
			return true
		}
	}
	return false
}

// CheckBroadPkillCommand rejects short/broad `pkill -f <pat>` patterns (e.g.
// `pkill -f et`) that match unrelated system/desktop/host processes by substring.
func CheckBroadPkillCommand(cmd string) string {
	for _, seg := range strings.FieldsFunc(cmd, func(r rune) bool {
		return r == ';' || r == '&' || r == '|' || r == '\n'
	}) {
		fields := strings.Fields(seg)
		for i := 0; i < len(fields); i++ {
			tok := fields[i]
			if tok != "pkill" && !strings.HasSuffix(tok, "/pkill") {
				continue
			}
			hasFullMatch := false
			pattern := ""
			for j := i + 1; j < len(fields); j++ {
				arg := fields[j]
				if arg == "--" {
					if j+1 < len(fields) {
						pattern = strings.Trim(fields[j+1], `"'`)
					}
					break
				}
				if strings.HasPrefix(arg, "-") {
					if strings.Contains(arg, "f") {
						hasFullMatch = true
					}
					continue
				}
				pattern = strings.Trim(arg, `"'`)
				break
			}
			if hasFullMatch && len(pattern) > 0 && len(pattern) <= 3 {
				return fmt.Sprintf(
					"Refused broad 'pkill -f %s' (<=3 chars matches system/desktop processes by substring); use exact process name 'pkill -x %s' or 'killall %s' instead.",
					pattern,
					pattern,
					pattern,
				)
			}
		}
	}
	return ""
}

func (c *Canvas) execRunShellRPC(
	ctx context.Context,
	args map[string]any,
	ht *HostTools,
) (map[string]any, actions.Result, bool, error) {
	if c.cfg.Executor == nil {
		return nil, actions.Result{}, false, errors.New("action executor not configured")
	}
	command := strArg(args, "command")
	if strings.TrimSpace(command) == "" {
		return map[string]any{"ok": false, "error": "runShell requires non-empty command"}, actions.Result{}, false, nil
	}
	if reason := CheckBroadPkillCommand(command); reason != "" {
		// Recoverable refusal: return structured error to JS without tripping the
		// Canvas terminal safety halt so the model can switch to pkill -x / killall.
		return map[string]any{"ok": false, "status": "refused", "error": reason}, actions.Result{}, false, nil
	}
	timeoutS := 30
	if ts, ok := intArgOK(args, "timeout_s"); ok {
		timeoutS = ts
	}
	if timeoutS < 1 {
		timeoutS = 1
	} else if timeoutS > protocol.MaxRunShellTimeoutS {
		timeoutS = protocol.MaxRunShellTimeoutS
	}
	cwd := strings.TrimSpace(strArg(args, "cwd"))
	actionArgs := map[string]any{
		"command":   command,
		"timeout_s": timeoutS,
	}
	if cwd != "" {
		actionArgs["cwd"] = cwd
	}
	var frameID int64
	if c.cfg.FrameSnapshot != nil {
		frameID = c.cfg.FrameSnapshot().FrameID
	}
	deadline := time.Duration(timeoutS+protocol.RunShellAckGraceS) * time.Second
	actStart := time.Now()
	cmd := protocol.ActionCommand{
		Kind:             protocol.ActionRunShell,
		FrameID:          frameID,
		Args:             actionArgs,
		SkipVisualVerify: true,
		SkipDedupe:       true,
		DeadlineMs:       time.Now().Add(deadline).UnixMilli(),
		TTLMs:            deadline.Milliseconds(),
	}
	res := c.cfg.Executor.Execute(ctx, cmd)
	actLatMs := float64(time.Since(actStart).Microseconds()) / 1000.0
	var (
		stdout   string
		stderr   string
		exitCode int
		timedOut bool
	)
	if res.Ack != nil {
		stdout = res.Ack.Stdout
		stderr = res.Ack.Stderr
		exitCode = res.Ack.ExitCode
		timedOut = res.Ack.TimedOut
	}
	const stdoutCap = 6000
	const stderrCap = 3000
	out := map[string]any{
		"ok":        res.OK,
		"exit_code": exitCode,
		"stdout":    TruncateShellOutput(stdout, stdoutCap),
		"stderr":    TruncateShellOutput(stderr, stderrCap),
		"timed_out": timedOut,
	}
	if ht != nil && ht.OnArchiveDoc != nil && len(stdout) > 500 {
		if docID := ht.OnArchiveDoc(command, stdout); docID != "" {
			out["doc_id"] = docID
		}
	}
	if (!res.OK && res.Status != "") || res.Status == "previewed" || res.Status == "dry_run" {
		out["status"] = res.Status
	}
	if res.Error != "" {
		out["error"] = res.Error
	}
	if ShouldAppendLibreOfficeHint(command) {
		out["note"] = "If LibreOffice currently has this file open, close it cleanly before disk edits (or reopen detached with --norestore >/dev/null 2>&1 </dev/null &) so Ctrl+S doesn't overwrite your changes."
	}
	if timedOut {
		out["note"] = fmt.Sprintf(
			"command exceeded its %ds limit (max %ds per call) and was killed; split the work or process in smaller chunks.",
			timeoutS,
			protocol.MaxRunShellTimeoutS,
		)
	}
	if res.Status == "previewed" || res.Status == "dry_run" {
		out["text"] = fmt.Sprintf(
			"Dry-run preview only: run_shell %q (not executed).",
			TruncateShellOutput(command, 80),
		)
	}
	if ht != nil && ht.OnShellResult != nil {
		ht.OnShellResult(command, out, res.OK, exitCode, actLatMs)
	}
	rich := len(stdout) > 1500
	return out, res, rich, nil
}

func (c *Canvas) execViewFileRPC(
	ctx context.Context,
	args map[string]any,
	ht *HostTools,
) (map[string]any, actions.Result, error) {
	if c.cfg.Executor == nil {
		return nil, actions.Result{}, errors.New("action executor not configured")
	}
	filePath := strings.TrimSpace(strArg(args, "path"))
	if filePath == "" {
		return map[string]any{"ok": false, "error": "viewFile requires non-empty path"}, actions.Result{}, nil
	}
	var reqPages []int
	if rawPages, ok := args["pages"].([]any); ok && len(rawPages) > 0 {
		seenP := map[int]bool{}
		for _, rp := range rawPages {
			if p, okP := intFromAny(rp); okP {
				if p < 1 {
					p = 1
				} else if p > 500 {
					p = 500
				}
				if !seenP[p] {
					seenP[p] = true
					reqPages = append(reqPages, p)
					if len(reqPages) >= 4 {
						break
					}
				}
			}
		}
	}
	var frameID int64
	if c.cfg.FrameSnapshot != nil {
		frameID = c.cfg.FrameSnapshot().FrameID
	}
	const maxViewFileImageBytes = 4 * 1024 * 1024
	const viewFileDeadline = 35 * time.Second

	if len(reqPages) > 1 {
		maxDim := 1280
		if md, ok := intArgOK(args, "max_dim"); ok {
			maxDim = md
		}
		if maxDim < 512 {
			maxDim = 512
		} else if maxDim > 1600 {
			maxDim = 1600
		}
		attachedPages := make([]int, 0, len(reqPages))
		cachedPages := make([]int, 0, len(reqPages))
		errPages := make([]string, 0)
		var lastRes actions.Result
		for _, pg := range reqPages {
			if c.isPrivacyPaused() {
				return nil, actions.Result{}, &rpcError{
					msg:       "privacy_paused: view_file disabled while privacy is paused",
					status:    "privacy_paused",
					retryable: false,
				}
			}
			if ht != nil && ht.HasViewedPage != nil && ht.HasViewedPage(filePath, pg) {
				cachedPages = append(cachedPages, pg)
				continue
			}
			tPage := time.Now()
			res := c.cfg.Executor.Execute(ctx, protocol.ActionCommand{
				Kind:             protocol.ActionViewFile,
				FrameID:          frameID,
				Args:             map[string]any{"path": filePath, "page": pg, "max_dim": maxDim},
				SkipVisualVerify: true,
				SkipDedupe:       true,
				DeadlineMs:       time.Now().Add(viewFileDeadline).UnixMilli(),
				TTLMs:            viewFileDeadline.Milliseconds(),
			})
			lastRes = res
			if ht != nil && ht.OnViewFileDone != nil {
				ht.OnViewFileDone(filePath, pg, res, float64(time.Since(tPage).Microseconds())/1000.0)
			}
			if res.Status == "blocked" || res.Status == "denied" || res.Status == "awaiting_user" {
				return map[string]any{
					"ok":     false,
					"status": res.Status,
					"error":  res.Error,
					"path":   filePath,
					"page":   pg,
				}, res, nil
			}
			if !res.OK || res.Ack == nil || strings.TrimSpace(res.Ack.ImageB64) == "" {
				errPages = append(errPages, fmt.Sprintf("p%d:%s", pg, res.Error))
				continue
			}
			imgBytes, mime, decErr := decodeViewFileImage(res.Ack.ImageB64, res.Ack.ImageMime, maxViewFileImageBytes)
			if decErr != nil {
				errPages = append(errPages, fmt.Sprintf("p%d:decode_err", pg))
				continue
			}
			if ht != nil && ht.OnInlineImage != nil {
				ht.OnInlineImage(InlineImage{Path: filePath, Page: pg, MIMEType: mime, Data: imgBytes})
			}
			if ht != nil && ht.MarkViewedPage != nil {
				ht.MarkViewedPage(filePath, pg)
			}
			attachedPages = append(attachedPages, pg)
		}
		out := map[string]any{
			"ok":             len(attachedPages) > 0 || len(cachedPages) > 0,
			"path":           filePath,
			"attached":       len(attachedPages) > 0,
			"attached_pages": attachedPages,
			"cached_pages":   cachedPages,
		}
		if len(errPages) > 0 {
			out["page_errors"] = errPages
		}
		return out, lastRes, nil
	}

	page := 1
	if len(reqPages) == 1 {
		page = reqPages[0]
	} else if p, ok := intArgOK(args, "page"); ok {
		page = p
	}
	if page < 1 {
		page = 1
	} else if page > 500 {
		page = 500
	}
	if ht != nil && ht.HasViewedPage != nil && ht.HasViewedPage(filePath, page) {
		return map[string]any{
			"ok":     true,
			"cached": true,
			"path":   filePath,
			"page":   page,
			"note":   "Already viewed this exact file/page earlier — inspect your notes or view a different page instead of re-rendering.",
		}, actions.Result{OK: true, Status: "ok"}, nil
	}
	maxDim := 1440
	if md, ok := intArgOK(args, "max_dim"); ok {
		maxDim = md
	}
	if maxDim < 512 {
		maxDim = 512
	} else if maxDim > 2048 {
		maxDim = 2048
	}
	actStart := time.Now()
	res := c.cfg.Executor.Execute(ctx, protocol.ActionCommand{
		Kind:             protocol.ActionViewFile,
		FrameID:          frameID,
		Args:             map[string]any{"path": filePath, "page": page, "max_dim": maxDim},
		SkipVisualVerify: true,
		SkipDedupe:       true,
		DeadlineMs:       time.Now().Add(viewFileDeadline).UnixMilli(),
		TTLMs:            viewFileDeadline.Milliseconds(),
	})
	actLatMs := float64(time.Since(actStart).Microseconds()) / 1000.0
	if ht != nil && ht.OnViewFileDone != nil {
		ht.OnViewFileDone(filePath, page, res, actLatMs)
	}
	out := map[string]any{
		"ok":   res.OK,
		"path": filePath,
		"page": page,
	}
	if res.OK && res.Ack != nil && strings.TrimSpace(res.Ack.ImageB64) != "" {
		imgBytes, mime, decErr := decodeViewFileImage(res.Ack.ImageB64, res.Ack.ImageMime, maxViewFileImageBytes)
		if decErr != nil {
			out["ok"] = false
			out["error"] = decErr.Error()
		} else {
			if ht != nil && ht.OnInlineImage != nil {
				ht.OnInlineImage(InlineImage{Path: filePath, Page: page, MIMEType: mime, Data: imgBytes})
			}
			if ht != nil && ht.MarkViewedPage != nil {
				ht.MarkViewedPage(filePath, page)
			}
			out["attached"] = true
			out["mime"] = mime
			out["bytes"] = len(imgBytes)
		}
	}
	if !res.OK && res.Status != "" {
		out["status"] = res.Status
	}
	if res.Error != "" {
		out["error"] = res.Error
	}
	if res.Status == "previewed" || res.Status == "dry_run" {
		out["text"] = fmt.Sprintf("Dry-run preview only: view_file %q page=%d (not executed).", filePath, page)
	}
	return out, res, nil
}

func decodeViewFileImage(rawB64, rawMime string, maxBytes int) ([]byte, string, error) {
	rawB64 = strings.TrimSpace(rawB64)
	if len(rawB64) > base64.StdEncoding.EncodedLen(maxBytes)+16 {
		return nil, "", errors.New("view_file image exceeds 4 MB limit")
	}
	imgBytes, err := base64.StdEncoding.DecodeString(rawB64)
	if err != nil {
		imgBytes, err = base64.RawStdEncoding.DecodeString(rawB64)
	}
	if err != nil {
		return nil, "", fmt.Errorf("view_file failed to decode image_b64: %v", err)
	}
	if len(imgBytes) == 0 {
		return nil, "", errors.New("view_file returned empty image payload")
	}
	if len(imgBytes) > maxBytes {
		return nil, "", fmt.Errorf("view_file image exceeds 4 MB limit (%d bytes)", len(imgBytes))
	}
	mime := strings.TrimSpace(rawMime)
	if !strings.HasPrefix(strings.ToLower(mime), "image/") {
		mime = "image/jpeg"
	}
	return imgBytes, mime, nil
}

func intFromAny(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	default:
		return 0, false
	}
}
