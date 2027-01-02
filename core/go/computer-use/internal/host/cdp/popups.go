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

	"github.com/google/adk-recipes/core/go/computer-use/internal/desktop"
)

// OpenPopups lists the visible menus, lists, dialogs and floating panels of the
// active tab with their controls, in one eval. Live regions such as toasts are left out.
func (a *AttachedInspector) OpenPopups(ctx context.Context) ([]desktop.Popup, error) {
	tab, err := a.pickTarget(ctx, -1)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	sw, sh := a.screenW, a.screenH
	a.mu.Unlock()
	var popups []desktop.Popup
	err = a.withPageSession(ctx, tab.TargetID, func(sid string) error {
		val, e := a.evalReadOnlyString(ctx, sid, fmt.Sprintf(openPopupsJS, sw, sh))
		if e != nil {
			return e
		}
		return json.Unmarshal([]byte(val), &popups)
	})
	return popups, err
}

// The coordinate mapping matches InspectDecisionSnapshot.
const openPopupsJS = `(() => {
	const rawSW = (window.screen && window.screen.width) || %d;
	const rawSH = (window.screen && window.screen.height) || %d;
	const vw = window.innerWidth || rawSW, vh = window.innerHeight || rawSH;
	const headless = (vw > rawSW || vh > rawSH || navigator.webdriver === true);
	const sw = headless ? vw : rawSW, sh = headless ? vh : rawSH;
	const left = headless ? 0 : (window.screenX || 0) + Math.max(0, Math.round(((window.outerWidth || vw) - vw) / 2));
	const top = headless ? 0 : (window.screenY || 0) + Math.max(0, (window.outerHeight || vh) - vh);
	const box = (r) => ({
		x: Math.round((left + r.left + r.width / 2) / sw * 1000), y: Math.round((top + r.top + r.height / 2) / sh * 1000),
		w: Math.max(1, Math.round(r.width / sw * 1000)), h: Math.max(1, Math.round(r.height / sh * 1000))
	});
	const clean = (s) => String(s || '').replace(/\s+/g, ' ').trim();
	const semantic = '[role="menu"],[role="listbox"],[role="dialog"],[role="alertdialog"],[aria-modal="true"],dialog[open],[popover]';
	const control = 'a[href],button,input:not([type="hidden"]),select,textarea,[role="button"],[role="link"],[role="tab"],[role^="menuitem"],[role="option"],[role="gridcell"],[role="treeitem"],[role="checkbox"],[role="radio"],[role="switch"],[role="combobox"],[role="textbox"],[contenteditable="true"]';
	const live = '[role="status"],[role="alert"],[role="log"],[aria-live="polite"],[aria-live="assertive"]';
	const styles = new Map();
	const styleOf = (el) => {
		let cs = styles.get(el);
		if (!cs) styles.set(el, cs = window.getComputedStyle(el));
		return cs;
	};
	const parentOf = (el) => el.parentElement || (el.getRootNode && el.getRootNode().host) || null;
	const shown = (el, r) => {
		if (r.width < 4 || r.height < 4 || r.right < 0 || r.bottom < 0 || r.left > vw || r.top > vh) return false;
		const cs = styleOf(el);
		return cs.display !== 'none' && cs.visibility !== 'hidden' && cs.pointerEvents !== 'none' && parseFloat(cs.opacity || '1') >= 0.05;
	};
	const kindOf = (el) => {
		if (el.matches(semantic)) {
			const role = el.getAttribute('role');
			if (role === 'menu' || role === 'listbox') return role;
			if (role || el.tagName === 'DIALOG' || el.getAttribute('aria-modal')) return 'dialog';
			return el.matches(':popover-open') ? 'popup' : '';
		}
		const cs = styleOf(el);
		if ((cs.position !== 'absolute' && cs.position !== 'fixed') || !(parseInt(cs.zIndex, 10) > 0)) return '';
		const r = el.getBoundingClientRect();
		return r.width * r.height <= 0.6 * vw * vh ? 'popup' : '';
	};
	const owners = new Map();
	const ownerOf = (el) => {
		if (!el || el === document.body || el === document.documentElement) return null;
		if (owners.has(el)) return owners.get(el);
		const kind = kindOf(el);
		const own = kind ? { el, kind } : ownerOf(parentOf(el));
		owners.set(el, own);
		return own;
	};
	const roots = [document];
	for (let i = 0; i < roots.length && i < 24; i++) {
		for (const el of roots[i].querySelectorAll('*')) if (el.shadowRoot && roots.length < 24) roots.push(el.shadowRoot);
	}
	const found = new Map();
	const popupFor = (own) => {
		if (found.has(own.el)) return found.get(own.el);
		const r = own.el.getBoundingClientRect();
		const p = own.el.closest(live) || !shown(own.el, r) ? null : Object.assign({ kind: own.kind, controls: [] }, box(r));
		found.set(own.el, p);
		return p;
	};
	for (const root of roots) {
		for (const el of root.querySelectorAll(semantic)) {
			const kind = kindOf(el);
			if (kind) popupFor({ el, kind });
		}
		for (const el of root.querySelectorAll(control)) {
			const own = ownerOf(parentOf(el));
			const p = own && popupFor(own);
			if (!p || p.controls.length >= 60) continue;
			const outer = parentOf(el) && parentOf(el).closest(control);
			if (outer && own.el.contains(outer) && outer !== own.el) continue;
			const r = el.getBoundingClientRect();
			const field = el.isContentEditable || el.matches('textarea,input:not([type="button"]):not([type="submit"]):not([type="checkbox"]):not([type="radio"])');
			const label = clean(el.getAttribute('aria-label') || el.innerText || el.placeholder || el.title || (field ? 'text field' : '')).slice(0, 80);
			if (!label || !shown(el, r)) continue;
			p.controls.push(Object.assign({ label, role: clean(el.getAttribute('role') || (field ? 'textbox' : el.tagName)).toLowerCase() }, box(r)));
		}
	}
	return JSON.stringify(Array.from(found.values()).filter(Boolean));
})()`
