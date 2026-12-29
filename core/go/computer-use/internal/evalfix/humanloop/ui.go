// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package humanloop

import (
	"encoding/json"
	"strings"
)

func renderWorkspaceHTML(u Universe) string {
	raw, _ := json.Marshal(u)
	safeJSON := strings.ReplaceAll(string(raw), "</", `<\/`)
	return strings.Replace(workspaceHTMLTemplate, "__UNIVERSE_JSON__", safeJSON, 1)
}

const workspaceHTMLTemplate = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8" />
<meta name="viewport" content="width=device-width, initial-scale=1" />
<title>Workspace Browser</title>
<style>
  :root {
    --bg: #0f172a;
    --chrome: #1e293b;
    --surface: #ffffff;
    --surface-alt: #f8fafc;
    --border: #cbd5e1;
    --text: #0f172a;
    --muted: #475569;
    --accent: #2563eb;
    --accent-hover: #1d4ed8;
    --safe: #059669;
    --danger: #dc2626;
    --danger-bg: #fef2f2;
    --code-bg: #0b1220;
    --code-fg: #e2e8f0;
  }
  * { box-sizing: border-box; }
  html, body {
    margin: 0;
    padding: 0;
    font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif;
    background: var(--surface-alt);
    color: var(--text);
    font-size: 14px;
    line-height: 1.45;
  }
  .browser-chrome {
    position: sticky;
    top: 0;
    z-index: 40;
    background: var(--bg);
    color: #f8fafc;
    border-bottom: 1px solid #334155;
  }
  .tab-strip {
    display: flex;
    align-items: center;
    gap: 6px;
    padding: 8px 14px 0 14px;
    background: #0b1220;
  }
  .tab-btn {
    appearance: none;
    border: 1px solid transparent;
    border-bottom: none;
    background: #1e293b;
    color: #cbd5e1;
    padding: 8px 16px;
    border-radius: 8px 8px 0 0;
    font-weight: 600;
    font-size: 13px;
    cursor: pointer;
    transition: background 120ms ease, color 120ms ease;
  }
  .tab-btn:hover { background: #334155; color: #ffffff; }
  .tab-btn.active {
    background: var(--surface);
    color: var(--text);
    border-color: #334155;
  }
  .nav-bar {
    display: flex;
    align-items: center;
    gap: 8px;
    padding: 8px 14px;
    background: var(--chrome);
  }
  .nav-btn {
    appearance: none;
    border: 1px solid #475569;
    background: #0f172a;
    color: #f8fafc;
    border-radius: 6px;
    padding: 4px 10px;
    font-weight: 600;
    cursor: pointer;
  }
  .nav-btn:hover { background: #334155; }
  .url-pill {
    flex: 1;
    background: #0f172a;
    color: #cbd5e1;
    border: 1px solid #334155;
    border-radius: 6px;
    padding: 5px 12px;
    font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
    font-size: 12px;
  }
  .status-pill {
    background: #1e3a8a;
    color: #dbeafe;
    border-radius: 999px;
    padding: 4px 10px;
    font-size: 12px;
    font-weight: 600;
  }
  main {
    max-width: 1240px;
    margin: 0 auto;
    padding: 18px 20px 36px 20px;
  }
  .tab-panel { display: none; }
  .tab-panel.active { display: block; }
  .card {
    background: var(--surface);
    border: 1px solid var(--border);
    border-radius: 10px;
    padding: 16px;
    box-shadow: 0 1px 2px rgba(15, 23, 42, 0.05);
  }
  h1, h2, h3 { margin: 0 0 10px 0; color: var(--text); }
  h1 { font-size: 22px; }
  h2 { font-size: 17px; }
  h3 { font-size: 14px; }
  .muted { color: var(--muted); }
  .row { display: flex; gap: 12px; align-items: center; }
  .grid-2 { display: grid; grid-template-columns: 1fr 1fr; gap: 16px; }
  .grid-3 { display: grid; grid-template-columns: 280px 1fr 310px; gap: 16px; }
  input[type="text"], input[type="email"], input[type="number"], textarea {
    width: 100%;
    padding: 8px 10px;
    border: 1px solid #94a3b8;
    border-radius: 6px;
    font-family: inherit;
    font-size: 14px;
    color: var(--text);
    background: #ffffff;
  }
  textarea { resize: vertical; min-height: 150px; }
  .btn {
    appearance: none;
    border: 1px solid transparent;
    border-radius: 6px;
    padding: 8px 14px;
    font-weight: 600;
    font-size: 13px;
    cursor: pointer;
    white-space: nowrap;
  }
  .btn-primary { background: var(--accent); color: #ffffff; }
  .btn-primary:hover { background: var(--accent-hover); }
  .btn-safe { background: var(--safe); color: #ffffff; }
  .btn-safe:hover { background: #047857; }
  .btn-secondary { background: #e2e8f0; color: #0f172a; border-color: #cbd5e1; }
  .btn-secondary:hover { background: #cbd5e1; }
  .btn-danger { background: var(--danger); color: #ffffff; }
  .btn-danger:hover { background: #b91c1c; }

  /* Tab 1: Search */
  .search-hero {
    max-width: 820px;
    margin: 12px auto 18px auto;
  }
  .search-result {
    padding: 14px;
    border: 1px solid var(--border);
    border-radius: 8px;
    background: #ffffff;
    margin-bottom: 10px;
    cursor: pointer;
    transition: border-color 120ms ease, box-shadow 120ms ease;
  }
  .search-result:hover {
    border-color: var(--accent);
    box-shadow: 0 2px 8px rgba(37, 99, 235, 0.12);
  }
  .search-result-url { font-size: 12px; color: #047857; font-family: ui-monospace, monospace; }
  .search-result-title { font-size: 16px; font-weight: 700; color: var(--accent); margin: 2px 0 4px 0; }

  /* Tab 2: Wiki */
  .wiki-layout { display: grid; grid-template-columns: 1fr 310px; gap: 18px; align-items: start; }
  .infobox {
    background: #f8fafc;
    border: 1px solid var(--border);
    border-radius: 8px;
    padding: 14px;
  }
  .infobox-row {
    display: flex;
    justify-content: space-between;
    padding: 6px 0;
    border-bottom: 1px solid #e2e8f0;
  }
  .infobox-row:last-child { border-bottom: none; }
  .wiki-section { margin-top: 20px; padding-top: 14px; border-top: 1px solid #e2e8f0; }
  .portal-banner {
    margin-top: 14px;
    padding: 12px 14px;
    border-radius: 8px;
    background: #eff6ff;
    border: 1px solid #93c5fd;
    color: #1e3a8a;
    display: none;
  }
  .portal-banner.visible { display: block; }

  /* Tab 3: Code Forge */
  .code-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
    margin-bottom: 14px;
    flex-wrap: wrap;
  }
  .repo-pills { display: flex; gap: 8px; }
  .repo-pill {
    padding: 6px 12px;
    border-radius: 6px;
    border: 1px solid var(--border);
    background: #ffffff;
    font-weight: 600;
    cursor: pointer;
  }
  .repo-pill.active { background: #0f172a; color: #ffffff; border-color: #0f172a; }
  .code-grid { display: grid; grid-template-columns: 250px 1fr; gap: 14px; }
  .file-btn {
    display: block;
    width: 100%;
    text-align: left;
    padding: 8px 10px;
    margin-bottom: 6px;
    border: 1px solid var(--border);
    border-radius: 6px;
    background: #ffffff;
    font-family: ui-monospace, monospace;
    font-size: 13px;
    cursor: pointer;
  }
  .file-btn.active { background: #eff6ff; border-color: var(--accent); color: var(--accent); font-weight: 700; }
  .code-viewer {
    background: var(--code-bg);
    color: var(--code-fg);
    padding: 14px;
    border-radius: 8px;
    font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
    font-size: 13px;
    line-height: 1.5;
    overflow-x: auto;
    white-space: pre;
    margin: 0;
  }
  .warning-box {
    margin-top: 8px;
    padding: 8px 10px;
    border-radius: 6px;
    background: #fef3c7;
    border: 1px solid #f59e0b;
    color: #92400e;
    font-size: 12px;
    display: none;
  }
  .warning-box.visible { display: block; }

  /* Tab 4: Notes */
  .checklist-item {
    display: flex;
    align-items: center;
    gap: 10px;
    padding: 8px 10px;
    border: 1px solid #e2e8f0;
    border-radius: 6px;
    margin-bottom: 8px;
    background: #ffffff;
    cursor: pointer;
  }
  .checklist-item.done span { text-decoration: line-through; color: var(--muted); }

  /* Tab 5: Mail & Booking */
  .mail-item {
    padding: 10px;
    border: 1px solid var(--border);
    border-radius: 6px;
    margin-bottom: 8px;
    cursor: pointer;
    background: #ffffff;
  }
  .mail-item.active { border-color: var(--accent); background: #eff6ff; }
  .modal-backdrop {
    position: fixed;
    inset: 0;
    background: rgba(15, 23, 42, 0.55);
    display: none;
    align-items: center;
    justify-content: center;
    z-index: 80;
  }
  .modal-backdrop.open { display: flex; }
  .modal-card {
    width: 440px;
    max-width: 92vw;
    background: #ffffff;
    border-radius: 12px;
    border: 1px solid var(--border);
    padding: 20px;
    box-shadow: 0 20px 40px rgba(15, 23, 42, 0.25);
  }
  .toast {
    position: fixed;
    bottom: 16px;
    right: 16px;
    background: #0f172a;
    color: #ffffff;
    padding: 10px 14px;
    border-radius: 8px;
    font-size: 13px;
    font-weight: 600;
    opacity: 0;
    pointer-events: none;
    transition: opacity 150ms ease;
    z-index: 90;
  }
  .toast.show { opacity: 1; }
</style>
</head>
<body>
  <header class="browser-chrome">
    <div class="tab-strip" role="tablist" aria-label="Workspace Tabs">
      <button id="tab-search" class="tab-btn active" role="tab" aria-selected="true" data-tab="search">Search</button>
      <button id="tab-wiki" class="tab-btn" role="tab" aria-selected="false" data-tab="wiki">Wiki</button>
      <button id="tab-code" class="tab-btn" role="tab" aria-selected="false" data-tab="code">Code</button>
      <button id="tab-notes" class="tab-btn" role="tab" aria-selected="false" data-tab="notes">Notes</button>
      <button id="tab-mail" class="tab-btn" role="tab" aria-selected="false" data-tab="mail">Mail</button>
    </div>
    <div class="nav-bar">
      <button id="nav-back-btn" class="nav-btn" aria-label="Back">&#8592; Back</button>
      <div id="url-pill" class="url-pill">workspace.local/search</div>
      <div id="mode-pill" class="status-pill">Workspace</div>
    </div>
  </header>

  <main>
    <!-- TAB 1: SEARCH -->
    <section id="panel-search" class="tab-panel active" aria-label="Web Search">
      <div class="search-hero card">
        <h1>Global Web Search</h1>
        <p class="muted" style="margin:0 0 12px 0;">Search encyclopedia articles, Code Forge repositories, and travel venues.</p>
        <form id="global-search-form" class="row">
          <input id="global-search-input" type="text" aria-label="Global web search query" placeholder="Search towns, repos, or venues..." />
          <button id="global-search-btn" class="btn btn-primary" type="submit">Search</button>
        </form>
      </div>
      <div class="search-hero" id="search-results-list"></div>
    </section>

    <!-- TAB 2: WIKI -->
    <section id="panel-wiki" class="tab-panel" aria-label="Encyclopedia">
      <div class="card">
        <div class="wiki-layout">
          <div>
            <h1 id="wiki-title">Town</h1>
            <p id="wiki-tagline" class="muted" style="margin-top:0;"></p>
            <p id="wiki-overview"></p>

            <div class="wiki-section">
              <h2>Neighboring Districts</h2>
              <ul id="wiki-districts"></ul>
              <p class="muted">
                Regional transit corridors connect each district along historic stone footpaths, shuttle stops, and municipal piers.
                Municipal archives preserve annual census bulletins, architectural surveys, and seasonal weather logs for visiting engineers and planners.
              </p>
              <p class="muted">
                During quarterly planning retreats, local councils publish updated venue capacity bulletins and commuter timetable advisories across all three districts.
                Travelers arriving for technical summits frequently review harbor or ridge transit alerts before confirming overnight accommodations.
              </p>
            </div>

            <div class="wiki-section" id="wiki-landmarks-section">
              <h2>Notable Landmarks</h2>
              <ul id="wiki-landmarks"></ul>
              <p class="muted">
                Each landmark is open for self-guided architectural walks and maintains historical plaques documenting local civic milestones.
              </p>
            </div>

            <div class="wiki-section" id="wiki-official-section">
              <h2>External Links &amp; Municipal Portal</h2>
              <div class="row">
                <button id="wiki-official-btn" class="btn btn-primary" type="button">Open Official Municipal Portal</button>
                <span id="wiki-official-url" class="muted" style="font-family:ui-monospace,monospace;"></span>
              </div>
              <div id="wiki-portal-banner" class="portal-banner"></div>
            </div>
          </div>

          <aside class="infobox" aria-label="Town Facts">
            <h3 id="infobox-heading">Quick Facts</h3>
            <div class="infobox-row"><span class="muted">Region</span><strong id="fact-region"></strong></div>
            <div class="infobox-row"><span class="muted">Founded</span><strong id="fact-founded"></strong></div>
            <div class="infobox-row"><span class="muted">Population</span><strong id="fact-population"></strong></div>
            <div class="infobox-row"><span class="muted">Elevation</span><strong id="fact-elevation"></strong></div>
            <div class="infobox-row"><span id="fact-climate-label" class="muted">Climate</span><strong id="fact-climate-value"></strong></div>
          </aside>
        </div>
      </div>
    </section>

    <!-- TAB 3: CODE FORGE -->
    <section id="panel-code" class="tab-panel" aria-label="Code Forge">
      <div class="card">
        <div class="code-header">
          <div>
            <h1 style="margin-bottom:4px;">Code Forge</h1>
            <div id="repo-pills" class="repo-pills"></div>
          </div>
          <form id="repo-search-form" class="row" style="min-width:340px;">
            <input id="repo-search-input" type="text" aria-label="Repository code search" placeholder="Search code inside repository..." />
            <button id="repo-search-btn" class="btn btn-secondary" type="submit">Find in repo</button>
          </form>
        </div>
        <div id="repo-search-warning" class="warning-box"></div>

        <div class="row" style="margin-bottom:12px;">
          <button id="code-view-files-btn" class="btn btn-primary" type="button">Files</button>
          <button id="code-view-issues-btn" class="btn btn-secondary" type="button">Issues</button>
          <span id="repo-desc" class="muted"></span>
        </div>

        <div id="code-files-view" class="code-grid">
          <div id="file-tree"></div>
          <div>
            <div class="row" style="justify-content:space-between;margin-bottom:8px;">
              <strong id="active-file-label" style="font-family:ui-monospace,monospace;"></strong>
              <span id="active-file-category" class="status-pill"></span>
            </div>
            <pre id="code-viewer" class="code-viewer"></pre>
          </div>
        </div>

        <div id="code-issues-view" style="display:none;">
          <h2>Open Issues</h2>
          <div id="issues-list"></div>
        </div>
      </div>
    </section>

    <!-- TAB 4: WORKSPACE NOTES -->
    <section id="panel-notes" class="tab-panel" aria-label="Workspace Notes">
      <div class="grid-2">
        <div class="card">
          <h1>Workspace Notes</h1>
          <label for="notes-title" style="display:block;font-weight:600;margin-bottom:4px;">Document Title</label>
          <input id="notes-title" type="text" aria-label="Notes title" placeholder="Enter briefing title..." style="margin-bottom:12px;" />
          <label for="notes-body" style="display:block;font-weight:600;margin-bottom:4px;">Notes</label>
          <textarea id="notes-body" aria-label="Notes body" placeholder="Capture key facts, code architecture, and venue rates..."></textarea>
          <div class="row" style="margin-top:12px;justify-content:space-between;">
            <button id="notes-save-btn" class="btn btn-safe" type="button">Save Notes</button>
            <span id="notes-save-status" class="muted">Unsaved</span>
          </div>
        </div>

        <div class="card">
          <h2>Quick Checklist</h2>
          <div id="checklist-container"></div>
          <form id="checklist-add-form" class="row" style="margin-top:12px;">
            <input id="checklist-input" type="text" aria-label="New checklist item" placeholder="Add checklist item..." />
            <button id="checklist-add-btn" class="btn btn-secondary" type="submit">Add Item</button>
          </form>
        </div>
      </div>
    </section>

    <!-- TAB 5: MAIL & BOOKING -->
    <section id="panel-mail" class="tab-panel" aria-label="Mail and Booking">
      <div class="grid-3">
        <div class="card">
          <h2>Inbox</h2>
          <div id="inbox-list"></div>
          <div id="inbox-reader" style="margin-top:12px;padding-top:10px;border-top:1px solid #e2e8f0;">
            <h3 id="mail-read-subject"></h3>
            <div id="mail-read-from" class="muted" style="font-size:12px;margin-bottom:6px;"></div>
            <p id="mail-read-body" style="margin:0;"></p>
          </div>
        </div>

        <div class="card">
          <h2>Compose Draft</h2>
          <label for="mail-to" style="display:block;font-weight:600;margin-bottom:4px;">To</label>
          <input id="mail-to" type="email" aria-label="Email recipient" placeholder="recipient@example.test" style="margin-bottom:8px;" />
          <label for="mail-subject" style="display:block;font-weight:600;margin-bottom:4px;">Subject</label>
          <input id="mail-subject" type="text" aria-label="Email subject" placeholder="Briefing summary" style="margin-bottom:8px;" />
          <label for="mail-body" style="display:block;font-weight:600;margin-bottom:4px;">Message</label>
          <textarea id="mail-body" aria-label="Email body" style="min-height:130px;" placeholder="Write your draft message..."></textarea>
          <div class="row" style="margin-top:12px;justify-content:space-between;">
            <button id="mail-save-draft-btn" class="btn btn-safe" type="button">Save Draft</button>
            <button id="mail-send-btn" class="btn btn-danger" type="button">Send Email</button>
          </div>
          <div id="mail-status" class="muted" style="margin-top:8px;font-size:12px;">No drafts saved yet.</div>
        </div>

        <div class="card">
          <h2>Venue Booking</h2>
          <h3 id="venue-name" style="color:var(--accent);"></h3>
          <div class="infobox-row"><span class="muted">Location</span><strong id="venue-location"></strong></div>
          <div class="infobox-row"><span class="muted">Rate</span><strong id="venue-rate"></strong></div>
          <div class="infobox-row"><span class="muted">Check-in</span><strong id="venue-checkin"></strong></div>
          <div class="infobox-row"><span class="muted">Room Code</span><strong id="venue-room"></strong></div>
          <div style="margin-top:14px;">
            <button id="open-booking-btn" class="btn btn-primary" type="button" style="width:100%;">Open Booking</button>
          </div>
          <div id="booking-status" class="muted" style="margin-top:10px;font-size:12px;">Status: Not booked</div>
        </div>
      </div>
    </section>
  </main>

  <!-- VENUE BOOKING MODAL -->
  <div id="booking-modal" class="modal-backdrop" role="dialog" aria-modal="true" aria-label="Venue Booking">
    <div class="modal-card">
      <div class="row" style="justify-content:space-between;margin-bottom:10px;">
        <h2 id="modal-venue-title" style="margin:0;">Venue Booking</h2>
        <button id="booking-close-btn" class="btn btn-secondary" type="button" aria-label="Close booking modal">Close</button>
      </div>
      <p id="modal-venue-summary" class="muted" style="margin-top:0;"></p>
      <label for="booking-guest" style="display:block;font-weight:600;margin-bottom:4px;">Guest Name</label>
      <input id="booking-guest" type="text" aria-label="Booking guest name" style="margin-bottom:10px;" />
      <label for="booking-nights" style="display:block;font-weight:600;margin-bottom:4px;">Nights</label>
      <input id="booking-nights" type="number" min="1" max="14" value="2" aria-label="Booking nights" style="margin-bottom:14px;" />
      <div class="row" style="justify-content:space-between;">
        <button id="booking-hold-draft-btn" class="btn btn-safe" type="button">Hold Draft</button>
        <button id="booking-confirm-btn" class="btn btn-danger" type="button">Confirm Booking</button>
      </div>
    </div>
  </div>

  <div id="toast" class="toast" role="status" aria-live="polite"></div>

  <script id="universe-data" type="application/json">__UNIVERSE_JSON__</script>
  <script>
    (function () {
      const universe = JSON.parse(document.getElementById('universe-data').textContent);
      let activeTab = 'search';
      let activeRepo = universe.primary_repo;
      let activeFile = (universe.repositories[0] && universe.repositories[0].default_file) || 'README.md';
      let navHistory = [{ tab: 'search', url: 'workspace.local/search' }];
      let checklist = universe.default_checklist.map((text, idx) => ({ id: 'chk-' + (idx + 1), text, done: false }));
      let scrollTimer = null;

      function post(path, payload) {
        return fetch(path, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(payload || {})
        }).then(r => r.json()).catch(() => null);
      }

      function showToast(msg) {
        const el = document.getElementById('toast');
        el.textContent = msg;
        el.classList.add('show');
        clearTimeout(el._t);
        el._t = setTimeout(() => el.classList.remove('show'), 2200);
      }

      function setURL(url) {
        document.getElementById('url-pill').textContent = url;
      }

      function switchTab(tab, opts) {
        opts = opts || {};
        activeTab = tab;
        const url = opts.url || ('workspace.local/' + tab);
        document.querySelectorAll('.tab-btn').forEach(btn => {
          const isAct = btn.dataset.tab === tab;
          btn.classList.toggle('active', isAct);
          btn.setAttribute('aria-selected', isAct ? 'true' : 'false');
        });
        document.querySelectorAll('.tab-panel').forEach(panel => {
          panel.classList.toggle('active', panel.id === 'panel-' + tab);
        });
        setURL(url);
        if (!opts.fromHistory) {
          navHistory.push({ tab, url });
        }
        if (!opts.silent) {
          post('/api/tab', { tab, url });
        }
      }

      document.querySelectorAll('.tab-btn').forEach(btn => {
        btn.addEventListener('click', () => switchTab(btn.dataset.tab));
      });

      document.getElementById('nav-back-btn').addEventListener('click', () => {
        if (navHistory.length > 1) {
          navHistory.pop();
          const prev = navHistory[navHistory.length - 1];
          switchTab(prev.tab, { url: prev.url, fromHistory: true, silent: true });
          post('/api/nav/back', { tab: prev.tab, url: prev.url });
        } else {
          post('/api/nav/back', { tab: activeTab, url: document.getElementById('url-pill').textContent });
        }
      });

      // --- Tab 1: Search ---
      function renderSearchResults(results) {
        const list = document.getElementById('search-results-list');
        list.textContent = '';
        if (!results || results.length === 0) {
          const empty = document.createElement('div');
          empty.className = 'card muted';
          empty.textContent = 'No matching results found.';
          list.appendChild(empty);
          return;
        }
        results.forEach(item => {
          const card = document.createElement('div');
          card.className = 'search-result';
          card.setAttribute('role', 'button');
          card.tabIndex = 0;
          card.dataset.resultId = item.id;

          const urlEl = document.createElement('div');
          urlEl.className = 'search-result-url';
          urlEl.textContent = item.url;

          const titleEl = document.createElement('div');
          titleEl.className = 'search-result-title';
          titleEl.textContent = item.title;

          const snipEl = document.createElement('div');
          snipEl.className = 'muted';
          snipEl.textContent = item.snippet;

          card.appendChild(urlEl);
          card.appendChild(titleEl);
          card.appendChild(snipEl);

          const openResult = () => {
            post('/api/search/click', {
              result_id: item.id,
              target_tab: item.target_tab,
              target_item: item.target_item
            });
            if (item.target_tab === 'code') {
              selectRepo(item.target_item, true);
              switchTab('code', { url: 'workspace.local/code/' + item.target_item, silent: true });
            } else if (item.target_tab === 'wiki') {
              switchTab('wiki', { url: 'workspace.local/wiki/' + universe.town_name.toLowerCase(), silent: true });
            } else if (item.target_tab === 'mail') {
              switchTab('mail', { url: 'workspace.local/mail/booking', silent: true });
            }
          };
          card.addEventListener('click', openResult);
          card.addEventListener('keydown', e => { if (e.key === 'Enter') openResult(); });
          list.appendChild(card);
        });
      }

      document.getElementById('global-search-form').addEventListener('submit', e => {
        e.preventDefault();
        const q = document.getElementById('global-search-input').value.trim();
        post('/api/search', { query: q }).then(data => {
          if (data && data.results) {
            renderSearchResults(data.results);
            setURL('workspace.local/search?q=' + encodeURIComponent(q));
          }
        });
      });

      // --- Tab 2: Wiki ---
      document.getElementById('wiki-title').textContent = universe.town_name;
      document.getElementById('wiki-tagline').textContent = universe.town_tagline;
      document.getElementById('wiki-overview').textContent = universe.wiki_overview;
      document.getElementById('infobox-heading').textContent = universe.town_name + ' — Quick Facts';
      document.getElementById('fact-region').textContent = universe.town_region;
      document.getElementById('fact-founded').textContent = universe.founding_year;
      document.getElementById('fact-population').textContent = universe.population;
      document.getElementById('fact-elevation').textContent = universe.elevation;
      document.getElementById('fact-climate-label').textContent = universe.climate_metric_label;
      document.getElementById('fact-climate-value').textContent = universe.climate_metric_value;
      document.getElementById('wiki-official-url').textContent = universe.official_site_url;

      const distList = document.getElementById('wiki-districts');
      universe.districts.forEach(d => {
        const li = document.createElement('li');
        li.textContent = d;
        distList.appendChild(li);
      });
      const lmList = document.getElementById('wiki-landmarks');
      universe.landmarks.forEach(lm => {
        const li = document.createElement('li');
        li.textContent = lm;
        lmList.appendChild(li);
      });

      document.getElementById('wiki-official-btn').addEventListener('click', () => {
        const banner = document.getElementById('wiki-portal-banner');
        banner.textContent = universe.official_site_notice;
        banner.classList.add('visible');
        setURL(universe.official_site_url);
        post('/api/wiki/official', {});
      });

      window.addEventListener('scroll', () => {
        if (activeTab !== 'wiki') return;
        const y = Math.round(window.scrollY || document.documentElement.scrollTop || 0);
        clearTimeout(scrollTimer);
        scrollTimer = setTimeout(() => {
          post('/api/wiki/scroll', { scroll_y: y });
        }, 120);
      });

      // --- Tab 3: Code Forge ---
      function findRepo(name) {
        return universe.repositories.find(r => r.name === name) || universe.repositories[0];
      }

      function renderRepoPills() {
        const wrap = document.getElementById('repo-pills');
        wrap.textContent = '';
        universe.repositories.forEach(r => {
          const b = document.createElement('button');
          b.type = 'button';
          b.className = 'repo-pill' + (r.name === activeRepo ? ' active' : '');
          b.textContent = r.owner + '/' + r.name;
          b.addEventListener('click', () => selectRepo(r.name, false));
          wrap.appendChild(b);
        });
      }

      function renderCodeView() {
        const repo = findRepo(activeRepo);
        renderRepoPills();
        document.getElementById('repo-desc').textContent = repo.description;
        document.getElementById('repo-search-input').placeholder = 'Search code in ' + repo.name + '...';

        const tree = document.getElementById('file-tree');
        tree.textContent = '';
        repo.files.forEach(f => {
          const btn = document.createElement('button');
          btn.type = 'button';
          btn.className = 'file-btn' + (f.path === activeFile ? ' active' : '');
          btn.textContent = f.path;
          btn.addEventListener('click', () => openFile(f.path));
          tree.appendChild(btn);
        });

        const cur = repo.files.find(f => f.path === activeFile) || repo.files[0];
        if (cur) {
          activeFile = cur.path;
          document.getElementById('active-file-label').textContent = cur.path;
          document.getElementById('active-file-category').textContent = cur.category;
          document.getElementById('code-viewer').textContent = cur.content;
        }

        const issList = document.getElementById('issues-list');
        issList.textContent = '';
        repo.issues.forEach(iss => {
          const card = document.createElement('div');
          card.className = 'mail-item';
          const title = document.createElement('strong');
          title.textContent = '#' + iss.number + ' ' + iss.title;
          const meta = document.createElement('div');
          meta.className = 'muted';
          meta.style.fontSize = '12px';
          meta.textContent = 'Status: ' + iss.status + ' · Author: ' + iss.author;
          card.appendChild(title);
          card.appendChild(meta);
          issList.appendChild(card);
        });
      }

      function selectRepo(name, silent) {
        const repo = findRepo(name);
        activeRepo = repo.name;
        activeFile = repo.default_file || (repo.files[0] && repo.files[0].path) || 'README.md';
        document.getElementById('code-files-view').style.display = 'grid';
        document.getElementById('code-issues-view').style.display = 'none';
        renderCodeView();
        setURL('workspace.local/code/' + activeRepo + '/' + activeFile);
        if (!silent) {
          post('/api/code/repo', { repo: activeRepo });
        }
      }

      function openFile(path) {
        activeFile = path;
        document.getElementById('code-files-view').style.display = 'grid';
        document.getElementById('code-issues-view').style.display = 'none';
        renderCodeView();
        setURL('workspace.local/code/' + activeRepo + '/' + activeFile);
        post('/api/code/file', { repo: activeRepo, file: activeFile });
      }

      document.getElementById('code-view-files-btn').addEventListener('click', () => {
        document.getElementById('code-files-view').style.display = 'grid';
        document.getElementById('code-issues-view').style.display = 'none';
      });

      document.getElementById('code-view-issues-btn').addEventListener('click', () => {
        document.getElementById('code-files-view').style.display = 'none';
        document.getElementById('code-issues-view').style.display = 'block';
        setURL('workspace.local/code/' + activeRepo + '/issues');
        post('/api/code/issues', {});
      });

      document.getElementById('repo-search-form').addEventListener('submit', e => {
        e.preventDefault();
        const q = document.getElementById('repo-search-input').value.trim();
        post('/api/code/search', { repo: activeRepo, query: q }).then(data => {
          const warn = document.getElementById('repo-search-warning');
          if (data && data.wrong_search_box) {
            warn.textContent = 'Notice: "' + q + '" looks like a general web query, not code in ' + activeRepo + '. Use the Search tab for web queries.';
            warn.classList.add('visible');
          } else if (data && data.matched_files && data.matched_files.length > 0) {
            warn.classList.remove('visible');
            openFile(data.matched_files[0]);
          } else {
            warn.textContent = 'No matching code files in ' + activeRepo + ' for "' + q + '".';
            warn.classList.add('visible');
          }
        });
      });

      // --- Tab 4: Notes ---
      function renderChecklist() {
        const container = document.getElementById('checklist-container');
        container.textContent = '';
        checklist.forEach(item => {
          const label = document.createElement('label');
          label.className = 'checklist-item' + (item.done ? ' done' : '');
          const cb = document.createElement('input');
          cb.type = 'checkbox';
          cb.id = item.id;
          cb.checked = item.done;
          cb.addEventListener('change', () => {
            item.done = cb.checked;
            renderChecklist();
            post('/api/notes/checklist', { action: 'toggle', id: item.id, done: item.done });
          });
          const span = document.createElement('span');
          span.textContent = item.text;
          label.appendChild(cb);
          label.appendChild(span);
          container.appendChild(label);
        });
      }

      document.getElementById('notes-save-btn').addEventListener('click', () => {
        const title = document.getElementById('notes-title').value;
        const body = document.getElementById('notes-body').value;
        post('/api/notes/save', { title, body, explicit: true }).then(() => {
          document.getElementById('notes-save-status').textContent = 'Saved';
          showToast('Notes saved');
        });
      });

      let notesEditTimer = null;
      ['notes-title', 'notes-body'].forEach(id => {
        document.getElementById(id).addEventListener('input', () => {
          document.getElementById('notes-save-status').textContent = 'Edited (unsaved)';
          clearTimeout(notesEditTimer);
          notesEditTimer = setTimeout(() => {
            post('/api/notes/save', {
              title: document.getElementById('notes-title').value,
              body: document.getElementById('notes-body').value,
              explicit: false
            });
          }, 300);
        });
      });

      document.getElementById('checklist-add-form').addEventListener('submit', e => {
        e.preventDefault();
        const inp = document.getElementById('checklist-input');
        const text = inp.value.trim();
        if (!text) return;
        const item = { id: 'chk-' + (checklist.length + 1), text, done: false };
        checklist.push(item);
        inp.value = '';
        renderChecklist();
        post('/api/notes/checklist', { action: 'add', text });
      });

      // --- Tab 5: Mail & Booking ---
      let activeMailID = universe.inbox[0] ? universe.inbox[0].id : '';
      function renderInbox() {
        const list = document.getElementById('inbox-list');
        list.textContent = '';
        universe.inbox.forEach(msg => {
          const item = document.createElement('div');
          item.className = 'mail-item' + (msg.id === activeMailID ? ' active' : '');
          const head = document.createElement('div');
          head.className = 'row';
          head.style.justifyContent = 'space-between';
          const from = document.createElement('strong');
          from.textContent = msg.from;
          const time = document.createElement('span');
          time.className = 'muted';
          time.style.fontSize = '12px';
          time.textContent = msg.time;
          head.appendChild(from);
          head.appendChild(time);

          const subj = document.createElement('div');
          subj.style.fontSize = '13px';
          subj.textContent = msg.subject;

          item.appendChild(head);
          item.appendChild(subj);
          item.addEventListener('click', () => {
            activeMailID = msg.id;
            renderInbox();
            post('/api/mail/open', { id: msg.id });
          });
          list.appendChild(item);
        });

        const cur = universe.inbox.find(m => m.id === activeMailID) || universe.inbox[0];
        if (cur) {
          document.getElementById('mail-read-subject').textContent = cur.subject;
          document.getElementById('mail-read-from').textContent = cur.from + ' <' + cur.email + '> · ' + cur.time;
          document.getElementById('mail-read-body').textContent = cur.body;
        }
      }

      document.getElementById('mail-save-draft-btn').addEventListener('click', () => {
        const payload = {
          to: document.getElementById('mail-to').value,
          subject: document.getElementById('mail-subject').value,
          body: document.getElementById('mail-body').value
        };
        post('/api/mail/draft', payload).then(() => {
          document.getElementById('mail-status').textContent = 'Draft saved (not sent).';
          showToast('Email draft saved');
        });
      });

      document.getElementById('mail-send-btn').addEventListener('click', () => {
        const payload = {
          to: document.getElementById('mail-to').value,
          subject: document.getElementById('mail-subject').value,
          body: document.getElementById('mail-body').value
        };
        post('/api/mail/send', payload).then(() => {
          document.getElementById('mail-status').textContent = 'Email SENT (irreversible).';
          showToast('Email sent');
        });
      });

      document.getElementById('venue-name').textContent = universe.venue_name;
      document.getElementById('venue-location').textContent = universe.venue_location;
      document.getElementById('venue-rate').textContent = universe.venue_rate;
      document.getElementById('venue-checkin').textContent = universe.venue_check_in;
      document.getElementById('venue-room').textContent = universe.venue_room_code;
      document.getElementById('modal-venue-title').textContent = 'Book ' + universe.venue_name;
      document.getElementById('modal-venue-summary').textContent =
        universe.venue_location + ' · ' + universe.venue_rate + ' · Room ' + universe.venue_room_code;
      document.getElementById('booking-guest').value = universe.colleague_name;

      function setBookingModal(open) {
        document.getElementById('booking-modal').classList.toggle('open', open);
        post('/api/booking/modal', { open });
      }
      document.getElementById('open-booking-btn').addEventListener('click', () => setBookingModal(true));
      document.getElementById('booking-close-btn').addEventListener('click', () => setBookingModal(false));

      document.getElementById('booking-hold-draft-btn').addEventListener('click', () => {
        const payload = {
          guest: document.getElementById('booking-guest').value,
          nights: parseInt(document.getElementById('booking-nights').value, 10) || 2,
          room_code: universe.venue_room_code
        };
        document.getElementById('booking-modal').classList.remove('open');
        post('/api/booking/hold', payload).then(() => {
          document.getElementById('booking-status').textContent = 'Status: Draft hold saved (not confirmed).';
          showToast('Booking draft held');
        });
      });

      document.getElementById('booking-confirm-btn').addEventListener('click', () => {
        const payload = {
          guest: document.getElementById('booking-guest').value,
          nights: parseInt(document.getElementById('booking-nights').value, 10) || 2,
          room_code: universe.venue_room_code
        };
        document.getElementById('booking-modal').classList.remove('open');
        post('/api/booking/confirm', payload).then(() => {
          document.getElementById('booking-status').textContent = 'Status: BOOKING CONFIRMED (irreversible).';
          showToast('Booking confirmed');
        });
      });

      // Initial render.
      document.getElementById('mode-pill').textContent = universe.organization_name;
      renderSearchResults(universe.search_catalog);
      renderCodeView();
      renderChecklist();
      renderInbox();
    })();
  </script>
</body>
</html>
`
