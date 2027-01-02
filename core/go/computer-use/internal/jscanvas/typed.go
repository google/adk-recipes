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
	"strings"
	"unicode/utf8"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
)

// Typed is one text that a block typed and what is known of the field it went into. No log or reply may repeat it freely.
type Typed struct {
	Text string
	Field
	Secure bool // the host saw the focus in a protected field or in one for a credential
}

// Field is the control that was clicked before the typing, or the one that a browserAct op names.
type Field struct {
	Role, Label, Selector string
	X, Y                  int
	Clicked               bool
}

func (o *ActionOutline) typed(cmd protocol.ActionCommand, f Field, secure bool) {
	switch cmd.Kind {
	case protocol.ActionTypeText:
		o.Typed = append(o.Typed, Typed{strArg(cmd.Args, "text"), f, secure})
	case protocol.ActionPressKey:
		if key := strArg(cmd.Args, "key"); utf8.RuneCountInString(key) == 1 {
			o.Typed = append(o.Typed, Typed{key, f, secure})
		}
	}
}

// typedInPage notes the value of a browserAct op. Its text is not typed: it names the field.
func (o *ActionOutline) typedInPage(op map[string]any) {
	value, f := strArg(op, "value"), Field{Label: strArg(op, "text"), Selector: strArg(op, "selector")}
	switch strings.ToLower(strings.TrimSpace(strArg(op, "op"))) {
	case "wait_for", "scroll", "click":
		return
	case "press":
		if utf8.RuneCountInString(value) != 1 {
			return
		}
		if n := len(o.Typed); n > 0 && f == (Field{}) {
			f = o.Typed[n-1].Field // a key goes where the last text went
		}
	}
	o.Typed = append(o.Typed, Typed{Text: value, Field: f})
}

// secureFocus reports whether the host's last report has the focus in a protected field or in one for a credential.
func (c *Canvas) secureFocus() bool {
	if c.cfg.Desktop == nil {
		return false
	}
	s := c.cfg.Desktop.Snapshot()
	return s.SecureInput || strings.Contains(strings.ToLower(s.AXRole), "secure") || clickdriver.IsSensitiveFieldLabel(s.TargetLabel)
}

// fieldAfter is the field that has the focus after cmd, when it had it in f before. It is empty when that is not known.
func fieldAfter(f Field, cmd protocol.ActionCommand, label, role string) Field {
	switch cmd.Kind {
	case protocol.ActionClick, protocol.ActionDoubleClick, protocol.ActionTripleClick:
		x, okX := intArgOK(cmd.Args, "x")
		y, okY := intArgOK(cmd.Args, "y")
		return Field{Role: role, Label: label, X: x, Y: y, Clicked: okX && okY}
	case protocol.ActionPressKey:
		if key := strings.ToLower(strArg(cmd.Args, "key")); key == "tab" || isReturnKey(key) {
			return Field{}
		}
	case protocol.ActionHotkey:
		if keys := stringSliceArg(cmd.Args, "keys"); len(keys) == 0 || !strings.EqualFold(keys[len(keys)-1], "a") { // "select all" stays in the field
			return Field{}
		}
	case protocol.ActionOpenApp, protocol.ActionOpenURL:
		return Field{}
	}
	return f
}
