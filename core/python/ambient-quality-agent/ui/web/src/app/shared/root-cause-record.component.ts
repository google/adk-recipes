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
import { DiffComponent } from "../design/diff.component";
import { MarkdownComponent } from "../design/markdown.component";
import type { ProposedEdit, RootCause } from "../lib/aqua-types";
import { formatNounCount } from "../lib/formatters";

/**
 * What a recorded diagnosis says, as a list of two named parts: the root
 * cause, then the proposed fix. The names share one column, so both parts start on
 * one edge, as the two sides of a finding do (`<aqua-finding-pair>`).
 *
 * A proposed change reads as its reason, then its lines in a diff that
 * starts with the place of the change. One form for the page of an insight
 * and for the card of a chat that recorded a diagnosis.
 */
@Component({
  selector: "aqua-root-cause-record",
  imports: [DiffComponent, MarkdownComponent],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <dl class="parts" data-testid="root-cause-parts">
      @if (record().summary) {
        <div class="part" data-testid="root-cause-summary">
          <dt class="part-label aqua-card-heading">Root cause</dt>
          <dd class="part-body part-prose">
            <aqua-markdown [markdown]="record().summary" size="condensed" />
          </dd>
        </div>
      }
      <div class="part" data-testid="root-cause-changes">
        <dt class="part-label aqua-card-heading">Proposed fix</dt>
        <dd class="part-body">
          @if (edits().length === 0) {
            <p class="aqua-empty-line">No code changes proposed.</p>
          } @else {
            <div class="edits">
              @for (edit of edits(); track $index) {
                <div class="edit">
                  @if (edit.rationale) {
                    <p class="edit-rationale part-prose">
                      <aqua-markdown
                        [markdown]="edit.rationale"
                        [inline]="true"
                      />
                    </p>
                  }
                  <aqua-diff
                    [caption]="formatPlace(edit)"
                    [ariaLabel]="'Proposed code change: ' + formatPlace(edit)"
                    [oldString]="edit.before ?? ''"
                    [newString]="edit.after ?? ''"
                  />
                </div>
              }
            </div>
            <p class="part-note">{{ editsNote() }}</p>
          }
        </dd>
      </div>
    </dl>
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }

    /* One column for the names of the parts, so their texts start on one
       edge; the parts stand further apart than the lines inside one. */
    .parts {
      display: grid;
      grid-template-columns: max-content minmax(0, 1fr);
      gap: var(--app-space-xl) var(--app-space-xxl);
      margin: 0;
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
      color: var(--mat-sys-on-surface);
    }

    .part {
      display: contents;
    }

    .part-label {
      white-space: nowrap;
    }

    .part-body {
      margin: 0;
      min-width: 0;
    }

    /* A text keeps a line that the eye can follow; a diff takes the width. */
    .part-prose {
      max-width: 45rem;
    }

    .edits {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-l);
    }

    .edit {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-s);
      min-width: 0;
    }

    .edit-rationale {
      margin: 0;
    }

    .part-note {
      margin: var(--app-space-s) 0 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    /* On a phone each name stands over its part. */
    @media (max-width: 599px) {
      .parts {
        grid-template-columns: minmax(0, 1fr);
        row-gap: var(--app-space-xs);
      }

      .part + .part > .part-label {
        margin-top: var(--app-space-m);
      }
    }
  `,
})
export class RootCauseRecordComponent {
  readonly record = input.required<Pick<RootCause, "summary" | "edits">>();

  readonly edits = computed<readonly ProposedEdit[]>(
    () => this.record().edits ?? [],
  );

  /** How many changes the fix has, and that nothing ran them. */
  readonly editsNote = computed(
    () =>
      `${formatNounCount(this.edits().length, "code change")} · not run or tested`,
  );

  /** Formats the place of a change: its file and its lines. */
  formatPlace(edit: ProposedEdit): string {
    return `${edit.path}:${edit.start_line}-${edit.end_line}`;
  }
}
