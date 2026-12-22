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

import { AlertCircle, AlertTriangle, Copy } from "lucide-react";
import type { AtifError, AtifMarker } from "@/lib/trajectory/atifTypes";
import { mono, textStyle } from "@/lib/typography";
import { cn } from "@/lib/utils";
import { ClippedText } from "./text";

/** What each marker reason means, in words a reader of the page can act on.
 *  The codes are the closed list `aqua_atif` writes. */
const REASON_WORDS: Record<string, string> = {
  not_recorded: "not recorded",
  read_error: "could not be read",
  invalid_content: "invalid content",
  path_traversal: "outside the prefix",
  too_large: "over a limit",
  unsupported_type: "dropped by the converter",
  unsupported_version: "from a newer ATIF version, not interpreted",
  out_of_scope: "outside what AQuA reads",
};

/** A marker's reason in words, with its detail. The path is not included. */
export function describeMarkerReason(marker: AtifMarker): string {
  const reason = REASON_WORDS[marker.reason] ?? marker.reason;
  const detail = marker.detail ? ` (${marker.detail})` : "";
  return `${reason}${detail}`;
}

/** A marker as one line of text: its path and its reason in words. */
export function describeMarker(marker: AtifMarker): string {
  return `${marker.path}: ${describeMarkerReason(marker)}`;
}

const badge = cn(
  textStyle.label,
  "inline-flex max-w-full items-start gap-1 rounded border px-1.5 py-0.5",
);

/** The warning colors the dashboard's other amber badges use: the 700 and 300
 *  shades keep the text above 4.5:1 on the light fill in both themes. */
export const WARNING_TEXT = "text-amber-700 dark:text-amber-300";

export function MarkerBadge({ marker }: { marker: AtifMarker }) {
  return (
    <span
      className={cn(badge, "border-amber-500/30 bg-amber-500/10", WARNING_TEXT)}
      data-testid="marker-badge"
    >
      <AlertTriangle aria-hidden className="mt-0.5 h-3 w-3 shrink-0" />
      <span className="min-w-0 break-words">
        <ClippedText text={marker.path} className={mono} />:{" "}
        <ClippedText text={describeMarkerReason(marker)} />
      </span>
    </span>
  );
}

export function MarkerBadges({ markers }: { markers: AtifMarker[] }) {
  if (markers.length === 0) return null;
  return (
    <ul className="flex flex-wrap gap-1" aria-label="Missing data">
      {markers.map((marker, index) => (
        // biome-ignore lint/suspicious/noArrayIndexKey: markers carry no ids, and two may share a path.
        <li key={index} className="max-w-full">
          <MarkerBadge marker={marker} />
        </li>
      ))}
    </ul>
  );
}

/** `extra.aqua.error` on a result, a step or a trajectory. */
export function FailedBadge({
  error,
  what,
}: {
  error: AtifError;
  what: string;
}) {
  const reason = [error.type, error.message].filter(Boolean).join(": ");
  return (
    <span
      className={cn(
        badge,
        "border-destructive bg-destructive/10 text-destructive",
      )}
      data-testid="failed-badge"
    >
      <AlertCircle aria-hidden className="mt-0.5 h-3 w-3 shrink-0" />
      <span className="min-w-0 break-words">
        {what} failed
        {reason ? (
          <>
            : <ClippedText text={reason} />
          </>
        ) : null}
      </span>
    </span>
  );
}

export function CopiedContextLabel() {
  return (
    <span
      className={cn(badge, "border-border bg-muted text-muted-foreground")}
      title="Copied from an earlier trajectory as context, not a new action"
    >
      <Copy aria-hidden className="mt-0.5 h-3 w-3 shrink-0" />
      Copied context
    </span>
  );
}
