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

import { TestbedHarnessEnvironment } from "@angular/cdk/testing/testbed";
import { Component, signal } from "@angular/core";
import { TestBed } from "@angular/core/testing";
import { MatButtonHarness } from "@angular/material/button/testing";
import { provideRouter, Router } from "@angular/router";
import { describe, expect, it, vi } from "vitest";
import { getSharedMarkdownParser } from "../lib/markdown-renderer";
import { provideAquaIcons } from "../shared/icon-registry";
import { CodeComponent } from "./code.component";
import { DiffComponent } from "./diff.component";
import { MarkdownComponent } from "./markdown.component";

@Component({
  imports: [MarkdownComponent, CodeComponent, DiffComponent],
  template: `
    <aqua-markdown [markdown]="md()" [agentKey]="agentKey()" />
    <aqua-code [code]="code()" language="py" />
    <aqua-diff [oldString]="oldText" [newString]="newText" />
    <aqua-diff
      class="captioned"
      caption="app/agent.py:42-44"
      [oldString]="oldText"
      [newString]="newText"
    />
  `,
})
class RichTextHostComponent {
  readonly md = signal(
    [
      "See [Insight 1](/insights/ins-1) and [Docs](https://example.com).",
      "![tracker](https://evil.example/pixel.png)",
      '<img src="https://evil.example/raw.png" alt="raw" />',
      "[bad](javascript:alert(1))",
    ].join("\n\n"),
  );
  readonly agentKey = signal<string | undefined>("travel_desk_agent");
  readonly code = signal("def greet(name):\n    return f'hi {name}'");
  readonly oldText = "timeout = 5\nretries = 1\n";
  readonly newText = "timeout = 30\nretries = 1\n";
}

describe("Markdown, Code, and Diff design components", () => {
  it("reuses one shared Marked parser instance across calls", () => {
    expect(getSharedMarkdownParser()).toBe(getSharedMarkdownParser());
  });

  it("drops remote images, strips unsafe links, and routes internal links via Router", () => {
    TestBed.configureTestingModule({
      providers: [provideRouter([]), provideAquaIcons()],
    });
    const fixture = TestBed.createComponent(RichTextHostComponent);
    const router = TestBed.inject(Router);
    const navSpy = vi.spyOn(router, "navigateByUrl").mockResolvedValue(true);
    fixture.detectChanges();

    const host = fixture.nativeElement as HTMLElement;
    // Zero <img> tags in DOM — remote markdown & raw HTML images are dropped.
    expect(host.querySelectorAll("img").length).toBe(0);
    expect(host.textContent).toContain("[tracker]");

    // Unsafe javascript: scheme is stripped to plain text.
    const links = Array.from(host.querySelectorAll("a"));
    expect(links.length).toBe(2);

    const internalLink = links[0] as HTMLAnchorElement;
    expect(internalLink.getAttribute("href")).toBe(
      "/insights/ins-1?agent=travel_desk_agent",
    );
    expect(internalLink.getAttribute("target")).toBeNull();
    internalLink.click();
    expect(navSpy).toHaveBeenCalledWith(
      "/insights/ins-1?agent=travel_desk_agent",
    );

    const externalLink = links[1] as HTMLAnchorElement;
    expect(externalLink.getAttribute("href")).toBe("https://example.com");
    expect(externalLink.getAttribute("target")).toBe("_blank");
    expect(externalLink.getAttribute("rel")).toContain("noopener");
  });

  it("highlights code tokens via Prism and copies text with Material button", async () => {
    TestBed.configureTestingModule({
      providers: [provideRouter([]), provideAquaIcons()],
    });
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, "clipboard", {
      value: { writeText },
      configurable: true,
    });

    const fixture = TestBed.createComponent(RichTextHostComponent);
    fixture.detectChanges();
    const loader = TestbedHarnessEnvironment.loader(fixture);

    const host = fixture.nativeElement as HTMLElement;
    expect(
      host.querySelectorAll("aqua-code .token.keyword").length,
    ).toBeGreaterThan(0);

    const copyBtn = await loader.getHarness(
      MatButtonHarness.with({ selector: 'button[aria-label="Copy code"]' }),
    );
    await copyBtn.click();
    expect(writeText).toHaveBeenCalledWith(
      "def greet(name):\n    return f'hi {name}'",
    );
  });

  it("renders removed, added, and context lines in DiffComponent", () => {
    TestBed.configureTestingModule({
      providers: [provideRouter([]), provideAquaIcons()],
    });
    const fixture = TestBed.createComponent(RichTextHostComponent);
    fixture.detectChanges();

    const host = fixture.nativeElement as HTMLElement;
    expect(
      host.querySelector('aqua-diff [data-kind="removed"]')?.textContent,
    ).toContain("timeout = 5");
    expect(
      host.querySelector('aqua-diff [data-kind="added"]')?.textContent,
    ).toContain("timeout = 30");
    expect(
      host.querySelector('aqua-diff [data-kind="context"]')?.textContent,
    ).toContain("retries = 1");
    // A diff without a caption has no line for one; with one, the place
    // of the change starts the box.
    expect(host.querySelector("aqua-diff:not(.captioned) .caption")).toBeNull();
    expect(
      host.querySelector("aqua-diff.captioned .box")?.firstElementChild
        ?.textContent,
    ).toBe("app/agent.py:42-44");
    // The removed and the added line are one block: round corners at its
    // first and at its last line only.
    const changed = [
      ...host.querySelectorAll<HTMLElement>(
        'aqua-diff:not(.captioned) [data-kind="removed"], aqua-diff:not(.captioned) [data-kind="added"]',
      ),
    ];
    expect(changed.map((line) => line.hasAttribute("data-run-start"))).toEqual([
      true,
      false,
    ]);
    expect(changed.map((line) => line.hasAttribute("data-run-end"))).toEqual([
      false,
      true,
    ]);
  });

  it("truncates long code blocks and reveals all lines when Show all is clicked", async () => {
    TestBed.configureTestingModule({
      providers: [provideRouter([]), provideAquaIcons()],
    });
    const fixture = TestBed.createComponent(RichTextHostComponent);
    const lines = Array.from({ length: 220 }, (_, i) => `line_${i + 1} = ${i}`);
    fixture.componentInstance.code.set(lines.join("\n"));
    fixture.detectChanges();
    const loader = TestbedHarnessEnvironment.loader(fixture);

    const host = fixture.nativeElement as HTMLElement;
    expect(host.querySelector("aqua-code")?.textContent).not.toContain(
      "line_220",
    );

    const showAllBtn = await loader.getHarness(
      MatButtonHarness.with({ text: "Show all 220 lines" }),
    );
    await showAllBtn.click();
    fixture.detectChanges();

    expect(host.querySelector("aqua-code")?.textContent).toContain("line_220");
  });

  it("makes scrollable code, diff, and markdown code blocks keyboard focusable", () => {
    TestBed.configureTestingModule({
      providers: [provideRouter([]), provideAquaIcons()],
    });
    const fixture = TestBed.createComponent(RichTextHostComponent);
    fixture.componentInstance.md.set("```ts\nconst x = 1;\n```");
    fixture.detectChanges();

    const host = fixture.nativeElement as HTMLElement;
    const codePre = host.querySelector("aqua-code pre.code");
    const diffPre = host.querySelector("aqua-diff pre.diff");
    const mdPre = host.querySelector("aqua-markdown pre");

    expect(codePre?.getAttribute("tabindex")).toBe("0");
    expect(diffPre?.getAttribute("tabindex")).toBe("0");
    expect(mdPre?.getAttribute("tabindex")).toBe("0");
  });
});
