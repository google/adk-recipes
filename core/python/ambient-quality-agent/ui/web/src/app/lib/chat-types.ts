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

export interface ChatMessage {
  id: string;
  role: "user" | "assistant" | "system";
  segments: MessageSegment[];
  pending?: boolean;
  createdAt: number;
  taskId?: string;
  /** A system message that says a failure: drawn as an alert line. */
  tone?: "error";
}

export type MessageSegment =
  | { kind: "text"; text: string }
  | { kind: "data"; mime: string | undefined; data: unknown }
  | {
      kind: "tool";
      callId: string | null;
      name: string;
      args: Record<string, unknown> | null;
      result?: unknown;
      hasResult?: boolean;
    }
  | {
      kind: "clarify";
      callId: string | null;
      question: string;
      choices: string[];
      answer?: { confirmed: boolean; text: string | null };
    }
  | {
      kind: "confirmation";
      callId: string | null;
      hint: string;
      originalCall: {
        name: string;
        args: Record<string, unknown> | null;
      } | null;
      payload: Record<string, unknown> | null;
      answer?: { confirmed: boolean; text: string | null };
    }
  | {
      kind: "file";
      file: {
        bytes?: string;
        uri?: string;
        mimeType?: string;
        name?: string;
      };
    };
