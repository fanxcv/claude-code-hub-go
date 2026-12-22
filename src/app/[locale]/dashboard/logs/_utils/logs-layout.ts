import type { LogsTableColumn } from "@/lib/column-visibility";

export const LOGS_TABLE_MIN_HEIGHT = 320;
export const LOGS_TABLE_BOTTOM_GAP = 12;

/** 使用记录页紧凑表格默认隐藏的次要列；仍可在列可见性下拉中恢复。 */
export const COMPACT_DEFAULT_HIDDEN_COLUMNS: LogsTableColumn[] = [
  "ip",
  "reasoningEffort",
  "protocolConversion",
  "performance",
];

const COMPACT_FIXED_COLUMN_WIDTHS = { time: 48, model: 140, status: 60 } as const;
const COMPACT_TOGGLEABLE_COLUMN_WIDTHS: Record<LogsTableColumn, number> = {
  user: 72,
  key: 64,
  sessionId: 84,
  ip: 96,
  provider: 120,
  reasoningEffort: 60,
  protocolConversion: 64,
  tokens: 64,
  cache: 68,
  cost: 78,
  performance: 84,
};

/** 按可见列保留可读底线；桌面剩余宽度由 flex 分配，窄屏才在表内横向滚动。 */
export function computeCompactLogsTableMinWidth(
  hiddenColumns: readonly LogsTableColumn[] = [],
  protocolConversionWidth = COMPACT_TOGGLEABLE_COLUMN_WIDTHS.protocolConversion
): number {
  const hidden = new Set(hiddenColumns);
  let width =
    COMPACT_FIXED_COLUMN_WIDTHS.time +
    COMPACT_FIXED_COLUMN_WIDTHS.model +
    COMPACT_FIXED_COLUMN_WIDTHS.status;
  for (const [column, columnWidth] of Object.entries(COMPACT_TOGGLEABLE_COLUMN_WIDTHS) as Array<
    [LogsTableColumn, number]
  >) {
    if (hidden.has(column)) continue;
    width += column === "protocolConversion" ? protocolConversionWidth : columnWidth;
  }
  return width;
}

interface LogsTableHeightInput {
  viewportHeight: number;
  tableTop: number;
  minHeight?: number;
  bottomGap?: number;
}

/**
 * 使用记录页表体高度：取滚动体顶部到视口底部的剩余空间，短屏至少保留 minHeight，
 * 避免固定 600px 把页面撑出视口；不依赖具体宿主布局。
 */
export function computeLogsTableHeight({
  viewportHeight,
  tableTop,
  minHeight = LOGS_TABLE_MIN_HEIGHT,
  bottomGap = LOGS_TABLE_BOTTOM_GAP,
}: LogsTableHeightInput): number {
  if (!Number.isFinite(viewportHeight) || viewportHeight <= 0) return minHeight;
  const safeTop = Number.isFinite(tableTop) ? Math.max(0, tableTop) : 0;
  const maxHeight = Math.max(minHeight, Math.floor(viewportHeight - bottomGap));
  const available = Math.floor(viewportHeight - safeTop - bottomGap);
  return Math.max(minHeight, Math.min(available, maxHeight));
}
