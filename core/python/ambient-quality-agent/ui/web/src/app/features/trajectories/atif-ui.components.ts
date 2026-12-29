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
  input,
  signal,
} from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import { MatIconModule } from "@angular/material/icon";
import { MatTooltipModule } from "@angular/material/tooltip";
import { formatAquaNumber } from "../../lib/formatters";
import type {
  AtifError,
  AtifMarker,
  AtifPart,
} from "../../lib/trajectory/atifTypes";
import { formatBytes, formatSentenceCase } from "../../lib/utils";
import {
  AtifStateService,
  type ResolvedAttachment,
} from "./atif-state.service";

/** Most characters of one text block rendered before asking. */
const TEXT_RENDER_LIMIT = 20_000;

/** Most characters of a short inline value (name, id, path, reason) rendered before asking. */
const SHORT_TEXT_LIMIT = 200;

/** Image media types served inline by the same-origin attachment route. */
const INLINE_IMAGE_TYPES = new Set([
  "image/png",
  "image/jpeg",
  "image/gif",
  "image/webp",
]);

const PART_NOUNS: Readonly<Record<string, string>> = {
  image: "image",
  audio: "audio",
};

const REASON_WORDS: Readonly<Record<string, string>> = {
  not_recorded: "not recorded",
  read_error: "could not be read",
  invalid_content: "invalid content",
  path_traversal: "outside the folder AQuA may read",
  too_large: "over the size limit",
  unsupported_type: "of a type AQuA does not store",
  unsupported_version:
    "from a newer version of the trajectory format, not read",
  out_of_scope: "outside what AQuA reads",
};

/** What a marker says is missing, in words, by its path in the trajectory
 *  file. A path without an entry is printed as it is. */
const PATH_WORDS: Readonly<Record<string, string>> = {
  "agent.tool_definitions": "Tool definitions",
  "agent.version": "Agent version",
  system_prompt: "System prompt",
  "steps[].timestamp": "Times of the steps",
  "steps[].model_name": "Model names of the steps",
  "steps[].reasoning_content": "Reasoning of the steps",
  "steps[].metrics": "Usage of the steps",
  "steps[].message": "Messages of the steps",
  tool_errors: "Failed calls",
  final_metrics: "Usage of the trajectory",
  continued_trajectory: "The trajectory this one continues",
  result: "Response",
  trajectory: "Sub-agent",
  message: "Message",
  content: "Response",
  reasoning_content: "Reasoning",
  metrics: "Usage",
  timestamp: "Time",
  model_name: "Model name",
};

/**
 * Names what a marker says is missing: the words of a known path, or the
 * numbered part of a message or of a response.
 *
 * @param path - The path of the marker, relative to what holds it.
 * @returns The words, or null for a path this page has no words for.
 */
function describeMarkerPath(path: string): string | null {
  const known = PATH_WORDS[path];
  if (known) return known;
  const part = /^(?:extra\.aqua\.)?(message|content)\[(\d+)\]$/.exec(path);
  if (!part) return null;
  const whole = part[1] === "message" ? "Message" : "Response";
  return `${whole}, part ${formatAquaNumber(Number(part[2]) + 1)}`;
}

/** Returns `value` as an absolute http(s) URL string, or null otherwise. */
export function readHttpUrl(value: string | null | undefined): string | null {
  if (!value) return null;
  try {
    const url = new URL(value);
    return url.protocol === "http:" || url.protocol === "https:"
      ? url.href
      : null;
  } catch {
    return null;
  }
}

function describeMarkerReason(marker: AtifMarker): string {
  // A reason this page has no words for is printed as words, not as a key.
  const reason =
    REASON_WORDS[marker.reason] ?? marker.reason.replace(/_+/g, " ");
  const detail = marker.detail ? ` (${marker.detail})` : "";
  return `${reason}${detail}`;
}

export function formatAtifJson(value: unknown): string {
  if (value === undefined || value === null) return "";
  return typeof value === "string" ? value : JSON.stringify(value, null, 2);
}

function readBaseMediaType(mediaType: string | null | undefined): string {
  return (mediaType ?? "").split(";", 1)[0]?.trim().toLowerCase() ?? "";
}

function clipInline(text: string): string {
  return text.length > SHORT_TEXT_LIMIT
    ? `${text.slice(0, SHORT_TEXT_LIMIT)}…`
    : text;
}

/**
 * Short untrusted text clipped at `SHORT_TEXT_LIMIT` with an inline expand button.
 */
@Component({
  selector: "aqua-atif-clipped-text",
  imports: [MatButtonModule],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `<span class="clipped" [class.aqua-mono]="mono()">{{ shown() }}@if (isCut()) { <button type="button" matButton="text" class="show-all-btn" (click)="whole.set(true)">Show all {{ formattedLength() }} characters</button>}</span>`,
  styles: `
    .clipped {
      overflow-wrap: anywhere;
    }

    .show-all-btn {
      vertical-align: baseline;
    }
  `,
})
export class AtifClippedTextComponent {
  readonly text = input.required<string>();
  readonly mono = input(false);
  readonly whole = signal(false);

  readonly isCut = computed(
    () => !this.whole() && this.text().length > SHORT_TEXT_LIMIT,
  );
  readonly shown = computed(() =>
    this.isCut() ? `${this.text().slice(0, SHORT_TEXT_LIMIT)}…` : this.text(),
  );
  readonly formattedLength = computed(() =>
    formatAquaNumber(this.text().length),
  );
}

/**
 * Long untrusted text clipped at `TEXT_RENDER_LIMIT` with an expand button.
 */
@Component({
  selector: "aqua-atif-long-text",
  imports: [MatButtonModule],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div class="long-wrap">
      <p
        class="long-p"
        [class.aqua-mono]="mono()"
        [class.muted]="muted()"
      >{{ shown() }}</p>
      @if (isCut()) {
        <button
          type="button"
          matButton="text"
          class="show-all-btn"
          (click)="whole.set(true)"
        >
          Show all {{ formattedLength() }} characters
        </button>
      }
    </div>
  `,
  styles: `
    .long-wrap {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xs);
    }

    .long-p {
      margin: 0;
      white-space: pre-wrap;
      overflow-wrap: anywhere;
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
      color: var(--mat-sys-on-surface);
    }

    .long-p.aqua-mono {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
    }

    .long-p.muted {
      color: var(--mat-sys-on-surface-variant);
    }

    .show-all-btn {
      align-self: flex-start;
    }
  `,
})
export class AtifLongTextComponent {
  readonly text = input.required<string>();
  readonly mono = input(false);
  readonly muted = input(false);
  readonly whole = signal(false);

  readonly isCut = computed(
    () => !this.whole() && this.text().length > TEXT_RENDER_LIMIT,
  );
  readonly shown = computed(() =>
    this.isCut() ? this.text().slice(0, TEXT_RENDER_LIMIT) : this.text(),
  );
  readonly formattedLength = computed(() =>
    formatAquaNumber(this.text().length),
  );
}

/**
 * Renders `extra.aqua.missing` markers in human-readable warning badges.
 */
@Component({
  selector: "aqua-atif-marker-badges",
  imports: [AtifClippedTextComponent, MatIconModule, MatTooltipModule],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    @if (markers().length > 0) {
      <ul class="marker-list" aria-label="Missing data">
        @for (marker of markers(); track $index) {
          <li class="marker-item">
            <span class="marker-badge" data-testid="marker-badge">
              <mat-icon
                svgIcon="warning"
                class="badge-icon"
                aria-hidden="true"
              />
              <!-- What is missing in words; the path in the trajectory file
                   is the tooltip. A path without words is printed. -->
              <span class="marker-text">@if (describePath(marker.path); as words) {<span tabindex="0" [matTooltip]="marker.path">{{ words }}</span>} @else {<aqua-atif-clipped-text [text]="marker.path" [mono]="true" />}: <aqua-atif-clipped-text [text]="describeMarker(marker)" /></span>
            </span>
          </li>
        }
      </ul>
    }
  `,
  styles: `
    .marker-list {
      display: flex;
      flex-wrap: wrap;
      gap: var(--app-space-xs);
      margin: 0;
      padding: 0;
      list-style: none;
    }

    .marker-item {
      max-width: 100%;
    }

    /* A warning badge: small type on a 12px-cornered tint. Long text wraps. */
    .marker-badge {
      display: inline-flex;
      align-items: flex-start;
      gap: var(--app-space-xs);
      max-width: 100%;
      padding: 2px 6px;
      border-radius: var(--mat-sys-corner-medium);
      background-color: var(--app-badge-yellow);
      color: var(--app-badge-on-yellow);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      font-weight: 500;
    }

    @media (forced-colors: active) {
      .marker-badge {
        border: var(--app-border-width) solid CanvasText;
      }
    }

    .badge-icon {
      width: var(--app-icon-s-size);
      height: var(--app-icon-s-size);
      flex-shrink: 0;
    }

    .marker-text {
      min-width: 0;
      overflow-wrap: anywhere;
    }
  `,
})
export class AtifMarkerBadgesComponent {
  readonly markers = input.required<readonly AtifMarker[]>();

  describeMarker(marker: AtifMarker): string {
    return describeMarkerReason(marker);
  }

  describePath(path: string): string | null {
    return describeMarkerPath(path);
  }
}

/**
 * Renders `extra.aqua.error` on a trajectory, step, or tool result.
 */
@Component({
  selector: "aqua-atif-failed-badge",
  imports: [AtifClippedTextComponent, MatIconModule],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <span class="failed-badge" data-testid="failed-badge">
      <mat-icon svgIcon="error" class="badge-icon" aria-hidden="true" />
      <span class="failed-text">{{ what() }} failed@if (reason(); as r) {: <aqua-atif-clipped-text [text]="r" />}</span>
    </span>
  `,
  styles: `
    /* An error badge: small type on a 12px-cornered tint. Long text wraps. */
    .failed-badge {
      display: inline-flex;
      align-items: flex-start;
      gap: var(--app-space-xs);
      max-width: 100%;
      padding: 2px 6px;
      border-radius: var(--mat-sys-corner-medium);
      background-color: var(--app-badge-red);
      color: var(--app-badge-on-red);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      font-weight: 500;
    }

    @media (forced-colors: active) {
      .failed-badge {
        border: var(--app-border-width) solid CanvasText;
      }
    }

    .badge-icon {
      width: var(--app-icon-s-size);
      height: var(--app-icon-s-size);
      flex-shrink: 0;
    }

    .failed-text {
      min-width: 0;
      overflow-wrap: anywhere;
    }
  `,
})
export class AtifFailedBadgeComponent {
  readonly error = input.required<AtifError>();
  readonly what = input.required<string>();

  readonly reason = computed(() =>
    [this.error().type, this.error().message].filter(Boolean).join(": "),
  );
}

/**
 * Renders the parts of a message or of a tool response of a trajectory file.
 *
 * SECURITY: External `http(s)` image URLs NEVER render as `<img>`; they render
 * exclusively as external `<a>` links with `rel="noopener noreferrer"` and
 * `referrerpolicy="no-referrer"`. Only manifest-verified same-origin
 * attachments render inline as `<img>`.
 */
@Component({
  selector: "aqua-atif-parts",
  imports: [
    AtifClippedTextComponent,
    AtifLongTextComponent,
    AtifMarkerBadgesComponent,
    MatButtonModule,
    MatIconModule,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    @if (parts().length > 0) {
      <div class="parts-list">
        @for (part of parts(); track $index) {
          @if (part.kind === "text") {
            @if (part.text || part.markers.length > 0) {
              <div
                class="part-block"
                [attr.data-testid]="'text-part-' + part.name"
              >
                @if (part.text) {
                  <aqua-atif-long-text [text]="part.text" [mono]="mono()" />
                }
                <aqua-atif-marker-badges [markers]="part.markers" />
              </div>
            }
          } @else if (part.kind === "media") {
            @let media = describeMedia(part);
            <div class="part-block" data-testid="media-part">
              @if (media.inlineImage && media.attachment) {
                <button
                  type="button"
                  matButton="text"
                  class="image-trigger"
                  [attr.aria-label]="'Preview ' + media.alt"
                  (click)="
                    openLightbox(
                      media.attachment.url,
                      media.sentenceAlt,
                      media.fileName
                    )
                  "
                >
                  <img
                    [src]="media.attachment.url"
                    [alt]="media.sentenceAlt"
                    loading="lazy"
                    decoding="async"
                    class="stored-img"
                  />
                </button>
              } @else if (media.attachment) {
                <a
                  [href]="media.attachment.url"
                  download
                  class="media-link aqua-link"
                >
                  <mat-icon
                    svgIcon="download"
                    class="link-icon"
                    aria-hidden="true"
                  />
                  <span>Download {{ media.description }}</span>
                </a>
              } @else if (media.httpUrl) {
                <a
                  [href]="media.httpUrl"
                  target="_blank"
                  rel="noopener noreferrer"
                  referrerpolicy="no-referrer"
                  class="media-link aqua-link"
                >
                  <mat-icon
                    svgIcon="open_in_new"
                    class="link-icon"
                    aria-hidden="true"
                  />
                  <span class="link-prefix"
                    >{{ media.sentenceDescription }} at</span
                  >
                  <span class="aqua-mono link-url">{{
                    media.clippedUrl
                  }}</span>
                </a>
              } @else {
                <p class="unstored-text">
                  {{ media.sentenceDescription }}, not stored@if (part.path) {: <aqua-atif-clipped-text [text]="part.path" [mono]="true" />}
                </p>
              }
              <aqua-atif-marker-badges [markers]="part.markers" />
            </div>
          } @else {
            <div class="part-block">
              <p class="unstored-text">
                A part of type
                <aqua-atif-clipped-text
                  [text]="part.partType || '(none)'"
                  [mono]="true"
                />
                that this view does not read:
              </p>
              @if (formatJson(part.raw); as rawText) {
                <div class="json-box">
                  <aqua-atif-long-text [text]="rawText" [mono]="true" />
                </div>
              }
              <aqua-atif-marker-badges [markers]="part.markers" />
            </div>
          }
        }
      </div>
    }
  `,
  styles: `
    .parts-list {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-s);
    }

    .part-block {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xs);
    }

    .image-trigger {
      width: fit-content;
      height: auto;
      padding: var(--app-space-xs);
      border-radius: var(--mat-sys-corner-medium);
    }

    .stored-img {
      display: block;
      max-height: 200px;
      max-width: 100%;
      border-radius: var(--mat-sys-corner-small);
      border: var(--app-border-width) solid var(--mat-sys-outline-variant);
      object-fit: contain;
    }

    .media-link {
      display: inline-flex;
      align-items: center;
      flex-wrap: wrap;
      gap: var(--app-space-xs);
      width: fit-content;
      max-width: 100%;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
    }

    .link-icon {
      width: var(--app-icon-s-size);
      height: var(--app-icon-s-size);
      flex-shrink: 0;
    }

    .link-prefix {
      flex-shrink: 0;
    }

    .link-url {
      overflow-wrap: anywhere;
    }

    .unstored-text {
      margin: 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
      overflow-wrap: anywhere;
    }

    .json-box {
      padding: var(--app-space-s) var(--app-space-m);
      border-radius: var(--mat-sys-corner-small);
      background-color: var(--mat-sys-surface-dim);
    }

    @media (forced-colors: active) {
      .json-box {
        border: var(--app-border-width) solid CanvasText;
      }
    }
  `,
})
export class AtifPartsComponent {
  private readonly state = inject(AtifStateService);

  readonly parts = input.required<readonly AtifPart[]>();
  readonly mono = input(false);

  describeMedia(part: Extract<AtifPart, { kind: "media" }>): {
    attachment: ResolvedAttachment | null;
    inlineImage: boolean;
    alt: string;
    sentenceAlt: string;
    /** The last part of the path of the file: the title of its preview. */
    fileName: string;
    description: string;
    sentenceDescription: string;
    httpUrl: string | null;
    clippedUrl: string;
  } {
    const attachment = this.state.resolveAttachment(part.location);
    const noun = PART_NOUNS[part.partType] ?? "file";
    const kind = [
      part.mediaType && clipInline(part.mediaType),
      attachment && formatBytes(attachment.entry.size_bytes),
    ]
      .filter(Boolean)
      .join(", ");
    const description = `${noun}${kind ? ` (${kind})` : ""}`;
    const httpUrl = readHttpUrl(part.path);
    const inlineImage = Boolean(
      attachment &&
        part.partType === "image" &&
        INLINE_IMAGE_TYPES.has(readBaseMediaType(attachment.entry.media_type)),
    );
    const alt = `${noun} from the trajectory${part.path ? `: ${clipInline(part.path)}` : ""}`;
    return {
      attachment,
      inlineImage,
      alt,
      sentenceAlt: formatSentenceCase(alt),
      fileName:
        clipInline(part.path?.split(/[?#]/, 1)[0]?.split("/").at(-1) ?? "") ||
        formatSentenceCase(noun),
      description,
      sentenceDescription: formatSentenceCase(description),
      httpUrl,
      clippedUrl: httpUrl ? clipInline(httpUrl) : "",
    };
  }

  openLightbox(src: string, alt: string, name: string): void {
    this.state.openLightbox(src, alt, name);
  }

  formatJson(value: unknown): string {
    return formatAtifJson(value);
  }
}
