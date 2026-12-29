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

import { APP_BASE_HREF } from "@angular/common";
import { provideHttpClient, withFetch } from "@angular/common/http";
import {
  type ApplicationConfig,
  provideZonelessChangeDetection,
} from "@angular/core";
import { MAT_RIPPLE_GLOBAL_OPTIONS } from "@angular/material/core";
import {
  MAT_DIALOG_DEFAULT_OPTIONS,
  MatDialogConfig,
} from "@angular/material/dialog";
import {
  provideRouter,
  RouteReuseStrategy,
  withComponentInputBinding,
  withInMemoryScrolling,
  withRouterConfig,
} from "@angular/router";
import { APP_ROUTES } from "./app.routes";
import { AgentRouteReuseStrategy } from "./data/agent-route-reuse.strategy";
import { provideAquaIcons } from "./shared/icon-registry";
import { provideReducedMotionFades } from "./shared/motion-media-matcher";

export const appConfig: ApplicationConfig = {
  providers: [
    provideZonelessChangeDetection(),
    provideHttpClient(withFetch()),
    provideRouter(
      APP_ROUTES,
      withComponentInputBinding(),
      withRouterConfig({ canceledNavigationResolution: "computed" }),
      withInMemoryScrolling({
        scrollPositionRestoration: "enabled",
        anchorScrolling: "enabled",
      }),
    ),
    { provide: APP_BASE_HREF, useValue: "/" },
    { provide: RouteReuseStrategy, useClass: AgentRouteReuseStrategy },
    provideAquaIcons(),
    // No control has a ripple: a pressed control shows a flat state layer
    // (ui/web/DESIGN.md Section 4, buttons).
    { provide: MAT_RIPPLE_GLOBAL_OPTIONS, useValue: { disabled: true } },
    // Under reduced motion the stylesheet stops movement and keeps fades, so
    // Material's own animation switch stays on.
    provideReducedMotionFades(),
    // Dialog timing of the design system's overlay motion: the medium duration
    // in, the fast duration out. Material waits on these values, so they are
    // set here and not in CSS (the curves and scale are in _motion.scss).
    {
      provide: MAT_DIALOG_DEFAULT_OPTIONS,
      useValue: {
        ...new MatDialogConfig(),
        enterAnimationDuration: "400ms",
        exitAnimationDuration: "200ms",
      },
    },
  ],
};
