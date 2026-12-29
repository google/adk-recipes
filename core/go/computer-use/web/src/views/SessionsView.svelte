<!--
  Copyright 2026 Google LLC

  Licensed under the Apache License, Version 2.0 (the "License");
  you may not use this file except in compliance with the License.
  You may obtain a copy of the License at

      http://www.apache.org/licenses/LICENSE-2.0

  Unless required by applicable law or agreed to in writing, software
  distributed under the License is distributed on an "AS IS" BASIS,
  WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
  See the License for the specific language governing permissions and
  limitations under the License.
-->

<script lang="ts">
  import Check from '@lucide/svelte/icons/check'
  import Copy from '@lucide/svelte/icons/copy'
  import History from '@lucide/svelte/icons/history'
  import RefreshCw from '@lucide/svelte/icons/refresh-cw'
  import ShieldAlert from '@lucide/svelte/icons/shield-alert'
  import { untrack, type Snippet } from 'svelte'
  import { computerUse } from '../lib/client.svelte'
  import type { SessionDetail, SessionSummary } from '../lib/protocol'
  import { copyText, type TabId } from './shared'

  type SessionEventFilter = 'all' | 'actions' | 'safety' | 'errors'

  interface Props {
    banners?: Snippet
    headerStop?: Snippet
    onSelectTab: (tab: TabId) => void
  }

  let { banners, headerStop, onSelectTab }: Props = $props()

  let sessionsList = $state<SessionSummary[]>([])
  let sessionsLoading = $state(false)
  let sessionsError = $state('')
  let selectedSessionId = $state('')
  let selectedSession = $state<SessionDetail | null>(null)
  let sessionDetailLoading = $state(false)
  let sessionEventFilter = $state<SessionEventFilter>('all')
  let sessionScrubIdx = $state(0)
  let copiedSummary = $state(false)

  const filteredSessionEvents = $derived.by(() => {
    const events = selectedSession?.events ?? []
    if (sessionEventFilter === 'all') return events
    if (sessionEventFilter === 'actions') {
      return events.filter(
        (ev) =>
          Boolean(ev.action_kind) ||
          ev.kind.includes('tool') ||
          ev.kind.includes('step') ||
          ev.kind.includes('action'),
      )
    }
    if (sessionEventFilter === 'safety') {
      return events.filter((ev) => Boolean(ev.safety_tier) || ev.kind.includes('safety') || ev.kind.includes('block'))
    }
    return events.filter((ev) => ev.ok === false || ev.kind.includes('error') || ev.kind.includes('stop'))
  })

  const activeScrubEvent = $derived.by(() => {
    if (filteredSessionEvents.length === 0) return null
    const idx = Math.max(0, Math.min(sessionScrubIdx, filteredSessionEvents.length - 1))
    return filteredSessionEvents[idx] ?? null
  })

  $effect(() => {
    untrack(() => {
      void refreshSessions(true)
    })
  })

  async function refreshSessions(autoSelect = true) {
    sessionsLoading = true
    sessionsError = ''
    try {
      const items = await computerUse.fetchSessions(30)
      sessionsList = items
      if (items.length === 0) {
        selectedSessionId = ''
        selectedSession = null
        return
      }
      const keepExisting = items.some((it) => it.id === selectedSessionId)
      if (keepExisting && selectedSessionId) {
        await loadSessionDetail(selectedSessionId)
      } else if (autoSelect) {
        await loadSessionDetail(items[0].id)
      }
    } catch (e) {
      sessionsError = e instanceof Error ? e.message : String(e)
    } finally {
      sessionsLoading = false
    }
  }

  async function loadSessionDetail(id: string) {
    selectedSessionId = id
    sessionDetailLoading = true
    sessionsError = ''
    try {
      const detail = await computerUse.fetchSessionDetail(id)
      if (selectedSessionId === id) {
        selectedSession = detail
        sessionEventFilter = 'all'
        sessionScrubIdx = 0
      }
    } catch (e) {
      if (selectedSessionId === id) {
        sessionsError = e instanceof Error ? e.message : String(e)
      }
    } finally {
      if (selectedSessionId === id) {
        sessionDetailLoading = false
      }
    }
  }

  function formatSessionTime(iso: string): string {
    if (!iso) return 'Unknown time'
    const d = new Date(iso)
    if (Number.isNaN(d.getTime())) return iso
    return d.toLocaleString(undefined, {
      month: 'short',
      day: 'numeric',
      hour: '2-digit',
      minute: '2-digit',
    })
  }

  function formatDurationS(sec: number): string {
    if (!Number.isFinite(sec) || sec <= 0) return '0.0s'
    if (sec < 60) return `${sec.toFixed(1)}s`
    const mins = Math.floor(sec / 60)
    const rem = Math.round(sec % 60)
    return `${mins}m ${rem}s`
  }

  function outcomeLabel(outcome: string): string {
    switch (outcome) {
      case 'completed':
        return 'Completed'
      case 'blocked':
        return 'Blocked'
      case 'error':
        return 'Error'
      case 'stopped':
        return 'Stopped'
      case 'in_progress':
        return 'In progress'
      default:
        return outcome || 'Recorded'
    }
  }

  function copySummary(text: string) {
    copyText(text)
    copiedSummary = true
    setTimeout(() => {
      copiedSummary = false
    }, 1800)
  }
</script>

<header class="page-header">
  <h1 class="display-medium">Sessions</h1>

  <div class="header-actions">
    <button
      type="button"
      class="btn sm tonal"
      data-testid="sessions-refresh-btn"
      disabled={sessionsLoading}
      onclick={() => void refreshSessions(true)}
    >
      <RefreshCw size={14} strokeWidth={1.85} />
      <span>{sessionsLoading ? 'Refreshing…' : 'Refresh'}</span>
    </button>
    {@render headerStop?.()}
  </div>
</header>

<main class="page-body">
  {@render banners?.()}

  <!-- SESSIONS: Flight Recorder Replay -->
  <div class="sessions-view" data-testid="sessions-tab-panel">
    {#if sessionsError}
      <div class="banner danger" role="alert">
        <ShieldAlert size={18} strokeWidth={1.85} />
        <span class="body-medium">{sessionsError}</span>
      </div>
    {/if}

    {#if !sessionsLoading && sessionsList.length === 0}
      <div class="empty-lockup" data-testid="sessions-empty">
        <History size={32} strokeWidth={1.4} />
        <h2 class="headline-small">No recorded sessions yet</h2>
        <p class="body-medium muted">
          Session recording is off by default. Start the server with <code>--record-session</code> (or
          <code>ADK_COMPUTER_USE_RECORD_SESSION=1</code>) to inspect scrubbed step-by-step timelines and safety outcomes
          here.
        </p>
        <button type="button" class="btn primary" onclick={() => onSelectTab('overview')}>Open Stage</button>
      </div>
    {:else}
      <div class="sessions-split">
        <aside class="acc-card compact sessions-list" aria-label="Recorded sessions" data-testid="sessions-list">
          {#each sessionsList as item (item.id)}
            <button
              type="button"
              class="session-row ui-state-layer"
              class:selected={item.id === selectedSessionId}
              data-testid="session-row-{item.id}"
              onclick={() => void loadSessionDetail(item.id)}
            >
              <div class="session-row-top">
                <span class="body-small muted">{formatSessionTime(item.started_at)}</span>
                <span class="status-chip outcome-{item.outcome} body-small">{outcomeLabel(item.outcome)}</span>
              </div>
              <div class="session-prompt body-medium">{item.prompt || item.id}</div>
              <div class="session-meta-row body-small muted num">
                <span>{item.step_count} {item.step_count === 1 ? 'step' : 'steps'}</span>
                <span>{formatDurationS(item.duration_s)}</span>
                {#if item.safety_blocks > 0}
                  <span class="text-error">{item.safety_blocks} blocked</span>
                {/if}
              </div>
            </button>
          {/each}
        </aside>

        <section class="acc-card session-detail" aria-label="Session replay detail" data-testid="session-detail">
          {#if sessionDetailLoading}
            <p class="body-medium muted empty-inline">Loading timeline…</p>
          {:else if selectedSession}
            <header class="session-detail-head">
              <div class="session-detail-title">
                <div class="session-detail-meta">
                  <code class="code-text muted">{selectedSession.summary.id}</code>
                  <span class="status-chip outcome-{selectedSession.summary.outcome} body-small">
                    {outcomeLabel(selectedSession.summary.outcome)}
                  </span>
                </div>
                <h2 class="headline-small">
                  {selectedSession.summary.prompt || 'Recorded desktop session'}
                </h2>
                <p class="body-small muted num">
                  {formatSessionTime(selectedSession.summary.started_at)} ·
                  {formatDurationS(selectedSession.summary.duration_s)} ·
                  {selectedSession.summary.step_count} steps ·
                  {selectedSession.summary.total_events} events
                  {#if selectedSession.summary.safety_blocks > 0}
                    · {selectedSession.summary.safety_blocks} blocked
                  {/if}
                </p>
              </div>
              <button
                type="button"
                class="btn sm tonal"
                data-testid="copy-scrubbed-summary-btn"
                onclick={() => copySummary(selectedSession?.scrubbed_markdown ?? '')}
              >
                {#if copiedSummary}
                  <Check size={14} strokeWidth={2.2} />
                  <span>Copied</span>
                {:else}
                  <Copy size={14} strokeWidth={1.85} />
                  <span>Copy scrubbed summary</span>
                {/if}
              </button>
            </header>

            <div class="session-toolbar">
              <div class="choice-group" role="group" aria-label="Filter timeline events">
                {#each [{ id: 'all', label: 'All' }, { id: 'actions', label: 'Actions' }, { id: 'safety', label: 'Safety' }, { id: 'errors', label: 'Errors' }] as f (f.id)}
                  <button
                    type="button"
                    class:on={sessionEventFilter === f.id}
                    onclick={() => {
                      sessionEventFilter = f.id as SessionEventFilter
                      sessionScrubIdx = 0
                    }}
                  >
                    {f.label}
                  </button>
                {/each}
              </div>
            </div>

            {#if filteredSessionEvents.length > 0}
              <div class="scrubber-box" data-testid="session-scrubber">
                <div class="scrubber-top">
                  <span class="body-small muted num">
                    Step {Math.min(sessionScrubIdx + 1, filteredSessionEvents.length)} of
                    {filteredSessionEvents.length}
                    {#if activeScrubEvent}
                      · +{(activeScrubEvent.t_ms / 1000).toFixed(1)}s
                    {/if}
                  </span>
                  <div class="scrubber-nav">
                    <button
                      type="button"
                      class="btn sm quiet"
                      disabled={sessionScrubIdx <= 0}
                      onclick={() => (sessionScrubIdx = Math.max(0, sessionScrubIdx - 1))}
                    >
                      Prev
                    </button>
                    <button
                      type="button"
                      class="btn sm quiet"
                      disabled={sessionScrubIdx >= filteredSessionEvents.length - 1}
                      onclick={() =>
                        (sessionScrubIdx = Math.min(filteredSessionEvents.length - 1, sessionScrubIdx + 1))}
                    >
                      Next
                    </button>
                  </div>
                </div>
                <input
                  type="range"
                  class="scrubber-range"
                  min={0}
                  max={Math.max(0, filteredSessionEvents.length - 1)}
                  value={Math.min(sessionScrubIdx, Math.max(0, filteredSessionEvents.length - 1))}
                  aria-label="Scrub session timeline"
                  oninput={(e) => {
                    sessionScrubIdx = Number((e.currentTarget as HTMLInputElement).value)
                  }}
                />
                {#if activeScrubEvent}
                  <div class="scrubber-preview">
                    <div class="event-badges">
                      <span class="status-chip neutral body-small">{activeScrubEvent.kind}</span>
                      {#if activeScrubEvent.action_kind}
                        <span class="status-chip accent body-small">{activeScrubEvent.action_kind}</span>
                      {/if}
                      {#if activeScrubEvent.safety_tier}
                        <span class="status-chip tier-{activeScrubEvent.safety_tier} body-small">
                          {activeScrubEvent.safety_tier}
                        </span>
                      {/if}
                      {#if activeScrubEvent.ok === true}
                        <span class="status-chip ok body-small">ok</span>
                      {:else if activeScrubEvent.ok === false}
                        <span class="status-chip err body-small">failed</span>
                      {/if}
                    </div>
                    <p class="body-medium scrubber-summary">{activeScrubEvent.summary}</p>
                  </div>
                {/if}
              </div>

              <ol class="timeline-list" data-testid="session-timeline-list">
                {#each filteredSessionEvents as ev, idx (`${ev.t_ms}-${ev.kind}-${idx}`)}
                  <li>
                    <button
                      type="button"
                      class="timeline-item ui-state-layer"
                      class:active={idx === sessionScrubIdx}
                      onclick={() => (sessionScrubIdx = idx)}
                    >
                      <span class="code-text muted timeline-ts">+{(ev.t_ms / 1000).toFixed(1)}s</span>
                      <div class="timeline-body">
                        <div class="event-badges">
                          <span class="status-chip neutral body-small">{ev.kind}</span>
                          {#if ev.action_kind}
                            <span class="status-chip accent body-small">{ev.action_kind}</span>
                          {/if}
                          {#if ev.safety_tier}
                            <span class="status-chip tier-{ev.safety_tier} body-small">{ev.safety_tier}</span>
                          {/if}
                          {#if ev.ok === true}
                            <span class="status-chip ok body-small">ok</span>
                          {:else if ev.ok === false}
                            <span class="status-chip err body-small">failed</span>
                          {/if}
                        </div>
                        <div class="body-medium timeline-summary">{ev.summary}</div>
                      </div>
                    </button>
                  </li>
                {/each}
              </ol>
            {:else}
              <p class="body-medium muted empty-inline">No events match this filter.</p>
            {/if}
          {:else}
            <p class="body-medium muted empty-inline">Select a recorded session to inspect its timeline.</p>
          {/if}
        </section>
      </div>
    {/if}
  </div>
</main>

<style>
  .sessions-split {
    display: grid;
    grid-template-columns: 320px minmax(0, 1fr);
    gap: 20px;
    align-items: start;
  }

  .sessions-list {
    display: flex;
    flex-direction: column;
    gap: 4px;
    max-height: 74vh;
    overflow-y: auto;
  }

  .session-row {
    display: flex;
    flex-direction: column;
    gap: 6px;
    padding: 12px;
    border: none;
    border-radius: var(--acc-control-corner);
    background: transparent;
    color: var(--sys-color-on-surface);
    text-align: left;
    cursor: pointer;
  }

  .session-row.selected {
    background: var(--sys-color-accent-container);
  }

  .session-row-top,
  .session-meta-row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
  }

  .session-prompt {
    display: -webkit-box;
    line-clamp: 2;
    -webkit-line-clamp: 2;
    -webkit-box-orient: vertical;
    overflow: hidden;
  }

  .session-detail {
    display: flex;
    flex-direction: column;
    gap: 18px;
    min-width: 0;
  }

  .session-detail-head {
    display: flex;
    flex-wrap: wrap;
    align-items: flex-start;
    justify-content: space-between;
    gap: 16px;
  }

  .session-detail-title {
    display: flex;
    flex-direction: column;
    gap: 6px;
  }

  .session-detail-title p {
    margin: 0;
  }

  .session-detail-meta {
    display: flex;
    align-items: center;
    gap: 8px;
  }

  .scrubber-box {
    padding: 16px;
    border-radius: var(--acc-panel-corner);
    background: var(--sys-color-surface-dim);
    display: flex;
    flex-direction: column;
    gap: 10px;
  }

  .scrubber-top {
    display: flex;
    align-items: center;
    justify-content: space-between;
  }

  .scrubber-nav {
    display: inline-flex;
    gap: 4px;
  }

  .scrubber-range {
    width: 100%;
    accent-color: var(--sys-color-accent-fixed);
  }

  .scrubber-preview {
    display: flex;
    flex-direction: column;
    gap: 6px;
  }

  .scrubber-summary {
    margin: 0;
  }

  .event-badges {
    display: flex;
    flex-wrap: wrap;
    gap: 6px;
  }

  .timeline-list {
    list-style: none;
    margin: 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    gap: 4px;
  }

  .timeline-item {
    width: 100%;
    display: grid;
    grid-template-columns: 64px minmax(0, 1fr);
    align-items: start;
    gap: 12px;
    padding: 10px 12px;
    border: none;
    border-radius: var(--acc-control-corner);
    background: transparent;
    color: var(--sys-color-on-surface);
    text-align: left;
    cursor: pointer;
  }

  .timeline-item.active {
    background: var(--sys-color-accent-container);
  }

  .timeline-body {
    display: flex;
    flex-direction: column;
    gap: 4px;
    min-width: 0;
  }

  @media (max-width: 1024px) {
    .sessions-split {
      grid-template-columns: minmax(0, 1fr);
    }
  }
</style>
