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
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
)

// ActionExecOpts configures a typed single-action Canvas execution (RunAction).
type ActionExecOpts struct {
	Producer      Producer
	Title         string
	Timeout       time.Duration
	DryRun        bool
	PointOnly     bool
	CommitGate    CommitWaiter
	SkipPreAction bool
	Goal          string
	EpisodeID     string
}

func jsLiteral(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// CompileActionToJS compiles a typed protocol.ActionCommand into a single
// Screen-JS statement using JSON-encoded literals so arbitrary strings cannot
// break out of JS syntax.
func CompileActionToJS(cmd protocol.ActionCommand) (string, error) {
	args := cmd.Args
	switch cmd.Kind {
	case protocol.ActionClick,
		protocol.ActionDoubleClick,
		protocol.ActionTripleClick,
		protocol.ActionRightClick,
		protocol.ActionHover,
		protocol.ActionMove:
		fn := map[protocol.ActionKind]string{
			protocol.ActionClick:       "click",
			protocol.ActionDoubleClick: "doubleClick",
			protocol.ActionTripleClick: "tripleClick",
			protocol.ActionRightClick:  "rightClick",
			protocol.ActionHover:       "hover",
			protocol.ActionMove:        "move",
		}[cmd.Kind]
		x, okX := intArgOK(args, "x")
		y, okY := intArgOK(args, "y")
		if !okX || !okY {
			return "", fmt.Errorf("%s requires x and y coordinates", cmd.Kind)
		}
		if !cmd.SkipVisualVerify {
			return fmt.Sprintf("await %s({ x: %d, y: %d, verify: true });", fn, clampCoord(x), clampCoord(y)), nil
		}
		return fmt.Sprintf("await %s({ x: %d, y: %d });", fn, clampCoord(x), clampCoord(y)), nil

	case protocol.ActionScroll:
		dx, okDX := intArgOK(args, "dx")
		if !okDX {
			dx = intArg(args, "delta_x")
		}
		dy, okDY := intArgOK(args, "dy")
		if !okDY {
			dy = intArg(args, "delta_y")
		}
		if x, okX := intArgOK(args, "x"); okX {
			if y, okY := intArgOK(args, "y"); okY {
				return fmt.Sprintf("await scroll(%d, %d, %d, %d);", dx, dy, clampCoord(x), clampCoord(y)), nil
			}
		}
		return fmt.Sprintf("await scroll(%d, %d);", dx, dy), nil

	case protocol.ActionTypeText:
		lit, err := jsLiteral(strArg(args, "text"))
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("await type(%s);", lit), nil

	case protocol.ActionPressKey:
		key := strings.TrimSpace(strArg(args, "key"))
		if key == "" {
			return "", errors.New("press_key requires non-empty key")
		}
		lit, err := jsLiteral(key)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("await press(%s);", lit), nil

	case protocol.ActionHotkey:
		keys := stringSliceArg(args, "keys")
		if len(keys) == 0 {
			return "", errors.New("hotkey requires at least one key")
		}
		lit, err := jsLiteral(keys)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("await hotkey(%s);", lit), nil

	case protocol.ActionOpenApp:
		app := strings.TrimSpace(strArg(args, "app"))
		if app == "" {
			return "", errors.New("open_app requires non-empty app")
		}
		lit, err := jsLiteral(app)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("await openApp(%s);", lit), nil

	case protocol.ActionOpenURL:
		u := strings.TrimSpace(strArg(args, "url"))
		if u == "" {
			return "", errors.New("open_url requires non-empty url")
		}
		lit, err := jsLiteral(u)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("await openUrl(%s);", lit), nil

	case protocol.ActionCaptureClip:
		kind := strings.TrimSpace(strArg(args, "kind"))
		if kind == "" {
			kind = "screenshot"
		}
		lit, err := jsLiteral(kind)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("await captureClip(%s);", lit), nil

	case protocol.ActionWait:
		ms := intArg(args, "duration_ms")
		return fmt.Sprintf("await wait(%d);", ms), nil

	default:
		return "", fmt.Errorf("CompileActionToJS: unsupported action kind %q", cmd.Kind)
	}
}

// RunAction compiles a typed ActionCommand into Screen-JS and executes it
// through the Canvas worker and Executor, returning both the underlying
// actions.Result and the recorded Canvas BlockResult.
func (c *Canvas) RunAction(
	ctx context.Context,
	cmd protocol.ActionCommand,
	opts ActionExecOpts,
) (actions.Result, BlockResult, error) {
	if c == nil {
		res := actions.Result{OK: false, Status: "error", Error: "jscanvas not configured"}
		return res, BlockResult{}, errors.New(res.Error)
	}
	code, err := CompileActionToJS(cmd)
	if err != nil {
		res := actions.Result{OK: false, Status: "error", Error: err.Error()}
		return res, BlockResult{}, err
	}
	producer := opts.Producer
	if producer == "" {
		producer = ProducerFastpath
	}
	title := strings.TrimSpace(opts.Title)
	if title == "" {
		title = string(producer) + ":" + string(cmd.Kind)
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	dryRun := opts.DryRun || (c.cfg.Executor != nil && c.cfg.Executor.IsDryRunContext(ctx))
	label := strings.TrimSpace(strArg(cmd.Args, "label"))
	if label == "" {
		label = strings.TrimSpace(strArg(cmd.Args, "target_label"))
	}
	spec := BlockSpec{
		Producer:        producer,
		Title:           title,
		Code:            code,
		Timeout:         timeout,
		MaxActions:      2,
		PersistBindings: false,
		DryRun:          dryRun,
		CommitGate:      opts.CommitGate,
		PointOnly:       opts.PointOnly,
		Goal:            opts.Goal,
		EpisodeID:       opts.EpisodeID,
		CmdOverrides: &ActionCmdOverrides{
			FrameID:          cmd.FrameID,
			SkipVisualVerify: cmd.SkipVisualVerify,
			SkipDedupe:       cmd.SkipDedupe,
			DialogText:       cmd.DialogText,
			Layer:            cmd.Layer,
			TargetLabel:      label,
			SkipPreAction:    opts.SkipPreAction,
		},
	}
	blockRes, runErr := c.RunOneShot(ctx, spec)
	if blockRes.LastActionResult != nil {
		return *blockRes.LastActionResult, blockRes, runErr
	}
	status := string(blockRes.Status)
	if status == "" {
		status = "error"
	}
	errMsg := blockRes.Error
	if errMsg == "" && runErr != nil {
		errMsg = runErr.Error()
	}
	return actions.Result{
		OK:     blockRes.OK,
		Status: status,
		Error:  errMsg,
	}, blockRes, runErr
}
