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

import { Component, signal } from "@angular/core";
import { TestBed } from "@angular/core/testing";
import { provideRouter } from "@angular/router";
import { describe, expect, it } from "vitest";
import type { DailyShareTotal } from "../../lib/aqua-types";
import type { InsightDayPoint } from "../../lib/comparison-windows";
import { provideAquaIcons } from "../../shared/icon-registry";
import {
  buildDeploymentEffects,
  type DeploymentChartDay,
  type DeploymentEffectRow,
} from "./deployment-effect";
import { DeploymentEffectsComponent } from "./deployment-effects.component";

/** Ten days of December, each with 1,000 trajectories in its windows. */
const DAYS = Array.from(
  { length: 10 },
  (_, index) => `2026-12-${String(index + 1).padStart(2, "0")}`,
);

function buildTotals(without: readonly string[] = []): DailyShareTotal[] {
  return DAYS.filter((day) => !without.includes(day)).map((day) => ({
    day,
    investigations: 1,
    share_investigations: 1,
    trajectories_scanned: 1000,
  }));
}

function buildChartDays(
  deployments: Record<string, readonly string[]>,
): DeploymentChartDay[] {
  return DAYS.map((day) => ({
    key: day,
    deployments: (deployments[day] ?? []).map((revision, index) => ({
      deployed_at: `${day}T1${index}:00:00Z`,
      revision,
    })),
  }));
}

function buildPoints(estimates: Record<string, number>): InsightDayPoint[] {
  return Object.entries(estimates).map(([day, estimated]) => ({
    day,
    trajectory_count: Math.round(estimated / 10),
    estimated_trajectory_count: estimated,
  }));
}

describe("The share of an insight before and after a deployment", () => {
  it("compares the days on each side of a deployment day, which counts on neither", () => {
    // 50 of 1,000 a day until the deployment of Dec 5, 10 a day after it.
    const rows = buildDeploymentEffects(
      buildChartDays({ "2026-12-05": ["16"] }),
      buildTotals(),
      buildPoints({
        "2026-12-01": 50,
        "2026-12-02": 50,
        "2026-12-03": 50,
        "2026-12-04": 50,
        // The day of the deployment has trajectories of both revisions.
        "2026-12-05": 900,
        "2026-12-06": 10,
        "2026-12-07": 10,
        "2026-12-08": 10,
        "2026-12-09": 10,
        "2026-12-10": 10,
      }),
    );

    expect(rows).toHaveLength(1);
    expect(rows[0]).toMatchObject({
      day: "2026-12-05",
      dayLabel: "Dec 5",
      deployments: "revision 16 (10:00 AM UTC)",
      before: {
        share: 0.05,
        text: "5.0%",
        range: "Dec 1–4",
        measured: "4 days with evaluated trajectories",
      },
      after: {
        share: 0.01,
        text: "1.0%",
        range: "Dec 6–10",
        measured: "5 days with evaluated trajectories",
      },
      points: -4,
      changeText: "4.0 pts",
    });
    // A share that drops is the good direction.
    expect(rows[0]?.status).toMatchObject({
      presentation: "positive",
      icon: "arrow_downward",
      detail: "Was 5.0% in Dec 1–4",
    });
  });

  it("ends a side at the next deployment, newest row first, and leaves a side without a result empty", () => {
    const rows = buildDeploymentEffects(
      buildChartDays({
        "2026-12-01": ["15"],
        "2026-12-04": ["16"],
        "2026-12-08": ["17", "18"],
      }),
      // Dec 9 and 10 have no result yet.
      buildTotals(["2026-12-09", "2026-12-10"]),
      buildPoints({
        "2026-12-02": 20,
        "2026-12-03": 20,
        "2026-12-05": 20,
        "2026-12-06": 22,
        "2026-12-07": 21,
      }),
    );

    expect(
      rows.map((row) => [
        row.day,
        row.before.range && `${row.before.range} · ${row.before.measured}`,
        row.after.range && `${row.after.range} · ${row.after.measured}`,
        row.changeText,
      ]),
    ).toEqual([
      [
        "2026-12-08",
        "Dec 5–7 · 3 days with evaluated trajectories",
        "Dec 9–10 · no evaluated trajectories",
        "—",
      ],
      [
        "2026-12-04",
        "Dec 2–3 · 2 days with evaluated trajectories",
        "Dec 5–7 · 3 days with evaluated trajectories",
        "Steady",
      ],
      // The first day of the chart has no day before it.
      ["2026-12-01", null, "Dec 2–3 · 2 days with evaluated trajectories", "—"],
    ]);
    expect(rows[0]?.deployments).toBe(
      "revision 18 (11:00 AM UTC), revision 17 (10:00 AM UTC)",
    );
    expect(rows[1]?.status).toBeNull();
    expect(rows[1]?.points).toBe(0.1);
  });

  it("has no row for a chart without a deployment", () => {
    expect(
      buildDeploymentEffects(buildChartDays({}), buildTotals(), []),
    ).toEqual([]);
  });
});

@Component({
  imports: [DeploymentEffectsComponent],
  template: `<aqua-deployment-effects [rows]="rows()" />`,
})
class HostComponent {
  readonly rows = signal<readonly DeploymentEffectRow[]>([]);
}

describe("DeploymentEffectsComponent", () => {
  it("prints each deployment with the share on both sides and the change as a status", () => {
    TestBed.configureTestingModule({
      providers: [provideRouter([]), provideAquaIcons()],
    });
    const fixture = TestBed.createComponent(HostComponent);
    fixture.componentInstance.rows.set(
      buildDeploymentEffects(
        buildChartDays({ "2026-12-03": ["15"], "2026-12-06": ["16"] }),
        buildTotals(),
        buildPoints({
          "2026-12-01": 30,
          "2026-12-02": 30,
          "2026-12-04": 60,
          "2026-12-05": 60,
          "2026-12-07": 5,
          "2026-12-08": 5,
          "2026-12-09": 5,
          "2026-12-10": 5,
        }),
      ),
    );
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    const readRows = () =>
      [...el.querySelectorAll("tbody tr")].map((row) =>
        [...row.querySelectorAll("td")].map((cell) =>
          [...cell.children]
            .map((part) => part.textContent?.replace(/\s+/g, " ").trim() ?? "")
            .filter(Boolean)
            .join(" | "),
        ),
      );

    expect(
      [...el.querySelectorAll("th")].map((th) => th.textContent?.trim()),
    ).toEqual([
      "Deployment",
      "Before deployment",
      "After deployment",
      "Change",
    ]);
    expect(readRows()).toEqual([
      [
        "Dec 6 | revision 16 (10:00 AM UTC)",
        "6.0% | Dec 4–5 · 2 days with evaluated trajectories",
        "0.5% | Dec 7–10 · 4 days with evaluated trajectories",
        "5.5 pts",
      ],
      [
        "Dec 3 | revision 15 (10:00 AM UTC)",
        "3.0% | Dec 1–2 · 2 days with evaluated trajectories",
        "6.0% | Dec 4–5 · 2 days with evaluated trajectories",
        "3.0 pts",
      ],
    ]);
    // The direction is in the icon and the color of the status.
    expect(
      [...el.querySelectorAll("td aqua-status-display mat-icon")].map((icon) =>
        icon.getAttribute("data-mat-icon-name"),
      ),
    ).toEqual(["arrow_downward", "arrow_upward"]);

    // The largest drop first.
    fixture.debugElement.children[0]?.componentInstance.onSortChange({
      active: "change",
      direction: "asc",
    });
    fixture.detectChanges();
    expect(readRows().map((row) => row[3])).toEqual(["5.5 pts", "3.0 pts"]);
    fixture.debugElement.children[0]?.componentInstance.onSortChange({
      active: "change",
      direction: "desc",
    });
    fixture.detectChanges();
    expect(readRows().map((row) => row[3])).toEqual(["3.0 pts", "5.5 pts"]);
  });
});
