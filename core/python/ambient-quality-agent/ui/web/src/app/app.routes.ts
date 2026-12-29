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

import { inject, isDevMode } from "@angular/core";
import {
  type CanActivateFn,
  type CanDeactivateFn,
  Router,
  type Routes,
  type UrlMatchResult,
  UrlSegment,
} from "@angular/router";
import { ConfirmDialogService } from "./design/confirm-dialog.component";
import { parseAgentSearch } from "./lib/aqua-types";
import { joinList } from "./lib/cron";
import { isViewerMode } from "./lib/viewer-mode";
import { AppShellComponent } from "./shell/app-shell.component";

export interface ConfigDeactivateTarget {
  hasUnsavedChanges?: () => boolean;
  unsavedSectionNames?: () => readonly string[];
  focusFirstDirtySection?: () => void;
}

const nonViewerGuard: CanActivateFn = () => {
  if (!isViewerMode()) return true;
  return inject(Router).createUrlTree(["/"]);
};

export const unsavedConfigGuard: CanDeactivateFn<
  ConfigDeactivateTarget
> = async (component, currentRoute, _currentState, nextState) => {
  if (!component?.hasUnsavedChanges?.()) return true;
  const router = inject(Router);
  const confirmDialog = inject(ConfirmDialogService);

  const nextTree = nextState?.url ? router.parseUrl(nextState.url) : null;
  const nextPath =
    nextTree?.root.children["primary"]?.segments.map((s) => s.path).join("/") ??
    "";
  const currentAgent = parseAgentSearch(currentRoute.queryParams);
  const nextAgent = nextTree
    ? parseAgentSearch(nextTree.queryParams)
    : undefined;

  if (nextPath === "config" && currentAgent === nextAgent) {
    return true;
  }

  const switchingAgent = nextPath === "config" && currentAgent !== nextAgent;
  const dirtyNames = component.unsavedSectionNames?.() ?? [];
  const scopeLabel =
    dirtyNames.length > 0
      ? `unsaved changes in ${joinList(dirtyNames)}`
      : "unsaved configuration changes";
  const message = switchingAgent
    ? `You have ${scopeLabel}. Switching agents now will discard them.`
    : `You have ${scopeLabel}. Leaving this page now will discard them.`;

  const confirmed = await confirmDialog.confirm({
    heading: "Discard unsaved changes?",
    message,
    confirmLabel: switchingAgent ? "Switch agent" : "Leave page",
    cancelLabel: "Stay",
    destructive: true,
  });
  if (!confirmed) {
    component.focusFirstDirtySection?.();
  }
  return confirmed;
};

const devGalleryGuard: CanActivateFn = () => {
  if (isViewerMode()) return inject(Router).createUrlTree(["/"]);
  if (isDevMode()) return true;
  const host = typeof window !== "undefined" ? window.location.hostname : "";
  if (host === "127.0.0.1" || host === "localhost") return true;
  return inject(Router).createUrlTree(["/"]);
};

/** Matches `/investigations/:investigationId/trajectories/:trajectoryId`,
 *  supporting both percent-encoded single-segment IDs and multi-segment IDs
 *  containing slashes while rejecting `.` and `..` path traversal segments. */
export function matchTrajectoryRoute(
  segments: UrlSegment[],
): UrlMatchResult | null {
  if (
    segments.length < 4 ||
    segments[0]?.path !== "investigations" ||
    segments[2]?.path !== "trajectories"
  ) {
    return null;
  }
  const investigationSegment = segments[1];
  const rest = segments.slice(3);
  if (
    !investigationSegment ||
    rest.some((s) => !s.path || s.path === "." || s.path === "..")
  ) {
    return null;
  }
  // Angular Router already percent-decodes each `UrlSegment.path`, so join
  // segments verbatim without double-decoding `%` sequences.
  const trajectoryPath = rest.map((s) => s.path).join("/");
  return {
    consumed: segments,
    posParams: {
      investigationId: investigationSegment,
      trajectoryId: new UrlSegment(trajectoryPath, {}),
    },
  };
}

export const APP_ROUTES: Routes = [
  {
    path: "",
    component: AppShellComponent,
    children: [
      {
        path: "",
        pathMatch: "full",
        title: "Overview · AQuA",
        data: { agentScoped: true },
        loadComponent: () =>
          import("./features/home/home.page").then((m) => m.HomePageComponent),
      },
      {
        path: "insights",
        title: "Insights · AQuA",
        data: { agentScoped: true },
        loadComponent: () =>
          import("./features/insights/insights.page").then(
            (m) => m.InsightsPageComponent,
          ),
      },
      {
        path: "insights/:insightId",
        title: "Insight · AQuA",
        data: { agentScoped: true },
        loadComponent: () =>
          import("./features/insights/insights.page").then(
            (m) => m.InsightsPageComponent,
          ),
      },
      {
        path: "investigations",
        title: "Investigations · AQuA",
        data: { agentScoped: true },
        loadComponent: () =>
          import("./features/investigations/investigations.page").then(
            (m) => m.InvestigationsPageComponent,
          ),
      },
      {
        path: "investigations/:investigationId",
        title: "Investigation · AQuA",
        data: { agentScoped: true },
        loadComponent: () =>
          import("./features/investigations/investigations.page").then(
            (m) => m.InvestigationsPageComponent,
          ),
      },
      {
        matcher: matchTrajectoryRoute,
        title: "Trajectory · AQuA",
        data: { agentScoped: true },
        loadComponent: () =>
          import("./features/trajectories/trajectory.page").then(
            (m) => m.TrajectoryPageComponent,
          ),
      },
      {
        path: "config",
        title: "Configuration · AQuA",
        canActivate: [nonViewerGuard],
        canDeactivate: [unsavedConfigGuard],
        runGuardsAndResolvers: "paramsOrQueryParamsChange",
        data: { agentScoped: true },
        loadComponent: () =>
          import("./features/config/config.page").then(
            (m) => m.ConfigPageComponent,
          ),
      },
      {
        path: "c",
        title: "Chat · AQuA",
        canActivate: [nonViewerGuard],
        data: { agentScoped: true },
        loadComponent: () =>
          import("./features/chat/chat.page").then((m) => m.ChatPageComponent),
      },
      {
        path: "c/:contextId",
        title: "Chat · AQuA",
        canActivate: [nonViewerGuard],
        data: { agentScoped: true },
        loadComponent: () =>
          import("./features/chat/chat.page").then((m) => m.ChatPageComponent),
      },
      {
        path: "dev/gallery",
        title: "Design gallery · AQuA",
        canActivate: [devGalleryGuard],
        loadComponent: () =>
          import("./design/design-gallery.page").then(
            (m) => m.DesignGalleryPageComponent,
          ),
      },
      {
        path: "**",
        title: "Page not found · AQuA",
        loadComponent: () =>
          import("./shell/not-found.page").then((m) => m.NotFoundPageComponent),
      },
    ],
  },
];
