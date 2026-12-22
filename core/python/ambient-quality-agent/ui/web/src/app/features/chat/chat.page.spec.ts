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

import { Role, type Task, TaskState } from "@a2a-js/sdk";
import { LiveAnnouncer } from "@angular/cdk/a11y";
import { provideHttpClient } from "@angular/common/http";
import { provideHttpClientTesting } from "@angular/common/http/testing";
import { TestBed } from "@angular/core/testing";
import {
  ActivatedRoute,
  convertToParamMap,
  type ParamMap,
  type Params,
  provideRouter,
  Router,
} from "@angular/router";
import { BehaviorSubject } from "rxjs";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ChatContextsService } from "../../data/chat-contexts.service";
import { QueryCache } from "../../data/query-cache";
import type {
  ConfirmationItem,
  CreateLhaClientOptions,
  HorizonClient,
  SendOptions,
} from "../../lib/a2a-client";
import { makeDataPart, makeTextPart } from "../../lib/a2a-part";
import {
  listConversations,
  rememberConversation,
  rememberTask,
  resetConversationsForTest,
} from "../../lib/aqua-conversations";
import { IME_KEY_CODE } from "../../lib/ime";
import type { StoredContext } from "../../lib/lha-contexts";
import { _resetTaskHistoryCache } from "../../lib/task-history-cache";
import { provideAquaIcons } from "../../shared/icon-registry";
import { ChatPageComponent } from "./chat.page";
import { CHAT_CLIENT_FACTORY, RECORD_ROOT_CAUSE_TOOL } from "./chat-models";

async function flushMicrotasks(ticks = 8): Promise<void> {
  for (let i = 0; i < ticks; i++) {
    await Promise.resolve();
  }
}

function artifactTextEvent(taskId: string, text: string): unknown {
  return {
    payload: {
      $case: "artifactUpdate",
      value: {
        taskId,
        artifact: {
          parts: [makeTextPart(text)],
        },
      },
    },
  };
}

function statusEvent(
  taskId: string,
  state: TaskState,
  parts: unknown[] = [],
): unknown {
  return {
    payload: {
      $case: "statusUpdate",
      value: {
        taskId,
        status: {
          state,
          message:
            parts.length > 0 ? { role: Role.ROLE_AGENT, parts } : undefined,
        },
      },
    },
  };
}

interface MockClientHandle {
  client: HorizonClient;
  sendStreamSpy: ReturnType<typeof vi.fn>;
  sendConfirmationsSpy: ReturnType<typeof vi.fn>;
  getTaskSpy: ReturnType<typeof vi.fn>;
  resubscribeTaskSpy: ReturnType<typeof vi.fn>;
  cancelTaskSpy: ReturnType<typeof vi.fn>;
}

function createMockClient(
  contextId: string,
  handlers?: {
    onSendStream?: (
      text: string,
      opts?: SendOptions,
    ) => AsyncGenerator<unknown, void, void>;
    onSendConfirmations?: (
      items: ConfirmationItem[],
    ) => AsyncGenerator<unknown, void, void>;
    onGetTask?: (taskId: string) => Promise<Task>;
    onResubscribeTask?: (taskId: string) => AsyncGenerator<unknown, void, void>;
  },
): MockClientHandle {
  const sendStreamSpy = vi.fn(
    (text: string, opts?: SendOptions): AsyncGenerator<unknown, void, void> => {
      if (handlers?.onSendStream) return handlers.onSendStream(text, opts);
      return (async function* () {
        yield artifactTextEvent("task-1", `Echo: ${text}`);
        yield statusEvent("task-1", TaskState.TASK_STATE_COMPLETED);
      })();
    },
  );

  const sendConfirmationsSpy = vi.fn(
    (items: ConfirmationItem[]): AsyncGenerator<unknown, void, void> => {
      if (handlers?.onSendConfirmations)
        return handlers.onSendConfirmations(items);
      return (async function* () {
        yield artifactTextEvent(
          "task-batch",
          `Batched ${items.length} decisions.`,
        );
        yield statusEvent("task-batch", TaskState.TASK_STATE_COMPLETED);
      })();
    },
  );

  const getTaskSpy = vi.fn(async (taskId: string): Promise<Task> => {
    if (handlers?.onGetTask) return handlers.onGetTask(taskId);
    return {
      id: taskId,
      contextId,
      status: { state: TaskState.TASK_STATE_COMPLETED },
      history: [],
      artifacts: [],
    } as unknown as Task;
  });

  const resubscribeTaskSpy = vi.fn(
    (taskId: string): AsyncGenerator<unknown, void, void> => {
      if (handlers?.onResubscribeTask)
        return handlers.onResubscribeTask(taskId);
      return (async function* () {
        yield statusEvent(taskId, TaskState.TASK_STATE_COMPLETED);
      })();
    },
  );

  const cancelTaskSpy = vi.fn(async () => {});

  const client: HorizonClient = {
    contextId,
    sendStream: sendStreamSpy,
    sendConfirmations: sendConfirmationsSpy,
    getTask: getTaskSpy,
    cancelTask: cancelTaskSpy,
    resubscribeTask: resubscribeTaskSpy,
  };

  return {
    client,
    sendStreamSpy,
    sendConfirmationsSpy,
    getTaskSpy,
    resubscribeTaskSpy,
    cancelTaskSpy,
  };
}

describe("ChatPageComponent", () => {
  let paramMap$: BehaviorSubject<ParamMap>;
  let queryParamMap$: BehaviorSubject<ParamMap>;
  let queryParams$: BehaviorSubject<Params>;
  let cache: QueryCache;
  let router: Router;
  let mockHandles: MockClientHandle[];

  function setupTestBed(
    factoryImpl?: (opts: CreateLhaClientOptions) => Promise<HorizonClient>,
  ) {
    mockHandles = [];
    paramMap$ = new BehaviorSubject<ParamMap>(convertToParamMap({}));
    queryParamMap$ = new BehaviorSubject<ParamMap>(convertToParamMap({}));
    queryParams$ = new BehaviorSubject<Params>({});

    TestBed.configureTestingModule({
      providers: [
        provideRouter([{ path: "c", component: ChatPageComponent }]),
        provideHttpClient(),
        provideHttpClientTesting(),
        provideAquaIcons(),
        {
          provide: ActivatedRoute,
          useValue: {
            paramMap: paramMap$.asObservable(),
            queryParamMap: queryParamMap$.asObservable(),
            queryParams: queryParams$.asObservable(),
          },
        },
        {
          provide: CHAT_CLIENT_FACTORY,
          useValue: async (opts: CreateLhaClientOptions) => {
            if (factoryImpl) return factoryImpl(opts);
            const handle = createMockClient(opts.contextId);
            mockHandles.push(handle);
            return handle.client;
          },
        },
      ],
    });
    cache = TestBed.inject(QueryCache);
    router = TestBed.inject(Router);
    cache.clearForTest();
  }

  beforeEach(() => {
    window.localStorage.clear();
    resetConversationsForTest();
    _resetTaskHistoryCache();
    vi.spyOn(globalThis, "fetch").mockResolvedValue(
      new Response(JSON.stringify({ contexts: [] }), { status: 501 }),
    );
  });

  afterEach(() => {
    vi.restoreAllMocks();
    cache?.clearForTest();
    resetConversationsForTest();
    _resetTaskHistoryCache();
    window.localStorage.clear();
  });

  it("enables composer once connected, streams A2A reply, locks URL, and lists the chat in the navigation rail", async () => {
    setupTestBed();
    const navSpy = vi.spyOn(router, "navigate").mockResolvedValue(true);

    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const composer = el.querySelector(
      'textarea[placeholder="Ask anything"]',
    ) as HTMLTextAreaElement;
    expect(composer).not.toBeNull();
    expect(composer.disabled).toBe(false);

    const prompt = "What are the top insights right now?";
    composer.value = prompt;
    composer.dispatchEvent(new Event("input"));
    fixture.detectChanges();

    const sendBtn = el.querySelector(
      'button[aria-label="Send"]',
    ) as HTMLButtonElement;
    expect(sendBtn.disabled).toBe(false);
    sendBtn.click();
    await flushMicrotasks();
    fixture.detectChanges();

    expect(mockHandles[0]?.sendStreamSpy).toHaveBeenCalledWith(
      prompt,
      expect.objectContaining({ messageId: expect.any(String) }),
    );
    expect(el.textContent).toContain(`Echo: ${prompt}`);

    const cid = mockHandles[0]?.client.contextId;
    expect(navSpy).toHaveBeenCalledWith(
      ["/c"],
      expect.objectContaining({
        queryParams: expect.objectContaining({ id: cid }),
        replaceUrl: true,
      }),
    );

    const railChats = TestBed.inject(ChatContextsService).agentChats();
    expect(railChats.some((c) => c.title === prompt)).toBe(true);
  });

  it("handles ?q= prompt handoff by stripping q, waiting for client, and auto-sending", async () => {
    let resolveClient!: (c: HorizonClient) => void;
    let builtHandle!: MockClientHandle;

    setupTestBed((opts) => {
      builtHandle = createMockClient(opts.contextId, {
        onSendStream: async function* () {
          yield artifactTextEvent(
            "task-q",
            "The newest sweep is complete with 2 findings.",
          );
          yield statusEvent("task-q", TaskState.TASK_STATE_COMPLETED);
        },
      });
      return new Promise<HorizonClient>((res) => {
        resolveClient = res;
      });
    });

    const navSpy = vi
      .spyOn(router, "navigate")
      .mockImplementation(async (_commands, extras) => {
        const qp = extras?.queryParams as Record<string, string> | undefined;
        queryParamMap$.next(convertToParamMap(qp ?? {}));
        return true;
      });

    queryParamMap$.next(
      convertToParamMap({
        q: "Summarize the latest run",
        insight: "ins-42",
      }),
    );

    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();

    // q must be stripped from URL via replaceUrl while preserving ?id=.
    expect(navSpy).toHaveBeenCalledWith(
      ["/c"],
      expect.objectContaining({
        queryParams: expect.objectContaining({ id: expect.any(String) }),
        replaceUrl: true,
      }),
    );
    expect(builtHandle.sendStreamSpy).not.toHaveBeenCalled();

    // Once the client resolves, the prompt sends automatically.
    resolveClient(builtHandle.client);
    await flushMicrotasks();
    fixture.detectChanges();

    expect(builtHandle.sendStreamSpy).toHaveBeenCalledWith(
      "Summarize the latest run",
      expect.any(Object),
    );
    expect((fixture.nativeElement as HTMLElement).textContent).toContain(
      "The newest sweep is complete",
    );
  });

  it("wires HITL confirmation card Approve to client.sendConfirmations and invalidates goal cache", async () => {
    let handle!: MockClientHandle;
    setupTestBed(async (opts) => {
      handle = createMockClient(opts.contextId, {
        onSendStream: async function* () {
          const confirmPart = makeDataPart(
            {
              id: "call-goal-1",
              name: "adk_request_confirmation",
              args: {
                originalFunctionCall: {
                  name: "set_goal",
                  args: { goal: "Never fabricate refund numbers." },
                },
                toolConfirmation: {
                  hint: "Save this developer goal?",
                  payload: null,
                },
              },
            },
            { adk_type: "function_call" },
          );
          yield statusEvent("task-hitl", TaskState.TASK_STATE_INPUT_REQUIRED, [
            confirmPart,
          ]);
        },
        onSendConfirmations: async function* () {
          yield artifactTextEvent("task-hitl-2", "Saved the new goal.");
          yield statusEvent("task-hitl-2", TaskState.TASK_STATE_COMPLETED);
        },
      });
      return handle.client;
    });
    vi.spyOn(router, "navigate").mockResolvedValue(true);

    const invalidateSpy = vi.spyOn(cache, "invalidateKey");

    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const composer = el.querySelector(
      'textarea[placeholder="Ask anything"]',
    ) as HTMLTextAreaElement;
    composer.value = "Update our goal";
    composer.dispatchEvent(new Event("input"));
    fixture.detectChanges();

    (
      el.querySelector('button[aria-label="Send"]') as HTMLButtonElement
    ).click();
    await flushMicrotasks();
    fixture.detectChanges();

    // HITL goal confirmation card should render with goal preview & Approve button.
    expect(el.textContent).toContain("Never fabricate refund numbers.");
    const approveBtn = [...el.querySelectorAll("aqua-hitl-card button")].find(
      (b) => b.textContent?.trim() === "Approve",
    ) as HTMLButtonElement;
    expect(approveBtn).not.toBeNull();

    approveBtn.click();
    await flushMicrotasks();
    fixture.detectChanges();

    expect(handle.sendConfirmationsSpy).toHaveBeenCalledWith(
      [{ callId: "call-goal-1", confirmed: true, payload: null }],
      expect.objectContaining({ signal: expect.any(AbortSignal) }),
    );
    expect(el.textContent).toContain("Approved");
    expect(el.textContent).toContain("Saved the new goal.");
    expect(invalidateSpy).toHaveBeenCalledWith(["aqua", "agent", null, "goal"]);
  });

  it("renders root-cause tool results with DiffBlock and supports find-in-chat", async () => {
    setupTestBed(async (opts) => {
      const handle = createMockClient(opts.contextId, {
        onSendStream: async function* () {
          yield statusEvent("task-rc", TaskState.TASK_STATE_WORKING, [
            makeDataPart(
              {
                id: "call-rc-1",
                name: RECORD_ROOT_CAUSE_TOOL,
                args: {
                  edits: [{ path: "agent.py", start_line: 10, end_line: 12 }],
                },
              },
              { adk_type: "function_call" },
            ),
            makeDataPart(
              {
                id: "call-rc-1",
                name: RECORD_ROOT_CAUSE_TOOL,
                response: {
                  recorded: true,
                  record: {
                    root_cause_id: "rc-1",
                    insight_id: "ins-1",
                    occurrence_id: "occ-1",
                    agent_revision: "rev-1",
                    summary: "Missing currency validation",
                    created_at: "2026-04-01T12:00:00Z",
                    edits: [
                      {
                        path: "agent.py",
                        start_line: 10,
                        end_line: 12,
                        before: "return amount",
                        after: "return validate_currency(amount)",
                      },
                    ],
                  },
                },
              },
              { adk_type: "function_response" },
            ),
          ]);
          yield artifactTextEvent(
            "task-rc",
            "Recorded diagnosis for needle-term.",
          );
          yield statusEvent("task-rc", TaskState.TASK_STATE_COMPLETED);
        },
      });
      return handle.client;
    });
    vi.spyOn(router, "navigate").mockResolvedValue(true);
    const invalidatePrefixSpy = vi.spyOn(cache, "invalidatePrefix");

    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    fixture.detectChanges();
    expect(invalidatePrefixSpy).not.toHaveBeenCalled();

    const el = fixture.nativeElement as HTMLElement;
    const composer = el.querySelector(
      'textarea[placeholder="Ask anything"]',
    ) as HTMLTextAreaElement;
    composer.value = "Diagnose this bug";
    composer.dispatchEvent(new Event("input"));
    fixture.detectChanges();
    (
      el.querySelector('button[aria-label="Send"]') as HTMLButtonElement
    ).click();
    await flushMicrotasks();
    fixture.detectChanges();

    expect(el.querySelector("aqua-diff")).not.toBeNull();
    expect(el.textContent).toContain("validate_currency");
    // The card names the parts of the diagnosis as the page of the insight.
    expect(
      [...el.querySelectorAll('[data-testid="root-cause-record"] dt')].map(
        (label) => label.textContent?.trim(),
      ),
    ).toEqual(["Root cause", "Proposed fix"]);
    // The panel has the label of the tool, not its name.
    expect(el.querySelector(".tool-title")?.textContent?.trim()).toBe(
      "Record the diagnosis",
    );
    // The card says the result first, with the mark of a diagnosed insight
    // and the way to the page of the insight.
    const recordHead = el.querySelector(
      '[data-testid="root-cause-record"] .rc-head',
    );
    expect(
      recordHead?.querySelector(".status")?.getAttribute("data-presentation"),
    ).toBe("positive");
    expect(recordHead?.textContent?.replace(/\s+/g, " ").trim()).toBe(
      "Diagnosis recorded Open the insight",
    );
    expect(recordHead?.querySelector("a")?.getAttribute("href")).toBe(
      "/insights/ins-1",
    );
    // A recorded diagnosis changes what the lists of insights and the page
    // of the insight say: their reads are stale.
    expect(
      invalidatePrefixSpy.mock.calls.map(([prefix]) => prefix.at(-1)),
    ).toEqual(["insights", "insight"]);

    // The state of a tool call closes the line of its header: it is the
    // last piece of the description, and the rule that puts the description
    // at the end names the panel, so it outranks the shared header rule
    // whatever the order of the two style sheets.
    const toolDescription = el.querySelector(
      ".tool-panel mat-expansion-panel-header .tool-desc",
    );
    expect(
      toolDescription?.lastElementChild?.classList.contains("tool-done-icon"),
    ).toBe(true);
    const bubbleStyles = [
      ...document.head.querySelectorAll("style"),
      ...el.querySelectorAll("style"),
    ]
      .map((style) => style.textContent ?? "")
      .join("\n");
    expect(bubbleStyles).toMatch(
      /\.tool-panel\[[^\]]+\]\s+\.tool-desc\[[^\]]+\]\s*\{[^}]*justify-content:\s*flex-end/,
    );

    // Open Find-in-chat and search for "needle-term".
    const findBtn = el.querySelector(
      'button[aria-label="Find in chat"]',
    ) as HTMLButtonElement;
    findBtn.click();
    fixture.detectChanges();

    const findInput = el.querySelector(
      'input[aria-label="Find in chat"]',
    ) as HTMLInputElement;
    findInput.value = "needle-term";
    findInput.dispatchEvent(new Event("input"));
    fixture.detectChanges();

    expect(el.textContent).toContain("1 of 1");
  });

  it("says that the chat could not be loaded when no message of it can be read, and reads again on Try again", async () => {
    const existingId = "ctx-unread-1";
    rememberConversation(existingId, "Prior prompt");
    rememberTask(existingId, "task-done");

    let failing = true;
    let handle!: MockClientHandle;
    setupTestBed(async (opts) => {
      handle = createMockClient(opts.contextId, {
        onGetTask: async (taskId: string) => {
          if (failing) throw new Error("POST /a2a -> 500");
          return {
            id: taskId,
            contextId: existingId,
            status: { state: TaskState.TASK_STATE_COMPLETED },
            history: [
              {
                messageId: "u-1",
                role: Role.ROLE_USER,
                parts: [makeTextPart("Prior prompt")],
              },
            ],
            artifacts: [{ parts: [makeTextPart("The earlier answer.")] }],
          } as unknown as Task;
        },
      });
      return handle.client;
    });

    queryParamMap$.next(convertToParamMap({ id: existingId }));

    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks(12);
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const block = el.querySelector(".transcript aqua-error-state");
    // The text of the transport is not the cause of a failed read.
    expect(block?.querySelector(".summary")?.textContent?.trim()).toBe(
      "Couldn't load the chat: couldn't reach AQuA.",
    );
    expect(el.querySelector("aqua-chat-message-bubble")).toBeNull();

    // An error answer of the server is the cause as it is.
    handle.getTaskSpy.mockImplementationOnce(async () => {
      throw Object.assign(new Error("Task not found"), {
        envelopeCode: -32001,
      });
    });
    const firstRetry = Array.from(block?.querySelectorAll("button") ?? []).find(
      (b) => b.textContent?.includes("Try again"),
    );
    firstRetry?.click();
    await flushMicrotasks(12);
    fixture.detectChanges();
    expect(
      el
        .querySelector(".transcript aqua-error-state .summary")
        ?.textContent?.trim(),
    ).toBe("Couldn't load the chat: Task not found.");

    failing = false;
    const retry = Array.from(
      el
        .querySelector(".transcript aqua-error-state")
        ?.querySelectorAll("button") ?? [],
    ).find((b) => b.textContent?.includes("Try again"));
    retry?.click();
    await flushMicrotasks(12);
    fixture.detectChanges();

    expect(el.querySelector(".transcript aqua-error-state")).toBeNull();
    expect(el.textContent).toContain("The earlier answer.");
  });

  it("falls back to getTask when resubscribeTask throws an inactive -32001 error on reload", async () => {
    const existingId = "ctx-reload-1";
    rememberConversation(existingId, "Prior prompt");
    rememberTask(existingId, "task-inflight");

    let getTaskCalls = 0;
    let handle!: MockClientHandle;
    setupTestBed(async (opts) => {
      handle = createMockClient(opts.contextId, {
        onGetTask: async (taskId: string) => {
          getTaskCalls++;
          if (getTaskCalls === 1) {
            return {
              id: taskId,
              contextId: existingId,
              status: { state: TaskState.TASK_STATE_WORKING },
              history: [
                {
                  messageId: "u-1",
                  role: Role.ROLE_USER,
                  parts: [makeTextPart("Prior prompt")],
                },
              ],
              artifacts: [],
            } as unknown as Task;
          }
          return {
            id: taskId,
            contextId: existingId,
            status: { state: TaskState.TASK_STATE_COMPLETED },
            history: [
              {
                messageId: "u-1",
                role: Role.ROLE_USER,
                parts: [makeTextPart("Prior prompt")],
              },
            ],
            artifacts: [
              { parts: [makeTextPart("Recovered final answer via getTask.")] },
            ],
          } as unknown as Task;
        },
        onResubscribeTask: () =>
          ({
            [Symbol.asyncIterator]() {
              return this;
            },
            next: () =>
              Promise.reject(
                new Error(
                  "SSE event contained an error: task not active (Code: -32001)",
                ),
              ),
            return: () => Promise.resolve({ done: true, value: undefined }),
            throw: (err: unknown) => Promise.reject(err),
          }) as AsyncGenerator<unknown, void, void>,
      });
      return handle.client;
    });

    queryParamMap$.next(convertToParamMap({ id: existingId }));

    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks(12);
    fixture.detectChanges();

    expect(handle.resubscribeTaskSpy).toHaveBeenCalledWith(
      "task-inflight",
      expect.any(Object),
    );
    expect(handle.getTaskSpy.mock.calls.length).toBeGreaterThanOrEqual(2);
    expect((fixture.nativeElement as HTMLElement).textContent).toContain(
      "Recovered final answer via getTask.",
    );
  });

  it("queues follow-up messages while busy and restores them to composer on Stop", async () => {
    let releaseFirstStream!: () => void;
    let handle!: MockClientHandle;
    setupTestBed(async (opts) => {
      handle = createMockClient(opts.contextId, {
        onSendStream: async function* (_text, sendOpts) {
          yield artifactTextEvent("task-busy", "Working on first prompt…");
          await new Promise<void>((resolve, reject) => {
            releaseFirstStream = resolve;
            sendOpts?.signal?.addEventListener(
              "abort",
              () => reject(new DOMException("aborted", "AbortError")),
              { once: true },
            );
          });
          yield statusEvent("task-busy", TaskState.TASK_STATE_COMPLETED);
        },
      });
      return handle.client;
    });
    vi.spyOn(router, "navigate").mockResolvedValue(true);

    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const composer = el.querySelector(
      'textarea[placeholder="Ask anything"]',
    ) as HTMLTextAreaElement;
    composer.value = "First prompt";
    composer.dispatchEvent(new Event("input"));
    fixture.detectChanges();

    (
      el.querySelector('button[aria-label="Send"]') as HTMLButtonElement
    ).click();
    await flushMicrotasks();
    fixture.detectChanges();

    // While busy, typing and submitting queues the message.
    const busyComposer = el.querySelector("textarea") as HTMLTextAreaElement;
    busyComposer.value = "Queued follow-up";
    busyComposer.dispatchEvent(new Event("input"));
    fixture.detectChanges();
    (
      el.querySelector(
        'button[aria-label="Queue follow-up"]',
      ) as HTMLButtonElement
    ).click();
    fixture.detectChanges();

    expect(el.textContent).toContain("Queued follow-up");

    // Clicking Stop cancels the active task and restores the queued text to the composer.
    const stopBtn = el.querySelector(
      'button[aria-label="Stop the reply"]',
    ) as HTMLButtonElement;
    expect(stopBtn).not.toBeNull();
    stopBtn.click();
    await flushMicrotasks();
    fixture.detectChanges();

    expect(handle.cancelTaskSpy).toHaveBeenCalledWith("task-busy");
    expect((el.querySelector("textarea") as HTMLTextAreaElement).value).toBe(
      "Queued follow-up",
    );
    releaseFirstStream?.();
  });

  it("still sends and streams when localStorage.setItem throws QuotaExceededError", async () => {
    setupTestBed();
    vi.spyOn(router, "navigate").mockResolvedValue(true);

    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    fixture.detectChanges();

    vi.spyOn(Storage.prototype, "setItem").mockImplementation(() => {
      throw new DOMException("Quota exceeded", "QuotaExceededError");
    });

    const el = fixture.nativeElement as HTMLElement;
    const composer = el.querySelector(
      'textarea[placeholder="Ask anything"]',
    ) as HTMLTextAreaElement;
    composer.value = "Survive full storage";
    composer.dispatchEvent(new Event("input"));
    fixture.detectChanges();
    (
      el.querySelector('button[aria-label="Send"]') as HTMLButtonElement
    ).click();
    await flushMicrotasks();
    fixture.detectChanges();

    expect(mockHandles[0]?.sendStreamSpy).toHaveBeenCalledWith(
      "Survive full storage",
      expect.any(Object),
    );
    expect(el.textContent).toContain("Echo: Survive full storage");
  });

  it("resets attachments, rename mode, and find bar when switching chats", async () => {
    rememberConversation("ctx-a", "First chat");
    rememberConversation("ctx-b", "Second chat");
    setupTestBed();
    queryParamMap$.next(convertToParamMap({ id: "ctx-a" }));

    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    fixture.detectChanges();

    const comp = fixture.componentInstance;
    comp.attachments.set([
      {
        id: "att-1",
        name: "secret.txt",
        mimeType: "text/plain",
        file: new File(["hello"], "secret.txt", { type: "text/plain" }),
        previewUrl: null,
      },
    ]);
    comp.startRename("First chat");
    comp.openFind();
    fixture.detectChanges();

    expect(comp.attachments().length).toBe(1);
    expect(comp.renaming()).toBe(true);
    expect(comp.findOpen()).toBe(true);

    // Switching to another chat must clear transient composer/header state.
    queryParamMap$.next(convertToParamMap({ id: "ctx-b" }));
    fixture.detectChanges();
    await flushMicrotasks();
    fixture.detectChanges();

    expect(comp.attachments().length).toBe(0);
    expect(comp.renaming()).toBe(false);
    expect(comp.findOpen()).toBe(false);
  });

  it("leaves Enter and Escape to an IME composing in the rename field, the find bar, and the composer", async () => {
    rememberConversation("ctx-a", "First chat");
    setupTestBed();
    queryParamMap$.next(convertToParamMap({ id: "ctx-a" }));
    const fixture = TestBed.createComponent(ChatPageComponent);
    const el = fixture.nativeElement as HTMLElement;
    document.body.appendChild(el);
    fixture.detectChanges();
    await flushMicrotasks();
    fixture.detectChanges();

    const comp = fixture.componentInstance;
    comp.startRename("First chat");
    comp.openFind();
    fixture.detectChanges();
    const press = (selector: string, init: KeyboardEventInit) => {
      const event = new KeyboardEvent("keydown", {
        bubbles: true,
        cancelable: true,
        ...init,
      });
      el.querySelector(selector)?.dispatchEvent(event);
      fixture.detectChanges();
      return event;
    };

    for (const init of [{ isComposing: true }, { keyCode: IME_KEY_CODE }]) {
      press(".rename-input", { key: "Escape", ...init });
      press(".find-input", { key: "Escape", ...init });
      expect(comp.renaming()).toBe(true);
      expect(comp.findOpen()).toBe(true);
      for (const field of [".find-input", "aqua-chat-composer textarea"]) {
        const enter = press(field, { key: "Enter", ...init });
        expect(enter.defaultPrevented).toBe(false);
      }
    }

    expect(
      press("aqua-chat-composer textarea", { key: "Enter" }).defaultPrevented,
    ).toBe(true);
    press(".find-input", { key: "Escape" });
    expect(comp.findOpen()).toBe(false);
    press(".rename-input", { key: "Escape" });
    expect(comp.renaming()).toBe(false);
    el.remove();
  });

  it("does not loop resubscribe when a stuck WORKING task returns inactive -32001", async () => {
    const stuckId = "ctx-stuck-1";
    rememberConversation(stuckId, "Stuck prompt");
    rememberTask(stuckId, "task-stuck");

    let handle!: MockClientHandle;
    setupTestBed(async (opts) => {
      handle = createMockClient(opts.contextId, {
        onGetTask: async (taskId: string) =>
          ({
            id: taskId,
            contextId: stuckId,
            status: { state: TaskState.TASK_STATE_WORKING },
            history: [
              {
                messageId: "u-stuck",
                role: Role.ROLE_USER,
                parts: [makeTextPart("Stuck prompt")],
              },
            ],
            artifacts: [],
          }) as unknown as Task,
        onResubscribeTask: () =>
          ({
            [Symbol.asyncIterator]() {
              return this;
            },
            next: () =>
              Promise.reject(
                new Error(
                  "SSE event contained an error: task not active (Code: -32001)",
                ),
              ),
            return: () => Promise.resolve({ done: true, value: undefined }),
            throw: (err: unknown) => Promise.reject(err),
          }) as AsyncGenerator<unknown, void, void>,
      });
      return handle.client;
    });

    queryParamMap$.next(convertToParamMap({ id: stuckId }));
    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks(16);
    fixture.detectChanges();

    expect(handle.resubscribeTaskSpy).toHaveBeenCalledTimes(1);
    expect(fixture.componentInstance.activeResubscribeTaskId()).toBeNull();
  });

  it("preserves the user message with Retry on transport error and keeps transcript on reconnect", async () => {
    setupTestBed(async (opts) => {
      const handle = createMockClient(opts.contextId, {
        onSendStream: () =>
          ({
            [Symbol.asyncIterator]() {
              return this;
            },
            next: () => Promise.reject(new TypeError("Failed to fetch")),
            return: () => Promise.resolve({ done: true, value: undefined }),
            throw: (err: unknown) => Promise.reject(err),
          }) as AsyncGenerator<unknown, void, void>,
      });
      mockHandles.push(handle);
      return handle.client;
    });
    vi.spyOn(router, "navigate").mockResolvedValue(true);

    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const composer = el.querySelector(
      'textarea[placeholder="Ask anything"]',
    ) as HTMLTextAreaElement;
    composer.value = "Important diagnostic prompt";
    composer.dispatchEvent(new Event("input"));
    fixture.detectChanges();
    (
      el.querySelector('button[aria-label="Send"]') as HTMLButtonElement
    ).click();
    await flushMicrotasks();
    fixture.detectChanges();

    expect(fixture.componentInstance.sessionLost()).toBe(true);
    expect(el.textContent).toContain("Important diagnostic prompt");
    expect(el.textContent).toContain("Not sent: connection lost.");
    expect(
      [...el.querySelectorAll("button")].some(
        (b) => b.textContent?.trim() === "Try again",
      ),
    ).toBe(true);

    // Reconnecting must keep the transcript intact instead of wiping messages.
    fixture.componentInstance.reconnect();
    await flushMicrotasks();
    fixture.detectChanges();

    expect(fixture.componentInstance.sessionLost()).toBe(false);
    expect(el.textContent).toContain("Important diagnostic prompt");
  });

  it("sends a message that was not sent again in its place and keeps Try again when it fails again", async () => {
    let attempts = 0;
    let handle!: MockClientHandle;
    const rejectingStream = (): AsyncGenerator<unknown, void, void> =>
      ({
        [Symbol.asyncIterator]() {
          return this;
        },
        next: () => Promise.reject(new TypeError("Failed to fetch")),
        return: () => Promise.resolve({ done: true, value: undefined }),
        throw: (err: unknown) => Promise.reject(err),
      }) as AsyncGenerator<unknown, void, void>;
    setupTestBed(async (opts) => {
      handle = createMockClient(opts.contextId, {
        onSendStream: () => {
          attempts += 1;
          if (attempts < 3) return rejectingStream();
          return (async function* () {
            yield artifactTextEvent("task-retry", "Here is the answer.");
            yield statusEvent("task-retry", TaskState.TASK_STATE_COMPLETED);
          })();
        },
      });
      mockHandles.push(handle);
      return handle.client;
    });
    vi.spyOn(router, "navigate").mockResolvedValue(true);

    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const composer = el.querySelector("textarea") as HTMLTextAreaElement;
    composer.value = "Why did it fail?";
    composer.dispatchEvent(new Event("input"));
    fixture.detectChanges();
    (
      el.querySelector('button[aria-label="Send"]') as HTMLButtonElement
    ).click();
    await flushMicrotasks();
    fixture.detectChanges();

    const findRetry = (): HTMLButtonElement | null =>
      el.querySelector<HTMLButtonElement>(".failed-row button");
    const countUserMessages = (): number =>
      fixture.componentInstance.messages().filter((m) => m.role === "user")
        .length;
    expect(findRetry()?.textContent?.trim()).toBe("Try again");
    const firstId = fixture.componentInstance.messages()[0]?.id;

    // The second send fails too: the same message, its row and its button
    // are there, so the focus has a place to stay.
    findRetry()?.click();
    await flushMicrotasks();
    fixture.detectChanges();
    expect(handle.sendStreamSpy).toHaveBeenCalledTimes(2);
    expect(countUserMessages()).toBe(1);
    expect(fixture.componentInstance.messages()[0]?.id).toBe(firstId);
    expect(findRetry()?.textContent?.trim()).toBe("Try again");
    expect(el.textContent).toContain("Not sent: connection lost.");

    // The third send gets its reply: the mark leaves.
    findRetry()?.click();
    await flushMicrotasks();
    fixture.detectChanges();
    expect(handle.sendStreamSpy).toHaveBeenCalledTimes(3);
    expect(countUserMessages()).toBe(1);
    expect(findRetry()).toBeNull();
    expect(el.textContent).not.toContain("Not sent");
    expect(el.textContent).toContain("Here is the answer.");
  });

  it("asks a card again when its answer was not sent", async () => {
    let answers = 0;
    let handle!: MockClientHandle;
    setupTestBed(async (opts) => {
      handle = createMockClient(opts.contextId, {
        onSendStream: async function* () {
          const confirmPart = makeDataPart(
            {
              id: "call-goal-1",
              name: "adk_request_confirmation",
              args: {
                originalFunctionCall: {
                  name: "set_goal",
                  args: { goal: "Never fabricate refund numbers." },
                },
                toolConfirmation: {
                  hint: "Save this developer goal?",
                  payload: null,
                },
              },
            },
            { adk_type: "function_call" },
          );
          yield statusEvent("task-hitl", TaskState.TASK_STATE_INPUT_REQUIRED, [
            confirmPart,
          ]);
        },
        onSendConfirmations: () => {
          answers += 1;
          if (answers === 1) {
            return {
              [Symbol.asyncIterator]() {
                return this;
              },
              next: () => Promise.reject(new TypeError("Failed to fetch")),
              return: () => Promise.resolve({ done: true, value: undefined }),
              throw: (err: unknown) => Promise.reject(err),
            } as AsyncGenerator<unknown, void, void>;
          }
          return (async function* () {
            yield artifactTextEvent("task-hitl-2", "Saved the new goal.");
            yield statusEvent("task-hitl-2", TaskState.TASK_STATE_COMPLETED);
          })();
        },
      });
      mockHandles.push(handle);
      return handle.client;
    });
    vi.spyOn(router, "navigate").mockResolvedValue(true);

    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const composer = el.querySelector("textarea") as HTMLTextAreaElement;
    composer.value = "Update our goal";
    composer.dispatchEvent(new Event("input"));
    fixture.detectChanges();
    (
      el.querySelector('button[aria-label="Send"]') as HTMLButtonElement
    ).click();
    await flushMicrotasks();
    fixture.detectChanges();

    const findApprove = (): HTMLButtonElement | undefined =>
      [...el.querySelectorAll<HTMLButtonElement>("aqua-hitl-card button")].find(
        (b) => b.textContent?.trim() === "Approve",
      );
    findApprove()?.click();
    await flushMicrotasks();
    fixture.detectChanges();

    // Nothing came back: the card is not answered, and the line says so.
    expect(el.textContent).not.toContain("Approved");
    expect(findApprove()).toBeDefined();
    expect(
      [...el.querySelectorAll(".aqua-alert-line-error")].map((line) =>
        line.textContent?.replace(/\s+/g, " ").trim(),
      ),
    ).toEqual(["Not sent: connection lost."]);

    // The second answer arrives: the line leaves with it.
    findApprove()?.click();
    await flushMicrotasks();
    fixture.detectChanges();
    expect(el.textContent).toContain("Approved");
    expect(el.textContent).toContain("Saved the new goal.");
    expect(el.textContent).not.toContain("Not sent");
  });

  it("batches multiple sibling HITL confirmation cards into one sendConfirmations call", async () => {
    let handle!: MockClientHandle;
    setupTestBed(async (opts) => {
      handle = createMockClient(opts.contextId, {
        onSendStream: async function* () {
          yield statusEvent("task-multi", TaskState.TASK_STATE_INPUT_REQUIRED, [
            makeDataPart(
              {
                id: "call-1",
                name: "adk_request_confirmation",
                args: {
                  originalFunctionCall: { name: "tool_one", args: {} },
                  toolConfirmation: { hint: "Approve step one?" },
                },
              },
              { adk_type: "function_call" },
            ),
            makeDataPart(
              {
                id: "call-2",
                name: "adk_request_confirmation",
                args: {
                  originalFunctionCall: { name: "tool_two", args: {} },
                  toolConfirmation: { hint: "Approve step two?" },
                },
              },
              { adk_type: "function_call" },
            ),
          ]);
        },
      });
      return handle.client;
    });
    vi.spyOn(router, "navigate").mockResolvedValue(true);

    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const composer = el.querySelector(
      'textarea[placeholder="Ask anything"]',
    ) as HTMLTextAreaElement;
    composer.value = "Run two tools";
    composer.dispatchEvent(new Event("input"));
    fixture.detectChanges();
    (
      el.querySelector('button[aria-label="Send"]') as HTMLButtonElement
    ).click();
    await flushMicrotasks();
    fixture.detectChanges();

    const approveBtns = [
      ...el.querySelectorAll("aqua-hitl-card button"),
    ].filter((b) => b.textContent?.trim() === "Approve") as HTMLButtonElement[];
    expect(approveBtns.length).toBe(2);

    // First click stages locally without sending yet.
    approveBtns[0].click();
    await flushMicrotasks();
    fixture.detectChanges();
    expect(handle.sendConfirmationsSpy).not.toHaveBeenCalled();

    // Second click sends both answers in one batched request.
    approveBtns[1].click();
    await flushMicrotasks();
    fixture.detectChanges();
    expect(handle.sendConfirmationsSpy).toHaveBeenCalledWith(
      [
        { callId: "call-1", confirmed: true, payload: null },
        { callId: "call-2", confirmed: true, payload: null },
      ],
      expect.any(Object),
    );
    expect(el.textContent).toContain("Batched 2 decisions.");
  });

  it("does not print a double-negative when record_root_cause succeeds with zero rejected edits", async () => {
    setupTestBed(async (opts) => {
      const handle = createMockClient(opts.contextId, {
        onSendStream: async function* () {
          yield statusEvent("task-rc-clean", TaskState.TASK_STATE_WORKING, [
            makeDataPart(
              {
                id: "rc-clean",
                name: RECORD_ROOT_CAUSE_TOOL,
                args: { insight_id: "ins-clean" },
              },
              { adk_type: "function_call" },
            ),
            makeDataPart(
              {
                id: "rc-clean",
                name: RECORD_ROOT_CAUSE_TOOL,
                response: {
                  recorded: true,
                  record: {
                    summary: "Missing timeout guard.",
                    edits: [],
                  },
                  rejected: [],
                },
              },
              { adk_type: "function_response" },
            ),
          ]);
          yield statusEvent("task-rc-clean", TaskState.TASK_STATE_COMPLETED);
        },
      });
      return handle.client;
    });
    vi.spyOn(router, "navigate").mockResolvedValue(true);

    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const composer = el.querySelector(
      'textarea[placeholder="Ask anything"]',
    ) as HTMLTextAreaElement;
    composer.value = "Record clean diagnosis";
    composer.dispatchEvent(new Event("input"));
    fixture.detectChanges();
    (
      el.querySelector('button[aria-label="Send"]') as HTMLButtonElement
    ).click();
    await flushMicrotasks();
    fixture.detectChanges();

    expect(el.textContent).toContain("Missing timeout guard.");
    expect(el.textContent).not.toContain("No edits could be saved");
    // A record that names no insight has the state and no link.
    const recordHead = el.querySelector(
      '[data-testid="root-cause-record"] .rc-head',
    );
    expect(recordHead?.textContent?.trim()).toBe("Diagnosis recorded");
    expect(recordHead?.querySelector("a")).toBeNull();
  });

  it("does not write Stopped into the newly opened chat when switching during a stream", async () => {
    rememberConversation("ctx-stream-b", "Chat B");
    rememberConversation("ctx-stream-a", "Chat A");

    setupTestBed(async (opts) => {
      const handle = createMockClient(opts.contextId, {
        onSendStream: async function* (_text, sendOpts) {
          yield artifactTextEvent("task-hang", "Partial from B…");
          await new Promise<void>((_resolve, reject) => {
            sendOpts?.signal?.addEventListener(
              "abort",
              () => reject(new DOMException("aborted", "AbortError")),
              { once: true },
            );
          });
        },
      });
      mockHandles.push(handle);
      return handle.client;
    });
    vi.spyOn(router, "navigate").mockResolvedValue(true);

    queryParamMap$.next(convertToParamMap({ id: "ctx-stream-b" }));
    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const composer = el.querySelector("textarea") as HTMLTextAreaElement;
    composer.value = "Trigger hanging stream";
    composer.dispatchEvent(new Event("input"));
    fixture.detectChanges();
    (
      el.querySelector('button[aria-label="Send"]') as HTMLButtonElement
    ).click();
    await flushMicrotasks();
    fixture.detectChanges();

    expect(fixture.componentInstance.busy()).toBe(true);

    // Switch to Chat A while Chat B is still streaming.
    queryParamMap$.next(convertToParamMap({ id: "ctx-stream-a" }));
    fixture.detectChanges();
    await flushMicrotasks(12);
    fixture.detectChanges();

    expect(fixture.componentInstance.activeContextId()).toBe("ctx-stream-a");
    expect(el.textContent).not.toContain("Stopped.");
    expect(
      fixture.componentInstance.messages().some((m) => m.role === "system"),
    ).toBe(false);
  });

  it("queues a message submitted while connecting from ?q= and flushes it once the initial turn finishes", async () => {
    let resolveClient!: (c: HorizonClient) => void;
    let builtHandle!: MockClientHandle;

    setupTestBed((opts) => {
      builtHandle = createMockClient(opts.contextId, {
        onSendStream: async function* (text) {
          yield artifactTextEvent(`task-${text}`, `Reply to: ${text}`);
          yield statusEvent(`task-${text}`, TaskState.TASK_STATE_COMPLETED);
        },
      });
      return new Promise<HorizonClient>((res) => {
        resolveClient = res;
      });
    });

    vi.spyOn(router, "navigate").mockImplementation(
      async (_commands, extras) => {
        const qp = extras?.queryParams as Record<string, string> | undefined;
        queryParamMap$.next(convertToParamMap(qp ?? {}));
        return true;
      },
    );

    queryParamMap$.next(convertToParamMap({ q: "Initial prompt via q" }));
    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const composer = el.querySelector("textarea") as HTMLTextAreaElement;
    expect(composer.disabled).toBe(false);

    // Submit a follow-up while the client is still connecting.
    composer.value = "Queued while connecting";
    composer.dispatchEvent(new Event("input"));
    fixture.detectChanges();
    (
      el.querySelector(
        'button[aria-label="Queue follow-up"]',
      ) as HTMLButtonElement
    ).click();
    fixture.detectChanges();

    expect(fixture.componentInstance.queue().length).toBe(1);
    expect(fixture.componentInstance.queue()[0]?.text).toBe(
      "Queued while connecting",
    );
    expect(composer.value).toBe("");

    // Resolve the client: initial prompt runs first, then queued follow-up flushes.
    resolveClient(builtHandle.client);
    await flushMicrotasks(16);
    fixture.detectChanges();
    await flushMicrotasks(16);
    fixture.detectChanges();

    expect(builtHandle.sendStreamSpy).toHaveBeenCalledTimes(2);
    expect(builtHandle.sendStreamSpy).toHaveBeenNthCalledWith(
      1,
      "Initial prompt via q",
      expect.any(Object),
    );
    expect(builtHandle.sendStreamSpy).toHaveBeenNthCalledWith(
      2,
      "Queued while connecting",
      expect.any(Object),
    );
    expect(el.textContent).toContain("Reply to: Initial prompt via q");
    expect(el.textContent).toContain("Reply to: Queued while connecting");
  });

  it("surfaces a clear size-limit error on HTTP 413 instead of an unexpected error", async () => {
    setupTestBed(async (opts) => {
      const handle = createMockClient(opts.contextId, {
        onSendStream: () =>
          ({
            [Symbol.asyncIterator]() {
              return this;
            },
            next: () =>
              Promise.reject(
                Object.assign(new Error("An unexpected error occurred."), {
                  name: "JsonRpcTransportError",
                  errorResponse: {
                    error: "Request body too large (limit is 35 MiB).",
                  },
                }),
              ),
            return: () => Promise.resolve({ done: true, value: undefined }),
            throw: (err: unknown) => Promise.reject(err),
          }) as AsyncGenerator<unknown, void, void>,
      });
      mockHandles.push(handle);
      return handle.client;
    });
    vi.spyOn(router, "navigate").mockResolvedValue(true);

    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const composer = el.querySelector("textarea") as HTMLTextAreaElement;
    composer.value = "Send big attachment";
    composer.dispatchEvent(new Event("input"));
    fixture.detectChanges();
    (
      el.querySelector('button[aria-label="Send"]') as HTMLButtonElement
    ).click();
    await flushMicrotasks();
    fixture.detectChanges();

    expect(el.textContent).toContain(
      "Couldn't send the message: it is over the size limit of 35 MB. Shorten it or remove a file, then send it again.",
    );
    expect(el.textContent).not.toContain("An unexpected error occurred");
    expect(
      fixture.componentInstance.messages().filter((m) => m.role === "assistant")
        .length,
    ).toBe(0);
  });

  it("says a failed reply as an alert line with the shared cause, never the text of the transport", async () => {
    const failWith = (error: unknown) =>
      setupTestBed(async (opts) => {
        const handle = createMockClient(opts.contextId, {
          onSendStream: () =>
            ({
              [Symbol.asyncIterator]() {
                return this;
              },
              next: () => Promise.reject(error),
              return: () => Promise.resolve({ done: true, value: undefined }),
              throw: (err: unknown) => Promise.reject(err),
            }) as AsyncGenerator<unknown, void, void>,
        });
        mockHandles.push(handle);
        return handle.client;
      });
    // A text of the transport says nothing to a reader.
    failWith(
      new Error(
        "HTTP error establishing stream for SendStreamingMessage: 504 . Response: upstream request timeout",
      ),
    );
    vi.spyOn(router, "navigate").mockResolvedValue(true);

    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const composer = el.querySelector("textarea") as HTMLTextAreaElement;
    composer.value = "Hello";
    composer.dispatchEvent(new Event("input"));
    fixture.detectChanges();
    (
      el.querySelector('button[aria-label="Send"]') as HTMLButtonElement
    ).click();
    await flushMicrotasks();
    fixture.detectChanges();

    const alert = el.querySelector(
      '.aqua-alert-line.aqua-alert-line-error[role="alert"]',
    );
    expect(alert?.textContent?.replace(/\s+/g, " ").trim()).toBe(
      "Couldn't get the reply: couldn't reach AQuA.",
    );
    expect(
      alert?.querySelector("mat-icon")?.getAttribute("data-mat-icon-name"),
    ).toBe("error");
    expect(el.textContent).not.toContain("504");
  });

  /** Sends "Hello" in a new chat whose reply is the given stream. */
  const sendWithReply = async (
    stream: () => AsyncGenerator<unknown, void, void>,
  ): Promise<{
    el: HTMLElement;
    announce: ReturnType<typeof vi.spyOn>;
    page: ChatPageComponent;
  }> => {
    setupTestBed(async (opts) => {
      const handle = createMockClient(opts.contextId, {
        onSendStream: stream,
      });
      mockHandles.push(handle);
      return handle.client;
    });
    vi.spyOn(router, "navigate").mockResolvedValue(true);
    const announce = vi.spyOn(TestBed.inject(LiveAnnouncer), "announce");
    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    const composer = el.querySelector("textarea") as HTMLTextAreaElement;
    composer.value = "Hello";
    composer.dispatchEvent(new Event("input"));
    fixture.detectChanges();
    (
      el.querySelector('button[aria-label="Send"]') as HTMLButtonElement
    ).click();
    await flushMicrotasks();
    fixture.detectChanges();
    return { el, announce, page: fixture.componentInstance };
  };
  const readAlertLines = (el: HTMLElement): string[] =>
    [...el.querySelectorAll(".aqua-alert-line-error")].map(
      (line) => line.textContent?.replace(/\s+/g, " ").trim() ?? "",
    );

  it("ends a reply whose task failed with the failure line under what the reply holds", async () => {
    // The error of the task is the failure line, not a part of the reply.
    const failed = await sendWithReply(async function* () {
      yield artifactTextEvent("task-1", "The agent hands off.");
      yield statusEvent("task-1", TaskState.TASK_STATE_FAILED, [
        makeTextPart("The model returned no candidates"),
      ]);
    });
    expect(readAlertLines(failed.el)).toEqual([
      "Couldn't get the reply: The model returned no candidates.",
    ]);
    const reply = failed.page.messages().find((m) => m.role === "assistant");
    expect(reply?.segments).toEqual([
      { kind: "text", text: "The agent hands off." },
    ]);
    expect(failed.announce).not.toHaveBeenCalledWith("AQuA finished replying");
  });

  it("leaves no reply block for a task that failed before any text and without a message", async () => {
    const empty = await sendWithReply(async function* () {
      yield statusEvent("task-1", TaskState.TASK_STATE_FAILED);
    });
    expect(readAlertLines(empty.el)).toEqual([
      "Couldn't get the reply: couldn't reach AQuA.",
    ]);
    expect(
      empty.page.messages().filter((m) => m.role === "assistant").length,
    ).toBe(0);
  });

  it("keeps a reply that was cut after its first text, with the failure line and without marking the message as not sent", async () => {
    const cut = await sendWithReply(async function* () {
      yield artifactTextEvent("task-1", "The agent hands off.");
      throw new TypeError("Failed to fetch");
    });
    expect(readAlertLines(cut.el)).toEqual([
      "Couldn't get the reply: couldn't reach AQuA.",
    ]);
    expect(cut.el.textContent).not.toContain("Not sent");
    expect(cut.page.sessionLost()).toBe(true);
    expect(cut.el.textContent).toContain("The agent hands off.");
  });

  it("closes the find bar without throwing and restores focus to the Find button", async () => {
    setupTestBed();
    vi.spyOn(router, "navigate").mockResolvedValue(true);

    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const composer = el.querySelector("textarea") as HTMLTextAreaElement;
    composer.value = "Find focus target";
    composer.dispatchEvent(new Event("input"));
    fixture.detectChanges();
    (
      el.querySelector('button[aria-label="Send"]') as HTMLButtonElement
    ).click();
    await flushMicrotasks();
    fixture.detectChanges();

    const findBtn = el.querySelector(
      'button[aria-label="Find in chat"]',
    ) as HTMLButtonElement;
    expect(findBtn).not.toBeNull();
    const focusSpy = vi.spyOn(findBtn, "focus");

    findBtn.click();
    fixture.detectChanges();
    expect(fixture.componentInstance.findOpen()).toBe(true);

    expect(() => {
      fixture.componentInstance.closeFind(true);
    }).not.toThrow();
    await flushMicrotasks();
    fixture.detectChanges();

    expect(fixture.componentInstance.findOpen()).toBe(false);
    expect(focusSpy).toHaveBeenCalled();
  });

  it("renders fenced code blocks in assistant answers with PrismJS highlighting and Copy action", async () => {
    setupTestBed(async (opts) => {
      const handle = createMockClient(opts.contextId, {
        onSendStream: async function* () {
          yield artifactTextEvent(
            "task-code",
            "Try this fix:\n\n```python\ndef check(x):\n    return x > 0\n```\n",
          );
          yield statusEvent("task-code", TaskState.TASK_STATE_COMPLETED);
        },
      });
      mockHandles.push(handle);
      return handle.client;
    });
    vi.spyOn(router, "navigate").mockResolvedValue(true);

    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const composer = el.querySelector("textarea") as HTMLTextAreaElement;
    composer.value = "Show a Python snippet";
    composer.dispatchEvent(new Event("input"));
    fixture.detectChanges();
    (
      el.querySelector('button[aria-label="Send"]') as HTMLButtonElement
    ).click();
    await flushMicrotasks();
    fixture.detectChanges();

    const codeBlock = el.querySelector("aqua-code") as HTMLElement;
    expect(codeBlock).not.toBeNull();
    expect(codeBlock.querySelectorAll(".token.keyword").length).toBeGreaterThan(
      0,
    );
    expect(
      codeBlock.querySelector('button[aria-label="Copy code"]'),
    ).not.toBeNull();
  });

  it("preserves attachments from queued follow-ups when Stop is clicked", async () => {
    setupTestBed(async (opts) => {
      const handle = createMockClient(opts.contextId, {
        onSendStream: async function* (_text, sendOpts) {
          yield artifactTextEvent("task-stop-att", "Working…");
          await new Promise<void>((_resolve, reject) => {
            sendOpts?.signal?.addEventListener(
              "abort",
              () => reject(new DOMException("aborted", "AbortError")),
              { once: true },
            );
          });
        },
      });
      mockHandles.push(handle);
      return handle.client;
    });
    vi.spyOn(router, "navigate").mockResolvedValue(true);

    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    fixture.detectChanges();

    const comp = fixture.componentInstance;
    const el = fixture.nativeElement as HTMLElement;
    const composer = el.querySelector("textarea") as HTMLTextAreaElement;
    composer.value = "First turn";
    composer.dispatchEvent(new Event("input"));
    fixture.detectChanges();
    (
      el.querySelector('button[aria-label="Send"]') as HTMLButtonElement
    ).click();
    await flushMicrotasks();
    fixture.detectChanges();

    // Stage an attachment and queue a follow-up while busy.
    comp.attachments.set([
      {
        id: "att-q-1",
        name: "trace.log",
        mimeType: "text/plain",
        file: new File(["trace"], "trace.log", { type: "text/plain" }),
        previewUrl: null,
      },
    ]);
    await comp.handleSend("Inspect attached trace", { clearDraft: true });
    fixture.detectChanges();

    expect(comp.queue().length).toBe(1);
    expect(comp.attachments().length).toBe(0);

    comp.handleStop();
    await flushMicrotasks();
    fixture.detectChanges();

    expect(comp.draft()).toBe("Inspect attached trace");
    expect(comp.attachments().map((a) => a.name)).toEqual(["trace.log"]);
  });

  it("opens a server-only chat when /api/chats answers after the page has read the stored chats", async () => {
    rememberConversation("ctx-local", "A chat this browser stored");
    let answerChats!: (response: Response) => void;
    vi.spyOn(globalThis, "fetch").mockImplementation(
      () =>
        new Promise<Response>((resolve) => {
          answerChats = resolve;
        }),
    );
    setupTestBed();
    queryParamMap$.next(convertToParamMap({ id: "ctx-server-only" }));

    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks(12);
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    expect(el.textContent).not.toContain("Chat not found");

    answerChats(
      new Response(
        JSON.stringify({
          contexts: [
            {
              context_id: "ctx-server-only",
              task_ids: [],
              updated_at: "2026-01-02T03:04:05Z",
              title: "A chat only the server stores",
              first_message: "A chat only the server stores",
            },
          ],
        }),
        { status: 200 },
      ),
    );
    await flushMicrotasks(12);
    fixture.detectChanges();

    expect(el.textContent).not.toContain("Chat not found");
    expect(el.querySelector(".chat-title")?.textContent).toContain(
      "A chat only the server stores",
    );
    expect(
      cache
        .getData<StoredContext[]>(["aqua", "chats"])
        ?.map((c) => c.context_id),
    ).toEqual(["ctx-server-only"]);
  });

  it("reads a chat deleted in this session as unknown while the server still lists it", async () => {
    vi.spyOn(globalThis, "fetch").mockImplementation(
      async () =>
        new Response(
          JSON.stringify({
            contexts: [
              {
                context_id: "ctx-deleted",
                task_ids: [],
                updated_at: "2026-01-02T03:04:05Z",
                title: "A chat the reader deleted",
              },
            ],
          }),
          { status: 200 },
        ),
    );
    setupTestBed();
    TestBed.inject(ChatContextsService).markDeleted("ctx-deleted");
    queryParamMap$.next(convertToParamMap({ id: "ctx-deleted" }));

    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks(12);
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector(".chat-title")?.textContent).toContain(
      "Chat not found",
    );
    expect(el.textContent).not.toContain("A chat the reader deleted");
  });

  it("reads the history of a chat the server lists when the turn has ended, not at the first event of the reply", async () => {
    const listedId = "ctx-listed";
    rememberConversation(listedId, "Prior prompt");
    let listedTaskIds: string[] = [];
    vi.spyOn(globalThis, "fetch").mockImplementation(
      async () =>
        new Response(
          JSON.stringify({
            contexts: [
              {
                context_id: listedId,
                task_ids: listedTaskIds,
                updated_at: "2026-01-02T03:04:05Z",
                title: "Prior prompt",
              },
            ],
          }),
          { status: 200 },
        ),
    );
    let endReply!: () => void;
    const replyEnd = new Promise<void>((resolve) => {
      endReply = resolve;
    });
    let handle!: MockClientHandle;
    setupTestBed(async (opts) => {
      handle = createMockClient(opts.contextId, {
        onSendStream: async function* () {
          yield artifactTextEvent("task-1", "The first words");
          await replyEnd;
          yield statusEvent("task-1", TaskState.TASK_STATE_COMPLETED);
        },
      });
      return handle.client;
    });
    vi.spyOn(router, "navigate").mockResolvedValue(true);
    queryParamMap$.next(convertToParamMap({ id: listedId }));

    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks(12);
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const composer = el.querySelector(
      'textarea[placeholder="Ask anything"]',
    ) as HTMLTextAreaElement;
    composer.value = "A follow-up";
    composer.dispatchEvent(new Event("input"));
    fixture.detectChanges();
    (
      el.querySelector('button[aria-label="Send"]') as HTMLButtonElement
    ).click();
    await flushMicrotasks(12);
    fixture.detectChanges();
    await flushMicrotasks(12);

    // The first event stored the task in this browser; the server entry
    // of the chat does not list it yet.
    expect(listConversations().find((c) => c.id === listedId)?.taskIds).toEqual(
      ["task-1"],
    );
    expect(el.textContent).toContain("The first words");
    expect(handle.getTaskSpy).not.toHaveBeenCalled();

    // The read of the chats after the turn lists the task.
    listedTaskIds = ["task-1"];
    endReply();
    await vi.waitFor(() => {
      fixture.detectChanges();
      expect(handle.getTaskSpy).toHaveBeenCalledWith(
        "task-1",
        expect.anything(),
      );
    });
  });

  it("reads the history again after a turn in a chat that /api/chats does not list, from the tasks this browser stored", async () => {
    const existingId = "ctx-not-listed";
    rememberConversation(existingId, "Prior prompt");
    setupTestBed();
    vi.spyOn(router, "navigate").mockResolvedValue(true);
    queryParamMap$.next(convertToParamMap({ id: existingId }));

    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    fixture.detectChanges();
    // The chat has no task yet: nothing to read.
    expect(mockHandles[0]?.getTaskSpy).not.toHaveBeenCalled();

    const el = fixture.nativeElement as HTMLElement;
    const composer = el.querySelector(
      'textarea[placeholder="Ask anything"]',
    ) as HTMLTextAreaElement;
    composer.value = "A follow-up";
    composer.dispatchEvent(new Event("input"));
    fixture.detectChanges();
    (
      el.querySelector('button[aria-label="Send"]') as HTMLButtonElement
    ).click();
    await flushMicrotasks(12);
    fixture.detectChanges();
    await flushMicrotasks(12);

    // The task of the turn is stored in this browser only; the page reads
    // it from the agent as it reads a task the server lists.
    expect(mockHandles[0]?.getTaskSpy).toHaveBeenCalledWith(
      "task-1",
      expect.anything(),
    );
    expect(el.textContent).toContain("Echo: A follow-up");
  });

  it("shows a clear Chat not found state for an unknown ?id=", async () => {
    setupTestBed();
    queryParamMap$.next(convertToParamMap({ id: "does-not-exist-123" }));

    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks(12);
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    expect(el.textContent).toContain("Chat not found");
    expect(el.textContent).toContain("Start a new chat");
    expect(el.querySelector('button[aria-label="Rename chat"]')).toBeNull();
    expect(el.querySelector('button[aria-label="Delete chat"]')).toBeNull();
  });

  it("sends the ?q= prompt after a reconnect when the first connection failed", async () => {
    let attempts = 0;
    let handle!: MockClientHandle;
    setupTestBed(async (opts) => {
      attempts += 1;
      if (attempts === 1) throw new TypeError("Failed to fetch");
      handle = createMockClient(opts.contextId);
      return handle.client;
    });
    vi.spyOn(router, "navigate").mockResolvedValue(true);

    queryParamMap$.next(convertToParamMap({ q: "Prompt that waits" }));
    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    fixture.detectChanges();
    expect(fixture.componentInstance.sessionLost()).toBe(true);

    fixture.componentInstance.reconnect();
    await flushMicrotasks(16);
    fixture.detectChanges();

    expect(handle.sendStreamSpy).toHaveBeenCalledTimes(1);
    expect(handle.sendStreamSpy.mock.calls[0]?.[0]).toBe("Prompt that waits");
    expect(fixture.componentInstance.turnActive()).toBe(false);
  });

  it("settles the followed reply and says Stopped. when Stop ends it", async () => {
    const followedId = "ctx-followed-1";
    rememberConversation(followedId, "Followed prompt");
    rememberTask(followedId, "task-followed");

    let rejectNext!: (err: unknown) => void;
    let handle!: MockClientHandle;
    setupTestBed(async (opts) => {
      handle = createMockClient(opts.contextId, {
        onGetTask: async (taskId: string) =>
          ({
            id: taskId,
            contextId: followedId,
            status: { state: TaskState.TASK_STATE_WORKING },
            history: [
              {
                messageId: "u-followed",
                role: Role.ROLE_USER,
                parts: [makeTextPart("Followed prompt")],
              },
            ],
            artifacts: [],
          }) as unknown as Task,
        onResubscribeTask: () =>
          ({
            [Symbol.asyncIterator]() {
              return this;
            },
            next: () =>
              new Promise((_resolve, reject) => {
                rejectNext = reject;
              }),
            return: () => Promise.resolve({ done: true, value: undefined }),
            throw: (err: unknown) => Promise.reject(err),
          }) as AsyncGenerator<unknown, void, void>,
      });
      return handle.client;
    });

    queryParamMap$.next(convertToParamMap({ id: followedId }));
    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks(16);
    fixture.detectChanges();
    const page = fixture.componentInstance;
    expect(page.activeResubscribeTaskId()).toBe("task-followed");

    page.handleStop();
    rejectNext(new DOMException("Aborted", "AbortError"));
    await flushMicrotasks(16);
    fixture.detectChanges();

    expect(handle.cancelTaskSpy).toHaveBeenCalledWith("task-followed");
    expect(page.messages().some((m) => m.pending)).toBe(false);
    expect(page.messages().some((m) => m.id === "live:task-followed")).toBe(
      false,
    );
    expect((fixture.nativeElement as HTMLElement).textContent).toContain(
      "Stopped.",
    );
    expect(handle.resubscribeTaskSpy).toHaveBeenCalledTimes(1);
  });

  it("queues a second send that comes while the attachments of the first are read", async () => {
    setupTestBed();
    vi.spyOn(router, "navigate").mockResolvedValue(true);
    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    fixture.detectChanges();
    const page = fixture.componentInstance;
    const file = new File(["notes"], "notes.txt", { type: "text/plain" });
    page.attachments.set([
      {
        id: "a1",
        name: "notes.txt",
        mimeType: "text/plain",
        file,
        previewUrl: null,
      },
    ]);

    void page.handleSend("First with a file");
    void page.handleSend("Second during the read");

    expect(page.queue().map((q) => q.text)).toEqual(["Second during the read"]);
  });

  /** Holds every read of an attachment until `finish` is called. */
  const holdAttachmentReads = (): { finish: () => void } => {
    const readers: FileReader[] = [];
    vi.spyOn(FileReader.prototype, "readAsDataURL").mockImplementation(
      function (this: FileReader) {
        readers.push(this);
      },
    );
    return {
      finish: () => {
        for (const reader of readers) {
          Object.defineProperty(reader, "result", {
            value: "data:text/plain;base64,bm90ZXM=",
          });
          reader.onload?.(
            new ProgressEvent("load") as ProgressEvent<FileReader>,
          );
        }
      },
    };
  };

  /** Starts a send with one attachment whose read is held. */
  const sendWithHeldAttachment = async (): Promise<{
    page: ChatPageComponent;
    finish: () => void;
  }> => {
    setupTestBed();
    vi.spyOn(router, "navigate").mockResolvedValue(true);
    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    fixture.detectChanges();
    const page = fixture.componentInstance;
    const reads = holdAttachmentReads();
    page.attachments.set([
      {
        id: "a1",
        name: "notes.txt",
        mimeType: "text/plain",
        file: new File(["notes"], "notes.txt", { type: "text/plain" }),
        previewUrl: null,
      },
    ]);
    void page.handleSend("First with a file");
    await flushMicrotasks();
    expect(page.busy()).toBe(true);
    return { page, finish: reads.finish };
  };

  /** Expects the held send back in the composer, and no chat for it. */
  const expectSendGivenBack = (page: ChatPageComponent): void => {
    expect(page.messages()).toEqual([]);
    expect(page.draft()).toBe("First with a file");
    expect(page.attachments().map((a) => a.id)).toEqual(["a1"]);
    expect(listConversations()).toEqual([]);
    expect(page.routeContextId()).toBeNull();
    expect(router.navigate).not.toHaveBeenCalled();
  };

  it("gives the message back and is not busy after a reconnect that comes while the attachments are read", async () => {
    const { page, finish } = await sendWithHeldAttachment();

    page.reconnect();
    await flushMicrotasks(16);
    expect(mockHandles.length).toBe(2);
    finish();
    await flushMicrotasks(16);

    expect(page.busy()).toBe(false);
    expect(page.turnActive()).toBe(false);
    expect(mockHandles[0]?.sendStreamSpy).not.toHaveBeenCalled();
    expect(mockHandles[1]?.sendStreamSpy).not.toHaveBeenCalled();
    expectSendGivenBack(page);

    // The chat takes the next message.
    page.attachments.set([]);
    await page.handleSend("After the reconnect");
    expect(mockHandles[1]?.sendStreamSpy).toHaveBeenCalledTimes(1);
    expect(page.busy()).toBe(false);
  });

  it("sends nothing and gives the message back when Stop comes while the attachments are read", async () => {
    const { page, finish } = await sendWithHeldAttachment();

    page.handleStop();
    finish();
    await flushMicrotasks(16);

    expect(mockHandles[0]?.sendStreamSpy).not.toHaveBeenCalled();
    expect(page.busy()).toBe(false);
    expect(page.turnActive()).toBe(false);
    expectSendGivenBack(page);
  });

  it("does not follow a stopped task again when the chat is read before the followed stream has ended", async () => {
    const followedId = "ctx-followed-2";
    rememberConversation(followedId, "Followed prompt");
    rememberTask(followedId, "task-followed");

    let rejectNext!: (err: unknown) => void;
    let handle!: MockClientHandle;
    setupTestBed(async (opts) => {
      handle = createMockClient(opts.contextId, {
        onGetTask: async (taskId: string) =>
          ({
            id: taskId,
            contextId: followedId,
            status: { state: TaskState.TASK_STATE_WORKING },
            history: [
              {
                messageId: "u-followed",
                role: Role.ROLE_USER,
                parts: [makeTextPart("Followed prompt")],
              },
            ],
            artifacts: [],
          }) as unknown as Task,
        onResubscribeTask: () =>
          ({
            [Symbol.asyncIterator]() {
              return this;
            },
            next: () =>
              new Promise((_resolve, reject) => {
                rejectNext = reject;
              }),
            return: () => Promise.resolve({ done: true, value: undefined }),
            throw: (err: unknown) => Promise.reject(err),
          }) as AsyncGenerator<unknown, void, void>,
      });
      return handle.client;
    });

    queryParamMap$.next(convertToParamMap({ id: followedId }));
    const fixture = TestBed.createComponent(ChatPageComponent);
    fixture.detectChanges();
    await flushMicrotasks(16);
    fixture.detectChanges();
    const page = fixture.componentInstance;
    expect(page.activeResubscribeTaskId()).toBe("task-followed");
    const readsBefore = handle.getTaskSpy.mock.calls.length;

    // The server has not canceled the task yet: the read of the chat
    // still says that it works.
    page.handleStop();
    page.retryHistory();
    await flushMicrotasks(16);

    expect(handle.getTaskSpy.mock.calls.length).toBeGreaterThan(readsBefore);
    expect(handle.resubscribeTaskSpy).toHaveBeenCalledTimes(1);
    // The chat is free at once, also when the stopped stream has not ended:
    // no reply waits, and the line "Stopped." stands.
    const countStoppedLines = () =>
      page
        .messages()
        .filter((m) =>
          m.segments.some((s) => s.kind === "text" && s.text === "Stopped."),
        ).length;
    expect(page.activeResubscribeTaskId()).toBeNull();
    expect(page.turnActive()).toBe(false);
    expect(page.messages().some((m) => m.pending)).toBe(false);
    expect(countStoppedLines()).toBe(1);

    rejectNext(new DOMException("Aborted", "AbortError"));
    await flushMicrotasks(16);
    fixture.detectChanges();

    expect(handle.resubscribeTaskSpy).toHaveBeenCalledTimes(1);
    expect(page.activeResubscribeTaskId()).toBeNull();
    expect(page.turnActive()).toBe(false);
    expect(page.messages().some((m) => m.pending)).toBe(false);
    expect(countStoppedLines()).toBe(1);
  });

  /**
   * Builds a reply of one event whose stream stays open after the event
   * until `close` is called, as a stream whose connection closes late, or
   * until `fail` is called, as a stream whose close ends with an error.
   */
  const buildLateClosingReply = (
    event: unknown,
  ): {
    stream: () => AsyncGenerator<unknown, void, void>;
    close: () => void;
    fail: (err: unknown) => void;
  } => {
    let close!: () => void;
    let fail!: (err: unknown) => void;
    const closed = new Promise<void>((resolve, reject) => {
      close = resolve;
      fail = reject;
    });
    let sent = false;
    return {
      close: () => close(),
      fail: (err) => fail(err),
      stream: () =>
        ({
          [Symbol.asyncIterator]() {
            return this;
          },
          next: () => {
            if (sent) return Promise.resolve({ done: true, value: undefined });
            sent = true;
            return Promise.resolve({ done: false, value: event });
          },
          return: () => closed.then(() => ({ done: true, value: undefined })),
          throw: (err: unknown) => Promise.reject(err),
        }) as AsyncGenerator<unknown, void, void>,
    };
  };

  it("does not say Stopped. under a reply that ended before Stop was pressed", async () => {
    const reply = buildLateClosingReply(
      statusEvent("task-1", TaskState.TASK_STATE_COMPLETED, [
        makeTextPart("The whole answer."),
      ]),
    );
    const sent = await sendWithReply(reply.stream);
    expect(sent.page.busy()).toBe(true);

    sent.page.handleStop();
    reply.close();
    await flushMicrotasks(16);

    expect(sent.page.busy()).toBe(false);
    const texts = sent.page
      .messages()
      .flatMap((m) => m.segments)
      .flatMap((s) => (s.kind === "text" ? [s.text] : []));
    expect(texts).toContain("The whole answer.");
    expect(texts).not.toContain("Stopped.");
    expect(sent.announce).toHaveBeenCalledWith("AQuA finished replying");
  });

  it("does not say Stopped. under a reply that already has its failure line", async () => {
    const reply = buildLateClosingReply(
      statusEvent("task-1", TaskState.TASK_STATE_FAILED, [
        makeTextPart("The model returned no candidates"),
      ]),
    );
    const sent = await sendWithReply(reply.stream);

    sent.page.handleStop();
    reply.close();
    await flushMicrotasks(16);

    expect(sent.page.busy()).toBe(false);
    const texts = sent.page
      .messages()
      .flatMap((m) => m.segments)
      .flatMap((s) => (s.kind === "text" ? [s.text] : []));
    expect(texts).toEqual([
      "Hello",
      "Couldn't get the reply: The model returned no candidates.",
    ]);
  });

  it("keeps a reply that ended as finished when the close of its stream fails", async () => {
    const reply = buildLateClosingReply(
      statusEvent("task-1", TaskState.TASK_STATE_COMPLETED, [
        makeTextPart("The whole answer."),
      ]),
    );
    const sent = await sendWithReply(reply.stream);

    reply.fail(new TypeError("Failed to fetch"));
    await flushMicrotasks(16);

    expect(sent.page.busy()).toBe(false);
    expect(sent.page.sessionLost()).toBe(false);
    const texts = sent.page
      .messages()
      .flatMap((m) => m.segments)
      .flatMap((s) => (s.kind === "text" ? [s.text] : []));
    expect(texts).toEqual(["Hello", "The whole answer."]);
    expect(sent.announce).toHaveBeenCalledWith("AQuA finished replying");
  });

  it("adds no second failure line when the close of a failed reply fails", async () => {
    const reply = buildLateClosingReply(
      statusEvent("task-1", TaskState.TASK_STATE_FAILED, [
        makeTextPart("The model returned no candidates"),
      ]),
    );
    const sent = await sendWithReply(reply.stream);

    reply.fail(new Error("The connection was reset"));
    await flushMicrotasks(16);

    expect(sent.page.busy()).toBe(false);
    expect(sent.page.sessionLost()).toBe(false);
    const texts = sent.page
      .messages()
      .flatMap((m) => m.segments)
      .flatMap((s) => (s.kind === "text" ? [s.text] : []));
    expect(texts).toEqual([
      "Hello",
      "Couldn't get the reply: The model returned no candidates.",
    ]);
    expect(sent.announce).not.toHaveBeenCalledWith("AQuA finished replying");
  });
});
