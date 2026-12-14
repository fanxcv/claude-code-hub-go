/**
 * @vitest-environment happy-dom
 *
 * 供应商页高频交互的三条闭环（P1 范围一致 / 批测部分失败 / 行内与组内测试入口）：
 *
 * - 勾选范围按「当前可见」运算：筛选后全选/反选不得静默丢弃或覆盖被隐藏的勾选；
 * - 批量预览与提交必须解析同一份「全量有效选择」，且显式告知隐藏数量；
 * - 批量测试逐项呈现，部分失败不得被当成全部成功；
 * - 行内与组内的测试入口复用同一个 BatchTestDialog，且只带被点的那一份 ID。
 */

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { NextIntlClientProvider } from "next-intl";
import { type ReactNode, act } from "react";
import { createRoot } from "react-dom/client";
import { beforeEach, describe, expect, test, vi } from "vitest";
import type { ProviderDisplay } from "@/types/provider";
import enMessages from "../../../messages/en";

const captured = vi.hoisted(() => ({
  batchDialog: {
    selectedProviderIds: new Set<number>(),
    providers: [] as ProviderDisplay[],
  },
  batchTest: {
    open: false,
    providers: [] as ProviderDisplay[],
  },
  testProviderById: vi.fn(),
}));

// ---------------------------------------------------------------------------
// Mocks -- 只保留被测接线，其余重组件替身
// ---------------------------------------------------------------------------

vi.mock("@/lib/hooks/use-debounce", () => ({
  useDebounce: (value: string, _delay: number) => value,
}));

vi.mock("@/lib/api-client/v1/actions/providers", () => ({
  testProviderById: captured.testProviderById,
}));

vi.mock("@/app/[locale]/settings/providers/_components/batch-edit", () => ({
  ProviderBatchToolbar: ({
    isMultiSelectMode,
    allSelected,
    selectedCount,
    hiddenSelectedCount,
    totalCount,
    onEnterMode,
    onSelectAll,
    onInvertSelection,
    onOpenBatchEdit,
  }: any) => (
    <div
      data-testid="batch-toolbar"
      data-multi={String(isMultiSelectMode)}
      data-all-selected={String(allSelected)}
      data-selected={String(selectedCount)}
      data-hidden={String(hiddenSelectedCount ?? 0)}
      data-total={String(totalCount)}
    >
      <button type="button" data-testid="enter-mode" onClick={onEnterMode} />
      <button type="button" data-testid="select-all" onClick={() => onSelectAll(true)} />
      <button type="button" data-testid="clear-visible" onClick={() => onSelectAll(false)} />
      <button type="button" data-testid="invert" onClick={onInvertSelection} />
      <button type="button" data-testid="open-batch-edit" onClick={onOpenBatchEdit} />
    </div>
  ),
  ProviderBatchActions: ({ isVisible, onAction }: any) =>
    isVisible ? (
      <button type="button" data-testid="action-test" onClick={() => onAction("test")} />
    ) : null,
  ProviderBatchDialog: ({ selectedProviderIds, providers }: any) => {
    captured.batchDialog.selectedProviderIds = selectedProviderIds;
    captured.batchDialog.providers = providers;
    return <div data-testid="batch-dialog" />;
  },
}));

vi.mock("@/app/[locale]/settings/providers/_components/batch-test", () => ({
  BatchTestDialog: ({ open, providers }: any) => {
    captured.batchTest.open = open;
    captured.batchTest.providers = providers;
    return <div data-testid="batch-test-dialog" />;
  },
}));

vi.mock("@/app/[locale]/settings/providers/_components/provider-list", () => ({
  ProviderList: ({ providers, selectedProviderIds, onTestProvider, onSelectProvider }: any) => (
    <div data-testid="provider-list">
      {providers.map((provider: ProviderDisplay) => (
        <div key={provider.id}>
          <button
            type="button"
            data-testid={`row-test-${provider.id}`}
            onClick={() => onTestProvider?.(provider)}
          />
          <button
            type="button"
            data-testid={`row-select-${provider.id}`}
            onClick={() => onSelectProvider?.(provider.id, !selectedProviderIds?.has(provider.id))}
          />
        </div>
      ))}
    </div>
  ),
}));

vi.mock("@/lib/api-client/v1/actions/provider-groups", () => ({
  getProviderGroups: async () => ({
    ok: true,
    data: [{ id: 7, name: "G", costMultiplier: 1, description: null, providerCount: 2 }],
  }),
  createProviderGroup: vi.fn(),
  updateProviderGroup: vi.fn(),
  deleteProviderGroup: vi.fn(),
}));

vi.mock("@/app/[locale]/settings/providers/_components/provider-vendor-view", () => ({
  ProviderVendorView: () => null,
}));

vi.mock("@/app/[locale]/settings/providers/_components/provider-sort-dropdown", () => ({
  ProviderSortDropdown: () => null,
}));

vi.mock("@/app/[locale]/settings/providers/_components/provider-type-filter", () => ({
  ProviderTypeFilter: ({ onChange }: any) => (
    <button type="button" data-testid="filter-gemini" onClick={() => onChange("gemini")} />
  ),
}));

vi.mock("@radix-ui/react-visually-hidden", () => ({
  VisuallyHidden: ({ children }: { children: ReactNode }) => <>{children}</>,
}));

vi.mock("@/app/[locale]/settings/providers/_components/forms/provider-form", () => ({
  ProviderForm: () => null,
}));

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

function makeProvider(
  overrides: Partial<ProviderDisplay> & Pick<ProviderDisplay, "id" | "name">
): ProviderDisplay {
  return {
    url: "https://api.example.com",
    maskedKey: "sk-***",
    isEnabled: true,
    weight: 1,
    priority: 1,
    costMultiplier: 1,
    groupTag: null,
    groupPriorities: null,
    providerType: "claude",
    providerVendorId: null,
    ...overrides,
  } as ProviderDisplay;
}

function renderWithIntl(node: ReactNode) {
  const container = document.createElement("div");
  document.body.appendChild(container);
  const root = createRoot(container);
  const client = new QueryClient();

  function rerender(node: ReactNode) {
    act(() => {
      root.render(
        <NextIntlClientProvider locale="en" messages={enMessages} timeZone="UTC">
          <QueryClientProvider client={client}>{node}</QueryClientProvider>
        </NextIntlClientProvider>
      );
    });
  }
  rerender(node);

  return {
    container,
    rerender,
    unmount: () => {
      act(() => root.unmount());
      container.remove();
    },
  };
}

function click(container: HTMLElement, testId: string) {
  const target = container.querySelector(`[data-testid="${testId}"]`);
  if (!target) throw new Error(`missing element: ${testId}`);
  act(() => {
    target.dispatchEvent(new MouseEvent("click", { bubbles: true }));
  });
}

function toolbar(container: HTMLElement) {
  const node = container.querySelector('[data-testid="batch-toolbar"]');
  if (!node) throw new Error("missing batch toolbar");
  return {
    allSelected: node.getAttribute("data-all-selected"),
    selected: Number(node.getAttribute("data-selected")),
    hidden: Number(node.getAttribute("data-hidden")),
    total: Number(node.getAttribute("data-total")),
  };
}

const providers = [
  makeProvider({ id: 1, name: "Provider A", providerType: "claude" }),
  makeProvider({ id: 2, name: "Provider B", providerType: "gemini", isEnabled: false }),
];

let ProviderManager: typeof import("@/app/[locale]/settings/providers/_components/provider-manager").ProviderManager;

beforeEach(async () => {
  vi.clearAllMocks();
  captured.batchDialog.selectedProviderIds = new Set<number>();
  captured.batchDialog.providers = [];
  captured.batchTest.open = false;
  captured.batchTest.providers = [];
  while (document.body.firstChild) {
    document.body.removeChild(document.body.firstChild);
  }
  const mod = await import("@/app/[locale]/settings/providers/_components/provider-manager");
  ProviderManager = mod.ProviderManager;
});

// ---------------------------------------------------------------------------
// P1: 选择范围按可见 ID 运算，批量预览与提交范围一致
// ---------------------------------------------------------------------------

describe("ProviderManager selection scope", () => {
  test("筛选隐藏已选项后不误报全选，并显式给出隐藏数量", () => {
    const { container, unmount } = renderWithIntl(
      <ProviderManager providers={providers} healthStatus={{}} enableMultiProviderTypes={true} />
    );

    click(container, "row-select-1");
    click(container, "filter-gemini");

    const state = toolbar(container);
    expect(state.total).toBe(1);
    expect(state.selected).toBe(1);
    expect(state.hidden).toBe(1);
    // 唯一可见行（Provider B）未被勾选，所以不应显示全选
    expect(state.allSelected).toBe("false");

    unmount();
  });

  test("反选只翻转可见行，隐藏的勾选保持不变", () => {
    const { container, unmount } = renderWithIntl(
      <ProviderManager providers={providers} healthStatus={{}} enableMultiProviderTypes={true} />
    );

    click(container, "row-select-1");
    click(container, "filter-gemini");
    click(container, "invert");

    const state = toolbar(container);
    expect(state.selected).toBe(2);
    expect(state.hidden).toBe(1);

    unmount();
  });

  test("取消全选只清可见行，隐藏的勾选不被一并丢弃", () => {
    const { container, unmount } = renderWithIntl(
      <ProviderManager providers={providers} healthStatus={{}} enableMultiProviderTypes={true} />
    );

    click(container, "row-select-1");
    click(container, "filter-gemini");
    click(container, "select-all");
    click(container, "clear-visible");

    const state = toolbar(container);
    expect(state.selected).toBe(1);
    expect(state.hidden).toBe(1);

    unmount();
  });

  test("批量编辑收到的行与提交的 ID 完全相同（预览范围不分叉）", () => {
    const { container, unmount } = renderWithIntl(
      <ProviderManager providers={providers} healthStatus={{}} enableMultiProviderTypes={true} />
    );

    click(container, "row-select-1");
    click(container, "filter-gemini");
    click(container, "open-batch-edit");

    const submittedIds = [...captured.batchDialog.selectedProviderIds].sort();
    const previewIds = captured.batchDialog.providers.map((provider) => provider.id).sort();
    expect(submittedIds).toEqual([1]);
    expect(previewIds).toEqual(submittedIds);

    unmount();
  });

  test("批量测试带全量有效选择（含被筛选隐藏的行）", () => {
    const { container, unmount } = renderWithIntl(
      <ProviderManager providers={providers} healthStatus={{}} enableMultiProviderTypes={true} />
    );

    click(container, "enter-mode");
    click(container, "row-select-1");
    click(container, "filter-gemini");
    click(container, "action-test");

    expect(captured.batchTest.open).toBe(true);
    expect(captured.batchTest.providers.map((provider) => provider.id)).toEqual([1]);

    unmount();
  });

  test("行内测试入口只带被点的那一份 ID", () => {
    const { container, unmount } = renderWithIntl(
      <ProviderManager providers={providers} healthStatus={{}} enableMultiProviderTypes={true} />
    );

    click(container, "row-test-2");

    expect(captured.batchTest.open).toBe(true);
    expect(captured.batchTest.providers.map((provider) => provider.id)).toEqual([2]);

    unmount();
  });
});

// ---------------------------------------------------------------------------
// 真实工具条：隐藏数量的文案确实渲染出来
// ---------------------------------------------------------------------------

describe("ProviderBatchToolbar hidden selection hint", () => {
  test("有隐藏勾选时显示提示，无隐藏勾选时不显示", async () => {
    const actual = await vi.importActual<
      typeof import("@/app/[locale]/settings/providers/_components/batch-edit")
    >("@/app/[locale]/settings/providers/_components/batch-edit");

    const expected = enMessages.settings.providers.batchEdit.hiddenSelected.replace("{count}", "1");
    const noop = () => {};

    const withHidden = renderWithIntl(
      <actual.ProviderBatchToolbar
        isMultiSelectMode={true}
        allSelected={false}
        selectedCount={2}
        hiddenSelectedCount={1}
        totalCount={1}
        onEnterMode={noop}
        onExitMode={noop}
        onSelectAll={noop}
        onInvertSelection={noop}
        onOpenBatchEdit={noop}
        providers={[]}
        onSelectByType={noop}
        onSelectByGroup={noop}
      />
    );
    expect(withHidden.container.textContent).toContain(expected);
    withHidden.unmount();

    const withoutHidden = renderWithIntl(
      <actual.ProviderBatchToolbar
        isMultiSelectMode={true}
        allSelected={true}
        selectedCount={2}
        totalCount={2}
        onEnterMode={noop}
        onExitMode={noop}
        onSelectAll={noop}
        onInvertSelection={noop}
        onOpenBatchEdit={noop}
        providers={[]}
        onSelectByType={noop}
        onSelectByGroup={noop}
      />
    );
    expect(withoutHidden.container.textContent).not.toContain(expected);
    withoutHidden.unmount();
  });
});

// ---------------------------------------------------------------------------
// P1: 组内测试入口（原先点「测试」落到编辑弹窗，落空）
// ---------------------------------------------------------------------------

describe("ProviderGroupTab group test entry", () => {
  test("组内勾选后点测试，用成员 ID 打开批量测试", async () => {
    const { ProviderGroupTab } = await import(
      "@/app/[locale]/settings/providers/_components/provider-group-tab"
    );
    const grouped = [
      makeProvider({ id: 1, name: "Provider A", groupTag: "G" }),
      makeProvider({ id: 2, name: "Provider B", groupTag: "G", providerType: "gemini" }),
    ];
    const noop = () => {};

    const { container, rerender, unmount } = renderWithIntl(
      <ProviderGroupTab providers={grouped} isAdmin={true} onRequestEditProvider={noop} />
    );

    await act(async () => {});

    const expandLabel = enMessages.settings.providers.providerGroups.groupMembers;
    const expand = container.querySelector(`button[aria-label="${expandLabel}"]`);
    if (!expand) throw new Error("missing group expand button");
    act(() => {
      expand.dispatchEvent(new MouseEvent("click", { bubbles: true }));
    });

    click(container, "enter-mode");
    click(container, "select-all");
    click(container, "action-test");

    expect(captured.batchTest.open).toBe(true);
    expect(
      captured.batchTest.providers.map((provider) => provider.id).sort((a, b) => a - b)
    ).toEqual([1, 2]);

    rerender(
      <ProviderGroupTab providers={grouped.slice(1)} isAdmin={true} onRequestEditProvider={noop} />
    );
    click(container, "open-batch-edit");
    expect([...captured.batchDialog.selectedProviderIds]).toEqual([2]);
    expect(captured.batchDialog.providers.map((provider) => provider.id)).toEqual([2]);
    unmount();
  });
});

// ---------------------------------------------------------------------------
// P1: 批量测试部分失败逐项可辨（不是整批成功/整批失败）
// ---------------------------------------------------------------------------

describe("useBatchProviderTest partial failure", () => {
  test("一个成功一个失败时逐项留结果，失败项标 error 且带原因", async () => {
    captured.testProviderById.mockImplementation(async (providerId: number) => {
      if (providerId === 1) {
        return {
          ok: true,
          data: {
            success: true,
            status: "green",
            subStatus: "ok",
            message: "ok",
            latencyMs: 42,
            model: "claude-3",
          },
        };
      }
      return { ok: false, error: "upstream unreachable" };
    });

    const { useBatchProviderTest } = await import(
      "@/app/[locale]/settings/providers/_components/batch-test/use-batch-provider-test"
    );

    const latest = { current: null as ReturnType<typeof useBatchProviderTest> | null };
    function Probe() {
      latest.current = useBatchProviderTest();
      return null;
    }

    const { unmount } = renderWithIntl(<Probe />);
    const api = latest.current;
    if (!api) throw new Error("hook did not mount");

    await act(async () => {
      await api.run([1, 2]);
    });

    const results = latest.current!.results;
    expect(results[1]?.status).toBe("green");
    expect(results[1]?.latencyMs).toBe(42);
    expect(results[2]?.status).toBe("error");
    expect(results[2]?.message).toBe("upstream unreachable");

    unmount();
  });
});
