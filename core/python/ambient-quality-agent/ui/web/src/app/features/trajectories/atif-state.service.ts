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

import { computed, Injectable, inject, signal } from "@angular/core";
import { MatDialog } from "@angular/material/dialog";
import type {
  AtifDisabledCheck,
  TrajectoryAttachment,
} from "../../lib/aqua-types";
import type { AtifStep, AtifTrajectory } from "../../lib/trajectory/atifTypes";
import {
  type FilePreviewData,
  FilePreviewDialogComponent,
} from "../../shared/file-preview-dialog.component";

/** Step cards rendered initially and added per click across root + open subagents. */
export const STEP_PAGE_SIZE = 200;

/** Subagents nested less deeply than this start open; deeper ones start collapsed. */
const OPEN_DEPTH = 2;

export type BuildAttachmentUrl = (sha256: string, location: string) => string;

export interface ResolvedAttachment {
  entry: TrajectoryAttachment;
  url: string;
}

interface StepPlan {
  shown: Map<string, number>;
  cutAt: string | null;
  hidden: number;
}

function listStepSubagents(step: AtifStep): AtifTrajectory[] {
  const results = new Set([
    ...step.toolCalls.flatMap((call) => call.results),
    ...step.unpairedResults,
  ]);
  const subagents: AtifTrajectory[] = [];
  for (const result of results) {
    for (const ref of result.subagents) {
      if (ref.trajectory) subagents.push(ref.trajectory);
    }
  }
  return subagents;
}

function listOpenByDefault(root: AtifTrajectory): Set<string> {
  const open = new Set<string>();
  const visit = (trajectory: AtifTrajectory, depth: number) => {
    if (depth >= OPEN_DEPTH) return;
    const children = [
      ...trajectory.steps.flatMap(listStepSubagents),
      ...trajectory.unreferencedSubagents,
    ];
    for (const child of children) {
      open.add(child.path);
      visit(child, depth + 1);
    }
  };
  visit(root, 0);
  return open;
}

function buildStepPlan(
  root: AtifTrajectory,
  openPaths: ReadonlySet<string>,
  budget: number,
): StepPlan {
  const shown = new Map<string, number>();
  let remaining = budget;
  let cutAt: string | null = null;
  let total = 0;

  const visit = (trajectory: AtifTrajectory) => {
    let count = 0;
    for (const step of trajectory.steps) {
      total += 1;
      if (remaining === 0) {
        cutAt ??= trajectory.path;
      } else {
        remaining -= 1;
        count += 1;
      }
      for (const subagent of listStepSubagents(step)) {
        if (openPaths.has(subagent.path)) visit(subagent);
      }
    }
    shown.set(trajectory.path, count);
    for (const subagent of trajectory.unreferencedSubagents) {
      if (openPaths.has(subagent.path)) visit(subagent);
    }
  };
  visit(root);
  return { shown, cutAt, hidden: total - (budget - remaining) };
}

/**
 * Component-scoped state service provided by `AtifStepViewComponent`.
 * Coordinates step-budget pagination, open subagent paths, disabled checks,
 * manifest-verified attachment lookup, and the image lightbox dialog.
 */
@Injectable()
export class AtifStateService {
  private readonly dialog = inject(MatDialog);

  private readonly rootSig = signal<AtifTrajectory | null>(null);
  private readonly openPathsSig = signal<Set<string>>(new Set());
  private readonly budgetSig = signal<number>(STEP_PAGE_SIZE);
  private readonly checksSig = signal<readonly AtifDisabledCheck[]>([]);
  private readonly attachmentsMapSig = signal<
    Map<string, TrajectoryAttachment>
  >(new Map());
  private readonly buildUrlSig = signal<BuildAttachmentUrl | null>(null);

  readonly disabledChecks = this.checksSig.asReadonly();

  readonly plan = computed<StepPlan>(() => {
    const root = this.rootSig();
    if (!root) return { shown: new Map(), cutAt: null, hidden: 0 };
    return buildStepPlan(root, this.openPathsSig(), this.budgetSig());
  });

  configure(args: {
    root: AtifTrajectory;
    disabledChecks: readonly AtifDisabledCheck[];
    attachments: readonly TrajectoryAttachment[];
    buildAttachmentUrl: BuildAttachmentUrl | null;
  }): void {
    const prevRoot = this.rootSig();
    this.rootSig.set(args.root);
    this.checksSig.set(args.disabledChecks);
    this.buildUrlSig.set(args.buildAttachmentUrl);

    const byLocation = new Map<string, TrajectoryAttachment>();
    for (const entry of args.attachments) {
      if (
        entry &&
        typeof entry.location === "string" &&
        !byLocation.has(entry.location)
      ) {
        byLocation.set(entry.location, entry);
      }
    }
    this.attachmentsMapSig.set(byLocation);

    if (prevRoot !== args.root) {
      this.openPathsSig.set(listOpenByDefault(args.root));
      this.budgetSig.set(STEP_PAGE_SIZE);
    }
  }

  isOpen(path: string): boolean {
    return this.openPathsSig().has(path);
  }

  setOpen(path: string, value: boolean): void {
    this.openPathsSig.update((current) => {
      if (current.has(path) === value) return current;
      const next = new Set(current);
      if (value) next.add(path);
      else next.delete(path);
      return next;
    });
  }

  showMore(): void {
    this.budgetSig.update((b) => b + STEP_PAGE_SIZE);
  }

  /**
   * Resolves a manifest-listed attachment at `location`. Only entries with a
   * valid 64-char hex sha256 receive a same-origin attachment route URL.
   */
  resolveAttachment(location: string): ResolvedAttachment | null {
    const buildUrl = this.buildUrlSig();
    if (!buildUrl) return null;
    const entry = this.attachmentsMapSig().get(location);
    if (!entry || !/^[0-9a-f]{64}$/.test(entry.sha256)) return null;
    return { entry, url: buildUrl(entry.sha256, entry.location) };
  }

  /** Opens an image at its full size, in the dialog that previews a file
   *  of a chat: one dialog for one job. The title is the name of the file;
   *  the sentence about the image is its text for a screen reader. */
  openLightbox(src: string, alt: string, name: string): void {
    this.dialog.open<FilePreviewDialogComponent, FilePreviewData>(
      FilePreviewDialogComponent,
      {
        maxWidth: "860px",
        width: "min(860px, 94vw)",
        data: { name, alt, imageSrc: src, rawFile: { uri: src, name } },
      },
    );
  }
}
