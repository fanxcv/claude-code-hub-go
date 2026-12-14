/**
 * @vitest-environment happy-dom
 *
 * 回归钉子：用户管理页「查人 -> 管 key -> 返回」这一趟不得从头再来。
 *
 * 静态导出下页面没有服务端回填：从某条 key 的使用记录返回时 `users-page-client` 会重挂。
 * 查询条件若只存在 `useState`，重挂即清空，用户得重新搜一遍人、重新展开行。这里钉住
 * 重挂后搜索词与（同一 queryKey 带来的）已取页都还在，且重挂只补一次首页请求。
 */
import type { ReactNode } from "react";
import { act } from "react";
import { createRoot } from "react-dom/client";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";
import { UsersPageClient } from "@/app/[locale]/dashboard/users/users-page-client";
import { getSystemSettings } from "@/lib/api-client/v1/actions/system-config";

vi.mock("next-intl", () => ({
  useTranslations: () => (key: string) => key,
}));

const usersActions = vi.hoisted(() => ({
  getUsers: vi.fn(),
  getUsersBatchCore: vi.fn(),
  getUsersUsageBatch: vi.fn(),
  getAllUserTags: vi.fn(),
  getAllUserKeyGroups: vi.fn(),
  getUserAllLimitUsage: vi.fn(),
}));

vi.mock("@/lib/api-client/v1/actions/users", () => usersActions);

vi.mock("@/lib/api-client/v1/actions/system-config", () => ({
  getSystemSettings: vi.fn(),
}));

vi.mock("@/app/[locale]/dashboard/_components/user/user-management-table", () => ({
  UserManagementTable: () => <div data-testid="user-table" />,
}));

vi.mock("@/app/[locale]/dashboard/_components/user/create-user-dialog", () => ({
  CreateUserDialog: () => null,
}));

vi.mock("@/app/[locale]/dashboard/_components/user/add-key-dialog", () => ({
  AddKeyDialog: () => null,
}));

vi.mock("@/app/[locale]/dashboard/_components/user/batch-edit/batch-edit-dialog", () => ({
  BatchEditDialog: () => null,
}));

const currentUser = { id: 1, name: "root", role: "admin" as const };

let queryClient: QueryClient;

function renderPage() {
  const container = document.createElement("div");
  document.body.appendChild(container);
  const root = createRoot(container);

  act(() => {
    root.render(
      <QueryClientProvider client={queryClient}>
        <UsersPageClient currentUser={currentUser} />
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

function searchInput(container: HTMLElement) {
  const input = container.querySelector(
    'input[placeholder="toolbar.searchPlaceholder"]'
  ) as HTMLInputElement | null;
  if (!input) throw new Error("search input not found");
  return input;
}

function typeSearch(input: HTMLInputElement, term: string) {
  const setter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, "value")?.set;
  if (!setter) throw new Error("missing native input value setter");
  act(() => {
    setter.call(input, term);
    input.dispatchEvent(new Event("input", { bubbles: true }));
  });
}

async function flush() {
  for (let round = 0; round < 4; round += 1) {
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 0));
    });
  }
}

/** 搜索词走 300ms 防抖，请求要等它落地才发。 */
async function waitForDebounce() {
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 350));
  });
  await flush();
}

function lastSearchTerm() {
  const calls = usersActions.getUsersBatchCore.mock.calls;
  return calls[calls.length - 1]?.[0]?.searchTerm;
}

beforeEach(() => {
  vi.mocked(getSystemSettings).mockResolvedValue({ currencyDisplay: "USD" } as never);
  usersActions.getUsers.mockReset().mockResolvedValue([]);
  usersActions.getUsersBatchCore
    .mockReset()
    .mockResolvedValue({ ok: true, data: { users: [], nextCursor: null, hasMore: false } });
  usersActions.getUsersUsageBatch.mockReset().mockResolvedValue({ ok: true, data: {} });
  usersActions.getAllUserTags.mockReset().mockResolvedValue({ ok: true, data: [] });
  usersActions.getAllUserKeyGroups.mockReset().mockResolvedValue({ ok: true, data: [] });
  queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false, refetchOnWindowFocus: false } },
  });
});

afterEach(() => {
  queryClient.clear();
});

describe("用户管理页查询条件跨重挂载保留", () => {
  test("重挂后搜索词与已取页仍在，且只补首页请求", async () => {
    const first = renderPage();
    await flush();
    expect(usersActions.getUsersBatchCore).toHaveBeenCalledTimes(1);
    expect(lastSearchTerm()).toBeUndefined();

    typeSearch(searchInput(first.container), "alice");
    await waitForDebounce();

    expect(searchInput(first.container).value).toBe("alice");
    expect(lastSearchTerm()).toBe("alice");
    const callsBeforeUnmount = usersActions.getUsersBatchCore.mock.calls.length;
    first.unmount();

    const second = renderPage();
    await flush();

    // 搜索框是被还原的，不是空框重来。
    expect(searchInput(second.container).value).toBe("alice");
    // 同一 queryKey：缓存里的首页直接复用，只补一次（不重建整条列表）。
    expect(lastSearchTerm()).toBe("alice");
    expect(usersActions.getUsersBatchCore.mock.calls.length).toBe(callsBeforeUnmount + 1);

    second.unmount();
  });

  test("清空搜索后重挂不再带着旧搜索词去请求", async () => {
    const first = renderPage();
    await flush();
    typeSearch(searchInput(first.container), "alice");
    await waitForDebounce();
    typeSearch(searchInput(first.container), "");
    await waitForDebounce();
    first.unmount();

    const second = renderPage();
    await flush();

    expect(searchInput(second.container).value).toBe("");
    expect(lastSearchTerm()).toBeUndefined();
    second.unmount();
  });
});
