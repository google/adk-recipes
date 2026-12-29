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
  afterNextRender,
  ChangeDetectionStrategy,
  Component,
  computed,
  ElementRef,
  effect,
  Injector,
  inject,
  input,
  output,
  signal,
} from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import { MatIconModule } from "@angular/material/icon";
import { MatProgressBarModule } from "@angular/material/progress-bar";
import { MatTooltipModule } from "@angular/material/tooltip";
import { RouterLink } from "@angular/router";
import type { DatatipModel } from "./datatip.directive";
import { TipLabelComponent } from "./tip-label.component";

/**
 * Standard page frame: `headline-m` heading, one line of context, quiet
 * right-aligned actions, optional icon-only Refresh button with the progress
 * bar of a refresh, and 1240px body container.
 *
 * `reserveSubtitle` keeps the line of context while there is none, for a
 * page whose subtitle comes and goes with a filter: the body then stays
 * where it is.
 */
@Component({
  selector: "aqua-page-frame",
  imports: [
    MatButtonModule,
    MatIconModule,
    MatProgressBarModule,
    MatTooltipModule,
    RouterLink,
    TipLabelComponent,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div class="frame">
      @if (backLink(); as link) {
        <div class="back-row">
          <a
            matButton="text"
            class="back-link"
            [routerLink]="link"
            [queryParams]="backQueryParams()"
          >
            <mat-icon svgIcon="arrow_back" aria-hidden="true" />
            <span>{{ backLabel() }}</span>
          </a>
        </div>
      }

      <header class="header">
        <div class="heading-block">
          <div class="heading-row">
            <h1 class="heading">
              <aqua-tip-label [label]="heading()" [tip]="headingTip()" />
            </h1>
          </div>
          @if (subtitle(); as sub) {
            <p class="subtitle">{{ sub }}</p>
          } @else if (reserveSubtitle()) {
            <p class="subtitle" aria-hidden="true">&nbsp;</p>
          }
        </div>

        <div class="actions">
          <ng-content select="[aquaPageActions]" />
          @if (refreshable()) {
            <button
              type="button"
              mat-icon-button
              [aria-disabled]="refreshing()"
              [matTooltip]="refreshTooltip()"
              [attr.aria-label]="refreshTooltip()"
              (click)="requestRefresh()"
            >
              <mat-icon svgIcon="refresh" aria-hidden="true" />
            </button>
          }
        </div>

        @if (refreshRunning()) {
          <mat-progress-bar
            class="refresh-bar"
            mode="indeterminate"
            [attr.aria-label]="describeRefreshing()"
          />
        }
      </header>

      <div class="body">
        <ng-content />
      </div>
    </div>
  `,
  styles: `
    /* Under a snackbar that stays the page ends one snackbar lower, so
       that its last block can be scrolled clear of it. */
    :host {
      display: block;
      width: 100%;
      padding-bottom: var(--app-snackbar-room);
    }

    .frame {
      width: 100%;
      max-width: 1240px;
      margin: 0 auto;
      display: flex;
      flex-direction: column;
      gap: var(--app-space-l);
    }

    /* Layered entrance: the header and the body fade and rise in turn.
       Under reduced motion both fade in together, without rising. */
    @media (prefers-reduced-motion: no-preference) {
      .frame > * {
        animation: aqua-motion-rise var(--app-motion-duration-medium)
          var(--app-motion-easing-standard) backwards;
      }

      .frame > .body {
        animation-delay: var(--app-motion-stagger);
      }
    }

    @media (prefers-reduced-motion: reduce) {
      .frame > * {
        animation: aqua-motion-fade-in var(--app-motion-duration-fast)
          var(--app-easing-linear) backwards;
      }
    }

    .back-row {
      margin-bottom: calc(var(--app-space-s) * -1);
    }

    .header {
      position: relative;
      display: flex;
      flex-wrap: wrap;
      align-items: flex-start;
      justify-content: space-between;
      gap: var(--app-space-m);
    }

    /* The sign of a refresh that the reader asked for: a bar in the middle
       of the gap between the header and the body, which moves nothing. */
    .refresh-bar {
      position: absolute;
      inset-inline: 0;
      top: calc(100% + var(--app-space-l) / 2 - var(--app-space-xxs));
    }

    .heading-block {
      min-width: 0;
      max-width: 100%;
      flex: 1 1 min(28rem, 100%);
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xs);
    }

    .heading-row {
      display: flex;
      align-items: center;
      gap: var(--app-space-xs);
      min-width: 0;
    }

    .heading {
      margin: 0;
      min-width: 0;
      overflow-wrap: anywhere;
      font-family: var(--app-font-display);
      font-size: var(--mat-sys-headline-medium-size);
      line-height: var(--mat-sys-headline-medium-line-height);
      font-weight: var(--mat-sys-headline-medium-weight);
      letter-spacing: var(--mat-sys-headline-medium-tracking);
      font-variation-settings: var(--app-axes-headline-m);
      color: var(--mat-sys-on-surface);
    }

    .subtitle {
      margin: 0;
      min-width: 0;
      overflow-wrap: anywhere;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      font-weight: var(--mat-sys-body-small-weight);
      color: var(--mat-sys-on-surface-variant);
    }

    .actions {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: var(--app-space-s);
      min-width: 0;
      max-width: 100%;
    }

    .actions:empty {
      display: none;
    }

    /* The body is the container the blocks of a page ask for their width:
       with the navigation rail open a page is far narrower than the window. */
    .body {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-l);
      min-width: 0;
      container-type: inline-size;
      container-name: aqua-page;
    }
  `,
})
export class PageFrameComponent {
  readonly heading = input.required<string>();
  readonly headingTip = input<DatatipModel | null>(null);
  readonly subtitle = input<string | null>(null);
  readonly reserveSubtitle = input(false);
  readonly backLink = input<string | readonly string[] | null>(null);
  readonly backQueryParams = input<Record<
    string,
    string | number | null | undefined
  > | null>(null);
  readonly backLabel = input("Back");
  readonly refreshable = input(false);
  readonly refreshing = input(false);
  readonly refreshTooltip = input("Refresh");
  readonly refresh = output<void>();

  private readonly liveAnnouncer = inject(LiveAnnouncer);
  private readonly host = inject<ElementRef<HTMLElement>>(ElementRef);
  private readonly injector = inject(Injector);
  private readonly refreshRequested = signal(false);
  private sawRefreshing = false;

  /** True while a refresh that the reader asked for reads: the page then
   *  shows its progress bar. A read that the page starts by itself has no
   *  bar here. */
  readonly refreshRunning = computed(
    () => this.refreshRequested() && this.refreshing(),
  );

  constructor() {
    // The refresh button changes nothing a screen reader can hear, so the
    // end of a refresh that the reader asked for is announced, on every
    // page in one form: "Insights refreshed". A refresh that left a block
    // of the page unread is announced with the sentence of that block.
    effect(() => {
      const refreshing = this.refreshing();
      if (!this.refreshRequested()) return;
      if (refreshing) {
        this.sawRefreshing = true;
        return;
      }
      if (!this.sawRefreshing) return;
      this.refreshRequested.set(false);
      this.sawRefreshing = false;
      afterNextRender(
        () => {
          const failed = this.readFailedBlock();
          void this.liveAnnouncer.announce(
            failed ?? this.describeRefreshed(),
            failed ? "assertive" : "polite",
          );
        },
        { injector: this.injector },
      );
    });
  }

  /** Starts a refresh. While one runs the button keeps the focus and
   *  does nothing. */
  requestRefresh(): void {
    if (this.refreshing()) return;
    this.refreshRequested.set(true);
    this.sawRefreshing = false;
    this.refresh.emit();
  }

  /**
   * Reads the sentence of the first block of the page whose read failed.
   *
   * @returns The sentence, such as "Couldn't load the insights: couldn't
   *   reach AQuA.", or null when every block of the page was read.
   */
  private readFailedBlock(): string | null {
    const summary = this.host.nativeElement.querySelector(
      'aqua-error-state [data-kind="error"] .summary',
    );
    return summary?.textContent?.trim() || null;
  }

  /**
   * Names the progress bar of a refresh after the tooltip of its button.
   *
   * @returns The name, such as "Refreshing insights" for the tooltip
   *   "Refresh insights".
   */
  describeRefreshing(): string {
    return this.refreshTooltip().replace(/^Refresh\b/, "Refreshing");
  }

  /**
   * Words the announcement of a refresh that ended, after the tooltip of
   * its button.
   *
   * @returns The sentence, such as "Insights refreshed" for the tooltip
   *   "Refresh insights", or "Refreshed" for the tooltip "Refresh".
   */
  private describeRefreshed(): string {
    const thing = this.refreshTooltip().replace(/^Refresh\s*/, "");
    if (!thing) return "Refreshed";
    return `${thing.charAt(0).toUpperCase()}${thing.slice(1)} refreshed`;
  }
}
