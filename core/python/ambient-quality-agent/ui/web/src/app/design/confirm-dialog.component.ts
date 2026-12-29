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
  Injectable,
  inject,
  signal,
} from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import {
  MAT_DIALOG_DATA,
  MatDialog,
  MatDialogModule,
  MatDialogRef,
} from "@angular/material/dialog";
import { MatIconModule } from "@angular/material/icon";
import { MatProgressSpinnerModule } from "@angular/material/progress-spinner";
import { firstValueFrom } from "rxjs";
import { formatActionFailure } from "../lib/failure";

export interface ConfirmDialogData {
  readonly heading: string;
  readonly message: string;
  readonly confirmLabel?: string;
  readonly busyLabel?: string;
  readonly cancelLabel?: string;
  readonly destructive?: boolean;
  /**
   * Optional async action executed while the dialog stays open and
   * non-dismissible (`disableClose = true` while pending). If it rejects, the
   * error message is shown inline and the user can retry or cancel.
   */
  readonly onConfirm?: () => Promise<void>;
  /** What `onConfirm` attempts, as "Couldn't <verb> the <thing>": the
   *  lead-in of the line that says it failed. */
  readonly failureLeadIn?: string;
}

/**
 * Shared confirmation dialog styled by the Material dialog theme (`28px`
 * radius, `surface-bright`, `level1`) with an optional WCAG-AA destructive
 * variant and non-dismissible async action support.
 */
@Component({
  selector: "aqua-confirm-dialog",
  imports: [
    MatButtonModule,
    MatDialogModule,
    MatIconModule,
    MatProgressSpinnerModule,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <h2 mat-dialog-title class="heading">{{ data.heading }}</h2>
    <mat-dialog-content class="message">
      <p>{{ data.message }}</p>
      @if (errorMessage(); as err) {
        <p role="alert" class="error-note">
          <span class="aqua-icon-slot" aria-hidden="true">
            <mat-icon class="error-icon" svgIcon="error" aria-hidden="true" />
          </span>
          <span>{{ err }}</span>
        </p>
      }
    </mat-dialog-content>
    <mat-dialog-actions align="end" class="actions">
      <!-- While the action runs both buttons keep their look and the
           focus; they do nothing until it ends. -->
      <button
        type="button"
        matButton="text"
        [aria-disabled]="busy()"
        (click)="cancel()"
      >
        {{ data.cancelLabel || "Cancel" }}
      </button>
      <button
        type="button"
        matButton="filled"
        [class.destructive-btn]="!!data.destructive"
        [attr.data-destructive]="data.destructive ? 'true' : null"
        [aria-disabled]="busy()"
        (click)="confirm()"
      >
        @if (busy()) {
          <mat-spinner
            matButtonIcon
            class="aqua-button-spinner"
            diameter="16"
            strokeWidth="2"
            aria-hidden="true"
          />
        }
        {{
          busy()
            ? data.busyLabel || "Working…"
            : data.confirmLabel || "Confirm"
        }}
      </button>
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

    .message p {
      margin: 0;
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
    }

    /* The failed action, 8px below the message: an alert block, as the block
       of a failed read, with the error status text and its icon on the
       first line. */
    .message .error-note {
      display: flex;
      align-items: flex-start;
      gap: var(--app-space-s);
      margin-top: var(--app-space-s);
      padding: var(--app-space-m) var(--app-space-l);
      border-radius: var(--mat-sys-corner-large);
      background-color: var(--mat-sys-error-container);
      color: var(--app-status-error-text);
    }

    /* Forced colors remove the fill that marks the block: an edge does. */
    @media (forced-colors: active) {
      .message .error-note {
        border: var(--app-border-width) solid CanvasText;
      }
    }

    .error-icon {
      width: var(--app-icon-s-size);
      height: var(--app-icon-s-size);
      color: var(--mat-sys-error);
    }

    /* The dark error fill is light: its label is the dark surface there,
       as white would not reach 4.5:1 on it. */
    .destructive-btn {
      --mat-button-filled-container-color: var(--mat-sys-error);
      --mat-button-filled-label-text-color: light-dark(
        var(--mat-sys-on-error),
        var(--mat-sys-surface)
      );
    }
  `,
})
export class ConfirmDialogComponent {
  readonly data = inject<ConfirmDialogData>(MAT_DIALOG_DATA);
  private readonly dialogRef = inject(
    MatDialogRef<ConfirmDialogComponent, boolean>,
  );

  readonly busy = signal(false);
  readonly errorMessage = signal<string | null>(null);

  cancel(): void {
    if (this.busy()) return;
    this.dialogRef.close(false);
  }

  async confirm(): Promise<void> {
    if (this.busy()) return;
    if (!this.data.onConfirm) {
      this.dialogRef.close(true);
      return;
    }
    this.busy.set(true);
    this.errorMessage.set(null);
    this.dialogRef.disableClose = true;
    try {
      await this.data.onConfirm();
      this.dialogRef.close(true);
    } catch (err: unknown) {
      this.errorMessage.set(
        formatActionFailure(
          this.data.failureLeadIn ?? "Couldn't finish the action",
          err,
        ),
      );
    } finally {
      this.busy.set(false);
      this.dialogRef.disableClose = false;
    }
  }
}

/** Service wrapper opening `ConfirmDialogComponent` and resolving to a boolean. */
@Injectable({ providedIn: "root" })
export class ConfirmDialogService {
  private readonly dialog = inject(MatDialog);

  async confirm(data: ConfirmDialogData): Promise<boolean> {
    const ref = this.dialog.open<
      ConfirmDialogComponent,
      ConfirmDialogData,
      boolean
    >(ConfirmDialogComponent, {
      data,
      maxWidth: "460px",
      width: "min(460px, 92vw)",
    });
    return Boolean(await firstValueFrom(ref.afterClosed()));
  }
}
