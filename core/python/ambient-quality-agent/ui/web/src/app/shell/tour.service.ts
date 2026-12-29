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

import { computed, Injectable, inject, signal } from "@angular/core";
import { AgentContext } from "../data/agent-context";
import { listTourSteps, type TourStep } from "./tour-steps";

/**
 * Signal store for the guided tour's open state, active step index, and
 * viewer-filtered step list.
 */
@Injectable({ providedIn: "root" })
export class TourService {
  private readonly agentContext = inject(AgentContext);
  private readonly _stepIndex = signal<number | null>(null);

  /** Zero-based index of the active step, or `null` while the tour is closed. */
  readonly stepIndex = this._stepIndex.asReadonly();

  /** True while the guided tour is open. */
  readonly isOpen = computed(() => this._stepIndex() !== null);

  /** Ordered tour steps available for the current viewer mode. */
  readonly steps = computed<readonly TourStep[]>(() =>
    listTourSteps(this.agentContext.viewerMode()),
  );

  /**
   * Opens the tour at its first step, restarting from step 0 if already open.
   */
  start(): void {
    if (this.steps().length === 0) {
      this._stepIndex.set(null);
      return;
    }
    this._stepIndex.set(0);
  }

  /**
   * Moves the tour to the step at `index`.
   *
   * @param index - Zero-based step index to display.
   */
  show(index: number): void {
    const total = this.steps().length;
    if (total === 0) {
      this._stepIndex.set(null);
      return;
    }
    const clamped = Math.max(0, Math.min(index, total - 1));
    this._stepIndex.set(clamped);
  }

  /**
   * Closes the guided tour.
   */
  end(): void {
    this._stepIndex.set(null);
  }
}
