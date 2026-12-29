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

import type {
  ConversationToolCall,
  TrajectoryBundle,
  TrajectoryFinding,
} from "../../lib/aqua-types";
import {
  type ConversationFile,
  type TimelineItem,
  timelineOf,
} from "../../lib/conversation";
import { formatAquaDuration, formatAquaNumber } from "../../lib/formatters";
import { unwrapToolPayload } from "../../lib/tool-response";
import { formatBytes } from "../../lib/utils";

/** A trajectory with this many turns or fewer starts with every turn open. */
const OPEN_ALL_TURNS_LIMIT = 6;
/** The turns drawn before "Show the other turns". */
export const TURN_PAGE_SIZE = 100;
/** Runs of calls fold only in a turn with more tool calls than this. */
const FOLD_TURN_CALLS = 8;
/** The shortest run of calls without a failed one that folds into one line. */
const FOLD_RUN_LENGTH = 3;
/** A value above this size is never drawn, only offered as a download. */
const MAX_DRAWN_BYTES = 1024 * 1024;
/** A value longer than this does not fit one line and gets "Show all". */
const ONE_LINE_CHARS = 80;
/** The characters of a one-line preview kept for the page. */
const PREVIEW_CHARS = 240;
/** A message longer than this is cut after six lines. */
const LONG_TEXT_LINES = 6;
const LONG_TEXT_CHARS = 600;
/** The shortest pause between two turns that the transcript names. */
const PAUSE_SECONDS = 60;

export const USER_AUTHOR = "user";
const UTF8_ENCODER = new TextEncoder();

/** The arguments or the response of a tool call, measured once. */
export interface TranscriptValue {
  readonly raw: unknown;
  /** One line, cut to what a row can show. */
  readonly preview: string;
  /** The size of the value as JSON, such as "1.2 KB". */
  readonly sizeLabel: string;
  /** Whether the value needs more than one line. */
  readonly long: boolean;
  /** Whether the value is too large to draw. */
  readonly oversized: boolean;
  /** What the search reads: the preview and the value as JSON, in lower
   *  case; the preview alone for a value that is too large to draw. */
  readonly searchText: string;
}

interface RowBase {
  readonly id: string;
  readonly author: string | null;
  /** Whether the author differs from the row above and is printed. */
  readonly showAuthor: boolean;
  /** Time since the row above in the same turn, such as "+2s". */
  readonly gap: string | null;
  /** What the search field looks through, in lower case. */
  readonly searchText: string;
}

export interface TextRow extends RowBase {
  readonly kind: "text";
  readonly fromUser: boolean;
  readonly text: string;
  readonly files: readonly ConversationFile[];
  /** Whether the text is cut after six lines until "Show more". */
  readonly long: boolean;
}

/** The model's reasoning: one closed row. */
export interface ThinkingRow extends RowBase {
  readonly kind: "thinking";
  readonly text: string;
}

/** A tool call with its response. */
export interface ToolRow extends RowBase {
  readonly kind: "tool";
  readonly name: string;
  readonly args: TranscriptValue | null;
  /** Null when no response is recorded. */
  readonly response: TranscriptValue | null;
  readonly isError: boolean;
}

/** A turn of the model that returned nothing. */
export interface EmptyRow extends RowBase {
  readonly kind: "empty";
}

/** One row of a turn: a message, a reasoning, a tool call or an empty
 *  reply. */
export type TranscriptRow = TextRow | ThinkingRow | ToolRow | EmptyRow;

/** What a turn draws, top to bottom. */
export type TranscriptBlock =
  | { readonly kind: "row"; readonly id: string; readonly row: TranscriptRow }
  /** One agent passes the work to another. */
  | { readonly kind: "handover"; readonly id: string; readonly to: string }
  /** Calls in a row, none of them failed, folded into one line. */
  | {
      readonly kind: "run";
      readonly id: string;
      readonly summary: string;
      /** Who made the calls, when the first row of the run would print it. */
      readonly author: string | null;
      readonly rows: readonly ToolRow[];
    };

export interface TranscriptTurn {
  /** Position in the trajectory, from 0. */
  readonly position: number;
  /** The number the turn is called by: its own index plus one. */
  readonly number: number;
  /** The agents that acted in the turn. */
  readonly agents: readonly string[];
  readonly toolCalls: number;
  readonly failedCalls: number;
  /** Last time minus first time of the turn, such as "8s". */
  readonly duration: string | null;
  /** A pause of a minute or more since the turn before, such as "3h 2m". */
  readonly pauseBefore: string | null;
  readonly blocks: readonly TranscriptBlock[];
  readonly rows: readonly TranscriptRow[];
}

export interface Transcript {
  readonly turns: readonly TranscriptTurn[];
  /** The rows of every turn. */
  readonly rowCount: number;
  /** The agents that acted, in the order they first did. */
  readonly agents: readonly string[];
  readonly failedCalls: number;
  /** The first recorded time. */
  readonly firstTime: string | null;
  /**
   * `"differ"`: at least two events have different times, so durations and
   * gaps are shown. `"equal"`: times are recorded and say nothing.
   * `"none"`: no time is recorded.
   */
  readonly timing: "differ" | "equal" | "none";
}

/** Returns the time as milliseconds, or null for a missing or invalid one. */
function parseTime(value: string | null | undefined): number | null {
  if (!value) return null;
  const ms = Date.parse(value);
  return Number.isNaN(ms) ? null : ms;
}

/** Measures a value of a tool call once: its size and its one-line preview.
 *  A text is previewed as it reads, without the quotes of its JSON form. */
function buildValue(value: unknown, preview?: string): TranscriptValue {
  const compact =
    typeof value === "string"
      ? value
      : (JSON.stringify(value) ?? String(value));
  const size = UTF8_ENCODER.encode(compact).length;
  const shown = (preview ?? compact)
    .slice(0, PREVIEW_CHARS)
    .replace(/\s+/g, " ");
  const oversized = size > MAX_DRAWN_BYTES;
  return {
    raw: value,
    preview: shown,
    sizeLabel: formatBytes(size),
    long: compact.length > ONE_LINE_CHARS,
    oversized,
    searchText: (oversized ? shown : `${shown} ${compact}`).toLowerCase(),
  };
}

/** Builds the arguments of a call, previewed as `key: value` pairs. */
function buildArgs(args: unknown): TranscriptValue | null {
  if (args === undefined || args === null) return null;
  if (typeof args !== "object" || Array.isArray(args)) return buildValue(args);
  const pairs: string[] = [];
  let length = 0;
  for (const [key, value] of Object.entries(args)) {
    if (length > PREVIEW_CHARS) break;
    const pair = `${key}: ${JSON.stringify(value) ?? String(value)}`;
    pairs.push(pair);
    length += pair.length;
  }
  return buildValue(args, pairs.join(", "));
}

/** Returns the full text of a value for the opened view or a download. */
export function formatTranscriptValue(value: TranscriptValue): string {
  // A text is shown as it reads, with its line breaks.
  if (typeof value.raw === "string") return value.raw;
  return JSON.stringify(value.raw, null, 2) ?? String(value.raw);
}

/** Reports whether an author is an agent: known, and not the user. */
function isAgent(author: string | null): author is string {
  return author !== null && author !== USER_AUTHOR;
}

/** A row without what depends on the row above it. */
type Unplaced<Row> = Row extends unknown
  ? Omit<Row, "showAuthor" | "gap">
  : never;

/** The time of a row, kept beside it while the turn is assembled. */
interface TimedRow {
  readonly row: Unplaced<TranscriptRow>;
  readonly time: number | null;
}

/** Turns one timeline item into its rows, without what depends on the row above. */
function buildRows(
  item: TimelineItem,
  turnId: string,
  start: number,
): TimedRow[] {
  const id = (offset: number) => `${turnId}-r${start + offset}`;
  if (item.kind === "toolGroup") {
    return item.calls.map((call: ConversationToolCall, offset) => {
      const name = call.toolName?.trim() || "unnamed tool";
      const args = buildArgs(call.args);
      // The payload of the response, without the envelope of the tool
      // framework.
      const response =
        call.response === undefined
          ? null
          : buildValue(unwrapToolPayload(call.response));
      const row: Unplaced<ToolRow> = {
        kind: "tool",
        id: id(offset),
        author: call.author ?? item.author ?? null,
        name,
        args,
        response,
        isError: call.isError,
        // The name alone: the arguments and the response hold their own
        // search text, which `matchesFilter` reads, so no payload is kept
        // twice.
        searchText: name.toLowerCase(),
      };
      return { row, time: parseTime(call.eventTime) };
    });
  }
  const time = parseTime(item.eventTime);
  if (item.kind === "emptyResponse") {
    const row: Unplaced<EmptyRow> = {
      kind: "empty",
      id: id(0),
      author: item.author,
      searchText: "",
    };
    return [{ row, time }];
  }
  if (item.thought) {
    const row: Unplaced<ThinkingRow> = {
      kind: "thinking",
      id: id(0),
      author: item.author,
      text: item.text,
      searchText: item.text.toLowerCase(),
    };
    return [{ row, time }];
  }
  const row: Unplaced<TextRow> = {
    kind: "text",
    id: id(0),
    author: item.author,
    fromUser: item.author === USER_AUTHOR,
    text: item.text,
    files: item.files ?? [],
    long:
      item.text.length > LONG_TEXT_CHARS ||
      item.text.split("\n").length > LONG_TEXT_LINES,
    searchText: item.text.toLowerCase(),
  };
  return [{ row, time }];
}

/** Names the tools of a folded run with their counts: "search ×3, book ×1". */
function summarizeRun(rows: readonly ToolRow[]): string {
  const counts = new Map<string, number>();
  for (const row of rows) counts.set(row.name, (counts.get(row.name) ?? 0) + 1);
  const names = [...counts].map(
    ([name, count]) => `${name} ×${formatAquaNumber(count)}`,
  );
  return `${formatAquaNumber(rows.length)} calls: ${names.join(", ")}, none failed`;
}

/**
 * Lays out the rows of a turn: a hand-over line where one agent follows
 * another, and, in a turn with many tool calls, one line for each run of
 * calls without an error.
 *
 * Args:
 *   rows: The rows of the turn, in order.
 *   turnId: The id prefix of the turn.
 *
 * Returns:
 *   The blocks of the turn, top to bottom.
 */
function buildBlocks(
  rows: readonly TranscriptRow[],
  turnId: string,
): TranscriptBlock[] {
  const fold =
    rows.filter((row) => row.kind === "tool").length > FOLD_TURN_CALLS;
  const blocks: TranscriptBlock[] = [];
  let run: ToolRow[] = [];
  const closeRun = () => {
    if (run.length >= FOLD_RUN_LENGTH) {
      blocks.push({
        kind: "run",
        id: `${run[0]?.id}-run`,
        summary: summarizeRun(run),
        author: run[0]?.showAuthor ? run[0].author : null,
        rows: run,
      });
    } else {
      for (const row of run) blocks.push({ kind: "row", id: row.id, row });
    }
    run = [];
  };

  let above: string | null = null;
  for (const [index, row] of rows.entries()) {
    if (isAgent(row.author) && isAgent(above) && row.author !== above) {
      closeRun();
      blocks.push({
        kind: "handover",
        id: `${turnId}-h${index}`,
        to: row.author,
      });
    }
    above = row.author;
    if (fold && row.kind === "tool" && !row.isError) {
      run.push(row);
      continue;
    }
    closeRun();
    blocks.push({ kind: "row", id: row.id, row });
  }
  closeRun();
  return blocks;
}

/**
 * Builds the transcript of a trajectory in the plain format: its turns,
 * each with its rows, its counts and, where the trajectory records times
 * that differ, its duration and the gaps between its rows.
 *
 * Args:
 *   bundle: The stored trajectory.
 *
 * Returns:
 *   The transcript.
 */
export function buildTranscript(bundle: TrajectoryBundle): Transcript {
  const steps = bundle.steps ?? [];
  const clock: { first: number | null; differ: boolean } = {
    first: null,
    differ: false,
  };
  const timed = steps.map((step, position) => {
    const turnId = `t${position}`;
    const rows: TimedRow[] = [];
    // One step at a time, so two steps with the same index keep their own
    // rows. Plain loops: a turn can hold more calls, and a trajectory more
    // times, than a call takes arguments.
    for (const item of timelineOf({ ...bundle, steps: [step] })) {
      const start = rows.length;
      for (const row of buildRows(item, turnId, start)) rows.push(row);
    }
    let start: number | null = null;
    let end: number | null = null;
    for (const event of step.events ?? []) {
      const time = parseTime(event.event_time);
      if (time === null) continue;
      if (clock.first !== null && time !== clock.first) clock.differ = true;
      clock.first = clock.first === null ? time : Math.min(clock.first, time);
      start = start === null ? time : Math.min(start, time);
      end = end === null ? time : Math.max(end, time);
    }
    return { turnId, rows, start, end, index: step.turn_index ?? position };
  });

  const { first } = clock;
  const timing: Transcript["timing"] =
    first === null ? "none" : clock.differ ? "differ" : "equal";

  const agents: string[] = [];
  let lastEnd: number | null = null;
  const turns = timed.map(
    ({ turnId, rows: timedRows, start, end, index }, position) => {
      let above: string | null | undefined;
      let aboveTime: number | null = null;
      const rows = timedRows.map(({ row, time }): TranscriptRow => {
        const seconds =
          time !== null && aboveTime !== null ? (time - aboveTime) / 1000 : 0;
        const gap =
          timing === "differ" && seconds >= 1
            ? `+${formatAquaDuration(seconds)}`
            : null;
        const showAuthor = row.author !== null && row.author !== above;
        above = row.author;
        aboveTime = time ?? aboveTime;
        return { ...row, showAuthor, gap };
      });

      const turnAgents = [
        ...new Set(rows.map((row) => row.author).filter(isAgent)),
      ];
      for (const agent of turnAgents) {
        if (!agents.includes(agent)) agents.push(agent);
      }

      const pause =
        start !== null && lastEnd !== null ? (start - lastEnd) / 1000 : 0;
      lastEnd = end ?? lastEnd;
      const tools = rows.filter((row) => row.kind === "tool");

      const turn: TranscriptTurn = {
        position,
        number: index + 1,
        agents: turnAgents,
        toolCalls: tools.length,
        failedCalls: tools.filter((row) => row.isError).length,
        duration:
          timing === "differ" && start !== null && end !== null && end > start
            ? formatAquaDuration((end - start) / 1000)
            : null,
        pauseBefore:
          timing === "differ" && pause >= PAUSE_SECONDS
            ? formatAquaDuration(pause)
            : null,
        blocks: buildBlocks(rows, turnId),
        rows,
      };
      return turn;
    },
  );

  return {
    turns,
    rowCount: turns.reduce((sum, turn) => sum + turn.rows.length, 0),
    agents,
    failedCalls: turns.reduce((sum, turn) => sum + turn.failedCalls, 0),
    firstTime: first === null ? null : new Date(first).toISOString(),
    timing,
  };
}

/** Reports whether `name` stands in `text` as a whole word. */
function namesTool(text: string | null, name: string): boolean {
  if (!text) return false;
  const escaped = name.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  return new RegExp(`(^|[^\\w])${escaped}([^\\w]|$)`).test(text);
}

/**
 * Chooses the turns that start open: every turn of a short trajectory;
 * otherwise the turns with a failed call, the last turn, and the turn that
 * called a tool whose exact name a finding states, when exactly one turn
 * did. A finding that says a tool was not called names it too, and then
 * matches every clean turn that called it: a name that matches several
 * turns points at none of them.
 *
 * Args:
 *   transcript: The transcript.
 *   findings: The findings stored for the trajectory.
 *
 * Returns:
 *   The positions of the turns that start open.
 */
export function resolveOpenTurns(
  transcript: Transcript,
  findings: readonly TrajectoryFinding[],
): ReadonlySet<number> {
  const { turns } = transcript;
  if (turns.length <= OPEN_ALL_TURNS_LIMIT) {
    return new Set(turns.map((turn) => turn.position));
  }
  const texts = findings.flatMap((finding) => [
    finding.expected_behavior,
    finding.actual_behavior,
  ]);
  // One answer per tool name: a long trajectory calls a few tools often.
  const namedTools = new Map<string, boolean>();
  const isNamedTool = (name: string): boolean => {
    let named = namedTools.get(name);
    if (named === undefined) {
      named = texts.some((text) => namesTool(text, name));
      namedTools.set(name, named);
    }
    return named;
  };
  const named = turns.filter((turn) =>
    turn.rows.some((row) => row.kind === "tool" && isNamedTool(row.name)),
  );
  const open = new Set<number>(
    named.length === 1 ? named.map((turn) => turn.position) : [],
  );
  for (const turn of turns) {
    if (turn.failedCalls > 0) open.add(turn.position);
  }
  const last = turns.at(-1);
  if (last) open.add(last.position);
  return open;
}

/** What the search field and the "Failed calls" chip ask for. */
export interface TranscriptFilter {
  readonly query: string;
  readonly errorsOnly: boolean;
}

/** Reports whether a filter asks for anything. */
export function isActiveFilter(filter: TranscriptFilter): boolean {
  return filter.errorsOnly || filter.query.trim().length > 0;
}

/** Reports whether a row answers the filter: the query in a message or in the name, the arguments or the response of a tool call, and a failed call. */
export function matchesFilter(
  row: TranscriptRow,
  filter: TranscriptFilter,
): boolean {
  if (filter.errorsOnly && !(row.kind === "tool" && row.isError)) return false;
  const query = filter.query.trim().toLowerCase();
  if (!query || row.searchText.includes(query)) return true;
  // A word of a finding is often a word of the arguments or the response.
  return (
    row.kind === "tool" &&
    Boolean(
      row.args?.searchText.includes(query) ||
        row.response?.searchText.includes(query),
    )
  );
}
