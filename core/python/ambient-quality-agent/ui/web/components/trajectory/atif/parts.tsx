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

// Everything here renders text from an untrusted document. It goes into the
// page as React text, never as HTML or markdown (markdown would load the
// images it names), and the only links are http(s) URLs, which open on click,
// and the dashboard's own attachment route.

import { Download, ExternalLink } from "lucide-react";
import { useImageLightbox } from "@/components/chat/image-lightbox";
import { prettyJson } from "@/components/conversation/conversation-view";
import type { AtifPart } from "@/lib/trajectory/atifTypes";
import { link, mono, textStyle } from "@/lib/typography";
import { cn, formatBytes, formatSentenceCase } from "@/lib/utils";
import { useAttachment } from "./attachments";
import { MarkerBadges } from "./badges";
import { ClippedText, LongText, SHORT_TEXT_LIMIT } from "./text";

/** The image types the attachment route serves inline; the rest it sends as
 *  downloads, so an `<img>` of them would show nothing. */
const INLINE_IMAGE_TYPES = new Set([
  "image/png",
  "image/jpeg",
  "image/gif",
  "image/webp",
]);

/** `value` when it is an absolute http or https URL, else null. */
export function readHttpUrl(value: string | null): string | null {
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

function readBaseMediaType(mediaType: string | null | undefined): string {
  return (mediaType ?? "").split(";", 1)[0].trim().toLowerCase();
}

/** JSON-shaped data (arguments, metrics values) as indented text. */
export function JsonBlock({ value }: { value: unknown }) {
  const text = prettyJson(value);
  if (!text) return null;
  return (
    <div className="rounded bg-muted/40 p-2">
      <LongText text={text} className={textStyle.code} />
    </div>
  );
}

const PART_NOUNS: Record<string, string> = {
  image: "image",
  audio: "audio",
};

/** `text` cut to `SHORT_TEXT_LIMIT` characters, for places where a "show
 *  all" button cannot go: an attribute, or the text of a link. */
function clipInline(text: string): string {
  return text.length > SHORT_TEXT_LIMIT
    ? `${text.slice(0, SHORT_TEXT_LIMIT)}…`
    : text;
}

function MediaPart({ part }: { part: Extract<AtifPart, { kind: "media" }> }) {
  const attachment = useAttachment(part.location);
  const openImage = useImageLightbox();
  const noun = PART_NOUNS[part.partType] ?? "file";
  const kind = [
    part.mediaType && clipInline(part.mediaType),
    attachment && formatBytes(attachment.entry.size_bytes),
  ]
    .filter(Boolean)
    .join(", ");
  const description = `${noun}${kind ? ` (${kind})` : ""}`;
  const httpUrl = readHttpUrl(part.path);

  let body: React.ReactNode;
  if (
    attachment &&
    part.partType === "image" &&
    INLINE_IMAGE_TYPES.has(readBaseMediaType(attachment.entry.media_type))
  ) {
    const alt = `${noun} from the trajectory${part.path ? `: ${clipInline(part.path)}` : ""}`;
    body = (
      <button
        type="button"
        onClick={() => openImage(attachment.url, alt)}
        className="w-fit rounded-md focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
        aria-label={`Open the ${alt}`}
      >
        <img
          src={attachment.url}
          alt={formatSentenceCase(alt)}
          loading="lazy"
          decoding="async"
          className="max-h-48 max-w-full rounded-md border object-contain"
        />
      </button>
    );
  } else if (attachment) {
    body = (
      <a
        href={attachment.url}
        download
        className={cn(
          textStyle.meta,
          link.standalone,
          "inline-flex w-fit items-center gap-1 text-primary",
        )}
      >
        <Download aria-hidden className="h-3 w-3" />
        Download {description}
      </a>
    );
  } else if (httpUrl) {
    body = (
      <a
        href={httpUrl}
        target="_blank"
        rel="noopener noreferrer"
        referrerPolicy="no-referrer"
        className={cn(
          textStyle.meta,
          link.standalone,
          "inline-flex max-w-full items-center gap-1 text-primary",
        )}
      >
        <ExternalLink aria-hidden className="h-3 w-3 shrink-0" />
        <span className="shrink-0">{formatSentenceCase(description)} at</span>
        <span className={cn(mono, "break-all")}>{clipInline(httpUrl)}</span>
      </a>
    );
  } else {
    body = (
      <p className={cn(textStyle.meta, "break-words")}>
        {formatSentenceCase(description)}, not stored
        {part.path ? (
          <>
            : <ClippedText text={part.path} className={mono} />
          </>
        ) : null}
      </p>
    );
  }
  return (
    <div className="flex flex-col gap-1" data-testid="media-part">
      {body}
      <MarkerBadges markers={part.markers} />
    </div>
  );
}

/** A `message` or a result's `content`, part by part. */
export function AtifParts({
  parts,
  className,
}: {
  parts: AtifPart[];
  className?: string;
}) {
  if (parts.length === 0) return null;
  return (
    <div className="flex flex-col gap-2">
      {parts.map((part, index) => {
        if (part.kind === "text") {
          if (!part.text && part.markers.length === 0) {
            return null;
          }
          return (
            <div
              key={part.name}
              className="flex flex-col gap-1"
              data-testid={`text-part-${part.name}`}
            >
              <LongText text={part.text} className={className} />
              <MarkerBadges markers={part.markers} />
            </div>
          );
        }
        if (part.kind === "media") {
          // biome-ignore lint/suspicious/noArrayIndexKey: parts are positional; the list never reorders.
          return <MediaPart key={index} part={part} />;
        }
        return (
          // biome-ignore lint/suspicious/noArrayIndexKey: parts are positional; the list never reorders.
          <div key={index} className="flex flex-col gap-1">
            <p className={textStyle.meta}>
              A part of type{" "}
              <ClippedText text={part.partType || "(none)"} className={mono} />{" "}
              that this view does not read:
            </p>
            <JsonBlock value={part.raw} />
            <MarkerBadges markers={part.markers} />
          </div>
        );
      })}
    </div>
  );
}
