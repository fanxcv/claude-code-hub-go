"use client";

import { type RefObject, useEffect, useState } from "react";
import { computeLogsTableHeight } from "../_utils/logs-layout";

/**
 * 表体随剩余视口高度。只在日志页启用；宿主未启用时返回 null，由表格保留原有回退高度。
 */
export function useViewportTableHeight(
  enabled: boolean,
  targetRef: RefObject<HTMLElement | null>,
  layoutKey?: string
): number | null {
  const [height, setHeight] = useState<number | null>(null);

  useEffect(() => {
    if (!enabled) {
      setHeight(null);
      return;
    }

    const measure = () => {
      const element = targetRef.current;
      if (!element || typeof window === "undefined") return;
      const viewportHeight = window.visualViewport?.height ?? window.innerHeight;
      const tableTop = element.getBoundingClientRect().top;
      setHeight(computeLogsTableHeight({ viewportHeight, tableTop }));
    };

    measure();
    window.addEventListener("resize", measure);
    const observer =
      typeof ResizeObserver === "undefined" ? null : new ResizeObserver(() => measure());
    if (observer) {
      observer.observe(document.body);
      observer.observe(document.documentElement);
    }

    return () => {
      window.removeEventListener("resize", measure);
      observer?.disconnect();
    };
  }, [enabled, targetRef, layoutKey]);

  return height;
}
