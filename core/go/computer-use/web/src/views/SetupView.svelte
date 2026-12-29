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
  import Laptop from '@lucide/svelte/icons/laptop'
  import Lock from '@lucide/svelte/icons/lock'
  import RefreshCw from '@lucide/svelte/icons/refresh-cw'
  import ShieldAlert from '@lucide/svelte/icons/shield-alert'
  import Trash from '@lucide/svelte/icons/trash'
  import type { Snippet } from 'svelte'
  import { computerUse } from '../lib/client.svelte'
  import { BRAND_NAME, DEFAULT_SERVER_URL } from '../lib/protocol'
  import { copyText, formatKeys, type TabId } from './shared'

  type SetupPlatform = 'macos' | 'linux' | 'sandbox'

  interface Props {
    banners?: Snippet
    headerStop?: Snippet
    onNavigate?: (tab: TabId) => void
  }

  let { banners, headerStop, onNavigate }: Props = $props()

  function detectInitialSetupPlatform(): SetupPlatform {
    if (typeof navigator === 'undefined') return 'macos'
    const hint = `${navigator.platform ?? ''} ${navigator.userAgent ?? ''}`
    if (/Mac|iPhone|iPad|iPod/i.test(hint)) return 'macos'
    if (/Linux/i.test(hint) && !/Android/i.test(hint)) return 'linux'
    return 'sandbox'
  }

  let setupPlatform = $state<SetupPlatform>(detectInitialSetupPlatform())
  let pairCode = $state('')
  let pendingCodes = $state<Record<string, string>>({})
  let pairingBusy = $state(false)
  let copiedKey = $state('')

  const s = $derived(computerUse.state)
  const hostPlat = $derived(s.hostPlatform.toLowerCase())
  const isMacHostConnected = $derived(
    s.hostConnected && (hostPlat === 'macos' || hostPlat === 'darwin' || hostPlat === 'mac'),
  )
  const isLinuxHostConnected = $derived(s.hostConnected && hostPlat === 'linux')
  const isSandboxHostConnected = $derived(
    s.hostConnected && (hostPlat === 'sandbox' || hostPlat === 'chrome-cdp' || hostPlat === 'cdp'),
  )
  const macScreenReady = $derived(isMacHostConnected && Boolean(s.hostCapabilities?.screenReady))
  const macCanAct = $derived(isMacHostConnected && Boolean(s.hostCapabilities?.canAct))
  const macShortcutKeys = $derived.by(() => {
    const raw = (s.settings.shortcut || '').trim()
    if (!raw || raw.toLowerCase() === 'ctrl+space') {
      return formatKeys('Alt+Space')
    }
    return formatKeys(raw)
  })

  const serverOrigin = $derived(
    typeof window !== 'undefined' && window.location.origin.startsWith('http')
      ? window.location.origin
      : DEFAULT_SERVER_URL,
  )

  const credentialsExportCmd = 'export GEMINI_API_KEY="YOUR_AI_STUDIO_API_KEY"'
  const macLaunchCmd = $derived(`cd macos && ./build-app.sh --server ${serverOrigin}`)
  const linuxDoctorCmd = 'adk-computer-use host linux --doctor'
  const linuxLaunchCmd = $derived(`adk-computer-use host linux --server ${serverOrigin}`)
  const linuxFirstRunCmd = 'adk-computer-use run "Open a terminal and check disk usage"'
  const sandboxLaunchCmd = $derived(`adk-computer-use host sandbox --server ${serverOrigin}`)
  const sandboxFirstRunCmd = 'adk-computer-use run "Play 2048 for 20 seconds"'

  function cleanPairDigits(raw: string | undefined): string {
    return (raw ?? '').replace(/\D/g, '').slice(0, 6)
  }

  async function approveByCode() {
    const clean = cleanPairDigits(pairCode)
    if (clean.length !== 6) return
    pairingBusy = true
    try {
      const payload =
        computerUse.pendingPairs.length === 1
          ? { pair_id: computerUse.pendingPairs[0].pair_id, code: clean }
          : { code: clean }
      const host = await computerUse.approvePair(payload)
      if (host) pairCode = ''
    } finally {
      pairingBusy = false
    }
  }

  async function approvePending(pairId: string) {
    const clean = cleanPairDigits(pendingCodes[pairId])
    if (clean.length !== 6) return
    pairingBusy = true
    try {
      const host = await computerUse.approvePair({ pair_id: pairId, code: clean })
      if (host) {
        const next = { ...pendingCodes }
        delete next[pairId]
        pendingCodes = next
      }
    } finally {
      pairingBusy = false
    }
  }

  function copyCmd(key: string, text: string) {
    copyText(text)
    copiedKey = key
    setTimeout(() => {
      if (copiedKey === key) copiedKey = ''
    }, 1800)
  }
</script>

{#snippet otp(value: string, set: (v: string) => void, label: string, testid: string, submit: () => void)}
  <label class="otp" class:complete={value.length === 6}>
    <input
      type="text"
      inputmode="numeric"
      autocomplete="one-time-code"
      maxlength="6"
      spellcheck="false"
      aria-label={label}
      data-testid={testid}
      {value}
      oninput={(e) => {
        const v = cleanPairDigits(e.currentTarget.value)
        e.currentTarget.value = v
        set(v)
      }}
      onkeydown={(e) => {
        if (e.key === 'Enter') submit()
      }}
    />
    {#each [0, 1, 2, 3, 4, 5] as i (i)}
      <span class="otp-cell" class:filled={i < value.length} class:caret={i === Math.min(value.length, 5)}>
        {value[i] ?? ''}
      </span>
    {/each}
  </label>
{/snippet}

{#snippet cmd(key: string, text: string)}
  <button
    type="button"
    class="cmd-pill ui-state-layer"
    aria-label="Copy command: {text}"
    title={text}
    onclick={() => copyCmd(key, text)}
  >
    <span class="cmd-cta">
      <span class="cmd-cta-slot" class:visible={copiedKey !== key}>
        <Copy size={15} strokeWidth={1.85} />
        <span>Copy command</span>
      </span>
      <span class="cmd-cta-slot" class:visible={copiedKey === key}>
        <Check size={15} strokeWidth={2.2} />
        <span>Copied</span>
      </span>
    </span>
    <span class="cmd-divider" aria-hidden="true"></span>
    <code class="cmd-code">{text}</code>
  </button>
{/snippet}

<header class="page-header">
  <h1 class="display-medium">Setup</h1>

  <div class="header-actions">
    <div class="choice-group" role="group" aria-label="Platform">
      <button
        type="button"
        class:on={setupPlatform === 'macos'}
        data-testid="setup-tab-macos"
        onclick={() => (setupPlatform = 'macos')}
      >
        macOS
      </button>
      <button
        type="button"
        class:on={setupPlatform === 'linux'}
        data-testid="setup-tab-linux"
        onclick={() => (setupPlatform = 'linux')}
      >
        Linux
      </button>
      <button
        type="button"
        class:on={setupPlatform === 'sandbox'}
        data-testid="setup-tab-sandbox"
        onclick={() => (setupPlatform = 'sandbox')}
      >
        Sandbox
      </button>
    </div>
    {@render headerStop?.()}
  </div>
</header>

<main class="page-body">
  {@render banners?.()}

  {#if s.backendInfo && !s.backendInfo.configured}
    <section class="acc-card compact credentials-card" data-testid="adkcu-setup-credentials-card">
      <div class="credentials-head">
        <span class="credentials-title body-medium-emphasized">
          <ShieldAlert size={16} strokeWidth={1.9} />
          <span>Credentials required before running commands</span>
        </span>
        {#if onNavigate}
          <button type="button" class="btn sm primary" onclick={() => onNavigate('settings')}>Open Settings</button>
        {/if}
      </div>
      <p class="body-small muted">
        Add a Gemini API key or Vertex AI project in Settings, or export <code>GEMINI_API_KEY</code> in the shell where
        you run the server.
      </p>
      {@render cmd('credentials', credentialsExportCmd)}
    </section>
  {/if}

  <!-- SETUP: Platform quickstart + 6-digit numeric pairing + Connected computers -->
  <div class="setup-split" data-testid="adkcu-setup-card">
    <section class="acc-card">
      <ol class="steps">
        {#if setupPlatform === 'macos'}
          <li class="step" class:done={isMacHostConnected}>
            <span class="step-n"><span>1</span><Check size={14} strokeWidth={2.4} /></span>
            <div class="step-body">
              <div class="body-medium-emphasized">Build and open {BRAND_NAME}.app</div>
              <p class="body-small muted">
                Standalone <code>./build-app.sh</code> auto-pairs locally; passing <code>--server</code> connects to
                this server with a 6-digit pairing code.
              </p>
              {@render cmd('mac', macLaunchCmd)}
            </div>
          </li>
          <li class="step" class:done={macScreenReady}>
            <span class="step-n"><span>2</span><Check size={14} strokeWidth={2.4} /></span>
            <div class="step-body">
              <div class="body-medium-emphasized">Allow Screen Recording</div>
              <p class="body-small muted">System Settings › Privacy &amp; Security › Screen Recording.</p>
            </div>
          </li>
          <li class="step" class:done={macCanAct}>
            <span class="step-n"><span>3</span><Check size={14} strokeWidth={2.4} /></span>
            <div class="step-body">
              <div class="body-medium-emphasized">Allow Accessibility</div>
              <p class="body-small muted">
                Enables pointer and keyboard actions. Press <kbd>Esc</kbd> twice anytime to stop.
              </p>
            </div>
          </li>
          <li class="step">
            <span class="step-n"><span>4</span><Check size={14} strokeWidth={2.4} /></span>
            <div class="step-body">
              <div class="body-medium-emphasized">
                Press <kbd>{macShortcutKeys}</kbd> to start
              </div>
              <p class="body-small muted">Microphone access is optional; you can type commands instead.</p>
            </div>
          </li>
        {:else if setupPlatform === 'linux'}
          <li class="step">
            <span class="step-n"><span>1</span><Check size={14} strokeWidth={2.4} /></span>
            <div class="step-body">
              <div class="body-medium-emphasized">Check capture and input tools</div>
              <p class="body-small muted">Wayland uses grim and ydotool; X11 uses scrot and xdotool.</p>
              {@render cmd('linux-doctor', linuxDoctorCmd)}
            </div>
          </li>
          <li class="step">
            <span class="step-n"><span>2</span><Check size={14} strokeWidth={2.4} /></span>
            <div class="step-body">
              <div class="body-medium-emphasized">Start the host</div>
              <p class="body-small muted">
                Add <code>--overlay</code> to open the floating observer HUD and overlay window.
              </p>
              {@render cmd('linux', linuxLaunchCmd)}
            </div>
          </li>
          <li class="step" class:done={isLinuxHostConnected}>
            <span class="step-n"><span>3</span><Check size={14} strokeWidth={2.4} /></span>
            <div class="step-body">
              <div class="body-medium-emphasized">Enter the 6-digit pairing code</div>
              <p class="body-small muted">Type the code printed by the host into the pairing card.</p>
            </div>
          </li>
          <li class="step">
            <span class="step-n"><span>4</span><Check size={14} strokeWidth={2.4} /></span>
            <div class="step-body">
              <div class="body-medium-emphasized">Run your first command</div>
              <p class="body-small muted">Send a task from any terminal once the host connects.</p>
              {@render cmd('linux-first-run', linuxFirstRunCmd)}
            </div>
          </li>
        {:else}
          <li class="step" class:done={isSandboxHostConnected}>
            <span class="step-n"><span>1</span><Check size={14} strokeWidth={2.4} /></span>
            <div class="step-body">
              <div class="body-medium-emphasized">Start a sandbox host</div>
              <p class="body-small muted">
                Isolated Chrome profile with test apps. Auto-pairs locally and never touches your personal windows.
              </p>
              {@render cmd('sandbox', sandboxLaunchCmd)}
            </div>
          </li>
          <li class="step">
            <span class="step-n"><span>2</span><Check size={14} strokeWidth={2.4} /></span>
            <div class="step-body">
              <div class="body-medium-emphasized">Run your first command</div>
              <p class="body-small muted">
                No pairing code is needed; once the sandbox connects, run a command in another terminal.
              </p>
              {@render cmd('sandbox-first-run', sandboxFirstRunCmd)}
            </div>
          </li>
        {/if}
      </ol>
      <div class="privacy-note" data-testid="adkcu-setup-data-disclosure">
        <Lock size={16} strokeWidth={1.85} />
        <span class="body-small muted">
          When a session is active, screen frames, accessibility context, and microphone audio are sent to Google via
          your selected Gemini API or Vertex AI backend.
        </span>
      </div>
    </section>

    <div class="setup-side">
      {#if setupPlatform !== 'sandbox' || computerUse.pendingPairs.length > 0}
        <section class="acc-card pair-card">
          <div class="card-head">
            <h2 class="headline-small">Pairing code</h2>
            <button
              type="button"
              class="icon-btn"
              aria-label="Check for pairing requests"
              title="Refresh"
              onclick={() => void computerUse.getStatus()}
            >
              <RefreshCw size={18} strokeWidth={1.75} />
            </button>
          </div>

          {#if computerUse.statusError}
            <div class="banner danger" role="alert">{computerUse.statusError}</div>
          {/if}

          {#if computerUse.pendingPairs.length > 0}
            <ul class="pair-requests" data-testid="adkcu-pending-pairs">
              {#each computerUse.pendingPairs as req (req.pair_id)}
                <li class="pair-req">
                  <div class="pair-who">
                    <Laptop size={16} strokeWidth={1.85} />
                    <span class="body-medium-emphasized">{req.host_name}</span>
                    <span class="code-text muted">{req.platform}</span>
                  </div>
                  {@render otp(
                    pendingCodes[req.pair_id] ?? '',
                    (v) => (pendingCodes = { ...pendingCodes, [req.pair_id]: v }),
                    `Pairing code for ${req.host_name}`,
                    `adkcu-approve-code-${req.pair_id}`,
                    () => void approvePending(req.pair_id),
                  )}
                  <button
                    type="button"
                    class="btn primary full"
                    disabled={pairingBusy || cleanPairDigits(pendingCodes[req.pair_id]).length !== 6}
                    data-testid="adkcu-approve-pair-{req.pair_id}"
                    onclick={() => void approvePending(req.pair_id)}
                  >
                    Approve {req.host_name}
                  </button>
                </li>
              {/each}
            </ul>
          {/if}

          <div class="pair-manual">
            <p class="body-small muted">
              {#if setupPlatform === 'macos'}
                Standalone <code>adk-computer-use.app</code> auto-pairs automatically. When using <code>--server</code>,
                enter the 6-digit code shown on the Mac.
              {:else}
                Enter the 6-digit code shown on the host computer.
              {/if}
            </p>
            {@render otp(
              pairCode,
              (v) => (pairCode = v),
              'Pairing code',
              'adkcu-pair-code-input',
              () => void approveByCode(),
            )}
            <button
              type="button"
              class="btn primary full"
              disabled={pairingBusy || pairCode.replace(/\D/g, '').length !== 6}
              data-testid="adkcu-pair-approve-btn"
              onclick={() => void approveByCode()}
            >
              Pair computer
            </button>
          </div>
        </section>
      {/if}

      <section class="acc-card" data-testid="adkcu-hosts-list">
        <div class="card-head">
          <h2 class="headline-small">Connected computers</h2>
          <span class="body-small muted num">{computerUse.hosts.length}</span>
        </div>
        {#if computerUse.hosts.length === 0}
          <p class="body-medium muted empty-inline">None connected yet.</p>
        {:else}
          <ul class="host-list">
            {#each computerUse.hosts as h (h.host_id)}
              <li class="host-row">
                <span class="status-dot" class:host-connected={h.connected} aria-hidden="true"></span>
                <span class="body-medium host-name">{h.name}</span>
                <span class="code-text muted">{h.platform}{h.local ? ' · local' : ''}</span>
                {#if !h.local}
                  <button
                    type="button"
                    class="icon-btn danger"
                    title="Remove"
                    aria-label="Remove {h.name}"
                    onclick={() => void computerUse.deleteHost(h.host_id)}
                  >
                    <Trash size={16} strokeWidth={1.75} />
                  </button>
                {/if}
              </li>
            {/each}
          </ul>
        {/if}
      </section>
    </div>
  </div>
</main>

<style>
  .credentials-card {
    display: flex;
    flex-direction: column;
    gap: 10px;
    background: var(--sys-color-warning-container);
    color: var(--sys-color-on-warning-container);
  }

  .credentials-card p {
    margin: 0;
    color: inherit;
    opacity: 0.88;
  }

  .credentials-head {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
  }

  .credentials-title {
    display: inline-flex;
    align-items: center;
    gap: 8px;
  }

  .setup-split {
    display: grid;
    grid-template-columns: minmax(0, 1.35fr) 360px;
    gap: 20px;
    align-items: start;
  }

  .setup-side {
    display: flex;
    flex-direction: column;
    gap: 20px;
  }

  .steps {
    list-style: none;
    margin: 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    gap: 22px;
  }

  .step {
    display: flex;
    align-items: flex-start;
    gap: 16px;
  }

  .step-n {
    width: 28px;
    height: 28px;
    border-radius: 50%;
    background: var(--sys-color-surface-dim);
    color: var(--sys-color-on-surface);
    display: inline-grid;
    place-items: center;
    flex-shrink: 0;
    font-size: 13px;
    font-weight: 540;
  }

  .step-n :global(svg) {
    display: none;
  }

  .step.done .step-n {
    background: var(--sys-color-positive-container);
    color: var(--sys-color-on-positive-container);
  }

  .step.done .step-n span {
    display: none;
  }

  .step.done .step-n :global(svg) {
    display: block;
  }

  .step-body {
    display: flex;
    flex-direction: column;
    gap: 8px;
    min-width: 0;
    flex: 1;
  }

  .step-body p {
    margin: 0;
  }

  .privacy-note {
    display: flex;
    align-items: flex-start;
    gap: 10px;
    margin-top: 22px;
    padding: 12px 14px;
    border-radius: var(--acc-control-corner);
    background: var(--sys-color-surface-dim);
    color: var(--sys-color-on-surface);
  }

  .privacy-note :global(svg) {
    flex-shrink: 0;
    margin-top: 1px;
  }

  /* ACC CommandRow copy pill (zero width shift on Copied) */
  .cmd-pill {
    display: inline-flex;
    align-items: center;
    gap: 12px;
    max-width: 100%;
    min-height: 40px;
    padding: 6px 16px;
    border: none;
    border-radius: var(--acc-pill-corner);
    background: var(--sys-color-on-surface-low);
    color: var(--sys-color-on-surface);
    cursor: pointer;
    text-align: left;
  }

  .cmd-cta {
    display: inline-grid;
    flex-shrink: 0;
  }

  .cmd-cta-slot {
    grid-area: 1 / 1;
    display: inline-flex;
    align-items: center;
    gap: 6px;
    font-size: 13px;
    font-weight: 500;
    opacity: 0;
    transition: opacity 120ms var(--acc-ease);
  }

  .cmd-cta-slot.visible {
    opacity: 1;
  }

  .cmd-divider {
    width: 1px;
    height: 16px;
    background: var(--sys-color-on-surface-low);
    flex-shrink: 0;
  }

  .cmd-code {
    color: var(--sys-color-on-surface-variant);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  /* 6-digit numeric OTP input */
  .pair-card {
    display: flex;
    flex-direction: column;
    gap: 16px;
  }

  .pair-requests {
    list-style: none;
    margin: 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    gap: 12px;
  }

  .pair-req,
  .pair-manual {
    display: flex;
    flex-direction: column;
    gap: 12px;
  }

  .pair-manual p {
    margin: 0;
  }

  .pair-who {
    display: flex;
    align-items: center;
    gap: 8px;
  }

  .otp {
    position: relative;
    display: grid;
    grid-template-columns: repeat(6, minmax(0, 1fr));
    gap: 8px;
    cursor: text;
  }

  .otp input {
    position: absolute;
    inset: 0;
    opacity: 0;
    width: 100%;
    height: 100%;
    cursor: text;
  }

  .otp-cell {
    height: 46px;
    border-radius: var(--acc-control-corner);
    background: var(--sys-color-surface-dim);
    border: 1px solid var(--acc-card-edge);
    display: grid;
    place-items: center;
    font-family: var(--mono);
    font-size: 18px;
    font-weight: 540;
    color: var(--sys-color-on-surface);
  }

  .otp:focus-within .otp-cell.caret {
    border-color: var(--sys-color-on-surface);
    background: var(--sys-color-surface-bright);
  }

  .otp.complete .otp-cell {
    border-color: var(--sys-color-accent-fixed);
  }

  .host-list {
    list-style: none;
    margin: 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    gap: 8px;
  }

  .host-row {
    display: flex;
    align-items: center;
    gap: 10px;
    min-height: 40px;
  }

  .host-name {
    flex: 1;
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  @media (max-width: 1024px) {
    .setup-split {
      grid-template-columns: minmax(0, 1fr);
    }
  }
</style>
