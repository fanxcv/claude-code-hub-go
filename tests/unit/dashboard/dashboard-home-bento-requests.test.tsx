/**
 * @vitest-environment happy-dom
 *
 * 回归钉子：首页 bento 的「首屏只抢概览」「榜单延迟」「局部重试」。
 *
 *  1. 榜单在下半屏，不得与首屏概览同批发出：概览落定（成功或失败）之前零请求。
 *  2. 概览失败不得把指标显示成一排 0（那会被读成真实数据）：就地出重试，只重取概览；
 *     榜单此时仍要放行，不能因为概览失败而永久不取。
 *  3. 榜单失败不得退化成「暂无数据」：只重取那一张卡。
 */
import fs from "node:fs";
import path from "node:path";
import type { ReactNode } from "react";
import { act } from "react";
import { createRoot } from "react-dom/client";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { NextIntlClientProvider } from "next-intl";
import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";
import { DashboardBento } from "@/app/[locale]/dashboard/_components/bento/dashboard-bento";
import type { OverviewData } from "@/lib/api-client/v1/actions/overview";

vi.mock("@/i18n/routing", () => ({
  usePathname: () => "/dashboard",
  useRouter: () => ({ push: vi.fn(), replace: vi.fn() }),
}));

const overviewMocks = vi.hoisted(() => ({
  getOverviewData: vi.fn(),
}));
vi.mock("@/lib/api-client/v1/actions/overview", () => overviewMocks);

vi.mock("@/lib/api-client/v1/actions/active-sessions", () => ({
  getActiveSessions: vi.fn().mockResolvedValue({ ok: true, data: [] }),
}));

vi.mock("@/lib/api-client/v1/actions/statistics", () => ({
  getUserStatistics: vi.fn().mockResolvedValue({
    ok: true,
    data: { chartData: [], users: [], timeRange: "today", resolution: "hour", mode: "users" },
  }),
}));

vi.mock("@/app/[locale]/dashboard/_components/bento/statistics-chart-card", () => ({
  StatisticsChartCard: () => <div data-testid="statistics-chart-card" />,
}));

vi.mock("@/app/[locale]/dashboard/_components/bento/live-sessions-panel", () => ({
  LiveSessionsPanel: () => <div data-testid="live-sessions-panel" />,
}));

const messages = Object.fromEntries(
  ["customs", "dashboard", "common"].map((name) => [
    name,
    JSON.parse(fs.readFileSync(path.join(process.cwd(), `messages/en/${name}.json`), "utf8")),
  ])
);

const overviewData: OverviewData = {
  concurrentSessions: 2,
  todayRequests: 12,
  todayCost: 1.23,
  avgResponseTime: 456,
  todayErrorRate: 0.1,
  yesterdaySamePeriodRequests: 10,
  yesterdaySamePeriodCost: 1.01,
  yesterdaySamePeriodAvgResponseTime: 500,
  recentMinuteRequests: 3,
};

function renderBento() {
  const container = document.createElement("div");
  document.body.appendChild(container);
  const root = createRoot(container);
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false, refetchOnWindowFocus: false } },
  });

  act(() => {
    root.render(
      <QueryClientProvider client={queryClient}>
        <NextIntlClientProvider locale="en" messages={messages} timeZone="UTC">
          <DashboardBento
            isAdmin={true}
            currencyCode="USD"
            allowGlobalUsageView={false}
            enableHighConcurrencyMode={false}
          />
        </NextIntlClientProvider>
      </QueryClientProvider>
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

const leaderboardCalls = () =>
  (globalThis.fetch as unknown as ReturnType<typeof vi.fn>).mock.calls
    .map((call) => String(call[0]))
    .filter((url) => url.includes("/api/leaderboard"));

function retryButtons(container: HTMLElement) {
  return Array.from(container.querySelectorAll("button")).filter(
    (button) => button.textContent === "Retry"
  );
}

/** 取某张榜单卡（含标题）的文本，用于确认失败只落在该卡。 */
function cardText(container: HTMLElement, title: string) {
  const heading = Array.from(container.querySelectorAll("h4")).find(
    (element) => element.textContent === title
  );
  return heading?.parentElement?.parentElement?.textContent ?? "";
}

function click(element: Element) {
  act(() => {
    element.dispatchEvent(new MouseEvent("click", { bubbles: true }));
  });
}

async function flushPromises() {
  // 失败路径（react-query 的错误通知）比成功路径多一跳，逐轮让步直到稳定。
  for (let round = 0; round < 5; round += 1) {
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 0));
    });
  }
}

beforeEach(() => {
  overviewMocks.getOverviewData.mockReset();
  vi.stubGlobal(
    "fetch",
    vi.fn(async () => ({ ok: true, json: async () => [] }))
  );
});

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("DashboardBento 首屏取数次序", () => {
  test("概览未落定时不取榜单，落定后才取三条", async () => {
    let resolveOverview: (value: { ok: true; data: OverviewData }) => void = () => {};
    overviewMocks.getOverviewData.mockReturnValue(
      new Promise<{ ok: true; data: OverviewData }>((resolve) => {
        resolveOverview = resolve;
      })
    );

    const { unmount } = renderBento();
    await flushPromises();
    expect(leaderboardCalls()).toHaveLength(0);

    await act(async () => {
      resolveOverview({ ok: true, data: overviewData });
    });
    await flushPromises();

    expect(leaderboardCalls()).toHaveLength(3);
    expect(leaderboardCalls().join("|")).toContain("scope=user");
    expect(leaderboardCalls().join("|")).toContain("scope=provider");
    expect(leaderboardCalls().join("|")).toContain("scope=model");

    unmount();
  });

  test("概览失败时就地重试且不显示一排气泡 0；榜单仍放行", async () => {
    overviewMocks.getOverviewData.mockRejectedValue(new Error("boom"));

    const { container, unmount } = renderBento();
    await flushPromises();

    const retries = retryButtons(container);
    expect(retries).toHaveLength(1);
    // 失败不能伪装成「今日请求 0 / 成本 $0.00」。
    expect(container.textContent).not.toContain("Today's Requests");
    // 概览失败也不许把榜单锁死。
    expect(leaderboardCalls()).toHaveLength(3);

    overviewMocks.getOverviewData.mockResolvedValue({ ok: true, data: overviewData });
    click(retries[0]);
    await flushPromises();

    expect(overviewMocks.getOverviewData).toHaveBeenCalledTimes(2);
    expect(container.textContent).toContain("Today's Requests");

    unmount();
  });

  test("单张榜单失败只重取该卡，不显示「暂无数据」", async () => {
    overviewMocks.getOverviewData.mockResolvedValue({ ok: true, data: overviewData });
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string) => ({
        ok: !String(url).includes("scope=provider"),
        json: async () => [],
      }))
    );

    const { container, unmount } = renderBento();
    await flushPromises();

    const retries = retryButtons(container);
    expect(retries).toHaveLength(1);
    expect(cardText(container, "Provider Rankings")).toContain("Fetch failed");
    expect(cardText(container, "Provider Rankings")).not.toContain("No data");

    click(retries[0]);
    await flushPromises();

    const providerCalls = leaderboardCalls().filter((url) => url.includes("scope=provider"));
    expect(providerCalls).toHaveLength(2);
    expect(leaderboardCalls().filter((url) => url.includes("scope=user"))).toHaveLength(1);

    unmount();
  });
});
