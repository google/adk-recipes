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
  import Paperclip from '@lucide/svelte/icons/paperclip'
  import Square from '@lucide/svelte/icons/square'
  import SquarePen from '@lucide/svelte/icons/square-pen'
  import Trash2 from '@lucide/svelte/icons/trash-2'
  import Type from '@lucide/svelte/icons/type'
  import type { Snippet } from 'svelte'
  import ComputerUseHud from '../lib/ComputerUseHud.svelte'
  import ComputerUseOrb from '../lib/ComputerUseOrb.svelte'
  import ComputerUseOverlay from '../lib/ComputerUseOverlay.svelte'
  import { computerUse, type DemoPreset } from '../lib/client.svelte'
  import { ADK_CU_API_PATH } from '../lib/protocol'
  import {
    deriveStatusLabel,
    LIVE_ACTION_TTL_MS,
    OPTIMISTIC_PLANNING_MS,
    splitStreamWords,
  } from '../lib/state'
  import { copyText, formatKeys, type TabId } from './shared'

  interface Props {
    banners?: Snippet
    onNavigate?: (tab: TabId) => void
  }

  let { banners, onNavigate }: Props = $props()

  const stageQuickStartCmd = 'adk-computer-use run "Describe what is on screen"'
  let copiedQuickStart = $state(false)

  function copyQuickStart() {
    copyText(stageQuickStartCmd)
    copiedQuickStart = true
    setTimeout(() => {
      copiedQuickStart = false
    }, 1800)
  }

  const STAGE_W = 1120
  const STAGE_H = 700
  const LIVE_FRAME_POLL_MS = 500
  const LIVE_FRAME_INFLIGHT_TIMEOUT_MS = 2500

  let stageBoxW = $state(0)
  let stageNowMs = $state(Date.now())
  let liveFrameUrl = $state('')
  let liveFrameReady = $state(false)
  let liveFrameInFlight = false
  let liveFrameReqAt = 0

  const s = $derived(computerUse.state)
  const orbState = $derived(computerUse.orbState)
  const stageStatusLabel = $derived(deriveStatusLabel(s, stageNowMs))
  const stageBusy = $derived(
    !s.pendingSafety && (s.thinking || s.optimisticPendingAt !== null || s.mode === 'acting'),
  )
  const stageScale = $derived(stageBoxW > 0 ? stageBoxW / STAGE_W : 1)
  const liveFramePollActive = $derived(computerUse.demoMode === 'live' && s.hostConnected)

  // Poll the admin-gated same-origin latest frame endpoint at <= 2 fps when Live mode has a host.
  $effect(() => {
    if (!liveFramePollActive) {
      liveFrameUrl = ''
      liveFrameReady = false
      liveFrameInFlight = false
      liveFrameReqAt = 0
      return
    }
    const poll = () => {
      if (typeof document !== 'undefined' && document.hidden) return
      const now = Date.now()
      if (liveFrameInFlight && now - liveFrameReqAt < LIVE_FRAME_INFLIGHT_TIMEOUT_MS) return
      liveFrameInFlight = true
      liveFrameReqAt = now
      liveFrameUrl = `${ADK_CU_API_PATH}/frame/latest?t=${now}`
    }
    poll()
    const timer = setInterval(poll, LIVE_FRAME_POLL_MS)
    const onVisibility = () => {
      if (typeof document !== 'undefined' && !document.hidden) poll()
    }
    if (typeof document !== 'undefined') {
      document.addEventListener('visibilitychange', onVisibility)
    }
    return () => {
      clearInterval(timer)
      if (typeof document !== 'undefined') {
        document.removeEventListener('visibilitychange', onVisibility)
      }
      liveFrameInFlight = false
    }
  })

  function onLiveFrameLoad(e: Event) {
    liveFrameInFlight = false
    const img = e.currentTarget as HTMLImageElement
    liveFrameReady = img.naturalWidth > 0 && img.naturalHeight > 0
  }

  function onLiveFrameError() {
    liveFrameInFlight = false
    liveFrameReady = false
  }

  // Advance Stage micro-phase clock only while Thinking->Planning (< 1.2s) or a fresh action ticker is active.
  $effect(() => {
    const phaseAnchor = s.turnStartedAt ?? s.optimisticPendingAt
    const needsPhaseTick =
      (s.thinking || s.optimisticPendingAt !== null) &&
      phaseAnchor !== null &&
      Date.now() - phaseAnchor < OPTIMISTIC_PLANNING_MS + 300
    const needsTickerTick =
      Boolean(s.liveActionLabel) && s.liveActionAt > 0 && Date.now() - s.liveActionAt < LIVE_ACTION_TTL_MS
    if (!needsPhaseTick && !needsTickerTick) return
    stageNowMs = Date.now()
    const timer = setInterval(
      () => {
        stageNowMs = Date.now()
        const now = Date.now()
        const phaseDone =
          !needsPhaseTick || (phaseAnchor !== null && now - phaseAnchor >= OPTIMISTIC_PLANNING_MS + 300)
        const tickerDone = !needsTickerTick || now - s.liveActionAt >= LIVE_ACTION_TTL_MS
        if (phaseDone && tickerDone) {
          clearInterval(timer)
        }
      },
      needsPhaseTick ? 250 : 1000,
    )
    return () => clearInterval(timer)
  })
</script>

<header class="page-header">
  <h1 class="display-medium">Stage</h1>

  <div class="header-actions">
    <div class="choice-group" role="group" aria-label="Stage presets">
      <button
        type="button"
        class:on={computerUse.demoMode === 'live'}
        data-testid="adkcu-preset-live"
        onclick={() => computerUse.setDemoPreset('live')}
      >
        Live
      </button>
      {#each [{ id: 'annotate', label: 'Annotate' }, { id: 'scoreboard', label: 'Card' }, { id: 'review_pause', label: 'Review' }, { id: 'confirm', label: 'Confirm' }] as p (p.id)}
        <button
          type="button"
          class:on={computerUse.demoMode === p.id}
          data-testid="adkcu-preset-{p.id}"
          onclick={() => computerUse.setDemoPreset(p.id as DemoPreset)}
        >
          {p.label}
        </button>
      {/each}
    </div>
    {#if computerUse.demoMode !== 'live'}
      <button
        type="button"
        class="btn sm quiet"
        data-testid="adkcu-preset-clear"
        onclick={() => computerUse.setDemoPreset('clear')}
      >
        Clear
      </button>
    {/if}
  </div>
</header>

<main class="page-body">
  {@render banners?.()}

  <!-- STAGE: Live desktop preview + ACC two-row command composer + Session activity -->
  <div class="stage-grid">
    <div class="stage-primary">
      <div class="acc-card stage-card">
        <div class="stage-box" bind:clientWidth={stageBoxW} data-testid="adkcu-stage">
          <div
            class="stage-canvas"
            style:width="{STAGE_W}px"
            style:height="{STAGE_H}px"
            style:transform="scale({stageScale})"
          >
            {#if liveFramePollActive && liveFrameUrl}
              <img
                class="stage-live-frame"
                class:ready={liveFrameReady}
                src={liveFrameUrl}
                alt="Live desktop preview"
                data-testid="adkcu-stage-live-frame"
                onload={onLiveFrameLoad}
                onerror={onLiveFrameError}
              />
            {/if}

            {#if !liveFrameReady}
              <div class="desk" aria-hidden="true">
                <div class="menubar">
                  <b>Mail</b>
                  <span>File</span>
                  <span>Edit</span>
                  <span>View</span>
                  <span>Mailbox</span>
                  <span>Message</span>
                  <span class="mb-spacer"></span>
                  <span class="mb-item"><span class="mb-orb"></span>{formatKeys(s.settings.shortcut)}</span>
                  <span class="mb-item num">Tue 9:41</span>
                </div>

                <div class="win mail">
                  <div class="win-bar">
                    <span class="lights"><i></i><i></i><i></i></span>
                    <span class="win-title">Inbox <em>12 unread</em></span>
                    <span class="win-search">Search</span>
                  </div>
                  <div class="mail-body">
                    <aside class="mail-side">
                      <div class="acct">Work · you@example.com</div>
                      <div class="compose-btn"><SquarePen size={14} strokeWidth={1.9} />Compose</div>
                      <ul class="boxes">
                        <li class="on">Inbox <span>12</span></li>
                        <li>Starred</li>
                        <li>Sent</li>
                        <li>Drafts <span>1</span></li>
                        <li>Archive</li>
                      </ul>
                    </aside>
                    <section class="mail-list">
                      {#each [{ from: 'Design team', subj: "Notes from Thursday's review", time: '9:12', on: true }, { from: 'Release bot', subj: 'main passed, 412 tests', time: '8:47' }, { from: 'Calendar', subj: 'Standup moved to 10:30', time: '8:30' }, { from: 'Finance', subj: 'October expenses are due', time: 'Mon' }, { from: 'Support', subj: 'Ticket 2291 is resolved', time: 'Mon' }] as m (m.subj)}
                        <div class="mail-item" class:on={m.on}>
                          <div class="mi-top"><b>{m.from}</b><span class="num">{m.time}</span></div>
                          <div class="mi-subj">{m.subj}</div>
                        </div>
                      {/each}
                    </section>
                    <article class="mail-read">
                      <div class="mr-head">
                        <span class="avatar">DT</span>
                        <div>
                          <b>Design team</b>
                          <span>to you · 9:12</span>
                        </div>
                      </div>
                      <h4>Notes from Thursday's review</h4>
                      <p>
                        We agreed to ship the new onboarding on Friday. Two items are still open: the empty state copy and
                        the icon set.
                      </p>
                      <p>Ana will send the final checklist to the whole team today.</p>
                    </article>
                  </div>
                </div>

                <div class="win sheet">
                  <div class="sheet-bar">New message</div>
                  <div class="sheet-field"><span>To</span>team@example.com</div>
                  <div class="sheet-field"><span>Subject</span>Launch checklist</div>
                  <div class="sheet-text">
                    Hi all, the checklist for Friday is attached. Reply here with anything missing.
                  </div>
                  <div class="sheet-foot">
                    <span class="send-btn">Send</span>
                    <span class="sheet-tools">
                      <Paperclip size={14} strokeWidth={1.8} />
                      <Type size={14} strokeWidth={1.8} />
                      <Trash2 size={14} strokeWidth={1.8} />
                    </span>
                  </div>
                </div>
              </div>
              <span class="stage-illustration-badge" data-testid="adkcu-stage-illustration">Illustration</span>
            {/if}

            <ComputerUseOverlay embedded />
            <div class="stage-hud">
              <ComputerUseHud embedded />
            </div>
          </div>
        </div>
      </div>
    </div>

    <aside class="stage-rail">
      <section class="acc-card session-card">
        <div class="card-head">
          <div class="session-state" data-testid="adkcu-mode-badge">
            <ComputerUseOrb state={orbState} level={computerUse.audioLevel} size={22} />
            <span class="body-medium-emphasized">
              {s.sessionActive || s.thinking || s.optimisticPendingAt !== null || s.micStarting || s.reconnecting
                ? stageStatusLabel
                : 'Idle'}
            </span>
          </div>
          {#if s.settings.dry_run}
            <span class="status-chip warn body-small">Dry-run</span>
          {/if}
        </div>

        <div class="session-actions">
          {#if s.sessionActive}
            <button
              type="button"
              class="btn danger-solid full"
              data-testid="adkcu-emergency-stop"
              onclick={() => void computerUse.stop('emergency_stop')}
            >
              <Square size={11} strokeWidth={2.4} fill="currentColor" />
              <span>Emergency stop</span>
            </button>
          {:else}
            {#if s.backendInfo && !s.backendInfo.configured}
              <div class="rail-callout warn" data-testid="adkcu-stage-credentials-callout">
                <p class="body-small">Credentials needed before running commands.</p>
                {#if onNavigate}
                  <button type="button" class="btn sm tonal full" onclick={() => onNavigate('settings')}>
                    Open Settings
                  </button>
                {/if}
              </div>
            {/if}
            {#if !s.hostConnected}
              <div class="rail-callout" data-testid="adkcu-stage-setup-callout">
                <p class="body-small muted">No host connected yet. Connect a computer or sandbox to control it.</p>
                {#if onNavigate}
                  <button type="button" class="btn sm primary full" onclick={() => onNavigate('setup')}>
                    Open Setup
                  </button>
                {/if}
              </div>
            {:else}
              <p class="body-small muted observer-note">
                Read-only observer view. Start sessions from the floating HUD or CLI.
              </p>
              <button
                type="button"
                class="rail-cmd ui-state-layer"
                data-testid="adkcu-stage-quickstart-cmd"
                aria-label="Copy command: {stageQuickStartCmd}"
                title={stageQuickStartCmd}
                onclick={copyQuickStart}
              >
                <code class="code-text rail-cmd-code">{stageQuickStartCmd}</code>
                <span class="rail-cmd-icon" aria-hidden="true">
                  {#if copiedQuickStart}
                    <Check size={14} strokeWidth={2.2} />
                  {:else}
                    <Copy size={14} strokeWidth={1.85} />
                  {/if}
                </span>
              </button>
            {/if}
          {/if}
        </div>
      </section>

      <section class="acc-card activity-card" aria-label="Session transcript">
        <div class="card-head">
          <h2 class="body-medium-emphasized card-title">Activity</h2>
          {#if s.transcript.length > 0}
            <span class="body-small muted num">{s.transcript.length}</span>
          {/if}
        </div>

        {#if s.transcript.length === 0 && !stageBusy}
          <p class="body-medium muted empty-inline">Commands and replies appear here during an active session.</p>
        {:else}
          <div class="thread-list">
            {#each s.transcript.slice(-12) as msg (msg.id)}
              {#if msg.role === 'user'}
                <div class="thread-user body-medium" class:is-interim={!msg.final}>
                  {#if !msg.final}
                    {#each splitStreamWords(msg.text) as word, idx (idx)}<span class="acc-word-in">{word}</span>{/each}
                  {:else}
                    {msg.text}
                  {/if}
                </div>
              {:else}
                <p class="thread-assistant body-medium" class:is-interim={!msg.final}>
                  {#if !msg.final}
                    {#each splitStreamWords(msg.text) as word, idx (idx)}<span class="acc-word-in">{word}</span>{/each}
                  {:else}
                    {msg.text}
                  {/if}
                </p>
              {/if}
            {/each}
            {#if stageBusy}
              <div class="thread-phase body-small" data-testid="adkcu-stage-phase" role="status" aria-live="polite">
                <span class="thread-phase-dot" aria-hidden="true"></span>
                <span>{stageStatusLabel}</span>
              </div>
            {/if}
          </div>
        {/if}
      </section>
    </aside>
  </div>
</main>

<style>
  .stage-grid {
    display: grid;
    grid-template-columns: minmax(0, 1.55fr) 320px;
    gap: 20px;
    align-items: start;
  }

  .stage-primary {
    display: flex;
    flex-direction: column;
    gap: 16px;
    min-width: 0;
  }

  .stage-card {
    padding: 12px;
  }

  .stage-box {
    position: relative;
    width: 100%;
    aspect-ratio: 1120 / 700;
    overflow: hidden;
    border-radius: 14px;
    background: #141821;
  }

  .stage-canvas {
    position: absolute;
    top: 0;
    left: 0;
    transform-origin: 0 0;
  }

  .stage-hud {
    position: absolute;
    inset: 0;
    pointer-events: none;
    z-index: 40;
  }

  .stage-live-frame {
    position: absolute;
    inset: 0;
    width: 100%;
    height: 100%;
    object-fit: fill;
    display: block;
    opacity: 0;
    pointer-events: none;
    user-select: none;
  }

  .stage-live-frame.ready {
    opacity: 1;
  }

  .stage-illustration-badge {
    position: absolute;
    left: 16px;
    bottom: 16px;
    z-index: 20;
    padding: 4px 10px;
    border-radius: 999px;
    background: rgba(13, 15, 21, 0.78);
    border: 1px solid rgba(255, 255, 255, 0.14);
    color: rgba(242, 244, 248, 0.86);
    font-size: 12px;
    font-weight: 500;
    letter-spacing: 0.02em;
    pointer-events: none;
    user-select: none;
  }

  .stage-rail {
    display: flex;
    flex-direction: column;
    gap: 16px;
    min-width: 0;
  }

  .session-state {
    display: inline-flex;
    align-items: center;
    gap: 10px;
  }

  .session-actions {
    display: flex;
    flex-direction: column;
    gap: 8px;
  }

  .observer-note {
    margin: 0;
  }

  .rail-callout {
    display: flex;
    flex-direction: column;
    gap: 8px;
    padding: 12px;
    border-radius: var(--acc-control-corner);
    background: var(--sys-color-surface-dim);
  }

  .rail-callout.warn {
    background: var(--sys-color-warning-container);
    color: var(--sys-color-on-warning-container);
  }

  .rail-callout p {
    margin: 0;
  }

  .rail-cmd {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    width: 100%;
    padding: 8px 12px;
    border: none;
    border-radius: var(--acc-control-corner);
    background: var(--sys-color-on-surface-low);
    color: var(--sys-color-on-surface);
    cursor: pointer;
    text-align: left;
  }

  .rail-cmd-code {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    min-width: 0;
  }

  .rail-cmd-icon {
    display: inline-flex;
    align-items: center;
    flex-shrink: 0;
    color: var(--sys-color-on-surface-variant);
  }

  .activity-card {
    display: flex;
    flex-direction: column;
  }

  .thread-list {
    display: flex;
    flex-direction: column;
    gap: 16px;
    max-height: 420px;
    overflow-y: auto;
  }

  .thread-user {
    align-self: flex-end;
    max-width: 90%;
    padding: 10px 16px;
    border-radius: 20px;
    background: var(--sys-color-surface-dim);
    color: var(--sys-color-on-surface);
  }

  .thread-assistant {
    margin: 0;
    color: var(--sys-color-on-surface);
  }

  .thread-user.is-interim,
  .thread-assistant.is-interim {
    opacity: 0.78;
  }

  .thread-phase {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    color: var(--sys-color-on-surface-variant);
  }

  .thread-phase-dot {
    width: 6px;
    height: 6px;
    border-radius: 999px;
    flex-shrink: 0;
    background: var(--sys-color-accent-fixed);
    animation: threadPhasePulse 1s var(--acc-ease) infinite alternate;
  }

  @keyframes threadPhasePulse {
    from {
      opacity: 0.35;
    }
    to {
      opacity: 1;
    }
  }

  /* Virtual Desktop Sample inside Stage */
  .desk {
    position: absolute;
    inset: 0;
    background: linear-gradient(155deg, #27344d 0%, #1b2438 55%, #161d2d 100%);
    font-family: var(--sans);
    color: #1c1c1c;
    user-select: none;
  }

  .menubar {
    height: 28px;
    padding: 0 14px;
    background: rgba(17, 17, 17, 0.72);
    color: #eaeaea;
    display: flex;
    align-items: center;
    gap: 16px;
    font-size: 13px;
  }

  .mb-spacer {
    flex: 1;
  }

  .mb-item {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    opacity: 0.85;
  }

  .mb-orb {
    width: 8px;
    height: 8px;
    border-radius: 50%;
    background: #1b89e4;
  }

  .win {
    position: absolute;
    background: #fcfbfa;
    border-radius: 12px;
    box-shadow: 0 18px 40px rgba(0, 0, 0, 0.32);
    overflow: hidden;
  }

  .win.mail {
    left: 42px;
    top: 56px;
    width: 860px;
    height: 556px;
    display: flex;
    flex-direction: column;
  }

  .win-bar {
    height: 38px;
    padding: 0 14px;
    background: #f1f0ef;
    border-bottom: 1px solid rgba(18, 18, 18, 0.08);
    display: flex;
    align-items: center;
    gap: 14px;
    font-size: 13px;
  }

  .lights {
    display: inline-flex;
    gap: 6px;
  }

  .lights i {
    width: 10px;
    height: 10px;
    border-radius: 50%;
    background: rgba(18, 18, 18, 0.16);
    display: block;
  }

  .win-title {
    font-weight: 540;
  }

  .win-title em {
    font-style: normal;
    color: rgba(18, 18, 18, 0.56);
    margin-left: 6px;
  }

  .win-search {
    margin-left: auto;
    padding: 3px 12px;
    border-radius: 999px;
    background: #ffffff;
    color: rgba(18, 18, 18, 0.52);
    font-size: 12px;
  }

  .mail-body {
    flex: 1;
    display: grid;
    grid-template-columns: 184px 256px 1fr;
    min-height: 0;
  }

  .mail-side {
    padding: 14px 12px;
    background: #f5f4f3;
    border-right: 1px solid rgba(18, 18, 18, 0.08);
    font-size: 13px;
  }

  .acct {
    color: rgba(18, 18, 18, 0.56);
    font-size: 12px;
    margin-bottom: 10px;
  }

  .compose-btn {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    padding: 8px 14px;
    border-radius: 999px;
    background: #a9d0fa;
    color: #121212;
    font-weight: 500;
    margin-bottom: 14px;
  }

  .boxes {
    list-style: none;
    margin: 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    gap: 2px;
  }

  .boxes li {
    display: flex;
    justify-content: space-between;
    padding: 6px 10px;
    border-radius: 999px;
    color: rgba(18, 18, 18, 0.7);
  }

  .boxes li.on {
    background: #e3f0fe;
    color: #0d4263;
  }

  .mail-list {
    border-right: 1px solid rgba(18, 18, 18, 0.08);
    padding: 8px;
    display: flex;
    flex-direction: column;
    gap: 4px;
  }

  .mail-item {
    padding: 10px;
    border-radius: 10px;
    font-size: 13px;
  }

  .mail-item.on {
    background: #e3f0fe;
  }

  .mi-top {
    display: flex;
    justify-content: space-between;
    margin-bottom: 2px;
  }

  .mi-subj {
    color: rgba(18, 18, 18, 0.65);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  .mail-read {
    padding: 20px;
    font-size: 13.5px;
    line-height: 1.55;
  }

  .mr-head {
    display: flex;
    align-items: center;
    gap: 10px;
    margin-bottom: 14px;
  }

  .avatar {
    width: 32px;
    height: 32px;
    border-radius: 50%;
    background: #e3f0fe;
    color: #0d4263;
    display: inline-grid;
    place-items: center;
    font-weight: 540;
    font-size: 12px;
  }

  .mr-head span {
    display: block;
    color: rgba(18, 18, 18, 0.56);
    font-size: 12px;
  }

  .mail-read h4 {
    margin: 0 0 10px;
    font-size: 16px;
    font-weight: 540;
  }

  .mail-read p {
    margin: 0 0 10px;
    color: rgba(18, 18, 18, 0.78);
  }

  .win.sheet {
    right: 40px;
    bottom: 42px;
    width: 340px;
    background: #ffffff;
    border: 1px solid rgba(18, 18, 18, 0.08);
    font-size: 13px;
  }

  .sheet-bar {
    padding: 10px 14px;
    background: #f1f0ef;
    font-weight: 540;
  }

  .sheet-field {
    padding: 8px 14px;
    border-bottom: 1px solid rgba(18, 18, 18, 0.08);
    display: flex;
    gap: 10px;
  }

  .sheet-field span {
    color: rgba(18, 18, 18, 0.55);
    width: 48px;
  }

  .sheet-text {
    padding: 12px 14px 28px;
    color: rgba(18, 18, 18, 0.78);
    line-height: 1.5;
  }

  .sheet-foot {
    padding: 10px 14px;
    border-top: 1px solid rgba(18, 18, 18, 0.08);
    display: flex;
    align-items: center;
    justify-content: space-between;
  }

  .send-btn {
    padding: 6px 16px;
    border-radius: 999px;
    background: #0065b0;
    color: #ffffff;
    font-weight: 500;
  }

  .sheet-tools {
    display: inline-flex;
    gap: 10px;
    color: rgba(18, 18, 18, 0.58);
  }

  @media (max-width: 1024px) {
    .stage-grid {
      grid-template-columns: minmax(0, 1fr);
    }
  }

  @media (prefers-reduced-motion: reduce) {
    .thread-phase-dot {
      animation: none;
    }
  }
</style>
