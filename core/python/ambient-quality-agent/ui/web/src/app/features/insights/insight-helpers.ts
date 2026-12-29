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
  type AgentKey,
  buildAgentHref,
  type InsightOccurrence,
  type InsightView,
  type RootCause,
} from "../../lib/aqua-types";
import { dayKey } from "../../lib/day-buckets";
import { formatUtcDay } from "../../lib/formatters";
import { resolveSubAgent } from "../../lib/insight-agent";
import { compareNewestFirst } from "../../lib/utils";

/** Findings recorded straight from a chat carry `chat-<contextId>`. */
const CHAT_INVESTIGATION_PREFIX = "chat-";
const UNATTRIBUTED = "unattributed";

/** One sampled finding: expected vs actual behavior kept distinct. */
export interface ExampleFinding {
  expected: string;
  actual: string;
}

/** Finds the most recent root-cause record by ISO creation timestamp. */
export function findNewestRootCause(
  records: readonly RootCause[],
): RootCause | undefined {
  return records.reduce<RootCause | undefined>(
    (newest, record) =>
      !newest || record.created_at > newest.created_at ? record : newest,
    undefined,
  );
}

/** The sentence of an insight without a diagnosis, on its page and in the
 *  bug report. */
export const NOT_DIAGNOSED_SENTENCE =
  "AQuA recorded what went wrong, not why it happened.";

/** The sentence of an insight whose flag says "diagnosed" while no record
 *  of the diagnosis is loaded, on its page and in the bug report. */
export const DIAGNOSIS_NOT_LOADED_SENTENCE =
  "A diagnosis is recorded. Its text is not loaded.";

/**
 * Decides whether an insight is diagnosed: one rule for the tables of
 * insights, the page of an insight and the bug report.
 *
 * @param insight - The insight with the flag the tables of insights count.
 * @returns True when the flag says so; a loaded record alone does not make
 *   an insight diagnosed, since the tables do not see it.
 */
export function isInsightDiagnosed(
  insight: Pick<InsightView, "has_root_cause">,
): boolean {
  return insight.has_root_cause === true;
}

/** Reads one sampled finding defensively off an occurrence's `examples` array. */
export function readExampleFinding(
  raw: Record<string, unknown>,
): ExampleFinding {
  const nested = raw["finding"];
  const finding =
    nested && typeof nested === "object" && !Array.isArray(nested)
      ? (nested as Record<string, unknown>)
      : {};
  const readText = (k: string, from: Record<string, unknown>): string =>
    typeof from[k] === "string" ? (from[k] as string).trim() : "";

  const actual =
    readText("actual_behavior", finding) || readText("actual_behavior", raw);
  const expected =
    readText("expected_behavior", finding) ||
    readText("expected_behavior", raw);

  return { expected, actual };
}

/** Returns all unique evidence trajectory IDs carried by an occurrence. */
function extractOccurrenceTrajectoryIds(
  occurrence: InsightOccurrence,
): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const id of occurrence.evidence_trajectory_ids ?? []) {
    if (typeof id === "string" && id && !seen.has(id)) {
      seen.add(id);
      out.push(id);
    }
  }
  return out;
}

/** Reports whether an occurrence's investigation ID originated from a chat session. */
export function isChatInvestigation(investigationId: string): boolean {
  return investigationId.startsWith(CHAT_INVESTIGATION_PREFIX);
}

/** Extracts the chat context ID from a `chat-<contextId>` investigation ID. */
export function extractChatContextId(investigationId: string): string | null {
  const id = investigationId.slice(CHAT_INVESTIGATION_PREFIX.length);
  return id && id !== UNATTRIBUTED ? id : null;
}

/**
 * Formats a Markdown bug report with title, observed agent, state, impact,
 * permalink, what went wrong, the diagnosis with its root cause and its
 * proposed fix, and the evidence of the latest occurrence.
 *
 * @param args - The insight and what the page of the insight loaded;
 *   `state` is the state the page prints, `impactLine` is the line that says
 *   how much the insight matters, built from the numbers the page shows.
 * @returns The report as Markdown.
 */
export function formatBugReport(args: {
  insight: InsightView;
  state: string;
  impactLine: string;
  occurrences: readonly InsightOccurrence[];
  rootCause?: RootCause;
  origin?: string;
  agentKey?: AgentKey;
}): string {
  const {
    insight,
    state,
    impactLine,
    occurrences,
    rootCause,
    origin = "",
    agentKey,
  } = args;
  const permalink = `${origin}${buildAgentHref(
    `/insights/${encodeURIComponent(insight.insight_id)}`,
    agentKey,
  )}`;
  const title = insight.refined_label || insight.label;
  // The newest occurrence, by the order of "Evidence" on the page.
  const latest = [...occurrences].sort((a, b) =>
    compareNewestFirst(a.created_at, b.created_at),
  )[0];
  const trajectoryIds = latest ? extractOccurrenceTrajectoryIds(latest) : [];
  const subAgent = resolveSubAgent(insight);

  const lines: string[] = [
    `# [Bug report] ${title}`,
    "",
    `**Observed agent:** ${insight.observed_agent_key || "unknown"}`,
    ...(subAgent ? [`**Sub-agent:** ${subAgent}`] : []),
    `**State:** ${state}`,
    impactLine,
    `**Link:** ${permalink}`,
    "",
  ];

  if (insight.label && insight.label !== title) {
    lines.push(`**Original label:** ${insight.label}`, "");
  }

  // The headings of the page: what the investigations saw, then the
  // diagnosis with its two parts.
  if (insight.diagnosis) {
    lines.push("## What went wrong", "", insight.diagnosis, "");
  }
  lines.push("## Diagnosis", "");
  if (!isInsightDiagnosed(insight)) {
    lines.push(`Not diagnosed yet: ${NOT_DIAGNOSED_SENTENCE}`, "");
  } else if (!rootCause) {
    lines.push(DIAGNOSIS_NOT_LOADED_SENTENCE, "");
  } else {
    if (rootCause.summary) {
      lines.push(`**Root cause:** ${rootCause.summary}`, "");
    }
    const edits = rootCause.edits ?? [];
    if (edits.length === 0) {
      lines.push("**Proposed fix:** No code changes proposed.", "");
    } else {
      lines.push("**Proposed fix:** (not run or tested)", "");
      for (const edit of edits) {
        const place = `\`${edit.path}:${edit.start_line}-${edit.end_line}\``;
        lines.push(
          edit.rationale ? `- ${place}: ${edit.rationale}` : `- ${place}`,
        );
      }
      lines.push("");
    }
  }

  const firstExample = latest?.examples?.[0]
    ? readExampleFinding(latest.examples[0])
    : undefined;
  const hasFinding = Boolean(
    firstExample && (firstExample.expected || firstExample.actual),
  );
  if (latest && (hasFinding || trajectoryIds.length > 0)) {
    lines.push(`## ${formatEvidenceHeading(latest)}`, "");
    // Actual first, then expected: the order of the pair on the pages.
    if (firstExample?.actual) {
      lines.push(`- **Actual:** ${firstExample.actual}`);
    }
    if (firstExample?.expected) {
      lines.push(`- **Expected:** ${firstExample.expected}`);
    }
    if (hasFinding) lines.push("");
    if (trajectoryIds.length > 0) {
      lines.push("Trajectory IDs:", "");
      for (const trajectoryId of trajectoryIds) {
        lines.push(`- \`${trajectoryId}\``);
      }
      lines.push("");
    }
  }

  return lines.join("\n");
}

/** The heading of the evidence in the bug report: it says that the
 *  evidence is of one occurrence, and of which. */
function formatEvidenceHeading(latest: InsightOccurrence): string {
  const day = dayKey(latest.created_at);
  const source = isChatInvestigation(latest.investigation_id?.trim() ?? "")
    ? "recorded in chat"
    : "latest investigation";
  return day
    ? `Evidence (${source}, ${formatUtcDay(day)})`
    : `Evidence (${source})`;
}
