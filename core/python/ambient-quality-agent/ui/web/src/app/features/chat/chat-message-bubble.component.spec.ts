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

import { TestBed } from "@angular/core/testing";
import { describe, expect, it } from "vitest";
import type { ChatMessage } from "../../lib/chat-types";
import { provideAquaIcons } from "../../shared/icon-registry";
import { ChatMessageBubbleComponent } from "./chat-message-bubble.component";

describe("ChatMessageBubbleComponent", () => {
  it("sizes the edit field of a message to its text", () => {
    TestBed.configureTestingModule({ providers: [provideAquaIcons()] });
    const message: ChatMessage = {
      id: "m-1",
      role: "user",
      createdAt: 1,
      segments: [{ kind: "text", text: "First line\nSecond line" }],
    };
    const fixture = TestBed.createComponent(ChatMessageBubbleComponent);
    fixture.componentRef.setInput("message", message);
    fixture.detectChanges();

    fixture.componentInstance.startEdit("First line\nSecond line");
    fixture.detectChanges();

    // The style of the field hides what overflows it, so a field that the
    // autosize directive does not size cuts every line after the first.
    const field = (fixture.nativeElement as HTMLElement).querySelector(
      "textarea.edit-textarea",
    );
    expect(field?.classList.contains("cdk-textarea-autosize")).toBe(true);
  });
});
