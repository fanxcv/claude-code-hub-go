import { describe, expect, test } from "vitest";
import {
  COMPACT_DEFAULT_HIDDEN_COLUMNS,
  computeCompactLogsTableMinWidth,
  computeLogsTableHeight,
  LOGS_TABLE_MIN_HEIGHT,
} from "./logs-layout";

describe("computeLogsTableHeight", () => {
  test("桌面视口随剩余空间增长而不是固定 600px", () => {
    expect(computeLogsTableHeight({ viewportHeight: 900, tableTop: 180 })).toBe(708);
    expect(computeLogsTableHeight({ viewportHeight: 1080, tableTop: 200 })).toBe(868);
  });

  test("1366x768 短屏收敛到视口剩余空间", () => {
    expect(computeLogsTableHeight({ viewportHeight: 768, tableTop: 220 })).toBe(536);
  });

  test("小屏/顶部被摘要和筛选推低时保留最小可用高度", () => {
    expect(computeLogsTableHeight({ viewportHeight: 600, tableTop: 520 })).toBe(
      LOGS_TABLE_MIN_HEIGHT
    );
    expect(computeLogsTableHeight({ viewportHeight: 900, tableTop: 999 })).toBe(
      LOGS_TABLE_MIN_HEIGHT
    );
  });

  test("负顶部或非法输入不会撑出视口", () => {
    expect(computeLogsTableHeight({ viewportHeight: 900, tableTop: -100 })).toBe(888);
    expect(computeLogsTableHeight({ viewportHeight: 0, tableTop: 100 })).toBe(
      LOGS_TABLE_MIN_HEIGHT
    );
  });
});

describe("computeCompactLogsTableMinWidth", () => {
  test("默认紧凑可见列落在 1440 内容宽度内，恢复次要列后仅局部横向增长", () => {
    const defaultWidth = computeCompactLogsTableMinWidth(COMPACT_DEFAULT_HIDDEN_COLUMNS);
    expect(defaultWidth).toBe(1376);
    expect(defaultWidth).toBeLessThanOrEqual(1377);
    expect(computeCompactLogsTableMinWidth([])).toBe(1680);
    expect(computeCompactLogsTableMinWidth([], 96)).toBe(1712);
  });
});
