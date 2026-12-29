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
import { MatButtonModule } from "@angular/material/button";
import { MatIconModule } from "@angular/material/icon";
import { RouterLink } from "@angular/router";
import type { StatusDisplay } from "../lib/status-display";
import type { DatatipModel } from "./datatip.directive";
import { StatusDisplayComponent } from "./status-display.component";
import { TipLabelComponent } from "./tip-label.component";

/** A link of a tile: its words and the place it opens. */
export interface KpiLink {
  readonly label: string;
  readonly routerLink: string | readonly string[];
  readonly queryParams?: Record<string, string | number | null | undefined>;
}

/** A tile whose read failed: the message stands in place of the value. */
export interface KpiError {
  readonly message: string;
  readonly retry: () => void;
}

export interface KpiItem {
  readonly id: string;
  readonly label: string;
  readonly value: string;
  readonly detail?: string;
  readonly attentionLink?: KpiLink;
  /** Ends the detail line of a tile that is not a link as a whole. */
  readonly detailLink?: KpiLink;
  readonly tip?: DatatipModel;
  /** Stands beside the value: the change of a number. A status whose label
   *  is the value itself is drawn as a dot before the value instead. */
  readonly status?: StatusDisplay;
  readonly routerLink?: string | readonly string[];
  readonly queryParams?: Record<string, string | number | null | undefined>;
  readonly error?: KpiError;
}

/** What stands between the facts of a detail line. */
const DETAIL_SEPARATOR = " · ";

/**
 * KPI strip: a row of equal-height cards with the shared sheet corners and a
 * compact grid gap, one column per tile. Each tile is a card: `surface-bright`,
 * flat with the hairline of a card, 16px corners and 12px/16px padding. Every tile reads in three lines: its label, its value, and one
 * line of detail, which breaks after a separator where the tile is too
 * narrow for it. What qualifies the value stands beside it on the value
 * line: the status mark of its change, and a warning link to what needs
 * attention. Values render in `headline-m` (`headline-s` on phones), with
 * accessible `aqua-tip-label` hover/click cards for explanatory notes. A tile
 * that is a link takes the card state layer. A tile whose read failed says so
 * and offers a retry, so one failed read costs one tile. Four tiles or more
 * stand in two rows of two in a strip narrower than 1000px, and the tiles
 * stack in a strip narrower than 520px.
 */
@Component({
  selector: "aqua-kpi-strip",
  imports: [
    MatButtonModule,
    MatIconModule,
    RouterLink,
    StatusDisplayComponent,
    TipLabelComponent,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div
      class="strip"
      [class.strip-many]="items().length > 3"
      [attr.role]="ariaLabel() ? 'group' : null"
      [attr.aria-label]="ariaLabel() || null"
      [style.--tile-count]="items().length || 1"
    >
      @for (item of items(); track item.id) {
        @if (item.error; as failure) {
          <div class="tile">
            <span class="label-row">
              <span class="label">{{ item.label }}</span>
            </span>
            <span class="failure aqua-kind-line">
              <span class="aqua-icon-slot" aria-hidden="true">
                <mat-icon
                  class="aqua-kind-icon failure-icon"
                  svgIcon="error"
                  aria-hidden="true"
                />
              </span>
              <span>{{ failure.message }}</span>
            </span>
            <button
              type="button"
              matButton="text"
              class="retry"
              (click)="failure.retry()"
            >
              Try again
            </button>
          </div>
        } @else if (item.routerLink && !item.attentionLink && !item.tip) {
          <a
            class="tile tile-link"
            [routerLink]="item.routerLink"
            [queryParams]="item.queryParams"
          >
            <span class="label-row">
              <span class="label">{{ item.label }}</span>
            </span>
            <span class="value-row">
              @if (item.status && item.status.label === item.value) {
                <span
                  class="value-dot"
                  [attr.data-tone]="item.status.presentation"
                  aria-hidden="true"
                ></span>
              }
              <span class="value">{{ item.value }}</span>
              @if (item.status && item.status.label !== item.value) {
                <aqua-status-display [status]="item.status" />
              }
            </span>
            @if (item.detail; as detail) {
              <span class="detail">
                @for (part of splitDetail(detail); track $index) {
                  <span class="detail-part"
                    >{{ part
                    }}<span class="detail-end">{{
                      $last ? "" : partEnd
                    }}</span></span
                  >
                  @if (!$last) {
                    &ngsp;
                  }
                }
              </span>
            }
          </a>
        } @else {
          <div class="tile">
            <span class="label-row">
              <span class="label">
                <aqua-tip-label [label]="item.label" [tip]="item.tip ?? null" />
              </span>
            </span>
            <span class="value-row">
              @if (item.status && item.status.label === item.value) {
                <span
                  class="value-dot"
                  [attr.data-tone]="item.status.presentation"
                  aria-hidden="true"
                ></span>
              }
              @if (item.routerLink; as valLink) {
                <a
                  class="value value-link aqua-link"
                  [routerLink]="valLink"
                  [queryParams]="item.queryParams"
                  [attr.aria-label]="item.label + ': ' + item.value"
                >
                  {{ item.value }}
                </a>
              } @else {
                <span class="value">{{ item.value }}</span>
              }
              @if (item.status && item.status.label !== item.value) {
                <aqua-status-display [status]="item.status" />
              }
              @if (item.attentionLink; as attention) {
                <a
                  class="attention-link"
                  [routerLink]="attention.routerLink"
                  [queryParams]="attention.queryParams"
                >
                  <span class="aqua-icon-slot" aria-hidden="true">
                    <mat-icon
                      class="attention-icon"
                      svgIcon="warning"
                      aria-hidden="true"
                    />
                  </span>
                  <span class="aqua-link">{{ attention.label }}</span>
                </a>
              }
            </span>
            @if (item.detail || item.detailLink) {
              <span class="detail">
                @for (part of splitDetail(item.detail ?? ""); track $index) {
                  <span class="detail-part"
                    >{{ part
                    }}<span class="detail-end">{{
                      $last && !item.detailLink ? "" : partEnd
                    }}</span></span
                  >
                  @if (!$last || item.detailLink) {
                    &ngsp;
                  }
                }
                @if (item.detailLink; as more) {
                  <a
                    class="detail-part aqua-link"
                    [routerLink]="more.routerLink"
                    [queryParams]="more.queryParams"
                    >{{ more.label }}</a
                  >
                }
              </span>
            }
          </div>
        }
      }
    </div>
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
      container-type: inline-size;
    }

    .strip {
      display: grid;
      grid-template-columns: repeat(var(--tile-count), minmax(0, 1fr));
      gap: var(--app-space-m);
    }

    .tile {
      position: relative;
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xs);
      box-sizing: border-box;
      min-width: 0;
      padding: var(--app-space-m) var(--app-space-l);
      background-color: var(--mat-sys-surface-bright);
      box-shadow: var(--app-card-ring);
      border-radius: var(--mat-sys-corner-large);
      color: var(--mat-sys-on-surface);
      text-decoration: none;
    }

    /* A tile that is a link shows the card state layer: 8% on hover, 12% while
       pressed. The elevation does not change. */
    .tile-link {
      cursor: pointer;
    }

    .tile-link::before {
      content: "";
      position: absolute;
      inset: 0;
      border-radius: inherit;
      pointer-events: none;
      background-color: var(--app-state-hover);
      opacity: 0;
      transition: opacity var(--app-duration-fast) var(--app-easing-standard);
    }

    .tile-link:hover::before {
      opacity: 1;
    }

    .tile-link:active::before {
      background-color: var(--app-state-pressed);
      opacity: 1;
    }

    .label-row {
      display: inline-flex;
      align-items: center;
      gap: var(--app-space-xs);
      min-height: var(--mat-sys-body-small-line-height);
    }

    .label {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      font-weight: var(--mat-sys-body-small-weight);
      color: var(--mat-sys-on-surface-variant);
    }

    /* What stands beside the value wraps under it in a narrow tile. */
    .value-row {
      display: flex;
      flex-wrap: wrap;
      align-items: baseline;
      gap: 0 var(--app-space-s);
      min-width: 0;
    }

    .value-row aqua-status-display,
    .attention-link {
      margin-inline-start: var(--app-space-xs);
    }

    .value-dot {
      width: var(--app-space-s);
      height: var(--app-space-s);
      border-radius: var(--mat-sys-corner-full);
      background-color: var(--mat-sys-on-surface-variant);
      flex-shrink: 0;
      align-self: center;
    }

    .value-dot[data-tone="positive"] {
      background-color: var(--app-positive);
    }

    .value-dot[data-tone="warning"] {
      background-color: var(--app-warning);
    }

    .value-dot[data-tone="error"] {
      background-color: var(--mat-sys-error);
    }

    .value-dot[data-tone="working"] {
      background-color: var(--app-accent-fixed);
    }

    .value {
      font-family: var(--app-font-display);
      font-size: var(--mat-sys-headline-medium-size);
      line-height: var(--mat-sys-headline-medium-line-height);
      font-weight: var(--mat-sys-headline-medium-weight);
      letter-spacing: var(--mat-sys-headline-medium-tracking);
      font-variation-settings: var(--app-axes-headline-m);
      color: var(--mat-sys-on-surface);
      overflow-wrap: break-word;
    }

    /* A link as every text link, by the shared link class. The inline
       padding is the room of the focus ring. */
    .value-link {
      padding-inline: var(--app-space-xs);
      margin-inline: calc(var(--app-space-xs) * -1);
    }

    /* The display line box is tall: a ring at the default offset would touch
       the label above and the detail below. */
    .value-link:focus-visible {
      outline-offset: 0;
    }

    .detail {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    /* A detail that needs two lines breaks after a separator; a part breaks
       inside only when it is wider than the tile. */
    .detail-part {
      display: inline-block;
      max-width: 100%;
    }

    /* The dot stays on the line of the word before it: it never stands
       alone at the start of a line. */
    .detail-end {
      white-space: nowrap;
    }

    /* The status grammar on a link: warning text with its icon, and the
       dotted underline of a link under the words (the shared link class). */
    .attention-link {
      display: inline-flex;
      align-items: baseline;
      gap: var(--app-space-xs);
      padding-inline: var(--app-space-xs);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--app-status-warning-text);
      text-decoration: none;
      white-space: nowrap;
    }

    /* The words stand on the baseline of the value; the icon is centered on
       their line. */
    .attention-link .aqua-icon-slot {
      align-self: center;
    }

    .attention-icon {
      width: var(--app-icon-s-size);
      height: var(--app-icon-s-size);
      flex-shrink: 0;
      color: var(--app-warning);
    }

    /* The message of a failed read takes the place of the value, as a
       status on a line: the error icon and the error status color, without
       a fill. The button starts on the tile's text edge. */
    .failure {
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--app-status-error-text);
    }

    .failure .failure-icon {
      color: var(--mat-sys-error);
    }

    /* At the bottom of the tile, so the buttons of one row are on one
       line when a message takes two lines. */
    .retry {
      align-self: flex-start;
      margin-block-start: auto;
      margin-inline-start: calc(var(--app-space-m) * -1);
    }

    /* Four tiles keep the width of a value with its status beside it: a
       strip narrower than 1000px has them in two rows of two. */
    @container (max-width: 999px) {
      .strip-many {
        grid-template-columns: repeat(2, minmax(0, 1fr));
      }
    }

    /* A strip narrower than 520px stacks its tiles: one column keeps a
       display-size value such as "Watching" inside its card. */
    @container (max-width: 519px) {
      .strip {
        grid-template-columns: minmax(0, 1fr);
      }
    }

    /* On a phone the value has the whole headline-small style. */
    @media (max-width: 599px) {
      .value {
        font-size: var(--mat-sys-headline-small-size);
        line-height: var(--mat-sys-headline-small-line-height);
        font-weight: var(--mat-sys-headline-small-weight);
        letter-spacing: var(--mat-sys-headline-small-tracking);
        font-variation-settings: var(--app-axes-headline-s);
      }
    }
  `,
})
export class KpiStripComponent {
  readonly items = input.required<readonly KpiItem[]>();
  /** The name of the group of tiles; empty inside a block that names them. */
  readonly ariaLabel = input("Key metrics");

  /** Ends a fact that another follows. */
  readonly partEnd = " ·";

  /** The facts of a detail line, which a middle dot separates. */
  splitDetail(detail: string): readonly string[] {
    return detail ? detail.split(DETAIL_SEPARATOR) : [];
  }
}
