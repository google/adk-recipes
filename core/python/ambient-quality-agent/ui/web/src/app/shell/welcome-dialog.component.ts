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
  inject,
} from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import { MatDialogModule, MatDialogRef } from "@angular/material/dialog";
import { MatIconModule } from "@angular/material/icon";
import { RouterLink } from "@angular/router";
import { AgentContext } from "../data/agent-context";

interface WelcomePillar {
  readonly icon: string;
  readonly heading: string;
  readonly description: string;
  readonly route: string;
  readonly hideInViewer?: boolean;
}

const PILLARS: readonly WelcomePillar[] = [
  {
    icon: "home",
    heading: "Overview",
    description:
      "See the pass rate, the open insights and whether monitoring works.",
    route: "/",
  },
  {
    icon: "lightbulb",
    heading: "Insights",
    description: "Read each insight, its diagnosis and its proposed fix.",
    route: "/insights",
  },
  {
    icon: "science",
    heading: "Investigations",
    description:
      "Open an investigation to read its trajectories, tool calls and steps.",
    route: "/investigations",
  },
  {
    icon: "chat",
    heading: "Chat",
    description: "Ask AQuA about an insight, or diagnose it in chat.",
    route: "/c",
    hideInViewer: true,
  },
  {
    icon: "settings",
    heading: "Configuration",
    description: "Set the goal, the schedule and the telemetry source.",
    route: "/config",
    hideInViewer: true,
  },
];

@Component({
  selector: "aqua-welcome-dialog",
  imports: [MatButtonModule, MatDialogModule, MatIconModule, RouterLink],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <h2 mat-dialog-title class="heading">Welcome to AQuA</h2>

    <mat-dialog-content class="content">
      <p class="subtitle">
        AQuA runs automatic investigations of your agent. Each one samples
        recorded trajectories, evaluates them and groups what failed into
        insights. A diagnosis in chat finds the root cause of an insight and
        proposes a fix.
      </p>

      <div class="grid">
        @for (pillar of visiblePillars(); track pillar.heading) {
          <a
            matButton="tonal"
            class="pillar-card"
            [routerLink]="pillar.route"
            [queryParams]="queryParams()"
            (click)="close()"
          >
            <span class="pillar-inner">
              <span class="pillar-icon-wrap">
                <mat-icon [svgIcon]="pillar.icon" aria-hidden="true" />
              </span>
              <span class="pillar-copy">
                <span class="pillar-heading">{{ pillar.heading }}</span>
                <span class="pillar-desc">{{ pillar.description }}</span>
              </span>
            </span>
          </a>
        }
      </div>

      <!-- A phone has no keyboard shortcut: its search is an entry of the
           menu of the top bar. -->
      <p class="shortcut-hint shortcut-hint-keys">
        Press <kbd class="shortcut-key aqua-mono">Ctrl+K</kbd> anywhere to jump
        to insights, investigations or pages.
      </p>
      <p class="shortcut-hint shortcut-hint-menu">
        Open Search from the menu to jump to insights, investigations or pages.
      </p>
    </mat-dialog-content>

    <mat-dialog-actions align="end">
      <button type="button" matButton="filled" mat-dialog-close>Got it</button>
    </mat-dialog-actions>
  `,
  styles: `
    .heading {
      margin: 0;
      font-family: var(--app-font-display);
      font-size: var(--mat-sys-headline-small-size);
      line-height: var(--mat-sys-headline-small-line-height);
      font-weight: var(--mat-sys-headline-small-weight);
      font-variation-settings: var(--app-axes-headline-s);
    }

    .content {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-s);
    }

    .subtitle {
      margin: 0;
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
    }

    .grid {
      display: grid;
      grid-template-columns: repeat(auto-fit, minmax(220px, 1fr));
      gap: var(--app-space-m);
    }

    /* The last card of an odd count takes the whole row, so no cell of the
       grid stays empty beside it. */
    .grid > :last-child:nth-child(odd) {
      grid-column: 1 / -1;
    }

    /* Each pillar is the design system's filled card in its row layout: 16px
       radius and padding, a 12px gap, a framed 36px leading icon, and a title
       stacked directly on its description. */
    a.pillar-card {
      align-items: flex-start;
      /* The content starts at the padding also in a card wider than it. */
      justify-content: flex-start;
      height: auto;
      padding: var(--app-space-l);
      border-radius: var(--mat-sys-corner-large);
      text-align: left;
      white-space: normal;
    }

    .pillar-inner {
      display: flex;
      align-items: flex-start;
      gap: var(--app-space-m);
      width: 100%;
    }

    .pillar-icon-wrap {
      display: inline-grid;
      place-items: center;
      width: var(--app-icon-button-small-size);
      height: var(--app-icon-button-small-size);
      border-radius: var(--mat-sys-corner-small);
      background-color: var(--mat-sys-surface-bright);
      color: var(--mat-sys-on-surface);
      flex-shrink: 0;
    }

    .pillar-copy {
      display: flex;
      flex-direction: column;
      min-width: 0;
    }

    .pillar-heading {
      font-size: var(--mat-sys-title-small-size);
      line-height: var(--mat-sys-title-small-line-height);
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface);
    }

    /* In the on-surface ink, as the label of every tonal button: muted
       text is under its contrast minimum on the hover layer of the card. */
    .pillar-desc {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface);
    }

    .shortcut-hint {
      margin: 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    .shortcut-hint-menu {
      display: none;
    }

    @media (max-width: 599px) {
      .shortcut-hint-keys {
        display: none;
      }

      .shortcut-hint-menu {
        display: block;
      }
    }

    /* No block padding: the key is as high as its line, so it does not
       reach under the last line of the dialog. */
    .shortcut-key {
      padding: 0 var(--app-space-xs);
      border-radius: var(--mat-sys-corner-extra-small);
      background-color: var(--mat-sys-surface-dim);
      color: var(--mat-sys-on-surface);
    }
  `,
})
export class WelcomeDialogComponent {
  private readonly dialogRef = inject(MatDialogRef<WelcomeDialogComponent>);
  private readonly agentContext = inject(AgentContext);

  readonly visiblePillars = computed<readonly WelcomePillar[]>(() =>
    this.agentContext.viewerMode()
      ? PILLARS.filter((p) => !p.hideInViewer)
      : PILLARS,
  );

  readonly queryParams = computed(() => this.agentContext.agentQueryParams());

  close(): void {
    this.dialogRef.close();
  }
}
