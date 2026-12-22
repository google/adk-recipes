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

import { DOCUMENT, NgTemplateOutlet } from "@angular/common";
import {
  ChangeDetectionStrategy,
  Component,
  computed,
  inject,
  input,
  viewChild,
} from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import { MatIconModule } from "@angular/material/icon";
import { MatMenuModule, MatMenuTrigger } from "@angular/material/menu";
import { MatTooltipModule } from "@angular/material/tooltip";
import { AgentContext } from "../data/agent-context";
import { StatusDisplayComponent } from "../design/status-display.component";
import type { AmbientVerdict, AttachedAgent } from "../lib/aqua-types";
import { deriveAmbientVerdict } from "../lib/status-display";

/**
 * The observed agent: its name, its ambient health, and a menu to switch
 * agents when several are attached.
 *
 * - `profile` layout: the identity row of the navigation rail's footer. An
 *   avatar, the name over a status line, and the avatar alone while the rail
 *   is collapsed.
 * - `bar` layout: one line for the phone's top bar.
 */
@Component({
  selector: "aqua-agent-selector",
  imports: [
    MatButtonModule,
    MatIconModule,
    MatMenuModule,
    MatTooltipModule,
    NgTemplateOutlet,
    StatusDisplayComponent,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  host: {
    "[class.layout-profile]": "layout() === 'profile'",
    "[class.is-collapsed]": "collapsed()",
    "[class.is-empty]": "!displayName()",
  },
  template: `
    @if (displayName()) {
      @if (layout() === "profile") {
        @if (agents().length >= 2) {
          <button
            type="button"
            matButton
            class="profile profile-btn"
            [class.profile-collapsed]="collapsed()"
            data-testid="agent-identity"
            [matMenuTriggerFor]="agentMenu"
            [matTooltip]="pickerTooltip()"
            [matTooltipPosition]="collapsed() ? 'right' : 'above'"
          >
            <span class="profile-inner">
              <span class="aqua-sr-only">Agent: </span>
              <ng-container [ngTemplateOutlet]="profileParts" />
              @if (healthNote(); as note) {
                <span class="aqua-sr-only">, {{ note }}</span>
              }
              <span class="aqua-sr-only">. Switch agent</span>
            </span>
          </button>
        } @else {
          <div
            class="profile"
            [class.profile-collapsed]="collapsed()"
            data-testid="agent-identity"
            [matTooltip]="pickerTooltip()"
            [matTooltipPosition]="collapsed() ? 'right' : 'above'"
          >
            <ng-container [ngTemplateOutlet]="profileParts" />
            @if (healthNote(); as note) {
              <span class="aqua-sr-only"> ({{ note }})</span>
            }
          </div>
        }
      } @else if (agents().length >= 2) {
        <button
          type="button"
          matButton
          class="picker-btn"
          data-testid="agent-freshness-badge"
          [matMenuTriggerFor]="agentMenu"
          [matTooltip]="pickerTooltip()"
          [attr.aria-label]="pickerAriaLabel()"
        >
          <span class="badge-inner">
            <span
              class="health-dot"
              data-testid="agent-health-dot"
              [attr.data-verdict]="verdict() ?? 'unknown'"
              aria-hidden="true"
            ></span>
            <span class="picker-label">
              <span class="agent-name">{{ displayName() }}</span>
              @if (shownProject()) {
                <span class="project"> {{ shownProject() }}</span>
              }
            </span>
            <mat-icon
              svgIcon="keyboard_arrow_down"
              class="caret"
              aria-hidden="true"
            />
          </span>
        </button>
      } @else {
        <!-- The tooltip gives the whole of a name the bar cuts, as in the
             three other forms of the agent row. -->
        <div
          class="picker-static"
          data-testid="agent-freshness-badge"
          [matTooltip]="pickerTooltip()"
        >
          <span
            class="health-dot"
            data-testid="agent-health-dot"
            [attr.data-verdict]="verdict() ?? 'unknown'"
            aria-hidden="true"
          ></span>
          <span class="picker-label">
            <span class="agent-name">{{ displayName() }}</span>
            <span class="aqua-sr-only"> ({{ healthSummary() }})</span>
            @if (shownProject()) {
              <span class="project"> {{ shownProject() }}</span>
            }
          </span>
        </div>
      }
    }

    <mat-menu
      #agentMenu="matMenu"
      class="aqua-agent-menu"
      [yPosition]="layout() === 'profile' ? 'above' : 'below'"
    >
      @for (agent of agents(); track agent.agent_key) {
        <button
          type="button"
          mat-menu-item
          role="menuitemradio"
          [disabled]="!!agent.error"
          disabledInteractive
          [class.entry-unreadable]="!!agent.error"
          [matTooltip]="agent.error ?? ''"
          [matTooltipDisabled]="!agent.error"
          [matTooltipPosition]="layout() === 'profile' ? 'right' : 'below'"
          [attr.aria-checked]="agent.agent_key === shownKey()"
          (click)="select(agent)"
        >
          <mat-icon
            [svgIcon]="agent.agent_key === shownKey() ? 'check' : 'smart_toy'"
            aria-hidden="true"
          />
          <span class="menu-entry">
            <span class="entry-name">
              {{ agent.agent_name || agent.agent_key }}
            </span>
            <span class="entry-meta">
              {{ agent.error ? "Cannot be read" : formatProject(agent) }}
              @if (agent.default) {
                · default
              }
            </span>
          </span>
        </button>
      }
    </mat-menu>

    <ng-template #profileParts>
      <span class="profile-leading" aria-hidden="true">
        <span class="profile-avatar">
          <mat-icon class="profile-avatar-icon" svgIcon="smart_toy" />
        </span>
      </span>
      <span class="profile-body" [class.aqua-sr-only]="collapsed()">
        <span class="profile-headline agent-name">{{ displayName() }}</span>
        @if (ambient(); as status) {
          <span class="profile-supporting">
            <span class="aqua-sr-only">, </span>
            <aqua-status-display [status]="status" />
          </span>
        }
      </span>
    </ng-template>
  `,
  styles: `
    :host {
      display: inline-flex;
      min-width: 0;
      max-width: 100%;
    }

    :host(.layout-profile) {
      display: flex;
      flex: 1 1 auto;
    }

    :host(.layout-profile.is-collapsed) {
      flex: 0 0 auto;
      max-width: none;
    }

    :host(.is-empty) {
      display: none;
    }

    /* Profile layout: the design system's navigation rail profile row. It
       is 40px high, with a 36px leading box for a 24px avatar and a
       body-medium headline over a body-small supporting line. While the
       rail is collapsed it is a 40px circle with the avatar alone. */
    .profile {
      position: relative;
      box-sizing: border-box;
      display: flex;
      align-items: center;
      width: 100%;
      min-width: 0;
      height: 40px;
      padding: 0;
      padding-inline-end: var(--app-space-xs);
      border-radius: var(--mat-sys-corner-full);
      color: var(--mat-sys-on-surface);
      text-align: start;
      overflow: hidden;
    }

    /* A column that stretches its one child lets the text truncate inside a
       Material button, whose label wrapper is otherwise as wide as its
       text. The doubled class outranks the Material button's own size and
       padding rules. The focus ring is inside the row, where the rail's
       edge cannot clip it. */
    button.profile-btn.profile-btn {
      --mat-focus-indicator-display: none;

      flex-direction: column;
      align-items: stretch;
      justify-content: center;
      letter-spacing: 0;
    }

    button.profile-btn:focus-visible {
      outline: 3px solid var(--mat-sys-on-surface);
      outline-offset: -3px;
    }

    .profile-inner {
      display: flex;
      align-items: center;
      width: 100%;
      min-width: 0;
    }

    .profile.profile-collapsed,
    button.profile-btn.profile-collapsed {
      flex: 0 0 40px;
      width: 40px;
      padding: 0;
    }

    /* As wide as the icon part of a rail row (8px, a 20px icon, 8px), so
       the avatar is centered under the icons of the rows and the name
       starts on the edge of their labels. */
    .profile-leading {
      display: flex;
      align-items: center;
      justify-content: center;
      flex-shrink: 0;
      width: var(--app-icon-button-small-size);
      height: 40px;
    }

    /* Collapsed, the row is the 40px circle around the avatar. */
    .profile-collapsed .profile-leading {
      width: 40px;
    }

    .profile-avatar {
      display: flex;
      align-items: center;
      justify-content: center;
      width: var(--app-icon-l-size);
      height: var(--app-icon-l-size);
      border-radius: var(--mat-sys-corner-full);
      background-color: var(--mat-sys-surface-dim);
      color: var(--mat-sys-on-surface-variant);
    }

    /* Two classes, to outrank the Material icon's own 24px size. */
    .profile-avatar > .profile-avatar-icon {
      width: var(--app-icon-s-size);
      height: var(--app-icon-s-size);
    }

    .profile-body {
      display: flex;
      flex-direction: column;
      align-items: flex-start;
      flex: 1 1 auto;
      min-width: 0;
      overflow: hidden;
    }

    .profile-headline {
      width: 100%;
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
      font-weight: var(--mat-sys-body-medium-weight);
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    .profile-supporting {
      display: flex;
      align-items: center;
      width: 100%;
      min-width: 0;
      overflow: hidden;
    }

    /* The picker is the design system's picker button: a 36px transparent
       pill with 12px inline padding, an 8px gap, a body-medium label, a
       secondary qualifier and a chevron. It is as wide as its text and
       never wider than the place it is in. */
    button.picker-btn {
      display: inline-flex;
      flex-direction: column;
      align-items: stretch;
      justify-content: center;
      max-width: 100%;
      min-width: 0;
    }

    .badge-inner {
      display: flex;
      align-items: center;
      gap: var(--app-space-s);
      width: 100%;
      min-width: 0;
      overflow: hidden;
    }

    .picker-static {
      display: inline-flex;
      box-sizing: border-box;
      align-items: center;
      gap: var(--app-space-s);
      min-width: 0;
      max-width: 100%;
      overflow: hidden;
      height: var(--app-button-height-small);
      padding: 0 var(--app-space-m);
      color: var(--mat-sys-on-surface);
    }

    .health-dot {
      width: var(--app-space-s);
      height: var(--app-space-s);
      border-radius: var(--mat-sys-corner-full);
      background-color: var(--mat-sys-on-surface-variant);
      flex-shrink: 0;
    }

    .health-dot[data-verdict="watching"] {
      background-color: var(--app-positive);
    }

    .health-dot[data-verdict="overdue"],
    .health-dot[data-verdict="never"],
    .health-dot[data-verdict="disabled"] {
      background-color: var(--app-warning);
    }

    .health-dot[data-verdict="failing"] {
      background-color: var(--mat-sys-error);
    }

    /* Positioned so the visually hidden health text after a long name is
       clipped with the label and cannot widen the page. */
    .picker-label {
      position: relative;
      flex: 1 1 auto;
      min-width: 0;
      /* The text font: the top bar around it sets the display font. */
      font-family: var(--app-font-sans);
      font-variation-settings: var(--app-axes-body-m);
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
      font-weight: var(--mat-sys-body-medium-weight);
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    .project {
      color: var(--mat-sys-on-surface-variant);
    }

    /* A 24px glyph in a 20px slot, as the picker button's chevron. */
    .caret {
      width: var(--app-icon-l-size);
      height: var(--app-icon-l-size);
      margin: calc((var(--app-icon-m-size) - var(--app-icon-l-size)) / 2);
      flex-shrink: 0;
    }

    /* A long name or project breaks inside the row, as a long option of a
       select does: the menu is where the whole name is read. */
    .menu-entry {
      display: flex;
      flex-direction: column;
      min-width: 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      white-space: normal;
      overflow-wrap: anywhere;
    }

    .entry-name {
      color: var(--mat-sys-on-surface);
    }

    .entry-meta {
      color: var(--mat-sys-on-surface-variant);
    }

    /* An agent that cannot be read: the name and the icon have the ink of
       a disabled control, and the line that says why stays readable. */
    .entry-unreadable .entry-name,
    .entry-unreadable mat-icon {
      color: var(--app-state-disabled-label);
    }

    /* Forced colors have one ink for what cannot act. */
    @media (forced-colors: active) {
      .entry-unreadable .entry-name,
      .entry-unreadable mat-icon {
        color: GrayText;
      }
    }

    /* Phone top bar: the name gives way to the controls beside it. */
    @media (max-width: 599px) {
      .project {
        display: none;
      }

      button.picker-btn,
      .picker-static {
        max-width: min(156px, 38vw);
      }

      .badge-inner {
        max-width: min(132px, calc(38vw - 24px));
      }
    }
  `,
})
export class AgentSelectorComponent {
  private readonly agentContext = inject(AgentContext);
  private readonly document = inject(DOCUMENT);
  private readonly menuTrigger = viewChild(MatMenuTrigger);

  readonly layout = input<"bar" | "profile">("bar");
  readonly collapsed = input(false);
  readonly fallbackName = input<string>("");
  readonly verdict = input<AmbientVerdict | undefined>(undefined);
  readonly healthReason = input<string | undefined>(undefined);

  readonly agents = this.agentContext.agents;
  readonly shownKey = this.agentContext.shownKey;

  readonly shownAgent = computed(() =>
    this.agents().find((a) => a.agent_key === this.shownKey()),
  );

  readonly displayName = computed(
    () =>
      this.shownAgent()?.agent_name ||
      this.shownKey() ||
      this.fallbackName() ||
      "",
  );

  readonly shownProject = computed(() => this.shownAgent()?.project_id ?? null);

  // The status line of the profile layout. Null until the health is known.
  readonly ambient = computed(() => {
    const verdict = this.verdict();
    return verdict ? deriveAmbientVerdict(verdict) : null;
  });

  /** The monitoring status in words: its reason, else the status word the
   *  profile shows, else that there is none. */
  readonly healthSummary = computed(() => {
    const reason = this.healthReason()?.trim();
    if (reason) return reason;
    return this.ambient()?.label ?? "Monitoring status unavailable";
  });

  /** What the profile row adds for a screen reader after its visible
   *  status: the reason, or that there is no status. Null when the status
   *  word says it all. */
  readonly healthNote = computed(() => {
    const reason = this.healthReason()?.trim();
    if (reason) return reason;
    return this.ambient() ? null : "Monitoring status unavailable";
  });

  readonly pickerTooltip = computed(() => {
    const name = this.displayName();
    const health = this.healthSummary();
    return name ? `${name}: ${health}` : health;
  });

  // After the word "Agent" the name holds the text the picker shows (agent,
  // then project), so speech input can address the control by what is on
  // screen.
  readonly pickerAriaLabel = computed(() => {
    const summary = this.healthSummary().replace(/\.+$/, "");
    const project = this.shownProject();
    const shown = project
      ? `${this.displayName()} ${project}`
      : this.displayName();
    return `Agent: ${shown}, ${summary}. Switch agent`;
  });

  formatProject(agent: AttachedAgent): string {
    return agent.project_id ?? "AQuA's project";
  }

  async select(agent: AttachedAgent): Promise<void> {
    if (agent.error || agent.agent_key === this.shownKey()) return;
    await this.agentContext.selectAgent(agent.agent_key);
    // A dialog that asks first (unsaved changes) returns the focus to the
    // entry of the menu, which is gone by then: the row gets it, as after a
    // switch without a dialog.
    if (this.document.activeElement === this.document.body) {
      this.menuTrigger()?.focus();
    }
  }
}
