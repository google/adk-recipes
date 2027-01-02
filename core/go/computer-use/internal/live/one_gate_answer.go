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
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/recorder"
)

const (
	doneMaxRunes  = 140
	doneMaxLabel  = 60
	typedMinMatch = 10 // this many letters of a typed text in a row count as repeating it
	secretMinPart = 6  // and this many of a secret
)

// work is what a turn did since the user's last words.
type work struct {
	before map[int]bool // keys of the items that were ticked by then
	plan   int          // key of the plan by then
	deeds  []jscanvas.Deed
	typed  []typedText
	judged int // how many of typed have been compared with the focus that the next screen showed

	first, now []clickdriver.Box // the controls before the first action, and those on screen now
}

// typedText is what one action typed. Nothing repeats a secret, also when the user said it.
type typedText struct {
	text   string
	secret bool // it went into a protected field or into one for a credential
	known  bool // it went into another field, one with a name
	field  jscanvas.Field
}

// look keeps the controls at the start of a round.
func (w *work) look(boxes []clickdriver.Box) {
	w.now = boxes
	if len(w.deeds) == 0 {
		w.first = boxes
	}
	if slices.ContainsFunc(boxes, func(b clickdriver.Box) bool { return b.Focused && clickdriver.IsSensitiveControl(b) }) {
		for i := w.judged; i < len(w.typed); i++ {
			w.typed[i].secret = w.typed[i].secret || !w.typed[i].known
		}
	}
	w.judged = len(w.typed)
}

// judge decides what kind of field a text went into, by everything that names it.
func (w *work) judge(t jscanvas.Typed) typedText {
	out := typedText{text: t.Text, field: t.Field, secret: t.Secure || IsSensitiveDemoTarget(t.Role, t.Label) || clickdriver.IsSensitiveFieldLabel(t.Selector)}
	for _, b := range w.now {
		if clicked := t.Clicked && t.X >= b.X1 && t.X <= b.X2 && t.Y >= b.Y1 && t.Y <= b.Y2; !clicked && (t.Selector == "" || t.Selector != b.ID) {
			continue
		}
		out.secret = out.secret || clickdriver.IsSensitiveControl(b)
		out.known = out.known || isTextInputRole(b.Role) && hasWord(b.Label) && b.Label != strings.TrimPrefix(b.ID, "#") // a page id says nothing
	}
	return out
}

// renamed is what the clicked control is called now, when no other name on the screen has changed: a switch that was off is on.
func (w *work) renamed(clicked string) string {
	names := func(boxes []clickdriver.Box) (out []string) {
		for _, b := range boxes {
			out = append(out, b.Label)
		}
		return out
	}
	gone, added := names(w.first), names(w.now)
	for _, name := range names(w.first) {
		if i := slices.Index(added, name); i >= 0 {
			added = slices.Delete(added, i, i+1)
			gone = slices.Delete(gone, slices.Index(gone, name), slices.Index(gone, name)+1)
		}
	}
	if len(gone) == 1 && len(added) == 1 && gone[0] == clicked {
		return added[0]
	}
	return ""
}

func (w *work) start(c *jscanvas.Canvas) {
	w.before, w.deeds = map[int]bool{}, nil
	for _, it := range c.TickedItems() {
		w.before[it.Key] = true
	}
	_, w.plan = c.LastPlan()
}

// add keeps what a script or move did, unless it failed or changed nothing. It reports whether anything was done.
func (w *work) add(res jscanvas.BlockResult) bool {
	for _, t := range res.Outline.Typed {
		w.typed = append(w.typed, w.judge(t))
	}
	if noEffect := res.HasVisualNoChange && !res.VisualChanged && !res.AXChanged; !res.OK || noEffect {
		return false
	}
	w.deeds = append(w.deeds, res.Outline.Deeds...)
	return res.ActionsExecuted > 0
}

// whatWasDone tells the user what a turn did that ends without an answer from the planner. It is only asked once a check has found
// the request finished. It names the ticked checklist items, or else the actions; it is empty when there are neither.
func (e *TurnEngine) whatWasDone() string {
	if e.isDryRun() || isSessionPrivacyPaused(e.r.cfg.SessionContext) {
		return ""
	}
	// The plan's first line is the request in a few words, and the check has found the request finished.
	if plan, key := e.r.PeekJSCanvas().LastPlan(); key != e.loop.work.plan {
		if plan = e.loop.work.line(plan, e.formatStructuredGoal()); plan != "" && len(e.loop.work.deeds) != 1 {
			return doneSentence([]string{plan}, 0, func(p []string) string { return p[0] })
		}
	}
	if items := e.tickedNow(); len(items) > 0 {
		return doneSentence(items, 0, func(items []string) string { return strings.Join(items, "; ") })
	}
	w := &e.loop.work
	if len(w.deeds) == 1 && w.deeds[0].Kind == protocol.ActionClick {
		if name := w.name(w.renamed(w.deeds[0].Label), e.formatStructuredGoal()); name != "" {
			return `Done: it now says "` + name + `".`
		}
	}
	deeds, unnamed := w.named(e.formatStructuredGoal())
	return doneSentence(deeds, unnamed, joinDeeds)
}

func (e *TurnEngine) tickedNow() []string {
	w := &e.loop.work
	var items []string
	for _, it := range e.r.PeekJSCanvas().TickedItems() {
		if text := w.line(it.Text, e.formatStructuredGoal()); !w.before[it.Key] && text != "" {
			items = append(items, text)
		}
	}
	return items
}

// named returns what was clicked, typed and opened, under names that repeat nothing typed, and how many actions have no name.
func (w *work) named(said string) (out []jscanvas.Deed, unnamed int) {
	for _, d := range w.deeds {
		if deedVerb(d.Kind) == "" {
			continue
		}
		d.Label = w.name(d.Label, said)
		switch {
		case d.Kind != protocol.ActionTypeText && d.Label == "":
			unnamed++
		case len(out) == 0 || out[len(out)-1] != d:
			out = append(out, d)
		}
	}
	return out, unnamed
}

// line makes a line of the plan fit to be said. It is empty when nothing is left to say. A line about a credential that repeats
// nothing typed is not said either: the credential may still be in it.
func (w *work) line(s, said string) string {
	out := w.hide(s, said)
	if clickdriver.IsSensitiveFieldLabel(s) && out == strings.Join(strings.Fields(s), " ") || !hasWord(out) {
		return ""
	}
	return strings.TrimRight(out, " .;:")
}

// hide replaces what was typed. When nobody knows the field and the user spoke of a credential, it is taken for one.
func (w *work) hide(s, said string) string {
	typed, credential := slices.Clone(w.typed), clickdriver.IsSensitiveFieldLabel(said)
	for i, t := range typed {
		typed[i].secret = t.secret || credential && !t.known || recorder.ScrubCredentialsOnly(t.text) != t.text
	}
	for i := 0; i < len(typed); { // the parts of one text share the field, and the host may have reported only some as protected
		end, secret := i, false
		for ; end < len(typed) && typed[end].field == typed[i].field; end++ {
			secret = secret || typed[end].secret
		}
		for ; i < end; i++ {
			typed[i].secret = secret
		}
	}
	return hideTyped(s, typed, recorder.ScrubSecrets(said))
}

// name makes the name of a control fit to be said. It is empty when nothing is left to say.
func (w *work) name(label, said string) string {
	label = strings.ReplaceAll(w.hide(recorder.ScrubSecrets(label), said), `"`, "'")
	if r := []rune(label); len(r) > doneMaxLabel {
		label = string(r[:doneMaxLabel-1]) + "…"
	}
	if !hasWord(label) {
		return ""
	}
	return label
}

func deedVerb(kind protocol.ActionKind) string {
	switch kind {
	case protocol.ActionClick, protocol.ActionDoubleClick, protocol.ActionTripleClick, protocol.ActionRightClick:
		return "clicked"
	case protocol.ActionDrag:
		return "dragged"
	case protocol.ActionTypeText:
		return "typed text"
	case protocol.ActionOpenApp, protocol.ActionOpenURL:
		return "opened"
	}
	return ""
}

func joinDeeds(deeds []jscanvas.Deed) string {
	var b strings.Builder
	verb := ""
	for i, d := range deeds {
		switch {
		case i > 0 && i == len(deeds)-1:
			b.WriteString(" and ")
		case i > 0:
			b.WriteString(", ")
		}
		if v := deedVerb(d.Kind); v != verb {
			verb = v
			b.WriteString(v)
			if d.Label != "" {
				b.WriteByte(' ')
			}
		}
		if d.Label != "" {
			b.WriteString(`"` + d.Label + `"`)
		}
	}
	return b.String()
}

// doneSentence keeps the last parts that fit, because the end of the work is closest to what the user asked for. It counts the rest.
func doneSentence[T any](parts []T, more int, join func([]T) string) string {
	for skip := range parts {
		out := "Done: " + join(parts[skip:])
		if n := skip + more; n == 1 {
			out += ", plus 1 more step"
		} else if n > 1 {
			out += fmt.Sprintf(", plus %d more steps", n)
		}
		if r := []rune(out); len(r) < doneMaxRunes {
			if r[len(r)-1] != '…' {
				out += "."
			}
			return out
		} else if skip == len(parts)-1 {
			return string(r[:doneMaxRunes-1]) + "…"
		}
	}
	return ""
}

func hasWord(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) })
}

// letters is a text by its letters and digits only, in lower case: "492 113" and "492-113" are the same code.
type letters struct {
	text []rune
	key  []rune
	at   []int // where each key is in the text
}

func lettersOf(s string) letters {
	l := letters{text: []rune(strings.Join(strings.Fields(s), " "))}
	for i, r := range l.text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			l.key, l.at = append(l.key, unicode.ToLower(r)), append(l.at, i)
		}
	}
	return l
}

// edge reports whether a word begins or ends right before key i.
func (l letters) edge(i int) bool { return i == 0 || i == len(l.key) || l.at[i]-l.at[i-1] > 1 }

// find returns the places of want, or only those where it stands as whole words.
func (l letters) find(want []rune, words bool) (at []int) {
	for i := 0; len(want) > 0 && i+len(want) <= len(l.key); i++ {
		if slices.Equal(l.key[i:i+len(want)], want) && (!words || l.edge(i) && l.edge(i+len(want))) {
			at = append(at, i)
		}
	}
	return at
}

// hideTyped replaces what the turn typed by "…", as the action log does, wherever s quotes it. That covers every whole line, every
// word with a digit, every longer stretch, and texts that were typed in parts. What the user said stays. Of a secret every word goes.
func hideTyped(s string, typed []typedText, said string) string {
	text, heard := lettersOf(s), lettersOf(said)
	hidden := make([]bool, len(text.key))
	mark := func(at []int, n int) {
		for _, i := range at {
			for k := i; k < i+n; k++ {
				hidden[k] = true
			}
		}
	}
	hide := func(want []rune) {
		if one := len(want) == 1 && !unicode.IsDigit(want[0]); !one && len(heard.find(want, true)) == 0 {
			mark(text.find(want, true), len(want))
		}
	}
	var secret []rune // the parts of one, typed one after the other
	for i, t := range typed {
		if t.secret {
			if secret = append(secret, lettersOf(t.text).key...); i+1 == len(typed) || !typed[i+1].secret {
				text.markSecret(secret, mark)
				secret = nil
			}
			continue
		}
		var run []rune
		known := true // the user said every part
		for _, part := range typed[i:] {
			key := lettersOf(part.text).key
			known = known && (len(key) == 0 || len(heard.find(key, true)) > 0)
			if run = append(run, key...); len(run) > len(text.key) {
				break
			}
			if !known {
				hide(run)
			}
		}
		for _, line := range strings.FieldsFunc(t.text, func(r rune) bool { return r == '\n' || r == '\t' }) {
			hide(lettersOf(line).key)
		}
		for _, word := range strings.Fields(t.text) {
			if strings.ContainsFunc(word, unicode.IsDigit) {
				hide(lettersOf(word).key)
			}
		}
		all, said := string(lettersOf(t.text).key), string(heard.key)
		for i := range text.key {
			for k := i; text.edge(i) && k+typedMinMatch <= len(text.key) && strings.Contains(all, string(text.key[i:k+typedMinMatch])); k++ {
				if !strings.Contains(said, string(text.key[k:k+typedMinMatch])) {
					mark([]int{k}, typedMinMatch)
				}
			}
		}
	}
	var b strings.Builder
	for k := 0; k <= len(text.key); k++ { // what stands before key k, and then the key
		from, to := 0, len(text.text)
		if k > 0 {
			from = text.at[k-1] + 1
		}
		if k < len(text.key) {
			to = text.at[k]
		}
		if k == 0 || k == len(text.key) || !hidden[k-1] || !hidden[k] {
			b.WriteString(string(text.text[from:to]))
		}
		if k == len(text.key) {
			break
		}
		if !hidden[k] {
			b.WriteRune(text.text[to])
		} else if k == 0 || !hidden[k-1] {
			b.WriteRune('…')
		}
	}
	return b.String()
}

// markSecret marks every word that is part of the secret, and every longer part of it inside other words.
func (l letters) markSecret(secret []rune, mark func(at []int, n int)) {
	for from, i := 0, 1; i <= len(l.key); i++ {
		if !l.edge(i) {
			continue
		}
		word := l.key[from:i]
		if strings.Contains(string(secret), string(word)) &&
			(len(word) >= 3 || len(word) == len(secret) || slices.ContainsFunc(word, unicode.IsDigit)) {
			mark([]int{from}, len(word))
		}
		from = i
	}
	n := min(len(secret), secretMinPart)
	for i := 0; n >= 3 && i+n <= len(secret); i++ {
		mark(l.find(secret[i:i+n], false), n)
	}
}
