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

import { NgTemplateOutlet } from "@angular/common";
import {
  afterNextRender,
  ChangeDetectionStrategy,
  Component,
  computed,
  ElementRef,
  Injector,
  inject,
  input,
  linkedSignal,
} from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import { MatCardModule } from "@angular/material/card";
import { MatChipsModule } from "@angular/material/chips";
import { MatExpansionModule } from "@angular/material/expansion";
import { MatIconModule } from "@angular/material/icon";
import { MatTooltipModule } from "@angular/material/tooltip";
import { CodeComponent } from "../../design/code.component";
import { EmptyStateComponent } from "../../design/empty-state.component";
import { MarkdownComponent } from "../../design/markdown.component";
import { SearchFieldComponent } from "../../design/search-field.component";
import type { TrajectoryFinding } from "../../lib/aqua-types";
import type { ConversationFile } from "../../lib/conversation";
import { downloadBlob } from "../../lib/download-file";
import { resolveFileIcon } from "../../lib/file-icon";
import { formatAquaNumber, formatNounCount } from "../../lib/formatters";
import { formatShortTrajectoryId } from "../../lib/utils";
import {
  formatTranscriptValue,
  isActiveFilter,
  matchesFilter,
  resolveOpenTurns,
  type Transcript,
  type TranscriptBlock,
  type TranscriptFilter,
  type TranscriptTurn,
  type TranscriptValue,
  TURN_PAGE_SIZE,
  USER_AUTHOR,
} from "./trajectory-transcript.model";

/**
 * The transcript of a trajectory in the plain format: one panel per turn,
 * folded where the trajectory is long, with one search field and one
 * "Failed calls" chip above it.
 */
@Component({
  selector: "aqua-trajectory-transcript",
  imports: [
    CodeComponent,
    MarkdownComponent,
    MatButtonModule,
    EmptyStateComponent,
    MatCardModule,
    MatChipsModule,
    MatExpansionModule,
    MatIconModule,
    MatTooltipModule,
    NgTemplateOutlet,
    SearchFieldComponent,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
      <div class="controls">
        <aqua-search-field
          #searchField
          label="Search messages and tool calls"
          [(value)]="query"
        />

        @if (transcript().failedCalls > 0) {
          <mat-chip-listbox
            class="aqua-toolbar-chips"
            aria-label="Transcript filters"
          >
            <mat-chip-option
              [selected]="errorsOnly()"
              (selectionChange)="errorsOnly.set($event.selected)"
            >
              Failed calls {{ formatCount(transcript().failedCalls) }}
            </mat-chip-option>
          </mat-chip-listbox>
        }

        <!-- Always in the page, so a screen reader hears the first count. -->
        <span class="match-count aqua-tabular" role="status">{{
          matchLabel()
        }}</span>
      </div>

      @if (filterActive() && matchCount() === 0) {
        <!-- A search without a match: the centered part and the way out,
             as the other searches. -->
        <mat-card appearance="raised" class="no-match-sheet">
          <aqua-empty-state [heading]="noMatchHeading()" [compact]="true">
            <button
              type="button"
              matButton="tonal"
              aquaEmptyActions
              (click)="searchField.clearValue()"
            >
              Clear search
            </button>
          </aqua-empty-state>
        </mat-card>
      }

      @if (transcript().timing === "none") {
        <p class="note">No timing was recorded for this trajectory.</p>
      }

      <mat-accordion multi class="turns">
        @for (turn of shownTurns(); track turn.position) {
          @if (turn.pauseBefore && !filterActive()) {
            <p class="pause">{{ turn.pauseBefore }} later</p>
          }
          <mat-expansion-panel
            class="turn-panel"
            [expanded]="isTurnOpen(turn.position)"
            (opened)="setTurnOpen(turn.position, true)"
            (closed)="setTurnOpen(turn.position, false)"
          >
            <mat-expansion-panel-header
              class="turn-header"
              [class.turn-header-agents]="
                severalAgents() && turn.agents.length > 0
              "
            >
              <!-- &ngsp; keeps a space between the parts, so the header
                   reads as words to a screen reader. -->
              <mat-panel-title class="turn-title">
                <span class="turn-number">Turn {{ turn.number }}</span>&ngsp;
                <span class="turn-meta">
                  @if (severalAgents() && turn.agents.length > 0) {
                    <span class="aqua-mono">{{ turn.agents.join(", ") }}</span
                    >&ngsp;
                  }
                  <span
                    >{{ describeToolCalls(turn)
                    }}{{ turn.failedCalls > 0 ? "," : "" }}</span
                  >&ngsp;
                  @if (turn.failedCalls > 0) {
                    <span class="failed">
                      <mat-icon
                        svgIcon="error"
                        class="failed-icon"
                        aria-hidden="true"
                      />
                      <span>{{ formatCount(turn.failedCalls) }} failed</span>
                    </span>
                  }
                </span>
              </mat-panel-title>
              @if (turn.duration; as duration) {
                <mat-panel-description class="turn-duration aqua-tabular">{{
                  duration
                }}</mat-panel-description>
              }
            </mat-expansion-panel-header>

            <ng-template matExpansionPanelContent>
              <div class="rows">
                @for (block of listBlocks(turn); track block.id) {
                  @switch (block.kind) {
                    @case ("handover") {
                      <div class="row">
                        <span class="who"></span>
                        <div class="what quiet">
                          <span>
                            → hands over to
                            <span class="aqua-mono">{{ block.to }}</span>
                          </span>
                        </div>
                      </div>
                    }
                    @case ("run") {
                      <!-- The summary is plain text and a text button says
                           that the line opens. The button stays in place as
                           a toggle, so the keyboard focus stays on it. -->
                      <div class="row">
                        <span class="who aqua-mono">
                          <ng-container
                            [ngTemplateOutlet]="authorView"
                            [ngTemplateOutletContext]="{ author: block.author }"
                          />
                        </span>
                        &ngsp;
                        <div class="what">
                          <div class="fold-line">
                            <span class="fold-summary">{{ block.summary }}</span>
                            <button
                              type="button"
                              matButton="text"
                              [attr.aria-expanded]="expanded().has(block.id)"
                              [attr.aria-label]="
                                (expanded().has(block.id) ? 'Hide ' : 'Show ') +
                                formatCount(block.rows.length) +
                                ' calls'
                              "
                              (click)="toggle(block.id)"
                            >
                              {{ expanded().has(block.id) ? "Hide" : "Show" }}
                            </button>
                          </div>
                        </div>
                      </div>
                      @if (expanded().has(block.id)) {
                        @for (row of block.rows; track row.id) {
                          <ng-container
                            *ngTemplateOutlet="
                              rowView;
                              context: { row, turn, quietAuthor: $first }
                            "
                          />
                        }
                      }
                    }
                    @default {
                      <ng-container
                        *ngTemplateOutlet="
                          rowView;
                          context: { row: block.row, turn }
                        "
                      />
                    }
                  }
                } @empty {
                  <p class="quiet empty-turn">Nothing was recorded in this turn.</p>
                }
              </div>
            </ng-template>
          </mat-expansion-panel>
        }
      </mat-accordion>

      @if (hiddenTurns(); as hidden) {
        <div class="more">
          <button type="button" matButton="text" (click)="showAllTurns()">
            {{
              hidden.count === 1
                ? "Show the 1 other turn"
                : "Show the " + formatCount(hidden.count) + " other turns"
            }}
          </button>
          @if (hidden.withError > 0) {
            <span class="quiet">
              {{
                hidden.count === 1
                  ? "It has a failed call"
                  : hidden.withError === 1
                    ? "1 of them has a failed call"
                    : formatCount(hidden.withError) +
                      " of them have a failed call"
              }}
            </span>
          }
        </div>
      }

    <!-- Who speaks: the icon tells the user from an agent before the name is
         read. -->
    <ng-template #authorView let-author="author">
      @if (author) {
        <span class="aqua-kind-line">
          <span class="aqua-icon-slot" aria-hidden="true">
            <mat-icon
              class="aqua-kind-icon"
              [svgIcon]="resolveAuthorIcon(author)"
              aria-hidden="true"
            />
          </span>
          <span>{{ formatAuthor(author) }}</span>
        </span>
      }
    </ng-template>

    <!-- quietAuthor: the fold line above the row already names the author. -->
    <ng-template
      #rowView
      let-row="row"
      let-turn="turn"
      let-quietAuthor="quietAuthor"
    >
      <div class="row">
        <span class="who aqua-mono">
          <ng-container
            [ngTemplateOutlet]="authorView"
            [ngTemplateOutletContext]="{
              author:
                (row.showAuthor && !quietAuthor) || filterActive()
                  ? row.author
                  : null,
            }"
          />
        </span>
        &ngsp;
        <div class="what">
          @switch (row.kind) {
            @case ("text") {
              @if (row.text && row.fromUser) {
                <!-- No space around the text: the paragraph keeps white space. -->
                <p
                  class="text text-user"
                  [class.clamped]="row.long && !expanded().has(row.id)"
                  >{{ row.text }}</p
                >
              } @else if (row.text) {
                <!-- An agent writes Markdown: its text is rendered, as in
                     a chat. What a user typed stays as it was typed. -->
                <aqua-markdown
                  class="text-rendered"
                  [class.clamped-rendered]="
                    row.long && !expanded().has(row.id)
                  "
                  [markdown]="row.text"
                  size="condensed"
                />
              }
              @if (row.long) {
                <button
                  type="button"
                  matButton="text"
                  class="inline-action"
                  [attr.aria-expanded]="expanded().has(row.id)"
                  (click)="toggle(row.id)"
                >
                  {{ expanded().has(row.id) ? "Show less" : "Show more" }}
                </button>
              }
              @if (row.files.length > 0) {
                <ul class="file-chips" aria-label="Attached files">
                  @for (file of row.files; track $index) {
                    <li
                      class="file-chip aqua-mono"
                      [matTooltip]="file.uri"
                      [matTooltipDisabled]="!file.uri"
                    >
                      <mat-icon
                        [svgIcon]="resolveIcon(file)"
                        class="file-icon"
                        aria-hidden="true"
                      />
                      <span class="file-mime">{{
                        file.mimeType || "File"
                      }}</span>
                    </li>
                  }
                </ul>
              }
            }
            @case ("thinking") {
              <div class="fold-line">
                <span class="fold-summary">Reasoning</span>
                <button
                  type="button"
                  matButton="text"
                  [attr.aria-expanded]="isThinkingOpen(row.id)"
                  [attr.aria-label]="
                    isThinkingOpen(row.id)
                      ? 'Hide the reasoning'
                      : 'Show the reasoning'
                  "
                  (click)="toggleThinking(row.id)"
                >
                  {{ isThinkingOpen(row.id) ? "Hide" : "Show" }}
                </button>
              </div>
              @if (isThinkingOpen(row.id)) {
                <p class="text quiet">{{ row.text }}</p>
              }
            }
            @case ("tool") {
              <div class="tool-line aqua-mono" [class.one-line]="row.args?.long">
                <span class="tool-name">{{ row.name }}</span
                >({{ row.args?.oversized ? row.args.sizeLabel : row.args?.preview }})
              </div>
              &ngsp;
              @if (row.isError) {
                <span class="failed">
                  <mat-icon
                    svgIcon="error"
                    class="failed-icon"
                    aria-hidden="true"
                  />
                  <span>Failed</span>
                </span>
              }
              @if (row.args?.long) {
                <ng-container
                  *ngTemplateOutlet="
                    valueView;
                    context: {
                      value: row.args,
                      id: row.id + '-args',
                      what: 'arguments',
                      row,
                      turn,
                    }
                  "
                />
              }
              &ngsp;
              @if (row.response; as response) {
                <div
                  class="tool-line quiet aqua-mono"
                  [class.one-line]="response.long"
                >
                  → {{ response.oversized ? response.sizeLabel : response.preview }}
                </div>
                @if (response.long) {
                  <ng-container
                    *ngTemplateOutlet="
                      valueView;
                      context: {
                        value: response,
                        id: row.id + '-response',
                        what: 'response',
                        row,
                        turn,
                      }
                    "
                  />
                }
              } @else {
                <div class="tool-line quiet">No response was recorded.</div>
              }
            }
            @default {
              <p class="text quiet">The agent returned nothing.</p>
            }
          }
        </div>
        &ngsp;
        <span class="gap aqua-tabular">{{ filterActive() ? "" : row.gap }}</span>
      </div>
    </ng-template>

    <ng-template
      #valueView
      let-value="value"
      let-id="id"
      let-what="what"
      let-row="row"
      let-turn="turn"
    >
      @if (value.oversized) {
        <button
          type="button"
          matButton="text"
          class="inline-action"
          [attr.aria-label]="
            'Download the ' + what + ' (' + value.sizeLabel + ')'
          "
          (click)="download(value, buildDownloadName(turn, row, what))"
        >
          Download
        </button>
      } @else {
        <button
          type="button"
          matButton="text"
          class="inline-action"
          [attr.aria-expanded]="expanded().has(id)"
          [attr.aria-label]="
            (expanded().has(id) ? 'Show less of the ' : 'Show all of the ') +
            what +
            ' (' +
            value.sizeLabel +
            ')'
          "
          (click)="toggle(id)"
        >
          {{
            expanded().has(id)
              ? "Show less"
              : "Show all (" + value.sizeLabel + ")"
          }}
        </button>
        @if (expanded().has(id)) {
          <div class="value-code">
            <aqua-code
              [code]="formatValue(value)"
              [language]="resolveValueLanguage(value)"
              size="condensed"
              [maxLines]="400"
            />
          </div>
        }
      }
    </ng-template>
  `,
  styles: `
    /* The toolbar stands 8px over the transcript, as a heading line over its
       sheet: the transcript and the findings beside it start on one line. */
    :host {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-s);
      min-width: 0;
      container-type: inline-size;
    }

    /* The sheet of a search without a match has the padding of a sheet, as
       on the pages with a table. */
    .no-match-sheet {
      padding: var(--app-space-m) var(--app-space-l);
    }

    .controls {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: var(--app-space-s) var(--app-space-m);
    }

    /* The field gives way to the chips and the count beside it. */
    aqua-search-field {
      flex: 0 1 280px;
    }

    /* In a narrow transcript the field fills its line, as in a toolbar. */
    @container (max-width: 519px) {
      aqua-search-field {
        flex: 1 1 180px;
      }
    }

    .match-count,
    .note,
    .pause,
    .quiet {
      color: var(--mat-sys-on-surface-variant);
    }

    .match-count,
    .note,
    .pause {
      margin: 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
    }

    .match-count {
      margin-inline-start: auto;
    }

    .pause {
      padding: var(--app-space-s) var(--app-space-l);
    }

    .turn-meta {
      display: inline-flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0 var(--app-space-s);
      font-weight: var(--mat-sys-body-medium-weight);
      color: var(--mat-sys-on-surface-variant);
    }

    /* The duration is a number at the end of the header line. */
    .turn-duration {
      margin-inline-start: auto;
    }

    .failed {
      display: inline-flex;
      align-items: center;
      gap: var(--app-space-xs);
      color: var(--app-status-error-text);
    }

    /* The mark of an error: the icon in the color of the mark, the word
       in the status text color. */
    .failed-icon {
      width: var(--app-icon-s-size);
      height: var(--app-icon-s-size);
      flex-shrink: 0;
      color: var(--mat-sys-error);
    }

    /* One grid for the turn, so the authors, the content and the gaps of all
       its rows stand in the same three columns. The author column has one
       width (184px: the icon and a name of 20 letters), so the content
       starts at the same place in every turn. */
    .rows {
      display: grid;
      grid-template-columns:
        calc(4 * var(--app-space-xxxxl) + var(--app-space-xxl))
        minmax(0, 1fr) max-content;
      column-gap: var(--app-space-l);
    }

    .row {
      display: grid;
      grid-template-columns: subgrid;
      grid-column: 1 / -1;
      align-items: baseline;
      padding: var(--app-space-s) 0;
      border-top: var(--app-border-width) solid var(--mat-sys-outline-variant);
    }

    .row:first-child {
      border-top: 0;
    }

    .who {
      min-width: 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-medium-line-height);
      color: var(--mat-sys-on-surface-variant);
      overflow-wrap: anywhere;
    }

    .what {
      display: flex;
      flex-direction: column;
      align-items: flex-start;
      gap: var(--app-space-xs);
      min-width: 0;
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
    }

    /* A text button in the content column starts where the text of the
       other rows starts, and a long label wraps from the start. */
    .inline-action {
      height: auto;
      min-height: var(--app-button-height-small);
      margin-inline-start: calc(-1 * var(--app-space-m));
      padding-inline: var(--app-space-m);
      text-align: start;
      white-space: normal;
    }

    /* A folded part: its summary as plain text, then the text button that
       opens it, as the folded rows of the investigations table. The line is
       as tall as its button. The line starts one button padding before the
       text and the summary one after, so a button that wraps under its
       summary has its label flush with the text above it. */
    .fold-line {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0 var(--app-space-xs);
      min-width: 0;
      margin-inline-start: calc(-1 * var(--app-space-m));
    }

    /* No least width: the label of a short button would be centered in it
       and stand off the text above. */
    .fold-line > button {
      min-width: 0;
      padding-inline: var(--app-space-m);
    }

    .fold-summary {
      min-width: 0;
      margin-inline-start: var(--app-space-m);
      overflow-wrap: anywhere;
    }

    .text {
      margin: 0;
      max-width: 100%;
      color: var(--mat-sys-on-surface);
      white-space: pre-wrap;
      overflow-wrap: anywhere;
    }

    .text.quiet {
      color: var(--mat-sys-on-surface-variant);
    }

    .text-user {
      font-weight: var(--mat-sys-title-small-weight);
    }

    .text-rendered {
      display: block;
      min-width: 0;
      overflow-wrap: anywhere;
    }

    /* A long rendered text shows its first six lines until "Show more". */
    .clamped-rendered {
      max-height: calc(6 * var(--mat-sys-body-medium-line-height));
      overflow: hidden;
    }

    .clamped {
      display: -webkit-box;
      -webkit-box-orient: vertical;
      -webkit-line-clamp: 6;
      overflow: hidden;
    }

    .tool-line {
      max-width: 100%;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-medium-line-height);
      color: var(--mat-sys-on-surface);
      overflow-wrap: anywhere;
    }

    .tool-line.quiet {
      color: var(--mat-sys-on-surface-variant);
    }

    .tool-name {
      font-weight: var(--mat-sys-title-small-weight);
    }

    .one-line {
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    .value-code {
      align-self: stretch;
      min-width: 0;
      overflow-wrap: anywhere;
    }

    .gap {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-medium-line-height);
      color: var(--mat-sys-on-surface-variant);
      text-align: end;
      white-space: nowrap;
    }

    .empty-turn {
      grid-column: 1 / -1;
      margin: 0;
    }

    .file-chips {
      display: flex;
      flex-wrap: wrap;
      gap: var(--app-space-xs);
      margin: 0;
      padding: 0;
      list-style: none;
    }

    /* The smallest chip: 24px high, a 16px glyph, 4px before it and 8px
       after the label. */
    .file-chip {
      display: inline-flex;
      align-items: center;
      gap: var(--app-space-xs);
      max-width: 100%;
      height: var(--app-chip-height-xsmall);
      padding: 0 var(--app-space-s) 0 var(--app-space-xs);
      border-radius: var(--mat-sys-corner-full);
      background-color: var(--mat-sys-surface-dim);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface);
      white-space: nowrap;
    }

    @media (forced-colors: active) {
      .file-chip {
        border: var(--app-border-width) solid CanvasText;
      }
    }

    .file-icon {
      width: var(--app-icon-s-size);
      height: var(--app-icon-s-size);
      flex-shrink: 0;
    }

    .file-mime {
      overflow: hidden;
      text-overflow: ellipsis;
    }

    .more {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: var(--app-space-s) var(--app-space-m);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
    }

    /* Under 600px the author stands on its own line above the row. */
    @media (max-width: 599px) {
      .rows {
        grid-template-columns: minmax(0, 1fr) max-content;
      }

      .who {
        grid-column: 1 / -1;
      }

      .who:empty {
        display: none;
      }

      /* A header that names its agents needs two lines on a phone. The
         duration closes the first one, beside "Turn n", and the agents
         with the calls take the second: the parts of the title become
         parts of the header line, in this order. */
      .turn-header-agents .turn-title {
        display: contents;
      }

      .turn-header-agents .turn-number {
        order: 1;
      }

      .turn-header-agents .turn-duration {
        order: 2;
      }

      .turn-header-agents .turn-meta {
        order: 3;
        flex-basis: 100%;
      }
    }
  `,
})
export class TrajectoryTranscriptComponent {
  /** The icon of who speaks: a person for the user, the agent mark for an
   *  agent. */
  resolveAuthorIcon(author: string): string {
    return author === USER_AUTHOR ? "person" : "smart_toy";
  }

  /** The author as the page prints it: the user with a capital, as in the
   *  step view; an agent by its recorded name. */
  formatAuthor(author: string): string {
    return author === USER_AUTHOR ? "User" : author;
  }

  private readonly host = inject<ElementRef<HTMLElement>>(ElementRef);
  private readonly injector = inject(Injector);

  readonly transcript = input.required<Transcript>();
  /** The findings of the trajectory: a turn whose tool one names starts open. */
  readonly findings = input<readonly TrajectoryFinding[]>([]);
  /** The ID of the trajectory: the start of the name of a downloaded value. */
  readonly trajectoryId = input("");

  /** The search and the chip belong to one trajectory: the page of another
   *  one starts without them, and a new read of the same one keeps them. */
  readonly query = linkedSignal<string, string>({
    source: () => this.trajectoryId(),
    computation: () => "",
  });
  /** The heading of a search without a match names the search. */
  readonly noMatchHeading = computed(
    () => `Nothing in this trajectory matches "${this.query().trim()}".`,
  );
  readonly errorsOnly = linkedSignal<string, boolean>({
    source: () => this.trajectoryId(),
    computation: () => false,
  });

  private readonly filter = computed<TranscriptFilter>(() => ({
    query: this.query(),
    errorsOnly: this.errorsOnly(),
  }));
  readonly filterActive = computed(() => isActiveFilter(this.filter()));

  readonly severalAgents = computed(() => this.transcript().agents.length > 1);

  /** The turns the reader has open; a new trajectory starts from the rule. */
  readonly openTurns = linkedSignal<ReadonlySet<number>>(() =>
    resolveOpenTurns(this.transcript(), this.findings()),
  );

  /** The rows, values and runs the reader has opened. */
  readonly expanded = linkedSignal<ReadonlySet<string>>(() => {
    this.transcript();
    return new Set<string>();
  });

  /**
   * The listed turns the reader closed under the current filter. A change of
   * the filter opens every listed turn again.
   */
  private readonly closedInFilter = linkedSignal<ReadonlySet<number>>(() => {
    this.filter();
    this.transcript();
    return new Set<number>();
  });

  private readonly allTurnsShown = linkedSignal(() => {
    this.transcript();
    return false;
  });

  /** The rows that answer the filter, by turn. A filter scans every turn. */
  private readonly matches = computed(() => {
    const filter = this.filter();
    const byTurn = new Map<number, TranscriptBlock[]>();
    if (!isActiveFilter(filter)) return byTurn;
    for (const turn of this.transcript().turns) {
      const rows = turn.rows.filter((row) => matchesFilter(row, filter));
      if (rows.length > 0) {
        byTurn.set(
          turn.position,
          rows.map((row) => ({ kind: "row", id: row.id, row })),
        );
      }
    }
    return byTurn;
  });

  readonly matchCount = computed(() => {
    let count = 0;
    for (const rows of this.matches().values()) count += rows.length;
    return count;
  });

  /** "2 matches" while a filter is on; empty without one. A match is a
   *  message, a reasoning or a tool call. */
  readonly matchLabel = computed(() => {
    if (!this.filterActive()) return "";
    const count = this.matchCount();
    return count === 1 ? "1 match" : `${formatAquaNumber(count)} matches`;
  });

  /** The turns the page lists: every turn, or under a filter the turns
   *  with a match. */
  private readonly listedTurns = computed<readonly TranscriptTurn[]>(() => {
    const { turns } = this.transcript();
    if (!this.filterActive()) return turns;
    const matches = this.matches();
    return turns.filter((turn) => matches.has(turn.position));
  });

  /** The first page of the listed turns, with or without a filter: a search
   *  that matches every turn draws one page of them. */
  readonly shownTurns = computed<readonly TranscriptTurn[]>(() => {
    const turns = this.listedTurns();
    return this.allTurnsShown() ? turns : turns.slice(0, TURN_PAGE_SIZE);
  });

  /** The turns past the first page, while they are not shown. */
  readonly hiddenTurns = computed(() => {
    if (this.allTurnsShown()) return null;
    const hidden = this.listedTurns().slice(TURN_PAGE_SIZE);
    if (hidden.length === 0) return null;
    return {
      count: hidden.length,
      withError: hidden.filter((turn) => turn.failedCalls > 0).length,
    };
  });

  /** Returns what a turn draws: its blocks, or only its matches under a filter. */
  listBlocks(turn: TranscriptTurn): readonly TranscriptBlock[] {
    return this.filterActive()
      ? (this.matches().get(turn.position) ?? [])
      : turn.blocks;
  }

  describeToolCalls(turn: TranscriptTurn): string {
    return formatNounCount(turn.toolCalls, "tool call");
  }

  /** Under a filter a listed turn is open until the reader closes it. */
  isTurnOpen(position: number): boolean {
    return this.filterActive()
      ? !this.closedInFilter().has(position)
      : this.openTurns().has(position);
  }

  /** The reasoning is open while the search finds a word in it. */
  isThinkingOpen(id: string): boolean {
    return this.expanded().has(id) || this.query().trim().length > 0;
  }

  setTurnOpen(position: number, open: boolean): void {
    // The reader's own choice of open turns is kept apart from what is
    // closed under a filter, for when the filter is cleared.
    const target = this.filterActive() ? this.closedInFilter : this.openTurns;
    const add = this.filterActive() ? !open : open;
    target.update((current) => {
      if (current.has(position) === add) return current;
      const next = new Set(current);
      if (add) next.add(position);
      else next.delete(position);
      return next;
    });
  }

  toggle(id: string): void {
    this.expanded.update((current) => {
      const next = new Set(current);
      if (!next.delete(id)) next.add(id);
      return next;
    });
  }

  /**
   * Opens or closes the reasoning. During a search the search decides, and
   * a click stores nothing that would show once the search is cleared.
   */
  toggleThinking(id: string): void {
    if (this.query().trim().length > 0) return;
    this.toggle(id);
  }

  showAllTurns(): void {
    this.allTurnsShown.set(true);
    // The button leaves the page: the focus goes to the first turn that
    // appeared.
    afterNextRender(
      () => {
        const headers =
          this.host.nativeElement.querySelectorAll<HTMLElement>(".turn-header");
        headers.item(TURN_PAGE_SIZE)?.focus();
      },
      { injector: this.injector },
    );
  }

  resolveIcon(file: ConversationFile): string {
    return resolveFileIcon(file.mimeType);
  }

  formatCount(n: number): string {
    return formatAquaNumber(n);
  }

  formatValue(value: TranscriptValue): string {
    return formatTranscriptValue(value);
  }

  /** A text that a tool answered is text; every other value is JSON. */
  resolveValueLanguage(value: TranscriptValue): string {
    return typeof value.raw === "string" ? "text" : "json";
  }

  /**
   * Names the file of a downloaded value by where it stands: the trajectory,
   * the turn, the tool and whether it is the arguments or the response.
   *
   * @param turn - The turn of the tool call.
   * @param row - The row of the tool call.
   * @param what - "arguments" or "response".
   * @returns The file name without its extension.
   */
  buildDownloadName(
    turn: TranscriptTurn,
    row: { readonly name: string },
    what: string,
  ): string {
    const id = formatShortTrajectoryId(this.trajectoryId().trim());
    return [id || "trajectory", `turn-${turn.number}`, row.name, what]
      .join("-")
      .replace(/[^\w.-]+/g, "_");
  }

  /** Saves a value under `name`: a text as a text file, every other value
   *  as JSON. */
  download(value: TranscriptValue, name: string): void {
    const isText = typeof value.raw === "string";
    const blob = new Blob([formatTranscriptValue(value)], {
      type: isText ? "text/plain" : "application/json",
    });
    downloadBlob(blob, `${name}.${isText ? "txt" : "json"}`);
  }
}
