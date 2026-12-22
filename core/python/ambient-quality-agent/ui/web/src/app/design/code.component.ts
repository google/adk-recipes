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

import { LiveAnnouncer } from "@angular/cdk/a11y";
import {
  ChangeDetectionStrategy,
  Component,
  computed,
  DestroyRef,
  inject,
  input,
  linkedSignal,
  signal,
} from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import { MatIconModule } from "@angular/material/icon";
import { MatTooltipModule } from "@angular/material/tooltip";
import { formatAquaNumber } from "../lib/formatters";
import { PRISM_CHAR_LIMIT, Prism, resolvePrismLanguage } from "../lib/prism";
import { UndoSnackbarService } from "./undo-snackbar.service";

interface RenderToken {
  readonly text: string;
  readonly classes: string;
}

function flattenTokens(
  stream: Array<string | Prism.Token>,
  inherited = "",
): RenderToken[] {
  const out: RenderToken[] = [];
  for (const item of stream) {
    if (typeof item === "string") {
      out.push({ text: item, classes: inherited });
      continue;
    }
    const aliasList = Array.isArray(item.alias)
      ? item.alias
      : item.alias
        ? [item.alias]
        : [];
    const cls = ["token", item.type, ...aliasList, inherited]
      .filter(Boolean)
      .join(" ");
    if (typeof item.content === "string") {
      out.push({ text: item.content, classes: cls });
    } else if (Array.isArray(item.content)) {
      out.push(...flattenTokens(item.content, cls));
    } else {
      out.push(...flattenTokens([item.content], cls));
    }
  }
  return out;
}

function splitTokensIntoLines(tokens: RenderToken[]): RenderToken[][] {
  const lines: RenderToken[][] = [[]];
  for (const token of tokens) {
    const parts = token.text.split("\n");
    for (let i = 0; i < parts.length; i++) {
      if (i > 0) lines.push([]);
      const part = parts[i] ?? "";
      if (part.length > 0) {
        lines[lines.length - 1]?.push({ text: part, classes: token.classes });
      }
    }
  }
  return lines;
}

/**
 * Syntax-highlighted code block powered by `prismjs` token streams rendered as
 * Angular template spans (zero `innerHTML`) with a Material copy button,
 * outside-`<pre>` truncation notice with "Show all" expansion, character guard
 * before Prism tokenization, and accessible clipboard feedback.
 */
@Component({
  selector: "aqua-code",
  imports: [MatButtonModule, MatIconModule, MatTooltipModule],
  changeDetection: ChangeDetectionStrategy.OnPush,
  host: {
    "[class.condensed]": "size() === 'condensed'",
    "[class.bounded]": "bounded()",
  },
  template: `
    <div class="code-shell">
      <div class="header">
        <span class="lang">{{ displayLanguage() }}</span>
        <div class="header-actions">
          @if (isTruncated()) {
            <button
              type="button"
              matButton="text"
              class="expand-btn"
              (click)="showAll.set(true)"
            >
              Show all {{ formatCount(totalLineCount()) }} lines
            </button>
          }
          <button
            type="button"
            mat-icon-button
            [matTooltip]="copied() ? 'Copied' : copyTooltip()"
            matTooltipClass="aqua-tooltip-on-code"
            [attr.aria-label]="copied() ? 'Copied' : copyTooltip()"
            (click)="copy()"
          >
            <mat-icon
              [svgIcon]="copied() ? 'check' : 'content_copy'"
              aria-hidden="true"
            />
          </button>
        </div>
      </div>
      <pre class="code aqua-code aqua-mono" tabindex="0" role="region" [attr.aria-label]="regionLabel() ?? displayLanguage() + ' code'" [style.--gutter-ch]="gutterWidth()">@for (line of lines(); track $index) {<div class="line"><span class="gutter aqua-tabular" aria-hidden="true">{{ $index + 1 }}</span><span class="tokens">@for (tok of line; track $index) {@if (tok.classes) {<span [class]="tok.classes">{{ tok.text }}</span>} @else {{{ tok.text }}}}</span></div>}</pre>
      @if (hiddenLineCount() > 0) {
        <div class="truncation-bar">
          <span class="truncation-note">
            {{ formatCount(hiddenLineCount()) }} more
            {{ hiddenLineCount() === 1 ? "line" : "lines" }} hidden.
          </span>
          <button
            type="button"
            matButton="text"
            class="expand-btn"
            (click)="showAll.set(true)"
          >
            Show all {{ formatCount(totalLineCount()) }} lines
          </button>
        </div>
      }
    </div>
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }

    /* An always-dark surface in both themes. The header sits above the code
       with a gap, not a divider; only the code scrolls. */
    .code-shell {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-l);
      padding: 26px 0 32px 32px;
      border-radius: var(--app-radius-extra-large-max);
      background-color: var(--app-code-bg);
      color: var(--app-code-fg);
      overflow: hidden;
      direction: ltr;
      /* The surface is dark in both themes, so a focus ring on it has the
         ink of the code, not the on-surface ink of the theme. */
      --mat-focus-indicator-border-color: var(--app-code-fg);
    }

    /* Forced colors remove the fill that marks the box: an edge does. */
    @media (forced-colors: active) {
      .code-shell {
        border: var(--app-border-width) solid CanvasText;
      }
    }

    /* The ring of the code region stands inside the shell and follows its
       corners: the shell clips a ring drawn around the region. */
    .code-shell:has(> .code:focus-visible) {
      outline: 3px solid var(--app-code-fg);
      outline-offset: -3px;
    }

    .code:focus-visible {
      outline: none;
    }

    .header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: var(--app-space-s);
      flex-shrink: 0;
      padding: 0 var(--app-space-m) 0 0;
      color: var(--app-code-fg);
      font-size: var(--mat-sys-body-medium-size);
      font-weight: var(--mat-sys-body-medium-weight);
      line-height: var(--mat-sys-body-medium-line-height);
    }

    .header-actions {
      display: inline-flex;
      align-items: center;
      gap: var(--app-space-xs);
    }

    .header button,
    .truncation-bar button {
      color: var(--app-code-fg);
    }

    .lang {
      color: var(--app-code-fg);
    }

    /* The scroll margin is the room of the block around its code (the
       header over it, the padding under it), so the focus brings the whole
       block into view and the ring of the block is not cut by an edge. */
    .code {
      flex: 1 1 auto;
      margin: 0;
      scroll-margin-block: calc(5 * var(--app-space-l)) var(--app-space-xxxl);
      padding: 0 var(--app-space-xxxl) 0 0;
      max-width: 100%;
      overflow: auto;
      white-space: pre;
      font-size: var(--mat-sys-body-medium-size);
      font-weight: var(--mat-sys-body-medium-weight);
      line-height: var(--mat-sys-body-medium-line-height);
      color: var(--app-code-fg);
      text-align: left;
    }

    .line {
      display: flex;
      white-space: pre;
    }

    /* The numbers stay at the start edge while a long line scrolls under
       them. Every number is as wide as the largest one. */
    .gutter {
      position: sticky;
      left: 0;
      flex: none;
      min-width: var(--gutter-ch);
      box-sizing: content-box;
      padding-right: var(--app-space-xl);
      background-color: var(--app-code-bg);
      color: var(--app-code-grey);
      text-align: right;
      user-select: none;
    }

    .truncation-bar {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: var(--app-space-s);
      padding: 0 var(--app-space-m) 0 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--app-code-grey);
    }

    .truncation-note {
      color: var(--app-code-grey);
    }

    :host(.bounded) .code-shell {
      box-sizing: border-box;
      max-height: 30rem;
    }

    :host(.bounded) .code {
      min-height: 0;
    }

    /* Compact size for cards and panels: smaller code, tighter insets. */
    :host(.condensed) .code-shell {
      gap: var(--app-space-m);
      padding: var(--app-space-xl) 0 var(--app-space-xxl) var(--app-space-xxl);
    }

    :host(.condensed) .header {
      padding: 0 var(--app-space-s) 0 0;
      font-size: var(--mat-sys-label-small-size);
      font-weight: var(--mat-sys-label-small-weight);
      line-height: var(--mat-sys-label-small-line-height);
    }

    :host(.condensed) .code {
      padding-right: var(--app-space-xxl);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
    }

    :host(.condensed) .truncation-bar {
      padding-right: var(--app-space-s);
    }
  `,
})
export class CodeComponent {
  private readonly destroyRef = inject(DestroyRef);
  private readonly liveAnnouncer = inject(LiveAnnouncer);
  private readonly notifications = inject(UndoSnackbarService);
  private resetTimer: ReturnType<typeof setTimeout> | null = null;

  readonly code = input.required<string>();
  readonly language = input<string | null | undefined>("text");
  readonly maxLines = input(200);
  /**
   * `default` is the size of a code block in a chat reply. `condensed` is for
   * code inside a card or a panel.
   */
  readonly size = input<"default" | "condensed">("default");
  /** A bounded block is at most 30rem high and its code scrolls inside it:
   *  the header stays in view and the focus ring is whole. */
  readonly bounded = input(false);
  /** The accessible name of the code region; the language by default. */
  readonly regionLabel = input<string | null>(null);

  readonly copied = signal(false);
  readonly showAll = linkedSignal(() => {
    this.code();
    return false;
  });

  readonly displayLanguage = computed<string>(() =>
    resolvePrismLanguage(this.language()),
  );

  readonly copyTooltip = computed<string>(() =>
    this.displayLanguage() === "json" ? "Copy JSON" : "Copy code",
  );

  readonly totalLineCount = computed(() => this.code().split("\n").length);

  readonly hiddenLineCount = computed(() =>
    this.showAll() ? 0 : Math.max(0, this.totalLineCount() - this.maxLines()),
  );

  readonly isTruncated = computed(() => this.hiddenLineCount() > 0);

  formatCount(count: number): string {
    return formatAquaNumber(count);
  }

  readonly lines = computed<RenderToken[][]>(() => {
    const rawLines = this.code().split("\n");
    const limit = this.maxLines();
    const display =
      !this.showAll() && rawLines.length > limit
        ? rawLines.slice(0, limit).join("\n")
        : this.code();

    const lang = this.displayLanguage();
    const grammar =
      display.length <= PRISM_CHAR_LIMIT ? Prism.languages[lang] : undefined;
    if (!grammar) {
      return display
        .split("\n")
        .map((text) => (text ? [{ text, classes: "" }] : []));
    }
    return splitTokensIntoLines(
      flattenTokens(Prism.tokenize(display, grammar)),
    );
  });

  /** Width of the line-number column: the digits of the last number. */
  readonly gutterWidth = computed(
    () => `${String(this.lines().length).length}ch`,
  );

  constructor() {
    this.destroyRef.onDestroy(() => {
      if (this.resetTimer !== null) clearTimeout(this.resetTimer);
    });
  }

  async copy(): Promise<void> {
    try {
      if (!navigator.clipboard?.writeText) {
        throw new Error("Clipboard unavailable");
      }
      await navigator.clipboard.writeText(this.code());
      this.copied.set(true);
      // The announcement names what the label of the button names.
      void this.liveAnnouncer.announce(
        this.displayLanguage() === "json" ? "JSON copied" : "Code copied",
      );
      if (this.resetTimer !== null) clearTimeout(this.resetTimer);
      this.resetTimer = setTimeout(() => {
        this.copied.set(false);
        this.resetTimer = null;
      }, 1800);
    } catch {
      // The message names what the label of the button names.
      this.notifications.notifyFailure(
        this.displayLanguage() === "json"
          ? "Couldn't copy the JSON"
          : "Couldn't copy the code",
      );
    }
  }
}
