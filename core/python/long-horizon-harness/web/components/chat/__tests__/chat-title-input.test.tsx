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

import { createRef } from "react";
import { describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen } from "@testing-library/react";
import {
  ChatTitleInput,
  type ChatTitleControls,
} from "@/components/chat/chat-title-controls";
import { IME_COMPOSING_KEY_CODE } from "@/lib/ime";

function setup() {
  const controls: ChatTitleControls = {
    editing: true,
    startEditing: vi.fn(),
    draft: "제목",
    setDraft: vi.fn(),
    saving: false,
    commit: vi.fn().mockResolvedValue(undefined),
    cancel: vi.fn(),
    inputRef: createRef<HTMLInputElement>(),
    deleteOpen: false,
    setDeleteOpen: vi.fn(),
    deleting: false,
    deleteError: null,
    confirmDelete: vi.fn().mockResolvedValue(undefined),
  };
  render(<ChatTitleInput controls={controls} />);
  return { controls, input: screen.getByRole("textbox") };
}

describe("ChatTitleInput", () => {
  it("ignores Enter and Escape while an IME is composing", () => {
    const { controls, input } = setup();
    fireEvent.keyDown(input, { key: "Enter", isComposing: true });
    fireEvent.keyDown(input, { key: "Enter", keyCode: IME_COMPOSING_KEY_CODE });
    fireEvent.keyDown(input, { key: "Escape", isComposing: true });
    expect(controls.commit).not.toHaveBeenCalled();
    expect(controls.cancel).not.toHaveBeenCalled();
  });

  it("commits on Enter and cancels on Escape otherwise", () => {
    const { controls, input } = setup();
    fireEvent.keyDown(input, { key: "Enter" });
    expect(controls.commit).toHaveBeenCalledOnce();
    fireEvent.keyDown(input, { key: "Escape" });
    expect(controls.cancel).toHaveBeenCalledOnce();
  });
});
