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
	"slices"
	"testing"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
)

// A text is recorded with the field it went into, also when another block had clicked that field.
func TestTypedKnowsItsField(t *testing.T) {
	name := Field{Role: "textbox", Label: "Name", X: 200, Y: 100, Clicked: true}
	code := Field{Role: "textbox", Label: "Passcode", X: 200, Y: 200, Clicked: true}
	for title, tc := range map[string]struct {
		blocks []string
		focus  func(protocol.ActionCommand) (string, bool) // what the host reports after an action
		want   []Typed
	}{
		"clicked": {blocks: []string{`await click("#1"); await type("Ann"); await click("#2"); await type("4921");`}, want: []Typed{{Text: "Ann", Field: name}, {Text: "4921", Field: code}}},
		"in parts": {
			blocks: []string{`await click("#2"); await type("49");`, `await type("21"); await press("7"); await press("BackSpace");`},
			want:   []Typed{{Text: "49", Field: code}, {Text: "21", Field: code}, {Text: "7", Field: code}},
		},
		"replaced":     {blocks: []string{`await replaceField("#1", "Ann");`}, want: []Typed{{Text: "Ann", Field: name}}},
		"after a tab":  {blocks: []string{`await click("#1"); await type("Ann"); await press("Tab"); await type("4921");`}, want: []Typed{{Text: "Ann", Field: name}, {Text: "4921"}}},
		"another app":  {blocks: []string{`await click("#1"); await openApp("Notes"); await type("4921");`}, want: []Typed{{Text: "4921"}}},
		"another spot": {blocks: []string{`await click("#1"); await click(900, 900); await type("4921");`}, want: []Typed{{Text: "4921", Field: Field{X: 900, Y: 900, Clicked: true}}}},
		"the host sees a protected field": {
			blocks: []string{`await click(900, 900); await type("tulip");`},
			focus:  func(cmd protocol.ActionCommand) (string, bool) { return "", cmd.Kind == protocol.ActionClick },
			want:   []Typed{{Text: "tulip", Field: Field{X: 900, Y: 900, Clicked: true}, Secure: true}},
		},
		"the host sees it late": {
			blocks: []string{`await click(900, 900); await type("tulip");`},
			focus: func(cmd protocol.ActionCommand) (string, bool) {
				if cmd.Kind == protocol.ActionTypeText {
					return "One-time code", false
				}
				return "", false
			},
			want: []Typed{{Text: "tulip", Field: Field{X: 900, Y: 900, Clicked: true}, Secure: true}},
		},
	} {
		t.Run(title, func(t *testing.T) {
			var st *desktop.State
			c, st, _ := newTestCanvas(t, safety.EngineConfig{ChecksDisabled: true}, &fakeBridge{onSendAck: func(cmd protocol.ActionCommand) (actions.ActionAck, error) {
				if tc.focus != nil {
					label, secure := tc.focus(cmd)
					st.ApplyMeta("ax_info", desktop.MetaUpdate{TargetLabel: &label, SecureInput: &secure})
				}
				return actions.ActionAck{OK: true}, nil
			}})
			st.ApplyControlsSnapshot("Sign in", []desktop.Control{
				{ID: 1, Label: "Name", Role: "textbox", X: 200, Y: 100, W: 200, H: 30}, {ID: 2, Label: "Passcode", Role: "textbox", X: 200, Y: 200, W: 200, H: 30},
			}, nil, "", "")
			var got []Typed
			for _, b := range tc.blocks {
				res, err := c.RunOneShot(context.Background(), BlockSpec{Producer: ProducerPlanner, Code: b})
				if err != nil {
					t.Fatal(err)
				}
				if tc.focus == nil && !res.OK {
					t.Fatalf("%s: %s", b, res.Error)
				}
				got = append(got, res.Outline.Typed...)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got  %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

// A browserAct op types its value; its text names the target, and most keys are no text.
func TestTypedInPage(t *testing.T) {
	c, _, _ := newTestCanvas(t, safety.EngineConfig{ChecksDisabled: true}, &fakeBridge{})
	res, _ := c.RunOneShot(context.Background(), BlockSpec{
		Code: `await browserAct([{op: "fill", text: "Passcode", value: "49"}, {op: "press", value: "2"}, {op: "press", value: "Enter"},
			{op: "click", text: "Sign in"}, {op: "wait_for", text: "Welcome", value: "x"}, {op: "scroll", value: "300"}]);`,
		HostTools: &HostTools{AllowBrowser: true, BrowserAct: func(context.Context, map[string]any) (map[string]any, bool) { return map[string]any{"ok": true}, true }},
	})
	if want := []Typed{{Text: "49", Field: Field{Label: "Passcode"}}, {Text: "2", Field: Field{Label: "Passcode"}}}; !slices.Equal(res.Outline.Typed, want) {
		t.Fatalf("err=%q got %+v, want %+v", res.Error, res.Outline.Typed, want)
	}
}
