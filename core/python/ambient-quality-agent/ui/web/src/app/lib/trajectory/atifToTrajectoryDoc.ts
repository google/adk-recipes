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

import type { AtifDisabledCheck, TrajectoryAttachment } from "../aqua-types";
import { isRecord } from "../tool-response";
import type {
  AtifError,
  AtifMarker,
  AtifPart,
  AtifResult,
  AtifStep,
  AtifSubagentRef,
  AtifToolCall,
  AtifTrajectory,
  AtifTrajectoryDoc,
} from "./atifTypes";

type Json = Record<string, unknown>;

/** One trajectory's embedded subagents, by `trajectory_id`; the first
 *  subagent with a key wins. */
interface SubagentScope {
  byId: Map<string, { value: Json; path: string }>;
}

interface Walk {
  /** Subagents already placed under a reference or listed, so each is
   *  shown once and a reference back to an enclosing subagent cannot
   *  recurse. */
  placed: Map<Json, string>;
}

const IDENTIFIER = /^[A-Za-z_][A-Za-z0-9_]*$/;

function readString(value: unknown): string | null {
  return typeof value === "string" ? value : null;
}

function readNumber(value: unknown): number | null {
  return typeof value === "number" && Number.isFinite(value) ? value : null;
}

/** Appends one segment to a path the way `aqua_atif.format_json_path` writes
 *  it, so the result matches an attachment entry's `location`. */
function buildPath(base: string, segment: string | number): string {
  if (typeof segment === "number") return `${base}[${segment}]`;
  if (IDENTIFIER.test(segment)) return base ? `${base}.${segment}` : segment;
  return `${base}[${JSON.stringify(segment)}]`;
}

function readAqua(holder: Json): Json | null {
  const extra = holder["extra"];
  if (!isRecord(extra)) return null;
  return isRecord(extra["aqua"]) ? extra["aqua"] : null;
}

function readMarkers(holder: Json, prefix = ""): AtifMarker[] {
  const missing = readAqua(holder)?.["missing"];
  if (!Array.isArray(missing)) return [];
  const markers: AtifMarker[] = [];
  for (const entry of missing) {
    if (!isRecord(entry)) continue;
    const path = readString(entry["path"]);
    const reason = readString(entry["reason"]);
    if (path === null || reason === null) continue;
    markers.push({
      path: prefix ? `${prefix}.${path}` : path,
      reason,
      detail: readString(entry["detail"]),
    });
  }
  return markers;
}

function readError(holder: Json): AtifError | null {
  const error = readAqua(holder)?.["error"];
  if (!isRecord(error)) return null;
  return {
    type: readString(error["type"]),
    message: readString(error["message"]),
  };
}

function readPartList(
  value: unknown[],
  fieldPath: string,
  namePrefix: string,
  markers: AtifMarker[],
): AtifPart[] {
  const parts: AtifPart[] = [];
  value.forEach((part, index) => {
    const name = `${namePrefix}[${index}]`;
    const partMarkers = markers.filter((m) => m.path === name);
    for (const marker of partMarkers)
      markers.splice(markers.indexOf(marker), 1);
    if (!isRecord(part)) {
      parts.push({
        kind: "unknown",
        partType: "",
        raw: part,
        markers: partMarkers,
      });
      return;
    }
    const type = readString(part["type"]) ?? "";
    if (type === "text") {
      parts.push({
        kind: "text",
        name,
        text: readString(part["text"]) ?? "",
        markers: partMarkers,
      });
      return;
    }
    const source = part["source"];
    if (!isRecord(source)) {
      parts.push({
        kind: "unknown",
        partType: type,
        raw: part,
        markers: partMarkers,
      });
      return;
    }
    parts.push({
      kind: "media",
      partType: type,
      mediaType: readString(source["media_type"]),
      path: readString(source["path"]),
      location: buildPath(fieldPath, index),
      markers: partMarkers,
    });
  });
  return parts;
}

/** Reads a `message` or `content` into parts.
 *
 * When the native field is empty (`""`, absent, or `[]`), falls back to the
 * `extra.aqua` bridge list (`extra.aqua.message` or `extra.aqua.content`).
 * Markers that belong to one part (`message[1]`, `extra.aqua.message[1]`) move
 * from the holder's list to the part. */
function readContent(
  holder: Json,
  holderPath: string,
  field: "message" | "content",
  markers: AtifMarker[],
): AtifPart[] {
  const value = holder[field];
  const isEmpty =
    value === undefined ||
    value === null ||
    value === "" ||
    (Array.isArray(value) && value.length === 0);
  const bridge = isEmpty ? readAqua(holder)?.[field] : undefined;
  if (Array.isArray(bridge) && bridge.length > 0) {
    const fieldPath = buildPath(
      buildPath(buildPath(holderPath, "extra"), "aqua"),
      field,
    );
    return readPartList(bridge, fieldPath, `extra.aqua.${field}`, markers);
  }
  if (typeof value === "string") {
    return [
      {
        kind: "text",
        name: field,
        text: value,
        markers: [],
      },
    ];
  }
  if (!Array.isArray(value)) return [];
  return readPartList(value, buildPath(holderPath, field), field, markers);
}

function readMetrics(value: unknown): Record<string, unknown> | null {
  if (!isRecord(value)) return null;
  const { extra: _extra, ...rest } = value;
  return rest;
}

function buildSubagentScope(trajectory: Json, path: string): SubagentScope {
  const scope: SubagentScope = { byId: new Map() };
  const subagents = trajectory["subagent_trajectories"];
  if (!Array.isArray(subagents)) return scope;
  subagents.forEach((subagent, index) => {
    if (!isRecord(subagent)) return;
    const entry = {
      value: subagent,
      path: buildPath(buildPath(path, "subagent_trajectories"), index),
    };
    const id = readString(subagent["trajectory_id"]);
    if (id !== null && !scope.byId.has(id)) scope.byId.set(id, entry);
  });
  return scope;
}

/** Resolves a reference as `aqua_atif.resolve_subagent` does: by non-empty
 *  `trajectory_id`, in the holding trajectory and then each enclosing one. */
function resolveSubagent(
  ref: Json,
  scopes: SubagentScope[],
): { value: Json; path: string; scopes: SubagentScope[] } | null {
  const id = readString(ref["trajectory_id"]);
  if (!id) return null;
  for (const [index, scope] of scopes.entries()) {
    const found = scope.byId.get(id);
    // The subagent's own enclosing trajectories start where it was found.
    if (found) return { ...found, scopes: scopes.slice(index) };
  }
  return null;
}

function convertResult(
  result: Json,
  path: string,
  scopes: SubagentScope[],
  walk: Walk,
): AtifResult {
  const markers = readMarkers(result);
  const content = readContent(result, path, "content", markers);
  const subagents: AtifSubagentRef[] = [];
  const refs = result["subagent_trajectory_ref"];
  if (Array.isArray(refs)) {
    refs.forEach((ref, index) => {
      if (!isRecord(ref)) return;
      const refPath = buildPath(
        buildPath(path, "subagent_trajectory_ref"),
        index,
      );
      const found = resolveSubagent(ref, scopes);
      let trajectory: AtifTrajectory | null = null;
      let shownElsewhere: string | null = null;
      if (found) {
        const placedAs = walk.placed.get(found.value);
        if (placedAs !== undefined) {
          shownElsewhere = placedAs;
        } else {
          walk.placed.set(
            found.value,
            readString(found.value["trajectory_id"]) ?? "",
          );
          trajectory = convertTrajectory(
            found.value,
            found.path,
            found.scopes,
            walk,
          );
        }
      }
      subagents.push({
        path: refPath,
        trajectoryId: readString(ref["trajectory_id"]),
        trajectoryPath: readString(ref["trajectory_path"]),
        sessionId: readString(ref["session_id"]),
        markers: readMarkers(ref),
        trajectory,
        shownElsewhere,
      });
    });
  }
  return {
    path,
    sourceCallId: readString(result["source_call_id"]),
    content,
    markers,
    error: readError(result),
    subagents,
  };
}

function convertStep(
  step: Json,
  path: string,
  scopes: SubagentScope[],
  walk: Walk,
): AtifStep {
  const metrics = isRecord(step["metrics"]) ? step["metrics"] : null;
  const markers = [
    ...readMarkers(step),
    ...(metrics ? readMarkers(metrics, "metrics") : []),
  ];
  const message = readContent(step, path, "message", markers);

  const toolCalls: AtifToolCall[] = [];
  if (Array.isArray(step["tool_calls"])) {
    step["tool_calls"].forEach((call, index) => {
      if (!isRecord(call)) return;
      const callPath = buildPath(buildPath(path, "tool_calls"), index);
      toolCalls.push({
        path: callPath,
        toolCallId: readString(call["tool_call_id"]),
        functionName: readString(call["function_name"]),
        arguments: call["arguments"],
        results: [],
        markers: readMarkers(call),
      });
    });
  }

  const unpairedResults: AtifResult[] = [];
  const observation = step["observation"];
  const results = isRecord(observation) ? observation["results"] : undefined;
  if (Array.isArray(results)) {
    const resultsPath = buildPath(buildPath(path, "observation"), "results");
    results.forEach((result, index) => {
      if (!isRecord(result)) return;
      const converted = convertResult(
        result,
        buildPath(resultsPath, index),
        scopes,
        walk,
      );
      const calls = toolCalls.filter(
        (call) =>
          converted.sourceCallId !== null &&
          call.toolCallId === converted.sourceCallId,
      );
      if (calls.length === 0) unpairedResults.push(converted);
      for (const call of calls) call.results.push(converted);
    });
  }

  const source = readString(step["source"]) ?? "";
  const extra = isRecord(step["extra"]) ? step["extra"] : {};
  const contextManagement = isRecord(extra["context_management"])
    ? extra["context_management"]
    : {};
  const stepId = step["step_id"];
  return {
    path,
    stepId:
      typeof stepId === "string" || typeof stepId === "number"
        ? String(stepId)
        : "",
    source,
    timestamp: readString(step["timestamp"]),
    modelName: readString(step["model_name"]),
    message,
    reasoning: readString(step["reasoning_content"]),
    toolCalls,
    unpairedResults,
    metrics: readMetrics(metrics),
    isCopiedContext: step["is_copied_context"] === true,
    isContextBoundary:
      source === "system" && contextManagement["boundary"] === "replace",
    markers,
    error: readError(step),
  };
}

function convertTrajectory(
  trajectory: Json,
  path: string,
  enclosing: SubagentScope[],
  walk: Walk,
): AtifTrajectory {
  const scopes = [buildSubagentScope(trajectory, path), ...enclosing];
  const agent = isRecord(trajectory["agent"]) ? trajectory["agent"] : null;
  const finalMetrics = isRecord(trajectory["final_metrics"])
    ? trajectory["final_metrics"]
    : null;
  const markers = [
    ...readMarkers(trajectory),
    ...(agent ? readMarkers(agent, "agent") : []),
    ...(finalMetrics ? readMarkers(finalMetrics, "final_metrics") : []),
  ];

  const steps: AtifStep[] = [];
  if (Array.isArray(trajectory["steps"])) {
    const stepsPath = buildPath(path, "steps");
    trajectory["steps"].forEach((step, index) => {
      if (!isRecord(step)) return;
      steps.push(convertStep(step, buildPath(stepsPath, index), scopes, walk));
    });
  }

  const unreferencedSubagents: AtifTrajectory[] = [];
  if (Array.isArray(trajectory["subagent_trajectories"])) {
    const subagentsPath = buildPath(path, "subagent_trajectories");
    trajectory["subagent_trajectories"].forEach((subagent, index) => {
      if (!isRecord(subagent) || walk.placed.has(subagent)) return;
      walk.placed.set(subagent, readString(subagent["trajectory_id"]) ?? "");
      unreferencedSubagents.push(
        convertTrajectory(
          subagent,
          buildPath(subagentsPath, index),
          scopes,
          walk,
        ),
      );
    });
  }

  return {
    path,
    trajectoryId: readString(trajectory["trajectory_id"]),
    sessionId: readString(trajectory["session_id"]),
    schemaVersion: readString(trajectory["schema_version"]),
    agentName: agent ? readString(agent["name"]) : null,
    agentVersion: agent ? readString(agent["version"]) : null,
    agentModel: agent ? readString(agent["model_name"]) : null,
    steps,
    finalMetrics: readMetrics(finalMetrics),
    markers,
    error: readError(trajectory),
    unreferencedSubagents,
  };
}

/** Converts a stored ATIF document into the step view's model.
 *
 * 1. Pairs each step's `tool_calls` with its `observation.results` by
 *    `tool_call_id` and `source_call_id`: a call holds every result with its
 *    id, and a result with no `source_call_id` (or one naming no call) stays
 *    on its step under no call.
 * 2. Reads `extra.aqua.error` on results, steps and trajectories.
 * 3. Nests each embedded subagent under the first reference that resolves to
 *    it by `trajectory_id`; a subagent no reference resolves to is listed on
 *    its trajectory.
 * 4. Collects `extra.aqua.missing` markers on every object that holds them.
 *
 * The document is untrusted: every value is checked for its type, and a
 * value of the wrong shape is skipped rather than thrown on.
 *
 * @param document - The bundle's `atif`, as `format_bundle` returns it.
 * @returns The view model, or null when the document is not an object.
 */
export function atifToTrajectoryDoc(
  document: unknown,
): AtifTrajectoryDoc | null {
  if (!isRecord(document)) return null;
  const walk: Walk = { placed: new Map() };
  return { root: convertTrajectory(document, "", [], walk) };
}

/** The bundle's `disabled_checks`, keeping only well-formed entries, so an
 *  old or damaged manifest row cannot break the page.
 *
 * @param value - The bundle's `disabled_checks`.
 * @returns Entries with string `check_id`, `name` and `summary`; `holders`
 *   empty when it is missing or malformed.
 */
export function readDisabledChecks(value: unknown): AtifDisabledCheck[] {
  if (!Array.isArray(value)) return [];
  const checks: AtifDisabledCheck[] = [];
  for (const entry of value) {
    if (!isRecord(entry)) continue;
    const checkId = readString(entry["check_id"]);
    const name = readString(entry["name"]);
    const summary = readString(entry["summary"]);
    if (checkId === null || name === null || summary === null) continue;
    const holders = Array.isArray(entry["holders"]) ? entry["holders"] : [];
    checks.push({
      check_id: checkId,
      name,
      summary,
      holders: holders.filter((path) => typeof path === "string"),
    });
  }
  return checks;
}

/** The bundle's `attachments`, keeping only entries whose fields have their
 *  types.
 *
 * @param value - The bundle's `attachments`.
 * @returns The well-formed entries.
 */
export function readAttachments(value: unknown): TrajectoryAttachment[] {
  if (!Array.isArray(value)) return [];
  const entries: TrajectoryAttachment[] = [];
  for (const entry of value) {
    if (!isRecord(entry)) continue;
    const location = readString(entry["location"]);
    const uri = readString(entry["uri"]);
    const mediaType = readString(entry["media_type"]);
    const sha256 = readString(entry["sha256"]);
    const sizeBytes = readNumber(entry["size_bytes"]);
    if (
      location === null ||
      uri === null ||
      mediaType === null ||
      sha256 === null ||
      sizeBytes === null
    ) {
      continue;
    }
    entries.push({
      location,
      uri,
      media_type: mediaType,
      sha256,
      size_bytes: sizeBytes,
    });
  }
  return entries;
}
