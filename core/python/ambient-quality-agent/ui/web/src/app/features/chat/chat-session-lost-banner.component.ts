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

import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  inject,
  output,
} from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import { MatIconModule } from "@angular/material/icon";

const POLL_INTERVAL_MS = 2_000;
const PROBE_URL = "/.well-known/agent-card.json";

/**
 * Flat warning notice shown when a chat transport call drops. Probes the
 * agent card endpoint and emits `reconnected` without wiping in-flight user
 * turns.
 */
@Component({
  selector: "aqua-chat-session-lost-banner",
  imports: [MatButtonModule, MatIconModule],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div
      class="aqua-notice aqua-notice-warning"
      role="status"
      aria-live="polite"
    >
      <mat-icon svgIcon="warning" class="aqua-notice-icon" aria-hidden="true" />
      <div class="aqua-notice-copy">
        <p class="aqua-notice-title">Chat connection lost</p>
        <p class="aqua-notice-body">
          The chat reconnects when AQuA responds again. Your messages are kept.
        </p>
      </div>
      <button
        type="button"
        matButton="outlined"
        class="aqua-notice-action"
        (click)="reconnected.emit()"
      >
        Reconnect
      </button>
    </div>
  `,
})
export class ChatSessionLostBannerComponent {
  private readonly destroyRef = inject(DestroyRef);
  readonly reconnected = output<void>();

  constructor() {
    let cancelled = false;

    const probe = async () => {
      if (cancelled || typeof fetch !== "function") return;
      const controller = new AbortController();
      const timeout = setTimeout(() => controller.abort(), POLL_INTERVAL_MS);
      try {
        const resp = await fetch(PROBE_URL, {
          cache: "no-store",
          signal: controller.signal,
        });
        if (!cancelled && resp.ok) {
          cancelled = true;
          clearInterval(interval);
          this.reconnected.emit();
        }
      } catch {
        // Backend still unreachable; next interval will retry.
      } finally {
        clearTimeout(timeout);
      }
    };

    const interval = setInterval(() => {
      void probe();
    }, POLL_INTERVAL_MS);
    // The first probe waits one interval, so a short hiccup stays readable.

    this.destroyRef.onDestroy(() => {
      cancelled = true;
      clearInterval(interval);
    });
  }
}
