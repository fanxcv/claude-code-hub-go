import { renderToStaticMarkup } from "react-dom/server";
import type { ComponentProps, ReactNode } from "react";
import { createRoot } from "react-dom/client";
import { act } from "react";
import { describe, expect, test, vi } from "vitest";

import type { UsageLogRow } from "@/types/usage-logs";
import type { RoutingTraceV1 } from "@/types/routing-trace";

let mockLogs: UsageLogRow[] = [];
let mockSourceSessionIdsByIdentity: Record<string, string[]> = {};
let mockIsLoading = false;
let mockIsError = false;
let mockError: unknown = null;
let mockHasNextPage = false;
let mockIsFetchingNextPage = false;
const useInfiniteQuerySpy = vi.hoisted(() => vi.fn());
const virtualizerMock = vi.hoisted(() => ({
  estimateSize: null as ((index: number) => number) | null,
  measureElement: vi.fn(),
}));

vi.mock("next-intl", () => ({
  useTranslations: () => (key: string, values?: Record<string, string>) =>
    key === "logs.billingDetails.unitPricePer1M" && values?.price ? `@ ${values.price} / 1M` : key,
}));

vi.mock("@tanstack/react-query", () => ({
  useInfiniteQuery: (options: unknown) => {
    useInfiniteQuerySpy(options);
    return {
      data: {
        pages: [
          {
            logs: mockLogs,
            sourceSessionIdsByIdentity: mockSourceSessionIdsByIdentity,
            nextCursor: null,
            hasMore: false,
          },
        ],
      },
      fetchNextPage: vi.fn(),
      hasNextPage: mockHasNextPage,
      isFetchingNextPage: mockIsFetchingNextPage,
      isLoading: mockIsLoading,
      isError: mockIsError,
      error: mockError,
    };
  },
}));

vi.mock("@tanstack/react-virtual", () => ({
  useVirtualizer: (options?: { estimateSize?: (index: number) => number }) => {
    virtualizerMock.estimateSize = options?.estimateSize ?? null;
    return {
      measureElement: virtualizerMock.measureElement,
      getTotalSize: () => mockLogs.length * 52,
      getVirtualItems: () => [
        ...mockLogs.map((_, index) => ({
          index,
          start: index * 52,
          size: 52,
        })),
        ...(mockHasNextPage
          ? [
              {
                index: mockLogs.length,
                start: mockLogs.length * 52,
                size: 52,
              },
            ]
          : []),
      ],
    };
  },
}));

let mockIsProviderFinalized = true;
// 只替换需要被测试控制的那几个；shouldShowCostBadgeInCell 等纯函数保持真实现
// （它已并入本模块，用真实现才与生产一致）。
vi.mock("@/lib/utils/provider-chain-formatter", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/lib/utils/provider-chain-formatter")>();
  return {
    ...actual,
    formatProviderSummary: () => "provider summary",
    getFinalProviderName: () => "mock-provider",
    getRetryCount: () => 0,
    isHedgeRace: () => false,
    isActualRequest: () => true,
    isProviderFinalized: () => mockIsProviderFinalized,
  };
});

vi.mock("@/actions/usage-logs", () => ({
  getUsageLogsBatch: vi.fn(),
}));

vi.mock("@/lib/utils/clipboard", () => ({
  copyTextToClipboard: vi.fn(async () => true),
}));

vi.mock("@/components/ui/tooltip", () => ({
  TooltipProvider: ({ children }: { children?: ReactNode }) => <div>{children}</div>,
  Tooltip: ({ children }: { children?: ReactNode }) => <div>{children}</div>,
  TooltipTrigger: ({ children }: { children?: ReactNode }) => <div>{children}</div>,
  TooltipContent: ({ children, className }: ComponentProps<"div">) => (
    <div data-slot="tooltip-content" className={className}>
      {children}
    </div>
  ),
}));

vi.mock("@/components/ui/button", () => ({
  Button: ({ children, className, ...props }: ComponentProps<"button">) => (
    <button className={className} {...props}>
      {children}
    </button>
  ),
}));

vi.mock("@/components/ui/badge", () => ({
  Badge: ({ children, className }: React.ComponentProps<"span">) => (
    <span className={className}>{children}</span>
  ),
}));

vi.mock("@/components/ui/relative-time", () => ({
  RelativeTime: ({ fallback }: { fallback: string }) => <span>{fallback}</span>,
}));

vi.mock("./model-display-with-redirect", () => ({
  ModelDisplayWithRedirect: ({ currentModel }: { currentModel: string | null }) => (
    <span>{currentModel ?? "-"}</span>
  ),
}));

const dialogProps = vi.hoisted(() => ({ latest: null as Record<string, unknown> | null }));

vi.mock("./error-details-dialog", () => ({
  ErrorDetailsDialog: (props: Record<string, unknown>) => {
    dialogProps.latest = props;
    return (
      <div
        data-slot="error-details-dialog"
        data-replay={String(props.isReplay ?? false)}
        data-replay-source-request-id={
          props.isReplay ? String(props.replaySourceRequestId ?? "") : undefined
        }
      >
        <button
          type="button"
          data-slot="open-details"
          onClick={() => (props.onOpenChange as ((open: boolean) => void) | undefined)?.(true)}
        />
        <button
          type="button"
          data-slot="close-details"
          onClick={() => (props.onOpenChange as ((open: boolean) => void) | undefined)?.(false)}
        />
      </div>
    );
  },
}));

import { VirtualizedLogsTable } from "./virtualized-logs-table";

function makeLog(overrides: Partial<UsageLogRow>): UsageLogRow {
  return {
    id: 1,
    createdAt: new Date(),
    sessionId: null,
    sourceSessionId: null,
    sessionIdentityKind: null,
    requestSequence: null,
    userName: "u",
    keyName: "k",
    providerName: "p",
    model: "m",
    originalModel: null,
    actualResponseModel: null,
    endpoint: "/v1/messages",
    statusCode: 200,
    inputTokens: 1,
    outputTokens: 1,
    cacheCreationInputTokens: 0,
    cacheReadInputTokens: 0,
    cacheCreation5mInputTokens: 0,
    cacheCreation1hInputTokens: 0,
    cacheTtlApplied: null,
    theoreticalCacheTokens: null,
    cacheScoreEligible: null,
    cacheScoreExcludedReason: null,
    cacheInputTotal: 1,
    actualCacheRate: 0,
    theoreticalCacheRate: null,
    requestCacheCoefficientBp: null,
    requestCacheMetricAvailability: "not_recorded",
    totalTokens: 2,
    costUsd: "0.01",
    costMultiplier: null,
    groupCostMultiplier: null,
    costBreakdown: null,
    hedgeLosers: null,
    durationMs: 100,
    ttftMs: 50,
    firstByteMs: 50,
    errorMessage: null,
    providerChain: null,
    blockedBy: null,
    blockedReason: null,
    isReplay: false,
    replaySourceRequestId: null,
    userAgent: null,
    clientIp: null,
    messagesCount: null,
    context1mApplied: null,
    swapCacheTtlApplied: null,
    specialSettings: null,
    ...overrides,
  };
}

const discoveryTrace: RoutingTraceV1 = {
  version: 1,
  mode: "discovery",
  startedAt: 1,
  updatedAt: 2,
  discoveryEnabled: true,
  eligible: true,
  events: [],
};

function renderTableWithLog(overrides: Partial<UsageLogRow>) {
  mockIsLoading = false;
  mockIsError = false;
  mockError = null;
  mockHasNextPage = false;
  mockIsFetchingNextPage = false;
  mockLogs = [makeLog({ id: 1, ...overrides })];
  mockSourceSessionIdsByIdentity = {};

  return renderToStaticMarkup(<VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} />);
}

test("shows the client session ID and canonical prefix identity in the virtualized tooltip", () => {
  renderTableWithLog({
    sessionId: "pfx:scope:fingerprint",
    sourceSessionId: "client-session-id",
  });
  mockSourceSessionIdsByIdentity = {
    "pfx:scope:fingerprint": ["client-session-id", "client-session-id-2"],
  };
  const html = renderToStaticMarkup(
    <VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} />
  );

  expect(html).toContain("client-session-id");
  expect(html).toContain("client-session-id-2");
  expect(html).toContain("pfx:scope:fingerprint");
});

test("does not duplicate the canonical identity when it is the source fallback", () => {
  const html = renderTableWithLog({
    sessionId: "same-session-id",
    sourceSessionId: "same-session-id",
  });
  const container = document.createElement("div");
  container.innerHTML = html;
  const tooltip = [...container.querySelectorAll('[data-slot="tooltip-content"]')].find((node) =>
    node.textContent?.includes("same-session-id")
  );

  expect(
    [...(tooltip?.querySelectorAll("span") ?? [])].filter(
      (node) => node.textContent === "same-session-id"
    )
  ).toHaveLength(1);
});

function renderCostTooltipWithLog(overrides: Partial<UsageLogRow>) {
  const html = renderTableWithLog(overrides);
  const container = document.createElement("div");
  container.innerHTML = html;

  const tooltip = [...container.querySelectorAll('[data-slot="tooltip-content"]')].find((node) =>
    node.textContent?.includes("logs.details.billingDetails.title")
  );

  if (!(tooltip instanceof HTMLDivElement)) {
    throw new Error("Cost tooltip content not found");
  }

  return tooltip;
}

function renderPerformanceWithLog(overrides: Partial<UsageLogRow>) {
  const html = renderTableWithLog(overrides);
  const container = document.createElement("div");
  container.innerHTML = html;

  const tooltip = [...container.querySelectorAll('[data-slot="tooltip-content"]')].find((node) =>
    node.textContent?.includes("logs.details.performance.duration")
  );

  if (!(tooltip instanceof HTMLDivElement) || !(tooltip.parentElement instanceof HTMLDivElement)) {
    throw new Error("Performance tooltip content not found");
  }

  const trigger = tooltip.parentElement.firstElementChild;
  if (!(trigger instanceof HTMLDivElement)) {
    throw new Error("Performance tooltip trigger not found");
  }

  return { tooltip, trigger };
}

describe("virtualized-logs-table thinking effort", () => {
  test("forwards Replay provenance to the details dialog", () => {
    const html = renderTableWithLog({ isReplay: true, replaySourceRequestId: 7 });

    expect(dialogProps.latest).toEqual(
      expect.objectContaining({ isReplay: true, replaySourceRequestId: 7 })
    );
    expect(html).toContain('data-replay-source-request-id="7"');
  });

  test("在计费模型右侧显示思考强度列", () => {
    const html = renderTableWithLog({
      model: "gpt-5.4",
      specialSettings: [
        {
          type: "codex_reasoning_effort",
          scope: "request",
          hit: true,
          effort: "low",
        },
        {
          type: "provider_parameter_override",
          scope: "provider",
          providerId: 1,
          providerName: "Codex",
          providerType: "codex",
          hit: true,
          changed: true,
          changes: [{ path: "reasoning.effort", before: "low", after: "max", changed: true }],
        },
      ],
    });
    const container = document.createElement("div");
    container.innerHTML = html;

    const headerText = container.querySelector(".sticky")?.textContent ?? "";
    const modelIndex = headerText.indexOf("logs.columns.model");
    const effortIndex = headerText.indexOf("logs.columns.reasoningEffort");
    const tokensIndex = headerText.indexOf("logs.columns.tokens");
    expect(modelIndex).toBeGreaterThanOrEqual(0);
    expect(effortIndex).toBeGreaterThan(modelIndex);
    expect(tokensIndex).toBeGreaterThan(effortIndex);

    const effortDisplay = container.querySelector('[data-slot="thinking-effort"]');
    expect(effortDisplay?.textContent).toContain("low");
    expect(effortDisplay?.textContent).toContain("max");
    expect(effortDisplay?.closest(".overflow-visible")).not.toBeNull();
  });

  test("显示 Anthropic 请求的思考强度", () => {
    const html = renderTableWithLog({
      model: "claude-opus-4-5",
      specialSettings: [
        {
          type: "anthropic_effort",
          scope: "request",
          hit: true,
          effort: "medium",
        },
      ],
    });
    const container = document.createElement("div");
    container.innerHTML = html;

    const effortDisplay = container.querySelector('[data-slot="thinking-effort"]');
    expect(effortDisplay?.textContent).toContain("medium");
  });

  test("hides reasoning effort column when hiddenColumns includes reasoningEffort", () => {
    mockIsLoading = false;
    mockIsError = false;
    mockError = null;
    mockHasNextPage = false;
    mockIsFetchingNextPage = false;

    mockLogs = [
      makeLog({
        id: 1,
        specialSettings: [
          { type: "codex_reasoning_effort", scope: "request", hit: true, effort: "high" },
        ],
      }),
    ];

    const htmlHidden = renderToStaticMarkup(
      <VirtualizedLogsTable
        filters={{}}
        autoRefreshEnabled={false}
        hiddenColumns={["reasoningEffort"]}
      />
    );
    expect(htmlHidden).not.toContain("logs.columns.reasoningEffort");
    expect(htmlHidden).not.toContain('data-slot="thinking-effort"');
  });
});

describe("virtualized-logs-table protocol conversion", () => {
  function renderWithSettings(
    specialSettings: UsageLogRow["specialSettings"],
    hiddenColumns?: ComponentProps<typeof VirtualizedLogsTable>["hiddenColumns"],
    filters: ComponentProps<typeof VirtualizedLogsTable>["filters"] = {}
  ): string {
    mockIsLoading = false;
    mockIsError = false;
    mockError = null;
    mockHasNextPage = false;
    mockIsFetchingNextPage = false;
    mockLogs = [makeLog({ id: 1, specialSettings })];

    return renderToStaticMarkup(
      <VirtualizedLogsTable
        filters={filters}
        autoRefreshEnabled={false}
        hiddenColumns={hiddenColumns}
      />
    );
  }

  const CONVERTED: NonNullable<UsageLogRow["specialSettings"]> = [
    {
      type: "protocol_conversion",
      scope: "request",
      hit: true,
      clientProtocol: "openai-responses",
      targetProtocol: "openai-chat",
    },
  ];

  test("renders converted badge with the actual protocol pair", () => {
    const html = renderWithSettings(CONVERTED);

    expect(html).toContain("logs.columns.protocolConversion");
    expect(html).toContain('data-slot="protocol-conversion"');
    expect(html).toContain("badge");
    expect(html).toContain("openai-responses");
    expect(html).toContain("openai-chat");
  });

  test("does not render the badge when there is no record", () => {
    const html = renderWithSettings(null);

    expect(html).toContain("logs.columns.protocolConversion");
    expect(html).not.toContain('data-slot="protocol-conversion"');
  });

  test("hides protocol conversion column when hiddenColumns includes protocolConversion", () => {
    const html = renderWithSettings(CONVERTED, ["protocolConversion"]);

    expect(html).not.toContain("logs.columns.protocolConversion");
    expect(html).not.toContain('data-slot="protocol-conversion"');
  });

  // cache_control/dropped 归降级档（改写档为 0），store/dropped 归信息档。
  const DEGRADE_ONLY: NonNullable<UsageLogRow["specialSettings"]> = [
    {
      type: "protocol_conversion_loss",
      scope: "request",
      hit: true,
      clientProtocol: "anthropic-messages",
      targetProtocol: "openai-chat",
      total: 2,
      groups: [{ capability: "cache_control", action: "dropped", count: 2 }],
    },
  ];
  const INFO_ONLY: NonNullable<UsageLogRow["specialSettings"]> = [
    {
      type: "protocol_conversion_loss",
      scope: "request",
      hit: true,
      clientProtocol: "anthropic-messages",
      targetProtocol: "openai-chat",
      total: 1,
      groups: [{ capability: "store", action: "dropped", count: 1 }],
    },
  ];

  test("默认列表不给行加档位提示（筛选未开时与改动前一致）", () => {
    const html = renderWithSettings([...CONVERTED, ...DEGRADE_ONLY]);

    expect(html).toContain('data-slot="protocol-conversion"');
    expect(html).not.toContain('data-slot="protocol-conversion-tier-only"');
  });

  test("筛「有转换损失」：改写档为 0 的行在已转换徽章下说明命中原因", () => {
    const html = renderWithSettings([...CONVERTED, ...DEGRADE_ONLY], undefined, {
      conversionFilter: "loss",
    });

    expect(html).toContain('data-slot="protocol-conversion-tier-only"');
    expect(html).toContain("lossTierOnly.degrade");
    expect(html).toContain("lossDirectionShort.request");
    // 不补「内容改写 0 项」计数徽章：命中原因是档位，不是数量。
    expect(html).not.toContain('data-slot="protocol-conversion-loss"');
  });

  test("筛「有转换损失」：全信息档的行报「仅信息」", () => {
    const html = renderWithSettings([...CONVERTED, ...INFO_ONLY], undefined, {
      conversionFilter: "loss",
    });

    expect(html).toContain("lossTierOnly.info");
    expect(html).not.toContain("lossTierOnly.degrade");
  });

  test("筛「有转换损失」：改写档损失仍只画原改写徽章", () => {
    const withRewrite: NonNullable<UsageLogRow["specialSettings"]> = [
      {
        type: "protocol_conversion_loss",
        scope: "request",
        hit: true,
        clientProtocol: "anthropic-messages",
        targetProtocol: "openai-chat",
        total: 3,
        groups: [
          { capability: "tool_call.id.rewritten", action: "rewritten", count: 1 },
          { capability: "cache_control", action: "dropped", count: 2 },
        ],
      },
    ];
    const html = renderWithSettings([...CONVERTED, ...withRewrite], undefined, {
      conversionFilter: "loss",
    });

    expect(html).toContain('data-slot="protocol-conversion-loss"');
    expect(html).not.toContain('data-slot="protocol-conversion-tier-only"');
  });

  test("协议转换列宽在表头与行上随「有转换损失」筛选同步切换", () => {
    const cases: Array<{
      filters: ComponentProps<typeof VirtualizedLogsTable>["filters"];
      expected: "min-w-[96px]" | "min-w-[64px]";
      unexpected: "min-w-[96px]" | "min-w-[64px]";
    }> = [
      { filters: {}, expected: "min-w-[64px]", unexpected: "min-w-[96px]" },
      {
        filters: { conversionFilter: "failed" },
        expected: "min-w-[64px]",
        unexpected: "min-w-[96px]",
      },
      {
        filters: { conversionFilter: "loss" },
        expected: "min-w-[96px]",
        unexpected: "min-w-[64px]",
      },
    ];

    for (const { filters, expected, unexpected } of cases) {
      const html = renderWithSettings([...CONVERTED, ...DEGRADE_ONLY], undefined, filters);
      const container = document.createElement("div");
      container.innerHTML = html;
      const header = container.querySelector('[data-slot="protocol-conversion-header"]');
      const cell = container.querySelector('[data-slot="protocol-conversion-cell"]');

      expect(header, "协议转换列表头").not.toBeNull();
      expect(cell, "协议转换列行").not.toBeNull();
      expect(header?.className).toContain(expected);
      expect(header?.className).not.toContain(unexpected);
      expect(cell?.className).toContain(expected);
      expect(cell?.className).not.toContain(unexpected);
    }
  });

  test("切换筛选后按新筛选重新取数（档位提示随筛选重绘）", () => {
    useInfiniteQuerySpy.mockClear();
    const before = renderWithSettings([...CONVERTED, ...DEGRADE_ONLY]);
    expect(before).not.toContain('data-slot="protocol-conversion-tier-only"');

    const filters: ComponentProps<typeof VirtualizedLogsTable>["filters"] = {
      conversionFilter: "loss",
    };
    const after = renderWithSettings([...CONVERTED, ...DEGRADE_ONLY], undefined, filters);
    expect(after).toContain('data-slot="protocol-conversion-tier-only"');

    // 筛选变了必须是一次新取数（queryKey 带整份 filters）：否则列表刷的还是旧筛选的行，
    // 徽章就成了缓存行上的过期说明。
    const options = useInfiniteQuerySpy.mock.calls.at(-1)?.[0] as
      | { queryKey?: unknown[] }
      | undefined;
    expect(options?.queryKey?.[1]).toEqual(filters);
  });
});

describe("virtualized-logs-table multiplier badge", () => {
  test("does not cap cached pages so deep scroll can return to the latest rows", () => {
    mockIsLoading = false;
    mockIsError = false;
    mockError = null;
    mockHasNextPage = true;
    mockIsFetchingNextPage = false;
    mockLogs = [makeLog({ id: 1 })];
    useInfiniteQuerySpy.mockClear();

    renderToStaticMarkup(<VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} />);

    const options = useInfiniteQuerySpy.mock.calls[0]?.[0] as { maxPages?: number } | undefined;
    expect(options).toBeDefined();
    expect(options?.maxPages).toBeUndefined();
  });

  test("renders loading/error/empty states", () => {
    mockIsError = false;
    mockError = null;
    mockHasNextPage = false;
    mockIsFetchingNextPage = false;

    mockIsLoading = true;
    mockLogs = [];
    expect(
      renderToStaticMarkup(<VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} />)
    ).toContain("logs.stats.loading");

    mockIsLoading = false;
    mockIsError = true;
    mockError = new Error("boom");
    expect(
      renderToStaticMarkup(<VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} />)
    ).toContain("boom");

    mockIsError = false;
    mockError = null;
    mockLogs = [];
    expect(
      renderToStaticMarkup(<VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} />)
    ).toContain("logs.table.noData");
  });

  test("does not render cost multiplier badge for null/undefined/empty/NaN/Infinity", () => {
    mockIsLoading = false;
    mockIsError = false;
    mockError = null;
    mockHasNextPage = false;
    mockIsFetchingNextPage = false;

    for (const costMultiplier of [null, undefined, "", "NaN", "Infinity"] as const) {
      mockLogs = [makeLog({ id: 1, costMultiplier })];
      const html = renderToStaticMarkup(
        <VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} />
      );
      expect(html).not.toContain("xNaN");
      expect(html).not.toContain("xInfinity");
      expect(html).not.toContain("x0.00");
    }
  });

  test("renders cost multiplier badge when finite and != 1", () => {
    mockIsLoading = false;
    mockIsError = false;
    mockError = null;
    mockHasNextPage = false;
    mockIsFetchingNextPage = false;

    mockLogs = [makeLog({ id: 1, costMultiplier: "0.2" })];
    const html = renderToStaticMarkup(
      <VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} />
    );
    expect(html).toContain("x0.20");
  });

  test("combines fast and 1M into one compact cost badge", () => {
    const html = renderTableWithLog({
      context1mApplied: true,
      specialSettings: [
        {
          type: "codex_service_tier_result",
          scope: "response",
          hit: true,
          requestedServiceTier: "priority",
          actualServiceTier: "priority",
          billingSourcePreference: "actual",
          resolvedFrom: "actual",
          effectivePriority: true,
        },
      ],
    });

    expect(html).toContain("logs.billingDetails.fast");
    expect(html).toContain(">·<");
    expect(html).toContain(">1M<");
    expect(html).toContain("gap-0 px-0.5 text-[9px] leading-3");
  });

  test("keeps fast-only and 1M-only badges independent", () => {
    for (const overrides of [
      {
        specialSettings: [
          {
            type: "codex_service_tier_result" as const,
            scope: "response" as const,
            hit: true,
            requestedServiceTier: "priority",
            actualServiceTier: "priority",
            billingSourcePreference: "actual" as const,
            resolvedFrom: "actual" as const,
            effectivePriority: true,
          },
        ],
        context1mApplied: false,
      },
      { specialSettings: null, context1mApplied: true },
    ]) {
      const html = renderTableWithLog(overrides);
      expect(html).not.toContain("gap-0 px-0.5 text-[9px] leading-3");
    }
  });

  test("keeps the winner multiplier visible after multiple Discovery attempts", () => {
    const html = renderTableWithLog({
      costMultiplier: "0.01",
      routingTrace: discoveryTrace,
      providerChain: [
        { id: 1, name: "failed", reason: "retry_failed", statusCode: 503 },
        {
          id: 2,
          name: "winner",
          reason: "retry_success",
          statusCode: 200,
          costMultiplier: 0.03,
        },
      ],
    });

    expect(html).toContain("x0.03");
  });

  test("shows scroll-to-top button after scroll and triggers scrollTo", async () => {
    mockIsLoading = false;
    mockIsError = false;
    mockError = null;
    mockHasNextPage = false;
    mockIsFetchingNextPage = false;
    mockLogs = [makeLog({ id: 1, costMultiplier: null })];

    const container = document.createElement("div");
    document.body.appendChild(container);

    const root = createRoot(container);
    await act(async () => {
      root.render(<VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} />);
    });

    const scroller = container.querySelector(
      "div.h-\\[600px\\].overflow-auto"
    ) as HTMLDivElement | null;
    expect(scroller).not.toBeNull();

    if (scroller) {
      // happy-dom may not implement scrollTo; stub for assertion
      const scrollToMock = vi.fn();
      (scroller as unknown as { scrollTo: typeof scrollToMock }).scrollTo = scrollToMock;
      await act(async () => {
        scroller.scrollTop = 600;
        scroller.dispatchEvent(new Event("scroll"));
      });

      expect(container.innerHTML).toContain("logs.table.scrollToTop");

      const button = container.querySelector("button.fixed") as HTMLButtonElement | null;
      expect(button).not.toBeNull();
      await act(async () => {
        button?.dispatchEvent(new MouseEvent("click", { bubbles: true }));
      });
      expect(scrollToMock).toHaveBeenCalled();
    }

    await act(async () => {
      root.unmount();
    });
    container.remove();
  });

  test("keeps a growable flex chain from the table root down to the scroll body", async () => {
    mockIsLoading = false;
    mockIsError = false;
    mockError = null;
    mockHasNextPage = false;
    mockIsFetchingNextPage = false;
    mockLogs = [makeLog({ id: 1, costMultiplier: null })];

    const container = document.createElement("div");
    document.body.appendChild(container);

    const root = createRoot(container);
    await act(async () => {
      root.render(<VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} />);
    });

    // 600px 只是基线高度：宿主给出了增高余量时（使用记录页），要靠这条可增高的 flex 列把余量
    // 一直送到滚动体；shrink-0 保证小屏下滚动体不被压到 600px 以下。
    for (const wrappers of [
      container.querySelector("div.overflow-x-auto"),
      container.querySelector("div.min-w-\\[900px\\]"),
    ]) {
      expect(wrappers).not.toBeNull();
      expect(wrappers?.className).toContain("flex-col");
      expect(wrappers?.className).toContain("grow");
      expect(wrappers?.className).toContain("shrink-0");
    }

    const scroller = container.querySelector(
      "div.h-\\[600px\\].overflow-auto"
    ) as HTMLElement | null;
    expect(scroller).not.toBeNull();
    expect(scroller?.className).toContain("grow");
    expect(scroller?.className).toContain("shrink-0");

    await act(async () => {
      root.unmount();
    });
    container.remove();
  });

  test("默认保持 52px 与原布局约束，compact 启用 44px 与动态行高", async () => {
    mockIsLoading = false;
    mockIsError = false;
    mockError = null;
    mockHasNextPage = false;
    mockIsFetchingNextPage = false;
    mockLogs = [makeLog({ id: 1, costMultiplier: null })];
    virtualizerMock.measureElement.mockClear();

    const container = document.createElement("div");
    document.body.appendChild(container);
    const root = createRoot(container);
    const findHeader = () =>
      Array.from(container.querySelectorAll("div")).find((element) =>
        element.className.includes("tracking-wide")
      ) as HTMLDivElement | undefined;
    const findRow = () =>
      Array.from(container.querySelectorAll("div")).find(
        (element) =>
          element.style.position === "absolute" && element.style.transform.includes("translateY")
      ) as HTMLDivElement | undefined;

    await act(async () => {
      root.render(<VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} />);
    });

    expect(virtualizerMock.estimateSize?.(0)).toBe(52);
    expect(container.querySelector("div.min-w-\\[900px\\]")).not.toBeNull();
    expect(container.querySelector("div.min-w-\\[1120px\\]")).toBeNull();
    expect(findHeader()?.className).toContain("h-8");
    expect(findHeader()?.className).toContain("text-[11px]");
    expect(findRow()?.style.height).toBe("52px");
    expect(findRow()?.style.minHeight).toBe("");
    expect(findRow()?.hasAttribute("data-index")).toBe(false);
    expect(findRow()?.className).not.toContain("py-1");
    expect(virtualizerMock.measureElement).not.toHaveBeenCalled();
    expect(dialogProps.latest?.compact).toBe(false);

    await act(async () => {
      root.render(<VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} compact />);
    });

    expect(virtualizerMock.estimateSize?.(0)).toBe(44);
    const compactGrid = container.querySelector(
      "div[data-layout-compact='true']"
    ) as HTMLDivElement | null;
    expect(compactGrid).not.toBeNull();
    expect(compactGrid?.style.minWidth).toBe("1102px");
    expect(findHeader()?.children).toHaveLength(14);
    expect(findHeader()?.children[5]?.className).toContain("min-w-[120px]");
    expect(findHeader()?.children[6]?.className).toContain("min-w-[140px]");
    expect(container.querySelector("div.min-w-\\[1120px\\]")).toBeNull();
    expect(findHeader()?.className).toContain("min-h-8");
    expect(findHeader()?.className).toContain("text-xs");
    expect(findRow()?.getAttribute("data-index")).toBe("0");
    expect(findRow()?.style.height).toBe("");
    expect(findRow()?.style.minHeight).toBe("44px");
    expect(findRow()?.className).toContain("py-1");
    expect(findRow()?.className).toContain("leading-tight");
    expect(virtualizerMock.measureElement).toHaveBeenCalled();
    expect(dialogProps.latest?.compact).toBe(true);

    await act(async () => {
      root.unmount();
    });
    container.remove();
  });

  test("fillViewport 用剩余视口设置表体高度而非固定 600px", async () => {
    mockIsLoading = false;
    mockIsError = false;
    mockError = null;
    mockHasNextPage = false;
    mockIsFetchingNextPage = false;
    mockLogs = [makeLog({ id: 1, costMultiplier: null })];

    const originalInnerHeight = window.innerHeight;
    const rectSpy = vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockReturnValue({
      top: 180,
      bottom: 180,
      left: 0,
      right: 0,
      width: 1000,
      height: 0,
      x: 0,
      y: 180,
      toJSON: () => ({}),
    } as DOMRect);
    Object.defineProperty(window, "innerHeight", {
      configurable: true,
      value: 900,
    });

    const container = document.createElement("div");
    document.body.appendChild(container);
    const root = createRoot(container);
    await act(async () => {
      root.render(<VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} fillViewport />);
    });

    const scroller = container.querySelector(
      "div.h-\\[600px\\].overflow-auto"
    ) as HTMLDivElement | null;
    expect(scroller).not.toBeNull();
    expect(scroller?.getAttribute("data-layout-fill")).toBe("viewport");
    expect(scroller?.style.height).toBe("708px");

    await act(async () => {
      root.unmount();
    });
    container.remove();
    rectSpy.mockRestore();
    Object.defineProperty(window, "innerHeight", {
      configurable: true,
      value: originalInnerHeight,
    });
  });

  test("renders blocked badge and loader row when applicable", () => {
    mockIsLoading = false;
    mockIsError = false;
    mockError = null;
    mockHasNextPage = true;
    mockIsFetchingNextPage = false;

    mockLogs = [makeLog({ id: 1, blockedBy: "sensitive_word" })];
    const html = renderToStaticMarkup(
      <VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} />
    );
    expect(html).toContain("logs.table.blocked");

    // Loader row should render when hasNextPage=true
    expect(html).toContain("animate-spin");
  });

  test("renders Replay badge without treating the request as blocked", () => {
    mockIsLoading = false;
    mockIsError = false;
    mockError = null;
    mockHasNextPage = false;
    mockIsFetchingNextPage = false;

    mockLogs = [makeLog({ id: 1, isReplay: true, replaySourceRequestId: 7 })];
    const html = renderToStaticMarkup(
      <VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} />
    );

    expect(html).toContain("logs.table.replay");
    expect(html).not.toContain("logs.table.blocked");
  });

  test("hides provider column when hiddenColumns includes provider", () => {
    mockIsLoading = false;
    mockIsError = false;
    mockError = null;
    mockHasNextPage = false;
    mockIsFetchingNextPage = false;

    mockLogs = [makeLog({ id: 1, providerName: "provider" })];

    const htmlWithProvider = renderToStaticMarkup(
      <VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} />
    );
    expect(htmlWithProvider).toContain("logs.columns.provider");

    const htmlHidden = renderToStaticMarkup(
      <VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} hiddenColumns={["provider"]} />
    );
    expect(htmlHidden).not.toContain("logs.columns.provider");
  });

  test("renders provider chain and fetching state when enabled", () => {
    mockIsLoading = false;
    mockIsError = false;
    mockError = null;
    mockHasNextPage = true;
    mockIsFetchingNextPage = true;

    mockLogs = [
      makeLog({
        id: 1,
        costMultiplier: null,
        providerChain: [{ id: 1, name: "p1", reason: "request_success", statusCode: 200 }],
      }),
    ];

    const html = renderToStaticMarkup(
      <VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} />
    );
    // VirtualizedLogsTable uses ProviderChainPopover which renders the provider name
    // via getFinalProviderName (mocked to return "mock-provider")
    expect(html).toContain("mock-provider");
    expect(html).toContain("logs.table.loadingMore");
  });

  test("hides tok/s when TTFB is close to duration and rate is abnormally high", () => {
    mockIsLoading = false;
    mockIsError = false;
    mockError = null;
    mockHasNextPage = false;
    mockIsFetchingNextPage = false;

    // Rule: generationTimeMs / durationMs < 0.1 && outputRate > 5000 => hide tok/s
    // durationMs=1000, firstByteMs=950 => generationTimeMs=50, ratio=0.05 < 0.1
    // outputTokens=300 => rate = 300 / 0.05 = 6000 > 5000 => should hide
    mockLogs = [
      makeLog({ id: 1, durationMs: 1000, ttftMs: 950, firstByteMs: 950, outputTokens: 300 }),
    ];
    const html = renderToStaticMarkup(
      <VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} />
    );

    // tok/s should NOT appear
    expect(html).not.toContain("tok/s");
    // TTFT 行仍应出现
    expect(html).toContain("logs.details.performance.ttft");
  });

  test("shows tok/s when conditions are normal", () => {
    mockIsLoading = false;
    mockIsError = false;
    mockError = null;
    mockHasNextPage = false;
    mockIsFetchingNextPage = false;

    // durationMs=1000, firstByteMs=500 => generationTimeMs=500, ratio=0.5 >= 0.1
    // outputTokens=50 => rate = 50 / 0.5 = 100 <= 5000 => should show
    mockLogs = [
      makeLog({ id: 1, durationMs: 1000, ttftMs: 500, firstByteMs: 500, outputTokens: 50 }),
    ];
    const html = renderToStaticMarkup(
      <VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} />
    );

    // tok/s should appear
    expect(html).toContain("tok/s");
    // TTFT 行同样应出现
    expect(html).toContain("logs.details.performance.ttft");
  });

  test("性能列使用 TTFT 缩写", () => {
    const { trigger } = renderPerformanceWithLog({
      durationMs: 1000,
      ttftMs: 500,
      firstByteMs: 250,
    });

    expect(trigger.textContent).toContain("logs.details.performance.ttftShort");
  });

  test("性能 Tooltip 保留 TTFT 和 TTFB 完整术语", () => {
    const { tooltip } = renderPerformanceWithLog({
      durationMs: 1000,
      ttftMs: 500,
      firstByteMs: 250,
    });

    expect(tooltip.textContent).toContain("logs.details.performance.ttft");
    expect(tooltip.textContent).toContain("logs.details.performance.ttfb");
  });

  test("renders swap indicator on cacheTtl badge when swapCacheTtlApplied is true", () => {
    mockIsLoading = false;
    mockIsError = false;
    mockError = null;
    mockHasNextPage = false;
    mockIsFetchingNextPage = false;

    mockLogs = [makeLog({ id: 1, cacheTtlApplied: "5m", swapCacheTtlApplied: true })];
    const html = renderToStaticMarkup(
      <VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} />
    );

    expect(html).toContain("5m ~");
    expect(html).toContain("bg-amber-50");
  });

  test("does not render swap indicator when swapCacheTtlApplied is false", () => {
    mockIsLoading = false;
    mockIsError = false;
    mockError = null;
    mockHasNextPage = false;
    mockIsFetchingNextPage = false;

    mockLogs = [makeLog({ id: 1, cacheTtlApplied: "5m", swapCacheTtlApplied: false })];
    const html = renderToStaticMarkup(
      <VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} />
    );

    expect(html).toContain("5m");
    expect(html).not.toContain("5m ~");
    expect(html).not.toContain("bg-amber-50");
  });

  test("renders redesigned cost tooltip with positive rows and active multiplier rules only", () => {
    const tooltip = renderCostTooltipWithLog({
      costUsd: "0.009000",
      inputTokens: 2000,
      outputTokens: 0,
      cacheCreationInputTokens: 0,
      cacheCreation5mInputTokens: 0,
      cacheCreation1hInputTokens: 0,
      cacheReadInputTokens: 500,
      context1mApplied: true,
      costBreakdown: {
        input: "0.005",
        output: "0",
        cache_creation: "0",
        cache_creation_5m: "0",
        cache_creation_1h: "0",
        cache_read: "0.000125",
        base_total: "0.005125",
        provider_multiplier: 1.5,
        group_multiplier: 1.2,
        total: "0.009225",
      },
    });

    expect(tooltip.textContent).toContain("logs.details.billingDetails.title");
    expect(tooltip.textContent).toContain("logs.billingDetails.context1m");
    expect(tooltip.textContent).toContain("logs.billingDetails.input");
    expect(tooltip.textContent).toContain("logs.billingDetails.cacheRead");
    expect(tooltip.textContent).toContain("@ $2.50 / 1M");
    expect(tooltip.textContent).toContain("$0.005000");
    expect(tooltip.textContent).toContain("@ $0.25 / 1M");
    expect(tooltip.textContent).toContain("$0.000125");
    expect(tooltip.textContent).not.toContain("logs.billingDetails.output");
    expect(tooltip.textContent).not.toContain("@ $0.00 / 1M");
    expect(tooltip.textContent).toContain("logs.billingDetails.baseTotal");
    expect(tooltip.textContent).toContain("logs.billingDetails.providerMultiplier");
    expect(tooltip.textContent).toContain("logs.billingDetails.groupMultiplier");
    expect(tooltip.innerHTML).toContain("line-through");
    expect(tooltip.textContent).not.toContain("logs.billingDetails.pricingProvider");
    expect(tooltip.textContent).not.toContain("logs.billingDetails.pricingSourceLabel");
  });

  test("keeps cost rows but collapses the summary to a single total row when no multiplier is active", () => {
    const tooltip = renderCostTooltipWithLog({
      costUsd: "0.005125",
      inputTokens: 2000,
      outputTokens: 0,
      cacheCreationInputTokens: 0,
      cacheCreation5mInputTokens: 0,
      cacheCreation1hInputTokens: 0,
      cacheReadInputTokens: 500,
      costBreakdown: {
        input: "0.005",
        output: "0",
        cache_creation: "0",
        cache_creation_5m: "0",
        cache_creation_1h: "0",
        cache_read: "0.000125",
        base_total: "0.005125",
        provider_multiplier: 1,
        group_multiplier: 1,
        total: "0.005125",
      },
    });

    expect(tooltip.textContent).toContain("logs.billingDetails.input");
    expect(tooltip.textContent).toContain("logs.billingDetails.cacheRead");
    expect(tooltip.textContent).not.toContain("logs.billingDetails.baseTotal");
    expect(tooltip.textContent).not.toContain("logs.billingDetails.providerMultiplier");
    expect(tooltip.textContent).not.toContain("logs.billingDetails.groupMultiplier");
    expect(tooltip.innerHTML).not.toContain("line-through");
  });

  test("ignores zero or negative multipliers in the rules block", () => {
    const tooltip = renderCostTooltipWithLog({
      costUsd: "0.005125",
      inputTokens: 2000,
      outputTokens: 0,
      cacheCreationInputTokens: 0,
      cacheCreation5mInputTokens: 0,
      cacheCreation1hInputTokens: 0,
      cacheReadInputTokens: 500,
      costBreakdown: {
        input: "0.005",
        output: "0",
        cache_creation: "0",
        cache_creation_5m: "0",
        cache_creation_1h: "0",
        cache_read: "0.000125",
        base_total: "0.005125",
        provider_multiplier: 0,
        group_multiplier: -2,
        total: "0.005125",
      },
    });

    expect(tooltip.textContent).toContain("logs.billingDetails.input");
    expect(tooltip.textContent).toContain("logs.billingDetails.cacheRead");
    expect(tooltip.textContent).not.toContain("logs.billingDetails.baseTotal");
    expect(tooltip.textContent).not.toContain("logs.billingDetails.providerMultiplier");
    expect(tooltip.textContent).not.toContain("logs.billingDetails.groupMultiplier");
    expect(tooltip.textContent).not.toContain("0.00x");
    expect(tooltip.textContent).not.toContain("-2.00x");
    expect(tooltip.innerHTML).not.toContain("line-through");
  });

  test("renders legacy aggregate cache creation as a generic cache-write row when ttl is unknown", () => {
    const tooltip = renderCostTooltipWithLog({
      costUsd: "0.003000",
      inputTokens: 0,
      outputTokens: 0,
      cacheCreationInputTokens: 1000,
      cacheCreation5mInputTokens: 0,
      cacheCreation1hInputTokens: 0,
      cacheReadInputTokens: 0,
      cacheTtlApplied: null,
      costBreakdown: {
        input: "0",
        output: "0",
        cache_creation: "0.003",
        cache_read: "0",
        base_total: "0.003",
        provider_multiplier: 1,
        group_multiplier: 1,
        total: "0.003",
      },
    });

    expect(tooltip.textContent).toContain("logs.columns.cacheWrite");
    expect(tooltip.textContent).toContain("@ $3.00 / 1M");
    expect(tooltip.textContent).toContain("$0.003000");
    expect(tooltip.innerHTML).not.toContain(">5m<");
    expect(tooltip.innerHTML).not.toContain(">1h<");
  });

  test("keeps a ttl chip for aggregate cache creation when ttl is explicitly known", () => {
    const tooltip = renderCostTooltipWithLog({
      costUsd: "0.003000",
      inputTokens: 0,
      outputTokens: 0,
      cacheCreationInputTokens: 1000,
      cacheCreation5mInputTokens: 0,
      cacheCreation1hInputTokens: 0,
      cacheReadInputTokens: 0,
      cacheTtlApplied: "1h",
      costBreakdown: {
        input: "0",
        output: "0",
        cache_creation: "0.003",
        cache_read: "0",
        base_total: "0.003",
        provider_multiplier: 1,
        group_multiplier: 1,
        total: "0.003",
      },
    });

    expect(tooltip.textContent).toContain("logs.columns.cacheWrite");
    expect(tooltip.textContent).toContain("@ $3.00 / 1M");
    expect(tooltip.innerHTML).toContain(">1h<");
    expect(tooltip.innerHTML).not.toContain(">5m<");
  });

  test("falls back to total-only tooltip when cost breakdown is missing", () => {
    const tooltip = renderCostTooltipWithLog({
      costUsd: "0.010000",
      inputTokens: 1234,
      outputTokens: 5678,
      cacheCreationInputTokens: 999,
      cacheReadInputTokens: 111,
      context1mApplied: true,
      costBreakdown: null,
    });

    expect(tooltip.textContent).toContain("logs.details.billingDetails.title");
    expect(tooltip.textContent).toContain("logs.billingDetails.context1m");
    expect(tooltip.textContent).toContain("logs.billingDetails.totalCost");
    expect(tooltip.textContent).toContain("$0.010000");
    expect(tooltip.textContent).not.toContain("logs.billingDetails.input");
    expect(tooltip.textContent).not.toContain("@ $");
    expect(tooltip.textContent).not.toContain("logs.billingDetails.baseTotal");
    expect(tooltip.textContent).not.toContain("logs.billingDetails.providerMultiplier");
    expect(tooltip.textContent).not.toContain("logs.billingDetails.pricingProvider");
  });

  test("renders the hedge billing split with cache tokens in the cost tooltip", () => {
    const tooltip = renderCostTooltipWithLog({
      costUsd: "0.030000",
      inputTokens: 100,
      outputTokens: 50,
      cacheCreationInputTokens: 0,
      cacheReadInputTokens: 0,
      costBreakdown: null,
      hedgeLosers: [
        {
          providerId: 2,
          providerName: "loser-a",
          attemptNumber: 2,
          costUsd: "0.010000",
          inputTokens: 80,
          outputTokens: 20,
          cacheCreationInputTokens: 0,
          cacheReadInputTokens: 5000,
        },
      ],
    });

    // Merged-count badge + winner/loser split render for a hedged request.
    expect(tooltip.textContent).toContain("logs.billingDetails.hedgeRacing");
    expect(tooltip.textContent).toContain("logs.billingDetails.hedgeMergedCount");
    expect(tooltip.textContent).toContain("logs.billingDetails.hedgeWinner");
    expect(tooltip.textContent).toContain("loser-a");
    // winnerCost = costUsd - sum(losers) = 0.030 - 0.010
    expect(tooltip.textContent).toContain("$0.020000");
    expect(tooltip.textContent).toContain("$0.010000");
    // Token-total line includes cache-read (present) but omits cache-write (zero).
    expect(tooltip.textContent).toContain("logs.billingDetails.hedgeTokenTotal");
    expect(tooltip.textContent).toContain("logs.billingDetails.hedgeColCacheRead");
    expect(tooltip.textContent).not.toContain("logs.billingDetails.hedgeColCacheWrite");
  });
});

describe("virtualized-logs-table live chain display", () => {
  function setupLiveChainDefaults() {
    mockIsLoading = false;
    mockIsError = false;
    mockError = null;
    mockHasNextPage = false;
    mockIsFetchingNextPage = false;
    mockIsProviderFinalized = false;
  }

  test("renders provider name from live chain when unfinalised", () => {
    setupLiveChainDefaults();
    mockLogs = [
      makeLog({
        id: 1,
        statusCode: null,
        providerChain: null,
        _liveChain: {
          chain: [{ id: 1, name: "openai-east", reason: "initial_selection" }],
          phase: "provider_selected",
          updatedAt: Date.now(),
        },
      }),
    ];
    const html = renderToStaticMarkup(
      <VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} />
    );
    expect(html).toContain("openai-east");
    expect(html).toContain("animate-spin");
  });

  test("renders retrying badge when phase is retrying", () => {
    setupLiveChainDefaults();
    mockLogs = [
      makeLog({
        id: 1,
        statusCode: null,
        providerChain: null,
        _liveChain: {
          chain: [
            { id: 1, name: "p1", reason: "initial_selection" },
            { id: 2, name: "p2", reason: "retry_failed" },
          ],
          phase: "retrying",
          updatedAt: Date.now(),
        },
      }),
    ];
    const html = renderToStaticMarkup(
      <VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} />
    );
    expect(html).toContain("logs.details.retrying");
    expect(html).toContain("text-amber-500");
  });

  test("renders GitBranch icon when phase is hedge_racing", () => {
    setupLiveChainDefaults();
    mockLogs = [
      makeLog({
        id: 1,
        statusCode: null,
        providerChain: null,
        _liveChain: {
          chain: [{ id: 1, name: "p1", reason: "hedge_triggered" }],
          phase: "hedge_racing",
          updatedAt: Date.now(),
        },
      }),
    ];
    const html = renderToStaticMarkup(
      <VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} />
    );
    expect(html).toContain("text-indigo-500");
  });

  test("stacks every currently connected racing provider and exposes the full list", () => {
    setupLiveChainDefaults();
    mockLogs = [
      makeLog({
        id: 1,
        statusCode: null,
        providerChain: null,
        _liveChain: {
          chain: [],
          activeProviders: [
            { id: 1, name: "openai-east-with-a-long-name" },
            { id: 2, name: "anthropic-west-with-a-long-name" },
            { id: 3, name: "gemini-central-with-a-long-name" },
          ],
          phase: "hedge_racing",
          updatedAt: Date.now(),
        },
      }),
    ];

    const html = renderToStaticMarkup(
      <VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} />
    );

    expect(html).toContain('data-slot="live-provider-stack"');
    expect(html).toContain("openai-east-with-a-long-name");
    expect(html).toContain("anthropic-west-with-a-long-name");
    expect(html).toContain("gemini-central-with-a-long-name");
    expect(html).toContain('data-slot="live-provider-tooltip"');
  });

  test("shows only the newly active provider after fallback switches", () => {
    setupLiveChainDefaults();
    mockLogs = [
      makeLog({
        id: 1,
        statusCode: null,
        providerChain: null,
        _liveChain: {
          chain: [
            { id: 1, name: "primary-provider", reason: "retry_failed" },
            { id: 2, name: "fallback-provider", reason: "initial_selection" },
          ],
          activeProviders: [{ id: 2, name: "fallback-provider" }],
          phase: "provider_selected",
          updatedAt: Date.now(),
        },
      }),
    ];

    const html = renderToStaticMarkup(
      <VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} />
    );

    expect(html).toContain("fallback-provider");
    expect(html).not.toContain("primary-provider");
  });

  test("renders generic in-progress when live chain is empty", () => {
    setupLiveChainDefaults();
    mockLogs = [
      makeLog({
        id: 1,
        statusCode: null,
        providerChain: null,
        _liveChain: {
          chain: [],
          phase: "queued",
          updatedAt: Date.now(),
        },
      }),
    ];
    const html = renderToStaticMarkup(
      <VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} />
    );
    expect(html).toContain("logs.details.inProgress");
  });

  test("renders generic spinner when no live chain data", () => {
    setupLiveChainDefaults();
    mockLogs = [
      makeLog({
        id: 1,
        statusCode: null,
        providerChain: null,
        _liveChain: undefined,
      }),
    ];
    const html = renderToStaticMarkup(
      <VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} />
    );
    expect(html).toContain("logs.details.inProgress");
    expect(html).toContain("animate-spin");
  });
});

describe("virtualized-logs-table 就近操作", () => {
  async function renderDomTable(
    props: Partial<ComponentProps<typeof VirtualizedLogsTable>>,
    log: Partial<UsageLogRow>
  ) {
    mockIsLoading = false;
    mockIsError = false;
    mockError = null;
    mockHasNextPage = false;
    mockIsFetchingNextPage = false;
    mockIsProviderFinalized = true;
    mockLogs = [makeLog({ id: 1, ...log })];
    mockSourceSessionIdsByIdentity = {};

    const container = document.createElement("div");
    document.body.appendChild(container);
    const root = createRoot(container);
    await act(async () => {
      root.render(<VirtualizedLogsTable filters={{}} autoRefreshEnabled={false} {...props} />);
    });
    return {
      container,
      unmount: async () => {
        await act(async () => {
          root.unmount();
        });
        container.remove();
      },
    };
  }

  test("行内「只看该会话/该供应商」把单一维度交给上层，不必展开筛选面板", async () => {
    const applied: Array<Record<string, unknown>> = [];
    const { container, unmount } = await renderDomTable(
      { onApplyFilters: (patch) => applied.push({ ...patch }) },
      {
        sessionId: "sess-1",
        sourceSessionId: null,
        providerName: "prov-9",
        providerChain: [
          { id: 9, name: "prov-9", reason: "request_success", statusCode: 200 },
        ] as UsageLogRow["providerChain"],
      }
    );

    const sessionFilter = container.querySelector(
      'button[aria-label="logs.actions.filterBySession"]'
    );
    expect(sessionFilter).not.toBeNull();
    await act(async () => {
      sessionFilter?.dispatchEvent(new MouseEvent("click", { bubbles: true }));
    });

    const providerFilter = container.querySelector(
      'button[aria-label="logs.actions.filterByProvider"]'
    );
    expect(providerFilter).not.toBeNull();
    await act(async () => {
      providerFilter?.dispatchEvent(new MouseEvent("click", { bubbles: true }));
    });

    expect(applied).toEqual([{ sessionId: "sess-1" }, { providerId: 9 }]);
    await unmount();
  });

  test("复制会话后就在行内显示勾，不必去底部找提示", async () => {
    const { container, unmount } = await renderDomTable({}, { sessionId: "sess-2" });

    expect(container.querySelector('[aria-label="actions.copied"]')).toBeNull();
    const copyButton = container.querySelector('button[data-session-id="sess-2"]');
    expect(copyButton).not.toBeNull();
    await act(async () => {
      copyButton?.dispatchEvent(new MouseEvent("click", { bubbles: true }));
    });
    await act(async () => {
      await Promise.resolve();
    });

    expect(container.querySelector('[aria-label="actions.copied"]')).not.toBeNull();
    await unmount();
  });

  test("详情开合上报上层（打开期间上层据此冻结自动刷新）", async () => {
    const events: boolean[] = [];
    const { container, unmount } = await renderDomTable(
      { onDetailsOpenChange: (open) => events.push(open) },
      { sessionId: "sess-3" }
    );

    // 挂载时先报一次当前态（false），打开后转 true。
    const open = container.querySelector('[data-slot="open-details"]');
    await act(async () => {
      open?.dispatchEvent(new MouseEvent("click", { bubbles: true }));
    });
    expect(events[events.length - 1]).toBe(true);

    const close = container.querySelector('[data-slot="close-details"]');
    await act(async () => {
      close?.dispatchEvent(new MouseEvent("click", { bubbles: true }));
    });
    expect(events[events.length - 1]).toBe(false);
    await unmount();
  });
});
