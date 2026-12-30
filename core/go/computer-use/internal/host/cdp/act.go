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
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	browserActMaxOps          = 20
	browserActMaxOpTimeout    = 8 * time.Second
	browserActMaxBatchTimeout = 20 * time.Second
	browserActMaxOutputBytes  = 8192
	browserActMaxDOMItems     = 100
	maxValidationErrors       = 20
	maxValidationMessageRunes = 160
	browserActMaxReplaceBytes = 64 * 1024
)

// BrowserActOp describes one user-equivalent DOM operation executed in a batch
// over an attached loopback Chrome DevTools Protocol session.
type BrowserActOp struct {
	Op        string `json:"op"`
	Selector  string `json:"selector,omitempty"`
	Text      string `json:"text,omitempty"`
	Value     string `json:"value,omitempty"`
	Nth       int    `json:"nth,omitempty"`
	TimeoutMs int    `json:"timeout_ms,omitempty"`
}

// BrowserActStepResult records the outcome of one op inside ExecuteDOMBatch.
type BrowserActStepResult struct {
	Index  int    `json:"index"`
	Op     string `json:"op"`
	OK     bool   `json:"ok"`
	Target string `json:"target,omitempty"`
	Error  string `json:"error,omitempty"`
	// Readback fields report replace_text: editors may auto-indent or auto-close brackets on insert.
	ReadbackMatch  *bool  `json:"readback_match,omitempty"`
	ReadbackDiffAt *int   `json:"readback_first_diff,omitempty"`
	ReadbackNear   string `json:"readback_near,omitempty"`

	clickAt *domPoint
}

type domPoint struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// BrowserActResult captures the batch execution summary plus compact updated
// page URL, title, visible text diff, and interactive DOM controls (<= 8KB).
type BrowserActResult struct {
	OK         bool                   `json:"ok"`
	Completed  int                    `json:"completed"`
	Total      int                    `json:"total"`
	Error      string                 `json:"error,omitempty"`
	Steps      []BrowserActStepResult `json:"steps"`
	URL        string                 `json:"url"`
	Title      string                 `json:"title"`
	URLChanged bool                   `json:"url_changed,omitempty"`
	TextDiff   string                 `json:"text_diff,omitempty"`
	DOM        []InspectedDOMItem     `json:"dom,omitempty"`
	// ValidationErrors survives the size clamp; it is how the model sees why a form did not submit.
	ValidationErrors []ValidationError `json:"validation_errors,omitempty"`
}

// ValidateBrowserActOp checks that op is a supported user-equivalent DOM action
// with bounded arguments.
func ValidateBrowserActOp(op BrowserActOp) (BrowserActOp, error) {
	op.Op = strings.ToLower(strings.TrimSpace(op.Op))
	if op.Op == "wait" || op.Op == "sleep" {
		op.Op = "wait_for"
	}
	op.Selector = strings.TrimSpace(op.Selector)
	op.Text = strings.TrimSpace(op.Text)
	if op.Nth < 0 {
		op.Nth = 0
	}
	if op.TimeoutMs < 0 {
		op.TimeoutMs = 0
	} else if op.TimeoutMs > int(browserActMaxOpTimeout/time.Millisecond) {
		op.TimeoutMs = int(browserActMaxOpTimeout / time.Millisecond)
	}
	switch op.Op {
	case "fill":
		if op.Selector == "" && op.Text == "" {
			return op, errors.New("fill requires selector or text")
		}
	case "click":
		if op.Selector == "" && op.Text == "" {
			return op, errors.New("click requires selector or text")
		}
	case "select":
		if op.Selector == "" && op.Text == "" {
			return op, errors.New("select requires selector or text")
		}
		if strings.TrimSpace(op.Value) == "" {
			return op, errors.New("select requires non-empty value")
		}
	case "press":
		if strings.TrimSpace(op.Value) == "" {
			return op, errors.New("press requires key name in value (e.g. Enter, Tab, Escape)")
		}
	case "wait_for":
		// When selector/text are omitted, wait_for acts as a brief bounded settle
		// sleep (default 400ms, max 2000ms) instead of hard-failing the batch.
		if op.Selector == "" && op.Text == "" {
			if op.TimeoutMs <= 0 {
				op.TimeoutMs = 400
			} else if op.TimeoutMs > 2000 {
				op.TimeoutMs = 2000
			}
		} else if op.TimeoutMs <= 0 {
			op.TimeoutMs = 3000
		}
	case "scroll":
		// Optional selector/text (defaults to window), optional value (direction or px).
	case "replace_text":
		if op.Selector == "" && op.Text == "" {
			return op, errors.New("replace_text requires selector or text")
		}
		if len(op.Value) > browserActMaxReplaceBytes {
			return op, fmt.Errorf(
				"replace_text value is %d bytes (max %d); split it or write the file directly",
				len(op.Value),
				browserActMaxReplaceBytes,
			)
		}
	default:
		return op, fmt.Errorf(
			"unsupported browser_act op %q (want fill|click|select|press|wait_for|scroll|replace_text)",
			op.Op,
		)
	}
	return op, nil
}

// ExecuteDOMBatch executes a validated batch of user-equivalent DOM interactions
// in a single CDP page session, dispatching React/Vue/vanilla-compatible native
// input/change/mouse/keyboard events, stopping on the first error, and returning
// a compact updated URL, text diff, and interactive DOM summary (<= 8KB).
func (a *AttachedInspector) ExecuteDOMBatch(
	ctx context.Context,
	tabIdx int,
	ops []BrowserActOp,
) (BrowserActResult, error) {
	if a == nil {
		return BrowserActResult{}, errors.New("nil AttachedInspector")
	}
	if len(ops) == 0 {
		return BrowserActResult{}, errors.New("browser_act requires at least one op")
	}
	if len(ops) > browserActMaxOps {
		return BrowserActResult{}, fmt.Errorf(
			"browser_act accepts at most %d ops per call (got %d); split the batch",
			browserActMaxOps,
			len(ops),
		)
	}
	validated := make([]BrowserActOp, len(ops))
	for i, op := range ops {
		v, err := ValidateBrowserActOp(op)
		if err != nil {
			return BrowserActResult{}, fmt.Errorf("op[%d]: %w", i, err)
		}
		validated[i] = v
	}

	batchCtx, batchCancel := context.WithTimeout(ctx, browserActMaxBatchTimeout)
	defer batchCancel()

	tab, err := a.pickTarget(batchCtx, tabIdx)
	if err != nil {
		return BrowserActResult{}, err
	}
	// pickTarget falls back to the first tab when none reports visible; never mutate a tab nobody asked for or can see.
	if tab.Index != tabIdx && !tab.Visible {
		return BrowserActResult{}, errors.New(
			"no visible Chrome tab found; bring the browser window to the front or pass tab_index from browser_inspect(action='tabs')",
		)
	}
	a.mu.Lock()
	sw, sh := a.screenW, a.screenH
	a.mu.Unlock()

	res := BrowserActResult{
		Total: len(validated),
		Steps: make([]BrowserActStepResult, 0, len(validated)),
		URL:   tab.URL,
		Title: tab.Title,
	}

	err = a.withPageSession(batchCtx, tab.TargetID, func(sid string) error {
		beforeURL, _ := a.evalReadOnlyString(batchCtx, sid, "window.location.href || ''")
		if beforeURL != "" {
			res.URL = beforeURL
		}
		beforeText, _ := a.evalReadOnlyString(
			batchCtx,
			sid,
			`(document.body && document.body.innerText ? document.body.innerText : '').replace(/\r/g,'').slice(0, 4000)`,
		)

		mutatedAny := false
		allOK := true
		for idx, op := range validated {
			opTimeout := browserActMaxOpTimeout
			if op.Op == "wait_for" && op.TimeoutMs > 0 {
				opTimeout = time.Duration(op.TimeoutMs)*time.Millisecond + 500*time.Millisecond
				if opTimeout > browserActMaxOpTimeout {
					opTimeout = browserActMaxOpTimeout
				}
			}
			opCtx, opCancel := context.WithTimeout(batchCtx, opTimeout)
			stepRes := a.execSingleDOMOp(opCtx, sid, idx, op)
			opCancel()
			res.Steps = append(res.Steps, stepRes)
			if !stepRes.OK {
				allOK = false
				res.Error = fmt.Sprintf(
					"op[%d] %s failed: %s (check returned dom[] sel/text hints or scroll first)",
					idx,
					op.Op,
					stepRes.Error,
				)
				break
			}
			res.Completed++
			if op.Op != "wait_for" {
				mutatedAny = true
			}
		}
		res.OK = allOK

		if mutatedAny && batchCtx.Err() == nil {
			select {
			case <-time.After(30 * time.Millisecond):
			case <-batchCtx.Done():
			}
		}

		// Capture updated URL, title, visible text diff, and compact DOM controls.
		metaRaw, metaErr := a.evalReadOnlyString(
			batchCtx,
			sid,
			`JSON.stringify({url: window.location.href || '', title: document.title || '', text: (document.body && document.body.innerText ? document.body.innerText : '').replace(/\r/g,'').slice(0, 4000)})`,
		)
		if metaErr == nil && metaRaw != "" {
			var meta struct {
				URL   string `json:"url"`
				Title string `json:"title"`
				Text  string `json:"text"`
			}
			if json.Unmarshal([]byte(metaRaw), &meta) == nil {
				if meta.URL != "" {
					res.URLChanged = beforeURL != "" && meta.URL != beforeURL
					res.URL = meta.URL
				}
				if meta.Title != "" {
					res.Title = meta.Title
				}
				res.TextDiff = computeCompactTextDiff(beforeText, meta.Text, 1200)
			}
		}

		if domItems, domErr := a.evalCompactDOM(batchCtx, sid, browserActMaxDOMItems, sw, sh); domErr == nil {
			res.DOM = domItems
		}
		res.ValidationErrors = a.evalValidationErrors(batchCtx, sid)
		return nil
	})
	if err != nil {
		a.invalidateVisibleTargetCache()
		return res, err
	}
	if res.URLChanged {
		a.invalidateVisibleTargetCache()
	}
	res = clampBrowserActResultSize(res, browserActMaxOutputBytes)
	return res, nil
}

func (a *AttachedInspector) execSingleDOMOp(
	ctx context.Context,
	sid string,
	idx int,
	op BrowserActOp,
) BrowserActStepResult {
	stepRes := BrowserActStepResult{Index: idx, Op: op.Op}
	if op.Op == "replace_text" {
		return a.execReplaceText(ctx, sid, idx, op)
	}
	if op.Op == "press" {
		if op.Selector != "" || op.Text != "" {
			// Focus target first if specified.
			focusRes := a.evalDOMActionJS(ctx, sid, BrowserActOp{
				Op:       "focus",
				Selector: op.Selector,
				Text:     op.Text,
				Nth:      op.Nth,
			})
			if !focusRes.OK {
				focusRes.Index = idx
				focusRes.Op = "press"
				return focusRes
			}
			stepRes.Target = focusRes.Target
		}
		// Reject key presses when the currently active element (including shadow/iframe) is sensitive.
		checkRes := a.evalDOMActionJS(ctx, sid, BrowserActOp{Op: "press_check"})
		if !checkRes.OK {
			checkRes.Index = idx
			checkRes.Op = "press"
			return checkRes
		}
		if err := a.dispatchKeyPress(ctx, sid, op.Value); err != nil {
			stepRes.Error = err.Error()
			return stepRes
		}
		stepRes.OK = true
		if stepRes.Target == "" {
			stepRes.Target = op.Value
		}
		return stepRes
	}
	if op.Op == "wait_for" {
		if op.Selector == "" && op.Text == "" {
			sleepDur := time.Duration(op.TimeoutMs) * time.Millisecond
			if sleepDur <= 0 {
				sleepDur = 400 * time.Millisecond
			} else if sleepDur > 2000*time.Millisecond {
				sleepDur = 2000 * time.Millisecond
			}
			select {
			case <-time.After(sleepDur):
				stepRes.OK = true
				stepRes.Target = fmt.Sprintf("sleep(%dms)", sleepDur.Milliseconds())
				return stepRes
			case <-ctx.Done():
				stepRes.Error = ctx.Err().Error()
				return stepRes
			}
		}
		deadline := time.Now().Add(time.Duration(op.TimeoutMs) * time.Millisecond)
		for {
			check := a.evalDOMActionJS(ctx, sid, op)
			if check.OK {
				check.Index = idx
				return check
			}
			if time.Now().After(deadline) || ctx.Err() != nil {
				stepRes.Error = fmt.Sprintf(
					"wait_for timed out after %dms (selector=%q text=%q)",
					op.TimeoutMs,
					op.Selector,
					op.Text,
				)
				return stepRes
			}
			select {
			case <-time.After(100 * time.Millisecond):
			case <-ctx.Done():
				stepRes.Error = ctx.Err().Error()
				return stepRes
			}
		}
	}
	out := a.evalDOMActionJS(ctx, sid, op)
	out.Index = idx
	return out
}

func (a *AttachedInspector) dispatchKeyPress(ctx context.Context, sid, rawKey string) error {
	key, code, vk := normalizeCDPKeySpec(rawKey)
	paramsDown := map[string]any{
		"type":                  "keyDown",
		"key":                   key,
		"code":                  code,
		"windowsVirtualKeyCode": vk,
		"nativeVirtualKeyCode":  vk,
	}
	if key == "Enter" {
		paramsDown["text"] = "\r"
	} else if len(key) == 1 {
		paramsDown["text"] = key
	}
	if _, err := a.call(ctx, sid, "Input.dispatchKeyEvent", paramsDown); err != nil {
		return err
	}
	paramsUp := map[string]any{
		"type":                  "keyUp",
		"key":                   key,
		"code":                  code,
		"windowsVirtualKeyCode": vk,
		"nativeVirtualKeyCode":  vk,
	}
	_, err := a.call(ctx, sid, "Input.dispatchKeyEvent", paramsUp)
	return err
}

// execReplaceText focuses an editable target (clicking non-editable editor roots so
// their hidden textarea or contenteditable takes focus), selects all with the
// platform shortcut, inserts the text as trusted input, and reads it back.
func (a *AttachedInspector) execReplaceText(
	ctx context.Context,
	sid string,
	idx int,
	op BrowserActOp,
) BrowserActStepResult {
	res := a.evalDOMActionJS(ctx, sid, op)
	res.Index = idx
	if !res.OK {
		return res
	}
	if res.clickAt != nil {
		if err := a.dispatchClickAt(ctx, sid, res.clickAt.X, res.clickAt.Y); err != nil {
			res.OK, res.Error = false, "focus click failed: "+err.Error()
			return res
		}
		verify := op
		verify.Op = "replace_verify"
		res = a.evalDOMActionJS(ctx, sid, verify)
		res.Index, res.Op = idx, op.Op
		if !res.OK {
			return res
		}
	}
	fail := func(err error) BrowserActStepResult {
		res.OK, res.Error = false, err.Error()
		return res
	}
	mod := 2 // Ctrl
	// The browser's platform decides the shortcut; it can differ from the Go host behind a forwarded CDP port.
	if mac, _ := a.evalReadOnlyString(ctx, sid, `/Mac/i.test(navigator.platform || '')`); mac == "true" {
		mod = 4 // Meta
	}
	keyA := map[string]any{
		"key":                   "a",
		"code":                  "KeyA",
		"windowsVirtualKeyCode": 65,
		"nativeVirtualKeyCode":  65,
		"modifiers":             mod,
	}
	down := map[string]any{"type": "rawKeyDown", "commands": []string{"selectAll"}}
	up := map[string]any{"type": "keyUp"}
	for k, v := range keyA {
		down[k], up[k] = v, v
	}
	if _, err := a.call(ctx, sid, "Input.dispatchKeyEvent", down); err != nil {
		return fail(err)
	}
	if _, err := a.call(ctx, sid, "Input.dispatchKeyEvent", up); err != nil {
		return fail(err)
	}
	_, _ = a.evalReadOnlyString(ctx, sid, selectAllActiveElementExpr)
	if op.Value == "" {
		if err := a.dispatchKeyPress(ctx, sid, "Delete"); err != nil {
			return fail(err)
		}
	} else if _, err := a.call(ctx, sid, "Input.insertText", map[string]any{"text": op.Value}); err != nil {
		return fail(err)
	}
	raw, err := a.evalReadOnlyString(ctx, sid, replaceReadbackExpr)
	var rb struct {
		OK   bool   `json:"ok"`
		Src  string `json:"src"`
		Text string `json:"text"`
	}
	match, diffAt := false, 0
	if err == nil && json.Unmarshal([]byte(raw), &rb) == nil && rb.OK {
		match, diffAt, res.ReadbackNear = compareReadback(op.Value, rb.Text, rb.Src == "view")
	}
	res.ReadbackMatch = &match
	if !match {
		res.ReadbackDiffAt = &diffAt
	}
	return res
}

// compareReadback compares inserted and read-back text after normalizing line
// endings, non-breaking and zero-width spaces and trailing whitespace; on a
// mismatch it returns the first differing rune offset and the read-back text
// around it. Editor view text (hidden-input editors) also drops digit-only
// lines on both sides, since line-number gutters render inside the view.
func compareReadback(want, got string, viewText bool) (bool, int, string) {
	norm := func(s string) []rune {
		s = strings.NewReplacer("\r\n", "\n", "\u00a0", " ", "\u200b", "").Replace(s)
		if viewText {
			lines := strings.Split(s, "\n")
			kept := lines[:0]
			for _, l := range lines {
				if t := strings.TrimSpace(l); t == "" || strings.Trim(t, "0123456789") != "" {
					kept = append(kept, l)
				}
			}
			s = strings.Join(kept, "\n")
		}
		return []rune(strings.TrimRight(s, " \t\n"))
	}
	w, g := norm(want), norm(got)
	i := 0
	for i < len(w) && i < len(g) && w[i] == g[i] {
		i++
	}
	if i == len(w) && i == len(g) {
		return true, -1, ""
	}
	return false, i, string(g[max(0, i-20):min(len(g), i+60)])
}

func (a *AttachedInspector) dispatchClickAt(ctx context.Context, sid string, x, y float64) error {
	for _, typ := range []string{"mouseMoved", "mousePressed", "mouseReleased"} {
		p := map[string]any{"type": typ, "x": x, "y": y}
		if typ != "mouseMoved" {
			p["button"], p["clickCount"] = "left", 1
		}
		if _, err := a.call(ctx, sid, "Input.dispatchMouseEvent", p); err != nil {
			return err
		}
	}
	return nil
}

// replaceReadbackExpr reads the focused editor's content: a visible input or
// textarea value, the contenteditable host text, or for a hidden proxy input
// (code editors) the text of its nearest visible ancestor of editor size.
const replaceReadbackExpr = `(() => {
	let a = document.activeElement;
	for (let i = 0; a && i < 12; i++) {
		if (a.shadowRoot && a.shadowRoot.activeElement) { a = a.shadowRoot.activeElement; continue; }
		if (a.tagName === 'IFRAME') {
			try { const fa = a.contentDocument && a.contentDocument.activeElement; if (fa) { a = fa; continue; } } catch (_) {}
		}
		break;
	}
	function vis(n, minW, minH) {
		const st = ((n.ownerDocument && n.ownerDocument.defaultView) || window).getComputedStyle(n);
		if (!st || st.display === 'none' || st.visibility === 'hidden' || parseFloat(st.opacity) === 0) return false;
		const r = n.getBoundingClientRect();
		return r.width >= minW && r.height >= minH;
	}
	const cap = 140000;
	if (!a) return JSON.stringify({ ok: false });
	if ((a.tagName === 'INPUT' || a.tagName === 'TEXTAREA') && vis(a, 4, 4)) return JSON.stringify({ ok: true, src: 'value', text: String(a.value).slice(0, cap) });
	if (a.isContentEditable) {
		let h = a;
		while (h.parentElement && h.parentElement.isContentEditable) h = h.parentElement;
		return JSON.stringify({ ok: true, src: 'content', text: String(h.innerText).slice(0, cap) });
	}
	for (let p = a.parentElement || (a.getRootNode && a.getRootNode().host); p; p = p.parentElement || (p.getRootNode && p.getRootNode().host)) {
		if (vis(p, 40, 16)) return JSON.stringify({ ok: true, src: 'view', text: String(p.innerText).slice(0, cap) });
	}
	return JSON.stringify({ ok: false });
})()`

func normalizeCDPKeySpec(raw string) (key, code string, vk int) {
	k := strings.TrimSpace(raw)
	switch strings.ToLower(k) {
	case "enter", "return":
		return "Enter", "Enter", 13
	case "tab":
		return "Tab", "Tab", 9
	case "escape", "esc":
		return "Escape", "Escape", 27
	case "backspace":
		return "Backspace", "Backspace", 8
	case "delete", "del":
		return "Delete", "Delete", 46
	case "space", " ":
		return " ", "Space", 32
	case "arrowdown", "down":
		return "ArrowDown", "ArrowDown", 40
	case "arrowup", "up":
		return "ArrowUp", "ArrowUp", 38
	case "arrowleft", "left":
		return "ArrowLeft", "ArrowLeft", 37
	case "arrowright", "right":
		return "ArrowRight", "ArrowRight", 39
	case "home":
		return "Home", "Home", 36
	case "end":
		return "End", "End", 35
	case "pagedown":
		return "PageDown", "PageDown", 34
	case "pageup":
		return "PageUp", "PageUp", 33
	default:
		if len(k) == 1 {
			ch := strings.ToUpper(k)[0]
			return k, "Key" + string(ch), int(ch)
		}
		return k, k, 0
	}
}

func (a *AttachedInspector) evalDOMActionJS(ctx context.Context, sid string, op BrowserActOp) BrowserActStepResult {
	opJSON, _ := json.Marshal(op)
	expr := fmt.Sprintf(`(() => { try {
		const op = %s;
		function isVisible(el, win) {
			if (!el) return false;
			const st = win.getComputedStyle(el);
			if (!st || st.display === 'none' || st.visibility === 'hidden' || parseFloat(st.opacity) === 0) return false;
			const r = el.getBoundingClientRect();
			return r.width >= 1 && r.height >= 1;
		}
		function getLabelText(el, doc) {
			let lbl = '';
			if (el.id) {
				try {
					const l = doc.querySelector('label[for="' + CSS.escape(el.id) + '"]');
					if (l) lbl = (l.innerText || l.textContent || '').trim();
				} catch (_) {}
			}
			if (!lbl && el.closest) {
				const p = el.closest('label');
				if (p) lbl = (p.innerText || p.textContent || '').trim();
			}
			return [
				el.getAttribute && el.getAttribute('aria-label') || '',
				lbl,
				el.getAttribute && el.getAttribute('placeholder') || '',
				el.getAttribute && el.getAttribute('title') || '',
				el.innerText || el.textContent || '',
				el.getAttribute && el.getAttribute('name') || '',
				el.id || ''
			].join(' ').replace(/\s+/g, ' ').trim();
		}
		function collectRoots(doc) {
			const roots = [doc];
			for (let i = 0; i < roots.length && roots.length < 30; i++) {
				const all = roots[i].querySelectorAll('*');
				for (let k = 0; k < all.length && roots.length < 30; k++) {
					if (all[k].shadowRoot) roots.push(all[k].shadowRoot);
				}
			}
			return roots;
		}
		function findMatches(selector, text) {
			const docs = [document];
			const iframes = document.querySelectorAll('iframe');
			for (let i = 0; i < iframes.length && docs.length < 10; i++) {
				try { if (iframes[i].contentDocument) docs.push(iframes[i].contentDocument); } catch (_) {}
			}
			const qText = (text || '').toLowerCase().trim();
			const defaultSel = (op.op === 'fill' || op.op === 'replace_text' || op.op === 'replace_verify')
				? 'input:not([type="button"]):not([type="submit"]):not([type="reset"]):not([type="image"]):not([type="hidden"]),textarea,select,[contenteditable]:not([contenteditable="false"])'
				: 'a[href],button,input,select,textarea,[role="button"],[role="link"],[role="tab"],[role="menuitem"],[role="option"],[role="checkbox"],[role="radio"],[role="combobox"],[role="textbox"],[contenteditable="true"],[tabindex]:not([tabindex="-1"])';
			const exact = [], partial = [];
			for (const doc of docs) {
				const win = doc.defaultView || window;
				const roots = collectRoots(doc);
				for (const root of roots) {
					let nodes = [];
					try {
						let effSel = selector || defaultSel;
						if (selector && /input\s*\[\s*type\s*=\s*["']?text["']?\s*\]/i.test(selector)) {
							const altSel = selector.replace(/input\s*\[\s*type\s*=\s*["']?text["']?\s*\]/ig, 'input:not([type])');
							effSel = selector + ', ' + altSel;
						}
						nodes = root.querySelectorAll(effSel);
					} catch (e) {
						return { err: 'invalid selector: ' + e.message };
					}
					for (const el of nodes) {
						if (!isVisible(el, win)) continue;
						if (!qText) {
							exact.push({ el, doc, win });
							continue;
						}
						const hay = getLabelText(el, doc).toLowerCase();
						if (!hay) continue;
						const direct = ((el.getAttribute && el.getAttribute('aria-label')) || el.innerText || el.textContent || (el.getAttribute && el.getAttribute('placeholder')) || '').replace(/\s+/g, ' ').trim().toLowerCase();
						if (direct === qText || hay === qText) exact.push({ el, doc, win });
						else if (hay.includes(qText)) partial.push({ el, doc, win });
					}
				}
			}
			let combined = exact.concat(partial);
			// Fallback for role-less clickable cards, custom dropdown items and table
			// rows rendered as <div>/<span>/<li>/<td>; only click/select, since a leaf
			// can never take a fill, a key press or a scroll.
			if (combined.length === 0 && !selector && qText && (op.op === 'click' || op.op === 'select')) {
				const leafSel = 'div,span,li,td,label,p,h1,h2,h3,h4';
				const leafExact = [], leafPartial = [];
				for (const doc of docs) {
					const win = doc.defaultView || window;
					const roots = collectRoots(doc);
					for (const root of roots) {
						const nodes = root.querySelectorAll(leafSel);
						for (const el of nodes) {
							if (!isVisible(el, win)) continue;
							const txt = (el.innerText || el.textContent || '').replace(/\s+/g, ' ').trim();
							if (!txt || txt.length > 160) continue;
							const low = txt.toLowerCase();
							if (!low.includes(qText)) continue;
							// Skip wrapper containers that have a smaller visible child with the same text.
							let hasTighterChild = false;
							for (const ch of el.children || []) {
								if (!isVisible(ch, win)) continue;
								const ct = (ch.innerText || ch.textContent || '').replace(/\s+/g, ' ').trim().toLowerCase();
								if (ct && ct.includes(qText)) { hasTighterChild = true; break; }
							}
							if (hasTighterChild) continue;
							const r = el.getBoundingClientRect();
							const area = r.width * r.height;
							const ptr = (win.getComputedStyle(el).cursor === 'pointer') ? 0 : 1;
							const rec = { el, doc, win, ptr, area };
							if (low === qText) leafExact.push(rec);
							else leafPartial.push(rec);
						}
					}
				}
				const cmp = (a, b) => (a.ptr - b.ptr) || (a.area - b.area);
				leafExact.sort(cmp);
				leafPartial.sort(cmp);
				combined = leafExact.concat(leafPartial);
			}
			return { list: combined };
		}
		function descEl(el, doc) {
			const tag = (el.tagName || '').toLowerCase();
			const t = getLabelText(el, doc).slice(0, 60);
			return tag + (t ? '(' + t + ')' : '');
		}
		function deepActive() {
			let a = document.activeElement;
			for (let i = 0; a && i < 12; i++) {
				if (a.shadowRoot && a.shadowRoot.activeElement) { a = a.shadowRoot.activeElement; continue; }
				if (a.tagName === 'IFRAME' || a.tagName === 'FRAME') {
					try { const fa = a.contentDocument && a.contentDocument.activeElement; if (fa) { a = fa; continue; } } catch (_) {}
				}
				break;
			}
			return a;
		}
		function isSensitiveField(n) {
			if (!n) return false;
			const tag = (n.tagName || '').toLowerCase();
			if (tag === 'iframe' || tag === 'frame') {
				// Fail closed on cross-origin frames whose contentDocument is inaccessible.
				try {
					if (!n.contentDocument) return true;
				} catch (_) {
					return true;
				}
			}
			const typ = (tag === 'input') ? String(n.type || (typeof n.getAttribute === 'function' ? n.getAttribute('type') : '') || '').toLowerCase() : '';
			if (tag === 'input' && typ === 'password') return true;
			const ac = (typeof n.getAttribute === 'function' ? String(n.getAttribute('autocomplete') || '') : '').toLowerCase().trim();
			if (ac !== '' && ac.split(/\s+/).some(tk => tk.startsWith('cc-') || tk === 'one-time-code' || tk === 'current-password' || tk === 'new-password')) {
				return true;
			}
			return false;
		}
		function isInteractiveContent(n) {
			if (!n || !n.tagName) return false;
			const t = n.tagName.toLowerCase();
			if (t === 'button' || t === 'select' || t === 'textarea' || t === 'details' || t === 'summary') return true;
			if (t === 'a' && typeof n.hasAttribute === 'function' && n.hasAttribute('href')) return true;
			if (t === 'input' && String(n.type || '').toLowerCase() !== 'hidden') return true;
			if ((t === 'audio' || t === 'video') && typeof n.hasAttribute === 'function' && n.hasAttribute('controls')) return true;
			return false;
		}
		function hasSensitiveShadowDelegate(n) {
			if (!n || !n.shadowRoot || !n.shadowRoot.delegatesFocus) return false;
			for (const child of n.shadowRoot.querySelectorAll('*')) {
				if (isSensitiveField(child) || hasSensitiveShadowDelegate(child)) return true;
			}
			return false;
		}
		// Checks indirect sensitive targets (delegatesFocus shadow hosts and bound <label> ancestors);
		// callers pair this with isSensitiveField(el) so static branch checks in cdp_test.go stay explicit.
		function activatesSensitiveControl(el) {
			if (!el) return false;
			if (hasSensitiveShadowDelegate(el)) return true;
			for (let cur = el, depth = 0; cur && depth < 64; depth++) {
				if (cur.tagName) {
					if (cur.tagName.toLowerCase() === 'label') {
						return !!(cur.control && isSensitiveField(cur.control));
					}
					if (isInteractiveContent(cur)) return false;
				}
				cur = cur.parentElement || (typeof cur.getRootNode === 'function' && cur.getRootNode().host) || null;
			}
			return false;
		}
		function setReactNativeValue(el, val) {
			const proto = el.tagName === 'TEXTAREA'
				? window.HTMLTextAreaElement.prototype
				: el.tagName === 'SELECT'
					? window.HTMLSelectElement.prototype
					: window.HTMLInputElement.prototype;
			const desc = Object.getOwnPropertyDescriptor(proto, 'value');
			const prev = el.value;
			if (desc && typeof desc.set === 'function') {
				desc.set.call(el, val);
			} else {
				el.value = val;
			}
			if (el._valueTracker) {
				el._valueTracker.setValue(prev);
			}
		}

		if (op.op === 'press_check') {
			const act = deepActive();
			if (isSensitiveField(act)) {
				const actDoc = (act && act.ownerDocument) || document;
				return JSON.stringify({ ok: false, error: 'protected password or payment field cannot receive key presses automatically: ' + descEl(act, actDoc) });
			}
			return JSON.stringify({ ok: true, target: act ? descEl(act, act.ownerDocument || document) : '' });
		}

		if (op.op === 'wait_for') {
			if (op.selector) {
				const found = findMatches(op.selector, op.text);
				if (found.err) return JSON.stringify({ ok: false, error: found.err });
				if (found.list && found.list.length > 0) {
					return JSON.stringify({ ok: true, target: descEl(found.list[0].el, found.list[0].doc) });
				}
				return JSON.stringify({ ok: false, error: 'not found' });
			}
			const bodyTxt = ((document.body && document.body.innerText) || '').toLowerCase();
			if (bodyTxt.includes((op.text || '').toLowerCase())) {
				return JSON.stringify({ ok: true, target: 'text:' + op.text.slice(0, 40) });
			}
			return JSON.stringify({ ok: false, error: 'text not visible yet' });
		}

		if (op.op === 'scroll') {
			const val = String(op.value || 'down').trim().toLowerCase();
			let dx = 0, dy = 500;
			if (val === 'up') dy = -500;
			else if (val === 'down' || val === '') dy = 500;
			else if (val === 'left') { dx = -500; dy = 0; }
			else if (val === 'right') { dx = 500; dy = 0; }
			else if (!isNaN(Number(val))) { dy = Number(val); }
			if (op.selector || op.text) {
				const found = findMatches(op.selector, op.text);
				if (found.err) return JSON.stringify({ ok: false, error: found.err });
				if (!found.list || !found.list[op.nth || 0]) return JSON.stringify({ ok: false, error: 'scroll target not found' });
				const item = found.list[op.nth || 0];
				item.el.scrollBy(dx, dy);
				return JSON.stringify({ ok: true, target: descEl(item.el, item.doc) });
			}
			window.scrollBy(dx, dy);
			return JSON.stringify({ ok: true, target: 'window(' + dx + ',' + dy + ')' });
		}

		const found = findMatches(op.selector, op.text);
		if (found.err) return JSON.stringify({ ok: false, error: found.err });
		const idx = op.nth || 0;
		if (!found.list || found.list.length <= idx) {
			return JSON.stringify({ ok: false, error: 'element not found (selector=' + (op.selector || '') + ', text=' + (op.text || '') + ', nth=' + idx + ')' });
		}
		const { el, doc, win } = found.list[idx];
		if (el.disabled || (el.getAttribute && el.getAttribute('aria-disabled') === 'true')) {
			return JSON.stringify({ ok: false, error: 'element is disabled: ' + descEl(el, doc) });
		}
		if (typeof el.scrollIntoView === 'function') {
			el.scrollIntoView({ block: 'center', inline: 'center' });
		}
		const targetDesc = descEl(el, doc);

		if (op.op === 'replace_text' || op.op === 'replace_verify') {
			if (isSensitiveField(el)) {
				return JSON.stringify({ ok: false, error: 'protected password or payment field is not editable automatically: ' + targetDesc });
			}
			const isEditable = (n) => {
				if (!n || n.disabled || n.readOnly || isSensitiveField(n)) return false;
				if (n.isContentEditable || n.tagName === 'TEXTAREA') return true;
				// Password and payment/OTP fields are excluded: replace_text is for visible text, never secrets.
				return n.tagName === 'INPUT' && ['text', 'search', 'email', 'url', 'tel', 'number'].includes(String(n.type || 'text').toLowerCase());
			};
			const focusedInside = () => {
				const a = deepActive();
				return isEditable(a) && (a === el || el.contains(a) || (!!el.shadowRoot && el.shadowRoot.contains(a)));
			};
			const editorSel = 'textarea, input, [contenteditable]:not([contenteditable="false"])';
			const inner = (el.querySelector && el.querySelector(editorSel)) || (el.shadowRoot && el.shadowRoot.querySelector(editorSel));
			if (!isEditable(el) && inner && isSensitiveField(inner)) {
				return JSON.stringify({ ok: false, error: 'protected password or payment field is not editable automatically: ' + targetDesc });
			}
			const preActive = deepActive();
			if (preActive && isSensitiveField(preActive) && (preActive === el || el.contains(preActive) || (!!el.shadowRoot && el.shadowRoot.contains(preActive)))) {
				return JSON.stringify({ ok: false, error: 'protected password or payment field is not editable automatically: ' + targetDesc });
			}
			if (isEditable(el)) {
				if (typeof el.focus === 'function') el.focus();
			} else if (!inner) {
				return JSON.stringify({ ok: false, error: 'element is not editable and contains no editor (target the input, textarea, contenteditable or editor root): ' + targetDesc });
			} else if (!focusedInside()) {
				if (op.op === 'replace_text') {
					// Editor roots focus their hidden textarea or contenteditable on a real click; Go sends a trusted one here.
					const r = el.getBoundingClientRect();
					let x = r.left + r.width / 2, y = r.top + r.height / 2;
					for (let w = win; w && w !== window && w.frameElement; w = w.parent) {
						const fr = w.frameElement.getBoundingClientRect();
						x += fr.left; y += fr.top;
					}
					return JSON.stringify({ ok: true, target: targetDesc, click: { x, y } });
				}
				if (isEditable(inner) && typeof inner.focus === 'function') inner.focus();
			}
			if (isSensitiveField(deepActive())) {
				return JSON.stringify({ ok: false, error: 'protected password or payment field is not editable automatically: ' + targetDesc });
			}
			if (!focusedInside()) {
				return JSON.stringify({ ok: false, error: 'element is not editable and holds no editor that takes focus on click: ' + targetDesc });
			}
			return JSON.stringify({ ok: true, target: targetDesc });
		}
		if (op.op === 'focus') {
			if (isSensitiveField(el)) {
				return JSON.stringify({ ok: false, error: 'protected password or payment field cannot be focused automatically: ' + targetDesc });
			}
			if (typeof el.focus === 'function') el.focus();
			// press dispatches to whatever holds focus, so a non-focusable target must fail instead of leaking the key.
			const root = el.getRootNode ? el.getRootNode() : doc;
			const active = root && root.activeElement;
			if (isSensitiveField(active) || isSensitiveField(deepActive())) {
				return JSON.stringify({ ok: false, error: 'protected password or payment field cannot be focused automatically: ' + targetDesc });
			}
			if (!active || (active !== el && !el.contains(active))) {
				return JSON.stringify({ ok: false, error: 'element is not focusable (click it instead, or target an input): ' + targetDesc });
			}
			return JSON.stringify({ ok: true, target: targetDesc });
		}
		if (op.op === 'click') {
			if (isSensitiveField(el) || activatesSensitiveControl(el)) {
				return JSON.stringify({ ok: false, error: 'protected password or payment field cannot be clicked automatically: ' + targetDesc });
			}
			if (typeof el.focus === 'function') el.focus();
			if (isSensitiveField(deepActive())) {
				try { const a = deepActive(); if (a && typeof a.blur === 'function') a.blur(); } catch (_) {}
				return JSON.stringify({ ok: false, error: 'protected password or payment field cannot be clicked automatically: ' + targetDesc });
			}
			for (const evType of ['pointerdown', 'mousedown', 'pointerup', 'mouseup']) {
				el.dispatchEvent(new MouseEvent(evType, { bubbles: true, cancelable: true, view: win }));
			}
			el.click();
			return JSON.stringify({ ok: true, target: targetDesc });
		}
		if (op.op === 'fill') {
			if (isSensitiveField(el)) {
				return JSON.stringify({ ok: false, error: 'protected password or payment field cannot be filled automatically: ' + targetDesc });
			}
			if (!el.isContentEditable && !['INPUT', 'TEXTAREA', 'SELECT'].includes(el.tagName)) {
				return JSON.stringify({ ok: false, error: 'element is not editable (use click or select): ' + targetDesc });
			}
			if (typeof el.focus === 'function') el.focus();
			const val = String(op.value || '');
			const tag = (el.tagName || '').toLowerCase();
			const typ = (tag === 'input') ? String(el.type || '').toLowerCase() : '';
			if (tag === 'input' && (typ === 'checkbox' || typ === 'radio')) {
				const wantChecked = !(val.toLowerCase() === 'false' || val === '0' || val.toLowerCase() === 'off' || val.toLowerCase() === 'unchecked');
				if (!!el.checked !== wantChecked) {
					el.click();
				}
				return JSON.stringify({ ok: true, target: targetDesc + '=' + String(!!el.checked) });
			}
			if (el.isContentEditable) {
				el.textContent = val;
			} else {
				setReactNativeValue(el, val);
			}
			try {
				el.dispatchEvent(new InputEvent('input', { bubbles: true, cancelable: true, inputType: 'insertText', data: val }));
			} catch (_) {
				el.dispatchEvent(new Event('input', { bubbles: true }));
			}
			el.dispatchEvent(new Event('change', { bubbles: true }));
			return JSON.stringify({ ok: true, target: targetDesc });
		}
		if (op.op === 'select') {
			if (isSensitiveField(el) || activatesSensitiveControl(el)) {
				return JSON.stringify({ ok: false, error: 'protected password or payment field cannot be selected automatically: ' + targetDesc });
			}
			const want = String(op.value || '').trim();
			const wantLow = want.toLowerCase();
			if (el.tagName === 'SELECT' && el.options) {
				let picked = -1;
				for (let i = 0; i < el.options.length; i++) {
					const opt = el.options[i];
					if (opt.value === want || (opt.text || '').trim().toLowerCase() === wantLow) {
						picked = i;
						break;
					}
				}
				if (picked < 0) {
					for (let i = 0; i < el.options.length; i++) {
						const opt = el.options[i];
						if ((opt.text || '').toLowerCase().includes(wantLow) || (opt.value || '').toLowerCase().includes(wantLow)) {
							picked = i;
							break;
						}
					}
				}
				if (picked < 0) {
					return JSON.stringify({ ok: false, error: 'option not found: ' + want + ' in ' + targetDesc });
				}
				setReactNativeValue(el, el.options[picked].value);
				el.selectedIndex = picked;
				el.dispatchEvent(new Event('input', { bubbles: true }));
				el.dispatchEvent(new Event('change', { bubbles: true }));
				return JSON.stringify({ ok: true, target: targetDesc + '=' + (el.options[picked].text || el.options[picked].value).trim() });
			}
			// Custom combobox/listbox fallback: click to open, then click matching option.
			el.click();
			// Rank real options over bare list items and exact over partial text, so unrelated nav <li> never wins.
			let best = null, bestRank = 4, bestText = '';
			for (const o of doc.querySelectorAll('[role="option"],[role="menuitem"],li')) {
				if (!isVisible(o, win)) continue;
				const ot = (o.innerText || o.textContent || '').trim().toLowerCase();
				if (!ot.includes(wantLow)) continue;
				const rank = (o.matches('[role="option"],[role="menuitem"]') ? 0 : 2) + (ot === wantLow ? 0 : 1);
				if (rank < bestRank) { best = o; bestRank = rank; bestText = ot; }
			}
			if (best) {
				if (isSensitiveField(best) || activatesSensitiveControl(best)) {
					return JSON.stringify({ ok: false, error: 'protected password or payment field cannot be selected automatically: ' + descEl(best, doc) });
				}
				best.click();
				return JSON.stringify({ ok: true, target: targetDesc + '=' + bestText.slice(0, 40) });
			}
			return JSON.stringify({ ok: false, error: 'custom option not found: ' + want + ' for ' + targetDesc });
		}
		return JSON.stringify({ ok: false, error: 'unknown op: ' + op.op });
	} catch (e) {
		return JSON.stringify({ ok: false, error: 'DOM action failed: ' + String((e && e.message) || e) });
	} })()`, string(opJSON))

	raw, err := a.evalReadOnlyString(ctx, sid, expr)
	if err != nil {
		return BrowserActStepResult{Op: op.Op, OK: false, Error: err.Error()}
	}
	var parsed struct {
		OK     bool      `json:"ok"`
		Target string    `json:"target"`
		Error  string    `json:"error"`
		Click  *domPoint `json:"click"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return BrowserActStepResult{Op: op.Op, OK: false, Error: "invalid DOM action response: " + err.Error()}
	}
	return BrowserActStepResult{
		Op:      op.Op,
		OK:      parsed.OK,
		Target:  parsed.Target,
		Error:   parsed.Error,
		clickAt: parsed.Click,
	}
}

func (a *AttachedInspector) evalCompactDOM(
	ctx context.Context,
	sid string,
	maxItems, sw, sh int,
) ([]InspectedDOMItem, error) {
	expr := fmt.Sprintf(`(() => {
		const maxN = %d;
		const sw = (window.screen && window.screen.width) || %d;
		const sh = (window.screen && window.screen.height) || %d;
		const sx = (typeof window.screenX === 'number' ? window.screenX : 0);
		const sy = (typeof window.screenY === 'number' ? window.screenY : 0);
		const chromeTop = Math.max(0, (window.outerHeight || window.innerHeight || sh) - (window.innerHeight || sh));
		const chromeLeft = Math.max(0, Math.round(((window.outerWidth || window.innerWidth || sw) - (window.innerWidth || sw)) / 2));
		const sel = 'a[href],button,input,select,textarea,[role="button"],[role="link"],[role="tab"],[role="menuitem"],[role="option"],[role="checkbox"],[role="radio"],[role="combobox"],[role="textbox"],[contenteditable="true"]';
		const visibleOut = [];
		const offscreenFormOut = [];
		const nodes = document.querySelectorAll(sel);
		for (let i = 0; i < nodes.length && (visibleOut.length + offscreenFormOut.length) < maxN * 2; i++) {
			const el = nodes[i];
			const tag = el.tagName.toLowerCase();
			const typ = (tag === 'input') ? (el.type || 'text') : '';
			if (tag === 'input' && typ === 'hidden') continue;
			const st = window.getComputedStyle(el);
			if (!st || st.display === 'none' || st.visibility === 'hidden' || parseFloat(st.opacity) === 0 || st.pointerEvents === 'none') continue;
			const r = el.getBoundingClientRect();
			if (r.width < 2 || r.height < 2) continue;
			const vx = r.left + r.width / 2, vy = r.top + r.height / 2;
			const isOffscreen = (vy < 0 || vy > window.innerHeight || vx < 0 || vx > window.innerWidth);
			const isFormCtrl = (tag === 'input' || tag === 'select' || tag === 'textarea' || (tag === 'button' && el.type === 'submit') || (el.closest && !!el.closest('form')));
			if (isOffscreen && !isFormCtrl) continue;
			const text = (el.getAttribute('aria-label') || el.innerText || el.textContent || el.getAttribute('placeholder') || '').replace(/\s+/g, ' ').trim().slice(0, 80);
			const ac = String(el.getAttribute('autocomplete') || '').toLowerCase().trim();
			const redactVal = (tag === 'input' && typ === 'password') || (ac !== '' && ac.split(/\s+/).some(tk => tk.startsWith('cc-') || tk === 'one-time-code' || tk === 'current-password' || tk === 'new-password'));
			const val = (tag === 'input' || tag === 'textarea' || tag === 'select') ? (redactVal ? '***' : String(el.value || '').slice(0, 60)) : '';
			let selHint = '';
			if (el.id && /^[A-Za-z_][A-Za-z0-9_-]{0,50}$/.test(el.id)) selHint = '#' + el.id;
			else if (el.getAttribute('data-testid')) selHint = '[data-testid="' + el.getAttribute('data-testid').replace(/"/g, '\\"') + '"]';
			else if (el.getAttribute('name') && /^[A-Za-z_][A-Za-z0-9_.\-\[\]]{0,50}$/.test(el.getAttribute('name'))) selHint = tag + '[name="' + el.getAttribute('name') + '"]';
			const item = {
				idx: 0, tag, role: el.getAttribute('role') || '', type: typ, sel: selHint, text, value: val, disabled: !!el.disabled,
				x: Math.max(0, Math.min(1000, Math.round(((sx + chromeLeft + vx) / sw) * 1000))),
				y: Math.max(0, Math.min(1000, Math.round(((sy + chromeTop + vy) / sh) * 1000))),
				w: Math.max(1, Math.min(1000, Math.round((r.width / sw) * 1000))),
				h: Math.max(1, Math.min(1000, Math.round((r.height / sh) * 1000)))
			};
			if (isOffscreen) item.offscreen = true;
			if (tag === 'input' && (typ === 'checkbox' || typ === 'radio')) item.checked = !!el.checked;
			if (tag === 'select' && el.options) {
				const opts = [];
				for (let j = 0; j < el.options.length && j < 12; j++) {
					const ot = String(el.options[j].text || el.options[j].value || '').trim().slice(0, 40);
					if (ot) opts.push(ot);
				}
				if (opts.length > 0) item.options = opts;
			}
			if (isOffscreen) offscreenFormOut.push(item);
			else visibleOut.push(item);
		}
		const out = visibleOut.concat(offscreenFormOut).slice(0, maxN);
		for (let i = 0; i < out.length; i++) out[i].idx = i;
		return JSON.stringify(out);
	})()`, maxItems, sw, sh)
	val, err := a.evalReadOnlyString(ctx, sid, expr)
	if err != nil {
		return nil, err
	}
	var items []InspectedDOMItem
	if err := json.Unmarshal([]byte(val), &items); err != nil {
		return nil, err
	}
	return items, nil
}

// validationErrorsExpr reads visible validation state: native :invalid controls,
// aria-invalid / aria-errormessage fields (message from their linked error text),
// then free-standing role=alert / aria-live=assertive text not already reported.
const validationErrorsExpr = `(() => {
	const maxN = %d, maxMsg = %d;
	const out = [], seenKey = new Set(), seenMsg = new Set(), usedTargets = new Set(), doneEls = new Set();
	function clip(s, n) {
		s = String(s || '').replace(/\s+/g, ' ').trim();
		return s.length > n ? s.slice(0, n - 1) + '\u2026' : s;
	}
	function vis(el) {
		if (!el || !el.getBoundingClientRect) return false;
		const win = (el.ownerDocument && el.ownerDocument.defaultView) || window;
		const st = win.getComputedStyle(el);
		if (!st || st.display === 'none' || st.visibility === 'hidden' || parseFloat(st.opacity) === 0) return false;
		const r = el.getBoundingClientRect();
		// Screen-reader-only live regions and route announcers are 1px boxes.
		return r.width > 1 && r.height > 1;
	}
	let userInvalidOK = true;
	try { document.querySelector(':user-invalid'); } catch (_) { userInvalidOK = false; }
	function hint(el) {
		const tag = (el.tagName || '').toLowerCase();
		if (el.id && /^[A-Za-z_][A-Za-z0-9_-]{0,50}$/.test(el.id)) return '#' + el.id;
		const tid = el.getAttribute('data-testid');
		if (tid && tid.length <= 50) return '[data-testid="' + tid.replace(/"/g, '\\"') + '"]';
		const nm = el.getAttribute('name');
		if (nm && /^[A-Za-z_][A-Za-z0-9_.\-\[\]]{0,50}$/.test(nm)) return tag + '[name="' + nm + '"]';
		const role = el.getAttribute('role');
		return role && role.length <= 30 ? tag + '[role="' + role.replace(/"/g, '') + '"]' : tag;
	}
	function linkedText(el, attr) {
		const ids = (el.getAttribute(attr) || '').trim();
		if (!ids) return '';
		const root = el.getRootNode ? el.getRootNode() : el.ownerDocument;
		const parts = [];
		for (const id of ids.split(/\s+/).slice(0, 4)) {
			const t = (root && root.getElementById ? root.getElementById(id) : null) || el.ownerDocument.getElementById(id);
			if (!t || !vis(t)) continue;
			const txt = clip(t.innerText || t.textContent, maxMsg);
			if (txt) { parts.push(txt); usedTargets.add(t); }
		}
		return parts.join(' ');
	}
	function label(el) {
		let l = el.getAttribute('aria-label') || '';
		if (!l && el.labels && el.labels.length) l = el.labels[0].innerText || el.labels[0].textContent || '';
		if (!l) l = el.getAttribute('placeholder') || el.getAttribute('name') || el.getAttribute('title') || '';
		return clip(l, 60);
	}
	function add(el, lbl, msg) {
		msg = clip(msg, maxMsg);
		const key = msg.toLowerCase() + '|' + lbl.toLowerCase();
		if (!msg || out.length >= maxN || seenKey.has(key)) return;
		seenKey.add(key);
		seenMsg.add(msg.toLowerCase());
		out.push({ sel: clip(hint(el), 80), label: lbl, message: msg });
	}
	const roots = [document];
	for (const f of document.querySelectorAll('iframe')) {
		if (roots.length >= 10) break;
		try { if (f.contentDocument) roots.push(f.contentDocument); } catch (_) {}
	}
	for (let i = 0; i < roots.length && roots.length < 30; i++) {
		const all = roots[i].querySelectorAll('*');
		for (let k = 0; k < all.length && roots.length < 30; k++) if (all[k].shadowRoot) roots.push(all[k].shadowRoot);
	}
	for (const root of roots) {
		for (const el of root.querySelectorAll(':invalid, [aria-invalid="true"], [aria-errormessage]')) {
			if (out.length >= maxN) break;
			if (doneEls.has(el) || !vis(el)) continue;
			doneEls.add(el);
			// form and fieldset also match :invalid but carry no message of their own.
			let nativeMsg = el.willValidate && typeof el.validationMessage === 'string' ? el.validationMessage : '';
			// An untouched empty required field is not an error until an edit or a submit attempt (:user-invalid).
			if (nativeMsg && userInvalidOK && !el.matches(':user-invalid') && !String(el.value || '')) nativeMsg = '';
			const invalid = el.getAttribute('aria-invalid') === 'true' || !!nativeMsg;
			let msg = linkedText(el, 'aria-errormessage');
			if (!msg && invalid) msg = linkedText(el, 'aria-describedby') || nativeMsg || 'marked invalid';
			if (msg) add(el, label(el), msg);
		}
	}
	for (const root of roots) {
		for (const el of root.querySelectorAll('[role="alert"], [aria-live="assertive"]')) {
			if (out.length >= maxN) break;
			if (usedTargets.has(el) || !vis(el)) continue;
			const msg = clip(el.innerText || el.textContent, maxMsg);
			if (msg && !seenMsg.has(msg.toLowerCase())) add(el, '', msg);
		}
	}
	return JSON.stringify(out);
})()`

// evalValidationErrors returns up to maxValidationErrors visible validation
// messages, or nil when the page has none or the read fails.
func (a *AttachedInspector) evalValidationErrors(ctx context.Context, sid string) []ValidationError {
	raw, err := a.evalReadOnlyString(
		ctx,
		sid,
		fmt.Sprintf(validationErrorsExpr, maxValidationErrors, maxValidationMessageRunes),
	)
	if err != nil {
		return nil
	}
	var items []ValidationError
	if json.Unmarshal([]byte(raw), &items) != nil {
		return nil
	}
	out := items[:0]
	for _, it := range items {
		// Page-controlled strings: re-clamp in Go so a hostile page cannot bloat the result.
		it.Message = clampRunes(strings.TrimSpace(it.Message), maxValidationMessageRunes)
		it.Label = clampRunes(it.Label, 60)
		it.Selector = clampRunes(it.Selector, 80)
		if it.Message != "" && len(out) < maxValidationErrors {
			out = append(out, it)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func clampRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func computeCompactTextDiff(before, after string, maxChars int) string {
	beforeLines := map[string]bool{}
	for _, l := range strings.Split(before, "\n") {
		if t := strings.TrimSpace(l); t != "" {
			beforeLines[t] = true
		}
	}
	var added []string
	seen := map[string]bool{}
	for _, l := range strings.Split(after, "\n") {
		t := strings.TrimSpace(l)
		if t == "" || beforeLines[t] || seen[t] {
			continue
		}
		seen[t] = true
		added = append(added, "+ "+t)
	}
	if len(added) == 0 {
		return ""
	}
	joined := strings.Join(added, "\n")
	if len(joined) > maxChars {
		return joined[:maxChars-14] + "...[truncated]"
	}
	return joined
}

func clampBrowserActResultSize(res BrowserActResult, maxBytes int) BrowserActResult {
	fits := func() bool {
		b, err := json.Marshal(res)
		return err != nil || len(b) <= maxBytes
	}
	if fits() {
		return res
	}
	// Drop the lowest-priority DOM items first (offscreen, then navigation-style, latest first); validation_errors are never dropped.
	dom := append([]InspectedDOMItem(nil), res.DOM...)
	for prio := 0; prio <= 2 && len(dom) > 0; prio++ {
		for i := len(dom) - 1; i >= 0; i-- {
			if domItemPriority(dom[i]) != prio {
				continue
			}
			dom = append(dom[:i], dom[i+1:]...)
			res.DOM = dom
			if fits() {
				return res
			}
		}
	}
	res.DOM = nil
	if len(res.TextDiff) > 400 {
		res.TextDiff = res.TextDiff[:400] + "...[truncated]"
	}
	if fits() {
		return res
	}
	// Only escaped or multibyte page text gets here: shorten entries, then drop the tail as a last resort.
	verrs := append([]ValidationError(nil), res.ValidationErrors...)
	for i := range verrs {
		verrs[i].Label = ""
		verrs[i].Message = clampRunes(verrs[i].Message, 80)
	}
	res.ValidationErrors = verrs
	for len(res.ValidationErrors) > 1 && !fits() {
		res.ValidationErrors = res.ValidationErrors[:len(res.ValidationErrors)-1]
	}
	return res
}

// domItemPriority ranks compact DOM items for trimming: 0 offscreen, 1 links and
// other non-form controls, 2 visible form controls and buttons.
func domItemPriority(it InspectedDOMItem) int {
	if it.Offscreen {
		return 0
	}
	switch it.Tag {
	case "input", "select", "textarea", "button":
		return 2
	}
	switch it.Role {
	case "textbox", "combobox", "checkbox", "radio", "button":
		return 2
	}
	return 1
}

// ParseBrowserActOps parses a loosely-typed JSON/map slice from LLM tool arguments
// into strongly typed BrowserActOp entries.
func ParseBrowserActOps(raw any) ([]BrowserActOp, error) {
	slice, ok := raw.([]any)
	if !ok || len(slice) == 0 {
		return nil, errors.New("ops must be a non-empty array")
	}
	out := make([]BrowserActOp, 0, len(slice))
	for i, item := range slice {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("ops[%d] must be an object", i)
		}
		op := BrowserActOp{
			Op:       asStr(m["op"]),
			Selector: asStr(m["selector"]),
			Text:     asStr(m["text"]),
			Value:    asStr(m["value"]),
		}
		if _, hasValue := m["value"]; !hasValue && strings.EqualFold(strings.TrimSpace(op.Op), "replace_text") {
			// The model sometimes names the content "text"; with a selector that is unambiguous, without one it would wipe the field.
			if op.Selector == "" {
				return nil, fmt.Errorf(
					"ops[%d]: replace_text needs value (the full new content) and a selector or text target",
					i,
				)
			}
			op.Value, op.Text = op.Text, ""
		}
		if v, ok := m["nth"]; ok {
			op.Nth = asIntVal(v)
		}
		if v, ok := m["timeout_ms"]; ok {
			op.TimeoutMs = asIntVal(v)
		}
		out = append(out, op)
	}
	return out, nil
}

func asStr(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case bool:
		return strconv.FormatBool(x)
	default:
		return ""
	}
}

func asIntVal(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(x))
		return n
	default:
		return 0
	}
}
