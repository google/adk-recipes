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

import type { ChatMessage, MessageSegment } from "./chat-types";

const ROLE_LABEL: Record<ChatMessage["role"], string> = {
  user: "You",
  assistant: "AQuA",
  system: "Note",
};

const MIN_REAL_EPOCH_MS = 1_000_000_000_000;

function segmentToMarkdown(seg: MessageSegment): string {
  switch (seg.kind) {
    case "text":
      return seg.text;
    case "tool": {
      const args = seg.args ? ` ${JSON.stringify(seg.args)}` : "";
      const callLine = `> Tool: \`${seg.name}\`${args}`;
      if (!seg.hasResult) return callLine;
      const rendered =
        typeof seg.result === "string"
          ? seg.result
          : JSON.stringify(seg.result, null, 2);
      return `${callLine}\n\n\`\`\`json\n${rendered}\n\`\`\``;
    }
    case "file":
      return `_[file: ${seg.file.name ?? seg.file.mimeType ?? "attachment"}]_`;
    case "data":
      return ["```json", JSON.stringify(seg.data, null, 2), "```"].join("\n");
    case "clarify": {
      const answer = seg.answer?.text;
      const suffix =
        typeof answer === "string" && answer.trim().length > 0
          ? `\n> Answer: ${answer}`
          : seg.answer
            ? "\n> Skipped"
            : "";
      return `> Question: ${seg.question}${suffix}`;
    }
    case "confirmation": {
      const decision = seg.answer
        ? seg.answer.confirmed
          ? "\n> Decision: Approved"
          : "\n> Decision: Declined"
        : "";
      return `> Confirmation: ${seg.hint}${decision}`;
    }
  }
}

export function conversationToMarkdown(
  messages: ChatMessage[],
  title = "Chat",
): string {
  const body = messages
    .map((m) => {
      const stamp =
        m.createdAt >= MIN_REAL_EPOCH_MS
          ? ` · ${new Date(m.createdAt).toISOString()}`
          : "";
      const header = `## ${ROLE_LABEL[m.role]}${stamp}`;
      const segs = m.segments
        .map(segmentToMarkdown)
        .filter(Boolean)
        .join("\n\n");
      return `${header}\n\n${segs}`;
    })
    .join("\n\n");
  return `# ${title}\n\n${body}\n`;
}

export function conversationToJson(messages: ChatMessage[]): string {
  return JSON.stringify(messages, null, 2);
}

function slugify(title: string): string {
  const base = title
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "");
  return base || "chat";
}

// Browser-only: serialize the chat and trigger a file download.
export function downloadConversation(
  messages: ChatMessage[],
  title: string,
  format: "markdown" | "json",
): void {
  const isMd = format === "markdown";
  const content = isMd
    ? conversationToMarkdown(messages, title)
    : conversationToJson(messages);
  const blob = new Blob([content], {
    type: isMd ? "text/markdown" : "application/json",
  });
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = `${slugify(title)}.${isMd ? "md" : "json"}`;
  document.body.appendChild(a);
  a.click();
  a.remove();
  URL.revokeObjectURL(url);
}
