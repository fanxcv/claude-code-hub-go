export const LOGS_TABLE_MIN_HEIGHT = 320;
export const LOGS_TABLE_BOTTOM_GAP = 12;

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
