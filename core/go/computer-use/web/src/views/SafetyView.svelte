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
  import ShieldCheck from '@lucide/svelte/icons/shield-check'
  import Square from '@lucide/svelte/icons/square'
  import type { Snippet } from 'svelte'
  import { computerUse } from '../lib/client.svelte'
  import { BRAND_NAME, type SafetyTier } from '../lib/protocol'
  import type { TabId } from './shared'

  type SafetyFilter = 'all' | SafetyTier | 'audit'

  interface Props {
    banners?: Snippet
    headerStop?: Snippet
    onSelectTab: (tab: TabId) => void
  }

  let { banners, headerStop, onSelectTab }: Props = $props()

  const TIER_LABEL: Record<SafetyTier, string> = {
    safe: 'Safe',
    review_pause: 'Review pause',
    confirm_required: 'Confirm',
    block: 'Blocked',
  }

  const TIER_ORDER: SafetyTier[] = ['safe', 'review_pause', 'confirm_required', 'block']

  let safetyFilter = $state<SafetyFilter>('all')

  const s = $derived(computerUse.state)

  const tierCounts = $derived.by(() => {
    const c: Record<string, number> = { safe: 0, review_pause: 0, confirm_required: 0, block: 0 }
    for (const item of s.safetyHistory) c[item.verdict.tier] = (c[item.verdict.tier] ?? 0) + 1
    return c
  })

  const filteredSafety = $derived(
    safetyFilter === 'all'
      ? s.safetyHistory
      : safetyFilter === 'audit'
        ? []
        : s.safetyHistory.filter((item) => item.verdict.tier === safetyFilter),
  )

  const showAuditEntries = $derived(safetyFilter === 'all' || safetyFilter === 'audit')

  function formatTs(sec: number): string {
    const ms = sec > 1e12 ? sec : sec * 1000
    try {
      return new Date(ms).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit' })
    } catch {
      return ''
    }
  }

  function probOf(probs: Record<string, number> | undefined, tier: SafetyTier): number {
    const v = probs?.[tier]
    return typeof v === 'number' && Number.isFinite(v) ? Math.max(0, Math.min(1, v)) : 0
  }

  function hasAntiStale(item: {
    action: { verify_crop_phash?: string | null } | null
    verdict: { reason: string }
  }): boolean {
    return !!item.action?.verify_crop_phash || /stale|phash|dhash|crop/i.test(item.verdict.reason)
  }
</script>

<header class="page-header">
  <h1 class="display-medium">Safety</h1>

  <div class="header-actions">
    <div class="choice-group" role="group" aria-label="Filter safety log">
      {#each [{ id: 'all', label: 'All', n: s.safetyHistory.length }, { id: 'review_pause', label: 'Review', n: tierCounts.review_pause }, { id: 'confirm_required', label: 'Confirm', n: tierCounts.confirm_required }, { id: 'block', label: 'Blocked', n: tierCounts.block }, { id: 'safe', label: 'Safe', n: tierCounts.safe }, { id: 'audit', label: 'Audit', n: computerUse.audit.length }] as flt (flt.id)}
        <button
          type="button"
          class:on={safetyFilter === flt.id}
          onclick={() => (safetyFilter = flt.id as SafetyFilter)}
        >
          {flt.label}<span class="choice-sub">{flt.n}</span>
        </button>
      {/each}
    </div>
    <button type="button" class="btn sm quiet" onclick={() => onSelectTab('settings')}>Guardrails</button>
    {@render headerStop?.()}
  </div>
</header>

<main class="page-body">
  {@render banners?.()}

  <!-- SAFETY: Active gate observer & check/audit log -->
  <div class="safety-main" data-testid="adkcu-safety-timeline">
    {#if s.pendingSafety}
      {@const v = s.pendingSafety.verdict}
      <section class="acc-card gate-card tier-{v.tier}">
        <div class="gate-top">
          <span class="status-chip tier-{v.tier} body-small">{TIER_LABEL[v.tier]}</span>
          <span class="code-text muted num">{Math.round(v.latency_ms)} ms</span>
        </div>
        <div class="body-large-emphasized">{v.summary || v.action_id}</div>
        <p class="body-medium muted gate-reason">{v.reason}</p>
        <div class="gate-actions">
          <span class="body-small muted">
            Confirm or cancel from the floating HUD on the host computer.
          </span>
          <button
            type="button"
            class="btn sm danger-solid"
            onclick={() => void computerUse.stop('observer_safety_stop')}
          >
            <Square size={10} strokeWidth={2.4} fill="currentColor" />
            <span>Emergency stop</span>
          </button>
        </div>
      </section>
    {/if}

      {#if filteredSafety.length === 0 && (!showAuditEntries || computerUse.audit.length === 0)}
        <div class="empty-lockup compact">
          <ShieldCheck size={28} strokeWidth={1.5} />
          <h2 class="headline-small">Nothing logged yet</h2>
          <p class="body-medium muted">
            Action verdicts appear here as {BRAND_NAME} works. Preview a safety gate on Stage anytime.
          </p>
          <button type="button" class="btn tonal" onclick={() => onSelectTab('overview')}>Preview on Stage</button>
        </div>
      {:else}
        <section class="acc-card log-card">
          <ul class="log-list">
            {#each filteredSafety as item, idx (`sh-${item.verdict.action_id}-${idx}`)}
              {@const top = probOf(item.verdict.probabilities, item.verdict.tier)}
              <li class="log-row">
                <span class="status-chip tier-{item.verdict.tier} body-small">
                  {TIER_LABEL[item.verdict.tier]}
                </span>
                <div class="log-copy">
                  <div class="body-medium">{item.verdict.summary || item.verdict.action_id}</div>
                  <div class="body-small muted">
                    {item.verdict.reason}
                    {#if hasAntiStale(item)}<span> · Screen re-checked</span>{/if}
                    {#if item.resolution}<span> · {item.resolution}</span>{/if}
                  </div>
                </div>
                <div class="prob" title="Confidence by tier">
                  <span class="body-small muted num">{Math.round(top * 100)}%</span>
                  <span class="prob-bar" aria-hidden="true">
                    {#each TIER_ORDER as t (t)}
                      {@const p = probOf(item.verdict.probabilities, t)}
                      {#if p > 0}
                        <span class="prob-seg tier-{t}" style:flex-grow={p}></span>
                      {/if}
                    {/each}
                  </span>
                </div>
                <span class="code-text muted num">{Math.round(item.verdict.latency_ms)} ms</span>
                <span class="code-text muted num">{formatTs(item.ts)}</span>
              </li>
            {/each}
            {#if showAuditEntries}
              {#each computerUse.audit as entry (entry.seq)}
                <li class="log-row">
                  <span class="status-chip neutral body-small">{entry.kind}</span>
                  <div class="log-copy">
                    <div class="body-medium">{entry.summary}</div>
                  </div>
                  <span></span>
                  <span></span>
                  <span class="code-text muted num">{formatTs(entry.ts)}</span>
                </li>
              {/each}
            {/if}
          </ul>
        </section>
      {/if}
  </div>
</main>

<style>
  .safety-main {
    display: flex;
    flex-direction: column;
    gap: 20px;
    max-width: 960px;
    min-width: 0;
  }

  .gate-card {
    display: flex;
    flex-direction: column;
    gap: 10px;
  }

  .gate-top {
    display: flex;
    align-items: center;
    justify-content: space-between;
  }

  .gate-reason {
    margin: 0;
  }

  .gate-actions {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
    padding-top: 6px;
  }

  .log-card {
    padding: 8px 16px;
  }

  .log-list {
    list-style: none;
    margin: 0;
    padding: 0;
  }

  .log-row {
    display: grid;
    grid-template-columns: auto minmax(0, 1fr) auto auto auto;
    align-items: center;
    gap: 14px;
    min-height: 52px;
    padding: 12px 8px;
    border-top: 1px solid var(--sys-color-on-surface-low);
  }

  .log-row:first-child {
    border-top: none;
  }

  .log-copy {
    min-width: 0;
    display: flex;
    flex-direction: column;
    gap: 2px;
  }

  .prob {
    display: inline-flex;
    align-items: center;
    gap: 8px;
  }

  .prob-bar {
    width: 56px;
    height: 6px;
    border-radius: 999px;
    overflow: hidden;
    display: flex;
    background: var(--sys-color-on-surface-low);
  }

  .prob-seg.tier-safe {
    background: var(--sys-color-positive);
  }
  .prob-seg.tier-review_pause,
  .prob-seg.tier-confirm_required {
    background: var(--sys-color-warning);
  }
  .prob-seg.tier-block {
    background: var(--sys-color-error);
  }
</style>
