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

// The step view's model of a stored ATIF document. Nested, unlike the flat
// `TrajectoryDoc` of the two other sources: a step holds calls, results,
// parts and subagents, and each item its own markers.

/** One `extra.aqua.missing` entry: data absent from the record, by the path
 *  relative to the object that lacks it. */
export interface AtifMarker {
  path: string;
  reason: string;
  detail: string | null;
}

/** `extra.aqua.error`: AQuA's reading of the producer's error conventions. */
export interface AtifError {
  type: string | null;
  message: string | null;
}

export type AtifPart =
  | {
      kind: "text";
      /** The part's place on its holder: `message`, `message[0]`, `content`,
       *  or `extra.aqua.message[0]`. */
      name: string;
      text: string;
      markers: AtifMarker[];
    }
  | {
      kind: "media";
      /** The part's `type`: `image`, `audio` or `file`, or a type from a
       *  newer ATIF version. */
      partType: string;
      mediaType: string | null;
      /** `source.path` as the producer wrote it. */
      path: string | null;
      /** The part's path from the document root: the `location` of its
       *  attachment entry, when it has one. */
      location: string;
      markers: AtifMarker[];
    }
  | { kind: "unknown"; partType: string; raw: unknown; markers: AtifMarker[] };

export interface AtifSubagentRef {
  path: string;
  trajectoryId: string | null;
  trajectoryPath: string | null;
  sessionId: string | null;
  markers: AtifMarker[];
  /** The embedded subagent, when this reference is the first to resolve to
   *  it. */
  trajectory: AtifTrajectory | null;
  /** The resolved subagent's `trajectory_id`, when an earlier reference
   *  already shows it. */
  shownElsewhere: string | null;
}

export interface AtifResult {
  path: string;
  sourceCallId: string | null;
  content: AtifPart[];
  markers: AtifMarker[];
  error: AtifError | null;
  subagents: AtifSubagentRef[];
}

export interface AtifToolCall {
  path: string;
  toolCallId: string | null;
  functionName: string | null;
  arguments: unknown;
  results: AtifResult[];
  markers: AtifMarker[];
}

export interface AtifStep {
  path: string;
  stepId: string;
  source: string;
  timestamp: string | null;
  modelName: string | null;
  message: AtifPart[];
  reasoning: string | null;
  toolCalls: AtifToolCall[];
  /** Results with no `source_call_id`, or one that names no call. */
  unpairedResults: AtifResult[];
  metrics: Record<string, unknown> | null;
  isCopiedContext: boolean;
  /** A `system` step with `extra.context_management.boundary: "replace"`. */
  isContextBoundary: boolean;
  markers: AtifMarker[];
  error: AtifError | null;
}

export interface AtifTrajectory {
  /** `""` for the root; `subagent_trajectories[i]` paths below it. */
  path: string;
  trajectoryId: string | null;
  sessionId: string | null;
  schemaVersion: string | null;
  agentName: string | null;
  agentVersion: string | null;
  agentModel: string | null;
  steps: AtifStep[];
  finalMetrics: Record<string, unknown> | null;
  /** Markers on the trajectory, its `agent` and its `final_metrics`, with
   *  the last two's paths prefixed. */
  markers: AtifMarker[];
  error: AtifError | null;
  /** Embedded subagents no reference resolves to. */
  unreferencedSubagents: AtifTrajectory[];
}

export interface AtifTrajectoryDoc {
  root: AtifTrajectory;
}
