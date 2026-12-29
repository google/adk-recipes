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

import { TestBed } from "@angular/core/testing";
import { provideRouter } from "@angular/router";
import { describe, expect, it } from "vitest";
import type { InvestigationCounters } from "../lib/aqua-types";
import { computeTrajectoryCounts } from "../lib/trajectory-counts";
import { provideAquaIcons } from "../shared/icon-registry";
import { buildPipelineFlow } from "./pipeline-flow";
import {
  buildPipelineModel,
  PipelineFunnelComponent,
} from "./pipeline-funnel.component";

const SAMPLE_COUNTERS: Partial<InvestigationCounters> = {
  trajectories_scanned: 1000,
  trajectories_ingested: 450,
  trajectories_ingested_partial: 30,
  trajectories_ingested_failed: 20,
  trajectories_unread: 5,
  trajectories_evaluated: 480,
  trajectories_eval_passed: 400,
  trajectories_eval_failed: 65,
  trajectories_eval_errored: 15,
  insights_created: 3,
  insights_recurring: 12,
};

function readText(el: Element | null): string {
  return (el?.textContent ?? "").replace(/\s+/g, " ").trim();
}

describe("PipelineFunnelComponent", () => {
  it("derives four stages on the base of all trajectories, with each part in the tone of its status, and leaves out a part that is zero", () => {
    const model = buildPipelineModel(SAMPLE_COUNTERS);
    expect(model.hasData).toBe(true);
    expect(model.stages.map((s) => [s.key, s.total, s.share])).toEqual([
      ["trajectories", "1,000", null],
      // The sample holds the 5 trajectories left unread, as in the flow, and
      // every share names its base.
      ["sampled", "505", "51% of all trajectories"],
      // Evaluated counts verdicts only, as the readout and the tables do.
      ["evaluated", "465", "47% of all trajectories"],
      // The insights first seen in the period: each is new once. The 12
      // recurring occurrences count an insight in every investigation.
      ["insights", "3", null],
    ]);
    expect(model.stages.at(-1)?.label).toBe("New insights");
    expect(model.stages.map((s) => s.legend)).toEqual([
      [],
      [
        { label: "Completely ingested 450", tone: "first" },
        { label: "Partially ingested 30", tone: "partial" },
        { label: "Ingestion failed 20", tone: "failed" },
        { label: "Left unread 5", tone: "failed" },
      ],
      [
        { label: "Passed 400", tone: "positive" },
        { label: "Failed 65", tone: "failed" },
        // No verdict, so no mark on the bar and no swatch.
        { label: "Lost 40", tone: undefined },
        { label: "Evaluation errors 15", tone: undefined },
      ],
      [{ label: "Recurring occurrences 12", tone: undefined }],
    ]);
    // Lost is the sample without the evaluated trajectories, 505 - 465: the
    // 15 errors, the 20 failed ingestions and the 5 unread. Its share is
    // of the sample, and says so.
    expect(model.readout).toEqual([
      {
        label: "Evaluated",
        value: "47% of 1,000 trajectories · lost 7.9% of the sample",
      },
    ]);
    // One formula in every place: the flow, the readout and the table view
    // print the count of `computeTrajectoryCounts`.
    const counts = computeTrajectoryCounts(SAMPLE_COUNTERS);
    expect(counts.lostTotal).toBe(40);
    expect(model.tableRows.find((row) => row.part === "Lost")?.count).toBe(
      "40",
    );
    expect(buildPipelineFlow(SAMPLE_COUNTERS, 544)?.summary).toContain(
      "505 sampled, 465 evaluated",
    );
    expect(buildPipelineFlow(SAMPLE_COUNTERS, 544)?.summary).toContain(
      "40 lost",
    );
    // An investigation that ended part-way: 100 sampled trajectories have
    // no verdict and no counter of a cause. They are lost in every place.
    const partWay = buildPipelineModel({
      trajectories_scanned: 1000,
      trajectories_ingested: 500,
      trajectories_eval_passed: 400,
    });
    expect(partWay.tableRows.find((row) => row.part === "Lost")?.count).toBe(
      "100",
    );
    expect(partWay.readout[0]?.value).toBe(
      "40% of 1,000 trajectories · lost 20% of the sample",
    );
    // The table view has the rows the heading card of the pipeline names.
    expect(model.tableRows.map((row) => row.part)).toEqual(
      expect.arrayContaining([
        "All trajectories",
        "Sampled",
        "Evaluated",
        "Lost",
      ]),
    );

    const clean = buildPipelineModel({
      trajectories_scanned: 10,
      trajectories_ingested: 10,
      trajectories_eval_passed: 10,
      insights_recurring: 2,
    });
    expect(clean.stages.map((s) => s.legend.map((item) => item.label))).toEqual(
      [
        [],
        ["Completely ingested 10"],
        ["Passed 10"],
        ["Recurring occurrences 2"],
      ],
    );

    // The pipeline of one investigation ends in its verdicts: its insights
    // stand in a table of their own.
    const single = buildPipelineModel(SAMPLE_COUNTERS, false);
    expect(single.stages.map((s) => s.key)).toEqual([
      "trajectories",
      "sampled",
      "evaluated",
    ]);
    expect(single.tableRows.map((row) => row.part)).not.toContain(
      "New insights",
    );
  });

  it("draws the stages with the shared chart parts and has a table view", () => {
    TestBed.configureTestingModule({ providers: [provideAquaIcons()] });
    const fixture = TestBed.createComponent(PipelineFunnelComponent);
    fixture.componentRef.setInput("counters", SAMPLE_COUNTERS);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;

    expect(readText(el.querySelector(".aqua-chart-readout"))).toBe(
      "Evaluated 47% of 1,000 trajectories · lost 7.9% of the sample",
    );
    expect([...el.querySelectorAll(".stage-head")].map(readText)).toEqual([
      "All trajectories 1,000",
      "Sampled 51% of all trajectories 505",
      "Evaluated 47% of all trajectories 465",
      "New insights 3",
    ]);
    // Three bars; a part with a verdict has the tone of its status, and
    // insights have no bar.
    const tracks = [...el.querySelectorAll(".aqua-chart-track")];
    expect(tracks.length).toBe(3);
    expect(
      tracks.map((track) =>
        [...track.querySelectorAll(".part")].map((part) =>
          part.className.replace("part aqua-chart-mark", "").replace("-", ""),
        ),
      ),
    ).toEqual([
      [""],
      ["", "partial", "failed", "failed"],
      ["positive", "failed"],
    ]);
    expect(
      [...el.querySelectorAll(".aqua-chart-legend")].map(readText),
    ).toEqual([
      "Completely ingested 450 Partially ingested 30 Ingestion failed 20 Left unread 5",
      "Passed 400 Failed 65 Lost 40 Evaluation errors 15",
      "Recurring occurrences 12",
    ]);
    // Entries without a mark have no swatch.
    expect(el.querySelectorAll(".aqua-chart-swatch").length).toBe(6);

    el.querySelector<HTMLButtonElement>(".aqua-chart-toggle")?.click();
    fixture.detectChanges();
    expect(el.querySelector(".stages")).toBeNull();
    expect(
      [...el.querySelectorAll("tbody tr")].map((row) =>
        [...row.querySelectorAll("td")].map(readText).join(" "),
      ),
    ).toEqual([
      "All trajectories 1,000 100%",
      "Sampled 505 51%",
      "Completely ingested 450 45%",
      "Partially ingested 30 3.0%",
      "Ingestion failed 20 2.0%",
      "Left unread 5 0.5%",
      "Evaluated 465 47%",
      "Passed 400 40%",
      "Failed 65 6.5%",
      "Lost 40 4.0%",
      "Evaluation errors 15 1.5%",
      "New insights 3 —",
      "Recurring occurrences 12 —",
    ]);

    // Every column sorts; a row without a share stands last in both
    // directions, and a third click returns to the order of the pipeline.
    const readParts = () =>
      [...el.querySelectorAll("tbody tr td:first-child")].map(readText);
    const headers = el.querySelectorAll<HTMLElement>(
      "th .mat-sort-header-container",
    );
    expect(headers.length).toBe(3);
    headers[2]?.click();
    fixture.detectChanges();
    expect(readParts()).toEqual([
      "All trajectories",
      "Sampled",
      "Evaluated",
      "Completely ingested",
      "Passed",
      "Failed",
      "Lost",
      "Partially ingested",
      "Ingestion failed",
      "Evaluation errors",
      "Left unread",
      "New insights",
      "Recurring occurrences",
    ]);
    headers[2]?.click();
    fixture.detectChanges();
    expect(readParts().slice(0, 3)).toEqual([
      "Left unread",
      "Evaluation errors",
      "Ingestion failed",
    ]);
    expect(readParts().slice(-2)).toEqual([
      "New insights",
      "Recurring occurrences",
    ]);
    headers[2]?.click();
    fixture.detectChanges();
    expect(readParts()[0]).toBe("All trajectories");
    expect(readParts()[5]).toBe("Left unread");
    headers[0]?.click();
    fixture.detectChanges();
    expect(readParts().slice(0, 2)).toEqual([
      "All trajectories",
      "Completely ingested",
    ]);
  });

  it("prints the count of an entry as a link where the page gives it a destination", () => {
    TestBed.configureTestingModule({
      providers: [provideAquaIcons(), provideRouter([])],
    });
    const fixture = TestBed.createComponent(PipelineFunnelComponent);
    fixture.componentRef.setInput("counters", SAMPLE_COUNTERS);
    fixture.componentRef.setInput("entryLinks", {
      evaluated: { routerLink: [], fragment: "metrics", opens: "Metrics" },
      insights: { routerLink: ["/insights"], opens: "Insights" },
    });
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;

    const links = [...el.querySelectorAll<HTMLAnchorElement>("a.aqua-link")];
    // The accessible name says the entry, its count and what opens.
    expect(links.map((link) => link.getAttribute("aria-label"))).toEqual([
      expect.stringMatching(/^Evaluated .+: Metrics$/),
      expect.stringMatching(/^New insights .+: Insights$/),
    ]);
    expect(links[0]?.getAttribute("href")).toBe("/#metrics");
    expect(links[1]?.getAttribute("href")).toBe("/insights");
    // An entry without a destination stays text.
    const heads = [...el.querySelectorAll(".stage-head")];
    expect(heads[0]?.querySelector("a")).toBeNull();
  });

  it("has the toggle on the last line without a readout, and one sentence without trajectories", () => {
    TestBed.configureTestingModule({ providers: [provideAquaIcons()] });
    const fixture = TestBed.createComponent(PipelineFunnelComponent);
    fixture.componentRef.setInput("counters", SAMPLE_COUNTERS);
    fixture.componentRef.setInput("showReadout", false);
    fixture.componentRef.setInput("showInsights", false);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;

    // The cards of the table speak of one window and of trajectories only.
    expect(fixture.componentInstance.tableHeaderTips().count.summary).toBe(
      "The trajectories in the category.",
    );
    expect(el.querySelector(".aqua-chart-readout")).toBeNull();
    expect([...el.querySelectorAll(".stage-head")].map(readText)).toEqual([
      "All trajectories 1,000",
      "Sampled 51% of all trajectories 505",
      "Evaluated 47% of all trajectories 465",
    ]);
    // The legend of the last bar stands once, on the line of the toggle.
    const lastLine = el.querySelector(".aqua-chart-legend-row");
    expect(
      readText(lastLine?.querySelector(".aqua-chart-legend") ?? null),
    ).toBe("Passed 400 Failed 65 Lost 40 Evaluation errors 15");
    expect(lastLine?.querySelector(".aqua-chart-toggle")).not.toBeNull();
    expect(
      [...el.querySelectorAll(".aqua-chart-legend")].map(readText),
    ).toEqual([
      "Completely ingested 450 Partially ingested 30 Ingestion failed 20 Left unread 5",
      "Passed 400 Failed 65 Lost 40 Evaluation errors 15",
    ]);

    fixture.componentRef.setInput("counters", {});
    fixture.detectChanges();
    expect(readText(el)).toBe("No trajectories in this period.");

    fixture.componentRef.setInput("counters", SAMPLE_COUNTERS);
    fixture.componentRef.setInput("emptyText", "No scheduled runs yet.");
    fixture.detectChanges();
    expect(readText(el)).toBe("No scheduled runs yet.");
  });
});
