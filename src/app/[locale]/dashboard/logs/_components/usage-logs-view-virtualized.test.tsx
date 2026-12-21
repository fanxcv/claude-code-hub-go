import { act } from "react";
import { createRoot } from "react-dom/client";
import { beforeEach, describe, expect, it, vi } from "vitest";
import type { UsageLogFilters } from "./filters/types";

const routerMocks = vi.hoisted(() => ({
  pushedHref: "",
  push: vi.fn((href: string) => {
    routerMocks.pushedHref = href.startsWith("/") ? `/zh-CN${href}` : href;
  }),
}));

const searchParamMocks = vi.hoisted(() => ({
  value: new URLSearchParams(),
}));

const filterPropMocks = vi.hoisted(() => ({
  panel: undefined as UsageLogFilters | undefined,
  table: undefined as UsageLogFilters | undefined,
  controls: undefined as UsageLogFilters | undefined,
  // 统计面板的自动刷新间隔：视图把「是否冻结」翻译成 0/STATS 两档传下去，
  // 故它是观测自动刷新开关最直接的窗口。
  statsIntervalMs: -1,
  // 两张表各自收到的 autoRefreshEnabled：两者都是 false 才说明刷新只由单一引擎驱动。
  tablePolling: [] as boolean[],
}));

vi.mock("next-intl", () => ({
  useLocale: () => "zh-CN",
  useTranslations: () => (key: string) => key,
}));

vi.mock("next/navigation", () => ({
  useSearchParams: () => searchParamMocks.value,
  useRouter: () => {
    throw new Error("logs navigation must use the locale-aware i18n router");
  },
}));

vi.mock("@/i18n/routing", () => ({
  useRouter: () => ({
    push: routerMocks.push,
  }),
}));

const queryClientMock = vi.hoisted(() => ({
  invalidateQueries: vi.fn(),
  resetQueries: vi.fn(),
  getQueryData: () => undefined,
  setQueryData: vi.fn(),
}));

const queryOptionsMocks = vi.hoisted(() => ({
  calls: [] as Array<{
    queryKey?: readonly unknown[];
    enabled?: boolean;
    refetchInterval?: number | false;
  }>,
  overviewData: {
    concurrentSessions: 12,
    todayRequests: 34,
    todayCost: 56,
    avgResponseTime: 789,
    todayErrorRate: 0,
    yesterdaySamePeriodRequests: 0,
    yesterdaySamePeriodCost: 0,
    yesterdaySamePeriodAvgResponseTime: 0,
    recentMinuteRequests: 0,
  },
}));

vi.mock("@tanstack/react-query", () => ({
  useQuery: (options: {
    queryKey?: readonly unknown[];
    enabled?: boolean;
    refetchInterval?: number | false;
  }) => {
    queryOptionsMocks.calls.push(options);
    return {
      data: options.queryKey?.[0] === "overview-data" ? queryOptionsMocks.overviewData : undefined,
      isLoading: false,
    };
  },
  // 刷新引擎会读/写列表缓存（增量合并走 setQueryData）、手动刷新会清回首页（resetQueries）；
  // 三者必须齐备，否则未处理的 Promise 会被 vitest 记为错误。
  useQueryClient: () => queryClientMock,
}));

vi.mock("@/hooks/use-fullscreen", () => ({
  useFullscreen: () => ({
    supported: true,
    isFullscreen: false,
    request: vi.fn(),
    exit: vi.fn(),
  }),
}));

vi.mock("@/lib/column-visibility", () => ({
  getHiddenColumns: () => [],
}));

vi.mock("@/components/ui/button", () => ({
  Button: ({ children, ...props }: React.ButtonHTMLAttributes<HTMLButtonElement>) => (
    <button type="button" {...props}>
      {children}
    </button>
  ),
}));

vi.mock("@/components/ui/badge", () => ({
  Badge: ({ children }: { children: React.ReactNode }) => <span>{children}</span>,
}));

const collapsibleMocks = vi.hoisted(() => ({
  toggleOpen: undefined as (() => void) | undefined,
}));

vi.mock("@/components/ui/collapsible", () => ({
  // 展开状态在组件自己的 state 里；mock 只负责把「点触发器 → onOpenChange(翻转)」接回去，
  // 否则测不到「展开后快捷下拉消失」（open 仍由服务侧的 state 提供）。
  Collapsible: ({
    children,
    open,
    onOpenChange,
  }: {
    children: React.ReactNode;
    open?: boolean;
    onOpenChange?: (open: boolean) => void;
  }) => {
    collapsibleMocks.toggleOpen = () => onOpenChange?.(!open);
    return <div>{children}</div>;
  },
  CollapsibleContent: ({ children }: { children: React.ReactNode }) => <div>{children}</div>,
  CollapsibleTrigger: ({ children }: { children: React.ReactNode }) => (
    <div onClickCapture={() => collapsibleMocks.toggleOpen?.()}>{children}</div>
  ),
}));

// Radix Select 在 happy-dom 里要打 pointer 事件才能展开选项，仓内惯式是换成原生 select 驱动
// onValueChange（见 filters/status-filters.test.tsx）；工具栏里的刷新控件也吃这个 mock。
vi.mock("@/components/ui/select", () => ({
  Select: ({
    value,
    onValueChange,
    children,
  }: {
    value?: string;
    onValueChange: (value: string) => void;
    children: React.ReactNode;
  }) => (
    <select value={value} onChange={(event) => onValueChange(event.target.value)}>
      {children}
    </select>
  ),
  SelectContent: ({ children }: { children: React.ReactNode }) => <>{children}</>,
  SelectItem: ({ children, value }: { children: React.ReactNode; value: string }) => (
    <option value={value}>{children}</option>
  ),
  SelectTrigger: () => null,
  SelectValue: () => null,
}));

// Radix Popover 要打 pointer 事件才开，cmdk 的输入/项在 happy-dom 里也不便驱动；
// 仓内惯式是换成受控的轻量替身（见 dashboard-logs-sessionid-suggestions-ui.test.tsx）。
vi.mock("@/components/ui/popover", async () => {
  const React = await import("react");

  type PopoverCtx = { open: boolean; onOpenChange?: (open: boolean) => void };
  const PopoverContext = React.createContext<PopoverCtx>({ open: false });

  function Popover({
    open,
    onOpenChange,
    children,
  }: {
    open?: boolean;
    onOpenChange?: (open: boolean) => void;
    children?: React.ReactNode;
  }) {
    return (
      <PopoverContext.Provider value={{ open: Boolean(open), onOpenChange }}>
        {children}
      </PopoverContext.Provider>
    );
  }

  function PopoverTrigger({
    asChild,
    children,
  }: {
    asChild?: boolean;
    children?: React.ReactNode;
  }) {
    const { open, onOpenChange } = React.useContext(PopoverContext);
    const child = React.Children.only(children) as unknown as {
      props: { onClick?: (e: unknown) => void };
    };

    const handleClick = (e: unknown) => {
      child.props.onClick?.(e);
      onOpenChange?.(!open);
    };

    if (asChild) {
      return React.cloneElement(child as never, { onClick: handleClick });
    }

    return (
      <button type="button" onClick={handleClick}>
        {children}
      </button>
    );
  }

  function PopoverContent({ children }: { children?: React.ReactNode }) {
    const { open } = React.useContext(PopoverContext);
    if (!open) return null;
    return <div>{children}</div>;
  }

  function PopoverAnchor({ children }: { children?: React.ReactNode }) {
    return <>{children}</>;
  }

  return { Popover, PopoverTrigger, PopoverContent, PopoverAnchor };
});

vi.mock("@/components/ui/command", () => ({
  Command: ({ children }: { children?: React.ReactNode }) => <div>{children}</div>,
  CommandInput: ({
    placeholder,
    value,
    onValueChange,
  }: {
    placeholder?: string;
    value?: string;
    onValueChange?: (value: string) => void;
  }) => (
    <input
      placeholder={placeholder}
      value={value ?? ""}
      onChange={(event) => onValueChange?.(event.target.value)}
    />
  ),
  CommandList: ({ children }: { children?: React.ReactNode }) => <div>{children}</div>,
  CommandEmpty: ({ children }: { children?: React.ReactNode }) => <div>{children}</div>,
  CommandGroup: ({ children }: { children?: React.ReactNode }) => <div>{children}</div>,
  CommandItem: ({
    children,
    onSelect,
  }: {
    children?: React.ReactNode;
    value?: string;
    onSelect?: () => void;
  }) => (
    <div cmdk-item="" onClick={onSelect}>
      {children}
    </div>
  ),
}));

const usersActionMocks = vi.hoisted(() => ({
  searchUsersForFilter: vi.fn(
    async (): Promise<{
      ok: boolean;
      data?: Array<{ id: number; name: string }>;
      error?: string;
    }> => ({
      ok: true,
      data: [
        { id: 7, name: "alice" },
        { id: 9, name: "bob" },
      ],
    })
  ),
}));

vi.mock("@/lib/api-client/v1/actions/users", () => ({
  searchUsersForFilter: usersActionMocks.searchUsersForFilter,
}));

vi.mock("@/components/ui/switch", () => ({
  Switch: () => <button type="button" role="switch" />,
}));

vi.mock("./column-visibility-dropdown", () => ({
  ColumnVisibilityDropdown: () => <div data-testid="column-visibility-dropdown" />,
}));

vi.mock("./usage-logs-stats-panel", () => ({
  UsageLogsStatsPanel: ({
    filters,
    autoRefreshIntervalMs,
  }: {
    filters: UsageLogFilters;
    autoRefreshIntervalMs?: number;
  }) => {
    filterPropMocks.panel = filters;
    filterPropMocks.statsIntervalMs = autoRefreshIntervalMs ?? 0;
    return <div data-testid="usage-logs-stats-panel" />;
  },
}));

vi.mock("./virtualized-logs-table", () => ({
  VirtualizedLogsTable: ({
    filters,
    autoRefreshEnabled,
    hideStatusBar,
    onHistoryBrowsingChange,
    onDetailsOpenChange,
  }: {
    filters: UsageLogFilters;
    autoRefreshEnabled?: boolean;
    hideStatusBar?: boolean;
    onHistoryBrowsingChange?: (browsing: boolean) => void;
    onDetailsOpenChange?: (open: boolean) => void;
  }) => {
    filterPropMocks.table = filters;
    filterPropMocks.tablePolling.push(autoRefreshEnabled ?? true);
    const testId = hideStatusBar ? "fullscreen-table" : "virtualized-logs-table";
    return (
      <div data-testid={testId}>
        <button
          type="button"
          data-action="browsing"
          onClick={() => onHistoryBrowsingChange?.(true)}
        />
        <button type="button" data-action="idle" onClick={() => onHistoryBrowsingChange?.(false)} />
        <button
          type="button"
          data-action="details-open"
          onClick={() => onDetailsOpenChange?.(true)}
        />
        <button
          type="button"
          data-action="details-close"
          onClick={() => onDetailsOpenChange?.(false)}
        />
      </div>
    );
  },
}));

vi.mock("./usage-logs-filters", () => ({
  UsageLogsFilters: ({
    filters,
    onChange,
    onReset,
  }: {
    filters: UsageLogFilters;
    onChange: (filters: UsageLogFilters) => void;
    onReset: () => void;
  }) => {
    filterPropMocks.controls = filters;
    return (
      <div>
        <button
          type="button"
          onClick={() =>
            onChange({
              userId: 2,
              keyId: 3,
              providerId: 4,
              sessionId: "session-abc",
              startTime: 1000,
              endTime: 2000,
              statusCode: 500,
              model: "claude-sonnet",
              actualResponseModelMismatch: true,
              endpoint: "/v1/messages",
              minRetryCount: 1,
              replayFilter: "replay",
              conversionDirection: "anthropic-messages:openai-chat",
              conversionFilter: "failed",
            })
          }
        >
          apply all filters
        </button>
        <button
          type="button"
          onClick={() =>
            onChange({
              excludeStatusCode200: true,
            })
          }
        >
          apply exclude 200
        </button>
        <button type="button" onClick={onReset}>
          reset filters
        </button>
      </div>
    );
  },
}));

import { STATS_REFRESH_INTERVAL_MS } from "../_utils/logs-refresh";
import { UsageLogsViewVirtualized } from "./usage-logs-view-virtualized";

function renderUsageLogsView({ isAdmin = true }: { isAdmin?: boolean } = {}) {
  const container = document.createElement("div");
  document.body.appendChild(container);
  const root = createRoot(container);

  act(() => {
    root.render(
      <UsageLogsViewVirtualized
        isAdmin={isAdmin}
        userId={1}
        providers={[]}
        initialKeys={[]}
        currencyCode="USD"
        billingModelSource="original"
      />
    );
  });

  return {
    container,
    unmount: () => {
      act(() => root.unmount());
      container.remove();
    },
  };
}

function clickButton(container: HTMLElement, text: string) {
  const button = Array.from(container.querySelectorAll("button")).find(
    (item) => item.textContent?.trim() === text
  );
  if (!button) {
    throw new Error(`Button not found: ${text}`);
  }
  act(() => {
    button.dispatchEvent(new MouseEvent("click", { bubbles: true }));
  });
}

/** 折叠态快捷用户下拉的触发钮：全页唯一带 quickUser 文案的 combobox。 */
function findQuickUserTrigger(container: HTMLElement): HTMLButtonElement | null {
  return container.querySelector('button[aria-label="logs.filters.quickUser"]');
}

async function actClick(el: Element | null) {
  if (!el) throw new Error("element not found");
  await act(async () => {
    el.dispatchEvent(new MouseEvent("click", { bubbles: true }));
  });
}

async function openQuickUser(container: HTMLElement) {
  await actClick(findQuickUserTrigger(container));
}

async function searchQuickUser(container: HTMLElement, term: string) {
  const input = container.querySelector(
    'input[placeholder="logs.filters.searchUser"]'
  ) as HTMLInputElement | null;
  if (!input) throw new Error("Quick user search input not found");
  const setter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, "value")?.set;
  if (!setter) throw new Error("missing native input value setter");

  await act(async () => {
    setter.call(input, term);
    input.dispatchEvent(new Event("input", { bubbles: true }));
  });
  // 远端搜索走 300ms 防抖，等它落定。
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 350));
  });
}

async function clickQuickUserItem(container: HTMLElement, text: string) {
  const item = Array.from(container.querySelectorAll("[cmdk-item]")).find(
    (element) => (element.textContent || "").trim() === text
  );
  if (!item) throw new Error(`Quick user item not found: ${text}`);
  await actClick(item);
}

/** 用户列表在 effect 里异步加载，用一次宏任务把 setUsers 湿完再断言列表。 */
async function flushUserLoad() {
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 0));
  });
}

/** 「筛选条件」按钮在有生效筛选时会多一个计数徽标，故按前缀认。 */
function clickFilterTrigger(container: HTMLElement) {
  const button = Array.from(container.querySelectorAll("button")).find((item) =>
    item.textContent?.trim().startsWith("title.filterCriteria")
  );
  if (!button) {
    throw new Error("Filter trigger button not found");
  }
  act(() => {
    button.dispatchEvent(new MouseEvent("click", { bubbles: true }));
  });
}

describe("UsageLogsViewVirtualized filter navigation", () => {
  beforeEach(() => {
    routerMocks.pushedHref = "";
    routerMocks.push.mockClear();
    searchParamMocks.value = new URLSearchParams();
    filterPropMocks.panel = undefined;
    filterPropMocks.table = undefined;
    filterPropMocks.controls = undefined;
    document.body.innerHTML = "";
  });

  it("applies every logs filter through the locale-aware dashboard route", () => {
    const { container, unmount } = renderUsageLogsView();

    clickButton(container, "apply all filters");

    expect(routerMocks.pushedHref).toBe(
      "/zh-CN/dashboard/logs?userId=2&keyId=3&providerId=4&sessionId=session-abc&startTime=1000&endTime=2000&statusCode=500&model=claude-sonnet&actualResponseModelMismatch=true&endpoint=%2Fv1%2Fmessages&minRetry=1&replayFilter=replay&conversionDirection=anthropic-messages%3Aopenai-chat&conversionFilter=failed"
    );

    unmount();
  });

  it("propagates the Replay URL filter to controls, stats, and table", () => {
    searchParamMocks.value = new URLSearchParams("replayFilter=non-replay");

    const { unmount } = renderUsageLogsView();

    expect(filterPropMocks.controls?.replayFilter).toBe("non-replay");
    expect(filterPropMocks.panel?.replayFilter).toBe("non-replay");
    expect(filterPropMocks.table?.replayFilter).toBe("non-replay");

    unmount();
  });

  it('treats replayFilter="all" as no statistics filter', () => {
    searchParamMocks.value = new URLSearchParams("replayFilter=all");

    const { container, unmount } = renderUsageLogsView();

    expect(filterPropMocks.controls?.replayFilter).toBe("all");
    expect(filterPropMocks.table?.replayFilter).toBe("all");
    expect(filterPropMocks.panel).toBeUndefined();
    expect(container.querySelector('[data-testid="usage-logs-stats-panel"]')).toBeNull();

    unmount();
  });

  it("propagates protocol conversion URL filters to controls, stats, and table", () => {
    searchParamMocks.value = new URLSearchParams(
      "conversionDirection=openai-chat:openai-responses&conversionFilter=loss"
    );

    const { unmount } = renderUsageLogsView();

    expect(filterPropMocks.controls?.conversionDirection).toBe("openai-chat:openai-responses");
    expect(filterPropMocks.controls?.conversionFilter).toBe("loss");
    expect(filterPropMocks.panel?.conversionDirection).toBe("openai-chat:openai-responses");
    expect(filterPropMocks.panel?.conversionFilter).toBe("loss");
    expect(filterPropMocks.table?.conversionDirection).toBe("openai-chat:openai-responses");
    expect(filterPropMocks.table?.conversionFilter).toBe("loss");

    unmount();
  });

  it("ignores invalid protocol conversion URL filters", () => {
    searchParamMocks.value = new URLSearchParams(
      "conversionDirection=openai-chat:openai-chat&conversionFilter=all"
    );

    const { unmount } = renderUsageLogsView();

    expect(filterPropMocks.controls?.conversionDirection).toBeUndefined();
    expect(filterPropMocks.controls?.conversionFilter).toBeUndefined();
    expect(filterPropMocks.panel).toBeUndefined();
    expect(filterPropMocks.table?.conversionDirection).toBeUndefined();
    expect(filterPropMocks.table?.conversionFilter).toBeUndefined();

    unmount();
  });

  it("applies exclude-200 status filter through the locale-aware dashboard route", () => {
    const { container, unmount } = renderUsageLogsView();

    clickButton(container, "apply exclude 200");

    expect(routerMocks.pushedHref).toBe("/zh-CN/dashboard/logs?statusCode=%21200");

    unmount();
  });

  it("resets logs filters through the locale-aware dashboard route", () => {
    const { container, unmount } = renderUsageLogsView();

    clickButton(container, "reset filters");

    expect(routerMocks.pushedHref).toBe("/zh-CN/dashboard/logs");

    unmount();
  });

  it("手动刷新清回首页（resetQueries）而不是 invalidate（后者会留下取不到的夹缝）", async () => {
    queryClientMock.resetQueries.mockClear();
    queryClientMock.invalidateQueries.mockClear();
    const { container, unmount } = renderUsageLogsView();

    const button = container.querySelector('[aria-label="logs.actions.refresh"]');
    expect(button).not.toBeNull();
    await act(async () => {
      button?.dispatchEvent(new MouseEvent("click", { bubbles: true }));
    });

    expect(queryClientMock.resetQueries).toHaveBeenCalledWith({ queryKey: ["usage-logs-batch"] });
    expect(queryClientMock.invalidateQueries).not.toHaveBeenCalled();

    unmount();
  });
});

function tableAction(container: HTMLElement, tableId: string, action: string): Element | null {
  return container.querySelector(`[data-testid="${tableId}"] [data-action="${action}"]`);
}

function lastOverviewQueryOptions() {
  return [...queryOptionsMocks.calls]
    .reverse()
    .find((options) => options.queryKey?.[0] === "overview-data");
}

describe("UsageLogsViewVirtualized 冻结与全屏一致性", () => {
  beforeEach(() => {
    searchParamMocks.value = new URLSearchParams("userId=7");
    filterPropMocks.tablePolling = [];
  });

  it("冻结只认当前展示的表格；详情打开也暂停；两张表都不自带轮询（单一引擎）", async () => {
    const { container, unmount } = renderUsageLogsView();
    expect(filterPropMocks.statsIntervalMs).toBe(STATS_REFRESH_INTERVAL_MS);

    // 内嵌表格翻历史 ⇒ 冻结；回顶 ⇒ 恢复。
    await actClick(tableAction(container, "virtualized-logs-table", "browsing"));
    expect(filterPropMocks.statsIntervalMs).toBe(0);
    await actClick(tableAction(container, "virtualized-logs-table", "idle"));
    expect(filterPropMocks.statsIntervalMs).toBe(STATS_REFRESH_INTERVAL_MS);

    // 详情打开期间冻结，关闭恢复（返回时正在看的那一行不被顶走）。
    await actClick(tableAction(container, "virtualized-logs-table", "details-open"));
    expect(filterPropMocks.statsIntervalMs).toBe(0);
    await actClick(tableAction(container, "virtualized-logs-table", "details-close"));
    expect(filterPropMocks.statsIntervalMs).toBe(STATS_REFRESH_INTERVAL_MS);

    // 进全屏：内嵌那份仍挂载，但它的滚动位置不再决定冻结态；全屏那份才决定。
    await actClick(container.querySelector('[aria-label="logs.actions.fullscreen"]'));
    expect(container.querySelector('[data-testid="fullscreen-table"]')).not.toBeNull();
    await actClick(tableAction(container, "virtualized-logs-table", "browsing"));
    expect(filterPropMocks.statsIntervalMs).toBe(STATS_REFRESH_INTERVAL_MS);
    await actClick(tableAction(container, "fullscreen-table", "browsing"));
    expect(filterPropMocks.statsIntervalMs).toBe(0);
    await actClick(tableAction(container, "fullscreen-table", "idle"));
    expect(filterPropMocks.statsIntervalMs).toBe(STATS_REFRESH_INTERVAL_MS);

    // 单一刷新引擎：两张表收到的都是 autoRefreshEnabled=false（轮询只在视图里那一份）。
    expect(filterPropMocks.tablePolling.length).toBeGreaterThanOrEqual(2);
    expect(new Set(filterPropMocks.tablePolling)).toEqual(new Set([false]));

    unmount();
  });
});

describe("UsageLogsViewVirtualized 全屏概览刷新", () => {
  beforeEach(() => {
    window.localStorage.clear();
    queryOptionsMocks.calls = [];
    searchParamMocks.value = new URLSearchParams();
    document.body.innerHTML = "";
  });

  it("跟随列表间隔，翻历史/开详情时暂停并保留已取到的数据", async () => {
    window.localStorage.setItem(
      "cch:logs-refresh:1",
      JSON.stringify({ mode: "pull", intervalMs: 5000 })
    );
    const { container, unmount } = renderUsageLogsView();

    await actClick(container.querySelector('[aria-label="logs.actions.fullscreen"]'));
    expect(lastOverviewQueryOptions()?.enabled).toBe(true);
    expect(lastOverviewQueryOptions()?.refetchInterval).toBe(5000);
    expect(container.textContent).toContain("12");
    expect(container.textContent).toContain("34");

    await actClick(tableAction(container, "fullscreen-table", "browsing"));
    expect(lastOverviewQueryOptions()?.enabled).toBe(true);
    expect(lastOverviewQueryOptions()?.refetchInterval).toBe(false);
    // 暂停只停轮询，不清空已取到的初次数据。
    expect(container.textContent).toContain("12");
    expect(container.textContent).toContain("34");

    await actClick(tableAction(container, "fullscreen-table", "idle"));
    expect(lastOverviewQueryOptions()?.refetchInterval).toBe(5000);

    await actClick(tableAction(container, "fullscreen-table", "details-open"));
    expect(lastOverviewQueryOptions()?.enabled).toBe(true);
    expect(lastOverviewQueryOptions()?.refetchInterval).toBe(false);

    unmount();
  });

  it("关闭自动刷新时仍取一次初次数据，只是不再轮询", async () => {
    window.localStorage.setItem(
      "cch:logs-refresh:1",
      JSON.stringify({ mode: "pull", intervalMs: 0 })
    );
    const { container, unmount } = renderUsageLogsView();

    await actClick(container.querySelector('[aria-label="logs.actions.fullscreen"]'));

    expect(lastOverviewQueryOptions()?.enabled).toBe(true);
    expect(lastOverviewQueryOptions()?.refetchInterval).toBe(false);

    unmount();
  });
});

describe("UsageLogsViewVirtualized height chain", () => {
  beforeEach(() => {
    searchParamMocks.value = new URLSearchParams();
    document.body.innerHTML = "";
  });

  it("passes the available height down to the logs card through a growable flex column", () => {
    const { container, unmount } = renderUsageLogsView();

    // 表格卡片上方的两层容器都必须能把「视口高减 header」的余量往下传，
    // 否则滚动体只能停在 600px 基线高度，大屏下方留下空白。
    const viewRoot = container.firstElementChild as HTMLElement | null;
    const card = container.querySelector('[data-testid="virtualized-logs-table"]')
      ?.parentElement as HTMLElement | null;

    expect(viewRoot).not.toBeNull();
    expect(card).not.toBeNull();
    for (const element of [viewRoot, card]) {
      expect(element?.className).toContain("flex-col");
      expect(element?.className).toContain("grow");
      expect(element?.className).toContain("shrink-0");
    }

    unmount();
  });

  it("手机宽度下页根禁止横向溢出，工具栏组可自然换行", () => {
    const { container, unmount } = renderUsageLogsView();
    const viewRoot = container.firstElementChild as HTMLElement | null;
    expect(viewRoot?.className).toContain("overflow-x-clip");
    expect(viewRoot?.className).toContain("min-w-0");
    const toolbarGroup = Array.from(container.querySelectorAll("div")).find(
      (element) =>
        element.className.includes("justify-between") && element.className.includes("flex-wrap")
    );
    expect(toolbarGroup).not.toBeUndefined();
    expect(toolbarGroup?.className).toContain("min-w-0");
    expect(
      container.querySelector('[data-testid="virtualized-logs-table"]')?.parentElement?.className
    ).toContain("min-w-0");
    unmount();
  });
});

describe("UsageLogsViewVirtualized collapsed-state quick user filter", () => {
  beforeEach(() => {
    routerMocks.pushedHref = "";
    routerMocks.push.mockClear();
    searchParamMocks.value = new URLSearchParams();
    collapsibleMocks.toggleOpen = undefined;
    usersActionMocks.searchUsersForFilter.mockClear();
    document.body.innerHTML = "";
  });

  it("navigates on user change, keeping other filters and dropping page and keyId", async () => {
    searchParamMocks.value = new URLSearchParams("userId=1&keyId=3&providerId=4&page=3");

    const { container, unmount } = renderUsageLogsView();
    // 带筛选条件时面板默认展开，先收起才会露出快捷用户下拉
    clickFilterTrigger(container);
    await flushUserLoad();

    expect(findQuickUserTrigger(container)).not.toBeNull();
    await openQuickUser(container);

    expect(
      Array.from(container.querySelectorAll("[cmdk-item]")).map((item) =>
        (item.textContent || "").trim()
      )
    ).toEqual(["logs.filters.allUsers", "alice", "bob"]);

    await clickQuickUserItem(container, "alice");

    expect(routerMocks.pushedHref).toBe("/zh-CN/dashboard/logs?userId=7&providerId=4");
    expect(routerMocks.pushedHref).not.toContain("keyId");
    expect(routerMocks.pushedHref).not.toContain("page");

    unmount();
  });

  it("searches users remotely by keyword and navigates to the picked result", async () => {
    searchParamMocks.value = new URLSearchParams("keyId=3&providerId=4&page=2");

    const { container, unmount } = renderUsageLogsView();
    clickFilterTrigger(container);
    await flushUserLoad();
    await openQuickUser(container);
    usersActionMocks.searchUsersForFilter.mockResolvedValueOnce({
      ok: true,
      data: [{ id: 42, name: "carol" }],
    });
    await searchQuickUser(container, "carol");

    expect(usersActionMocks.searchUsersForFilter).toHaveBeenLastCalledWith("carol");

    await clickQuickUserItem(container, "carol");

    expect(routerMocks.pushedHref).toBe("/zh-CN/dashboard/logs?userId=42&providerId=4");
    expect(routerMocks.pushedHref).not.toContain("keyId");
    expect(routerMocks.pushedHref).not.toContain("page");

    unmount();
  });

  it("shows the no-match empty state when the keyword matches nobody", async () => {
    const { container, unmount } = renderUsageLogsView();
    await flushUserLoad();
    await openQuickUser(container);
    usersActionMocks.searchUsersForFilter.mockResolvedValueOnce({ ok: true, data: [] });
    await searchQuickUser(container, "nobody");

    expect(container.textContent).toContain("logs.filters.noUserFound");
    // 空结果不阻塞工具栏：触发钮仍在，且仍可切回全部用户。
    expect(findQuickUserTrigger(container)).not.toBeNull();
    expect(container.textContent).toContain("logs.filters.allUsers");

    unmount();
  });

  it("clears userId and keyId when switching back to all users", async () => {
    searchParamMocks.value = new URLSearchParams("userId=7&keyId=3&model=claude-sonnet");

    const { container, unmount } = renderUsageLogsView();
    clickFilterTrigger(container);
    await flushUserLoad();
    await openQuickUser(container);

    await clickQuickUserItem(container, "logs.filters.allUsers");

    expect(routerMocks.pushedHref).toBe("/zh-CN/dashboard/logs?model=claude-sonnet");
    expect(routerMocks.pushedHref).not.toContain("keyId");

    unmount();
  });

  it("hides the quick user filter once the filter panel is expanded", () => {
    const { container, unmount } = renderUsageLogsView();

    expect(findQuickUserTrigger(container)).not.toBeNull();

    clickFilterTrigger(container);

    expect(findQuickUserTrigger(container)).toBeNull();

    unmount();
  });

  it("renders nothing for non-admin users", () => {
    const { container, unmount } = renderUsageLogsView({ isAdmin: false });

    expect(findQuickUserTrigger(container)).toBeNull();

    unmount();
  });

  it("keeps the all-users option when the user list fails to load", async () => {
    usersActionMocks.searchUsersForFilter.mockResolvedValueOnce({
      ok: false,
      error: "users unavailable",
    });

    const { container, unmount } = renderUsageLogsView();
    await flushUserLoad();

    expect(findQuickUserTrigger(container)).not.toBeNull();

    await openQuickUser(container);

    expect(container.textContent).toContain("logs.error.loadFailed");
    expect(
      Array.from(container.querySelectorAll("[cmdk-item]")).map((item) =>
        (item.textContent || "").trim()
      )
    ).toEqual(["logs.filters.allUsers"]);

    unmount();
  });
});
