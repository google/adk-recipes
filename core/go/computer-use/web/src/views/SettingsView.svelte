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
  import ChevronDown from '@lucide/svelte/icons/chevron-down'
  import Info from '@lucide/svelte/icons/info'
  import Lock from '@lucide/svelte/icons/lock'
  import Moon from '@lucide/svelte/icons/moon'
  import ShieldAlert from '@lucide/svelte/icons/shield-alert'
  import Sun from '@lucide/svelte/icons/sun'
  import { onMount, type Snippet } from 'svelte'
  import { computerUse } from '../lib/client.svelte'
  import {
    type ActionSpeed,
    type MemoryFile,
    type PointerTolerance,
    type SafetyMode,
  } from '../lib/protocol'
  import {
    formatKeys,
    type ResolvedTheme,
    type SavePatchFn,
    type ThemePreference,
  } from './shared'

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

  let confirmReset = $state(false)
  let resetDone = $state('')

  // Editable settings drafts synced from server settings.
  let shortcutDraft = $state(computerUse.state.settings.shortcut)
  let wakeWordDraft = $state(computerUse.state.settings.wake_word || 'Hey ADK')
  let reviewPauseDraft = $state(computerUse.state.settings.review_pause_s)
  let projectDraft = $state(computerUse.state.settings.project)
  let liveModelDraft = $state(computerUse.state.settings.live_model)
  let plannerModelDraft = $state(computerUse.state.settings.planner_model)
  let decisionsModelDraft = $state(computerUse.state.settings.decisions_model)

  type ListeningMode = 'smart' | 'wake_word' | 'push_to_talk'

  const LISTENING_MODE_OPTIONS: ReadonlyArray<{ value: ListeningMode; label: string }> = [
    { value: 'smart', label: 'Smart filter' },
    { value: 'wake_word', label: 'Wake phrase' },
    { value: 'push_to_talk', label: 'Push-to-Talk' },
  ]

  const s = $derived(computerUse.state)

  const listeningMode = $derived<ListeningMode>(
    s.settings.push_to_talk
      ? 'push_to_talk'
      : s.settings.voice_activation === 'wake_word'
        ? 'wake_word'
        : 'smart',
  )

  const listeningModeDescription = $derived(
    listeningMode === 'push_to_talk'
      ? 'Hold ⌃⇧Space on macOS to speak instead of always-on mic.'
      : listeningMode === 'wake_word'
        ? 'Stays quiet until you say your wake phrase, then stays awake for follow-up commands.'
        : 'Acts when you speak to it; automatically filters background chatter.',
  )

  const shortcutRemappedMac = $derived(shortcutDraft.trim().toLowerCase() === 'ctrl+space')
  const shortcutKeys = $derived(formatKeys(shortcutDraft))

  const modelsDirty = $derived(
    projectDraft.trim() !== s.settings.project ||
      liveModelDraft.trim() !== s.settings.live_model ||
      plannerModelDraft.trim() !== s.settings.planner_model ||
      decisionsModelDraft.trim() !== s.settings.decisions_model,
  )

  const memoryDirty = $derived(memoryFile !== null && memoryDraft !== memoryFile.content)
  const memoryMaxTokens = $derived(memoryFile?.max_tokens ?? 500)
  const memoryUsedTokens = $derived(
    memoryDirty ? Math.ceil([...memoryDraft.trim()].length / 4) : (memoryFile?.used_tokens ?? 0),
  )

  const backendSummary = $derived.by(() => {
    const info = s.backendInfo
    if (!info) {
      return { label: 'Checking…', tone: 'neutral', detail: 'Checking active model backend.' }
    }
    if (info.backend === 'vertex') {
      if (!info.configured) {
        return {
          label: 'Vertex AI · No project',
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
      return {
        label: 'Vertex AI',
        tone: 'accent',
        detail: parts.length ? parts.join(' · ') : 'Using Vertex AI credentials.',
      }
    }
    if (info.backend === 'aistudio') {
      if (!info.configured) {
        return {
          label: 'AI Studio · No key',
          tone: 'warn',
          detail: 'Google AI Studio is selected, but GEMINI_API_KEY is not set.',
        }
      }
      return {
        label: 'AI Studio key',
        tone: 'ok',
        detail: 'Using Google AI Studio API key (GEMINI_API_KEY).',
      }
    }
    return {
      label: 'Not configured',
      tone: 'warn',
      detail: 'Set GEMINI_API_KEY for AI Studio or GOOGLE_GENAI_USE_VERTEXAI=true + GOOGLE_CLOUD_PROJECT for Vertex AI.',
    }
  })

  // Sync drafts whenever server settings update.
  $effect(() => {
    const cfg = s.settings
    shortcutDraft = cfg.shortcut
    wakeWordDraft = cfg.wake_word || 'Hey ADK'
    reviewPauseDraft = cfg.review_pause_s
    projectDraft = cfg.project
    liveModelDraft = cfg.live_model
    plannerModelDraft = cfg.planner_model
    decisionsModelDraft = cfg.decisions_model
  })

  async function saveShortcut() {
    const clean = shortcutDraft.trim() || 'Ctrl+Space'
    shortcutDraft = clean
    if (clean === s.settings.shortcut) return
    await onSavePatch({ shortcut: clean }, 'Shortcut saved')
  }

  async function setListeningMode(mode: ListeningMode) {
    if (mode === listeningMode) return
    if (mode === 'push_to_talk') {
      await onSavePatch({ push_to_talk: true }, 'Push-to-Talk on')
      return
    }
    if (mode === 'wake_word') {
      await onSavePatch({ voice_activation: 'wake_word', push_to_talk: false }, 'Wake phrase mode on')
      return
    }
    await onSavePatch({ voice_activation: 'smart', push_to_talk: false }, 'Smart filter on')
  }

  async function saveWakeWord() {
    const clean = wakeWordDraft.trim().slice(0, 40) || 'Hey ADK'
    wakeWordDraft = clean
    if (clean === (s.settings.wake_word || 'Hey ADK')) return
    await onSavePatch({ wake_word: clean }, 'Wake phrase saved')
  }

  async function saveReviewPause() {
    const clamped = Math.max(0, Math.min(30, Number(reviewPauseDraft) || 0))
    reviewPauseDraft = clamped
    await onSavePatch({ review_pause_s: clamped }, 'Review pause saved')
  }

  function stepReviewPause(delta: number) {
    reviewPauseDraft = Math.max(0, Math.min(30, (Number(reviewPauseDraft) || 0) + delta))
    void saveReviewPause()
  }

  async function saveModelOverrides() {
    await onSavePatch(
      {
        project: projectDraft.trim(),
        live_model: liveModelDraft.trim(),
        planner_model: plannerModelDraft.trim(),
        decisions_model: decisionsModelDraft.trim(),
      },
      'Model overrides saved',
    )
  }

  async function syncMemory(request: Promise<MemoryFile>, done = '') {
    memoryBusy = true
    memoryStatus = ''
    memoryError = ''
    try {
      const file = await request
      memoryFile = file
      memoryDraft = file.content
      memoryStatus = done
    } catch (e) {
      memoryError = e instanceof Error ? e.message : String(e)
    } finally {
      memoryBusy = false
      confirmClearMemory = false
    }
  }

  onMount(() => void syncMemory(computerUse.getMemoryFile()))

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

  <!-- SETTINGS: Streamlined primary cards + collapsed Advanced -->
  <div class="settings-col" data-testid="adkcu-settings">
      {#if computerUse.settingsError}
        <div class="banner danger" role="alert" data-testid="adkcu-settings-error">
          <ShieldAlert size={18} strokeWidth={1.85} />
          <span class="body-medium">{computerUse.settingsError}</span>
        </div>
      {/if}

      <section class="acc-card" id="set-general" aria-labelledby="set-general-h">
        <div class="card-head">
          <h2 class="headline-small" id="set-general-h">General</h2>
        </div>
        <div class="setting-rows">
          <div class="setting-row" data-testid="adkcu-backend-row">
            <div class="setting-copy">
              <div class="body-medium-emphasized">Model backend</div>
              <div class="body-small muted" data-testid="adkcu-backend-detail">{backendSummary.detail}</div>
              <div class="body-small muted" data-testid="adkcu-data-disclosure">
                When a session is active, screen frames, accessibility context, and microphone audio are sent to Google
                via your selected Gemini API or Vertex AI backend.
              </div>
            </div>
            <span class="status-chip {backendSummary.tone} body-small" data-testid="adkcu-backend-badge">
              {backendSummary.label}
            </span>
          </div>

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
                bind:value={shortcutDraft}
                onblur={() => void saveShortcut()}
                onkeydown={(e) => {
                  if (e.key === 'Enter') void saveShortcut()
                }}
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
                  class:on={listeningMode === opt.value}
                  aria-pressed={listeningMode === opt.value}
                  data-testid="adkcu-listening-mode-{opt.value}"
                  onclick={() => void setListeningMode(opt.value)}
                >
                  {opt.label}
                </button>
              {/each}
            </div>
          </div>

          {#if listeningMode === 'wake_word'}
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
                  bind:value={wakeWordDraft}
                  onblur={() => void saveWakeWord()}
                  onkeydown={(e) => {
                    if (e.key === 'Enter') void saveWakeWord()
                  }}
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
                  class:on={s.settings.overlay_fade_s === opt.value}
                  data-testid="adkcu-overlay-fade-{opt.value}"
                  onclick={() => void onSavePatch({ overlay_fade_s: opt.value }, 'Overlay auto-fade saved')}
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
              Boolean(s.settings.safety_probe),
              'Check actions before they run',
              'adkcu-safety-probe-off',
              'adkcu-safety-probe-on',
              (next) => void onSavePatch({ safety_probe: next }, next ? 'Safety check on' : 'Safety check off'),
            )}
          </div>

          <div class="setting-row">
            <div class="setting-copy">
              <div class="body-medium-emphasized">Dry-run preview</div>
              <div class="body-small muted">Preview planned actions on screen without sending OS input.</div>
            </div>
            {@render pillSwitch(
              Boolean(s.settings.dry_run),
              'Dry-run preview',
              'adkcu-dry-run-off',
              'adkcu-dry-run-on',
              (next) => void onSavePatch({ dry_run: next }, next ? 'Dry-run preview on' : 'Dry-run preview off'),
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
                  class:on={(s.settings.safety_mode === 'minimal' ? 'minimal' : 'standard') === opt.value}
                  data-testid="adkcu-safety-mode-{opt.value}"
                  onclick={() => void onSavePatch({ safety_mode: opt.value as SafetyMode }, 'Safety level saved')}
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
                bind:value={reviewPauseDraft}
                onchange={() => void saveReviewPause()}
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
                  disabled={memoryBusy || !memoryFile?.path || !memoryFile.content}
                  onclick={() => (confirmClearMemory = true)}
                >
                  Clear
                </button>
                <button
                  type="button"
                  class="btn sm"
                  class:primary={memoryDirty}
                  data-testid="adkcu-memory-save"
                  disabled={memoryBusy || !memoryFile?.path || !memoryDirty}
                  onclick={() => void syncMemory(computerUse.saveMemoryFile(memoryDraft), 'Memory saved.')}
                >
                  Save
                </button>
              {:else}
                <button type="button" class="btn sm quiet" onclick={() => (confirmClearMemory = false)}>Cancel</button>
                <button
                  type="button"
                  class="btn sm danger-solid"
                  data-testid="adkcu-memory-clear-confirm"
                  disabled={memoryBusy}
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
                {#each [{ value: 'deliberate', label: 'Deliberate' }, { value: 'balanced', label: 'Balanced' }, { value: 'fast', label: 'Fast' }] as opt (opt.value)}
                  <button
                    type="button"
                    class:on={s.settings.action_speed === opt.value}
                    data-testid="adkcu-action-{opt.value}"
                    onclick={() => void onSavePatch({ action_speed: opt.value as ActionSpeed }, 'Action speed saved')}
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
                    class:on={(s.settings.pointer_tolerance ?? 'standard') === opt.value}
                    data-testid="adkcu-pointer-tolerance-{opt.value}"
                    onclick={() =>
                      void onSavePatch(
                        { pointer_tolerance: opt.value as PointerTolerance },
                        'Pointer tolerance saved',
                      )}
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
                Boolean(s.settings.background_ax),
                'Background AX actions',
                'adkcu-bg-ax-off',
                'adkcu-bg-ax-on',
                (next) =>
                  void onSavePatch(
                    { background_ax: next },
                    next ? 'Background AX actions on' : 'Background AX actions off',
                  ),
                'adkcu-bg-ax-toggle',
              )}
            </div>
          </div>

          <div class="advanced-divider"></div>

          <div class="advanced-subhead">
            <div class="setting-copy">
              <span class="body-medium-emphasized">Model overrides</span>
              <span class="body-small muted">
                Live ears applies on the next session; Google Cloud project requires a server restart.
              </span>
            </div>
            <button
              type="button"
              class="btn sm"
              class:primary={modelsDirty}
              onclick={() => void saveModelOverrides()}
            >
              {modelsDirty ? 'Save changes' : 'Save'}
            </button>
          </div>

          <div class="field-grid">
            <label class="field">
              <span class="body-small muted">Live ears</span>
              <input type="text" class="input mono" placeholder={MODEL_DEFAULTS.live} bind:value={liveModelDraft} />
            </label>
            <label class="field">
              <span class="body-small muted">Planner</span>
              <input
                type="text"
                class="input mono"
                placeholder={MODEL_DEFAULTS.planner}
                bind:value={plannerModelDraft}
              />
            </label>
            <label class="field">
              <span class="body-small muted">Router &amp; safety check</span>
              <input
                type="text"
                class="input mono"
                placeholder={MODEL_DEFAULTS.decisions}
                bind:value={decisionsModelDraft}
              />
            </label>
            <label class="field">
              <span class="body-small muted">Google Cloud project</span>
              <input type="text" class="input mono" placeholder="Optional" bind:value={projectDraft} />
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

  @media (max-width: 720px) {
    .field-grid {
      grid-template-columns: minmax(0, 1fr);
    }
  }
</style>
