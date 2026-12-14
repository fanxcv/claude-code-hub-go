import { act } from "react";
import { createRoot } from "react-dom/client";
import { afterEach, describe, expect, test, vi } from "vitest";
import type { UsageLogFilters } from "./types";

vi.mock("next-intl", () => ({
  useTranslations: () => (key: string) => key,
}));

vi.mock("../../_hooks/use-lazy-filter-options", () => ({
  useLazyStatusCodes: () => ({
    data: [],
    isLoading: false,
    onOpenChange: vi.fn(),
  }),
}));

vi.mock("@/components/ui/select", () => ({
  Select: ({
    value,
    onValueChange,
    children,
  }: {
    value: string;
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
  SelectTrigger: ({ children }: { children: React.ReactNode }) => <>{children}</>,
  SelectValue: () => null,
}));

import { StatusFilters } from "./status-filters";

afterEach(() => {
  document.body.innerHTML = "";
});

function findSelectByOption(container: HTMLElement, optionValue: string): HTMLSelectElement {
  const select = Array.from(container.querySelectorAll("select")).find((item) =>
    Array.from(item.options).some((option) => option.value === optionValue)
  );
  if (!select) throw new Error(`select not found: ${optionValue}`);
  return select;
}

function renderStatusFilters(
  filters: UsageLogFilters,
  onFiltersChange: (filters: UsageLogFilters) => void
) {
  const container = document.createElement("div");
  document.body.appendChild(container);
  const root = createRoot(container);

  act(() => {
    root.render(<StatusFilters filters={filters} onFiltersChange={onFiltersChange} />);
  });

  return { container, unmount: () => act(() => root.unmount()) };
}

describe("StatusFilters protocol conversion filters", () => {
  test("emits the selected conversion direction and keeps other filters", () => {
    const onFiltersChange = vi.fn<(filters: UsageLogFilters) => void>();
    const { container, unmount } = renderStatusFilters(
      { statusCode: 200, conversionDirection: "openai-chat:anthropic-messages" },
      onFiltersChange
    );

    const select = findSelectByOption(container, "anthropic-messages:openai-responses");
    act(() => {
      select.value = "anthropic-messages:openai-responses";
      select.dispatchEvent(new Event("change", { bubbles: true }));
    });

    expect(onFiltersChange).toHaveBeenCalledWith({
      statusCode: 200,
      conversionDirection: "anthropic-messages:openai-responses",
    });

    unmount();
  });

  test("clears the conversion outcome when selecting all", () => {
    const onFiltersChange = vi.fn<(filters: UsageLogFilters) => void>();
    const { container, unmount } = renderStatusFilters(
      { conversionFilter: "loss", replayFilter: "replay" },
      onFiltersChange
    );

    const select = findSelectByOption(container, "failed");
    act(() => {
      select.value = "all";
      select.dispatchEvent(new Event("change", { bubbles: true }));
    });

    expect(onFiltersChange).toHaveBeenCalledWith({
      conversionFilter: undefined,
      replayFilter: "replay",
    });

    unmount();
  });
});

describe("StatusFilters Replay filter", () => {
  test("preserves existing filters when selecting non-Replay requests", () => {
    const container = document.createElement("div");
    document.body.appendChild(container);
    const root = createRoot(container);
    const onFiltersChange = vi.fn<(filters: UsageLogFilters) => void>();

    act(() => {
      root.render(
        <StatusFilters
          filters={{ statusCode: 200, replayFilter: "replay" }}
          onFiltersChange={onFiltersChange}
        />
      );
    });

    const replaySelect = Array.from(container.querySelectorAll("select")).find((select) =>
      Array.from(select.options).some((option) => option.value === "non-replay")
    );
    expect(replaySelect).toBeDefined();

    act(() => {
      if (!replaySelect) return;
      replaySelect.value = "non-replay";
      replaySelect.dispatchEvent(new Event("change", { bubbles: true }));
    });

    expect(onFiltersChange).toHaveBeenCalledWith({
      statusCode: 200,
      replayFilter: "non-replay",
    });

    act(() => root.unmount());
  });
});
