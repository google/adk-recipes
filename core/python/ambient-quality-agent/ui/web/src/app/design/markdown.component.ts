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

import {
  ChangeDetectionStrategy,
  Component,
  type ElementRef,
  effect,
  inject,
  input,
  viewChild,
} from "@angular/core";
import { Router } from "@angular/router";
import { setElementInnerHtml } from "safevalues/dom";
import { type AgentKey, buildAgentHref } from "../lib/aqua-types";
import {
  isSafeSameOriginPath,
  renderSafeMarkdown,
} from "../lib/markdown-renderer";

/**
 * Trusted-Types-safe Markdown component backed by the single shared `Marked`
 * instance. Drops remote images and intercepts in-app links with Angular's
 * `Router` (preserving `?agent=` when supplied).
 */
@Component({
  selector: "aqua-markdown",
  changeDetection: ChangeDetectionStrategy.OnPush,
  // An input binding sets no attribute, so the `:host([inline])` rule needs the
  // attribute reflected, or inline markdown breaks the line it sits in.
  host: {
    "[attr.inline]": "inline() ? '' : null",
    "(click)": "onHostClick($event)",
  },
  template: `
    <div
      #host
      [class.aqua-prose]="!inline()"
      [class.aqua-prose-condensed]="!inline() && size() === 'condensed'"
      [class.inline-host]="inline()"
      [class.aqua-prose-inline]="inline()"
    ></div>
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }

    :host([inline]) {
      display: inline;
    }

    .inline-host {
      display: inline;
    }
  `,
})
export class MarkdownComponent {
  private readonly router = inject(Router);

  readonly markdown = input.required<string>();
  readonly inline = input(false);
  /**
   * `default` is the reading size of a chat reply. `condensed` steps the text
   * and the gaps down one notch for cards and other narrow surfaces.
   */
  readonly size = input<"default" | "condensed">("default");
  readonly agentKey = input<AgentKey>(undefined);

  private readonly host = viewChild.required<ElementRef<HTMLElement>>("host");

  constructor() {
    effect(() => {
      const safe = renderSafeMarkdown(this.markdown(), {
        inline: this.inline(),
      });
      const el = this.host().nativeElement;
      setElementInnerHtml(el, safe);

      const key = this.agentKey();
      const anchors = el.querySelectorAll<HTMLAnchorElement>("a[href]");
      for (const anchor of anchors) {
        const rawHref = anchor.getAttribute("href") ?? "";
        if (isSafeSameOriginPath(rawHref)) {
          anchor.dataset["aquaRoute"] = "true";
          anchor.removeAttribute("target");
          if (key) {
            anchor.setAttribute("href", buildAgentHref(rawHref, key));
          }
        }
      }
      for (const pre of el.querySelectorAll<HTMLPreElement>("pre")) {
        pre.tabIndex = 0;
      }
    });
  }

  onHostClick(event: MouseEvent): void {
    if (
      event.defaultPrevented ||
      event.button !== 0 ||
      event.metaKey ||
      event.ctrlKey ||
      event.shiftKey ||
      event.altKey
    ) {
      return;
    }
    const target = event.target as HTMLElement | null;
    const anchor = target?.closest<HTMLAnchorElement>("a[data-aqua-route]");
    if (!anchor) return;
    const href = anchor.getAttribute("href");
    if (!href || !isSafeSameOriginPath(href)) return;
    event.preventDefault();
    void this.router.navigateByUrl(buildAgentHref(href, this.agentKey()));
  }
}
