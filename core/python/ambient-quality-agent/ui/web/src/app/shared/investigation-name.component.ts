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
  computed,
  input,
} from "@angular/core";
import { dayKey } from "../lib/day-buckets";
import { formatUtcDay } from "../lib/formatters";
import { shortenId } from "../lib/utils";

/**
 * The name of an investigation on a page that links to it from elsewhere:
 * its UTC day and its short id in the code font ("Dec 5 · 0b9d95a9"). The
 * short id is what the list of investigations and the title of the
 * investigation page print, so a reader can match the two.
 */
@Component({
  selector: "aqua-investigation-name",
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    @if (day(); as dayText) {
      <!-- The spaces stand outside the hidden dot, so a screen reader reads
           the day and the id as two words. -->
      {{ dayText }}&ngsp;<span aria-hidden="true">·</span>&ngsp;
    }
    <span class="aqua-mono">{{ idShort() }}</span>
  `,
  styles: `
    :host {
      white-space: nowrap;
    }
  `,
})
export class InvestigationNameComponent {
  readonly investigationId = input.required<string>();
  /** When the investigation recorded what the page shows; null when the
   *  record has no time. */
  readonly recordedAt = input<string | null>(null);

  readonly idShort = computed(() => shortenId(this.investigationId()));

  readonly day = computed(() => {
    const key = dayKey(this.recordedAt());
    return key ? formatUtcDay(key) : null;
  });
}
