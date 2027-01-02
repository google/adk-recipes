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
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/google/adk-recipes/core/go/computer-use/internal/recorder"
)

// refDrift is how far a control may shift, on the 0..1000 grid, and still count as being at the same place.
const refDrift = 8

var reQuotedRef = regexp.MustCompile("[\"'`](#[0-9]+)[\"'`]")

// SeenControl is a numbered control as the author of a block was shown it.
type SeenControl struct {
	Ref   int
	Role  string
	Label string
	X, Y  int
}

// RefShift reports a "#N" that no longer had the number its author saw. Now is zero when the click was refused.
type RefShift struct {
	Ref   int
	Label string
	Now   int
}

// blockRefs gives every "#N" of one block the meaning it had for whoever wrote it. Hosts renumber the whole list
// whenever a dialog, menu or row appears, which can happen between the prompt and the click.
type blockRefs struct {
	c      *Canvas
	author map[string]seenRef // the list in the author's prompt, or else the one at the start of the block
	script map[string]seenRef // what controls() and find() returned to the running script
	quoted map[string]bool    // numbers written out in the code
	shifts []RefShift
}

// seenRef is a control with the whole list it was read from, which tells whether its label was unique there.
type seenRef struct {
	SeenControl
	list []SeenControl
}

func (c *Canvas) newBlockRefs(spec BlockSpec) *blockRefs {
	r := &blockRefs{c: c, author: make(map[string]seenRef, len(spec.Seen)), script: map[string]seenRef{}, quoted: map[string]bool{}}
	list := spec.Seen
	if list == nil {
		list = seenAll(c.listControls(""))
	}
	for _, s := range list {
		r.author["#"+strconv.Itoa(s.Ref)] = seenRef{s, list}
	}
	for _, m := range reQuotedRef.FindAllStringSubmatch(spec.Code, -1) {
		r.quoted[m[1]] = true
	}
	return r
}

func seenAll(views []ControlView) []SeenControl {
	list := make([]SeenControl, len(views))
	for i, v := range views {
		list[i] = seen(v)
	}
	return list
}

// live is the newest list. Hosts send one only when it changes, so an old one that nothing replaced still holds.
func (r *blockRefs) live() []ControlView {
	live := r.c.listControls("")
	if len(live) == 0 && r.c.cfg.Desktop != nil {
		live = controlViews(r.c.cfg.Desktop.LastControls(), "")
	}
	return live
}

func seen(v ControlView) SeenControl {
	return SeenControl{Ref: v.ID, Role: v.Role, Label: v.Label, X: v.X, Y: v.Y}
}

// returned records controls that the script has just been given. One whose number already means another control in this script gets a
// ref of its own, and a negative id, because "#" + id would be that other control.
func (r *blockRefs) returned(list ...ControlView) []ControlView {
	now := seenAll(r.live())
	for i, v := range list {
		got := seen(v)
		was, ok := r.author[v.Ref]
		if !ok || !r.quoted[v.Ref] {
			was, ok = r.script[v.Ref]
		}
		if ok && !sameControl(got, was.SeenControl) {
			list[i].Ref, list[i].ID = fmt.Sprintf("%s@%d,%d %s", v.Ref, v.X, v.Y, v.Label), -v.ID
		}
		r.script[list[i].Ref] = seenRef{got, now}
	}
	return list
}

// find resolves a label or "#N".
func (r *blockRefs) find(query string) (ControlView, error) {
	ref := strings.TrimSpace(query)
	want, known := r.author[ref]
	if got, ok := r.script[ref]; ok && !(known && r.quoted[ref]) {
		want, known = got, true
	}
	live := r.live()
	if !known {
		if v, ok := r.c.findControl(query); ok {
			return v, nil
		}
		return ControlView{}, fmt.Errorf("control %q not found in live AX snapshot", query)
	}
	v, ok := locateSeen(want.SeenControl, want.list, live)
	if !ok {
		r.shifts = append(r.shifts, RefShift{Ref: want.Ref, Label: want.Label})
		if len(live) == 0 {
			return ControlView{}, fmt.Errorf("control %q not found in live AX snapshot", query)
		}
		return ControlView{}, fmt.Errorf("control %q not found in live AX snapshot: it was %s when you read the list, and the list has changed since; read the new list and use its numbers", query, quoteLabel(want.Label))
	}
	if v.ID != want.Ref {
		r.shifts = append(r.shifts, RefShift{Ref: want.Ref, Label: want.Label, Now: v.ID})
	}
	return v, nil
}

func quoteLabel(s string) string { return strconv.Quote(truncateRunes(recorder.ScrubSecrets(s), 60)) }

// locateSeen finds a control that somebody saw earlier. A twin with the same label may take its place, so a control that
// moved is only accepted when its label is unique in both lists, and one of several twins only when none came or went.
func locateSeen(want SeenControl, seen []SeenControl, live []ControlView) (ControlView, bool) {
	before := 0
	for _, s := range seen {
		if sameLabel(s, want) {
			before++
		}
	}
	var twins, here []ControlView
	for _, v := range live {
		got := SeenControl{Role: v.Role, Label: v.Label, X: v.X, Y: v.Y}
		if sameLabel(got, want) {
			twins = append(twins, v)
		}
		if sameControl(got, want) {
			here = append(here, v)
		}
	}
	switch {
	case len(twins) == 1 && before == 1:
		return twins[0], true
	case len(here) == 1 && (before == 1 || len(twins) == 0 || len(twins) == before):
		return here[0], true
	case len(twins) == 0 && len(here) == 0:
		return sameBesideALiveValue(want, seen, live)
	}
	return ControlView{}, false
}

// surroundings splits a label like "Throttle [worker 61%]". Hosts add the part in brackets to controls with the same label: it is
// the text next to the control, not the control's own. A percentage in there is a gauge.
var surroundings = regexp.MustCompile(`^(.+) \[(.*\pL.*)\]$`)

var percentage = regexp.MustCompile(`\d+(?:[.,]\d+)?\s?%`)

// sameBesideALiveValue finds the control whose surroundings show another percentage than before. The control itself must be the
// same: its own label, its role and its place, and no other control may differ from it only by such a value. A time, a count or
// any number in its own label tells one control from the next, so none of them may change.
func sameBesideALiveValue(want SeenControl, seen []SeenControl, live []ControlView) (ControlView, bool) {
	steady := func(label string) string {
		m := surroundings.FindStringSubmatch(strings.TrimSpace(label))
		if m == nil || !percentage.MatchString(m[2]) {
			return ""
		}
		return strings.ToLower(m[1] + " [" + percentage.ReplaceAllString(m[2], "%") + "]")
	}
	name, before := steady(want.Label), 0
	if name == "" {
		return ControlView{}, false
	}
	for _, s := range seen {
		if steady(s.Label) == name {
			before++
		}
	}
	var found []ControlView
	for _, v := range live {
		if steady(v.Label) == name {
			found = append(found, v)
		}
	}
	if before != 1 || len(found) != 1 || !strings.EqualFold(found[0].Role, want.Role) || !samePlace(found[0].X, found[0].Y, want) {
		return ControlView{}, false
	}
	return found[0], true
}

func samePlace(x, y int, s SeenControl) bool {
	return max(x-s.X, s.X-x) <= refDrift && max(y-s.Y, s.Y-y) <= refDrift
}

func sameLabel(a, b SeenControl) bool {
	return strings.EqualFold(a.Role, b.Role) && strings.EqualFold(refLabel(a), refLabel(b))
}

// sameControl allows a longer or shorter label at the same place: hosts add states such as "(empty)" and cut long labels.
func sameControl(a, b SeenControl) bool {
	if !samePlace(a.X, a.Y, b) {
		return false
	}
	la, lb := strings.ToLower(refLabel(a)), strings.ToLower(refLabel(b))
	return la == lb || (strings.EqualFold(a.Role, b.Role) && (strings.HasPrefix(la, lb) || strings.HasPrefix(lb, la)))
}

// refLabel drops the state that hosts append to the label of a text field or slider, because typing changes it.
func refLabel(s SeenControl) string {
	label := strings.TrimSpace(s.Label)
	switch strings.TrimPrefix(strings.ToLower(s.Role), "ax") {
	case "textfield", "textarea", "searchfield", "slider":
		if i := strings.LastIndex(label, " ("); i > 0 && strings.HasSuffix(label, ")") {
			return label[:i]
		}
	}
	return label
}
