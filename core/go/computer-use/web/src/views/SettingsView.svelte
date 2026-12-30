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

<script lang="ts" module>
  import type { SettingsDraft } from '../lib/settings_draft'

  // Preserve staged settings across tab switches inside the Control Center shell.
  let persistedDraft: SettingsDraft | null = null
  let persistedServerSnapshot: SettingsDraft | null = null
  let persistedMemoryDraft: string | null = null
</script>

<script lang="ts">
  import ChevronDown from '@lucide/svelte/icons/chevron-down'
  import Info from '@lucide/svelte/icons/info'
  import Lock from '@lucide/svelte/icons/lock'
  import Moon from '@lucide/svelte/icons/moon'
  import ShieldAlert from '@lucide/svelte/icons/shield-alert'
  import Sun from '@lucide/svelte/icons/sun'
  import { onMount, untrack, type Snippet } from 'svelte'
  import { computerUse } from '../lib/client.svelte'
  import {
    type ActionSpeed,
    type BackendMode,
    type MemoryFile,
    type PointerTolerance,
    type SafetyMode,
  } from '../lib/protocol'
  import {
    buildStagedSettingsPatch,
    countStagedChanges,
    draftFromSettings,
    mergeServerSettingsIntoDraft,
    normalizeReviewPause,
    type ListeningMode,
  } from '../lib/settings_draft'
  import {
    formatKeys,
    type ResolvedTheme,
    type SavePatchFn,
    type ThemePreference,
  } from './shared'

  type SettingsBridgeWindow = Window & {
    webkit?: {
      messageHandlers?: {
        adkcuSettings?: { postMessage: (msg: Record<string, unknown>) => void }
      }
    }
    __adkcuSettingsSetApiKeyDirty?: (dirty: boolean) => void
    __adkcuSettingsRequestSave?: () => void
  }

  interface Props {
    banners?: Snippet
    headerStop?: Snippet
    nativeSettingsMode: boolean
    themePref: ThemePreference
    resolvedTheme: ResolvedTheme
    onCycleTheme: () => void
    onSavePatch: SavePatchFn
  }

  let {
    banners,
    headerStop,
    nativeSettingsMode,
    themePref,
    resolvedTheme,
    onCycleTheme,
    onSavePatch,
  }: Props = $props()

  const MODEL_DEFAULTS = {
    live: 'gemini-transcribe-live-1',
    planner: 'gemini-helium',
    decisions: 'gemini-decision-2',
  }

  const OVERLAY_FADE_OPTIONS = [
    { value: 0, label: 'Off' },
    { value: 5, label: '5s' },
    { value: 10, label: '10s' },
    { value: 30, label: '30s' },
    { value: 60, label: '60s' },
  ]

  // Matches store.MaxMemoryFileChars (500 tokens at ~4 characters each).
  const MEMORY_MAX_CHARS = 2000

  let memoryFile = $state<MemoryFile | null>(null)
  let memoryDraft = $state('')
  let memoryBusy = $state(false)
  let memoryStatus = $state('')
  let memoryError = $state('')
  let confirmClearMemory = $state(false)

  const BACKEND_MODE_OPTIONS: ReadonlyArray<{ value: BackendMode; label: string }> = [
    { value: 'auto', label: 'Auto' },
    { value: 'aistudio', label: 'AI Studio' },
    { value: 'vertex', label: 'Vertex AI' },
  ]

  const VERTEX_LIVE_REGION_OPTIONS: ReadonlyArray<{ value: 'us' | 'eu'; label: string }> = [
    { value: 'us', label: 'us' },
    { value: 'eu', label: 'eu' },
  ]

  let apiKeyDraft = $state('')
  let apiKeyBusy = $state(false)
  let apiKeyStatus = $state('')
  let apiKeyError = $state('')

  let confirmReset = $state(false)
  let resetDone = $state('')

  // Staged settings state committed together by the single Save button.
  const initialServer = draftFromSettings(computerUse.state.settings)
  let lastSyncedServer: SettingsDraft = persistedServerSnapshot ?? initialServer
  let draft = $state<SettingsDraft>(
    persistedDraft
      ? mergeServerSettingsIntoDraft(persistedDraft, lastSyncedServer, initialServer)
      : initialServer,
  )
  if (persistedDraft) {
    lastSyncedServer = initialServer
  }
  let externalApiKeyDirty = $state(false)
  let savingAll = $state(false)
  let saveNotice = $state('')

  const LISTENING_MODE_OPTIONS: ReadonlyArray<{ value: ListeningMode; label: string }> = [
    { value: 'smart', label: 'Smart filter' },
    { value: 'wake_word', label: 'Wake phrase' },
    { value: 'push_to_talk', label: 'Push-to-Talk' },
  ]

  const s = $derived(computerUse.state)

  const listeningModeDescription = $derived(
    draft.listening_mode === 'push_to_talk'
      ? 'Hold ⌃⇧Space on macOS to speak instead of always-on mic.'
      : draft.listening_mode === 'wake_word'
        ? 'Stays quiet until you say your wake phrase, then stays awake for follow-up commands.'
        : 'Acts when you speak to it; automatically filters background chatter.',
  )

  const shortcutRemappedMac = $derived(draft.shortcut.trim().toLowerCase() === 'ctrl+space')
  const shortcutKeys = $derived(formatKeys(draft.shortcut))

  const stagedPatch = $derived(buildStagedSettingsPatch(draft, s.settings))
  const settingsDirty = $derived(Object.keys(stagedPatch).length > 0)
  const memoryDirty = $derived(memoryFile !== null && memoryDraft !== memoryFile.content)
  const apiKeyDirty = $derived(apiKeyDraft.trim().length > 0)
  const stagedChangeCount = $derived(
    countStagedChanges(stagedPatch, memoryDirty, apiKeyDirty || externalApiKeyDirty),
  )
  const hasUnsavedChanges = $derived(stagedChangeCount > 0)

  const hasSavedKeyFile = $derived(s.backendInfo?.api_key_source === 'file')
  const showAIStudioControls = $derived(draft.backend === 'aistudio' || draft.backend === 'auto')
  const showVertexControls = $derived(draft.backend === 'vertex' || draft.backend === 'auto')
  const showVertexRegion = $derived(draft.backend === 'vertex' || s.backendInfo?.backend === 'vertex')
  const vertexLiveRegion = $derived<'us' | 'eu'>(
    (draft.location || s.backendInfo?.live_location || 'us').trim().toLowerCase() === 'eu' ? 'eu' : 'us',
  )

  const memoryMaxTokens = $derived(memoryFile?.max_tokens ?? 500)
  const memoryUsedTokens = $derived(
    memoryDirty ? Math.ceil([...memoryDraft.trim()].length / 4) : (memoryFile?.used_tokens ?? 0),
  )

  const backendSummary = $derived.by(() => {
    const info = s.backendInfo
    if (!info) {
      return { label: 'Checking...', tone: 'neutral', detail: 'Checking active model backend.' }
    }
    const isAuto = (s.settings.backend || 'auto') === 'auto'
    if (info.backend === 'vertex') {
      if (!info.configured) {
        return {
          label: 'Vertex AI · Project needed',
          tone: 'warn',
          detail: 'Vertex AI is selected, but no Google Cloud project is configured.',
        }
      }
      const parts: string[] = []
      if (info.project) parts.push(`Project ${info.project}`)
      const regions = [info.live_location, info.planner_location].filter(Boolean)
      if (regions.length === 2 && regions[0] !== regions[1]) {
        parts.push(`Live ${regions[0]}, Planner ${regions[1]}`)
      } else if (regions.length > 0) {
        parts.push(`Region ${regions[0]}`)
      }
      const suffix = parts.length ? parts.join(' · ') : 'Using Vertex AI credentials.'
      return {
        label: 'Vertex AI',
        tone: 'accent',
        detail: isAuto ? `Auto-detected Vertex AI · ${suffix}` : suffix,
      }
    }
    if (info.backend === 'aistudio') {
      if (!info.configured) {
        return {
          label: 'AI Studio · Key needed',
          tone: 'warn',
          detail: 'Google AI Studio is selected. Save an API key below or set GEMINI_API_KEY.',
        }
      }
      const sourceText =
        info.api_key_source === 'file'
          ? 'saved key file'
          : info.api_key_source === 'env'
            ? 'GEMINI_API_KEY env'
            : 'API key'
      return {
        label: 'AI Studio',
        tone: 'ok',
        detail: isAuto
          ? `Auto-detected Google AI Studio (${sourceText}).`
          : `Using Google AI Studio (${sourceText}).`,
      }
    }
    return {
      label: 'Not configured',
      tone: 'warn',
      detail: 'Add a Google AI Studio API key or a Google Cloud project for Vertex AI below.',
    }
  })

  // Sync untouched fields whenever server settings update while keeping staged edits intact.
  // Skip while savingAll is in flight so optimistic PATCH updates + rollback never clobber staged drafts.
  $effect(() => {
    const nextServer = draftFromSettings(s.settings)
    if (untrack(() => savingAll)) return
    const prev = lastSyncedServer
    lastSyncedServer = nextServer
    draft = mergeServerSettingsIntoDraft(untrack(() => draft), prev, nextServer)
  })

  // Persist staged draft in module scope across tab switches and notify native SettingsWindow
  // so its Clear button disables while unsaved web edits exist.
  $effect(() => {
    const snap: SettingsDraft = { ...draft }
    persistedDraft = snap
    persistedServerSnapshot = lastSyncedServer
    postNativeSettingsBridge({ webDirty: settingsDirty || memoryDirty })
  })

  $effect(() => {
    if (memoryFile !== null) {
      persistedMemoryDraft = memoryDraft === memoryFile.content ? null : memoryDraft
    }
  })

  function postNativeSettingsBridge(msg: Record<string, unknown>) {
    if (typeof window === 'undefined') return
    ;(window as SettingsBridgeWindow).webkit?.messageHandlers?.adkcuSettings?.postMessage(msg)
  }

  function stepReviewPause(delta: number) {
    draft.review_pause_s = normalizeReviewPause((Number(draft.review_pause_s) || 0) + delta)
  }

  function discardAllChanges() {
    const committed = draftFromSettings(s.settings)
    lastSyncedServer = committed
    draft = committed
    persistedDraft = null
    persistedServerSnapshot = null
    if (memoryFile !== null) {
      memoryDraft = memoryFile.content
    }
    persistedMemoryDraft = null
    memoryError = ''
    memoryStatus = ''
    apiKeyDraft = ''
    apiKeyError = ''
    apiKeyStatus = ''
    computerUse.settingsError = ''
    saveNotice = ''
    if (externalApiKeyDirty) {
      postNativeSettingsBridge({ action: 'discardApiKey' })
    }
  }

  async function clearSavedAPIKey() {
    apiKeyBusy = true
    apiKeyStatus = ''
    apiKeyError = ''
    try {
      await computerUse.clearAPIKey()
      apiKeyDraft = ''
      apiKeyStatus = 'Removed saved API key.'
    } catch (e) {
      apiKeyError = e instanceof Error ? e.message : String(e)
    } finally {
      apiKeyBusy = false
    }
  }

  async function commitAllChanges() {
    if (savingAll || !hasUnsavedChanges) return
    savingAll = true
    saveNotice = ''
    memoryError = ''
    apiKeyError = ''
    apiKeyStatus = ''
    try {
      const submitted: SettingsDraft = { ...draft }
      const patch = buildStagedSettingsPatch(submitted, s.settings)
      const needsSettings = Object.keys(patch).length > 0
      const needsMemory = memoryDirty && Boolean(memoryFile?.path)
      const pendingKey = apiKeyDraft.trim()
      const needsInlineApiKey = pendingKey.length > 0
      const needsExternalApiKey = externalApiKeyDirty

      if (needsInlineApiKey) {
        apiKeyBusy = true
        try {
          await computerUse.saveAPIKey(pendingKey)
          apiKeyDraft = ''
          apiKeyStatus = 'Saved to ~/.config/adk-computer-use/api_key (0600).'
        } catch (e) {
          apiKeyError = e instanceof Error ? e.message : String(e)
          return
        } finally {
          apiKeyBusy = false
        }
      }

      if (needsSettings) {
        const ok = await onSavePatch(patch, 'Settings saved')
        if (!ok) return
        const committedAfter = draftFromSettings(s.settings)
        lastSyncedServer = committedAfter
        draft = mergeServerSettingsIntoDraft(draft, submitted, committedAfter)
      }

      if (needsMemory) {
        const ok = await syncMemory(computerUse.saveMemoryFile(memoryDraft), 'Memory saved.')
        if (!ok) return
        persistedMemoryDraft = null
      }

      if (needsExternalApiKey) {
        // Commit native API key last; native clears dirty=false only once write succeeds.
        postNativeSettingsBridge({ action: 'commitApiKey' })
        return
      }

      saveNotice = 'All changes saved.'
    } finally {
      savingAll = false
    }
  }

  async function syncMemory(request: Promise<MemoryFile>, done = '', preservePersisted = false): Promise<boolean> {
    memoryBusy = true
    memoryStatus = ''
    memoryError = ''
    try {
      const file = await request
      memoryFile = file
      memoryDraft = preservePersisted && persistedMemoryDraft !== null ? persistedMemoryDraft : file.content
      memoryStatus = done
      return true
    } catch (e) {
      memoryError = e instanceof Error ? e.message : String(e)
      return false
    } finally {
      memoryBusy = false
      confirmClearMemory = false
    }
  }

  onMount(() => {
    void syncMemory(computerUse.getMemoryFile(), '', true)
    if (typeof window === 'undefined') return
    const w = window as SettingsBridgeWindow
    w.__adkcuSettingsSetApiKeyDirty = (dirty: boolean) => {
      externalApiKeyDirty = Boolean(dirty)
    }
    w.__adkcuSettingsRequestSave = () => {
      void commitAllChanges()
    }
    postNativeSettingsBridge({ ready: true })

    const onKeydown = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && !e.shiftKey && !e.altKey && e.key.toLowerCase() === 's') {
        e.preventDefault()
        void commitAllChanges()
      }
    }
    window.addEventListener('keydown', onKeydown)
    return () => {
      window.removeEventListener('keydown', onKeydown)
      delete w.__adkcuSettingsSetApiKeyDirty
      delete w.__adkcuSettingsRequestSave
    }
  })

  async function doClearLog() {
    const res = await computerUse.resetMemory()
    confirmReset = false
    if (res) {
      resetDone = `Cleared ${res.audit_deleted} action log entries and memory.`
      void syncMemory(computerUse.getMemoryFile())
    }
  }
</script>

{#snippet pillSwitch(
  checked: boolean,
  label: string,
  offTestId: string,
  onTestId: string,
  onSet: (next: boolean) => void,
  groupTestId?: string,
)}
  <div class="choice-group bool-toggle" role="group" aria-label={label} data-testid={groupTestId}>
    <button
      type="button"
      class:on={!checked}
      aria-pressed={!checked}
      data-testid={offTestId}
      onclick={() => onSet(false)}
    >
      Off
    </button>
    <button
      type="button"
      class:on={checked}
      class:is-on={checked}
      aria-pressed={checked}
      data-testid={onTestId}
      onclick={() => onSet(true)}
    >
      On
    </button>
  </div>
{/snippet}

<header class="page-header">
  <h1 class="display-medium">Settings</h1>

  <div class="header-actions">
    {#if nativeSettingsMode}
      <button
        type="button"
        class="icon-btn"
        data-testid="adk-cu-theme-toggle"
        aria-label="Switch appearance"
        title="Theme: {themePref}"
        onclick={onCycleTheme}
      >
        {#if resolvedTheme === 'dark'}
          <Sun size={18} strokeWidth={1.75} />
        {:else}
          <Moon size={18} strokeWidth={1.75} />
        {/if}
      </button>
    {/if}
    {@render headerStop?.()}
  </div>
</header>

<main class="page-body">
  {@render banners?.()}

  <!-- SETTINGS: Streamlined primary cards + collapsed Advanced, committed by one unified Save bar -->
  <div class="settings-col" data-testid="adkcu-settings">
      {#if computerUse.settingsError}
        <div class="banner danger" role="alert" data-testid="adkcu-settings-error">
          <ShieldAlert size={18} strokeWidth={1.85} />
          <span class="body-medium">{computerUse.settingsError}</span>
        </div>
      {/if}

      <section class="acc-card" id="set-backend" aria-labelledby="set-backend-h">
        <div class="card-head">
          <h2 class="headline-small" id="set-backend-h">Model backend</h2>
          <span class="status-chip {backendSummary.tone} body-small" data-testid="adkcu-backend-badge">
            {backendSummary.label}
          </span>
        </div>
        <div class="setting-rows">
          <div class="setting-row" data-testid="adkcu-backend-row">
            <div class="setting-copy">
              <div class="body-medium-emphasized">Authentication mode</div>
              <div class="body-small muted" data-testid="adkcu-backend-detail">{backendSummary.detail}</div>
            </div>
            <div class="choice-group" role="group" aria-label="Authentication mode" data-testid="adkcu-backend-mode">
              {#each BACKEND_MODE_OPTIONS as opt (opt.value)}
                <button
                  type="button"
                  class:on={draft.backend === opt.value}
                  aria-pressed={draft.backend === opt.value}
                  data-testid="adkcu-backend-mode-{opt.value}"
                  onclick={() => (draft.backend = opt.value)}
                >
                  {opt.label}
                </button>
              {/each}
            </div>
          </div>

          {#if showAIStudioControls}
            <div class="setting-row cred-setting-row" data-testid="adkcu-api-key-row">
              <div class="setting-copy">
                <div class="body-medium-emphasized">Google AI Studio API key</div>
                <div class="body-small muted">
                  {#if hasSavedKeyFile}
                    Saved locally at <code>~/.config/adk-computer-use/api_key</code> (0600).
                  {:else if s.backendInfo?.api_key_source === 'env'}
                    Using <code>GEMINI_API_KEY</code> from environment. Enter a key below to override it.
                  {:else}
                    Saved locally at <code>~/.config/adk-computer-use/api_key</code> (0600). Get a key at
                    {#if nativeSettingsMode}
                      <code>aistudio.google.com/apikey</code>.
                    {:else}
                      <a
                        href="https://aistudio.google.com/apikey"
                        target="_blank"
                        rel="noopener noreferrer"
                        class="inline-link"
                      >
                        aistudio.google.com/apikey
                      </a>.
                    {/if}
                  {/if}
                </div>
                {#if apiKeyError}
                  <div class="body-small text-error" role="alert" data-testid="adkcu-api-key-error">{apiKeyError}</div>
                {:else if apiKeyStatus}
                  <div class="body-small text-positive" role="status" data-testid="adkcu-api-key-status">
                    {apiKeyStatus}
                  </div>
                {/if}
              </div>
              <div class="cred-field">
                <input
                  type="password"
                  class="input mono cred-input"
                  autocomplete="off"
                  spellcheck="false"
                  aria-label="Google AI Studio API key"
                  placeholder={hasSavedKeyFile ? 'Saved (enter to replace)' : 'AIza...'}
                  data-testid="adkcu-api-key-input"
                  disabled={apiKeyBusy || savingAll}
                  bind:value={apiKeyDraft}
                  onkeydown={(e) => {
                    if (e.key === 'Enter') void commitAllChanges()
                  }}
                />
                {#if hasSavedKeyFile}
                  <button
                    type="button"
                    class="btn sm danger-text"
                    disabled={apiKeyBusy || savingAll || hasUnsavedChanges}
                    title={hasUnsavedChanges
                      ? 'Save or discard staged changes before clearing the API key.'
                      : 'Remove saved AI Studio API key'}
                    data-testid="adkcu-api-key-clear"
                    onclick={() => void clearSavedAPIKey()}
                  >
                    Clear
                  </button>
                {/if}
              </div>
            </div>
          {/if}

          {#if showVertexControls}
            <div class="setting-row cred-setting-row" data-testid="adkcu-vertex-project-row">
              <div class="setting-copy">
                <div class="body-medium-emphasized">Google Cloud project</div>
                <div class="body-small muted">
                  {#if s.settings.project}
                    Using saved project <code>{s.settings.project}</code>.
                  {:else if s.backendInfo?.env_project}
                    Detected <code>{s.backendInfo.env_project}</code> from environment.
                  {:else if draft.backend === 'auto'}
                    Optional. Setting a project switches Auto to Vertex AI.
                  {:else}
                    Required for Vertex AI (or set <code>GOOGLE_CLOUD_PROJECT</code>).
                  {/if}
                </div>
                {#if draft.backend === 'vertex' || s.backendInfo?.backend === 'vertex'}
                  <div class="body-small muted" data-testid="adkcu-vertex-adc-hint">
                    {#if s.backendInfo?.has_adc}
                      Application Default Credentials detected.
                    {:else}
                      Run <code>gcloud auth application-default login</code> to authenticate with Vertex AI.
                    {/if}
                  </div>
                {/if}
              </div>
              <div class="cred-field">
                <input
                  type="text"
                  class="input mono cred-input"
                  spellcheck="false"
                  aria-label="Google Cloud project"
                  placeholder={s.backendInfo?.env_project || 'my-gcp-project'}
                  data-testid="adkcu-vertex-project-input"
                  bind:value={draft.project}
                  onkeydown={(e) => {
                    if (e.key === 'Enter') void commitAllChanges()
                  }}
                />
                {#if draft.project.trim()}
                  <button
                    type="button"
                    class="btn sm quiet"
                    data-testid="adkcu-vertex-project-clear"
                    onclick={() => (draft.project = '')}
                  >
                    Clear
                  </button>
                {/if}
              </div>
            </div>
          {/if}

          {#if showVertexRegion}
            <div class="setting-row" data-testid="adkcu-vertex-region-row">
              <div class="setting-copy">
                <div class="body-medium-emphasized">Vertex AI Live region</div>
                <div class="body-small muted">
                  Multi-region for Gemini Live ears. Planner and router always use <code>global</code>.
                </div>
              </div>
              <div class="choice-group" role="group" aria-label="Vertex AI Live region" data-testid="adkcu-vertex-region">
                {#each VERTEX_LIVE_REGION_OPTIONS as opt (opt.value)}
                  <button
                    type="button"
                    class:on={vertexLiveRegion === opt.value}
                    aria-pressed={vertexLiveRegion === opt.value}
                    data-testid="adkcu-vertex-region-{opt.value}"
                    onclick={() => (draft.location = opt.value)}
                  >
                    {opt.label}
                  </button>
                {/each}
              </div>
            </div>
          {/if}

          <div class="privacy-row backend-disclosure" data-testid="adkcu-data-disclosure">
            <Lock size={15} strokeWidth={1.85} />
            <span class="body-small muted">
              When a session is active, screen frames, accessibility context, and microphone audio are sent to Google
              via your selected Gemini API or Vertex AI backend.
            </span>
          </div>
        </div>
      </section>

      <section class="acc-card" id="set-general" aria-labelledby="set-general-h">
        <div class="card-head">
          <h2 class="headline-small" id="set-general-h">General</h2>
        </div>
        <div class="setting-rows">
          <div class="setting-row">
            <div class="setting-copy">
              <div class="body-medium-emphasized">Shortcut</div>
              <div class="body-small muted">Shows or hides the floating pill on macOS from any app.</div>
              {#if shortcutRemappedMac}
                <div class="inline-hint body-small" data-testid="adkcu-shortcut-conflict">
                  <Info size={15} strokeWidth={1.85} />
                  <span>
                    The default <code>Ctrl+Space</code> maps to <code>⌥Space</code> on macOS to avoid the Input Sources
                    shortcut. Enter another combo to override it.
                  </span>
                </div>
              {/if}
            </div>
            <div class="shortcut-field">
              <input
                type="text"
                class="input mono shortcut-input"
                data-testid="adkcu-shortcut-input"
                aria-label="Shortcut"
                spellcheck="false"
                bind:value={draft.shortcut}
              />
              {#if shortcutKeys}
                <kbd aria-hidden="true">{shortcutKeys}</kbd>
              {/if}
            </div>
          </div>

          <div class="setting-row">
            <div class="setting-copy">
              <div class="body-medium-emphasized">Listening mode</div>
              <div class="body-small muted" data-testid="adkcu-listening-mode-desc">{listeningModeDescription}</div>
            </div>
            <div class="choice-group" role="group" aria-label="Listening mode" data-testid="adkcu-listening-mode">
              {#each LISTENING_MODE_OPTIONS as opt (opt.value)}
                <button
                  type="button"
                  class:on={draft.listening_mode === opt.value}
                  aria-pressed={draft.listening_mode === opt.value}
                  data-testid="adkcu-listening-mode-{opt.value}"
                  onclick={() => (draft.listening_mode = opt.value)}
                >
                  {opt.label}
                </button>
              {/each}
            </div>
          </div>

          {#if draft.listening_mode === 'wake_word'}
            <div class="setting-row wake-phrase-row" data-testid="adkcu-wake-phrase-row">
              <div class="setting-copy">
                <div class="body-medium-emphasized">Wake phrase</div>
                <div class="body-small muted">Auto-sleeps after 25s idle so room chatter stays ignored.</div>
              </div>
              <div class="wake-phrase-field">
                <input
                  type="text"
                  class="input wake-phrase-input"
                  maxlength="40"
                  placeholder="Hey ADK"
                  aria-label="Wake phrase"
                  data-testid="adkcu-wake-word-input"
                  bind:value={draft.wake_word}
                />
              </div>
            </div>
          {/if}

          <div class="setting-row">
            <div class="setting-copy">
              <div class="body-medium-emphasized">Overlay auto-fade</div>
              <div class="body-small muted">Time before annotations, cards, and replies fade out.</div>
            </div>
            <div class="choice-group" role="group" aria-label="Overlay auto-fade">
              {#each OVERLAY_FADE_OPTIONS as opt (opt.value)}
                <button
                  type="button"
                  class:on={draft.overlay_fade_s === opt.value}
                  data-testid="adkcu-overlay-fade-{opt.value}"
                  onclick={() => (draft.overlay_fade_s = opt.value)}
                >
                  {opt.label}
                </button>
              {/each}
            </div>
          </div>
        </div>
      </section>

      <section class="acc-card" id="set-safety" aria-labelledby="set-safety-h">
        <div class="card-head">
          <h2 class="headline-small" id="set-safety-h">Safety</h2>
        </div>
        <div class="setting-rows">
          <div class="setting-row">
            <div class="setting-copy">
              <div class="body-medium-emphasized">Check actions before they run</div>
              <div class="body-small muted">
                Pause or require physical confirmation for risky clicks and keystrokes.
              </div>
            </div>
            {@render pillSwitch(
              draft.safety_probe,
              'Check actions before they run',
              'adkcu-safety-probe-off',
              'adkcu-safety-probe-on',
              (next) => (draft.safety_probe = next),
            )}
          </div>

          <div class="setting-row">
            <div class="setting-copy">
              <div class="body-medium-emphasized">Dry-run preview</div>
              <div class="body-small muted">Preview planned actions on screen without sending OS input.</div>
            </div>
            {@render pillSwitch(
              draft.dry_run,
              'Dry-run preview',
              'adkcu-dry-run-off',
              'adkcu-dry-run-on',
              (next) => (draft.dry_run = next),
            )}
          </div>

          <div class="setting-row">
            <div class="setting-copy">
              <div class="body-medium-emphasized">Safety level</div>
              <div class="body-small muted">Applies when pre-action checks are on.</div>
            </div>
            <div class="choice-group" role="group" aria-label="Safety level">
              {#each [{ value: 'standard', label: 'Standard' }, { value: 'minimal', label: 'Minimal' }] as opt (opt.value)}
                <button
                  type="button"
                  class:on={draft.safety_mode === opt.value}
                  data-testid="adkcu-safety-mode-{opt.value}"
                  onclick={() => (draft.safety_mode = opt.value as SafetyMode)}
                >
                  {opt.label}
                </button>
              {/each}
            </div>
          </div>

          <div class="setting-row">
            <div class="setting-copy">
              <div class="body-medium-emphasized">Review pause</div>
              <div class="body-small muted">Countdown window to cancel medium-risk actions (0–30s).</div>
            </div>
            <div class="stepper">
              <button
                type="button"
                class="ui-state-layer"
                aria-label="Shorter review pause"
                onclick={() => stepReviewPause(-0.5)}
              >
                −
              </button>
              <input
                type="number"
                min="0"
                max="30"
                step="0.5"
                class="stepper-input num"
                data-testid="adkcu-review-pause-input"
                aria-label="Review pause seconds"
                bind:value={draft.review_pause_s}
                onblur={() => (draft.review_pause_s = normalizeReviewPause(draft.review_pause_s))}
              />
              <span class="body-small muted">s</span>
              <button
                type="button"
                class="ui-state-layer"
                aria-label="Longer review pause"
                onclick={() => stepReviewPause(0.5)}
              >
                +
              </button>
            </div>
          </div>
        </div>
      </section>

      <section class="acc-card" id="set-memory" aria-labelledby="set-memory-h" data-testid="adkcu-memory-file">
        <div class="card-head">
          <h2 class="headline-small" id="set-memory-h">Memory</h2>
        </div>
        <div class="memory-body">
          <div class="body-small muted">
            Preferences the agent reads on every task. It updates this file from what you say when a session ends, and
            you can edit it here or on disk.
          </div>
          {#if memoryFile?.path}
            <code class="memory-path body-small" data-testid="adkcu-memory-path">{memoryFile.path}</code>
          {/if}
          <textarea
            class="input mono"
            rows="8"
            maxlength={MEMORY_MAX_CHARS}
            placeholder="- Prefers dark mode"
            aria-label="MEMORY.md"
            data-testid="adkcu-memory-textarea"
            disabled={!memoryFile?.path}
            bind:value={memoryDraft}
          ></textarea>
          <div class="memory-foot">
            <div class="memory-usage">
              <meter
                min="0"
                max={memoryMaxTokens}
                value={memoryUsedTokens}
                aria-label="Memory used"
                data-testid="adkcu-memory-meter"
              ></meter>
              <span class="body-small muted num" data-testid="adkcu-memory-tokens">
                {memoryUsedTokens} / {memoryMaxTokens} tokens
              </span>
            </div>
            <div class="confirm-inline">
              {#if !confirmClearMemory}
                <button
                  type="button"
                  class="btn sm danger-text"
                  data-testid="adkcu-memory-clear"
                  disabled={memoryBusy || savingAll || !memoryFile?.path || !memoryFile.content}
                  onclick={() => (confirmClearMemory = true)}
                >
                  Clear
                </button>
              {:else}
                <button type="button" class="btn sm quiet" onclick={() => (confirmClearMemory = false)}>Cancel</button>
                <button
                  type="button"
                  class="btn sm danger-solid"
                  data-testid="adkcu-memory-clear-confirm"
                  disabled={memoryBusy || savingAll}
                  onclick={() => void syncMemory(computerUse.saveMemoryFile(''), 'Memory cleared.')}
                >
                  Clear memory
                </button>
              {/if}
            </div>
          </div>
          {#if memoryError}
            <div class="body-small text-error" role="alert" data-testid="adkcu-memory-error">{memoryError}</div>
          {:else if memoryStatus}
            <div class="body-small text-positive" role="status">{memoryStatus}</div>
          {/if}
        </div>
      </section>

      <!-- Collapsed Power-User / Developer Advanced Section -->
      <details class="acc-card acc-advanced" data-testid="adkcu-advanced-settings">
        <summary class="advanced-summary ui-state-layer">
          <span class="headline-small">Advanced</span>
          <span class="advanced-chevron" aria-hidden="true">
            <ChevronDown size={20} strokeWidth={1.75} />
          </span>
        </summary>

        <div class="advanced-body">
          <div class="setting-rows">
            <div class="setting-row">
              <div class="setting-copy">
                <div class="body-medium-emphasized">Action speed</div>
                <div class="body-small muted">Pointer movement and typing cadence.</div>
              </div>
              <div class="choice-group" role="group" aria-label="Action speed">
                {#each [{ value: 'deliberate', label: 'Slow' }, { value: 'balanced', label: 'Balanced' }, { value: 'fast', label: 'Fast' }] as opt (opt.value)}
                  <button
                    type="button"
                    class:on={draft.action_speed === opt.value}
                    data-testid="adkcu-action-{opt.value}"
                    onclick={() => (draft.action_speed = opt.value as ActionSpeed)}
                  >
                    {opt.label}
                  </button>
                {/each}
              </div>
            </div>

            <div class="setting-row">
              <div class="setting-copy">
                <div class="body-medium-emphasized">Pointer tolerance</div>
                <div class="body-small muted">Mouse movement distance before pausing for your cursor.</div>
              </div>
              <div class="choice-group" role="group" aria-label="Pointer tolerance">
                {#each [{ value: 'sensitive', label: 'Sensitive', sub: '5 px' }, { value: 'standard', label: 'Standard', sub: '28 px' }, { value: 'controller', label: 'Controller', sub: '36 px' }] as opt (opt.value)}
                  <button
                    type="button"
                    class:on={draft.pointer_tolerance === opt.value}
                    data-testid="adkcu-pointer-tolerance-{opt.value}"
                    onclick={() => (draft.pointer_tolerance = opt.value as PointerTolerance)}
                  >
                    {opt.label}<span class="choice-sub">{opt.sub}</span>
                  </button>
                {/each}
              </div>
            </div>

            <div class="setting-row">
              <div class="setting-copy">
                <div class="body-medium-emphasized">Background AX actions</div>
                <div class="body-small muted">Trigger macOS Accessibility controls without moving your pointer.</div>
              </div>
              {@render pillSwitch(
                draft.background_ax,
                'Background AX actions',
                'adkcu-bg-ax-off',
                'adkcu-bg-ax-on',
                (next) => (draft.background_ax = next),
                'adkcu-bg-ax-toggle',
              )}
            </div>

            <div class="setting-row">
              <div class="setting-copy">
                <div class="body-medium-emphasized">Active standing watches</div>
                <div class="body-small muted">
                  Allow explicit <code>[watch=..., mode=act]</code> plans to act when your pointer is idle (all safety
                  checks still apply).
                </div>
              </div>
              {@render pillSwitch(
                draft.proactive_watch_act,
                'Active standing watches',
                'adkcu-watch-act-off',
                'adkcu-watch-act-on',
                (next) => (draft.proactive_watch_act = next),
                'adkcu-watch-act-toggle',
              )}
            </div>

            <div class="setting-row">
              <div class="setting-copy">
                <div class="body-medium-emphasized">Observe manual demonstrations</div>
                <div class="body-small muted">
                  Record sanitized manual clicks and screen diffs so you can say &quot;finish the rest&quot; (never
                  captures keystrokes or password fields).
                </div>
              </div>
              {@render pillSwitch(
                draft.demo_observe,
                'Observe manual demonstrations',
                'adkcu-demo-observe-off',
                'adkcu-demo-observe-on',
                (next) => (draft.demo_observe = next),
                'adkcu-demo-observe-toggle',
              )}
            </div>
          </div>

          <div class="advanced-divider"></div>

          <div class="advanced-subhead">
            <div class="setting-copy">
              <span class="body-medium-emphasized">Model overrides</span>
              <span class="body-small muted">
                Live ears applies on the next session; planner and router apply immediately.
              </span>
            </div>
          </div>

          <div class="field-grid">
            <label class="field">
              <span class="body-small muted">Live ears</span>
              <input type="text" class="input mono" placeholder={MODEL_DEFAULTS.live} bind:value={draft.live_model} />
            </label>
            <label class="field">
              <span class="body-small muted">Planner</span>
              <input
                type="text"
                class="input mono"
                placeholder={MODEL_DEFAULTS.planner}
                bind:value={draft.planner_model}
              />
            </label>
            <label class="field">
              <span class="body-small muted">Router &amp; safety check</span>
              <input
                type="text"
                class="input mono"
                placeholder={MODEL_DEFAULTS.decisions}
                bind:value={draft.decisions_model}
              />
            </label>
          </div>

          <div class="advanced-divider"></div>

          <div class="privacy-row" data-testid="adkcu-privacy-notice">
            <Lock size={16} strokeWidth={1.85} />
            <span class="body-small muted">
              By default, video and audio are not stored; only text transcripts and action summaries stay on this
              device (unless session recording is enabled).
            </span>
          </div>

          <div class="setting-row">
            <div class="setting-copy">
              <div class="body-medium-emphasized">Clear action log and memory</div>
              <div class="body-small muted">Deletes saved action history and everything in Memory from this device.</div>
              {#if resetDone}
                <div class="body-small text-positive">{resetDone}</div>
              {/if}
            </div>
            {#if !confirmReset}
              <button
                type="button"
                class="btn sm danger-text"
                data-testid="adkcu-reset-memory"
                onclick={() => (confirmReset = true)}
              >
                Clear all
              </button>
            {:else}
              <div class="confirm-inline">
                <button type="button" class="btn sm quiet" onclick={() => (confirmReset = false)}>Cancel</button>
                <button
                  type="button"
                  class="btn sm danger-solid"
                  data-testid="adkcu-reset-memory-confirm"
                  onclick={() => void doClearLog()}
                >
                  Delete all
                </button>
              </div>
            {/if}
          </div>
        </div>
      </details>

      <!-- Single sticky Save bar committing all staged changes (API key, General, Safety, Memory, Advanced) -->
      <div
        class="save-bar"
        class:dirty={hasUnsavedChanges}
        data-testid="adkcu-settings-save-bar"
        role="region"
        aria-label="Save settings"
      >
        <div class="save-bar-status body-small" role="status">
          {#if savingAll}
            <span>Saving changes...</span>
          {:else if computerUse.settingsError || memoryError || apiKeyError}
            <span class="text-error">{computerUse.settingsError || memoryError || apiKeyError}</span>
          {:else if hasUnsavedChanges}
            <span class="save-dot" aria-hidden="true"></span>
            <span>
              {stagedChangeCount === 1
                ? '1 unsaved change'
                : `${stagedChangeCount} unsaved changes`}
            </span>
          {:else if saveNotice}
            <span class="text-positive">{saveNotice}</span>
          {:else}
            <span class="muted">All changes saved</span>
          {/if}
        </div>
        <div class="save-bar-actions">
          {#if hasUnsavedChanges}
            <button
              type="button"
              class="btn sm quiet"
              data-testid="adkcu-settings-discard"
              disabled={savingAll}
              onclick={discardAllChanges}
            >
              Discard
            </button>
          {/if}
          <button
            type="button"
            class="btn sm"
            class:primary={hasUnsavedChanges}
            data-testid="adkcu-settings-save"
            disabled={!hasUnsavedChanges || savingAll}
            onclick={() => void commitAllChanges()}
          >
            {savingAll ? 'Saving…' : hasUnsavedChanges ? 'Save changes' : 'Save'}
          </button>
        </div>
      </div>
  </div>
</main>

<style>
  .settings-col {
    display: flex;
    flex-direction: column;
    gap: 20px;
    max-width: 820px;
    min-width: 0;
  }

  .inline-hint {
    display: flex;
    align-items: flex-start;
    gap: 8px;
    margin-top: 6px;
    padding: 10px 12px;
    border-radius: var(--acc-control-corner);
    background: var(--sys-color-warning-container);
    color: var(--sys-color-on-warning-container);
  }

  .cred-setting-row {
    flex-direction: column;
    align-items: stretch;
    gap: 10px;
  }

  .cred-setting-row .setting-copy {
    flex: 0 0 auto;
  }

  .cred-field {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px;
    width: 100%;
  }

  .cred-input {
    flex: 1 1 200px;
    min-width: 160px;
  }

  .inline-link {
    color: var(--color-primary);
    text-decoration: underline;
    text-underline-offset: 2px;
  }

  .backend-disclosure {
    margin-top: 12px;
  }

  .privacy-row :global(svg) {
    flex-shrink: 0;
  }

  .shortcut-field {
    display: inline-flex;
    align-items: center;
    gap: 8px;
  }

  .shortcut-input {
    width: 150px;
  }

  .wake-phrase-row {
    animation: fadeReveal 160ms var(--acc-ease) both;
  }

  .wake-phrase-field {
    display: inline-flex;
    align-items: center;
  }

  .wake-phrase-input {
    width: 210px;
  }

  .stepper {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    padding: 3px;
    border-radius: var(--acc-pill-corner);
    background: var(--sys-color-surface-dim);
    box-shadow: inset 0 0 0 1px var(--acc-card-edge);
  }

  .stepper > button {
    width: 30px;
    height: 30px;
    border: none;
    border-radius: 50%;
    background: transparent;
    color: var(--sys-color-on-surface);
    cursor: pointer;
    font-size: 16px;
  }

  .stepper-input {
    width: 44px;
    border: none;
    background: transparent;
    text-align: center;
    font-size: 14px;
    color: var(--sys-color-on-surface);
  }

  .stepper-input:focus-visible {
    outline: none;
  }

  /* Collapsed Advanced disclosure */
  .acc-advanced {
    padding: 0;
    overflow: hidden;
  }

  .advanced-summary {
    list-style: none;
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding: 20px 24px;
    cursor: pointer;
    user-select: none;
    border-radius: var(--acc-card-corner);
  }

  .advanced-summary::-webkit-details-marker {
    display: none;
  }

  .advanced-chevron {
    display: inline-flex;
    align-items: center;
    color: var(--sys-color-on-surface);
    transition: transform 200ms var(--acc-ease);
  }

  .acc-advanced[open] .advanced-chevron {
    transform: rotate(180deg);
  }

  .advanced-body {
    padding: 4px 24px 24px;
    display: flex;
    flex-direction: column;
    gap: 16px;
    animation: fadeReveal 200ms var(--acc-ease) both;
  }

  .advanced-divider {
    height: 1px;
    background: var(--sys-color-on-surface-low);
  }

  .advanced-subhead {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
  }

  .field-grid {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 14px;
  }

  .field {
    display: flex;
    flex-direction: column;
    gap: 6px;
  }

  .privacy-row {
    display: flex;
    align-items: center;
    gap: 10px;
    padding: 12px 14px;
    border-radius: var(--acc-control-corner);
    background: var(--sys-color-surface-dim);
    color: var(--sys-color-on-surface);
  }

  .memory-body {
    display: flex;
    flex-direction: column;
    gap: 12px;
  }

  .memory-path {
    overflow-wrap: anywhere;
  }

  .memory-foot,
  .memory-usage {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: 8px 12px;
  }

  .confirm-inline {
    display: inline-flex;
    align-items: center;
    gap: 8px;
  }

  .save-bar {
    position: sticky;
    bottom: 12px;
    z-index: 10;
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
    padding: 12px 16px;
    border-radius: var(--acc-card-corner);
    background: var(--sys-color-surface-container, var(--sys-color-surface));
    border: 1px solid var(--acc-card-edge);
    box-shadow: 0 8px 24px rgba(0, 0, 0, 0.18);
    backdrop-filter: blur(12px);
  }

  .save-bar.dirty {
    border-color: var(--sys-color-primary, #3b82f6);
  }

  .save-bar-status {
    display: inline-flex;
    align-items: center;
    gap: 8px;
  }

  .save-dot {
    width: 8px;
    height: 8px;
    border-radius: 50%;
    background: var(--sys-color-primary, #3b82f6);
  }

  .save-bar-actions {
    display: inline-flex;
    align-items: center;
    gap: 8px;
  }

  @media (max-width: 720px) {
    .field-grid {
      grid-template-columns: minmax(0, 1fr);
    }
  }
</style>
