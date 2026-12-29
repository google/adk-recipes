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

import assert from "node:assert/strict";
import { describe, it } from "node:test";
import { METRICS, scanFileContent } from "./check-design.mjs";

const CLEAN_COMPONENT = `
import { Component } from "@angular/core";
@Component({
  selector: "aqua-clean",
  template: \`
    <section class="sheet">
      <table mat-table [dataSource]="rows"></table>
      <mat-checkbox>Only failures</mat-checkbox>
      <mat-expansion-panel></mat-expansion-panel>
      <button type="button" matButton="filled" matTooltip="Run">Run</button>
      <button type="button" mat-icon-button aria-label="Close">X</button>
    </section>
  \`,
  styles: \`
    .sheet {
      background: var(--mat-sys-surface-bright);
      color: var(--mat-sys-on-surface);
      font-size: var(--mat-sys-body-medium-size);
      border-radius: var(--mat-sys-corner-extra-large);
      box-shadow: var(--mat-sys-level1);
    }
  \`,
})
export class CleanComponent {}
`;

const DIRTY_COMPONENT = `
import { Component } from "@angular/core";
@Component({
  selector: "aqua-dirty",
  template: \`
    <div title="Native hint">
      <table class="legacy-table"><tr><td>1</td></tr></table>
      <details><summary>More</summary></details>
      <input type="checkbox" [checked]="ok" />
      <button type="button" class="plain-btn" (click)="go()">Go</button>
      <button type="button" mat-stroked-button [attr.title]="tip">Keep</button>
    </div>
  \`,
  styles: \`
    .legacy-table {
      color: #1f2937;
      background: rgba(15, 23, 42, 0.08);
      font-size: 13px;
      border-radius: 12px;
      box-shadow: 0 2px 6px rgba(0, 0, 0, 0.2);
      text-transform: uppercase;
      padding: 8px !important;
      border-color: var(--aqua-hairline);
    }
    ::ng-deep .mat-mdc-card {
      border-radius: 16px;
    }
  \`,
})
export class DirtyComponent {}
`;

const DIRTY_SCSS = `
/* Commented #ffffff should be ignored */
.panel {
  background: var(--aqua-surface-elevated);
  color: #0b57d0;
  font-size: 0.875rem;
  border-radius: 10px;
  box-shadow: inset 0 0 0 1px var(--aqua-hairline);
  text-transform: uppercase !important;
}
.mdc-button {
  margin: 0;
}
`;

describe("check-design scanner", () => {
  it("reports zero counts for a contract-compliant Angular component", () => {
    const counts = scanFileContent(
      "src/app/clean.component.ts",
      CLEAN_COMPONENT,
    );
    for (const metric of METRICS) {
      assert.equal(counts[metric], 0, `expected ${metric} to be 0`);
    }
  });

  it("counts every design violation category in a legacy Angular component", () => {
    const counts = scanFileContent(
      "src/app/dirty.component.ts",
      DIRTY_COMPONENT,
    );
    assert.equal(counts.colorLiterals, 3); // #1f2937, rgba(15,...), rgba(0,...)
    assert.equal(counts.fontSizes, 1);
    assert.equal(counts.radii, 2);
    assert.equal(counts.shadows, 1);
    assert.equal(counts.important, 1);
    assert.equal(counts.materialInternals, 2); // ::ng-deep and .mat-mdc-card
    assert.equal(counts.legacyAquaTokens, 1);
    assert.equal(counts.nativeTables, 1);
    assert.equal(counts.nativeDetails, 1);
    assert.equal(counts.nativeCheckboxes, 1);
    assert.equal(counts.titleAttributes, 2);
    assert.equal(counts.nonMaterialButtons, 1);
    assert.equal(counts.uppercaseLabels, 1);
  });

  it("scans standalone SCSS files while ignoring CSS comments", () => {
    const counts = scanFileContent("src/styles.scss", DIRTY_SCSS);
    assert.equal(counts.colorLiterals, 1);
    assert.equal(counts.fontSizes, 1);
    assert.equal(counts.radii, 1);
    assert.equal(counts.shadows, 1);
    assert.equal(counts.important, 1);
    assert.equal(counts.materialInternals, 1);
    assert.equal(counts.legacyAquaTokens, 2);
    assert.equal(counts.uppercaseLabels, 1);
  });
});
