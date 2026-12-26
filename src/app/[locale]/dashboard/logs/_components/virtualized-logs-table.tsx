"use client";

import { useInfiniteQuery } from "@tanstack/react-query";
import { ArrowUp, Check, Filter, GitBranch, Loader2 } from "lucide-react";
import { useTranslations } from "next-intl";
import {
  type MouseEvent,
  type ReactNode,
  useCallback,
  useEffect,
  useEffectEvent,
  useMemo,
  useRef,
  useState,
} from "react";
import { IpDetailsDialog } from "@/app/[locale]/dashboard/_components/ip-details-dialog";
import { IpDisplayTrigger } from "@/app/[locale]/dashboard/_components/ip-display-trigger";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { RelativeTime } from "@/components/ui/relative-time";
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from "@/components/ui/tooltip";
import type { IpGeoLookupMode } from "@/hooks/use-ip-geo";
import { useVirtualizedInfiniteList } from "@/hooks/use-virtualized-infinite-list";
import type { ActionResult } from "@/lib/api-client/v1/actions/types";
import { getUsageLogsBatch } from "@/lib/api-client/v1/actions/usage-logs";
import type { LogsTableColumn } from "@/lib/column-visibility";
import type { ConversionDirection, ConversionFilter } from "@/lib/constants/usage-logs.constants";
import { cn, formatTokenAmount } from "@/lib/utils";
import { copyTextToClipboard } from "@/lib/utils/clipboard";
import type { CurrencyCode } from "@/lib/utils/currency";
import { Decimal, formatCurrency, toDecimal } from "@/lib/utils/currency";
import { buildHedgeBillingTable } from "@/lib/utils/hedge-billing";
import {
  calculateOutputRate,
  formatDuration,
  isNonBillingEndpoint,
  shouldHideOutputRate,
} from "@/lib/utils/performance-formatter";
import {
  getFinalProviderId,
  getFinalProviderName,
  isProviderFinalized,
  shouldShowCostBadgeInCell,
} from "@/lib/utils/provider-chain-formatter";
import {
  hasPriorityServiceTierSpecialSetting,
  hasUltrafastServiceTierSpecialSetting,
} from "@/lib/utils/special-settings";
import type { BillingModelSource } from "@/types/system-config";
import type { UsageLogRow, UsageLogsBatchResult } from "@/types/usage-logs";
import { useViewportTableHeight } from "../_hooks/use-viewport-table-height";
import { computeCompactLogsTableMinWidth } from "../_utils/logs-layout";
import { nextPageCursor } from "../_utils/logs-refresh";
import { ErrorDetailsDialog } from "./error-details-dialog";
import { ModelDisplayWithRedirect } from "./model-display-with-redirect";
import { ProtocolConversionDisplay } from "./protocol-conversion-display";
import { ProviderChainPopover } from "./provider-chain-popover";
import { ThinkingEffortDisplay } from "./thinking-effort-display";

const BATCH_SIZE = 50;
const DEFAULT_ROW_HEIGHT = 52; // 共享宿主沿用的单行估计高度
const COMPACT_ROW_HEIGHT = 44; // 使用记录页紧凑基线；长模型/供应商换行时由虚拟列表动态测量
const COMPACT_COLUMN_CLASS = {
  time: "flex-[0.48] min-w-[48px]",
  user: "flex-[0.72] min-w-[72px]",
  key: "flex-[0.64] min-w-[64px]",
  sessionId: "flex-[0.84] min-w-[84px]",
  ip: "flex-[0.96] min-w-[96px]",
  provider: "flex-[1.2] min-w-[120px]",
  model: "flex-[1.4] min-w-[140px]",
  reasoningEffort: "flex-[0.6] min-w-[60px]",
  protocolConversion: "flex-[0.64]",
  tokens: "flex-[0.64] min-w-[64px]",
  cache: "flex-[0.68] min-w-[68px]",
  cost: "flex-[0.78] min-w-[78px]",
  performance: "flex-[0.84] min-w-[84px]",
  status: "flex-[0.6] min-w-[60px] pr-2",
} as const;

export type LogsFetchFn = (
  params: VirtualizedLogsTableFilters & {
    cursor?: { createdAt: string; id: number };
    limit: number;
  }
) => Promise<ActionResult<UsageLogsBatchResult>>;

export interface VirtualizedLogsTableFilters {
  userId?: number;
  keyId?: number;
  providerId?: number;
  sessionId?: string;
  startTime?: number;
  endTime?: number;
  statusCode?: number;
  excludeStatusCode200?: boolean;
  model?: string;
  actualResponseModelMismatch?: boolean;
  endpoint?: string;
  minRetryCount?: number;
  replayFilter?: "all" | "replay" | "non-replay";
  conversionDirection?: ConversionDirection;
  conversionFilter?: ConversionFilter;
}

const STATUS_BADGE_FALLBACK =
  "bg-gray-100 text-gray-700 border-gray-300 dark:bg-gray-800 dark:text-gray-300 dark:border-gray-600";

function getStatusBadgeClassName(statusCode: number | null): string {
  if (statusCode != null && statusCode >= 200 && statusCode < 300) {
    return "bg-green-100 text-green-700 border-green-300 dark:bg-green-900/30 dark:text-green-400 dark:border-green-700";
  }
  if (statusCode != null && statusCode >= 400 && statusCode < 500) {
    return "bg-yellow-100 text-yellow-700 border-yellow-300 dark:bg-yellow-900/30 dark:text-yellow-400 dark:border-yellow-700";
  }
  if (statusCode != null && statusCode >= 500) {
    return "bg-red-100 text-red-700 border-red-300 dark:bg-red-900/30 dark:text-red-400 dark:border-red-700";
  }
  return STATUS_BADGE_FALLBACK;
}

function StatusBadgeOnly({ statusCode }: { statusCode: number | null }) {
  return (
    <Badge variant="outline" className={getStatusBadgeClassName(statusCode)}>
      {statusCode ?? "-"}
    </Badge>
  );
}

function LiveProviderStack({ providers }: { providers: Array<{ id: number; name: string }> }) {
  const visibleProviders = providers.slice(0, 3);
  const hiddenProviderCount = providers.length - visibleProviders.length;

  return (
    <TooltipProvider>
      <Tooltip delayDuration={250}>
        <TooltipTrigger asChild>
          <span
            className="flex min-w-0 items-center -space-x-2 cursor-help"
            data-slot="live-provider-stack"
          >
            {visibleProviders.map((provider) => (
              <span
                key={provider.id}
                className="relative max-w-[68px] truncate rounded-md border bg-background px-1.5 py-0.5 text-xs text-foreground shadow-sm"
              >
                {provider.name}
              </span>
            ))}
            {hiddenProviderCount > 0 && (
              <span className="relative rounded-md border bg-muted px-1.5 py-0.5 text-xs text-muted-foreground shadow-sm">
                +{hiddenProviderCount}
              </span>
            )}
          </span>
        </TooltipTrigger>
        <TooltipContent className="max-w-[320px]" side="bottom" align="start">
          <div data-slot="live-provider-tooltip">
            <ul className="space-y-1 text-xs whitespace-normal break-words">
              {providers.map((provider) => (
                <li key={provider.id}>{provider.name}</li>
              ))}
            </ul>
          </div>
        </TooltipContent>
      </Tooltip>
    </TooltipProvider>
  );
}

interface VirtualizedLogsTableProps {
  filters: VirtualizedLogsTableFilters;
  currencyCode?: CurrencyCode;
  billingModelSource?: BillingModelSource;
  autoRefreshEnabled?: boolean;
  autoRefreshIntervalMs?: number;
  hideStatusBar?: boolean;
  hideScrollToTop?: boolean;
  hiddenColumns?: LogsTableColumn[];
  bodyClassName?: string;
  serverTimeZone?: string;
  /** Custom fetch function (defaults to getUsageLogsBatch) */
  fetchFn?: LogsFetchFn;
  /** Custom query key prefix (defaults to "usage-logs-batch") */
  queryKeyPrefix?: string;
  /** Disable the detail side-panel dialog on status badge click */
  disableDetailDialog?: boolean;
  /** Select which IP lookup authorization model the detail dialog should use */
  ipLookupMode?: IpGeoLookupMode;
  /**
   * 上报「是否正在往下翻历史」。向下滚动后自动刷新会暂停（有意设计），若轮询由上层的
   * 刷新引擎驱动（使用记录页），上层需要知道这个暂停态；否则它会在用户翻历史时
   * 继续往顶部插新行，把用户正在看的位置顶走。
   */
  onHistoryBrowsingChange?: (browsing: boolean) => void;
  /** 详情（Sheet）开合：打开期间上层应暂停自动刷新，返回时行不跳位。 */
  onDetailsOpenChange?: (open: boolean) => void;
  /** 行内「只看该会话/该供应商」：只带一个维度，其余筛选保持不变。 */
  onApplyFilters?: (patch: VirtualizedLogsTableFilters) => void;
  /** 使用记录页启用：表体高度随剩余视口计算，非日志宿主保持原回退高度。 */
  fillViewport?: boolean;
  /** 筛选展开/摘要出现等布局变化时触发重新测量。 */
  viewportFillKey?: string;
  /** 使用记录页启用紧凑密度与自然换行；默认 false 保持共享宿主的原布局、截断与详情样式。 */
  compact?: boolean;
}

export function VirtualizedLogsTable({
  filters,
  currencyCode = "USD",
  billingModelSource = "original",
  autoRefreshEnabled = true,
  autoRefreshIntervalMs = 5000,
  hideStatusBar = false,
  hideScrollToTop = false,
  hiddenColumns,
  bodyClassName,
  serverTimeZone,
  fetchFn,
  queryKeyPrefix = "usage-logs-batch",
  disableDetailDialog = false,
  ipLookupMode = "default",
  onHistoryBrowsingChange,
  onDetailsOpenChange,
  onApplyFilters,
  fillViewport = false,
  viewportFillKey,
  compact = false,
}: VirtualizedLogsTableProps) {
  const t = useTranslations("dashboard");
  const tChain = useTranslations("provider-chain");
  const [isHistoryBrowsing, setIsHistoryBrowsing] = useState(false);
  const shouldPoll = autoRefreshEnabled && !isHistoryBrowsing;

  const hideProviderColumn = hiddenColumns?.includes("provider") ?? false;
  const hideReasoningEffortColumn = hiddenColumns?.includes("reasoningEffort") ?? false;
  const hideProtocolConversionColumn = hiddenColumns?.includes("protocolConversion") ?? false;
  const protocolConversionColumnMinWidth =
    filters.conversionFilter === "loss" ? "min-w-[96px]" : "min-w-[64px]";
  const hideUserColumn = hiddenColumns?.includes("user") ?? false;
  const hideKeyColumn = hiddenColumns?.includes("key") ?? false;
  const hideSessionIdColumn = hiddenColumns?.includes("sessionId") ?? false;
  const hideIpColumn = hiddenColumns?.includes("ip") ?? false;
  const hideTokensColumn = hiddenColumns?.includes("tokens") ?? false;
  const hideCacheColumn = hiddenColumns?.includes("cache") ?? false;
  const hideCostColumn = hiddenColumns?.includes("cost") ?? false;
  const hidePerformanceColumn = hiddenColumns?.includes("performance") ?? false;

  // Dialog state for model redirect click and chain item click
  const [dialogState, setDialogState] = useState<{
    logId: number | null;
    scrollToRedirect: boolean;
    targetTab?: "summary" | "logic-trace" | "performance";
    expandedChainIndex?: number;
  }>({ logId: null, scrollToRedirect: false });

  const [ipDialogOpen, setIpDialogOpen] = useState(false);
  const [ipDialogValue, setIpDialogValue] = useState<string | null>(null);

  // 行内复制的就地反馈：1.5 秒内该会话显示成勾，不必盯着底部的 toast。
  const [copiedSessionId, setCopiedSessionId] = useState<string | null>(null);
  const copyResetTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const handleCopySessionIdClick = useCallback((event: MouseEvent<HTMLButtonElement>) => {
    const sessionId = event.currentTarget.dataset.sessionId;
    if (!sessionId) return;

    void copyTextToClipboard(sessionId).then((ok) => {
      if (!ok) return;
      setCopiedSessionId(sessionId);
      if (copyResetTimerRef.current !== null) clearTimeout(copyResetTimerRef.current);
      copyResetTimerRef.current = setTimeout(() => setCopiedSessionId(null), 1500);
    });
  }, []);

  useEffect(
    () => () => {
      if (copyResetTimerRef.current !== null) clearTimeout(copyResetTimerRef.current);
    },
    []
  );

  // 详情开合汇总：外部控制的（模型重定向/决策链跳转）与行内自开的都算。
  const [detailsSheetOpen, setDetailsSheetOpen] = useState(false);
  const detailsOpen = dialogState.logId !== null || detailsSheetOpen;
  useEffect(() => {
    onDetailsOpenChange?.(detailsOpen);
  }, [detailsOpen, onDetailsOpenChange]);

  // Infinite query with cursor-based pagination
  const { data, fetchNextPage, hasNextPage, isFetchingNextPage, isLoading, isError, error } =
    useInfiniteQuery({
      queryKey: [queryKeyPrefix, filters],
      queryFn: async ({ pageParam }) => {
        const fetcher = fetchFn ?? getUsageLogsBatch;
        const result = await fetcher({
          ...filters,
          cursor: pageParam,
          limit: BATCH_SIZE,
        });
        if (!result.ok) {
          throw new Error(result.error);
        }
        return result.data;
      },
      getNextPageParam: nextPageCursor,
      initialPageParam: undefined as { createdAt: string; id: number } | undefined,
      staleTime: 30000, // 30 seconds
      refetchOnWindowFocus: false,
      refetchInterval: (query) => {
        if (!shouldPoll) return false;
        if (query.state.fetchStatus !== "idle") return false;
        return autoRefreshIntervalMs;
      },
    });

  // Flatten all pages into a single array
  const pages = data?.pages;
  const allLogs = useMemo(() => pages?.flatMap((page) => page.logs) ?? [], [pages]);
  const sourceSessionIdsByIdentity = useMemo<Record<string, string[]>>(
    () =>
      Object.fromEntries(
        pages?.flatMap((page) => Object.entries(page.sourceSessionIdsByIdentity ?? {})) ?? []
      ),
    [pages]
  );
  const filtersResetKey = useMemo(() => JSON.stringify(filters), [filters]);
  const previousFiltersResetKeyRef = useRef(filtersResetKey);

  const getItemKey = useCallback(
    (index: number) => allLogs[index]?.id ?? `loader-${index}`,
    [allLogs]
  );

  const {
    parentRef,
    rowVirtualizer,
    virtualItems,
    showScrollToTop,
    handleScroll,
    scrollToTop,
    resetScrollPosition,
  } = useVirtualizedInfiniteList({
    itemCount: allLogs.length,
    hasNextPage,
    isFetchingNextPage,
    fetchNextPage,
    estimateSize: () => (compact ? COMPACT_ROW_HEIGHT : DEFAULT_ROW_HEIGHT),
    overscan: 10,
    getItemKey,
  });

  const { height: viewportTableHeight, targetRef: setViewportTarget } = useViewportTableHeight(
    fillViewport,
    viewportFillKey
  );
  const setScrollerRef = useCallback(
    (node: HTMLDivElement | null) => {
      parentRef.current = node;
      if (fillViewport) setViewportTarget(node);
    },
    [fillViewport, parentRef, setViewportTarget]
  );
  const compactTableMinWidth = compact
    ? computeCompactLogsTableMinWidth(
        hiddenColumns ?? [],
        filters.conversionFilter === "loss" ? 96 : 64
      )
    : null;

  useEffect(() => {
    setIsHistoryBrowsing(showScrollToTop);
    onHistoryBrowsingChange?.(showScrollToTop);
  }, [showScrollToTop, onHistoryBrowsingChange]);

  const handleFiltersReset = useEffectEvent((nextResetKey: string) => {
    if (previousFiltersResetKeyRef.current === nextResetKey) return;
    previousFiltersResetKeyRef.current = nextResetKey;
    resetScrollPosition();
  });

  useEffect(() => {
    handleFiltersReset(filtersResetKey);
  }, [filtersResetKey]);

  if (isLoading) {
    return (
      <div className="flex items-center justify-center py-12">
        <Loader2 className="h-6 w-6 animate-spin text-muted-foreground" />
        <span className="ml-2 text-muted-foreground">{t("logs.stats.loading")}</span>
      </div>
    );
  }

  if (isError) {
    return (
      <div className="text-center py-8 text-destructive">
        {error instanceof Error ? error.message : t("logs.error.loadFailed")}
      </div>
    );
  }

  if (allLogs.length === 0) {
    return <div className="text-center py-8 text-muted-foreground">{t("logs.table.noData")}</div>;
  }

  const renderCostTooltip = (log: UsageLogRow) => {
    const title = t("logs.details.billingDetails.title");
    const totalCostLabel = t("logs.billingDetails.totalCost");
    const amountClassName = "font-mono tabular-nums text-right";
    const headerChip = log.context1mApplied ? (
      <Badge
        variant="outline"
        className="shrink-0 text-[10px] leading-tight px-1 bg-purple-50 text-purple-700 border-purple-200 dark:bg-purple-950/30 dark:text-purple-300 dark:border-purple-800"
      >
        {t("logs.billingDetails.context1m")}
      </Badge>
    ) : null;

    const resolveCacheCreationRows = () => {
      const breakdown = log.costBreakdown;
      if (!breakdown) {
        return [] as Array<{
          amount: string;
          tokens: number | null | undefined;
          ttl?: "5m" | "1h";
        }>;
      }

      const tokens5m = log.cacheCreation5mInputTokens ?? 0;
      const tokens1h = log.cacheCreation1hInputTokens ?? 0;
      const totalCacheTokens = log.cacheCreationInputTokens;
      const has5m = breakdown.cache_creation_5m !== undefined;
      const has1h = breakdown.cache_creation_1h !== undefined;
      if (has5m || has1h) {
        return [
          {
            amount: breakdown.cache_creation_5m ?? "0",
            tokens: tokens5m > 0 ? tokens5m : log.cacheTtlApplied !== "1h" ? totalCacheTokens : 0,
            ttl: "5m" as const,
          },
          {
            amount: breakdown.cache_creation_1h ?? "0",
            tokens: tokens1h > 0 ? tokens1h : log.cacheTtlApplied === "1h" ? totalCacheTokens : 0,
            ttl: "1h" as const,
          },
        ];
      }

      const aggregate = toDecimal(breakdown.cache_creation);
      if (!aggregate || aggregate.lte(0)) {
        return [];
      }

      if (log.cacheTtlApplied === "mixed" && tokens5m + tokens1h > 0) {
        const totalTokens = new Decimal(tokens5m + tokens1h);
        const fiveMShare = aggregate.mul(tokens5m).div(totalTokens);
        return [
          {
            amount: fiveMShare.toString(),
            tokens: tokens5m,
            ttl: "5m" as const,
          },
          {
            amount: aggregate.minus(fiveMShare).toString(),
            tokens: tokens1h,
            ttl: "1h" as const,
          },
        ];
      }

      if (log.cacheTtlApplied === "1h") {
        return [
          {
            amount: aggregate.toString(),
            tokens: tokens1h > 0 ? tokens1h : totalCacheTokens,
            ttl: "1h" as const,
          },
        ];
      }

      if (log.cacheTtlApplied === "5m") {
        return [
          {
            amount: aggregate.toString(),
            tokens: tokens5m > 0 ? tokens5m : totalCacheTokens,
            ttl: "5m" as const,
          },
        ];
      }

      return [
        {
          amount: aggregate.toString(),
          tokens: totalCacheTokens,
        },
      ];
    };

    const createCostRow = (
      label: string,
      amount: string | null | undefined,
      tokens: number | null | undefined,
      ttl?: "5m" | "1h"
    ) => {
      const parsedAmount = toDecimal(amount);
      if (!parsedAmount || parsedAmount.lte(0)) return null;

      const tokenCount = tokens ?? 0;
      const unitPrice = tokenCount > 0 ? parsedAmount.mul(1_000_000).div(tokenCount) : null;

      return {
        key: `${label}-${ttl ?? "default"}`,
        label,
        ttl,
        unitPrice: unitPrice
          ? t("logs.billingDetails.unitPricePer1M", {
              price: formatCurrency(unitPrice, currencyCode, 2),
            })
          : null,
        amount: formatCurrency(parsedAmount, currencyCode, 6),
      };
    };

    const renderTtlChip = (ttl: "5m" | "1h") => (
      <Badge
        variant="outline"
        className="px-1 text-[10px] leading-tight text-background/80 border-background/30"
      >
        {ttl}
      </Badge>
    );

    const renderValueBlock = ({
      primary,
      secondary,
      emphasize = false,
      secondaryClassName,
    }: {
      primary: string;
      secondary?: ReactNode;
      emphasize?: boolean;
      secondaryClassName?: string;
    }) => (
      <div className={cn("flex flex-col items-end", amountClassName)}>
        {secondary ? (
          <span className={cn("text-[11px] text-background/70", secondaryClassName)}>
            {secondary}
          </span>
        ) : null}
        <span className={cn(emphasize ? "text-sm font-semibold text-emerald-300" : "")}>
          {primary}
        </span>
      </div>
    );

    const renderSummaryRow = ({
      label,
      primary,
      secondary,
      emphasize = false,
      className,
      secondaryClassName,
    }: {
      label: string;
      primary: string;
      secondary?: ReactNode;
      emphasize?: boolean;
      className?: string;
      secondaryClassName?: string;
    }) => (
      <div className={cn("flex items-start justify-between gap-3", className)}>
        <span className="text-[11px] font-medium text-background/70">{label}</span>
        {renderValueBlock({ primary, secondary, emphasize, secondaryClassName })}
      </div>
    );

    const isActiveMultiplier = (value: number) =>
      Number.isFinite(value) && value > 0 && value !== 1;

    const hedgeTable = buildHedgeBillingTable(log.costUsd, log.hedgeLosers, {
      inputTokens: log.inputTokens,
      outputTokens: log.outputTokens,
      cacheCreationInputTokens: log.cacheCreationInputTokens,
      cacheReadInputTokens: log.cacheReadInputTokens,
    });
    const hedgeSection = hedgeTable ? (
      <div className="space-y-2 border-t border-background/20 pt-2">
        <div className="flex items-center justify-between gap-2">
          <span className="text-[11px] font-semibold text-background/80">
            {t("logs.billingDetails.hedgeRacing")}
          </span>
          <span className="rounded-full bg-background/15 px-1.5 py-0.5 text-[10px] text-background/80">
            {t("logs.billingDetails.hedgeMergedCount", { count: hedgeTable.count })}
          </span>
        </div>
        <div className="space-y-2">
          {renderSummaryRow({
            label: t("logs.billingDetails.hedgeWinner"),
            primary: formatCurrency(hedgeTable.winnerCost, currencyCode, 6),
          })}
          {hedgeTable.attempts
            .filter((attempt) => attempt.kind === "loser")
            .map((loser) => (
              <div
                key={`${loser.providerId}-${loser.attemptNumber}`}
                className="flex items-start justify-between gap-3"
              >
                <span className="text-[11px] text-rose-300/80 truncate">
                  {loser.providerName ?? t("logs.billingDetails.hedgeLoserShort")}
                </span>
                <span className={cn(amountClassName, "text-rose-300/80")}>
                  {formatCurrency(loser.costUsd, currencyCode, 6)}
                </span>
              </div>
            ))}
        </div>
        <div className="flex items-center justify-between gap-3 border-t border-background/20 pt-2 text-[11px] text-background/70">
          <span>{t("logs.billingDetails.hedgeTokenTotal")}</span>
          <span className="font-mono">
            {[
              `${formatTokenAmount(hedgeTable.tokenTotals.inputTokens)} ${t("logs.billingDetails.input")}`,
              `${formatTokenAmount(hedgeTable.tokenTotals.outputTokens)} ${t("logs.billingDetails.output")}`,
              ...(hedgeTable.hasCacheWrite
                ? [
                    `${formatTokenAmount(hedgeTable.tokenTotals.cacheCreationInputTokens)} ${t("logs.billingDetails.hedgeColCacheWrite")}`,
                  ]
                : []),
              ...(hedgeTable.hasCacheRead
                ? [
                    `${formatTokenAmount(hedgeTable.tokenTotals.cacheReadInputTokens)} ${t("logs.billingDetails.hedgeColCacheRead")}`,
                  ]
                : []),
            ].join(" · ")}
          </span>
        </div>
      </div>
    ) : null;

    if (!log.costBreakdown) {
      return (
        <TooltipContent align="end" className="max-w-[320px] p-3">
          <div className="space-y-3">
            <div className="flex items-center justify-between gap-2">
              <span className="text-xs font-semibold text-background">{title}</span>
              {headerChip}
            </div>
            <div className="border-t border-background/20 pt-2">
              {renderSummaryRow({
                label: totalCostLabel,
                primary: formatCurrency(log.costUsd, currencyCode, 6),
                emphasize: true,
              })}
            </div>
            {hedgeSection}
          </div>
        </TooltipContent>
      );
    }

    const cacheCreationRows = resolveCacheCreationRows();
    const costRows = [
      createCostRow(t("logs.billingDetails.input"), log.costBreakdown.input, log.inputTokens),
      createCostRow(t("logs.billingDetails.output"), log.costBreakdown.output, log.outputTokens),
      ...cacheCreationRows.map((row) =>
        createCostRow(t("logs.columns.cacheWrite"), row.amount, row.tokens, row.ttl)
      ),
      createCostRow(
        t("logs.billingDetails.cacheRead"),
        log.costBreakdown.cache_read,
        log.cacheReadInputTokens
      ),
    ].filter((row): row is NonNullable<typeof row> => row !== null);

    const activeMultiplierRows = [
      isActiveMultiplier(log.costBreakdown.provider_multiplier)
        ? {
            key: "provider",
            label: t("logs.billingDetails.providerMultiplier"),
            value: `${log.costBreakdown.provider_multiplier.toFixed(2)}x`,
          }
        : null,
      isActiveMultiplier(log.costBreakdown.group_multiplier)
        ? {
            key: "group",
            label: t("logs.billingDetails.groupMultiplier"),
            value: `${log.costBreakdown.group_multiplier.toFixed(2)}x`,
          }
        : null,
    ].filter((row): row is NonNullable<typeof row> => row !== null);

    const hasActiveMultipliers = activeMultiplierRows.length > 0;
    const baseTotal = formatCurrency(log.costBreakdown.base_total, currencyCode, 6);
    // costBreakdown.total is the winner-only base; when hedge losers were billed the grand
    // total lives in costUsd, so prefer it then (keeps the tooltip total == sum of its rows).
    const finalTotal = formatCurrency(
      log.hedgeLosers && log.hedgeLosers.length > 0
        ? (log.costUsd ?? log.costBreakdown.total)
        : log.costBreakdown.total,
      currencyCode,
      6
    );

    return (
      <TooltipContent align="end" className="max-w-[320px] p-3">
        <div className="space-y-3">
          <div className="flex items-center justify-between gap-2">
            <span className="text-xs font-semibold text-background">{title}</span>
            {headerChip}
          </div>

          {costRows.length > 0 ? (
            <div className="space-y-2">
              {costRows.map((row) => (
                <div key={row.key} className="flex items-start justify-between gap-3">
                  <div className="flex items-center gap-1.5 min-w-0 text-[11px] text-background/70">
                    <span>{row.label}</span>
                    {row.ttl ? renderTtlChip(row.ttl) : null}
                  </div>
                  {renderValueBlock({ primary: row.amount, secondary: row.unitPrice })}
                </div>
              ))}
            </div>
          ) : null}

          {hasActiveMultipliers ? (
            <>
              {renderSummaryRow({
                label: t("logs.billingDetails.baseTotal"),
                primary: baseTotal,
                className: costRows.length > 0 ? "border-t border-background/20 pt-2" : undefined,
              })}

              <div className="space-y-2 rounded-md border border-background/20 bg-background/10 p-2">
                {activeMultiplierRows.map((row) => (
                  <div key={row.key} className="flex items-center justify-between gap-3">
                    <span className="text-[11px] text-background/70">{row.label}</span>
                    <span className={cn(amountClassName, "text-[11px]")}>{row.value}</span>
                  </div>
                ))}
              </div>

              {renderSummaryRow({
                label: totalCostLabel,
                primary: finalTotal,
                secondary: baseTotal,
                secondaryClassName: "line-through",
                emphasize: true,
                className: "border-t border-background/20 pt-2",
              })}
            </>
          ) : (
            renderSummaryRow({
              label: totalCostLabel,
              primary: finalTotal,
              emphasize: true,
              className: costRows.length > 0 ? "border-t border-background/20 pt-2" : undefined,
            })
          )}

          {hedgeSection}
        </div>
      </TooltipContent>
    );
  };

  return (
    <div className="flex grow shrink-0 flex-col gap-4">
      {/* Status bar */}
      {hideStatusBar ? null : (
        <div className="flex items-center justify-between text-xs text-muted-foreground/70 px-3 pt-2">
          <span>{t("logs.table.loadedCount", { count: allLogs.length })}</span>
          {isFetchingNextPage && (
            <span className="flex items-center gap-2">
              <Loader2 className="h-3 w-3 animate-spin" />
              {t("logs.table.loadingMore")}
            </span>
          )}
          {!hasNextPage && allLogs.length > 0 && <span>{t("logs.table.noMoreData")}</span>}
        </div>
      )}

      {/* Table with virtual scrolling */}
      <div className="flex w-full min-w-0 max-w-full grow shrink-0 flex-col overflow-x-auto">
        <div
          className={cn("flex grow shrink-0 flex-col", !compact && "min-w-[900px]")}
          style={
            compactTableMinWidth !== null ? { minWidth: `${compactTableMinWidth}px` } : undefined
          }
          data-layout-compact={compact ? "true" : undefined}
        >
          {/* Fixed header */}
          <div className="bg-muted/30 border-b sticky top-0 z-10">
            <div
              className={cn(
                "flex items-center font-medium text-muted-foreground/80 tracking-wide",
                compact ? "min-h-8 text-xs" : "h-8 text-[11px]"
              )}
            >
              <div
                className={cn(
                  "pl-3 truncate",
                  compact ? COMPACT_COLUMN_CLASS.time : "flex-[0.6] min-w-[56px]"
                )}
                title={t("logs.columns.time")}
              >
                {t("logs.columns.time")}
              </div>
              {hideUserColumn ? null : (
                <div
                  className={cn(
                    "px-1.5 truncate",
                    compact ? COMPACT_COLUMN_CLASS.user : "flex-[0.8] min-w-[50px]"
                  )}
                  title={t("logs.columns.user")}
                >
                  {t("logs.columns.user")}
                </div>
              )}
              {hideKeyColumn ? null : (
                <div
                  className={cn(
                    "px-1.5 truncate",
                    compact ? COMPACT_COLUMN_CLASS.key : "flex-[0.6] min-w-[50px]"
                  )}
                  title={t("logs.columns.key")}
                >
                  {t("logs.columns.key")}
                </div>
              )}
              {hideSessionIdColumn ? null : (
                <div
                  className={cn(
                    "px-1.5 truncate",
                    compact ? COMPACT_COLUMN_CLASS.sessionId : "flex-[0.8] min-w-[80px]"
                  )}
                  title={t("logs.columns.sessionId")}
                >
                  {t("logs.columns.sessionId")}
                </div>
              )}
              {hideIpColumn ? null : (
                <div
                  className={cn(
                    "px-1.5 truncate",
                    compact ? COMPACT_COLUMN_CLASS.ip : "flex-[0.8] min-w-[90px]"
                  )}
                  title={t("logs.columns.ip")}
                >
                  {t("logs.columns.ip")}
                </div>
              )}
              {hideProviderColumn ? null : (
                <div
                  className={cn(
                    "px-1.5 truncate",
                    compact ? COMPACT_COLUMN_CLASS.provider : "flex-[1.5] min-w-[100px]"
                  )}
                  title={t("logs.columns.provider")}
                >
                  {t("logs.columns.provider")}
                </div>
              )}
              <div
                className={cn(
                  "px-1.5 truncate",
                  compact ? COMPACT_COLUMN_CLASS.model : "flex-[1.3] min-w-[100px]"
                )}
                title={t("logs.columns.model")}
              >
                {t("logs.columns.model")}
              </div>
              {hideReasoningEffortColumn ? null : (
                <div
                  className={cn(
                    "px-1.5 truncate",
                    compact ? COMPACT_COLUMN_CLASS.reasoningEffort : "flex-[0.6] min-w-[64px]"
                  )}
                  title={t("logs.columns.reasoningEffortTooltip")}
                >
                  {t("logs.columns.reasoningEffort")}
                </div>
              )}
              {hideProtocolConversionColumn ? null : (
                <div
                  data-slot="protocol-conversion-header"
                  className={cn(
                    compact ? COMPACT_COLUMN_CLASS.protocolConversion : "flex-[0.6]",
                    "px-1.5 truncate",
                    protocolConversionColumnMinWidth
                  )}
                  title={t("logs.columns.protocolConversionTooltip")}
                >
                  {t("logs.columns.protocolConversion")}
                </div>
              )}
              {hideTokensColumn ? null : (
                <div
                  className={cn(
                    "text-right px-1.5 truncate",
                    compact ? COMPACT_COLUMN_CLASS.tokens : "flex-[0.7] min-w-[70px]"
                  )}
                  title={t("logs.columns.tokens")}
                >
                  {t("logs.columns.tokens")}
                </div>
              )}
              {hideCacheColumn ? null : (
                <div
                  className={cn(
                    "text-right px-1.5 truncate",
                    compact ? COMPACT_COLUMN_CLASS.cache : "flex-[0.8] min-w-[70px]"
                  )}
                  title={t("logs.columns.cache")}
                >
                  {t("logs.columns.cache")}
                </div>
              )}
              {hideCostColumn ? null : (
                <div
                  className={cn(
                    "text-right px-1.5 truncate",
                    compact ? COMPACT_COLUMN_CLASS.cost : "flex-[0.6] min-w-[50px]"
                  )}
                  title={t("logs.columns.cost")}
                >
                  {t("logs.columns.cost")}
                </div>
              )}
              {hidePerformanceColumn ? null : (
                <div
                  className={cn(
                    "text-right px-1.5 truncate",
                    compact ? COMPACT_COLUMN_CLASS.performance : "flex-[0.8] min-w-[80px]"
                  )}
                  title={t("logs.columns.performance")}
                >
                  {t("logs.columns.performance")}
                </div>
              )}
              <div
                className={cn(
                  "truncate",
                  compact ? COMPACT_COLUMN_CLASS.status : "flex-[0.7] min-w-[70px] pr-3"
                )}
                title={t("logs.columns.status")}
              >
                {t("logs.columns.status")}
              </div>
            </div>
          </div>

          {/* Virtualized body：h-[600px] 是基线高度，也是离开这条 flex 链时的兜底（非 flex 宿主，
              如 /my-usage，高度就取它）；链上有多余高度时由 grow 吃掉，shrink-0 保证小屏不被压小。
              不要再把它换成 min-h-[600px]：height:auto 的滚动容器内禀高度等于虚拟列表总高（上万 px），
              会直接把整个页面撑高。 */}
          <div
            ref={setScrollerRef}
            className={cn("h-[600px] grow shrink-0 overflow-auto", bodyClassName)}
            style={
              fillViewport && viewportTableHeight !== null
                ? { height: `${viewportTableHeight}px` }
                : undefined
            }
            data-layout-fill={fillViewport ? "viewport" : "fallback"}
            onScroll={handleScroll}
          >
            <div
              style={{
                height: `${rowVirtualizer.getTotalSize()}px`,
                width: "100%",
                position: "relative",
              }}
            >
              {virtualItems.map((virtualRow) => {
                const isLoaderRow = virtualRow.index >= allLogs.length;
                const log = allLogs[virtualRow.index];

                if (isLoaderRow) {
                  return (
                    <div
                      key="loader"
                      style={{
                        position: "absolute",
                        top: 0,
                        left: 0,
                        width: "100%",
                        height: `${virtualRow.size}px`,
                        transform: `translateY(${virtualRow.start}px)`,
                      }}
                      className="flex items-center justify-center"
                    >
                      <Loader2 className="h-4 w-4 animate-spin text-muted-foreground" />
                    </div>
                  );
                }

                const isNonBilling = isNonBillingEndpoint(log.endpoint);
                const mappedSourceSessionIds = log.sessionId
                  ? sourceSessionIdsByIdentity[log.sessionId]
                  : undefined;
                const displayedSourceSessionIds = (
                  mappedSourceSessionIds?.length
                    ? mappedSourceSessionIds
                    : log.sourceSessionIds?.length
                      ? log.sourceSessionIds
                      : [log.sourceSessionId]
                ).filter((id): id is string => Boolean(id));
                const _isWarmupSkipped = log.blockedBy === "warmup";
                const measureRow = compact ? rowVirtualizer.measureElement : undefined;
                return (
                  <div
                    key={log.id}
                    data-index={compact ? virtualRow.index : undefined}
                    ref={typeof measureRow === "function" ? (node) => measureRow(node) : undefined}
                    style={{
                      position: "absolute",
                      top: 0,
                      left: 0,
                      width: "100%",
                      ...(compact
                        ? { minHeight: `${COMPACT_ROW_HEIGHT}px` }
                        : { height: `${virtualRow.size}px` }),
                      transform: `translateY(${virtualRow.start}px)`,
                    }}
                    className={cn(
                      "flex items-center text-sm border-b border-border/40 transition-colors hover:bg-accent/50",
                      compact && "py-0 sm:py-1 leading-tight",
                      isNonBilling ? "bg-muted/30 text-muted-foreground dark:bg-muted/15" : ""
                    )}
                  >
                    {/* Time */}
                    <div
                      className={cn(
                        "font-mono text-xs truncate pl-3",
                        compact ? COMPACT_COLUMN_CLASS.time : "flex-[0.6] min-w-[56px]"
                      )}
                    >
                      <RelativeTime
                        date={log.createdAt}
                        fallback="-"
                        format="short"
                        timeZone={serverTimeZone}
                      />
                    </div>

                    {/* User */}
                    {hideUserColumn ? null : (
                      <div
                        className={cn(
                          "flex-[0.8] text-sm px-1.5",
                          compact
                            ? `${COMPACT_COLUMN_CLASS.user} break-words leading-tight`
                            : "min-w-[50px] truncate"
                        )}
                        title={log.userName}
                      >
                        {log.userName}
                      </div>
                    )}

                    {/* Key */}
                    {hideKeyColumn ? null : (
                      <div
                        className={cn(
                          "font-mono text-xs px-1.5",
                          compact
                            ? `${COMPACT_COLUMN_CLASS.key} break-all`
                            : "flex-[0.6] min-w-[50px] truncate"
                        )}
                        title={log.keyName}
                      >
                        {log.keyName}
                      </div>
                    )}

                    {/* Session ID */}
                    {hideSessionIdColumn ? null : (
                      <div
                        className={cn(
                          "px-1.5",
                          compact ? COMPACT_COLUMN_CLASS.sessionId : "flex-[0.8] min-w-[80px]"
                        )}
                      >
                        {log.sessionId ? (
                          <div className="group/session flex min-w-0 items-center gap-1">
                            <TooltipProvider>
                              <Tooltip delayDuration={300}>
                                <TooltipTrigger asChild>
                                  <button
                                    type="button"
                                    className={cn(
                                      "min-w-0 flex-1 truncate text-left font-mono text-xs cursor-pointer hover:underline",
                                      compact && "min-h-11 min-w-11 sm:min-h-0 sm:min-w-0"
                                    )}
                                    data-session-id={log.sourceSessionId ?? log.sessionId}
                                    onClick={handleCopySessionIdClick}
                                  >
                                    {log.sourceSessionId ?? log.sessionId}
                                  </button>
                                </TooltipTrigger>
                                <TooltipContent
                                  side="bottom"
                                  align="start"
                                  className="max-w-[500px]"
                                >
                                  <p className="text-xs whitespace-normal break-words font-mono">
                                    {displayedSourceSessionIds.map((id) => (
                                      <span className="block" key={id}>
                                        {id}
                                      </span>
                                    ))}
                                    {log.sessionId &&
                                      !displayedSourceSessionIds.includes(log.sessionId) && (
                                        <span className="mt-1 block text-muted-foreground">
                                          {log.sessionId}
                                        </span>
                                      )}
                                  </p>
                                </TooltipContent>
                              </Tooltip>
                            </TooltipProvider>
                            {copiedSessionId === (log.sourceSessionId ?? log.sessionId) ? (
                              <Check
                                className="h-3 w-3 shrink-0 text-emerald-600"
                                aria-label={t("actions.copied")}
                              />
                            ) : null}
                            {onApplyFilters ? (
                              <button
                                type="button"
                                className={cn(
                                  "shrink-0 text-muted-foreground opacity-0 transition-opacity hover:text-foreground focus-visible:opacity-100 group-hover/session:opacity-100",
                                  compact &&
                                    "min-h-11 min-w-11 opacity-100 sm:min-h-0 sm:min-w-0 sm:opacity-0"
                                )}
                                aria-label={t("logs.actions.filterBySession")}
                                title={t("logs.actions.filterBySession")}
                                onClick={() =>
                                  onApplyFilters({ sessionId: log.sessionId ?? undefined })
                                }
                              >
                                <Filter className="h-3 w-3" />
                              </button>
                            ) : null}
                          </div>
                        ) : (
                          <span className="font-mono text-xs text-muted-foreground">-</span>
                        )}
                      </div>
                    )}

                    {/* IP */}
                    {hideIpColumn ? null : (
                      <div
                        className={cn(
                          "flex-[0.8] min-w-[90px] px-1.5 overflow-hidden",
                          compact && COMPACT_COLUMN_CLASS.ip
                        )}
                      >
                        <IpDisplayTrigger
                          ip={log.clientIp}
                          onClick={() => {
                            setIpDialogValue(log.clientIp as string);
                            setIpDialogOpen(true);
                          }}
                        />
                      </div>
                    )}

                    {/* Provider */}
                    {hideProviderColumn ? null : (
                      <div
                        className={cn(
                          "px-1.5",
                          compact
                            ? `${COMPACT_COLUMN_CLASS.provider} relative`
                            : "flex-[1.5] min-w-[100px]"
                        )}
                      >
                        {log.isReplay ? (
                          <span className="inline-flex items-center gap-1 rounded-md bg-teal-100 dark:bg-teal-950 px-2 py-1 text-xs font-medium text-teal-700 dark:text-teal-300">
                            <span className="h-1.5 w-1.5 rounded-full bg-teal-600 dark:bg-teal-400" />
                            {t("logs.table.replay")}
                          </span>
                        ) : log.blockedBy ? (
                          <span className="inline-flex items-center gap-1 rounded-md bg-orange-100 dark:bg-orange-950 px-2 py-1 text-xs font-medium text-orange-700 dark:text-orange-300">
                            <span className="h-1.5 w-1.5 rounded-full bg-orange-600 dark:bg-orange-400" />
                            {t("logs.table.blocked")}
                          </span>
                        ) : !isProviderFinalized(log) ? (
                          log._liveChain ? (
                            <div className="flex items-center gap-1.5 min-w-0">
                              <Loader2 className="h-3 w-3 animate-spin text-blue-500 shrink-0" />
                              {log._liveChain.activeProviders ? (
                                log._liveChain.activeProviders.length > 0 ? (
                                  <LiveProviderStack providers={log._liveChain.activeProviders} />
                                ) : (
                                  <span className="text-xs text-muted-foreground truncate">
                                    {t("logs.details.inProgress")}
                                  </span>
                                )
                              ) : (
                                <span className="text-xs text-muted-foreground truncate">
                                  {log._liveChain.chain.length > 0
                                    ? log._liveChain.chain[log._liveChain.chain.length - 1].name
                                    : t("logs.details.inProgress")}
                                </span>
                              )}
                              {log._liveChain.phase === "retrying" && (
                                <Badge
                                  variant="outline"
                                  className="text-[10px] px-1 py-0 shrink-0 text-amber-500 border-amber-300"
                                >
                                  {t("logs.details.retrying")}
                                </Badge>
                              )}
                              {log._liveChain.phase === "hedge_racing" && (
                                <GitBranch className="h-3 w-3 shrink-0 text-indigo-500" />
                              )}
                            </div>
                          ) : (
                            <span className="inline-flex items-center gap-1.5 text-xs text-muted-foreground">
                              <Loader2 className="h-3 w-3 animate-spin" />
                              {t("logs.details.inProgress")}
                            </span>
                          )
                        ) : (
                          <div className="flex flex-col items-start gap-0.5 min-w-0">
                            <div className="flex items-center gap-1 min-w-0 w-full overflow-hidden">
                              {(() => {
                                // 计算倍率，用于判断是否显示 Badge
                                const successfulProvider =
                                  log.providerChain && log.providerChain.length > 0
                                    ? [...log.providerChain]
                                        .reverse()
                                        .find(
                                          (item) =>
                                            item.reason === "request_success" ||
                                            item.reason === "retry_success" ||
                                            item.reason === "hedge_winner"
                                        )
                                    : null;
                                const actualCostMultiplier =
                                  successfulProvider?.costMultiplier ?? log.costMultiplier;
                                const multiplier =
                                  actualCostMultiplier === "" || actualCostMultiplier == null
                                    ? null
                                    : Number(actualCostMultiplier);
                                const hasCostBadge =
                                  actualCostMultiplier !== "" &&
                                  actualCostMultiplier != null &&
                                  Number.isFinite(multiplier) &&
                                  multiplier !== 1;
                                const showBadgeInTable = shouldShowCostBadgeInCell(
                                  log.providerChain,
                                  multiplier,
                                  log.routingTrace
                                );

                                const finalProviderId = getFinalProviderId(log.providerChain);

                                return (
                                  <>
                                    <div className="flex-1 min-w-0 overflow-hidden">
                                      <ProviderChainPopover
                                        chain={log.providerChain ?? []}
                                        routingTrace={log.routingTrace}
                                        finalProvider={
                                          getFinalProviderName(log.providerChain ?? []) ||
                                          log.providerName ||
                                          tChain("circuit.unknown")
                                        }
                                        hasCostBadge={hasCostBadge}
                                        compact={compact}
                                        onChainItemClick={(chainIndex) => {
                                          setDialogState({
                                            logId: log.id,
                                            scrollToRedirect: false,
                                            targetTab: "logic-trace",
                                            expandedChainIndex: chainIndex,
                                          });
                                        }}
                                      />
                                    </div>
                                    {onApplyFilters && finalProviderId !== null ? (
                                      <button
                                        type="button"
                                        className={cn(
                                          "text-muted-foreground transition-opacity hover:text-foreground focus-visible:opacity-100 group-hover:opacity-100",
                                          compact
                                            ? "absolute right-1 top-1/2 -translate-y-1/2 min-h-11 min-w-11 opacity-100 sm:min-h-0 sm:min-w-0 sm:opacity-0"
                                            : "shrink-0 opacity-0"
                                        )}
                                        aria-label={t("logs.actions.filterByProvider")}
                                        title={t("logs.actions.filterByProvider")}
                                        onClick={() =>
                                          onApplyFilters({ providerId: finalProviderId })
                                        }
                                      >
                                        <Filter className="h-3 w-3" />
                                      </button>
                                    ) : null}
                                    {/* Cost multiplier badge - only show when no retry */}
                                    {showBadgeInTable && (
                                      <Badge
                                        variant="outline"
                                        className={
                                          multiplier! > 1
                                            ? "text-[10px] px-1 py-0 bg-orange-50 text-orange-700 border-orange-200 dark:bg-orange-950/30 dark:text-orange-300 dark:border-orange-800 shrink-0"
                                            : "text-[10px] px-1 py-0 bg-green-50 text-green-700 border-green-200 dark:bg-green-950/30 dark:text-green-300 dark:border-green-800 shrink-0"
                                        }
                                      >
                                        x{multiplier!.toFixed(2)}
                                      </Badge>
                                    )}
                                  </>
                                );
                              })()}
                            </div>
                          </div>
                        )}
                      </div>
                    )}

                    {/* Model。紧凑模式下给得更宽：计费模型名（如 deepseek-v4-flash:0731）常比
                        模型别名长，旧值 flex-[1.3]/min-w-[100px] 会把它截断。 */}
                    <div
                      className={cn(
                        "font-mono text-xs px-1.5",
                        compact ? COMPACT_COLUMN_CLASS.model : "flex-[1.3] min-w-[100px]"
                      )}
                    >
                      <TooltipProvider>
                        <Tooltip>
                          <TooltipTrigger asChild>
                            <div
                              className={cn(
                                "flex items-center gap-1 min-w-0 cursor-help",
                                !compact && "truncate"
                              )}
                            >
                              <ModelDisplayWithRedirect
                                originalModel={log.originalModel}
                                currentModel={log.model}
                                actualResponseModel={log.actualResponseModel}
                                billingModelSource={billingModelSource}
                                compact={compact}
                                onRedirectClick={
                                  disableDetailDialog
                                    ? undefined
                                    : () =>
                                        setDialogState({ logId: log.id, scrollToRedirect: true })
                                }
                              />
                            </div>
                          </TooltipTrigger>
                          <TooltipContent>
                            <div className="space-y-1 text-xs">
                              <p className="break-all">{log.originalModel || log.model || "-"}</p>
                              {compact && log.actualResponseModel ? (
                                <p className="break-all text-muted-foreground">
                                  {t("logs.details.modelAudit.responseModelLabel")}:{" "}
                                  {log.actualResponseModel}
                                </p>
                              ) : null}
                            </div>
                          </TooltipContent>
                        </Tooltip>
                      </TooltipProvider>
                    </div>

                    {/* Thinking Effort */}
                    {hideReasoningEffortColumn ? null : (
                      <div
                        className={cn(
                          "relative z-20 overflow-visible px-1.5 font-mono text-xs",
                          compact ? COMPACT_COLUMN_CLASS.reasoningEffort : "flex-[0.6] min-w-[64px]"
                        )}
                      >
                        <ThinkingEffortDisplay specialSettings={log.specialSettings} />
                      </div>
                    )}

                    {/* Protocol Conversion */}
                    {hideProtocolConversionColumn ? null : (
                      <div
                        data-slot="protocol-conversion-cell"
                        className={cn(
                          "relative z-20 overflow-visible px-1.5 font-mono text-xs",
                          compact ? COMPACT_COLUMN_CLASS.protocolConversion : "flex-[0.6]",
                          protocolConversionColumnMinWidth
                        )}
                      >
                        <ProtocolConversionDisplay
                          specialSettings={log.specialSettings}
                          conversionFilter={filters.conversionFilter}
                        />
                      </div>
                    )}

                    {/* Tokens */}
                    {hideTokensColumn ? null : (
                      <div
                        className={cn(
                          "text-right font-mono text-xs px-1.5",
                          compact ? COMPACT_COLUMN_CLASS.tokens : "flex-[0.7] min-w-[70px]"
                        )}
                      >
                        <TooltipProvider>
                          <Tooltip delayDuration={250}>
                            <TooltipTrigger asChild>
                              <div className="cursor-help flex flex-col items-end leading-tight tabular-nums">
                                <span>{formatTokenAmount(log.inputTokens)}</span>
                                <span className="text-muted-foreground">
                                  {formatTokenAmount(log.outputTokens)}
                                </span>
                              </div>
                            </TooltipTrigger>
                            <TooltipContent align="end" className="text-xs space-y-1">
                              <div>
                                {t("logs.billingDetails.input")}:{" "}
                                {formatTokenAmount(log.inputTokens)}
                              </div>
                              <div>
                                {t("logs.billingDetails.output")}:{" "}
                                {formatTokenAmount(log.outputTokens)}
                              </div>
                            </TooltipContent>
                          </Tooltip>
                        </TooltipProvider>
                      </div>
                    )}

                    {/* Cache */}
                    {hideCacheColumn ? null : (
                      <div
                        className={cn(
                          "text-right font-mono text-xs px-1.5",
                          compact ? COMPACT_COLUMN_CLASS.cache : "flex-[0.8] min-w-[70px]"
                        )}
                      >
                        <TooltipProvider>
                          <Tooltip delayDuration={250}>
                            <TooltipTrigger asChild>
                              <div className="cursor-help flex flex-col w-full leading-tight tabular-nums">
                                <div className="flex items-center gap-1 w-full">
                                  {log.cacheTtlApplied ? (
                                    <Badge
                                      variant="outline"
                                      className={cn(
                                        "text-[10px] leading-tight px-1",
                                        log.swapCacheTtlApplied
                                          ? "bg-amber-50 text-amber-700 border-amber-200 dark:bg-amber-950/30 dark:text-amber-300 dark:border-amber-800"
                                          : "bg-blue-50 text-blue-700 border-blue-200 dark:bg-blue-950/30 dark:text-blue-300 dark:border-blue-800"
                                      )}
                                      title={
                                        log.swapCacheTtlApplied
                                          ? t("logs.billingDetails.cacheTtlSwapped")
                                          : undefined
                                      }
                                    >
                                      {log.cacheTtlApplied}
                                      {log.swapCacheTtlApplied ? " ~" : ""}
                                    </Badge>
                                  ) : null}
                                  <span className="ml-auto text-right">
                                    {formatTokenAmount(log.cacheCreationInputTokens)}
                                  </span>
                                </div>
                                <span className="text-muted-foreground text-right">
                                  {formatTokenAmount(log.cacheReadInputTokens)}
                                </span>
                              </div>
                            </TooltipTrigger>
                            <TooltipContent align="end" className="text-xs space-y-1">
                              <div className="font-medium">{t("logs.columns.cacheWrite")}</div>
                              <div className="pl-2">
                                5m:{" "}
                                {formatTokenAmount(
                                  (log.cacheCreation5mInputTokens ?? 0) > 0
                                    ? log.cacheCreation5mInputTokens
                                    : log.cacheTtlApplied !== "1h"
                                      ? log.cacheCreationInputTokens
                                      : 0
                                )}
                              </div>
                              <div className="pl-2">
                                1h:{" "}
                                {formatTokenAmount(
                                  (log.cacheCreation1hInputTokens ?? 0) > 0
                                    ? log.cacheCreation1hInputTokens
                                    : log.cacheTtlApplied === "1h"
                                      ? log.cacheCreationInputTokens
                                      : 0
                                )}
                              </div>
                              <div className="font-medium mt-1">{t("logs.columns.cacheRead")}</div>
                              <div className="pl-2">
                                {formatTokenAmount(log.cacheReadInputTokens)}
                              </div>
                            </TooltipContent>
                          </Tooltip>
                        </TooltipProvider>
                      </div>
                    )}

                    {/* Cost */}
                    {hideCostColumn ? null : (
                      <div
                        className={cn(
                          "text-right font-mono text-xs px-1.5",
                          compact ? COMPACT_COLUMN_CLASS.cost : "flex-[0.6] min-w-[50px]"
                        )}
                      >
                        {isNonBilling ? (
                          "-"
                        ) : log.costUsd != null ? (
                          <TooltipProvider>
                            <Tooltip delayDuration={250}>
                              <TooltipTrigger asChild>
                                <span className="cursor-help inline-flex items-center gap-1">
                                  {formatCurrency(log.costUsd, currencyCode, 6)}
                                  {(() => {
                                    const hasUltrafast = hasUltrafastServiceTierSpecialSetting(
                                      log.specialSettings
                                    );
                                    const hasFast =
                                      hasUltrafast ||
                                      hasPriorityServiceTierSpecialSetting(log.specialSettings);
                                    const fastLabel = t(
                                      hasUltrafast
                                        ? "logs.billingDetails.ultrafast"
                                        : "logs.billingDetails.fast"
                                    );
                                    const fastTitle = t(
                                      hasUltrafast
                                        ? "logs.billingDetails.ultrafastPriority"
                                        : "logs.billingDetails.fastPriority"
                                    );
                                    const hasContext1m = Boolean(log.context1mApplied);
                                    if (hasFast && hasContext1m) {
                                      return (
                                        <Badge
                                          variant="outline"
                                          className="gap-0 px-0.5 text-[9px] leading-3"
                                          title={t("logs.billingDetails.combinedFastContext", {
                                            fast: fastLabel,
                                            context: "1M",
                                          })}
                                        >
                                          <span className="text-orange-700 dark:text-orange-300">
                                            {fastLabel}
                                          </span>
                                          <span className="text-muted-foreground">·</span>
                                          <span className="text-purple-700 dark:text-purple-300">
                                            1M
                                          </span>
                                        </Badge>
                                      );
                                    }
                                    return (
                                      <>
                                        {hasFast && (
                                          <Badge
                                            variant="outline"
                                            className="text-[10px] leading-tight px-1 bg-orange-50 text-orange-700 border-orange-200 dark:bg-orange-950/30 dark:text-orange-300 dark:border-orange-800"
                                            title={fastTitle}
                                          >
                                            {fastLabel}
                                          </Badge>
                                        )}
                                        {hasContext1m && (
                                          <Badge
                                            variant="outline"
                                            className="text-[10px] leading-tight px-1 bg-purple-50 text-purple-700 border-purple-200 dark:bg-purple-950/30 dark:text-purple-300 dark:border-purple-800"
                                          >
                                            1M
                                          </Badge>
                                        )}
                                      </>
                                    );
                                  })()}
                                </span>
                              </TooltipTrigger>
                              {renderCostTooltip(log)}
                            </Tooltip>
                          </TooltipProvider>
                        ) : (
                          "-"
                        )}
                      </div>
                    )}

                    {/* Performance */}
                    {hidePerformanceColumn ? null : (
                      <div
                        className={cn(
                          "text-right font-mono text-xs px-1.5",
                          compact ? COMPACT_COLUMN_CLASS.performance : "flex-[0.8] min-w-[80px]"
                        )}
                      >
                        {(() => {
                          const rate = calculateOutputRate(
                            log.outputTokens,
                            log.durationMs,
                            log.firstByteMs
                          );
                          const hideRate = shouldHideOutputRate(
                            rate,
                            log.durationMs,
                            log.firstByteMs
                          );
                          const ttftLine =
                            log.ttftMs != null && log.ttftMs > 0
                              ? `${t("logs.details.performance.ttftShort")} ${formatDuration(log.ttftMs)}`
                              : null;
                          const rateLine =
                            rate !== null && !hideRate ? `${rate.toFixed(0)} tok/s` : null;

                          return (
                            <TooltipProvider>
                              <Tooltip delayDuration={250}>
                                <TooltipTrigger asChild>
                                  <div className="flex flex-col items-end cursor-help">
                                    <span>{formatDuration(log.durationMs)}</span>
                                    {ttftLine && (
                                      <span className="text-muted-foreground text-[10px]">
                                        {ttftLine}
                                      </span>
                                    )}
                                    {rateLine && (
                                      <span className="text-muted-foreground text-[10px]">
                                        {rateLine}
                                      </span>
                                    )}
                                  </div>
                                </TooltipTrigger>
                                <TooltipContent align="end" className="text-xs space-y-1">
                                  <div>
                                    {t("logs.details.performance.duration")}:{" "}
                                    {formatDuration(log.durationMs)}
                                  </div>
                                  {log.ttftMs != null && (
                                    <div>
                                      {t("logs.details.performance.ttft")}:{" "}
                                      {formatDuration(log.ttftMs)}
                                    </div>
                                  )}
                                  {log.firstByteMs != null && (
                                    <div>
                                      {t("logs.details.performance.ttfb")}:{" "}
                                      {formatDuration(log.firstByteMs)}
                                    </div>
                                  )}
                                  {rate !== null && !hideRate && (
                                    <div>
                                      {t("logs.details.performance.outputRate")}: {rate.toFixed(1)}{" "}
                                      tok/s
                                    </div>
                                  )}
                                </TooltipContent>
                              </Tooltip>
                            </TooltipProvider>
                          );
                        })()}
                      </div>
                    )}

                    {/* Status */}
                    <div
                      className={cn(
                        "flex-[0.7] min-w-[70px] pr-3",
                        compact && COMPACT_COLUMN_CLASS.status
                      )}
                    >
                      {disableDetailDialog ? (
                        <StatusBadgeOnly statusCode={log.statusCode} />
                      ) : (
                        <ErrorDetailsDialog
                          statusCode={log.statusCode}
                          errorMessage={log.errorMessage}
                          providerChain={log.providerChain}
                          routingTrace={log.routingTrace}
                          compact={compact}
                          sessionId={log.sessionId}
                          sourceSessionId={log.sourceSessionId}
                          sessionIdentityKind={log.sessionIdentityKind}
                          requestSequence={log.requestSequence}
                          requestId={log.id}
                          blockedBy={log.blockedBy}
                          blockedReason={log.blockedReason}
                          isReplay={log.isReplay}
                          replaySourceRequestId={log.replaySourceRequestId}
                          originalModel={log.originalModel}
                          currentModel={log.model}
                          actualResponseModel={log.actualResponseModel}
                          userAgent={log.userAgent}
                          clientIp={log.clientIp}
                          messagesCount={log.messagesCount}
                          endpoint={log.endpoint}
                          billingModelSource={billingModelSource}
                          specialSettings={log.specialSettings}
                          inputTokens={log.inputTokens}
                          outputTokens={log.outputTokens}
                          cacheCreationInputTokens={log.cacheCreationInputTokens}
                          cacheCreation5mInputTokens={log.cacheCreation5mInputTokens}
                          cacheCreation1hInputTokens={log.cacheCreation1hInputTokens}
                          cacheReadInputTokens={log.cacheReadInputTokens}
                          cacheTtlApplied={log.cacheTtlApplied}
                          theoreticalCacheTokens={log.theoreticalCacheTokens}
                          cacheScoreEligible={log.cacheScoreEligible}
                          cacheScoreExcludedReason={log.cacheScoreExcludedReason}
                          cacheInputTotal={log.cacheInputTotal}
                          actualCacheRate={log.actualCacheRate}
                          theoreticalCacheRate={log.theoreticalCacheRate}
                          requestCacheCoefficientBp={log.requestCacheCoefficientBp}
                          requestCacheMetricAvailability={log.requestCacheMetricAvailability}
                          swapCacheTtlApplied={log.swapCacheTtlApplied}
                          costUsd={log.costUsd}
                          costMultiplier={log.costMultiplier}
                          groupCostMultiplier={log.groupCostMultiplier}
                          costBreakdown={log.costBreakdown}
                          hedgeLosers={log.hedgeLosers}
                          context1mApplied={log.context1mApplied}
                          durationMs={log.durationMs}
                          ttftMs={log.ttftMs}
                          firstByteMs={log.firstByteMs}
                          externalOpen={dialogState.logId === log.id ? true : undefined}
                          onOpenChange={setDetailsSheetOpen}
                          onExternalOpenChange={(open) => {
                            if (!open) setDialogState({ logId: null, scrollToRedirect: false });
                          }}
                          scrollToRedirect={
                            dialogState.logId === log.id && dialogState.scrollToRedirect
                          }
                          initialTab={
                            dialogState.logId === log.id ? dialogState.targetTab : undefined
                          }
                          initialExpandedChainIndex={
                            dialogState.logId === log.id
                              ? dialogState.expandedChainIndex
                              : undefined
                          }
                        />
                      )}
                    </div>
                  </div>
                );
              })}
            </div>
          </div>
        </div>
      </div>

      {/* Scroll to top button */}
      {hideScrollToTop ? null : showScrollToTop ? (
        <Button
          variant="outline"
          size="sm"
          className="fixed bottom-8 right-8 shadow-lg z-50"
          onClick={scrollToTop}
        >
          <ArrowUp className="h-4 w-4 mr-1" />
          {t("logs.table.scrollToTop")}
        </Button>
      ) : null}

      <IpDetailsDialog
        ip={ipDialogValue}
        open={ipDialogOpen}
        onOpenChange={setIpDialogOpen}
        lookupMode={ipLookupMode}
      />
    </div>
  );
}
