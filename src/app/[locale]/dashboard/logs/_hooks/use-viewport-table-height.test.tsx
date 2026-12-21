import { act } from "react";
import { createRoot } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";
import { useViewportTableHeight } from "./use-viewport-table-height";

function Probe({
  loading,
  enabled = true,
  layoutKey,
}: {
  loading: boolean;
  enabled?: boolean;
  layoutKey?: string;
}) {
  const { height, targetRef } = useViewportTableHeight(enabled, layoutKey);
  if (loading) return <div data-slot="loading" />;
  return <div ref={targetRef} data-slot="target" data-height={height ?? "null"} />;
}

describe("useViewportTableHeight", () => {
  let container: HTMLDivElement;
  let root: ReturnType<typeof createRoot>;
  let rectTop = 306;
  const originalInnerHeight = window.innerHeight;
  let rectSpy: ReturnType<typeof vi.spyOn>;

  beforeEach(() => {
    (
      globalThis as typeof globalThis & { IS_REACT_ACT_ENVIRONMENT: boolean }
    ).IS_REACT_ACT_ENVIRONMENT = true;
    rectTop = 306;
    Object.defineProperty(window, "innerHeight", { configurable: true, value: 900 });
    rectSpy = vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(
      () =>
        ({
          top: rectTop,
          bottom: rectTop,
          left: 0,
          right: 0,
          width: 1000,
          height: 0,
          x: 0,
          y: rectTop,
          toJSON: () => ({}),
        }) as DOMRect
    );
    container = document.createElement("div");
    document.body.appendChild(container);
    root = createRoot(container);
  });

  afterEach(async () => {
    await act(async () => root.unmount());
    container.remove();
    rectSpy.mockRestore();
    Object.defineProperty(window, "innerHeight", {
      configurable: true,
      value: originalInnerHeight,
    });
  });

  test("加载态 ref 为空，加载后挂接 callback ref 无需 resize 即测量高度", async () => {
    await act(async () => {
      root.render(<Probe loading={true} layoutKey="init" />);
    });
    expect(container.querySelector("[data-slot='target']")).toBeNull();

    await act(async () => {
      root.render(<Probe loading={false} layoutKey="init" />);
    });
    const target = container.querySelector("[data-slot='target']") as HTMLElement | null;
    expect(target).not.toBeNull();
    expect(target?.dataset.height).toBe("582");

    rectTop = 180;
    await act(async () => {
      root.render(<Probe loading={false} layoutKey="filter-open" />);
    });
    expect(
      (container.querySelector("[data-slot='target']") as HTMLElement | null)?.dataset.height
    ).toBe("708");
  });

  test("未启用时返回 null 且不观察", async () => {
    await act(async () => {
      root.render(<Probe loading={false} enabled={false} layoutKey="init" />);
    });
    expect(
      (container.querySelector("[data-slot='target']") as HTMLElement | null)?.dataset.height
    ).toBe("null");
  });
});
