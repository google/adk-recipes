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

import { provideHttpClient } from "@angular/common/http";
import { provideHttpClientTesting } from "@angular/common/http/testing";
import { TestBed } from "@angular/core/testing";
import { provideRouter } from "@angular/router";
import { describe, expect, it, vi } from "vitest";
import type { StoredContext } from "../lib/lha-contexts";
import { provideAquaIcons } from "../shared/icon-registry";
import { RailChatsComponent } from "./rail-chats.component";

function renderRailChats(options: {
  expanded?: boolean;
  chats?: readonly StoredContext[];
  onChatRoute?: boolean;
  activeContextId?: string | null;
  error?: unknown;
}) {
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      provideHttpClient(),
      provideHttpClientTesting(),
      provideAquaIcons(),
    ],
  });
  const fixture = TestBed.createComponent(RailChatsComponent);
  fixture.componentRef.setInput("expanded", options.expanded ?? true);
  fixture.componentRef.setInput("chats", options.chats ?? []);
  fixture.componentRef.setInput("onChatRoute", options.onChatRoute ?? false);
  fixture.componentRef.setInput(
    "activeContextId",
    options.activeContextId ?? null,
  );
  fixture.componentRef.setInput("error", options.error);
  fixture.detectChanges();
  return fixture;
}

describe("RailChatsComponent", () => {
  it("says there are no chats yet for an empty list without an error and hides the search field", () => {
    const fixture = renderRailChats({ chats: [], error: undefined });
    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector(".rail-chats-error")).toBeNull();
    expect(el.querySelector("aqua-search-field")).toBeNull();
    expect(el.querySelector(".rail-chats-note")?.textContent?.trim()).toBe(
      "No chats yet.",
    );
  });

  it("shows the failed read and retry button when the read failed", () => {
    const fixture = renderRailChats({
      chats: [],
      error: new Error("GET /api/chats -> 502"),
    });
    const retrySpy = vi.fn();
    fixture.componentInstance.retry.subscribe(retrySpy);
    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector(".rail-chats-error")?.textContent).toContain(
      "Couldn't load the chats.",
    );
    expect(el.querySelector(".rail-chats-note")).toBeNull();
    (el.querySelector(".rail-chats-retry") as HTMLButtonElement).click();
    expect(retrySpy).toHaveBeenCalledTimes(1);
  });

  it("groups chats by date, filters them by search, and highlights the active chat", () => {
    const now = new Date();
    const yesterday = new Date(now.getTime() - 24 * 60 * 60 * 1000);
    const chats: StoredContext[] = [
      {
        context_id: "ctx-today",
        task_ids: ["t1"],
        updated_at: now.toISOString(),
        title: "Worst insights right now",
      },
      {
        context_id: "ctx-prev",
        task_ids: ["t2"],
        updated_at: yesterday.toISOString(),
        title: "Policy lookup regression",
      },
    ];
    const fixture = renderRailChats({
      chats,
      onChatRoute: true,
      activeContextId: "ctx-today",
    });
    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector("aqua-search-field")).not.toBeNull();
    const labels = Array.from(el.querySelectorAll(".group-label")).map((n) =>
      n.textContent?.trim(),
    );
    expect(labels).toEqual(["Today", "Yesterday"]);
    const active = el.querySelector("a.aqua-rail-row-active");
    expect(active?.textContent?.trim()).toBe("Worst insights right now");
    expect(active?.getAttribute("aria-current")).toBe("page");

    fixture.componentInstance.query.set("policy");
    fixture.detectChanges();
    const remaining = Array.from(el.querySelectorAll("ul.group-list a")).map(
      (a) => a.textContent?.trim(),
    );
    expect(remaining).toEqual(["Policy lookup regression"]);
  });

  it("marks a chat that recorded a diagnosis with the check of a diagnosed insight", () => {
    const now = new Date().toISOString();
    const fixture = renderRailChats({
      chats: [
        {
          context_id: "ctx-rca",
          task_ids: ["t1"],
          updated_at: now,
          title: "Diagnose skipped policy lookups",
          has_root_cause: true,
        },
        {
          context_id: "ctx-plain",
          task_ids: ["t2"],
          updated_at: now,
          title: "Worst insights right now",
        },
      ],
    });
    const rows = [
      ...(fixture.nativeElement as HTMLElement).querySelectorAll(
        "ul.group-list a",
      ),
    ];
    expect(
      rows.map((row) => [
        row.textContent?.replace(/\s+/g, " ").trim(),
        row.querySelector("mat-icon.chat-diagnosed") !== null,
      ]),
    ).toEqual([
      ["Diagnose skipped policy lookups, diagnosis recorded", true],
      ["Worst insights right now", false],
    ]);
    // The check is for the eye; the words after the title say it.
    expect(
      rows[0]?.querySelector(".chat-diagnosed")?.getAttribute("aria-hidden"),
    ).toBe("true");
  });

  it("collapses to a single Chat icon link when the rail is collapsed", () => {
    const fixture = renderRailChats({ expanded: false, onChatRoute: true });
    const el = fixture.nativeElement as HTMLElement;
    const link = el.querySelector("a.aqua-rail-row-collapsed");
    expect(link).not.toBeNull();
    expect(link?.textContent?.trim()).toBe("Chat");
    expect(link?.classList.contains("aqua-rail-row-active")).toBe(true);
    expect(el.querySelector("aqua-search-field")).toBeNull();
  });
});
