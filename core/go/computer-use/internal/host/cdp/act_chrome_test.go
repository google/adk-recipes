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

package cdp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestExecuteDOMBatchRejectsOversizedBatch(t *testing.T) {
	t.Parallel()
	ai, err := NewAttachedInspector("127.0.0.1:1")
	if err != nil {
		t.Fatalf("NewAttachedInspector: %v", err)
	}
	ops := make([]BrowserActOp, browserActMaxOps+5)
	for i := range ops {
		ops[i] = BrowserActOp{Op: "scroll", Value: "down"}
	}
	res, err := ai.ExecuteDOMBatch(context.Background(), -1, ops)
	if err == nil || !strings.Contains(err.Error(), "at most 20 ops") {
		t.Fatalf("oversized batch must be rejected before any op runs, got err=%v res=%+v", err, res)
	}
	if res.Completed != 0 || res.OK {
		t.Fatalf("oversized batch must not report progress, got %+v", res)
	}
}

func TestBrowserActRealChromeFillTargetsAndErrors(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real headless Chrome CDP test in -short mode")
	}
	if _, err := FindChrome(""); err != nil {
		t.Skipf("Chrome not available: %v", err)
	}
	pageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<!doctype html><html><body>
			<button id="b-email" onclick="window.__btn=(window.__btn||0)+1">Email</button>
			<label for="email">Email</label><input id="email" name="email">
			<input id="file" type="file">
			<textarea id="ta"></textarea>
			<ul><li onclick="window.__nav=1">Pro tips</li></ul>
			<div id="cb" role="combobox" tabindex="0" onclick="document.getElementById('lb').style.display='block'">Choose plan</div>
			<div id="lb" role="listbox" style="display:none">
				<div role="option" onclick="window.__picked='Basic'">Basic</div>
				<div role="option" onclick="window.__picked='Pro'">Pro</div>
			</div>
			<script>window.__pwned = 0;</script>
		</body></html>`)
	}))
	defer pageSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	h, err := Launch(ctx, Config{Width: 800, Height: 600})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	defer func() { _ = h.Close() }()
	if err := h.Navigate(ctx, pageSrv.URL); err != nil {
		t.Fatalf("Navigate: %v", err)
	}
	ai, err := NewAttachedInspector(h.cdpBrowserWS)
	if err != nil {
		t.Fatalf("NewAttachedInspector: %v", err)
	}
	defer func() { _ = ai.Close() }()

	// A same-labelled button must not shadow the labelled input on text-only fill.
	res, err := ai.ExecuteDOMBatch(ctx, -1, []BrowserActOp{{Op: "fill", Text: "Email", Value: "a@b.test"}})
	if err != nil || !res.OK {
		t.Fatalf("fill by label text failed: err=%v res=%+v", err, res.Steps)
	}
	if got, _ := h.Eval(ctx, `document.getElementById('email').value + '|' + (window.__btn||0)`); got != "a@b.test|0" {
		t.Fatalf("fill by label text wrote to wrong element: %v", got)
	}

	res, _ = ai.ExecuteDOMBatch(ctx, -1, []BrowserActOp{{Op: "fill", Selector: "#b-email", Value: "x"}})
	if res.OK || len(res.Steps) != 1 || !strings.Contains(res.Steps[0].Error, "not editable") {
		t.Fatalf("fill on a button must fail with a clear error, got %+v", res.Steps)
	}

	res, _ = ai.ExecuteDOMBatch(ctx, -1, []BrowserActOp{{Op: "fill", Selector: "#file", Value: "/etc/passwd"}})
	if res.OK || len(res.Steps) != 1 || !strings.Contains(res.Steps[0].Error, "DOM action failed") {
		t.Fatalf("page-side exception must surface as a descriptive step error, got %+v", res.Steps)
	}

	payload := "'); window.__pwned=1; ('</script>\u2028x"
	res, err = ai.ExecuteDOMBatch(ctx, -1, []BrowserActOp{{Op: "fill", Selector: "#ta", Value: payload}})
	if err != nil || !res.OK {
		t.Fatalf("fill textarea failed: err=%v res=%+v", err, res.Steps)
	}
	if got, _ := h.Eval(ctx, `document.getElementById('ta').value`); got != payload {
		t.Fatalf("textarea value = %q, want verbatim payload", got)
	}
	if got, _ := h.Eval(ctx, `window.__pwned`); got != float64(0) {
		t.Fatalf("model-provided strings must never execute as code, __pwned=%v", got)
	}

	// Custom combobox: the listbox option wins over an earlier unrelated <li> containing the text.
	res, err = ai.ExecuteDOMBatch(ctx, -1, []BrowserActOp{{Op: "select", Selector: "#cb", Value: "Pro"}})
	if err != nil || !res.OK {
		t.Fatalf("custom select failed: err=%v res=%+v", err, res.Steps)
	}
	if got, _ := h.Eval(ctx, `String(window.__picked||'') + '|' + (window.__nav||0)`); got != "Pro|0" {
		t.Fatalf("custom select clicked the wrong element: %v", got)
	}
}

func TestBrowserActRealChromePressAndFillNeverHitTextLeaves(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real headless Chrome CDP test in -short mode")
	}
	if _, err := FindChrome(""); err != nil {
		t.Skipf("Chrome not available: %v", err)
	}
	pageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<!doctype html><html><body>
			<input id="q" onkeydown="if(event.key==='Enter')window.__enter=(window.__enter||0)+1">
			<span>Advanced options</span>
			<div role="button" onclick="window.__adv=1">More filters</div>
			<div style="cursor:pointer" onclick="window.__card=1">Window seat</div>
			<h2>Reviews</h2><div style="height:4000px"></div>
		</body></html>`)
	}))
	defer pageSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	h, err := Launch(ctx, Config{Width: 800, Height: 600})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	defer func() { _ = h.Close() }()
	if err := h.Navigate(ctx, pageSrv.URL); err != nil {
		t.Fatalf("Navigate: %v", err)
	}
	ai, err := NewAttachedInspector(h.cdpBrowserWS)
	if err != nil {
		t.Fatalf("NewAttachedInspector: %v", err)
	}
	defer func() { _ = ai.Close() }()

	// A key aimed at a non-focusable target must fail instead of landing in the previously focused input.
	for target, wantErr := range map[string]string{"Advanced options": "element not found", "More filters": "not focusable"} {
		res, err := ai.ExecuteDOMBatch(ctx, -1, []BrowserActOp{
			{Op: "fill", Selector: "#q", Value: "x"},
			{Op: "press", Text: target, Value: "Enter"},
		})
		if err != nil {
			t.Fatalf("ExecuteDOMBatch(%q): %v", target, err)
		}
		if res.OK || res.Completed != 1 || len(res.Steps) != 2 || !strings.Contains(res.Steps[1].Error, wantErr) {
			t.Fatalf("press on non-focusable %q must fail clearly, got ok=%v steps=%+v", target, res.OK, res.Steps)
		}
		if got, _ := h.Eval(ctx, `String(window.__enter||0)`); got != "0" {
			t.Fatalf("press on %q leaked Enter into the focused input (__enter=%v)", target, got)
		}
	}

	// Text-only fill must stay editable-only even when a clickable text leaf matches.
	res, _ := ai.ExecuteDOMBatch(ctx, -1, []BrowserActOp{{Op: "fill", Text: "Window seat", Value: "y"}})
	if res.OK || len(res.Steps) != 1 || !strings.Contains(res.Steps[0].Error, "element not found") {
		t.Fatalf("fill must never target a text leaf, got %+v", res.Steps)
	}
	if got, _ := h.Eval(ctx, `String(window.__card||0) + '|' + document.getElementById('q').value`); got != "0|x" {
		t.Fatalf("fill on a text leaf mutated the page: %v", got)
	}

	// A scroll aimed at a text leaf must not report success while nothing moves.
	res, _ = ai.ExecuteDOMBatch(ctx, -1, []BrowserActOp{{Op: "scroll", Text: "Reviews", Value: "down"}})
	if res.OK || len(res.Steps) != 1 || !strings.Contains(res.Steps[0].Error, "not found") {
		t.Fatalf("scroll on a text leaf must fail as not found, got %+v", res.Steps)
	}

	// The clickable leaf fallback still reaches role-less pointer cards.
	res, err = ai.ExecuteDOMBatch(ctx, -1, []BrowserActOp{{Op: "click", Text: "Window seat"}})
	if err != nil || !res.OK {
		t.Fatalf("click leaf fallback failed: err=%v steps=%+v", err, res.Steps)
	}
	if got, _ := h.Eval(ctx, `String(window.__card||0)`); got != "1" {
		t.Fatalf("click leaf fallback did not click the card: %v", got)
	}
}

// startChromeOnPage launches headless Chrome on a one-page loopback server and attaches an inspector.
func startChromeOnPage(t *testing.T, html string) (context.Context, *Host, *AttachedInspector) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping real headless Chrome CDP test in -short mode")
	}
	if _, err := FindChrome(""); err != nil {
		t.Skipf("Chrome not available: %v", err)
	}
	pageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, html)
	}))
	t.Cleanup(pageSrv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)
	h, err := Launch(ctx, Config{Width: 800, Height: 600})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	if err := h.Navigate(ctx, pageSrv.URL); err != nil {
		t.Fatalf("Navigate: %v", err)
	}
	ai, err := NewAttachedInspector(h.cdpBrowserWS)
	if err != nil {
		t.Fatalf("NewAttachedInspector: %v", err)
	}
	t.Cleanup(func() { _ = ai.Close() })
	return ctx, h, ai
}

func TestBrowserRealChromeReportsValidationErrors(t *testing.T) {
	ctx, _, ai := startChromeOnPage(t, `<!doctype html><html><body>
		<form id="f" onsubmit="event.preventDefault()">
			<label for="email">Email</label><input id="email" type="email" required>
			<label for="zip">ZIP</label><input id="zip" aria-invalid="true" aria-describedby="zip-err"><span id="zip-err">ZIP must be 5 digits</span>
			<label for="phone">Phone</label><input id="phone" aria-errormessage="phone-err"><div id="phone-err" role="alert">Phone is required</div>
			<label for="nick">Nickname</label><input id="nick" aria-describedby="nick-hint"><span id="nick-hint">Shown to other users</span>
			<input id="secret" required style="display:none">
			<button id="go" type="submit">Save</button>
		</form>
		<div role="alert">Fix the highlighted fields</div>
		<div role="alert">ZIP must be 5 digits</div>
		<div role="alert" style="display:none">Hidden alert</div>
		<div aria-live="assertive"></div>
		<div role="alert" style="position:absolute;width:1px;height:1px;overflow:hidden;clip:rect(0,0,0,0)">Page loaded</div>
	</body></html>`)

	tab, _, err := ai.InspectDOM(ctx, -1, "", 100)
	if err != nil {
		t.Fatalf("InspectDOM: %v", err)
	}
	byMsg := map[string]ValidationError{}
	for _, v := range tab.ValidationErrors {
		if _, dup := byMsg[v.Message]; dup {
			t.Fatalf("duplicate validation message %q in %+v", v.Message, tab.ValidationErrors)
		}
		byMsg[v.Message] = v
	}
	if v, ok := byMsg["ZIP must be 5 digits"]; !ok || v.Selector != "#zip" || v.Label != "ZIP" {
		t.Fatalf("aria-invalid field must report its describedby text, got %+v", tab.ValidationErrors)
	}
	if v, ok := byMsg["Phone is required"]; !ok || v.Selector != "#phone" {
		t.Fatalf("aria-errormessage target must be reported against its field, got %+v", tab.ValidationErrors)
	}
	if _, ok := byMsg["Fix the highlighted fields"]; !ok {
		t.Fatalf("free-standing role=alert text missing: %+v", tab.ValidationErrors)
	}
	for _, v := range tab.ValidationErrors {
		if v.Selector == "#secret" || v.Selector == "#nick" || v.Selector == "#email" || v.Message == "Hidden alert" ||
			v.Message == "Shown to other users" ||
			v.Message == "Page loaded" {
			t.Fatalf("hidden, valid, untouched or hint-only element reported: %+v", v)
		}
	}

	// A submit attempt turns the untouched required field into an error.
	res, err := ai.ExecuteDOMBatch(ctx, -1, []BrowserActOp{{Op: "click", Selector: "#go"}})
	if err != nil || !res.OK {
		t.Fatalf("submit click: err=%v steps=%+v", err, res.Steps)
	}
	var emailMsg string
	for _, v := range res.ValidationErrors {
		if v.Selector == "#email" {
			emailMsg = v.Message
		}
	}
	if emailMsg == "" || len(res.ValidationErrors) != len(tab.ValidationErrors)+1 {
		t.Fatalf("required field must be reported after a submit attempt, got %+v", res.ValidationErrors)
	}

	// Fixing the field removes its entry again.
	res, err = ai.ExecuteDOMBatch(ctx, -1, []BrowserActOp{{Op: "fill", Selector: "#email", Value: "a@b.test"}})
	if err != nil || !res.OK {
		t.Fatalf("fill email: err=%v steps=%+v", err, res.Steps)
	}
	for _, v := range res.ValidationErrors {
		if v.Selector == "#email" {
			t.Fatalf("fixed field still reported: %+v", res.ValidationErrors)
		}
	}
	if len(res.ValidationErrors) != len(tab.ValidationErrors) {
		t.Fatalf("browser_act validation_errors = %+v, want the initial set", res.ValidationErrors)
	}
}

func TestBrowserActRealChromeReturnsUpTo100DOMControls(t *testing.T) {
	var b strings.Builder
	b.WriteString(`<!doctype html><html><body><form>`)
	for i := 0; i < 90; i++ {
		fmt.Fprintf(&b, `<input id="i%d" size="2">`, i)
	}
	b.WriteString(`</form></body></html>`)
	ctx, _, ai := startChromeOnPage(t, b.String())

	res, err := ai.ExecuteDOMBatch(ctx, -1, []BrowserActOp{{Op: "fill", Selector: "#i0", Value: "1"}})
	if err != nil || !res.OK {
		t.Fatalf("fill: err=%v steps=%+v", err, res.Steps)
	}
	raw, _ := json.Marshal(res)
	if len(raw) > browserActMaxOutputBytes {
		t.Fatalf("result %d bytes exceeds the %d byte clamp", len(raw), browserActMaxOutputBytes)
	}
	if len(res.DOM) <= 50 {
		t.Fatalf("expected more than the old 50-control cap, got %d", len(res.DOM))
	}
}

// fakeCodeEditorJS wires a minimal code editor: a hidden textarea receives keys
// and input, and a non-editable view renders the buffer. autoClose mimics
// editors that insert a closing bracket after every typed '('.
const fakeCodeEditorJS = `function mountEditor(id, autoClose) {
	const root = document.getElementById(id), ta = root.querySelector('textarea'), view = root.querySelector('.view'), gutter = root.querySelector('.gutter');
	let buf = view.textContent, selAll = false;
	root.addEventListener('mousedown', (e) => { if (e.target !== ta) { e.preventDefault(); ta.focus(); } });
	ta.addEventListener('keydown', (e) => { if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === 'a') { selAll = true; e.preventDefault(); } });
	ta.addEventListener('input', () => {
		let v = ta.value;
		ta.value = '';
		if (autoClose) v = v.replace(/\(/g, '()');
		buf = selAll ? v : buf + v;
		selAll = false;
		view.textContent = buf;
		gutter.textContent = buf.split('\n').map((_, i) => i + 1).join('\n');
		window['__' + id] = buf;
	});
}
mountEditor('ed', false);
mountEditor('ac', true);`

func TestBrowserActRealChromeReplaceText(t *testing.T) {
	editor := func(id, body string) string {
		return `<div id="` + id + `" style="position:relative;width:420px;height:90px;border:1px solid #888;font-family:monospace">
			<textarea style="position:absolute;left:0;top:0;width:1px;height:1px;opacity:0.01;padding:0;border:0;resize:none"></textarea>
			<div class="gutter" style="float:left;white-space:pre;padding:4px;color:#999">1</div>
			<div class="view" style="white-space:pre;padding:4px">` + body + `</div></div>`
	}
	ctx, h, ai := startChromeOnPage(t, `<!doctype html><html><body>
		<textarea id="ta" rows="4">old
text</textarea>
		<input id="in" value="old value">
		<input id="pw" type="password" value="secret">
		<div id="ce" contenteditable="true" style="min-height:40px;border:1px solid #ccc">old content</div>
		`+editor("ed", "old line 1\nold line 2")+editor("ac", "x = 1")+`
		<button id="btn" onclick="window.__clicked=1">Save</button>
		<script>`+fakeCodeEditorJS+`</script>
	</body></html>`)

	code := "def total(xs):\n    return sum(x for x in xs)  # {[()]}\n"
	cases := []struct {
		sel, value, check, want string
	}{
		{"#ta", code, `document.getElementById('ta').value`, code},
		{"#in", "new value", `document.getElementById('in').value`, "new value"},
		{"#ce", "first line\nsecond line", `document.getElementById('ce').innerText`, "first line\nsecond line"},
		{"#ed", code, `window.__ed`, code},
		{"#ta", "", `document.getElementById('ta').value`, ""},
	}
	for _, tc := range cases {
		res, err := ai.ExecuteDOMBatch(ctx, -1, []BrowserActOp{{Op: "replace_text", Selector: tc.sel, Value: tc.value}})
		if err != nil || !res.OK || len(res.Steps) != 1 {
			t.Fatalf("replace_text %s: err=%v res=%+v", tc.sel, err, res.Steps)
		}
		st := res.Steps[0]
		if st.ReadbackMatch == nil || !*st.ReadbackMatch || st.ReadbackDiffAt != nil {
			t.Fatalf("replace_text %s: readback must match, got %+v (near %q)", tc.sel, st, st.ReadbackNear)
		}
		got, _ := h.Eval(ctx, tc.check)
		if s, _ := got.(string); strings.TrimRight(s, "\n") != strings.TrimRight(tc.want, "\n") {
			t.Fatalf("replace_text %s: page holds %q, want %q", tc.sel, got, tc.want)
		}
	}

	// An editor that rewrites inserted text must surface the mismatch and where it starts.
	res, err := ai.ExecuteDOMBatch(ctx, -1, []BrowserActOp{{Op: "replace_text", Selector: "#ac", Value: "print(x)"}})
	if err != nil || !res.OK {
		t.Fatalf("replace_text on auto-closing editor: err=%v steps=%+v", err, res.Steps)
	}
	st := res.Steps[0]
	if st.ReadbackMatch == nil || *st.ReadbackMatch || st.ReadbackDiffAt == nil || *st.ReadbackDiffAt != 6 ||
		!strings.Contains(st.ReadbackNear, "print()x)") {
		t.Fatalf(
			"auto-close rewrite must report readback_match=false at offset 6, got %+v near=%q",
			st,
			st.ReadbackNear,
		)
	}

	// Password fields are never a replace_text target.
	res, _ = ai.ExecuteDOMBatch(ctx, -1, []BrowserActOp{{Op: "replace_text", Selector: "#pw", Value: "x"}})
	if res.OK || len(res.Steps) != 1 || !strings.Contains(res.Steps[0].Error, "not editable") {
		t.Fatalf("replace_text on a password field must fail, got %+v", res.Steps)
	}
	if got, _ := h.Eval(ctx, `document.getElementById('pw').value`); got != "secret" {
		t.Fatalf("password field changed: %v", got)
	}

	// A plain button is neither editable nor an editor root: fail without clicking it.
	res, _ = ai.ExecuteDOMBatch(ctx, -1, []BrowserActOp{{Op: "replace_text", Selector: "#btn", Value: "x"}})
	if res.OK || len(res.Steps) != 1 || !strings.Contains(res.Steps[0].Error, "not editable") {
		t.Fatalf("replace_text on a button must fail as not editable, got %+v", res.Steps)
	}
	if got, _ := h.Eval(ctx, `String(window.__clicked||0)`); got != "0" {
		t.Fatalf("replace_text must not click a non-editor target, __clicked=%v", got)
	}
}

func TestBrowserActRealChromeClickBlocksSensitiveFields(t *testing.T) {
	ctx, h, ai := startChromeOnPage(t, `<!doctype html><html><body>
		<label id="pw-lbl" for="pw">
			<span id="pw-lbl-txt">Password</span>
			<x-lbl id="sh-lbl-host"></x-lbl>
			<a id="forgot" href="#reset"
				onclick="event.preventDefault();window.__forgot=(window.__forgot||0)+1">Forgot?</a>
			<input id="rem" type="checkbox" onclick="window.__rem=(window.__rem||0)+1">
		</label>
		<input id="pw" type="password"
			onclick="window.__pw=(window.__pw||0)+1"
			onfocus="window.__pwFocus=(window.__pwFocus||0)+1">
		<label id="pin-wrap">
			<span id="pin-txt">PIN</span>
			<input id="pin" type="password"
				onclick="window.__pin=(window.__pin||0)+1"
				onfocus="window.__pinFocus=(window.__pinFocus||0)+1">
			<button id="show-pw" type="button"
				onclick="window.__show=(window.__show||0)+1">Show</button>
		</label>
		<div id="pw-host" style="width:180px;height:32px"></div>
		<input id="cc" type="text" autocomplete="section-pay cc-number"
			onclick="window.__cc=(window.__cc||0)+1">
		<input id="otp" type="text" autocomplete="one-time-code"
			onclick="window.__otp=(window.__otp||0)+1">
		<iframe id="xpay" sandbox srcdoc='<input id="xpw" type="password">'
			width="220" height="60"
			onclick="window.__xpay=(window.__xpay||0)+1"></iframe>
		<button id="save" onclick="window.__save=(window.__save||0)+1">Save</button>
		<label id="cb-lbl" for="cb">Agree</label>
		<input id="cb" type="checkbox" onclick="window.__cb=(window.__cb||0)+1">
		<div style="cursor:pointer" onclick="window.__card=(window.__card||0)+1">Choose Seat</div>
		<script>
			document.getElementById('sh-lbl-host').attachShadow({ mode: 'open' }).innerHTML =
				'<span id="sh-lbl-txt">Shadow Password</span>';
			document.getElementById('pw-host').attachShadow({
				mode: 'open',
				delegatesFocus: true,
			}).innerHTML =
				'<input id="sh-pw" type="password" ' +
				'onclick="window.__shPw=(window.__shPw||0)+1" ' +
				'onfocus="window.__shPwFocus=(window.__shPwFocus||0)+1">';
		</script>
	</body></html>`)

	// Direct sensitive targets, bound labels (including child spans and shadow
	// descendants), delegatesFocus shadow hosts, and select-on-label fallbacks
	// must all be rejected before focus or click events fire.
	blocked := []BrowserActOp{
		{Op: "click", Selector: "#pw"},
		{Op: "click", Selector: "#cc"},
		{Op: "click", Selector: "#otp"},
		{Op: "click", Selector: "#xpay"},
		{Op: "click", Selector: "#pw-lbl"},
		{Op: "click", Selector: "#pw-lbl-txt"},
		{Op: "click", Selector: "#pin-wrap"},
		{Op: "click", Selector: "#pin-txt"},
		{Op: "click", Selector: "#sh-lbl-txt"},
		{Op: "click", Selector: "#pw-host"},
		{Op: "select", Selector: "#pw-lbl", Value: "x"},
		{Op: "select", Selector: "#pw-lbl-txt", Value: "x"},
	}
	for _, op := range blocked {
		res, err := ai.ExecuteDOMBatch(ctx, -1, []BrowserActOp{op})
		if err != nil {
			t.Fatalf("ExecuteDOMBatch(%+v): %v", op, err)
		}
		if res.OK || len(res.Steps) != 1 ||
			!strings.Contains(res.Steps[0].Error, "protected password or payment field") {
			t.Fatalf(
				"action on sensitive target %+v must be blocked, got ok=%v steps=%+v",
				op, res.OK, res.Steps,
			)
		}
	}
	const sensExpr = `String(window.__pw||0)+'|'+String(window.__pwFocus||0)+'|'+` +
		`String(window.__pin||0)+'|'+String(window.__pinFocus||0)+'|'+` +
		`String(window.__shPw||0)+'|'+String(window.__shPwFocus||0)+'|'+` +
		`String(window.__cc||0)+'|'+String(window.__otp||0)+'|'+String(window.__xpay||0)`
	if got, _ := h.Eval(ctx, sensExpr); got != "0|0|0|0|0|0|0|0|0" {
		t.Fatalf("blocked actions must not focus or click sensitive elements, got %v", got)
	}

	// Normal controls and interactive descendants inside sensitive labels
	// (<a href>, <button>, non-sensitive <input>) must remain clickable.
	res, err := ai.ExecuteDOMBatch(ctx, -1, []BrowserActOp{
		{Op: "click", Selector: "#save"},
		{Op: "click", Selector: "#cb-lbl"},
		{Op: "click", Text: "Choose Seat"},
		{Op: "click", Selector: "#forgot"},
		{Op: "click", Selector: "#show-pw"},
		{Op: "click", Selector: "#rem"},
	})
	if err != nil || !res.OK || res.Completed != 6 {
		t.Fatalf("normal clicks regressed: err=%v res=%+v", err, res.Steps)
	}
	const okExpr = `String(window.__save||0)+'|'+String(window.__cb||0)+'|'+` +
		`String(document.getElementById('cb').checked)+'|'+String(window.__card||0)+'|'+` +
		`String(window.__forgot||0)+'|'+String(window.__show||0)+'|'+` +
		`String(window.__rem||0)+'|'+String(document.getElementById('rem').checked)`
	if got, _ := h.Eval(ctx, okExpr); got != "1|1|true|1|1|1|1|true" {
		t.Fatalf("normal clicks did not fire cleanly, got %v", got)
	}
	if got, _ := h.Eval(ctx, sensExpr); got != "0|0|0|0|0|0|0|0|0" {
		t.Fatalf("allowed interactive controls inside labels must not activate sensitive fields, got %v", got)
	}
}
