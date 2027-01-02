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
	"github.com/google/adk-recipes/core/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
)

// Click is one left click of a block and the control it was aimed at.
type Click struct {
	X, Y  int
	Label string // empty unless exactly one listed control had this label
}

// labelAt names the control that a pointer action is aimed at, or "".
func (c *Canvas) labelAt(cmd protocol.ActionCommand) string { return c.controlAt(cmd).Label }

// controlAt is the control that a pointer action is aimed at, as far as it is known.
func (c *Canvas) controlAt(cmd protocol.ActionCommand) desktop.Control {
	label := strArg(cmd.Args, "target_label")
	x, okX := intArgOK(cmd.Args, "x")
	y, okY := intArgOK(cmd.Args, "y")
	if !okX || !okY || c.cfg.Desktop == nil {
		return desktop.Control{Label: label}
	}
	ctrl, _ := c.cfg.Desktop.ControlAt(x, y)
	ctrl.Label = firstNonEmpty(label, ctrl.Label)
	return ctrl
}

// labelBeforeClick names the control under a click that has not run yet, unless other controls have the same label.
func (c *Canvas) labelBeforeClick(cmd protocol.ActionCommand) string {
	switch cmd.Kind {
	case protocol.ActionClick, protocol.ActionDoubleClick, protocol.ActionTripleClick:
	default:
		return ""
	}
	label, named := c.labelAt(cmd), 0
	for _, ctrl := range c.listControls("") {
		if ctrl.Label == label {
			named++
		}
	}
	if named != 1 {
		return ""
	}
	return label
}
