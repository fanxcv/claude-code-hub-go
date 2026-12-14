/**
 * @vitest-environment happy-dom
 */
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { NextIntlClientProvider } from "next-intl";
import { act, type ReactNode, useSyncExternalStore } from "react";
import { createRoot } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";
import SettingsPricesPage from "@/app/[locale]/settings/prices/page";
import type { ModelPrice } from "@/types/model-price";
import { loadMessages } from "./test-messages";

vi.unmock("@/lib/api-client/v1/actions/model-prices");
vi.mock("@/components/section", () => ({
  Section: ({ children, actions }: { children: ReactNode; actions: ReactNode }) => (
    <>
      {actions}
      {children}
    </>
  ),
}));
const notifications = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn() }));
vi.mock("sonner", () => ({ toast: notifications }));
vi.mock("@/components/ui-session-gate", () => ({
  UiSessionGate: ({ children }: { children: ReactNode }) => children,
}));
vi.mock("@/app/[locale]/settings/_components/settings-page-header", () => ({
  SettingsPageHeader: () => null,
}));
vi.mock("@/app/[locale]/settings/prices/_components/upload-price-dialog", () => ({
  UploadPriceDialog: () => null,
}));
vi.mock("next/navigation", () => ({
  useRouter: () => ({ refresh: vi.fn() }),
  usePathname: () => location.pathname,
  useSearchParams: () =>
    new URLSearchParams(
      useSyncExternalStore(
        (notify) => {
          window.addEventListener("popstate", notify);
          return () => window.removeEventListener("popstate", notify);
        },
        () => location.search
      )
    ),
}));

function setReactInputValue(input: HTMLInputElement, value: string) {
  const prototype = Object.getPrototypeOf(input) as HTMLInputElement;
  const descriptor = Object.getOwnPropertyDescriptor(prototype, "value");
  descriptor?.set?.call(input, value);
  input.dispatchEvent(new Event("input", { bubbles: true }));
  input.dispatchEvent(new Event("change", { bubbles: true }));
}

/** 过滤出 分页请求 */
function priceCalls(fetchMock: ReturnType<typeof vi.fn>): string[] {
  return fetchMock.mock.calls
    .map((call) => String(call[0]))
    .filter((url) => url.startsWith("/api/v1/model-prices"));
}

describe("PriceList: 交互与数据刷新", () => {
  const messages = loadMessages();
  const now = new Date("2026-01-01T00:00:00.000Z");

  const baseModel: ModelPrice = {
    id: 1,
    modelName: "base-model",
    priceData: {
      mode: "chat",
      display_name: "Base Model",
      litellm_provider: "openai",
      input_cost_per_token: 0.000001,
      output_cost_per_token: 0.000002,
      supports_prompt_caching: false,
    },
    source: "litellm",
    createdAt: now,
    updatedAt: now,
  };

  const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
    const url = new URL(String(input), location.href);
    if (url.pathname === "/api/prices/vendors") {
      return Response.json({
        ok: true,
        data: { vendors: [{ vendor: "openai", name: "OpenAI", modelCount: 10 }] },
      });
    }
    if (url.pathname === "/api/v1/auth/csrf") return Response.json({ csrfToken: "test" });
    if (url.pathname.endsWith(":syncLitellmCheck"))
      return Response.json({ hasConflicts: false, conflicts: [] });
    if (url.pathname.endsWith(":syncLitellm"))
      return Response.json({
        added: ["new"],
        updated: [],
        unchanged: [],
        failed: ["failed-model"],
      });
    const page = Number(url.searchParams.get("page"));
    return Response.json({
      items: [page === 2 ? { ...baseModel, modelName: "page-2-model" } : baseModel],
      total: 60,
      page,
      pageSize: 50,
    });
  });
  let root: ReturnType<typeof createRoot>;
  let queryClient: QueryClient;
  beforeEach(() => {
    vi.useFakeTimers();
    vi.stubGlobal("fetch", fetchMock);
    fetchMock.mockClear();
    document.body.innerHTML = "<div></div>";
    root = createRoot(document.body.firstElementChild!);
    queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false, gcTime: Infinity } },
    });
    // Next 在浏览器中把原生 history 写入同步给 useSearchParams。
    const replace = history.replaceState.bind(history);
    vi.spyOn(history, "replaceState").mockImplementation((...args) => {
      replace(...args);
      window.dispatchEvent(new Event("popstate"));
    });
  });
  afterEach(() => {
    act(() => root.unmount());
    queryClient.clear();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
    vi.useRealTimers();
  });

  async function flushPromises() {
    await vi.advanceTimersByTimeAsync(5);
  }
  async function mount(query = "") {
    history.replaceState(null, "", `/settings/prices?${query}`);
    await act(async () => {
      root.render(
        <QueryClientProvider client={queryClient}>
          <NextIntlClientProvider locale="en" messages={messages} timeZone="UTC">
            <SettingsPricesPage />
          </NextIntlClientProvider>
        </QueryClientProvider>
      );
    });
    await act(flushPromises);
    await act(flushPromises);
    expect(priceCalls(fetchMock)).toHaveLength(1);
    fetchMock.mockClear();
  }
  test("同步连点只写一次，部分失败不报全成功，并重取当前分页", async () => {
    await mount("vendor=openai");
    const sync = document.querySelector("button:has(.lucide-refresh-cw)");
    expect(sync).toBeTruthy();
    await act(async () => {
      for (let i = 0; i < 2; i++) sync?.dispatchEvent(new MouseEvent("click", { bubbles: true }));
      await flushPromises();
    });
    const requests = priceCalls(fetchMock);
    expect(requests.filter((url) => url.endsWith(":syncLitellm"))).toHaveLength(1);
    expect(requests.filter((url) => url.includes("vendor=openai"))).toHaveLength(1);
    expect(notifications.error).toHaveBeenCalledWith(
      expect.any(String),
      expect.objectContaining({ description: expect.stringContaining("failed-model") })
    );
    expect(notifications.success).not.toHaveBeenCalled();
  });

  test("点击筛选按钮应触发拉取，并携带对应 query 参数", async () => {
    await mount("pageSize=20");

    // 等待 vendors 列表加载后按钮渲染
    await act(async () => {
      await flushPromises();
      await flushPromises();
    });

    const openaiFilter = Array.from(document.querySelectorAll("button")).find((el) =>
      (el.textContent || "").includes("OpenAI")
    );
    expect(openaiFilter).toBeTruthy();

    await act(async () => {
      openaiFilter?.dispatchEvent(new MouseEvent("click", { bubbles: true }));
      await flushPromises();
      await flushPromises();
    });

    expect(priceCalls(fetchMock).length).toBe(1);
    const firstUrl = priceCalls(fetchMock)[0];
    expect(firstUrl).toContain("vendor=openai");

    await act(async () => {
      openaiFilter?.dispatchEvent(new MouseEvent("click", { bubbles: true }));
      await flushPromises();
      await flushPromises();
    });

    expect(priceCalls(fetchMock).length).toBe(2);
    const secondUrl = priceCalls(fetchMock)[1];
    expect(secondUrl).not.toContain("vendor=openai");
  });
  test("点击 All 应清空筛选并触发拉取", async () => {
    await mount("vendor=openai");

    const allFilter = Array.from(document.querySelectorAll("button")).find((el) =>
      (el.textContent || "").trim().toLowerCase().startsWith("all")
    );
    expect(allFilter).toBeTruthy();

    await act(async () => {
      allFilter?.dispatchEvent(new MouseEvent("click", { bubbles: true }));
      await flushPromises();
      await flushPromises();
    });

    await act(flushPromises);
    expect(priceCalls(fetchMock)).toHaveLength(1);
    const url = priceCalls(fetchMock)[0];
    expect(url).not.toContain("vendor=openai");
  });
  test("分页：点击 Next 应请求下一页并更新页面数据", async () => {
    await mount("");

    const nextButton = Array.from(document.querySelectorAll("button")).find((el) =>
      el.textContent?.includes("Next")
    ) as HTMLButtonElement | undefined;
    expect(nextButton).toBeTruthy();
    expect(nextButton?.disabled).toBe(false);

    await act(async () => {
      nextButton?.dispatchEvent(new MouseEvent("click", { bubbles: true }));
      await flushPromises();
      await flushPromises();
    });

    await act(flushPromises);
    expect(priceCalls(fetchMock)).toHaveLength(1);
    const url = priceCalls(fetchMock)[0];
    expect(url).toContain("page=2");

    expect(document.body.textContent).toContain("page-2-model");
  });
  test("页面大小：切换 pageSize 应重新计算页码并重新请求", async () => {
    await mount("page=3&pageSize=20");

    const trigger = document.querySelector(
      "[data-slot='select-trigger']"
    ) as HTMLButtonElement | null;
    expect(trigger).toBeTruthy();

    await act(async () => {
      trigger?.dispatchEvent(new MouseEvent("click", { bubbles: true }));
      await flushPromises();
      await flushPromises();
    });

    const option = Array.from(document.querySelectorAll("[data-slot='select-item']")).find(
      (el) => (el.textContent || "").trim() === "50"
    );
    expect(option).toBeTruthy();

    await act(async () => {
      option?.dispatchEvent(new MouseEvent("click", { bubbles: true }));
      await flushPromises();
      await flushPromises();
    });

    await act(flushPromises);
    expect(priceCalls(fetchMock)).toHaveLength(1);
    const url = priceCalls(fetchMock)[0];
    expect(url).toContain("pageSize=50");
    expect(url).toContain("page=2");
  });
  test("搜索：输入后防抖触发请求，且应重置到第一页", async () => {
    await mount("page=2");

    const searchInput = Array.from(document.querySelectorAll("input")).find(
      (el) => (el as HTMLInputElement).placeholder === "Search model name..."
    ) as HTMLInputElement | undefined;
    expect(searchInput).toBeTruthy();

    await act(async () => {
      setReactInputValue(searchInput!, "gpt");
    });

    await act(async () => {
      vi.advanceTimersByTime(600);
    });

    await act(async () => {
      await Promise.resolve();
      await Promise.resolve();
    });

    await act(flushPromises);
    expect(priceCalls(fetchMock)).toHaveLength(1);
    const url = priceCalls(fetchMock)[0];
    expect(url).toContain("search=gpt");
    expect(url).toContain("page=1");
  });
  test("price-data-updated 事件应触发刷新请求", async () => {
    await mount("source=cloud&vendor=openai");

    await act(async () => {
      window.dispatchEvent(new Event("price-data-updated"));
      await flushPromises();
      await flushPromises();
    });

    expect(priceCalls(fetchMock)).toHaveLength(1);
  });
  test("分页失败不退回整表，URL 回退不会被旧搜索覆盖", async () => {
    await mount("search=old");
    fetchMock.mockRejectedValueOnce(new Error("unavailable"));
    await act(async () => {
      history.replaceState(null, "", "?search=new&source=manual&pageSize=200");
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(700);
    });
    expect(priceCalls(fetchMock)).toHaveLength(1);
    expect(priceCalls(fetchMock)[0]).toContain("search=new");
    expect(priceCalls(fetchMock)[0]).toContain("pageSize=50");
    expect(priceCalls(fetchMock)[0]).toContain("source=manual");
    expect(location.search).toContain("search=new");
  });
});
