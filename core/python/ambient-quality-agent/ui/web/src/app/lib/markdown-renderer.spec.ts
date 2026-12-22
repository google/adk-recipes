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

import { unwrapHtml } from "safevalues";
import { describe, expect, it } from "vitest";
import {
  getSharedMarkdownParser,
  renderSafeMarkdown,
} from "./markdown-renderer";

function htmlOf(markdown: string, inline = false): string {
  return String(unwrapHtml(renderSafeMarkdown(markdown, { inline })));
}

describe("markdown-renderer", () => {
  it("reuses a single shared Marked instance", () => {
    expect(getSharedMarkdownParser()).toBe(getSharedMarkdownParser());
  });

  it("highlights fenced code blocks with PrismJS tokens and language metadata", () => {
    const html = htmlOf("```python\ndef greet(name):\n    return name\n```");
    expect(html).toContain('class="aqua-code aqua-mono"');
    expect(html).toContain('data-aqua-code-lang="python"');
    expect(html).toContain('class="language-python"');
    expect(html).toContain('class="token keyword"');
    expect(html).toContain("def");
  });

  it("escapes plain or unknown language code blocks safely", () => {
    const html = htmlOf("```unknown\n<script>alert(1)</script>\n```");
    expect(html).toContain('class="aqua-code aqua-mono"');
    expect(html).toContain("&lt;script&gt;alert(1)&lt;/script&gt;");
    expect(html).not.toContain("<script>");
  });

  it("renders safe same-origin, raster data:, and blob: images", () => {
    const rel = htmlOf("![diagram](/api/artifacts/chart.png)");
    expect(rel).toContain('<img src="/api/artifacts/chart.png"');
    expect(rel).toContain('alt="diagram"');

    const att = htmlOf(
      "![frame](/api/trajectories/t1/attachments/deadbeef.png)",
    );
    expect(att).toContain(
      '<img src="/api/trajectories/t1/attachments/deadbeef.png"',
    );

    const staticAsset = htmlOf("![logo](/assets/demo.webp)");
    expect(staticAsset).toContain('<img src="/assets/demo.webp"');

    const dataImg = htmlOf(
      "![pixel](data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAAB)",
    );
    expect(dataImg).toContain(
      'src="data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAAB"',
    );

    const blobImg = htmlOf("![shot](blob:https://localhost:3000/abc-123)");
    expect(blobImg).toContain('src="blob:https://localhost:3000/abc-123"');
  });

  it("drops remote, protocol-relative, SVG data:, and raw HTML images", () => {
    const remote = htmlOf("![tracker](https://evil.example/pixel.png)");
    expect(remote).not.toContain("<img");
    expect(remote).toContain("[tracker]");

    const httpImg = htmlOf("![http](http://evil.example/a.png)");
    expect(httpImg).not.toContain("<img");
    expect(httpImg).toContain("[http]");

    const protoRel = htmlOf("![rel](//evil.example/a.png)");
    expect(protoRel).not.toContain("<img");
    expect(protoRel).toContain("[rel]");

    const backslashHost = htmlOf("![bs](/\\evil.example/b.png?secret=abc)");
    expect(backslashHost).not.toContain("<img");
    expect(backslashHost).toContain("[bs]");

    const apiHealth = htmlOf("![probe](/api/health?x=1)");
    expect(apiHealth).not.toContain("<img");
    expect(apiHealth).toContain("[probe]");

    const redirectBypass = htmlOf("![redir](/v2//evil.example/x.png)");
    expect(redirectBypass).not.toContain("<img");
    expect(redirectBypass).toContain("[redir]");

    const backslashLink = htmlOf("[tricky](/\\evil.example/p)");
    expect(backslashLink).not.toContain("<a");
    expect(backslashLink).toContain("tricky");

    const svgData = htmlOf(
      "![svg](data:image/svg+xml;base64,PHN2Zz48L3N2Zz4=)",
    );
    expect(svgData).not.toContain("<img");
    expect(svgData).toContain("[svg]");

    const rawHtml = htmlOf('<img src="/ok.png" onerror="alert(1)">');
    expect(rawHtml).not.toContain("<img");
  });

  it("renders distinct completed and incomplete GFM task list markers", () => {
    const html = htmlOf("- [ ] pending task\n- [x] finished task");
    expect(html).toContain('aria-label="Incomplete"');
    expect(html).toContain("[ ]");
    expect(html).toContain('aria-label="Completed"');
    expect(html).toContain("[x]");
  });

  it("classifies internal vs external links and strips unsafe schemes", () => {
    const html = htmlOf(
      "[Home](/insights) [Docs](https://example.com) [Bad](javascript:alert(1))",
    );
    expect(html).toContain('href="/insights"');
    expect(html).toContain('data-aqua-route="true"');
    expect(html).toContain('href="https://example.com"');
    expect(html).toContain('rel="noopener noreferrer"');
    expect(html).not.toContain("javascript:");
  });
});
