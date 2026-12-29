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

import { Injectable } from "@angular/core";
import {
  type ActivatedRouteSnapshot,
  BaseRouteReuseStrategy,
} from "@angular/router";
import { parseAgentSearch } from "../lib/aqua-types";

/**
 * Recreates child feature routes whenever `?agent=` changes while keeping
 * `AppShell` mounted without flickering.
 *
 * Feature child routes opt in via `data: { agentScoped: true }`. Any draft
 * goal, filter state, or active chat belongs to the agent it started on, so
 * switching agents tears down and remounts only the child feature component.
 */
@Injectable()
export class AgentRouteReuseStrategy extends BaseRouteReuseStrategy {
  override shouldReuseRoute(
    future: ActivatedRouteSnapshot,
    curr: ActivatedRouteSnapshot,
  ): boolean {
    if (future.routeConfig !== curr.routeConfig) {
      return false;
    }
    if (future.data["agentScoped"] === true) {
      return (
        parseAgentSearch(future.queryParams) ===
        parseAgentSearch(curr.queryParams)
      );
    }
    return true;
  }
}
