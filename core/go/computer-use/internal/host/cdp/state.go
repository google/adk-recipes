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
	"strings"
)

// DefaultMaxStateControls caps read-only browser state snapshots so form diffs stay fast and compact.
const DefaultMaxStateControls = 150

// BrowserControlState captures the read-only rendered state of one form or
// stateful interactive DOM control on a visible browser page.
type BrowserControlState struct {
	ID           string `json:"id,omitempty"`
	Name         string `json:"name,omitempty"`
	Tag          string `json:"tag"`
	Role         string `json:"role,omitempty"`
	Type         string `json:"type,omitempty"`
	Autocomplete string `json:"autocomplete,omitempty"`
	Label        string `json:"label,omitempty"`
	Value        string `json:"value,omitempty"`
	Checked      *bool  `json:"checked,omitempty"`
	AriaSelected string `json:"aria_selected,omitempty"`
	AriaPressed  string `json:"aria_pressed,omitempty"`
	AriaChecked  string `json:"aria_checked,omitempty"`
	AriaExpanded string `json:"aria_expanded,omitempty"`
	AriaCurrent  string `json:"aria_current,omitempty"`
	Disabled     bool   `json:"disabled,omitempty"`
}

// BrowserLiveRegion captures text from a visible status, alert, or aria-live element.
type BrowserLiveRegion struct {
	Role string `json:"role,omitempty"` // "alert", "status", or "live"
	Text string `json:"text"`
}

// BrowserStateSnapshot is a compact read-only snapshot of a browser tab's form,
// selection, and live-region state taken via CDP without mutating the page.
type BrowserStateSnapshot struct {
	URL         string                `json:"url"`
	Title       string                `json:"title"`
	Controls    []BrowserControlState `json:"controls,omitempty"`
	LiveRegions []BrowserLiveRegion   `json:"live_regions,omitempty"`
}

// ShouldRedactControl reports whether a control's value must be redacted (passwords,
// payment card autocomplete fields, or one-time codes).
func ShouldRedactControl(c BrowserControlState) bool {
	if strings.EqualFold(strings.TrimSpace(c.Type), "password") {
		return true
	}
	for _, tok := range strings.Fields(strings.ToLower(c.Autocomplete)) {
		if strings.HasPrefix(tok, "cc-") || tok == "one-time-code" || tok == "current-password" ||
			tok == "new-password" {
			return true
		}
	}
	return false
}

// RedactControlValue returns "<redacted>" for non-empty sensitive control values.
func RedactControlValue(c BrowserControlState) string {
	if ShouldRedactControl(c) {
		if c.Value != "" {
			return "<redacted>"
		}
		return ""
	}
	return c.Value
}

// InspectState returns a compact read-only snapshot of form, selection, and
// live-region state for the visible (or indexed) Chrome tab without mutating the page.
func (a *AttachedInspector) InspectState(
	ctx context.Context,
	tabIdx int,
	maxControls int,
) (BrowserStateSnapshot, error) {
	if maxControls <= 0 || maxControls > 200 {
		maxControls = DefaultMaxStateControls
	}
	var (
		tab InspectedTab
		err error
	)
	if tabIdx < 0 {
		tabs, terr := a.listPageTargets(ctx)
		if terr != nil {
			return BrowserStateSnapshot{}, terr
		}
		if len(tabs) == 0 {
			return BrowserStateSnapshot{}, errors.New("no open Chrome page tabs")
		}
		if len(tabs) == 1 {
			// Skip extra attach/detach visibility probe when only one page tab exists.
			tab = tabs[0]
		} else {
			tab, err = a.pickTarget(ctx, tabIdx)
			if err != nil {
				return BrowserStateSnapshot{}, err
			}
		}
	} else {
		tab, err = a.pickTarget(ctx, tabIdx)
		if err != nil {
			return BrowserStateSnapshot{}, err
		}
	}

	var snap BrowserStateSnapshot
	err = a.withPageSession(ctx, tab.TargetID, func(sid string) error {
		expr := fmt.Sprintf(`(() => {
			const maxN = %d;
			const maxLive = 20;
			const controls = [];
			const liveRegions = [];
			const liveSeen = new Set();
			const seenEls = new Set();

			function cleanText(s, limit) {
				const t = String(s || '').replace(/\s+/g, ' ').trim();
				return t.length > limit ? t.slice(0, limit) : t;
			}

			function labelNodeText(node) {
				let out = '';
				const stack = [node];
				while (stack.length > 0 && out.length < 120) {
					const cur = stack.pop();
					if (!cur) continue;
					if (cur.nodeType === 3) {
						out += ' ' + (cur.nodeValue || '');
					} else if (cur.nodeType === 1) {
						const tag = cur.tagName;
						if (tag === 'SELECT' || tag === 'OPTION' || tag === 'TEXTAREA' || tag === 'INPUT' || tag === 'SCRIPT' || tag === 'STYLE') continue;
						const kids = cur.childNodes;
						for (let i = kids.length - 1; i >= 0; i--) stack.push(kids[i]);
					}
				}
				return cleanText(out, 60);
			}

			function accessibleLabel(el, root) {
				const labelledBy = el.getAttribute('aria-labelledby');
				if (labelledBy) {
					const parts = [];
					const ids = labelledBy.trim().split(/\s+/);
					for (let i = 0; i < ids.length; i++) {
						const target = (root && root.getElementById ? root.getElementById(ids[i]) : null) || document.getElementById(ids[i]);
						if (target) {
							const t = labelNodeText(target);
							if (t) parts.push(t);
						}
					}
					if (parts.length > 0) return cleanText(parts.join(' '), 60);
				}
				const ariaLabel = el.getAttribute('aria-label');
				if (ariaLabel && ariaLabel.trim()) return cleanText(ariaLabel, 60);
				if (el.labels && el.labels.length > 0) {
					const parts = [];
					for (let i = 0; i < el.labels.length; i++) {
						const t = labelNodeText(el.labels[i]);
						if (t) parts.push(t);
					}
					if (parts.length > 0) return cleanText(parts.join(' '), 60);
				}
				const tag = el.tagName.toLowerCase();
				const typ = (tag === 'input') ? String(el.type || 'text').toLowerCase() : '';
				if (tag === 'input' && (typ === 'button' || typ === 'submit' || typ === 'reset')) {
					if (el.value) return cleanText(el.value, 60);
				}
				if (tag !== 'input' && tag !== 'textarea' && tag !== 'select') {
					const txt = cleanText(el.innerText || el.textContent, 60);
					if (txt) return txt;
				}
				return cleanText(el.getAttribute('placeholder') || el.getAttribute('title') || el.getAttribute('name') || el.id || '', 60);
			}

			function shouldRedact(tag, typ, ac) {
				if (tag === 'input' && typ === 'password') return true;
				if (!ac) return false;
				const toks = String(ac).toLowerCase().trim().split(/\s+/);
				for (let i = 0; i < toks.length; i++) {
					const tk = toks[i];
					if (tk.startsWith('cc-') || tk === 'one-time-code' || tk === 'current-password' || tk === 'new-password') return true;
				}
				return false;
			}

			function isVisibleControl(el, win, tag, typ) {
				if (el.hidden || (el.closest && el.closest('[hidden],[aria-hidden="true"]'))) return false;
				const st = win.getComputedStyle(el);
				if (!st || st.display === 'none' || st.visibility === 'hidden') return false;
				if (tag === 'input' && (typ === 'radio' || typ === 'checkbox')) return true;
				if (parseFloat(st.opacity) === 0) return false;
				const r = el.getBoundingClientRect();
				return r.width >= 1 && r.height >= 1;
			}

			const primarySel = 'input:not([type="hidden"]),textarea,select,[role="checkbox"],[role="radio"],[role="switch"],[role="tab"],[role="option"],[role="combobox"],[role="listbox"],[role="slider"],[role="spinbutton"],[role="textbox"],[aria-selected],[aria-pressed],[aria-checked],[aria-expanded],[aria-current]:not([aria-current="false"])';
			const secondarySel = 'button,[role="button"]';
			const liveSel = '[role="alert"],[role="status"],[aria-live]:not([aria-live="off"])';

			function pushControl(el, root, win) {
				if (controls.length >= maxN || seenEls.has(el)) return;
				const tag = el.tagName.toLowerCase();
				const typ = (tag === 'input') ? String(el.type || 'text').toLowerCase() : '';
				if (tag === 'input' && typ === 'hidden') return;
				if (!isVisibleControl(el, win, tag, typ)) return;
				seenEls.add(el);
				const role = (el.getAttribute('role') || '').toLowerCase();
				const ac = (el.getAttribute('autocomplete') || '').trim();
				const item = { tag };
				if (el.id) item.id = String(el.id).slice(0, 80);
				const nm = el.getAttribute('name');
				if (nm) item.name = String(nm).slice(0, 80);
				if (role) item.role = role;
				if (typ) item.type = typ;
				if (ac) item.autocomplete = ac.slice(0, 60);
				const lbl = accessibleLabel(el, root);
				if (lbl) item.label = lbl;

				if (tag === 'select') {
					let val = '';
					if (el.selectedOptions && el.selectedOptions.length > 0) {
						const chosen = [];
						for (let j = 0; j < el.selectedOptions.length && j < 5; j++) {
							chosen.push(cleanText(el.selectedOptions[j].text || el.selectedOptions[j].value, 40));
						}
						val = chosen.join(', ');
					} else if (el.options && el.selectedIndex >= 0 && el.options[el.selectedIndex]) {
						val = cleanText(el.options[el.selectedIndex].text || el.options[el.selectedIndex].value, 60);
					} else {
						val = cleanText(el.value, 60);
					}
					if (shouldRedact(tag, typ, ac)) {
						item.value = val ? '<redacted>' : '';
					} else if (val) {
						item.value = val;
					}
				} else if (tag === 'input' || tag === 'textarea') {
					if (typ === 'checkbox' || typ === 'radio') {
						item.checked = !!el.checked;
					} else {
						const rawVal = String(el.value || '');
						if (shouldRedact(tag, typ, ac)) {
							item.value = rawVal ? '<redacted>' : '';
						} else if (rawVal) {
							item.value = cleanText(rawVal, 80);
						}
					}
				} else if (role === 'textbox' || role === 'combobox' || role === 'spinbutton' || role === 'slider') {
					const av = el.getAttribute('aria-valuetext') || el.getAttribute('aria-valuenow') || '';
					if (shouldRedact(tag, typ, ac)) {
						item.value = av ? '<redacted>' : '';
					} else if (av) {
						item.value = cleanText(av, 80);
					}
				}

				const asel = el.getAttribute('aria-selected');
				if (asel !== null && asel !== '') item.aria_selected = asel;
				const aprs = el.getAttribute('aria-pressed');
				if (aprs !== null && aprs !== '') item.aria_pressed = aprs;
				const achk = el.getAttribute('aria-checked');
				if (achk !== null && achk !== '') item.aria_checked = achk;
				const aexp = el.getAttribute('aria-expanded');
				if (aexp !== null && aexp !== '') item.aria_expanded = aexp;
				const acur = el.getAttribute('aria-current');
				if (acur !== null && acur !== '' && acur !== 'false') item.aria_current = acur;
				if (!!el.disabled || el.getAttribute('aria-disabled') === 'true') item.disabled = true;
				controls.push(item);
			}

			function collectDoc(doc) {
				if (!doc) return;
				const roots = [doc];
				for (let ri = 0; ri < roots.length && roots.length < 30; ri++) {
					const hosts = roots[ri].querySelectorAll('*');
					for (let k = 0; k < hosts.length && k < 2000 && roots.length < 30; k++) {
						if (hosts[k].shadowRoot) roots.push(hosts[k].shadowRoot);
					}
				}
				const win = doc.defaultView || window;
				for (let ri = 0; ri < roots.length && controls.length < maxN; ri++) {
					const found = roots[ri].querySelectorAll(primarySel);
					for (let i = 0; i < found.length && controls.length < maxN; i++) {
						pushControl(found[i], roots[ri], win);
					}
				}
				for (let ri = 0; ri < roots.length && controls.length < maxN; ri++) {
					const found = roots[ri].querySelectorAll(secondarySel);
					for (let i = 0; i < found.length && controls.length < maxN; i++) {
						pushControl(found[i], roots[ri], win);
					}
				}
				for (let ri = 0; ri < roots.length && liveRegions.length < maxLive; ri++) {
					const found = roots[ri].querySelectorAll(liveSel);
					for (let i = 0; i < found.length && liveRegions.length < maxLive; i++) {
						const el = found[i];
						if (el.hidden) continue;
						const st = win.getComputedStyle(el);
						if (!st || st.display === 'none' || st.visibility === 'hidden' || parseFloat(st.opacity) === 0) continue;
						const txt = cleanText(el.innerText || el.textContent, 120);
						if (!txt) continue;
						const rAttr = (el.getAttribute('role') || '').toLowerCase();
						const role = (rAttr === 'alert' || rAttr === 'status') ? rAttr : 'live';
						const key = role + '|' + txt;
						if (liveSeen.has(key)) continue;
						liveSeen.add(key);
						liveRegions.push({ role, text: txt });
					}
				}
				const iframes = doc.querySelectorAll('iframe');
				for (let fi = 0; fi < iframes.length && controls.length < maxN; fi++) {
					try {
						const fdoc = iframes[fi].contentDocument;
						if (fdoc) collectDoc(fdoc);
					} catch (_) {}
				}
			}

			collectDoc(document);
			return JSON.stringify({
				url: String((window.location && window.location.href) || ''),
				title: String(document.title || ''),
				controls,
				live_regions: liveRegions
			});
		})()`, maxControls)
		val, e := a.evalReadOnlyString(ctx, sid, expr)
		if e != nil {
			return e
		}
		return json.Unmarshal([]byte(val), &snap)
	})
	if err != nil {
		return BrowserStateSnapshot{}, err
	}
	if snap.URL == "" {
		snap.URL = tab.URL
	}
	if snap.Title == "" {
		snap.Title = tab.Title
	}
	// Defense-in-depth redaction on the Go side even if JS already redacted.
	for i := range snap.Controls {
		snap.Controls[i].Value = RedactControlValue(snap.Controls[i])
	}
	return snap, nil
}
