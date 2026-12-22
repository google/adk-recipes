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

import { ChangeDetectionStrategy, Component, input } from "@angular/core";
import { CodeComponent } from "./code.component";

/**
 * The whole JSON of a record, in a panel named "Raw …": the code in the
 * condensed size in a block that bounds its height. The code region scrolls
 * and is a keyboard stop, so the JSON scrolls without a pointer. A record
 * of more than 1,000 lines shows its first 1,000 with "Show all N lines":
 * a record of an insight with many trajectories is tens of thousands of
 * elements when it is drawn whole.
 */
@Component({
  selector: "aqua-raw-json",
  imports: [CodeComponent],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <aqua-code
      [code]="code()"
      language="json"
      size="condensed"
      [maxLines]="maxLines"
      [bounded]="true"
      [regionLabel]="label()"
    />
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }
  `,
})
export class RawJsonComponent {
  readonly code = input.required<string>();
  /** The accessible name of the code region. */
  readonly label = input.required<string>();

  /** The lines drawn at first; the block bounds its height. */
  readonly maxLines = 1000;
}
