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

import { createContext, useContext, useMemo, type ReactNode } from "react";
import type { TrajectoryAttachment } from "@/lib/aqua-api";

/** Builds the attachment route's URL for one listed copy. */
export type BuildAttachmentUrl = (sha256: string, location: string) => string;

export interface ResolvedAttachment {
  entry: TrajectoryAttachment;
  url: string;
}

interface AttachmentIndex {
  byLocation: Map<string, TrajectoryAttachment>;
  buildUrl: BuildAttachmentUrl | null;
}

const AttachmentContext = createContext<AttachmentIndex>({
  byLocation: new Map(),
  buildUrl: null,
});

/** Makes a trajectory's attachment entries available to the step view, so a
 *  part finds its copy by `location`. */
export function AtifAttachmentsProvider({
  attachments,
  buildUrl,
  children,
}: {
  attachments: TrajectoryAttachment[];
  buildUrl: BuildAttachmentUrl | null;
  children: ReactNode;
}) {
  const value = useMemo(() => {
    const byLocation = new Map<string, TrajectoryAttachment>();
    for (const entry of attachments) {
      if (entry && typeof entry.location === "string") {
        if (!byLocation.has(entry.location)) {
          byLocation.set(entry.location, entry);
        }
      }
    }
    return { byLocation, buildUrl };
  }, [attachments, buildUrl]);
  return (
    <AttachmentContext.Provider value={value}>
      {children}
    </AttachmentContext.Provider>
  );
}

/** The listed copy at `location`, with its URL.
 *
 * Only the manifest's entries are served, so a location with no entry, or
 * an entry whose digest is not `sha256` when one is given, has no URL: the
 * route would refuse it. */
export function useAttachment(
  location: string,
  sha256?: string | null,
): ResolvedAttachment | null {
  const { byLocation, buildUrl } = useContext(AttachmentContext);
  if (!buildUrl) return null;
  const entry = byLocation.get(location);
  if (!entry || !/^[0-9a-f]{64}$/.test(entry.sha256)) return null;
  if (sha256 && entry.sha256 !== sha256) return null;
  return { entry, url: buildUrl(entry.sha256, entry.location) };
}
