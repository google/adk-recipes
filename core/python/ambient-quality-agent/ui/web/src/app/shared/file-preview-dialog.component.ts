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

import { ChangeDetectionStrategy, Component, inject } from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import {
  MAT_DIALOG_DATA,
  MatDialogModule,
  MatDialogRef,
} from "@angular/material/dialog";
import { MatIconModule } from "@angular/material/icon";
import { CodeComponent } from "../design/code.component";
import { MarkdownComponent } from "../design/markdown.component";
import { downloadFileSegment } from "../lib/download-file";

export interface FilePreviewData {
  /** The name of the file: the title of the dialog. */
  readonly name: string;
  /** What an image shows, for a screen reader; the name when left out. */
  readonly alt?: string;
  readonly mimeType?: string;
  readonly imageSrc?: string | null;
  readonly textContent?: string | null;
  readonly language?: string | null;
  readonly rawFile: {
    bytes?: string;
    uri?: string;
    mimeType?: string;
    name?: string;
  };
}

/**
 * The dialog that previews a file: an image of a chat or of a recorded
 * trajectory, or a text, code or Markdown file of a chat, with the button
 * that saves it or opens it in a new tab.
 */
@Component({
  selector: "aqua-file-preview-dialog",
  imports: [
    CodeComponent,
    MarkdownComponent,
    MatButtonModule,
    MatDialogModule,
    MatIconModule,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <h2 mat-dialog-title class="title">{{ data.name }}</h2>
    <mat-dialog-content class="content">
      @if (data.imageSrc; as src) {
        <img class="preview-image" [src]="src" [alt]="data.alt ?? data.name" />
      } @else if (isEmpty) {
        <p class="fallback">This file is empty.</p>
      } @else if (data.textContent !== null && data.textContent !== undefined) {
        <!-- A Markdown text of spaces renders nothing: it is shown as its
             source. -->
        @if (data.language === "markdown" && data.textContent.trim()) {
          <aqua-markdown [markdown]="data.textContent" />
        } @else {
          <aqua-code
            [code]="data.textContent"
            [language]="data.language ?? 'text'"
            [maxLines]="400"
          />
        }
      } @else {
        <p class="fallback">
          Preview is not available for {{ data.mimeType || "this file type" }}.
          {{
            opensInTab
              ? "Use Open in new tab to see it."
              : "Use Download to open it locally."
          }}
        </p>
      }
    </mat-dialog-content>
    <mat-dialog-actions align="end">
      <!-- A file that carries its bytes is saved; a file that carries only
           an address opens in a new tab. The label says which. -->
      <button type="button" matButton="outlined" (click)="download()">
        <mat-icon
          matButtonIcon
          [svgIcon]="opensInTab ? 'open_in_new' : 'download'"
          aria-hidden="true"
        />
        <span>{{ opensInTab ? "Open in new tab" : "Download" }}</span>
      </button>
      <button type="button" matButton="filled" (click)="dialogRef.close()">
        Close
      </button>
    </mat-dialog-actions>
  `,
  styles: `
    .title {
      margin: 0;
      font-family: var(--app-font-display);
      font-size: var(--mat-sys-headline-small-size);
      font-weight: var(--mat-sys-headline-small-weight);
      line-height: var(--mat-sys-headline-small-line-height);
      font-variation-settings: var(--app-axes-headline-s);
      overflow-wrap: anywhere;
    }

    .content {
      max-height: 70vh;
    }

    .preview-image {
      display: block;
      max-width: 100%;
      max-height: 64vh;
      margin: 0 auto;
      border-radius: var(--mat-sys-corner-medium);
      object-fit: contain;
    }

    .fallback {
      margin: 0;
      color: var(--mat-sys-on-surface-variant);
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
    }
  `,
})
export class FilePreviewDialogComponent {
  readonly data = inject<FilePreviewData>(MAT_DIALOG_DATA);
  readonly dialogRef = inject(MatDialogRef<FilePreviewDialogComponent>);

  /** True for a file of no bytes, of any type: it is empty, whether or
   *  not its type has a preview. */
  readonly isEmpty =
    this.data.textContent === "" ||
    (this.data.rawFile.bytes === "" && !this.data.rawFile.uri);

  /** True for a file with an address and no bytes: `downloadFileSegment`
   *  opens it in a new tab and saves nothing. */
  readonly opensInTab = !this.data.rawFile.bytes && !!this.data.rawFile.uri;

  download(): void {
    downloadFileSegment(this.data.rawFile);
  }
}
