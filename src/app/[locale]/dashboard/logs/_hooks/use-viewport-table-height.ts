"use client";

import { useCallback, useEffect, useState } from "react";
import { computeLogsTableHeight } from "../_utils/logs-layout";

export interface ViewportTableHeightResult {
  height: number | null;
  targetRef: (element: HTMLElement | null) => void;
}

/**
 * 表体随剩余视口高度。只在日志页启用；宿主未启用时返回 null，由表格保留原有回退高度。
 *
 * 使用 callback ref 接收滚动体：表格首次加载时滚动体尚未挂载，数据就绪后挂载会立即触发
 * target 变化并测量，不依赖窗口 resize；同时观察目标元素与文档尺寸变化以覆盖后续布局变化。
 */
export function useViewportTableHeight(
  enabled: boolean,
  layoutKey?: string
): ViewportTableHeightResult {
  const [height, setHeight] = useState<number | null>(null);
  const [target, setTarget] = useState<HTMLElement | null>(null);
  const targetRef = useCallback((element: HTMLElement | null) => {
    setTarget(element);
  }, []);

  useEffect(() => {
    if (!enabled) {
      setHeight(null);
      return;
    }
    if (!target || typeof window === "undefined") return;

    const measure = () => {
      const viewportHeight = window.visualViewport?.height ?? window.innerHeight;
      const tableTop = target.getBoundingClientRect().top;
      setHeight(computeLogsTableHeight({ viewportHeight, tableTop }));
    };

    measure();
    window.addEventListener("resize", measure);
    window.visualViewport?.addEventListener("resize", measure);
    const observer =
      typeof ResizeObserver === "undefined" ? null : new ResizeObserver(() => measure());
    if (observer) {
      observer.observe(target);
      observer.observe(document.body);
      observer.observe(document.documentElement);
    }

    return () => {
      window.removeEventListener("resize", measure);
      window.visualViewport?.removeEventListener("resize", measure);
      observer?.disconnect();
    };
  }, [enabled, target, layoutKey]);

  return { height: enabled ? height : null, targetRef };
}
