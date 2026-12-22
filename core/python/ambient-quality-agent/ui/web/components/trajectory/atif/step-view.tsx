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
  createContext,
  Fragment,
  useCallback,
  useContext,
  useId,
  useMemo,
  useState,
} from "react";
import { AlertTriangle } from "lucide-react";
import { ImageLightboxProvider } from "@/components/chat/image-lightbox";
import { KIND_COLORS } from "@/components/trajectory/row";
import type { AtifDisabledCheck, TrajectoryAttachment } from "@/lib/aqua-api";
import type {
  AtifResult,
  AtifStep,
  AtifSubagentRef,
  AtifToolCall,
  AtifTrajectory,
  AtifTrajectoryDoc,
} from "@/lib/trajectory/atifTypes";
import { link, mono, textStyle } from "@/lib/typography";
import { cn, formatSentenceCase } from "@/lib/utils";
import {
  AtifAttachmentsProvider,
  type BuildAttachmentUrl,
} from "./attachments";
import {
  CopiedContextLabel,
  FailedBadge,
  MarkerBadges,
  WARNING_TEXT,
} from "./badges";
import { AtifParts, JsonBlock } from "./parts";
import { ClippedText, LongText } from "./text";

/** Step cards on the page at first, and added per click, across the root and
 *  every open subagent together. The existing trajectory views render every
 *  item; a document can hold thousands of steps in many subagents, each with
 *  large tool output, so this one bounds the page instead. */
export const STEP_PAGE_SIZE = 200;

/** Subagents nested less deeply than this start open; deeper ones render
 *  nothing until opened. */
const OPEN_DEPTH = 2;

const SOURCE_COLORS: Record<string, string> = {
  user: KIND_COLORS.user,
  agent: KIND_COLORS.assistant,
  system: KIND_COLORS.system,
};

/** Which steps of which trajectories are on the page: the first `budget`
 *  steps in reading order, entering each open subagent where it is
 *  referenced. */
interface StepPlan {
  shown: Map<string, number>;
  /** The trajectory where the budget ran out, which shows the button. */
  cutAt: string | null;
  /** Steps of open trajectories not on the page. */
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

function buildStepPlan(
  root: AtifTrajectory,
  isOpen: (path: string) => boolean,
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
        if (isOpen(subagent.path)) visit(subagent);
      }
    }
    shown.set(trajectory.path, count);
    for (const subagent of trajectory.unreferencedSubagents) {
      if (isOpen(subagent.path)) visit(subagent);
    }
  };
  visit(root);
  return { shown, cutAt, hidden: total - (budget - remaining) };
}

/** The subagents that start open: those nested less than `OPEN_DEPTH`
 *  deep. */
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

interface StepViewState {
  plan: StepPlan;
  isOpen: (path: string) => boolean;
  setOpen: (path: string, open: boolean) => void;
  showMore: () => void;
  checks: AtifDisabledCheck[];
}

const StepViewContext = createContext<StepViewState>({
  plan: { shown: new Map(), cutAt: null, hidden: 0 },
  isOpen: () => false,
  setOpen: () => {},
  showMore: () => {},
  checks: [],
});

/** Metrics: numbers and short values in a list; an array (token ids,
 *  logprobs) as its length, since thousands of numbers say nothing here. */
function MetricsList({
  label,
  metrics,
}: {
  label: string;
  metrics: Record<string, unknown>;
}) {
  const entries = Object.entries(metrics).filter(
    ([, value]) => value !== null && value !== undefined,
  );
  if (entries.length === 0) return null;
  return (
    <dl
      className={cn(textStyle.meta, "flex flex-wrap gap-x-3 gap-y-0.5")}
      aria-label={label}
    >
      {entries.map(([key, value]) => (
        <div key={key} className="flex gap-1">
          <dt>
            <ClippedText text={key} className={mono} />
          </dt>
          <dd className="text-foreground">
            {Array.isArray(value) ? (
              `${value.length.toLocaleString()} values`
            ) : typeof value === "number" ? (
              value.toLocaleString()
            ) : (
              <ClippedText
                text={
                  typeof value === "object"
                    ? JSON.stringify(value)
                    : String(value)
                }
              />
            )}
          </dd>
        </div>
      ))}
    </dl>
  );
}

function ResultView({ result }: { result: AtifResult }) {
  return (
    <div
      className={cn(
        "flex flex-col gap-1.5 rounded bg-muted/40 p-2",
        result.error && "border border-destructive/40 bg-destructive/5",
      )}
      data-testid="atif-result"
    >
      <div className="flex flex-wrap items-center gap-1.5">
        <span className={textStyle.label}>Result</span>
        {result.error && <FailedBadge error={result.error} what="Tool call" />}
        <MarkerBadges markers={result.markers} />
      </div>
      <AtifParts parts={result.content} className={textStyle.code} />
      {result.subagents.map((ref) => (
        <SubagentView key={ref.path} subagent={ref} />
      ))}
    </div>
  );
}

function ToolCallView({ call }: { call: AtifToolCall }) {
  const failed = call.results.some((r) => r.error);
  return (
    <div
      className={cn(
        "flex flex-col gap-1.5 rounded-md border bg-card/60 p-2.5",
        failed && "border-destructive/40",
      )}
      data-testid="atif-tool-call"
    >
      <div className="flex flex-wrap items-center gap-2">
        <ClippedText
          text={call.functionName ?? "(unnamed tool)"}
          className={cn(textStyle.code, "font-medium")}
        />
        {call.toolCallId && (
          <ClippedText
            text={call.toolCallId}
            className={cn(textStyle.meta, mono)}
          />
        )}
        <MarkerBadges markers={call.markers} />
      </div>
      <JsonBlock value={call.arguments} />
      {call.results.length === 0 && (
        <p className={textStyle.meta}>No result recorded.</p>
      )}
      {call.results.map((result) => (
        <ResultView key={result.path} result={result} />
      ))}
    </div>
  );
}

function ContextBoundary() {
  return (
    <div className="flex items-center gap-2" data-testid="context-boundary">
      <hr className="flex-1 border-border" />
      <span className={textStyle.label}>
        Context boundary: the agent's context starts again here
      </span>
      <hr className="flex-1 border-border" />
    </div>
  );
}

function StepCard({ step }: { step: AtifStep }) {
  const titleId = useId();
  return (
    <>
      {step.isContextBoundary && <ContextBoundary />}
      <article
        aria-labelledby={titleId}
        className={cn(
          textStyle.body,
          "flex flex-col gap-2 rounded-lg border bg-card p-3",
          step.error && "border-destructive/40",
          step.isCopiedContext && "border-dashed",
        )}
        data-testid="atif-step"
      >
        <header className="flex flex-wrap items-center gap-2">
          <span id={titleId} className={textStyle.itemTitle}>
            Step <ClippedText text={step.stepId || "?"} />
          </span>
          <span
            className={cn(
              textStyle.label,
              "rounded border px-1 py-0.2",
              SOURCE_COLORS[step.source] ?? KIND_COLORS.system,
            )}
          >
            <ClippedText
              text={formatSentenceCase(step.source || "unknown source")}
            />
          </span>
          {step.isCopiedContext && <CopiedContextLabel />}
          {step.modelName && (
            <ClippedText
              text={step.modelName}
              className={cn(textStyle.meta, mono)}
            />
          )}
          {step.timestamp && (
            <ClippedText text={step.timestamp} className={textStyle.meta} />
          )}
          {step.error && <FailedBadge error={step.error} what="Step" />}
        </header>
        <MarkerBadges markers={step.markers} />
        <AtifParts parts={step.message} />
        {step.reasoning && (
          <details>
            <summary
              className={cn(
                textStyle.label,
                "w-fit cursor-pointer hover:text-foreground",
              )}
            >
              Reasoning
            </summary>
            <div className="mt-1 border-l-2 pl-2">
              <LongText
                text={step.reasoning}
                className={textStyle.description}
              />
            </div>
          </details>
        )}
        {step.toolCalls.map((call) => (
          <ToolCallView key={call.path} call={call} />
        ))}
        {step.unpairedResults.length > 0 && (
          <div className="flex flex-col gap-1.5">
            <span className={textStyle.label}>Results with no tool call</span>
            {step.unpairedResults.map((result) => (
              <ResultView key={result.path} result={result} />
            ))}
          </div>
        )}
        {step.metrics && <MetricsList label="Metrics" metrics={step.metrics} />}
      </article>
    </>
  );
}

function StepList({ trajectory }: { trajectory: AtifTrajectory }) {
  const { plan, showMore } = useContext(StepViewContext);
  if (trajectory.steps.length === 0) {
    return <p className={textStyle.meta}>No steps recorded.</p>;
  }
  const shown = plan.shown.get(trajectory.path) ?? 0;
  return (
    <div className="flex flex-col gap-2">
      {trajectory.steps.slice(0, shown).map((step) => (
        <StepCard key={step.path} step={step} />
      ))}
      {plan.cutAt === trajectory.path && (
        <button
          type="button"
          className={cn(textStyle.meta, link.standalone, "w-fit text-primary")}
          onClick={showMore}
        >
          Show {Math.min(plan.hidden, STEP_PAGE_SIZE).toLocaleString()} more
          steps ({plan.hidden.toLocaleString()} not shown)
        </button>
      )}
    </div>
  );
}

/** The holder paths whose markers belong to a trajectory as a whole: the
 *  trajectory, its `agent` and its `final_metrics`. */
function listTrajectoryHolders(path: string): string[] {
  return [
    path,
    path ? `${path}.agent` : "agent",
    path ? `${path}.final_metrics` : "final_metrics",
  ];
}

/** Names the checks switched off for one trajectory as a whole, and lists
 *  its own markers. On the root it also names, in one line, the checks
 *  switched off only for single items or subagents, whose badges say where.
 *  A static region found by heading, like the page's other notes: it mounts
 *  with its content, which a live region would not announce. */
export function ChecksBanner({
  trajectory,
  isRoot,
}: {
  trajectory: AtifTrajectory;
  isRoot: boolean;
}) {
  const { checks } = useContext(StepViewContext);
  const titleId = useId();
  const holders = new Set(listTrajectoryHolders(trajectory.path));
  const own = checks.filter((check) =>
    check.holders.some((path) => holders.has(path)),
  );
  const others = isRoot ? checks.filter((check) => !own.includes(check)) : [];
  const what = isRoot ? "trajectory" : "subagent";
  const othersLine =
    others.length > 0 ? (
      <p className={textStyle.meta} data-testid="item-checks">
        Not run for single items or subagents:{" "}
        {others.map((check, i) => (
          <Fragment key={check.check_id}>
            {i > 0 && ", "}
            <ClippedText text={check.name} />
          </Fragment>
        ))}
        ; the badges below say where.
      </p>
    ) : null;
  if (own.length === 0 && trajectory.markers.length === 0) return othersLine;
  return (
    <section
      aria-labelledby={titleId}
      className="flex flex-col gap-1.5 rounded-lg border border-amber-500/30 bg-card p-3"
      data-testid="checks-banner"
    >
      <h3
        id={titleId}
        className={cn(
          textStyle.itemTitle,
          "flex items-center gap-1.5",
          WARNING_TEXT,
        )}
      >
        <AlertTriangle aria-hidden className="h-3.5 w-3.5 shrink-0" />
        {own.length > 0
          ? `Some review checks were not run on this ${what}`
          : `Some data is missing from this ${what}`}
      </h3>
      {own.length > 0 && (
        <ul className={cn(textStyle.meta, "flex flex-col gap-0.5")}>
          {own.map((check) => (
            <li key={check.check_id}>
              <strong className="text-foreground">
                <ClippedText text={formatSentenceCase(check.name)} />
              </strong>{" "}
              not run: <ClippedText text={check.summary} />.
            </li>
          ))}
        </ul>
      )}
      {trajectory.markers.length > 0 && (
        <div className="flex flex-col gap-1">
          <span className={textStyle.label}>Missing from the {what}</span>
          <MarkerBadges markers={trajectory.markers} />
        </div>
      )}
      {othersLine}
    </section>
  );
}

function TrajectoryHeader({
  trajectory,
  isRoot,
}: {
  trajectory: AtifTrajectory;
  isRoot: boolean;
}) {
  const agent = [trajectory.agentName, trajectory.agentVersion]
    .filter(Boolean)
    .join(" ");
  return (
    <div className="flex flex-col gap-1">
      <ChecksBanner trajectory={trajectory} isRoot={isRoot} />
      <div className="flex flex-wrap items-center gap-2">
        <ClippedText
          text={agent || "Unnamed agent"}
          className={cn(textStyle.itemTitle, mono)}
        />
        {trajectory.trajectoryId && (
          <ClippedText
            text={trajectory.trajectoryId}
            className={cn(textStyle.meta, mono)}
          />
        )}
        {trajectory.agentModel && (
          <ClippedText
            text={trajectory.agentModel}
            className={cn(textStyle.meta, mono)}
          />
        )}
        {trajectory.schemaVersion && (
          <ClippedText
            text={trajectory.schemaVersion}
            className={textStyle.meta}
          />
        )}
        {trajectory.error && (
          <FailedBadge error={trajectory.error} what="Trajectory" />
        )}
      </div>
      {trajectory.finalMetrics && (
        <MetricsList label="Final metrics" metrics={trajectory.finalMetrics} />
      )}
    </div>
  );
}

/** A subagent's steps behind a disclosure, rendered only while it is open. */
function SubagentDisclosure({ trajectory }: { trajectory: AtifTrajectory }) {
  const { isOpen, setOpen } = useContext(StepViewContext);
  const open = isOpen(trajectory.path);
  return (
    <details
      open={open}
      onToggle={(e) => setOpen(trajectory.path, e.currentTarget.open)}
      data-testid="subagent-disclosure"
    >
      <summary
        className={cn(
          textStyle.label,
          "w-fit cursor-pointer hover:text-foreground",
        )}
      >
        {trajectory.steps.length.toLocaleString()} steps
      </summary>
      {open && (
        <div className="mt-2 flex flex-col gap-2">
          <TrajectoryHeader trajectory={trajectory} isRoot={false} />
          <TrajectoryBody trajectory={trajectory} />
        </div>
      )}
    </details>
  );
}

function TrajectoryBody({ trajectory }: { trajectory: AtifTrajectory }) {
  return (
    <div className="flex flex-col gap-2">
      <StepList trajectory={trajectory} />
      {trajectory.unreferencedSubagents.length > 0 && (
        <div className="flex flex-col gap-2">
          <span className={textStyle.label}>Subagents no step refers to</span>
          {trajectory.unreferencedSubagents.map((subagent) => (
            <div
              key={subagent.path}
              className="flex flex-col gap-1 border-l-2 pl-3"
              data-testid="atif-subagent"
            >
              <span className={textStyle.label}>
                Subagent{" "}
                {subagent.trajectoryId && (
                  <ClippedText
                    text={subagent.trajectoryId}
                    className={cn(textStyle.meta, mono)}
                  />
                )}
              </span>
              <SubagentDisclosure trajectory={subagent} />
            </div>
          ))}
        </div>
      )}
    </div>
  );
}

function SubagentView({ subagent }: { subagent: AtifSubagentRef }) {
  const name =
    subagent.trajectoryId ?? subagent.trajectoryPath ?? subagent.sessionId;
  return (
    <div
      className="flex flex-col gap-2 border-l-2 border-primary/40 pl-3"
      data-testid="atif-subagent"
    >
      <div className="flex flex-wrap items-center gap-2">
        <span className={textStyle.label}>Subagent</span>
        {name && (
          <ClippedText text={name} className={cn(textStyle.meta, mono)} />
        )}
        <MarkerBadges markers={subagent.markers} />
      </div>
      {subagent.trajectory ? (
        <SubagentDisclosure trajectory={subagent.trajectory} />
      ) : subagent.shownElsewhere !== null ? (
        <p className={textStyle.meta}>
          Shown under an earlier reference
          {subagent.shownElsewhere ? (
            <>
              {" "}
              to <ClippedText text={subagent.shownElsewhere} className={mono} />
            </>
          ) : null}
          .
        </p>
      ) : (
        <p className={textStyle.meta}>The subagent is not in the document.</p>
      )}
    </div>
  );
}

/** The step view of a stored ATIF document: the root's banner, then its steps
 *  with the subagents nested where they are referenced. */
export function AtifStepView({
  doc,
  disabledChecks,
  attachments,
  buildAttachmentUrl,
}: {
  doc: AtifTrajectoryDoc;
  disabledChecks: AtifDisabledCheck[];
  attachments: TrajectoryAttachment[];
  buildAttachmentUrl: BuildAttachmentUrl | null;
}) {
  const [open, setOpenPaths] = useState(() => listOpenByDefault(doc.root));
  const [budget, setBudget] = useState(STEP_PAGE_SIZE);
  const isOpen = useCallback((path: string) => open.has(path), [open]);
  const setOpen = useCallback((path: string, value: boolean) => {
    setOpenPaths((current) => {
      if (current.has(path) === value) return current;
      const next = new Set(current);
      if (value) next.add(path);
      else next.delete(path);
      return next;
    });
  }, []);
  const state = useMemo<StepViewState>(
    () => ({
      plan: buildStepPlan(doc.root, isOpen, budget),
      isOpen,
      setOpen,
      showMore: () => setBudget((b) => b + STEP_PAGE_SIZE),
      checks: disabledChecks,
    }),
    [doc.root, isOpen, setOpen, budget, disabledChecks],
  );
  return (
    <AtifAttachmentsProvider
      attachments={attachments}
      buildUrl={buildAttachmentUrl}
    >
      <ImageLightboxProvider>
        <StepViewContext.Provider value={state}>
          <div className="flex flex-col gap-3" data-testid="atif-step-view">
            <TrajectoryHeader trajectory={doc.root} isRoot />
            <TrajectoryBody trajectory={doc.root} />
          </div>
        </StepViewContext.Provider>
      </ImageLightboxProvider>
    </AtifAttachmentsProvider>
  );
}
