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
  type ElementRef,
  input,
  output,
  viewChild,
} from "@angular/core";
import {
  type FormControl,
  type FormGroup,
  ReactiveFormsModule,
} from "@angular/forms";
import { MatExpansionModule } from "@angular/material/expansion";
import { MatFormFieldModule } from "@angular/material/form-field";
import { MatInputModule } from "@angular/material/input";

export interface TelemetryFormControls {
  dataset: FormControl<string>;
  table: FormControl<string>;
  payloadBucket: FormControl<string>;
}

/** The id of the form: the buttons of the card submit it from outside. */
export const TELEMETRY_FORM_ID = "aqua-telemetry-edit-form";

/**
 * Reactive form for editing the BigQuery telemetry dataset, table, and
 * optional payload bucket.
 */
@Component({
  selector: "aqua-telemetry-table-form",
  imports: [
    MatExpansionModule,
    MatFormFieldModule,
    MatInputModule,
    ReactiveFormsModule,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <form
      [id]="formId"
      class="edit-form"
      [formGroup]="form()"
      (ngSubmit)="submitted.emit()"
    >
      <div class="field-grid">
        <mat-form-field appearance="outline" subscriptSizing="dynamic">
          <mat-label>Dataset</mat-label>
          <input
            #datasetInput
            matInput
            formControlName="dataset"
            class="aqua-mono"
            spellcheck="false"
            autocomplete="off"
            [readonly]="readonly()"
          />
          @if (form().controls.dataset.hasError("required")) {
            <mat-error>Dataset is required.</mat-error>
          }
        </mat-form-field>

        <mat-form-field appearance="outline" subscriptSizing="dynamic">
          <mat-label>Table</mat-label>
          <input
            matInput
            formControlName="table"
            class="aqua-mono"
            spellcheck="false"
            autocomplete="off"
            [readonly]="readonly()"
          />
          @if (form().controls.table.hasError("required")) {
            <mat-error>Table is required.</mat-error>
          }
        </mat-form-field>
      </div>

      <p class="form-note">
        Must be in <span class="aqua-mono">{{ project() }}</span>, the agent's
        project; checking detects the location and the telemetry format.
      </p>

      @if (showPayloadBucket()) {
        <mat-expansion-panel class="optional-panel">
          <mat-expansion-panel-header>
            <mat-panel-title
              >Message content bucket (optional)</mat-panel-title
            >
          </mat-expansion-panel-header>
          <div class="optional-body">
            <mat-form-field
              appearance="outline"
              subscriptSizing="dynamic"
              class="full-width"
            >
              <mat-label>Message content bucket</mat-label>
              <input
                matInput
                aria-label="Message content bucket"
                formControlName="payloadBucket"
                class="aqua-mono"
                spellcheck="false"
                autocomplete="off"
                [readonly]="readonly()"
              />
              <mat-hint>
                The bucket that holds the content of the agent's messages.
                Enter it to check access before trajectories exist, or leave it
                empty to keep the stored bucket.
              </mat-hint>
            </mat-form-field>
          </div>
        </mat-expansion-panel>
      }
    </form>
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }

    .edit-form {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-m);
    }

    .field-grid {
      display: grid;
      grid-template-columns: repeat(2, minmax(0, 1fr));
      gap: var(--app-space-m);
    }

    @media (max-width: 639px) {
      .field-grid {
        grid-template-columns: minmax(0, 1fr);
      }
    }

    /* Help text of the fields over it: it starts where their text and
       their hints start. */
    .form-note {
      margin: 0;
      padding-inline: var(--app-space-xl);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
      overflow-wrap: anywhere;
    }

    .optional-body {
      padding-top: var(--app-space-s);
    }

    .full-width {
      width: 100%;
    }
  `,
})
export class TelemetryTableFormComponent {
  readonly form = input.required<FormGroup<TelemetryFormControls>>();
  protected readonly formId = TELEMETRY_FORM_ID;
  readonly project = input("");
  readonly showPayloadBucket = input(false);
  readonly readonly = input(false);

  readonly submitted = output<void>();

  private readonly datasetInput =
    viewChild<ElementRef<HTMLInputElement>>("datasetInput");

  focusFirstField(): void {
    const el = this.datasetInput()?.nativeElement;
    el?.scrollIntoView?.({ block: "center" });
    el?.focus();
  }
}
