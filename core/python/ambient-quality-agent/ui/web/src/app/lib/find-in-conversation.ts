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

import { findToolLabel } from "./chat-segments";
import type { ChatMessage, MessageSegment } from "./chat-types";
import { isRecord } from "./tool-response";

/**
 * Collects the texts of a recorded diagnosis that the chat shows: the root
 * cause and, for each code change, its file, its reason and its lines.
 *
 * @param result - The result of a tool call.
 * @returns The texts, or an empty list for a result without a record.
 */
function listDiagnosisTexts(result: unknown): string[] {
  if (!isRecord(result) || !isRecord(result["record"])) return [];
  const record = result["record"];
  const texts: unknown[] = [record["summary"]];
  const edits = Array.isArray(record["edits"]) ? record["edits"] : [];
  for (const edit of edits) {
    if (!isRecord(edit)) continue;
    texts.push(edit["path"], edit["rationale"], edit["before"], edit["after"]);
  }
  return texts.filter((text): text is string => typeof text === "string");
}

function segmentText(seg: MessageSegment): string {
  switch (seg.kind) {
    case "text":
      return seg.text;
    case "tool":
      // The title of the panel, the name of the tool and, for a recorded
      // diagnosis, the text the panel shows. Arguments and results of
      // other tools stay out: their panels are closed.
      return [
        findToolLabel(seg.name) ?? "",
        seg.name,
        ...listDiagnosisTexts(seg.result),
      ].join("\n");
    case "clarify":
      return seg.question;
    case "confirmation":
      return seg.hint;
    case "file":
      return seg.file.name ?? "";
    default:
      return "";
  }
}

function messageSearchText(message: ChatMessage): string {
  return message.segments.map(segmentText).join("\n").toLowerCase();
}

// Ordered ids of messages whose searchable text contains `query`. Empty/blank
// query matches nothing.
export function findMatches(messages: ChatMessage[], query: string): string[] {
  const q = query.trim().toLowerCase();
  if (!q) return [];
  return messages
    .filter((m) => messageSearchText(m).includes(q))
    .map((m) => m.id);
}
