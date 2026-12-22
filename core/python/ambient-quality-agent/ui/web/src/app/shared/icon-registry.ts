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

import { DOCUMENT } from "@angular/common";
import { Injectable, inject, type Provider } from "@angular/core";
import { MatIconRegistry } from "@angular/material/icon";
import { type Observable, of } from "rxjs";
import {
  AQUA_CUSTOM_STROKE_ICONS,
  AQUA_ICON_NAMES,
  AQUA_ICON_OPTICAL_SCALE,
  AQUA_ICON_PATHS,
  AQUA_ICON_VIEWBOX,
} from "./icons.generated";

export { AQUA_ICON_NAMES };

const SVG_NS = "http://www.w3.org/2000/svg";

/**
 * Custom `MatIconRegistry` subclass that builds self-hosted Material Symbols
 * Rounded SVG icons using pure DOM `createElementNS` calls — zero external
 * requests, zero `innerHTML`, and zero `bypassSecurityTrust*` calls, remaining
 * compatible with strict Trusted Types (`require-trusted-types-for 'script'`).
 */
@Injectable({ providedIn: "root" })
class AquaIconRegistry extends MatIconRegistry {
  private readonly doc = inject(DOCUMENT);
  private readonly svgCache = new Map<string, SVGElement>();

  override getNamedSvgIcon(
    name: string,
    namespace = "",
  ): Observable<SVGElement> {
    if (!namespace) {
      const paths = AQUA_ICON_PATHS[name];
      if (paths) {
        let cached = this.svgCache.get(name);
        if (!cached) {
          cached = this.buildSvg(name, paths);
          this.svgCache.set(name, cached);
        }
        return of(cached.cloneNode(true) as SVGElement);
      }
    }
    return super.getNamedSvgIcon(name, namespace);
  }

  private buildSvg(name: string, paths: readonly string[]): SVGElement {
    const custom = AQUA_CUSTOM_STROKE_ICONS[name];
    const svg = this.doc.createElementNS(SVG_NS, "svg");
    svg.setAttribute("viewBox", custom ? custom.viewBox : AQUA_ICON_VIEWBOX);
    svg.setAttribute("fit", "");
    svg.setAttribute("height", "100%");
    svg.setAttribute("width", "100%");
    svg.setAttribute("preserveAspectRatio", "xMidYMid meet");
    svg.setAttribute("focusable", "false");
    svg.setAttribute("aria-hidden", "true");

    const scale = custom ? undefined : AQUA_ICON_OPTICAL_SCALE[name];
    let container: SVGElement = svg;
    if (scale) {
      const g = this.doc.createElementNS(SVG_NS, "g");
      g.setAttribute(
        "transform",
        `translate(480 -480) scale(${scale}) translate(-480 480)`,
      );
      svg.appendChild(g);
      container = g;
    }

    for (const d of paths) {
      const pathEl = this.doc.createElementNS(SVG_NS, "path");
      pathEl.setAttribute("d", d);
      if (custom) {
        pathEl.setAttribute("fill", "none");
        pathEl.setAttribute("stroke", "currentColor");
        pathEl.setAttribute("stroke-width", String(custom.strokeWidth));
        pathEl.setAttribute("stroke-linecap", "round");
        pathEl.setAttribute("stroke-linejoin", "round");
      } else {
        pathEl.setAttribute("fill", "currentColor");
      }
      container.appendChild(pathEl);
    }
    return svg;
  }
}

/** Provides `AquaIconRegistry` as the root `MatIconRegistry`. */
export function provideAquaIcons(): Provider {
  return { provide: MatIconRegistry, useClass: AquaIconRegistry };
}
