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
  computed,
  inject,
} from "@angular/core";
import { MatIconModule } from "@angular/material/icon";
import { RouterLink } from "@angular/router";
import { AquaHttpService } from "../../api/aqua-http";
import { AgentContext } from "../../data/agent-context";
import { QueryCache, type QueryRef } from "../../data/query-cache";
import { LoadingStateComponent } from "../../design/loading-state.component";
import {
  buildAgentScope,
  type EffectiveConfigResponse,
  type GoalResponse,
  type MemoriesResponse,
  type ScheduleResponse,
  type SourceResponse,
} from "../../lib/aqua-types";
import { readString } from "../../lib/config-fields";
import {
  exceedsCronStartLimit,
  formatCronWords,
  normalizeCron,
} from "../../lib/cron";
import { formatAquaNumber, formatNounCount } from "../../lib/formatters";
import { formatSentenceCase } from "../../lib/utils";
import { ConfigDirtyRegistryService } from "./config-dirty-registry.service";
import {
  describeSampling,
  describeTelemetrySource,
  isUnreachable,
} from "./config-helpers";

/** The value of a cell, with the code font for a literal identifier. */
interface SummaryValuePart {
  readonly text: string;
  readonly mono: boolean;
}

/** What one cell prints once its reads have answered. */
interface SummaryFact {
  readonly value: readonly SummaryValuePart[];
  readonly detail: string | null;
  /** Literal identifiers under the value, in the code font, when the cell
   *  lists names instead of a sentence. */
  readonly detailNames?: readonly string[];
}

interface SummaryCell {
  readonly fragment: string;
  /** The icon of the subject: a table, a goal, a schedule, a memory. */
  readonly icon: string;
  readonly label: string;
  readonly loading: boolean;
  readonly fact: SummaryFact;
}

/** The icon of each group: what AQuA reads (a table), looks for (a goal), when
 *  it runs (a schedule) and what it knows (a memory). */
const GROUP_ICONS: Readonly<Record<string, string>> = {
  reads: "database",
  checks: "flag",
  runs: "schedule",
  knows: "memory",
};

/** The headings of the cards of each group, as the dirty registry names them. */
const GROUP_CARDS: Readonly<Record<string, readonly string[]>> = {
  reads: ["Telemetry table", "Investigation selector"],
  checks: ["Developer goal"],
  runs: ["Investigation schedule"],
  knows: [],
};

const ATIF_FILES_SOURCE = "atif_files";
const LOGGING_SOURCE = "cloud_logging";
const SPANS_SOURCE = "cloud_ops";
/** The view that the logging source reads; its name is fixed. */
const LOGGING_VIEW = "completions_view";

/** Builds a part of a value in the text font. */
function buildText(text: string): SummaryValuePart {
  return { text, mono: false };
}

/** Builds a part of a value in the code font: a literal identifier. */
function buildCode(text: string): SummaryValuePart {
  return { text, mono: true };
}

const FAILED: SummaryFact = {
  value: [buildText("Couldn't load")],
  detail: null,
};
const NOT_AVAILABLE = [buildText("Unavailable")];

/** Returns the metric names of both kinds; null when the config names neither list. */
function listMetricNames(config: Record<string, unknown>): string[] | null {
  const lists = [config["multi_turn_metrics"], config["single_turn_metrics"]];
  if (!lists.some(Array.isArray)) return null;
  return lists.flatMap((list) =>
    Array.isArray(list) ? list.map((name) => String(name)) : [],
  );
}

/** Builds the Reads cell: where the trajectories come from, and which ones. */
function buildReadsFact(config: Record<string, unknown>): SummaryFact {
  const source = readString(config, "telemetry_ingestion_source");
  const dataset = readString(config, "telemetry_dataset");
  const table = readString(config, "telemetry_table");
  const prefix = readString(config, "atif_uri");
  // In two parts, so a long name breaks after the dataset. The logging
  // source reads a view with a fixed name, and the spans source reads no
  // table: their value is the view, or the name of the source.
  const tableName =
    source === LOGGING_SOURCE
      ? LOGGING_VIEW
      : source === SPANS_SOURCE
        ? ""
        : table;
  const name =
    source === ATIF_FILES_SOURCE
      ? [prefix]
      : dataset && tableName
        ? [`${dataset}.`, tableName]
        : [];
  const sourceLabel = source ? describeTelemetrySource(source) : "";
  const needsTable = source !== LOGGING_SOURCE && source !== SPANS_SOURCE;
  const sourceIsValue = !name.some(Boolean) && !needsTable;
  // A files source reads a prefix, not a table.
  const missing =
    source === ATIF_FILES_SOURCE
      ? "No prefix configured"
      : "No table configured";

  const cap = config["data_evaluation_cap"];
  const capText =
    typeof cap === "number" && Number.isFinite(cap)
      ? `up to ${formatAquaNumber(cap)} per investigation`
      : null;
  const selection = readString(config, "investigation_selector_sql").trim()
    ? "selector"
    : readString(config, "data_sampling").trim()
      ? describeSampling(config)
      : null;
  const which = [selection, capText].filter(Boolean).join(", ");
  const detail = [sourceIsValue ? "" : sourceLabel, which]
    .filter(Boolean)
    .join(" · ");

  return {
    value: name.some(Boolean)
      ? name.map(buildCode)
      : [buildText(sourceIsValue ? sourceLabel : missing)],
    detail: detail || null,
  };
}

/** Builds the Looks for cell: the goal version and the built-in metrics. The
 *  configuration does not list the custom metrics an investigation runs, so
 *  the cell names the kind it counts. */
function buildLooksForFact(
  goal: GoalResponse,
  config: Record<string, unknown>,
): SummaryFact {
  if (!goal.available) {
    return {
      value: NOT_AVAILABLE,
      detail: goal.reason ?? null,
    };
  }
  const metrics = listMetricNames(config);
  const tail = metrics
    ? ` and ${formatNounCount(metrics.length, "built-in metric")}`
    : "";
  // A saved goal can lack a version: it is still a goal.
  const value = !goal.goal?.trim()
    ? [buildText(`No goal${tail}`)]
    : goal.version
      ? [
          buildText("Goal "),
          buildCode(goal.version.slice(0, 8)),
          buildText(tail),
        ]
      : [buildText(`Goal set${tail}`)];
  // The names as the configuration and the Metrics table of an
  // investigation print them.
  return { value, detail: null, detailNames: metrics ?? [] };
}

/** Builds the Runs cell: the schedule in words and the two triggers. */
function buildRunsFact(
  schedule: ScheduleResponse,
  config: EffectiveConfigResponse | undefined,
): SummaryFact {
  if (!schedule.available || !schedule.agent_key) {
    return {
      value: NOT_AVAILABLE,
      detail: schedule.reason ?? null,
    };
  }
  const afterDeployment =
    schedule.update_trigger_enabled ?? config?.ambient?.update_trigger_enabled;
  const deployment =
    typeof afterDeployment === "boolean"
      ? `After deployment ${afterDeployment ? "on" : "off"}`
      : null;
  if (schedule.scheduled_trigger_enabled === false) {
    return {
      value: [buildText("Schedule off")],
      detail: deployment,
    };
  }
  const cron = normalizeCron(schedule.investigation_schedule ?? "");
  if (!cron) return { value: NOT_AVAILABLE, detail: null };
  const words = formatCronWords(cron);
  return {
    // A schedule that cannot be put into words stays a cron: an identifier.
    value: [words ? buildText(formatSentenceCase(words)) : buildCode(cron)],
    detail: [
      "Schedule on",
      // The words name every time of the schedule: AQuA starts fewer.
      exceedsCronStartLimit(cron)
        ? "at most one investigation every 15 minutes"
        : null,
      deployment,
    ]
      .filter(Boolean)
      .join(" · "),
  };
}

/** Builds the Knows cell: the source snapshot and the memories. */
function buildKnowsFact(
  source: SourceResponse,
  memories: MemoriesResponse,
): SummaryFact {
  if (!source.available && source.reason) {
    return { value: NOT_AVAILABLE, detail: source.reason };
  }
  const value =
    source.available && source.revision
      ? [buildText("Source snapshot of revision "), buildCode(source.revision)]
      : [buildText("No source snapshot")];
  if (!memories.available) {
    return { value, detail: "Memories unavailable" };
  }
  const files =
    source.available && typeof source.file_count === "number"
      ? formatNounCount(source.file_count, "file")
      : null;
  const count = memories.memories.length;
  const kept = count === 1 ? "1 memory" : `${formatAquaNumber(count)} memories`;
  return { value, detail: [files, kept].filter(Boolean).join(" · ") };
}

/**
 * The summary row of Configuration: one fact per group of cards, each a link
 * to its group. It reads the cache entries of the cards, so it sends no
 * request of its own.
 */
@Component({
  selector: "aqua-config-summary",
  imports: [LoadingStateComponent, MatIconModule, RouterLink],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <nav class="summary" aria-label="Configuration summary">
      @for (cell of cells(); track cell.fragment) {
        <a
          class="cell"
          [routerLink]="[]"
          [fragment]="cell.fragment"
          queryParamsHandling="preserve"
        >
          <span class="label aqua-kind-line">
            <span class="aqua-icon-slot" aria-hidden="true">
              <mat-icon
                class="aqua-kind-icon"
                [svgIcon]="cell.icon"
                aria-hidden="true"
              />
            </span>
            <span>{{ cell.label }}</span>
          </span>
          @if (cell.loading) {
            <aqua-loading-state
              label="Loading…"
              variant="inline"
              [rows]="1"
            />
          } @else {
            <span class="value aqua-link"
              >@for (part of cell.fact.value; track $index) {
                <span [class.aqua-mono]="part.mono">{{ part.text }}</span
                ><wbr />
              }</span
            >
            @if (cell.fact.detail; as detail) {
              <span class="detail">{{ detail }}</span>
            } @else if (cell.fact.detailNames?.length) {
              <span class="detail aqua-mono">{{
                cell.fact.detailNames.join(", ")
              }}</span>
            }
          }
        </a>
      }
    </nav>
  `,
  styles: `
    /* The cells stand in one, two or four columns by the width of the
       summary, not of the window: with the navigation rail open it is far
       narrower, and a name must not break inside. */
    :host {
      display: block;
      min-width: 0;
      container-type: inline-size;
    }

    .summary {
      display: grid;
      grid-template-columns: minmax(0, 1fr);
      gap: var(--app-space-xxl);
    }

    @container (min-width: 440px) {
      .summary {
        grid-template-columns: repeat(2, minmax(0, 1fr));
      }
    }

    @container (min-width: 660px) {
      .summary {
        grid-template-columns: repeat(4, minmax(0, 1fr));
      }
    }

    .cell {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xs);
      min-width: 0;
      color: inherit;
      text-decoration: none;
    }

    .cell:focus-visible {
      outline: 3px solid var(--mat-sys-on-surface);
      outline-offset: 2px;
    }

    .label,
    .detail {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    .detail {
      overflow-wrap: anywhere;
    }

    .value {
      align-self: flex-start;
      max-width: 100%;
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface);
      overflow-wrap: anywhere;
    }
  `,
})
export class ConfigSummaryComponent {
  private readonly api = inject(AquaHttpService);
  private readonly cache = inject(QueryCache);
  private readonly agentContext = inject(AgentContext);
  private readonly dirtyRegistry = inject(ConfigDirtyRegistryService);

  private readonly configRef = this.cache.watch<EffectiveConfigResponse>(
    () => [...this.scope(), "effective-config"],
    () => this.api.getConfig(this.agentContext.agentKey()),
    { staleTime: 5 * 60_000 },
  );
  private readonly goalRef = this.cache.watch<GoalResponse>(
    () => [...this.scope(), "goal"],
    () => this.api.getGoal(this.agentContext.agentKey()),
  );
  private readonly scheduleRef = this.cache.watch<ScheduleResponse>(
    () => [...this.scope(), "schedule"],
    () => this.api.getSchedule(this.agentContext.agentKey()),
  );
  private readonly sourceRef = this.cache.watch<SourceResponse>(
    () => [...this.scope(), "source"],
    () => this.api.getSource(this.agentContext.agentKey()),
  );
  private readonly memoriesRef = this.cache.watch<MemoriesResponse>(
    () => [...this.scope(), "memories"],
    () => this.api.getMemories(this.agentContext.agentKey()),
  );

  readonly cells = computed<readonly SummaryCell[]>(() => {
    const config = this.configRef.data();
    const goal = this.goalRef.data();
    const schedule = this.scheduleRef.data();
    const source = this.sourceRef.data();
    const memories = this.memoriesRef.data();
    const configMap = config?.config ?? {};
    return [
      this.buildCell(
        "reads",
        "Reads",
        [this.configRef],
        () => config !== undefined && buildReadsFact(configMap),
      ),
      // The goal alone decides this cell: a failed configuration read leaves
      // out the metrics, and the goal card below has nothing to retry.
      this.buildCell(
        "checks",
        "Looks for",
        [this.goalRef],
        () =>
          goal !== undefined &&
          !isUnreachable(goal) &&
          buildLooksForFact(goal, configMap),
        [this.configRef],
      ),
      // The schedule answers the deployment trigger itself in most
      // deployments, so a failed configuration read does not fail this cell.
      this.buildCell(
        "runs",
        "Runs",
        [this.scheduleRef],
        () =>
          schedule !== undefined &&
          !isUnreachable(schedule, Boolean(schedule.agent_key)) &&
          buildRunsFact(schedule, config),
      ),
      this.buildCell(
        "knows",
        "Knows",
        [this.sourceRef, this.memoriesRef],
        () =>
          source !== undefined &&
          memories !== undefined &&
          !isUnreachable(source) &&
          !isUnreachable(memories) &&
          buildKnowsFact(source, memories),
      ),
    ];
  });

  private scope(): readonly unknown[] {
    return buildAgentScope(this.agentContext.agentKey());
  }

  /**
   * Resolves one cell from the state of its reads.
   *
   * Args:
   *   fragment: The id of the group the cell links to.
   *   label: The label of the cell.
   *   refs: The reads the cell needs.
   *   buildFact: Returns the fact, or false when a read holds no usable answer.
   *   optional: Reads the cell waits for, and whose failure it survives.
   *
   * Returns:
   *   The cell: loading, failed, or its fact, with the note of an unsaved edit.
   */
  private buildCell(
    fragment: string,
    label: string,
    refs: readonly QueryRef<unknown>[],
    buildFact: () => SummaryFact | false,
    optional: readonly QueryRef<unknown>[] = [],
  ): SummaryCell {
    const icon = GROUP_ICONS[fragment] ?? "info";
    // A read without an answer and without an error has not finished, even
    // in the moment before its request starts.
    const pending = [...refs, ...optional];
    if (pending.some((ref) => ref.data() === undefined && !ref.error())) {
      return { fragment, icon, label, loading: true, fact: FAILED };
    }
    const built = refs.some((ref) => ref.error()) ? false : buildFact();
    const fact = built || FAILED;
    const dirty = this.dirtyRegistry
      .dirtySectionNames()
      .some((name) => GROUP_CARDS[fragment]?.includes(name));
    return {
      fragment,
      icon,
      label,
      loading: false,
      fact: dirty ? { value: fact.value, detail: "Unsaved changes" } : fact,
    };
  }
}
