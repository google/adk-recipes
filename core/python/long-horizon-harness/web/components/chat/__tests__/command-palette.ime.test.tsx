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

import { describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen } from "@testing-library/react";

vi.mock("@tanstack/react-router", () => ({
  useNavigate: () => vi.fn(),
}));

import { CommandPalette } from "@/components/chat/command-palette";
import { IME_COMPOSING_KEY_CODE } from "@/lib/ime";

function setup() {
  const onOpenChange = vi.fn();
  const onNewChat = vi.fn();
  render(
    <CommandPalette
      open
      onOpenChange={onOpenChange}
      sessions={[]}
      activeContextId={null}
      onNewChat={onNewChat}
      onExport={vi.fn()}
      canExport={false}
    />,
  );
  const input = screen.getByPlaceholderText(/search sessions/i);
  return { onOpenChange, onNewChat, input };
}

describe("CommandPalette — IME composition", () => {
  it("does not select an item on Enter while composing", () => {
    const { onNewChat, input } = setup();
    fireEvent.keyDown(input, { key: "Enter", isComposing: true });
    fireEvent.keyDown(input, { key: "Enter", keyCode: IME_COMPOSING_KEY_CODE });
    expect(onNewChat).not.toHaveBeenCalled();
    fireEvent.keyDown(input, { key: "Enter" });
    expect(onNewChat).toHaveBeenCalledOnce();
  });

  it("does not close on Escape while composing", () => {
    const { onOpenChange, input } = setup();
    fireEvent.keyDown(input, { key: "Escape", isComposing: true });
    expect(onOpenChange).not.toHaveBeenCalled();
    fireEvent.keyDown(input, { key: "Escape" });
    expect(onOpenChange).toHaveBeenCalledWith(false);
  });
});
