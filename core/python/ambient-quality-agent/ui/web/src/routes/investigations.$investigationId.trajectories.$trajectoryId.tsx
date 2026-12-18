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

import { createFileRoute } from "@tanstack/react-router";
import { useQuery } from "@tanstack/react-query";
import { AlertCircle, ExternalLink } from "lucide-react";
import { useMemo, useState } from "react";
import {
  buildTrajectoryAttachmentUrl,
  trajectoryBundleQuery,
  type AgentKey,
  type TrajectoryBundle,
} from "@/lib/aqua-api";
import { TrajectoryBackLink } from "@/components/investigations/trajectory-back-link";
import {
  atifToTrajectoryDoc,
  readAttachments,
  readDisabledChecks,
} from "@/lib/trajectory/atifToTrajectoryDoc";
import { conversationToTrajectoryDoc } from "@/lib/trajectory/conversationToTrajectoryDoc";
import { PickedFor } from "@/components/trajectory/picked-for";
import { AtifStepView } from "@/components/trajectory/atif/step-view";
import { FilterTabs } from "@/components/ui/filter-tabs";
import { Trajectory } from "@/components/trajectory/trajectory";
import { ConversationView } from "@/components/conversation/conversation-view";
import { PageShell } from "@/components/nav/page-shell";
import { Loading } from "@/components/ui/loading";
import { PageHeader } from "@/components/nav/page-header";
import { link, mono, textStyle } from "@/lib/typography";
import { cn } from "@/lib/utils";
import { useAgentKey } from "@/lib/agent-selection";

/** Why a trajectory bundle is incomplete, or null when all steps are present.
 *
 * Distinguishes four states that an empty or partial timeline cannot show on
 * its own: no bundle was stored (`not_archived`), an ATIF header exceeded the
 * write cap (`format === "atif" && !atif`), the step rows expired while the
 * manifest remained (`step_count > steps_returned`), or the bundle was built
 * from incomplete or oversized telemetry (`partial` / `truncated`).
 * An ATIF bundle counts steps; an `AgentData` one counts turns. */
export function archiveNote(archived: TrajectoryBundle): string | null {
  const atif = archived.format === "atif";
  const [one, many] = atif ? ["step", "steps"] : ["turn", "turns"];
  if (archived.status === "not_archived") {
    return (
      "This trajectory was never archived. It was sampled before the " +
      "trajectory store existed, or its investigation could not assemble it."
    );
  }
  if (atif && !archived.atif) {
    return "The ATIF header exceeded the archive's size cap and was left out.";
  }
  if (archived.step_count > archived.steps_returned) {
    if (archived.steps_returned === 0) {
      return (
        `The archived copy has expired: ${archived.step_count} ${archived.step_count === 1 ? `${one} was` : `${many} were`} ` +
        "recorded and none are still stored. The trajectory is gone; this " +
        "page is what is left of it."
      );
    }
    return (
      `Partial archive: ${archived.steps_returned} of ${archived.step_count} recorded ` +
      `${archived.step_count === 1 ? `${one} is` : `${many} are`} still stored.`
    );
  }
  if (archived.status === "partial") {
    return atif
      ? "Some data the document refers to was not read or not stored; the badges below say where."
      : "Assembled from incomplete telemetry, so some of it is missing.";
  }
  if (archived.status === "truncated") {
    return `A ${one} exceeded the archive's size cap and was left out.`;
  }
  return null;
}

/** Most characters of an ATIF document the raw JSON view renders. */
export const ATIF_JSON_RENDER_LIMIT = 1_000_000;

/** The ATIF document as indented JSON, cut to `limit` characters, with the
 *  whole document's size in bytes when it was cut. */
export function formatAtifJsonView(
  atif: Record<string, unknown>,
  limit: number = ATIF_JSON_RENDER_LIMIT,
): { text: string; truncatedBytes: number | null } {
  const text = JSON.stringify(atif, null, 2);
  if (text.length <= limit) return { text, truncatedBytes: null };
  return {
    text: text.slice(0, limit),
    truncatedBytes: new TextEncoder().encode(text).length,
  };
}

function AtifJson({ atif }: { atif: Record<string, unknown> }) {
  const { text, truncatedBytes } = formatAtifJsonView(atif);
  return (
    <>
      {truncatedBytes !== null && (
        <p className={cn(textStyle.meta, "text-amber-700 dark:text-amber-300")}>
          Truncated: showing the first {text.length.toLocaleString()} characters
          of {truncatedBytes.toLocaleString()} bytes.
        </p>
      )}
      <pre
        className={cn(
          textStyle.code,
          "overflow-x-auto rounded-md border bg-muted/40 p-3",
        )}
      >
        {text}
      </pre>
    </>
  );
}

type AtifView = "steps" | "raw";

const ATIF_VIEWS: readonly AtifView[] = ["steps", "raw"];

function AtifContent({
  bundle,
  atif,
  investigationId,
  agentKey,
}: {
  bundle: TrajectoryBundle;
  atif: Record<string, unknown>;
  investigationId?: string;
  agentKey?: AgentKey;
}) {
  const [view, setView] = useState<AtifView>("steps");
  const doc = useMemo(() => atifToTrajectoryDoc(atif), [atif]);
  // AQuA writes these, but an old or damaged manifest row can hold anything,
  // and a throw here would take the raw JSON view down with the page.
  const disabledChecks = useMemo(
    () => readDisabledChecks(bundle.disabled_checks),
    [bundle.disabled_checks],
  );
  const attachments = useMemo(
    () => readAttachments(bundle.attachments),
    [bundle.attachments],
  );
  const buildUrl = useMemo(
    () =>
      investigationId === undefined
        ? null
        : (sha256: string, location: string) =>
            buildTrajectoryAttachmentUrl(
              agentKey,
              investigationId,
              bundle.trajectory_id,
              sha256,
              location,
            ),
    [agentKey, investigationId, bundle.trajectory_id],
  );
  return (
    <>
      <FilterTabs
        label="Document view"
        options={ATIF_VIEWS}
        value={view}
        onSelect={setView}
        labelOf={(option) => (option === "steps" ? "Steps" : "Raw JSON")}
      />
      {view === "steps" && doc ? (
        <AtifStepView
          doc={doc}
          disabledChecks={disabledChecks}
          attachments={attachments}
          buildAttachmentUrl={buildUrl}
        />
      ) : (
        <>
          {view === "steps" && (
            <p
              className={cn(
                textStyle.meta,
                "text-amber-700 dark:text-amber-300",
              )}
            >
              The stored document is not an object, so it cannot be shown as
              steps; this is its raw JSON.
            </p>
          )}
          <AtifJson atif={atif} />
        </>
      )}
    </>
  );
}

/** The body of a trajectory page, by the bundle's `format`.
 *
 * An ATIF document opens on its step view, with the raw JSON one click away:
 * its steps are inside the document, not in `steps`, so the timeline and the
 * step ledger would show it as empty. `investigationId` and `agentKey` name
 * the attachment route's copies; without an investigation, stored attachments
 * are not linked. */
export function TrajectoryContent({
  bundle,
  investigationId,
  agentKey,
}: {
  bundle: TrajectoryBundle;
  investigationId?: string;
  agentKey?: AgentKey;
}) {
  if (bundle.format === "atif") {
    return (
      <section className="flex flex-col gap-2">
        <h2 className={textStyle.sectionTitle}>ATIF document</h2>
        {bundle.atif ? (
          <AtifContent
            bundle={bundle}
            atif={bundle.atif}
            investigationId={investigationId}
            agentKey={agentKey}
          />
        ) : (
          <p className={cn(textStyle.meta, "p-4")}>
            The stored document could not be rebuilt.
          </p>
        )}
      </section>
    );
  }
  return (
    <div className="flex flex-col gap-6">
      <section className="flex flex-col gap-2">
        <h2 className={textStyle.sectionTitle}>Timeline replay</h2>
        <ConversationView conversation={bundle} />
      </section>

      <section className="flex flex-col gap-2">
        <h2 className={textStyle.sectionTitle}>Step ledger</h2>
        <Trajectory doc={conversationToTrajectoryDoc(bundle)} />
      </section>
    </div>
  );
}

export const Route = createFileRoute(
  "/investigations/$investigationId/trajectories/$trajectoryId",
)({
  component: function TrajectoryBundleRoute() {
    const { investigationId, trajectoryId } = Route.useParams();
    const agentKey = useAgentKey();
    const { data, isLoading, isError, error } = useQuery(
      trajectoryBundleQuery(agentKey, investigationId, trajectoryId),
    );

    return (
      <PageShell>
        <div className="flex flex-col gap-5">
          <TrajectoryBackLink investigationId={investigationId} />

          <PageHeader
            title={
              <>
                Trajectory{" "}
                <span className={cn(mono, "break-all")}>{trajectoryId}</span>
              </>
            }
          >
            {data?.trajectory_bundle?.trajectory?.console_url && (
              <a
                href={data.trajectory_bundle.trajectory.console_url}
                target="_blank"
                rel="noreferrer"
                className={cn(
                  textStyle.meta,
                  link.standalone,
                  "inline-flex w-fit items-center gap-1 hover:text-foreground",
                )}
              >
                <ExternalLink className="h-3 w-3" /> Open in Cloud Trace
              </a>
            )}
            <PickedFor
              signals={data?.trajectory_bundle?.trajectory?.sampling_signals}
              probability={
                data?.trajectory_bundle?.trajectory?.inclusion_probability
              }
            />
          </PageHeader>

          {isLoading && <Loading className="p-4" label="Loading trajectory…" />}
          {isError && (
            <p className={cn(textStyle.meta, "p-4 text-destructive")}>
              {(error as Error).message}
            </p>
          )}
          {data?.trajectory_bundle && archiveNote(data.trajectory_bundle) && (
            <p
              className={cn(
                textStyle.meta,
                "flex items-start gap-1.5 rounded-lg border border-amber-500/40 bg-card p-3 text-amber-500",
              )}
            >
              <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
              <span>{archiveNote(data.trajectory_bundle)}</span>
            </p>
          )}
          {data?.trajectory_bundle && (
            <TrajectoryContent
              key={`${agentKey ?? ""}:${investigationId}:${trajectoryId}`}
              bundle={data.trajectory_bundle}
              investigationId={investigationId}
              agentKey={agentKey}
            />
          )}
        </div>
      </PageShell>
    );
  },
});
