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
  // Standalone entrypoint shell for `computer-use.html#/hud` and `computer-use.html#/overlay`.
  // Loads only ADK Computer Use's own HUD or transparent overlay surface.
  import { untrack } from 'svelte'
  import ComputerUseHud from './ComputerUseHud.svelte'
  import ComputerUseOverlay from './ComputerUseOverlay.svelte'
  import { computerUse } from './client.svelte'

  type Surface = 'hud' | 'overlay'

  function parseSurface(hash: string): Surface {
    return /^#\/hud(?:\/|\?|$)/.test(hash) ? 'hud' : 'overlay'
  }

  let surface = $state<Surface>(typeof location !== 'undefined' ? parseSurface(location.hash) : 'overlay')

  $effect(() => {
    untrack(() => computerUse.start({ standalone: true }))
    const onHash = () => {
      surface = parseSurface(location.hash)
    }
    window.addEventListener('hashchange', onHash)
    return () => window.removeEventListener('hashchange', onHash)
  })
</script>

{#if surface === 'hud'}
  <ComputerUseHud standalone />
{:else}
  <ComputerUseOverlay standalone />
{/if}

<style>
  :global(*),
  :global(*::before),
  :global(*::after) {
    box-sizing: border-box;
  }

  :global(html),
  :global(body),
  :global(#adkcu-app) {
    margin: 0;
    padding: 0;
    width: 100%;
    height: 100%;
    background: transparent !important;
    overflow: hidden;
  }
</style>
