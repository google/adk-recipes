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
import { diffLines } from "diff";

interface DiffRow {
  readonly kind: "added" | "removed" | "context";
  readonly prefix: "+" | "-" | " ";
  readonly text: string;
}

/**
 * Unified line-by-line diff block built with `--app-diff-*` semantic tokens.
 * With a `caption` (the file and the lines of the change) the box starts
 * with it, over a hairline, so the place and the lines read as one object.
 */
@Component({
  selector: "aqua-diff",
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div class="box">
    @if (caption(); as place) {
      <div class="caption aqua-mono">{{ place }}</div>
    }
    <pre class="diff aqua-mono" tabindex="0" role="region" [attr.aria-label]="ariaLabel()"><div class="inner">@for (row of rows(); track $index) {<div class="line" [attr.data-kind]="row.kind" [attr.data-run-start]="startsChange($index) ? '' : null" [attr.data-run-end]="endsChange($index) ? '' : null"><span class="prefix" aria-hidden="true">{{ row.prefix }}</span><span class="content">{{ row.text || '\u00a0' }}</span></div>}</div></pre>
    </div>
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }

    /* The box keeps the caption in place while its lines scroll. */
    .box {
      max-width: 100%;
      overflow: hidden;
      border-radius: var(--mat-sys-corner-large);
      background-color: var(--mat-sys-surface-dim);
    }

    /* Starts where the text of a line starts. */
    .caption {
      padding: var(--app-space-s) var(--app-space-l);
      border-bottom: var(--app-border-width) solid
        var(--mat-sys-outline-variant);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface);
      overflow-wrap: anywhere;
    }

    .diff {
      margin: 0;
      max-width: 100%;
      overflow-x: auto;
      padding: var(--app-space-s);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
    }

    /* Forced colors remove the fill that marks the box: an edge does. */
    @media (forced-colors: active) {
      .box {
        border: var(--app-border-width) solid CanvasText;
      }
    }

    .inner {
      width: fit-content;
      min-width: 100%;
    }

    /* Changed lines that follow each other are one block: it has its round
       corners at its first and at its last line only. */
    .line {
      padding: 0 var(--app-space-s);
      white-space: pre;
    }

    .line[data-run-start] {
      border-start-start-radius: var(--mat-sys-corner-extra-small);
      border-start-end-radius: var(--mat-sys-corner-extra-small);
    }

    .line[data-run-end] {
      border-end-start-radius: var(--mat-sys-corner-extra-small);
      border-end-end-radius: var(--mat-sys-corner-extra-small);
    }

    .line[data-kind="added"] {
      background-color: var(--app-diff-added-bg);
      color: var(--app-diff-added-fg);
    }

    .line[data-kind="removed"] {
      background-color: var(--app-diff-removed-bg);
      color: var(--app-diff-removed-fg);
    }

    .line[data-kind="context"] {
      color: var(--mat-sys-on-surface-variant);
    }

    .prefix {
      display: inline-block;
      width: var(--app-space-l);
      user-select: none;
    }
  `,
})
export class DiffComponent {
  readonly oldString = input.required<string>();
  readonly newString = input.required<string>();
  readonly ariaLabel = input("Proposed code change");
  /** The place of the change (`app/agent.py:42-44`), shown over its lines. */
  readonly caption = input<string | null>(null);

  /** Checks whether a changed line follows a line that is not changed. */
  startsChange(index: number): boolean {
    return this.isChanged(index) && !this.isChanged(index - 1);
  }

  /** Checks whether a changed line stands before a line that is not changed. */
  endsChange(index: number): boolean {
    return this.isChanged(index) && !this.isChanged(index + 1);
  }

  private isChanged(index: number): boolean {
    const kind = this.rows()[index]?.kind;
    return kind === "added" || kind === "removed";
  }

  readonly rows = computed<DiffRow[]>(() => {
    const parts = diffLines(this.oldString(), this.newString());
    const out: DiffRow[] = [];
    for (const part of parts) {
      const lines = part.value.split("\n");
      if (lines.length > 0 && lines[lines.length - 1] === "") {
        lines.pop();
      }
      const kind: DiffRow["kind"] = part.added
        ? "added"
        : part.removed
          ? "removed"
          : "context";
      const prefix: DiffRow["prefix"] = part.added
        ? "+"
        : part.removed
          ? "-"
          : " ";
      for (const text of lines) {
        out.push({ kind, prefix, text });
      }
    }
    return out;
  });
}
