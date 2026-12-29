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
  // ADK Computer Use Control Center — Agent Command Center (ACC) v2 shell.
  // Owns the collapsible left nav rail, hash routing, Light/Dark/System theme,
  // shared client lifecycle/toast, and mounts the active view module.
  import Check from '@lucide/svelte/icons/check'
  import History from '@lucide/svelte/icons/history'
  import Laptop from '@lucide/svelte/icons/laptop'
  import Monitor from '@lucide/svelte/icons/monitor'
  import MonitorPlay from '@lucide/svelte/icons/monitor-play'
  import Moon from '@lucide/svelte/icons/moon'
  import PanelLeftClose from '@lucide/svelte/icons/panel-left-close'
  import PanelLeftOpen from '@lucide/svelte/icons/panel-left-open'
  import Settings from '@lucide/svelte/icons/settings'
  import ShieldAlert from '@lucide/svelte/icons/shield-alert'
  import ShieldCheck from '@lucide/svelte/icons/shield-check'
  import Square from '@lucide/svelte/icons/square'
  import Sun from '@lucide/svelte/icons/sun'
  import { untrack } from 'svelte'
  import ComputerUseOrb from './lib/ComputerUseOrb.svelte'
  import { computerUse } from './lib/client.svelte'
  import { BRAND_NAME } from './lib/protocol'
  import SafetyView from './views/SafetyView.svelte'
  import SessionsView from './views/SessionsView.svelte'
  import SettingsView from './views/SettingsView.svelte'
  import SetupView from './views/SetupView.svelte'
  import StageView from './views/StageView.svelte'
  import {
    applyThemeToDom,
    detectSystemTheme,
    FLAT_TABS,
    initialThemePref,
    NAV_GROUPS,
    parseTabFromHash,
    type ResolvedTheme,
    type TabId,
    type ThemePreference,
  } from './views/shared'

  const nativeSettingsMode =
    typeof location !== 'undefined' && new URLSearchParams(location.search).get('view') === 'settings'

  // Apply resolved theme immediately before first paint.
  const initPref = initialThemePref()
  const initSys = detectSystemTheme()
  applyThemeToDom(initPref === 'system' ? initSys : initPref)

  let activeTab = $state<TabId>(
    nativeSettingsMode ? 'settings' : typeof location !== 'undefined' ? parseTabFromHash(location.hash) : 'overview',
  )
  let railCollapsed = $state(false)
  let themePref = $state<ThemePreference>(initPref)
  let systemTheme = $state<ResolvedTheme>(initSys)
  const resolvedTheme = $derived<ResolvedTheme>(themePref === 'system' ? systemTheme : themePref)
  let savedFlash = $state('')

  const s = $derived(computerUse.state)
  const orbState = $derived(computerUse.orbState)

  const hostStatus = $derived.by(() => {
    if (s.hostConnected) {
      const plat = s.hostPlatform.toLowerCase()
      const prefix =
        plat === 'linux'
          ? 'Linux'
          : plat === 'sandbox' || plat === 'chrome-cdp' || plat === 'cdp'
            ? 'Sandbox'
            : 'Mac'
      return { kind: 'connected' as const, label: s.hostName ? `${prefix} · ${s.hostName}` : `${prefix} host` }
    }
    if (computerUse.demoMode !== 'live') return { kind: 'preview' as const, label: 'Stage preview' }
    return { kind: 'none' as const, label: 'No host connected' }
  })

  const wsLabel = $derived(
    s.phase === 'ready' ? 'Server connected' : s.phase === 'connecting' ? 'Connecting' : 'Server offline',
  )

  // Track OS color scheme changes when themePref === 'system'.
  $effect(() => {
    if (typeof window === 'undefined' || !window.matchMedia) return
    const mq = window.matchMedia('(prefers-color-scheme: dark)')
    const onChange = (e: MediaQueryListEvent) => {
      systemTheme = e.matches ? 'dark' : 'light'
    }
    mq.addEventListener('change', onChange)
    return () => mq.removeEventListener('change', onChange)
  })

  // Sync resolved theme to <html> and persist preference.
  $effect(() => {
    applyThemeToDom(resolvedTheme)
    try {
      window.localStorage?.setItem('adk-cu-theme', themePref)
    } catch {
      // ignore storage errors
    }
  })

  function refreshAll() {
    void computerUse.getSettings({ silent: true })
    void computerUse.getStatus()
    void computerUse.listHosts()
    void computerUse.getAudit(50)
  }

  $effect(() => {
    untrack(() => {
      computerUse.start()
      refreshAll()
    })
    if (nativeSettingsMode) return
    const onHash = () => {
      activeTab = parseTabFromHash(location.hash)
    }
    window.addEventListener('hashchange', onHash)
    return () => window.removeEventListener('hashchange', onHash)
  })

  function selectTab(tab: TabId) {
    if (nativeSettingsMode) {
      activeTab = 'settings'
      return
    }
    activeTab = tab
    if (typeof history !== 'undefined') {
      const hash = tab === 'overview' ? '#/stage' : `#/${tab}`
      history.replaceState(null, '', hash)
    }
  }

  function onNavKeydown(e: KeyboardEvent, tab: TabId) {
    if (e.key !== 'ArrowDown' && e.key !== 'ArrowUp' && e.key !== 'Home' && e.key !== 'End') return
    e.preventDefault()
    const idx = FLAT_TABS.indexOf(tab)
    const nextIdx =
      e.key === 'Home'
        ? 0
        : e.key === 'End'
          ? FLAT_TABS.length - 1
          : (idx + (e.key === 'ArrowDown' ? 1 : -1) + FLAT_TABS.length) % FLAT_TABS.length
    const nextTab = FLAT_TABS[nextIdx]
    selectTab(nextTab)
    const el = document.querySelector<HTMLButtonElement>(`[data-testid="nav-tab-${nextTab}"]`)
    el?.focus()
  }

  function cycleTheme() {
    themePref = themePref === 'light' ? 'dark' : themePref === 'dark' ? 'system' : 'light'
  }

  function flashSaved(label: string) {
    savedFlash = label
    setTimeout(() => {
      if (savedFlash === label) savedFlash = ''
    }, 2000)
  }

  async function savePatch(patch: Parameters<typeof computerUse.updateSettings>[0], label = 'Saved') {
    const res = await computerUse.updateSettings(patch)
    if (res) flashSaved(label)
    return Boolean(res)
  }
</script>

{#snippet navIcon(id: TabId)}
  {#if id === 'overview'}
    <MonitorPlay size={20} strokeWidth={1.75} />
  {:else if id === 'sessions'}
    <History size={20} strokeWidth={1.75} />
  {:else if id === 'safety'}
    <ShieldCheck size={20} strokeWidth={1.75} />
  {:else if id === 'settings'}
    <Settings size={20} strokeWidth={1.75} />
  {:else}
    <Laptop size={20} strokeWidth={1.75} />
  {/if}
{/snippet}

{#snippet headerStop()}
  {#if s.sessionActive}
    <button
      type="button"
      class="btn sm danger-solid"
      data-testid="adkcu-header-stop"
      onclick={() => void computerUse.stop('emergency_stop')}
    >
      <Square size={10} strokeWidth={2.4} fill="currentColor" />
      <span>Stop</span>
    </button>
  {/if}
{/snippet}

{#snippet globalBanners()}
  {#if s.error}
    <div class="banner danger" role="alert">
      <ShieldAlert size={18} strokeWidth={1.85} />
      <span class="body-medium">{s.error}</span>
    </div>
  {/if}

  {#if computerUse.nodeReady === false || s.nodeError}
    <div class="banner danger" role="alert" data-testid="adkcu-node-banner">
      <ShieldAlert size={18} strokeWidth={1.85} />
      <span class="body-medium">
        {#if s.nodeError}
          Node.js 22.13+ required for the JS Canvas worker ({s.nodeError}). Install Node.js 22.13+ or set
          <code>ADK_COMPUTER_USE_NODE_PATH</code>.
        {:else}
          Node.js 22.13+ is required for the JS Canvas worker. Install Node.js 22.13+ or set
          <code>ADK_COMPUTER_USE_NODE_PATH</code>.
        {/if}
      </span>
    </div>
  {/if}

  {#if s.backendInfo && !s.backendInfo.configured && activeTab !== 'settings' && activeTab !== 'setup'}
    <div class="banner warn" role="status" data-testid="adkcu-credentials-banner">
      <ShieldAlert size={18} strokeWidth={1.85} />
      <span class="body-medium">
        Credentials needed. Add a Gemini API key or Vertex AI project in Settings before running commands.
      </span>
      <button type="button" class="btn sm tonal" onclick={() => selectTab('settings')}>Configure credentials</button>
    </div>
  {/if}

  {#if !nativeSettingsMode && computerUse.pendingPairs.length > 0 && activeTab !== 'setup'}
    <div class="banner info">
      <Laptop size={18} strokeWidth={1.85} />
      <span class="body-medium">
        {computerUse.pendingPairs.length === 1
          ? `${computerUse.pendingPairs[0].host_name} wants to connect.`
          : `${computerUse.pendingPairs.length} computers want to connect.`}
      </span>
      <button type="button" class="btn sm tonal" onclick={() => selectTab('setup')}>Enter code</button>
    </div>
  {/if}
{/snippet}

<div class="acc-shell" class:native-settings={nativeSettingsMode} data-testid="adkcu-control-center">
  {#if !nativeSettingsMode}
    <aside class="acc-rail" class:collapsed={railCollapsed} aria-label="{BRAND_NAME} navigation">
      <div class="rail-head">
        {#if !railCollapsed}
          <button
            type="button"
            class="brand-lockup"
            aria-label="{BRAND_NAME} home"
            onclick={() => selectTab('overview')}
          >
            <ComputerUseOrb state={orbState} level={computerUse.audioLevel} size={24} />
            <span class="brand-name">{BRAND_NAME}</span>
          </button>
        {/if}
        <button
          type="button"
          class="icon-btn rail-toggle"
          aria-label={railCollapsed ? 'Expand navigation rail' : 'Collapse navigation rail'}
          title={railCollapsed ? 'Expand navigation' : 'Collapse navigation'}
          data-testid="acc-rail-toggle"
          onclick={() => (railCollapsed = !railCollapsed)}
        >
          {#if railCollapsed}
            <PanelLeftOpen size={20} strokeWidth={1.75} />
          {:else}
            <PanelLeftClose size={20} strokeWidth={1.75} />
          {/if}
        </button>
      </div>

      <nav class="rail-nav" aria-label="{BRAND_NAME} views">
        <div role="tablist" aria-orientation="vertical" aria-label="{BRAND_NAME} views">
          {#each NAV_GROUPS as group, gIdx (group.id)}
            <div class="rail-group" class:first={gIdx === 0}>
              <div class="rail-group-head" aria-hidden={railCollapsed}>
                {#if railCollapsed}
                  <span class="rail-group-divider" data-nav-group-divider></span>
                {:else}
                  <span class="rail-group-label body-small">{group.label}</span>
                {/if}
              </div>
              {#each group.items as item (item.id)}
                {@const selected = activeTab === item.id}
                <button
                  type="button"
                  role="tab"
                  class="rail-item ui-state-layer"
                  class:selected
                  data-testid="nav-tab-{item.id}"
                  aria-selected={selected}
                  aria-label={item.label}
                  title={railCollapsed ? item.label : undefined}
                  tabindex={selected ? 0 : -1}
                  onclick={() => selectTab(item.id)}
                  onkeydown={(e) => onNavKeydown(e, item.id)}
                >
                  <span class="rail-icon" aria-hidden="true">
                    {@render navIcon(item.id)}
                  </span>
                  {#if !railCollapsed}
                    <span class="rail-label body-medium">{item.label}</span>
                    {#if item.id === 'safety' && s.pendingSafety}
                      <span class="rail-badge warn">1</span>
                    {:else if item.id === 'setup' && computerUse.pendingPairs.length > 0}
                      <span class="rail-badge num">{computerUse.pendingPairs.length}</span>
                    {/if}
                  {:else if (item.id === 'safety' && s.pendingSafety) || (item.id === 'setup' && computerUse.pendingPairs.length > 0)}
                    <span class="rail-dot" aria-hidden="true"></span>
                  {/if}
                </button>
              {/each}
            </div>
          {/each}
        </div>
      </nav>

      <div class="rail-footer">
        <button
          type="button"
          class="rail-host ui-state-layer"
          data-testid="adkcu-host-badge"
          title="{hostStatus.label} · {wsLabel}"
          aria-label="Host status: {hostStatus.label}"
          onclick={() => {
            if (hostStatus.kind === 'none') selectTab('setup')
            else refreshAll()
          }}
        >
          <span class="status-dot host-{hostStatus.kind}" aria-hidden="true"></span>
          {#if !railCollapsed}
            <span class="rail-host-label body-small">{hostStatus.label}</span>
          {/if}
        </button>

        {#if railCollapsed}
          <button
            type="button"
            class="icon-btn"
            data-testid="adk-cu-theme-toggle"
            aria-label="Theme: {themePref}. Click to switch"
            title="Theme: {themePref}"
            onclick={cycleTheme}
          >
            {#if themePref === 'dark'}
              <Moon size={18} strokeWidth={1.75} />
            {:else if themePref === 'light'}
              <Sun size={18} strokeWidth={1.75} />
            {:else}
              <Monitor size={18} strokeWidth={1.75} />
            {/if}
          </button>
        {:else}
          <div class="theme-switch" role="group" aria-label="Appearance">
            <button
              type="button"
              class="theme-seg ui-state-layer"
              class:active={themePref === 'light'}
              aria-pressed={themePref === 'light'}
              data-testid="adk-cu-theme-light"
              title="Light"
              onclick={() => (themePref = 'light')}
            >
              <Sun size={15} strokeWidth={1.85} />
              <span>Light</span>
            </button>
            <button
              type="button"
              class="theme-seg ui-state-layer"
              class:active={themePref === 'dark'}
              aria-pressed={themePref === 'dark'}
              data-testid="adk-cu-theme-dark"
              title="Dark"
              onclick={() => (themePref = 'dark')}
            >
              <Moon size={15} strokeWidth={1.85} />
              <span>Dark</span>
            </button>
            <button
              type="button"
              class="theme-seg ui-state-layer"
              class:active={themePref === 'system'}
              aria-pressed={themePref === 'system'}
              data-testid="adk-cu-theme-toggle"
              title="Match system"
              onclick={() => (themePref = 'system')}
            >
              <Monitor size={15} strokeWidth={1.85} />
              <span>System</span>
            </button>
          </div>
        {/if}
      </div>
    </aside>
  {/if}

  <div class="acc-canvas ui-canvas">
    <div class="page-inner">
      {#if activeTab === 'overview'}
        <StageView banners={globalBanners} onNavigate={selectTab} />
      {:else if activeTab === 'sessions'}
        <SessionsView banners={globalBanners} {headerStop} onSelectTab={selectTab} />
      {:else if activeTab === 'safety'}
        <SafetyView banners={globalBanners} {headerStop} onSelectTab={selectTab} />
      {:else if activeTab === 'settings'}
        <SettingsView
          banners={globalBanners}
          {headerStop}
          {nativeSettingsMode}
          {themePref}
          {resolvedTheme}
          onCycleTheme={cycleTheme}
          onSavePatch={savePatch}
        />
      {:else if activeTab === 'setup'}
        <SetupView banners={globalBanners} {headerStop} onNavigate={selectTab} />
      {/if}
    </div>
  </div>

  {#if savedFlash}
    {#key savedFlash}
      <div class="toast" role="status" aria-live="polite">
        <Check size={15} strokeWidth={2.2} />
        <span class="body-small-emphasized">{savedFlash}</span>
      </div>
    {/key}
  {/if}
</div>

<style>
  /* ACC v2 Shell Layout: Collapsible Left Nav Rail + Content Canvas */
  .acc-shell {
    display: flex;
    min-height: 100vh;
    background: var(--sys-color-surface);
    color: var(--sys-color-on-surface);
  }

  .acc-rail {
    position: sticky;
    top: 0;
    height: 100vh;
    width: 260px;
    flex-shrink: 0;
    display: flex;
    flex-direction: column;
    background: var(--sys-color-nav-rail-surface);
    box-shadow: inset -1px 0 0 var(--sys-color-on-surface-low);
    padding: 8px 12px 14px;
    transition: width 200ms var(--acc-ease);
    z-index: 10;
  }

  .acc-rail.collapsed {
    width: 68px;
    padding: 8px 10px 14px;
  }

  .rail-head {
    height: 44px;
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    padding-left: 6px;
  }

  .acc-rail.collapsed .rail-head {
    justify-content: center;
    padding-left: 0;
  }

  .brand-lockup {
    display: inline-flex;
    align-items: center;
    gap: 10px;
    min-width: 0;
    padding: 4px 6px 4px 2px;
    border: none;
    border-radius: var(--acc-pill-corner);
    background: transparent;
    color: var(--sys-color-on-surface);
    cursor: pointer;
    text-align: left;
  }

  .brand-name {
    font-size: 15px;
    font-weight: 540;
    line-height: 20px;
    font-variation-settings: 'wdth' 94, 'wght' 540;
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  .rail-nav {
    flex: 1;
    display: flex;
    flex-direction: column;
    padding-top: 8px;
    overflow-y: auto;
  }

  .rail-group {
    padding-top: 14px;
    display: flex;
    flex-direction: column;
    gap: 2px;
  }

  .rail-group.first {
    padding-top: 6px;
  }

  .rail-group-head {
    height: 32px;
    display: flex;
    align-items: center;
    padding: 0 12px;
  }

  .acc-rail.collapsed .rail-group-head {
    justify-content: center;
    padding: 0;
  }

  .rail-group-label {
    color: var(--sys-color-on-surface-variant);
    white-space: nowrap;
  }

  .rail-group-divider {
    width: 20px;
    height: 1px;
    background: var(--sys-color-on-surface-low);
  }

  .rail-item {
    position: relative;
    display: flex;
    align-items: center;
    gap: 12px;
    height: 40px;
    width: 100%;
    padding: 0 12px;
    border: none;
    border-radius: var(--acc-pill-corner);
    background: transparent;
    color: var(--sys-color-on-surface);
    cursor: pointer;
    text-align: left;
    transition:
      background-color 150ms var(--acc-ease),
      color 150ms var(--acc-ease);
  }

  .acc-rail.collapsed .rail-item {
    justify-content: center;
    padding: 0;
    width: 48px;
    margin-inline: auto;
  }

  .rail-item.selected {
    background: var(--sys-color-accent-container);
    color: var(--color-on-secondary-container);
  }

  .rail-icon {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    width: 20px;
    height: 20px;
    flex-shrink: 0;
  }

  .rail-label {
    color: inherit;
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  .rail-badge {
    margin-left: auto;
    min-width: 20px;
    height: 20px;
    padding: 0 6px;
    border-radius: var(--acc-pill-corner);
    background: var(--sys-color-on-surface-low);
    color: var(--sys-color-on-surface);
    display: inline-flex;
    align-items: center;
    justify-content: center;
    font-size: 13px;
  }

  .rail-badge.warn {
    background: var(--sys-color-warning-container);
    color: var(--sys-color-on-warning-container);
  }

  .rail-dot {
    position: absolute;
    top: 8px;
    right: 10px;
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: var(--sys-color-warning);
  }

  .rail-footer {
    display: flex;
    flex-direction: column;
    gap: 8px;
    padding-top: 12px;
    border-top: 1px solid var(--sys-color-on-surface-low);
  }

  .acc-rail.collapsed .rail-footer {
    align-items: center;
  }

  .rail-host {
    display: flex;
    align-items: center;
    gap: 10px;
    min-height: 36px;
    width: 100%;
    padding: 0 12px;
    border: none;
    border-radius: var(--acc-pill-corner);
    background: transparent;
    color: var(--sys-color-on-surface);
    cursor: pointer;
    text-align: left;
  }

  .acc-rail.collapsed .rail-host {
    width: 36px;
    justify-content: center;
    padding: 0;
  }

  .rail-host-label {
    color: var(--sys-color-on-surface-variant);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  .theme-switch {
    display: grid;
    grid-template-columns: repeat(3, 1fr);
    gap: 2px;
    padding: 3px;
    border-radius: var(--acc-pill-corner);
    background: var(--sys-color-surface-dim);
  }

  .theme-seg {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    gap: 4px;
    height: 30px;
    padding: 0 6px;
    border: none;
    border-radius: var(--acc-pill-corner);
    background: transparent;
    color: var(--sys-color-on-surface-variant);
    font-size: 13px;
    cursor: pointer;
    transition:
      background-color 150ms var(--acc-ease),
      color 150ms var(--acc-ease);
  }

  .theme-seg.active {
    background: var(--sys-color-surface-bright);
    color: var(--sys-color-on-surface);
    box-shadow: inset 0 0 0 1px var(--acc-card-edge);
  }

  /* Content Canvas */
  .acc-canvas {
    flex: 1;
    min-width: 0;
    background: var(--sys-color-surface);
    min-height: 100vh;
  }

  .page-inner {
    max-width: 1240px;
    margin-inline: auto;
    padding: 24px 32px 56px;
    display: flex;
    flex-direction: column;
    gap: 24px;
  }

  .native-settings .page-inner {
    max-width: 1040px;
    padding: 20px 24px 40px;
  }

  @media (max-width: 720px) {
    .acc-rail {
      width: 68px;
      padding: 8px 10px 14px;
    }

    .page-inner {
      padding: 20px 16px 40px;
    }
  }
</style>
