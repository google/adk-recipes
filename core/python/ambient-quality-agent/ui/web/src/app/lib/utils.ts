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

import { formatAquaNumber } from "./formatters";

/** Returns the text with its first letter capitalized: "errors" reads "Errors". */
export function formatSentenceCase(text: string): string {
  return text.charAt(0).toUpperCase() + text.slice(1);
}

export function shortenId(id: string): string {
  return id.slice(0, 8);
}

const SHORT_TRAJECTORY_MAX_LEN = 12;
const UUID_RE =
  /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

/**
 * Shortens a long trajectory identifier for inline links and headings while
 * keeping its distinguishing characters visible.
 *
 * @param id - The raw trajectory identifier.
 * @returns The identifier unchanged when short, leading 8 hex characters for
 *   a UUID, the last path segment when a slash-delimited ID has a short leaf,
 *   or the trailing 8 characters with a leading ellipsis otherwise.
 */
export function formatShortTrajectoryId(id: string): string {
  const trimmed = id.trim();
  if (trimmed.length <= SHORT_TRAJECTORY_MAX_LEN) return trimmed;
  if (UUID_RE.test(trimmed)) return `${trimmed.slice(0, 8)}…`;
  const slash = trimmed.lastIndexOf("/");
  const tail = slash >= 0 ? trimmed.slice(slash + 1) : trimmed;
  if (tail.length > 0 && tail.length <= SHORT_TRAJECTORY_MAX_LEN) {
    return `…/${tail}`;
  }
  return `…${(tail || trimmed).slice(-8)}`;
}

export function formatBytes(n: number): string {
  if (n < 1024) return `${formatAquaNumber(n)} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / (1024 * 1024)).toFixed(1)} MB`;
}

/**
 * Formats a size limit. A limit is a round number where it can be one
 * ("20 MB"), where the size of a file has one decimal ("20.0 MB").
 *
 * @param bytes - The limit in bytes.
 * @returns The limit, such as "10 MB", "2.5 MB" or "512.0 KB".
 */
export function formatSizeLimit(bytes: number): string {
  const megabytes = bytes / (1024 * 1024);
  return Number.isInteger(megabytes) ? `${megabytes} MB` : formatBytes(bytes);
}

/**
 * Orders two ISO times newest first. A record can come without a time, or
 * with a text that is no time: it sorts after every record that has one.
 * The order is by the instant and not by the text, because offsets written
 * as "Z" and as "+00:00" do not sort as text. Two times of the same
 * millisecond, and two texts that are no time, are ordered as text, the
 * later text first: a time can differ below the millisecond, which the
 * instant does not hold.
 *
 * @param a - The time of the first record, or nothing.
 * @param b - The time of the second record, or nothing.
 * @returns A negative number when `a` comes first, a positive number when
 *   `b` does, and zero for two equal texts and for two records without a
 *   time.
 */
export function compareNewestFirst(
  a: string | null | undefined,
  b: string | null | undefined,
): number {
  const timeA = Date.parse(a ?? "");
  const timeB = Date.parse(b ?? "");
  const hasA = Number.isFinite(timeA);
  const hasB = Number.isFinite(timeB);
  if (hasA !== hasB) return hasA ? -1 : 1;
  const byInstant = hasA ? timeB - timeA : 0;
  return byInstant || compareText(b ?? "", a ?? "");
}

/**
 * Orders two texts by their code units, which is the order of two ISO times
 * of one spelling and is the same in every locale.
 *
 * @param a - The first text.
 * @param b - The second text.
 * @returns -1 when `a` comes first, 1 when `b` does, and 0 for equal texts.
 */
function compareText(a: string, b: string): number {
  return a < b ? -1 : a > b ? 1 : 0;
}
