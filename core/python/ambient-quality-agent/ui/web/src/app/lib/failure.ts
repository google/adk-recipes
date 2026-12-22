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

/** Telling "nothing has been exported yet" apart from "something is broken".
 *
 * A deployment with no telemetry does not fail quietly. The queries an
 * investigation runs are written against the columns the logging sink produces, and BigQuery
 * infers those columns from the rows it holds: until a trace carrying a label
 * lands, the column does not exist and every read of it is a 400. The dataset
 * itself does not exist until the sink first writes to it, so the reads before
 * that are 404s. Both arrive as raw BigQuery text, and rendering them as
 * failures paints every pane red on the one deployment whose owner has no way
 * to tell an empty product from a broken one.
 */

import { HttpError, ReadTimeoutError } from "./aqua-types";
import { hasTransportMessage, isTransportError } from "./is-transport-error";

/** A column the query names that the export table has not grown yet. The
 *  capture group is the column, so the note can say which signal is missing;
 *  BigQuery reports it against the sink's flattened `labels` STRUCT. */
const MISSING_COLUMN_RE = /field name (\w+) does not exist in struct</i;

/** The dataset or table the sink creates on its first write. Covers the raw
 *  BigQuery text and the `NotFound: 404 …` form `ui/app.py` wraps a
 *  `google.api_core` exception in. */
const MISSING_TABLE_RE =
  /not found: (?:table|dataset)\b|was not found in location/i;

/** An engine with no agent on it yet: Terraform's placeholder image, or a
 *  revision mid-rollout. `ui/app.py` words the whole message and
 *  `tests/test_ui_investigations.py` pins it against this pattern. */
const NOT_DEPLOYED_RE = /is not serving its API yet/i;

export type FailureKind =
  /** Nothing has been recorded yet. A state, not a fault. */
  | "no-data"
  /** The deployment is unfinished. A state, and one that clears itself. */
  | "pending"
  /** A real failure: unreachable, timed out, or a fault worth reporting. */
  | "error";

export interface Failure {
  kind: FailureKind;
  /** What happened, as a phrase that follows a caller-supplied lead-in — so
   *  the same classification reads correctly under "Couldn't load the totals"
   *  and under "This investigation failed". Ends in a full stop. */
  cause: string;
  /** Why the state is expected and what ends it. Never on an `error`. */
  hint?: string;
  /** The underlying text, for a disclosure. Empty when `cause` is already it. */
  detail: string;
}

/** The message a thrown read carries, however it was thrown. */
function messageOf(error: unknown): string {
  if (error instanceof Error) return error.message;
  return String(error ?? "");
}

/** Classifies a failed read or a failed investigation. */
export function describeFailure(error: unknown): Failure {
  const detail = messageOf(error);

  const missingColumn = MISSING_COLUMN_RE.exec(detail);
  if (missingColumn) {
    return {
      kind: "no-data",
      cause: "No trajectories to evaluate yet.",
      hint:
        `The telemetry table has no "${missingColumn[1]}" column yet. It` +
        " appears once your agent has served traffic and its telemetry" +
        " was exported.",
      detail,
    };
  }

  if (MISSING_TABLE_RE.test(detail)) {
    return {
      kind: "no-data",
      cause: "No trajectories to evaluate yet.",
      hint:
        "The telemetry table does not exist yet. The first export of your" +
        " agent's telemetry creates it, so this clears once your agent has" +
        " served traffic.",
      detail,
    };
  }

  if (NOT_DEPLOYED_RE.test(detail)) {
    // `ui/app.py` opens with the state and follows it with the why, so the
    // first sentence is the line every pane can show and the rest is the hint
    // the roomy ones add. Split rather than restated, to keep one wording.
    const stop = detail.indexOf(". ");
    return {
      kind: "pending",
      cause: stop < 0 ? detail : detail.slice(0, stop + 1),
      hint: stop < 0 ? undefined : detail.slice(stop + 2),
      detail: "",
    };
  }

  if (isTimeoutFailure(error)) {
    return {
      kind: "error",
      cause: "AQuA did not respond in time.",
      detail,
    };
  }
  if (error instanceof HttpError || isTransportError(error)) {
    return { kind: "error", cause: "couldn't reach AQuA.", detail };
  }

  return {
    kind: "error",
    cause: detail ? endSentence(detail.trim()) : "no reason given.",
    // `cause` already carries it; a disclosure repeating it adds nothing.
    detail: "",
  };
}

/** Words a failure for a snackbar.
 *
 * A snackbar message has no final period, and a cause ends with one for the
 * panes that print it as a sentence.
 *
 * @param leadIn What was attempted, as "Couldn't <verb> the <thing>".
 * @param cause The `cause` of a described failure.
 * @returns The lead-in, a colon and the cause without its final period.
 */
export function formatFailureSnackbar(leadIn: string, cause: string): string {
  return `${leadIn}: ${cause.trimEnd().replace(/\.$/, "")}`;
}

/** A message that is the label of a request (`PUT /api/goal -> 502`,
 *  `cancel b6b1c324 -> empty response`), not words for a reader. */
const REQUEST_LABEL_RE = / -> (\d+|empty response)$/;

/** A client that gave up waiting says so with its limit in milliseconds. */
const TIMED_OUT_RE = /timed out after \d+ ?ms/i;

/** Whether a client gave up waiting for the answer.
 *
 * @param error The thrown value.
 * @returns True for a read that ran out of time and for a message that
 *   names the limit.
 */
export function isTimeoutFailure(error: unknown): boolean {
  return (
    error instanceof ReadTimeoutError || TIMED_OUT_RE.test(messageOf(error))
  );
}

/** Ends a cause with a full stop, as the panes that print it as a sentence
 *  need; a cause that ends a sentence already stays as it is.
 *
 * @param text The cause.
 * @returns The cause, with a final period when it had no final ".", "!" or
 *   "?".
 */
export function endSentence(text: string): string {
  return /[.!?]$/.test(text) ? text : `${text}.`;
}

/** The cause of a failed action, as a sentence that follows a lead-in.
 *
 * A message of the server is the cause as it is. A failure without one
 * carries the label of its request or the text of the browser for a request
 * that got no answer ("Failed to fetch"), which say nothing to a reader: it
 * is described as a failed read is. Only the text of the browser is
 * replaced: a failure with words for the reader keeps them while the
 * browser is offline too.
 *
 * @param error The thrown value.
 * @returns The cause, with its final period, and the hint of a described
 *   failure after it when there is one.
 */
export function describeActionCause(error: unknown): string {
  const message = messageOf(error).trim();
  const isBrowserText =
    !(error instanceof HttpError) && hasTransportMessage(error);
  if (message && !REQUEST_LABEL_RE.test(message) && !isBrowserText) {
    return TIMED_OUT_RE.test(message)
      ? "AQuA did not respond in time."
      : endSentence(message);
  }
  const described = describeFailure(error);
  const cause = REQUEST_LABEL_RE.test(described.cause)
    ? "couldn't reach AQuA."
    : described.cause;
  return described.hint ? `${cause} ${described.hint}` : cause;
}

/** Words a failed action for a line that stays on the page: the error line
 *  of a dialog or of a Configuration card.
 *
 * @param leadIn What was attempted, as "Couldn't <verb> the <thing>".
 * @param error The thrown value.
 * @returns The lead-in, a colon and the cause, with its final period.
 */
export function formatActionFailure(leadIn: string, error: unknown): string {
  return `${leadIn}: ${describeActionCause(error)}`;
}

/** Words a failed action for a snackbar: the lead-in and the cause of the
 *  line that stays on the page, without the final period.
 *
 * @param leadIn What was attempted, as "Couldn't <verb> the <thing>".
 * @param error The thrown value.
 */
export function formatActionFailureSnackbar(
  leadIn: string,
  error: unknown,
): string {
  return formatFailureSnackbar(leadIn, describeActionCause(error));
}

/** Whether a failure is really an empty deployment.
 *
 * For the callers that need only the tone — a status chip, a row flag — and
 * have no room for a sentence.
 */
export function isNoData(error: unknown): boolean {
  const message = messageOf(error);
  return MISSING_COLUMN_RE.test(message) || MISSING_TABLE_RE.test(message);
}

/**
 * Escapes a noun for use inside a pattern.
 *
 * @param text - The noun, as plain text.
 * @returns The noun with every character that has a meaning in a pattern
 *   escaped.
 */
function escapePattern(text: string): string {
  return text.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
}

/** Whether a failed read of one record says that the record does not exist.
 *
 * A page of one insight, investigation or trajectory shows a quiet "not
 * found" state for such a failure and an error state for every other. The
 * dashboard answers a missing record with HTTP 404 or with a sentence:
 * "No insight with ID … exists for this agent." (`ui/routers/insights.py`),
 * "No investigation with ID … exists for this agent." and "No trajectory
 * with ID … exists in this investigation." (`ui/routers/investigations.py`),
 * or the sentence of the agent, such as "No insight found with id '…'.".
 *
 * @param error The thrown value.
 * @param noun The record in the singular and in lower case: "insight",
 *   "investigation" or "trajectory".
 * @returns True for HTTP 404 and for an `Error` whose message says "not
 *   found", "no record returned", or "no <noun>" (also "no <noun> bundle")
 *   followed by "found", "returned" or "with id", in any case. False for a
 *   value that is not an `Error`.
 */
export function isNotFoundError(error: unknown, noun: string): boolean {
  if (error instanceof HttpError && error.status === 404) return true;
  if (!(error instanceof Error)) return false;
  const pattern = new RegExp(
    `\\bnot found\\b|no ${escapePattern(noun)}(?: bundle)? (?:found|returned|with id)|no record returned`,
    "i",
  );
  return pattern.test(error.message);
}
