/**
 * @vitest-environment happy-dom
 *
 * 回归钉子：用户管理表格的「行展开态」必须跨子树重挂载存活。
 *
 * 历史背景：对该用户 key 做新增 / 编辑保存 / 删除后，router.refresh() 会重建路由段，
 * 表格组件被卸载后重挂（本用例用 unmount + 重新 render 模拟同一效果）。若展开态只存在 useState
 * 里，重挂即被初始化器重置，表现为「操作完 key 后用户行自动收起，每次都要重新点开」。
 *
 * 反向也钉住：收起态同样必须存活，避免用「一律展开」糊过去。
 */
import type { ReactNode } from "react";
import { act } from "react";
import { createRoot } from "react-dom/client";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { afterEach, describe, expect, it, vi } from "vitest";
import { UserManagementTable } from "@/app/[locale]/dashboard/_components/user/user-management-table";
import type { User, UserDisplay } from "@/types/user";

vi.mock("next-intl", () => ({
  useTranslations: () => (key: string) => key,
  useLocale: () => "zh-CN",
}));

const routerMocks = vi.hoisted(() => ({ refresh: vi.fn(), push: vi.fn(), replace: vi.fn() }));
vi.mock("next/navigation", () => ({
  useRouter: () => routerMocks,
}));

vi.mock("@/app/[locale]/dashboard/_components/user/key-row-item", () => ({
  KeyRowItem: ({
    keyData,
    onEdit,
  }: {
    keyData: { id: number; name: string };
    onEdit: () => void;
  }) => (
    <button type="button" data-testid={`edit-key-${keyData.id}`} onClick={onEdit}>
      {keyData.name}
    </button>
  ),
}));

vi.mock("@/app/[locale]/dashboard/_components/user/edit-key-dialog", () => ({
  EditKeyDialog: ({ open, onSuccess }: { open: boolean; onSuccess: () => void }) =>
    open ? (
      <button type="button" data-testid="save-key" onClick={onSuccess}>
        save
      </button>
    ) : null,
}));

vi.mock("@/i18n/routing", () => ({
  Link: ({ children }: { children: ReactNode }) => children,
  useRouter: () => routerMocks,
}));

// 虚拟列表依赖元素测量与 ResizeObserver，happy-dom 下不渲染任何行；钉住只渲染首行。
vi.mock("@tanstack/react-virtual", () => ({
  useVirtualizer: () => ({
    getVirtualItems: () => [{ index: 0, size: 52, start: 0 }],
    getTotalSize: () => 52,
    measureElement: () => {},
    scrollToOffset: () => {},
  }),
}));

const translations = {
  table: {
    columns: {
      username: "username",
      note: "note",
      expiresAt: "expiresAt",
      expiresAtHint: "expiresAtHint",
      limitRpm: "limitRpm",
      limit5h: "limit5h",
      limitDaily: "limitDaily",
      limitWeekly: "limitWeekly",
      limitMonthly: "limitMonthly",
      limitTotal: "limitTotal",
      limitSessions: "limitSessions",
    },
    keyRow: { fields: {}, actions: {}, status: {} },
    expand: "expand",
    collapse: "collapse",
    noKeys: "noKeys",
    defaultGroup: "defaultGroup",
  },
  editDialog: {},
  actions: {
    edit: "edit",
    status: "status",
    details: "details",
    logs: "logs",
    delete: "delete",
  },
} as never;

const currentUser = { id: 9, role: "admin" } as User;

const users = [
  { id: 1, name: "alice", role: "user", rpm: null, dailyQuota: null, isEnabled: true, keys: [] },
] as UserDisplay[];

describe("UserManagementTable 行展开态跨重挂载保留", () => {
  let container: HTMLDivElement | null = null;
  let root: ReturnType<typeof createRoot> | null = null;

  function mount(displayUsers = users) {
    container = document.createElement("div");
    document.body.appendChild(container);
    root = createRoot(container);
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    act(() => {
      root!.render(
        <QueryClientProvider client={queryClient}>
          <UserManagementTable
            users={displayUsers}
            currentUser={currentUser}
            translations={translations}
          />
        </QueryClientProvider>
      );
    });
  }

  function unmount() {
    if (root) act(() => root!.unmount());
    if (container) container.remove();
    root = null;
    container = null;
  }

  // 表格行是首个带显式 role=button 且带 aria-expanded 的元素
  const row = () => container!.querySelector('[role="button"][aria-expanded]') as HTMLElement;
  const clickRow = () => act(() => row().dispatchEvent(new MouseEvent("click", { bubbles: true })));

  afterEach(unmount);

  it("展开后重挂载仍展开，收起后重挂载仍收起", () => {
    mount();
    expect(row().getAttribute("aria-expanded")).toBe("false");

    clickRow();
    expect(row().getAttribute("aria-expanded")).toBe("true");

    // 模拟 router.refresh() 造成的卸载重挂
    unmount();
    mount();
    expect(row().getAttribute("aria-expanded")).toBe("true");

    clickRow();
    expect(row().getAttribute("aria-expanded")).toBe("false");

    unmount();
    mount();
    expect(row().getAttribute("aria-expanded")).toBe("false");
  });

  it("保存 Key 只关闭编辑框，不刷新路由或丢失展开与滚动位置", async () => {
    routerMocks.refresh.mockClear();
    mount([
      {
        ...users[0],
        keys: [
          {
            id: 10,
            name: "key-1",
            maskedKey: "sk-test-mask",
            canReveal: false,
            canCopy: false,
            expiresAt: "",
            status: "enabled",
            todayUsage: 0,
            todayCallCount: 0,
            todayTokens: 0,
            lastUsedAt: null,
            lastProviderName: null,
            modelStats: [],
            createdAt: new Date("2026-01-01T00:00:00Z"),
            createdAtFormatted: "2026-01-01",
            canLoginWebUi: true,
            limit5hUsd: null,
            limit5hResetMode: "rolling",
            limitDailyUsd: null,
            dailyResetMode: "fixed",
            dailyResetTime: "00:00",
            limitWeeklyUsd: null,
            limitMonthlyUsd: null,
            limitConcurrentSessions: 0,
          },
        ],
      },
    ]);
    clickRow();
    const expandedRow = row();
    const scroller = container!.querySelector(".overflow-y-auto") as HTMLDivElement;
    expect(scroller).not.toBeNull();
    scroller.scrollTop = 80;

    await act(async () => {
      container!.querySelector<HTMLButtonElement>('[data-testid="edit-key-10"]')!.click();
    });
    expect(container!.querySelector('[data-testid="save-key"]')).not.toBeNull();
    await act(async () => {
      container!.querySelector<HTMLButtonElement>('[data-testid="save-key"]')!.click();
    });

    expect(routerMocks.refresh).not.toHaveBeenCalled();
    expect(container!.querySelector('[data-testid="save-key"]')).toBeNull();
    expect(row()).toBe(expandedRow);
    expect(row().getAttribute("aria-expanded")).toBe("true");
    expect(scroller.scrollTop).toBe(80);
    expect(container!.querySelector('[data-testid="edit-key-10"]')).not.toBeNull();
  });
});
