"use client";

import { useQuery, useQueryClient } from "@tanstack/react-query";
import { ChevronDown, Expand, Filter, Minimize2, RefreshCw, X } from "lucide-react";
import { useSearchParams } from "next/navigation";
import { useLocale, useTranslations } from "next-intl";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { toast } from "sonner";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import { Switch } from "@/components/ui/switch";
import { useFullscreen } from "@/hooks/use-fullscreen";
import { useRouter } from "@/i18n/routing";
import { getKeys } from "@/lib/api-client/v1/actions/keys";
import type { OverviewData } from "@/lib/api-client/v1/actions/overview";
import { getOverviewData } from "@/lib/api-client/v1/actions/overview";
import { getProviders } from "@/lib/api-client/v1/actions/providers";
import { getSystemSettings } from "@/lib/api-client/v1/actions/system-config";
import { getHiddenColumns, type LogsTableColumn } from "@/lib/column-visibility";
import { cn } from "@/lib/utils";
import type { CurrencyCode } from "@/lib/utils/currency";
import { formatCurrency } from "@/lib/utils/currency";
import type { Key } from "@/types/key";
import type { ProviderDisplay } from "@/types/provider";
import type { BillingModelSource, SystemSettings } from "@/types/system-config";
import { buildLogsUrlQuery, parseLogsUrlFilters } from "../_utils/logs-query";
import { COMPACT_DEFAULT_HIDDEN_COLUMNS } from "../_utils/logs-layout";
import {
  DEFAULT_LOGS_REFRESH_INTERVAL_MS,
  resetUsageLogsPages,
  STATS_REFRESH_INTERVAL_MS,
  USAGE_LOGS_QUERY_KEY_PREFIX,
  useLogsRefreshEngine,
  useLogsRefreshPreference,
} from "../_utils/logs-refresh";
import type { UsageLogsStreamStatus } from "../_utils/usage-logs-stream";
import { ColumnVisibilityDropdown } from "./column-visibility-dropdown";
import { LogsRefreshControl } from "./logs-refresh-control";
import { QuickUserFilter } from "./quick-user-filter";
import { UsageLogsFilters } from "./usage-logs-filters";
import { UsageLogsStatsPanel } from "./usage-logs-stats-panel";
import { VirtualizedLogsTable, type VirtualizedLogsTableFilters } from "./virtualized-logs-table";

const EMPTY_PROVIDERS: ProviderDisplay[] = [];
const EMPTY_KEYS: Key[] = [];

interface UsageLogsViewVirtualizedProps {
  isAdmin: boolean;
  userId: number;
  providers?: ProviderDisplay[];
  initialKeys?: Key[];
  currencyCode?: CurrencyCode;
  billingModelSource?: BillingModelSource;
  serverTimeZone?: string;
  /**
   * 刷新间隔的**默认值覆盖**（毫秒；本机偏好未设置时生效）。使用记录页现在由
   * `useLogsRefreshPreference` 管理间隔，用户在页面上选的值存 localStorage。
   * 这个 prop 留给「部署侧想改出厂默认」时接入（如 Go 壳注入的环境变量），
   * 未提供时用 `DEFAULT_LOGS_REFRESH_INTERVAL_MS`（3 秒）。
   */
  logsRefreshIntervalMs?: number;
}

async function fetchOverviewData(): Promise<OverviewData> {
  const result = await getOverviewData();
  if (!result.ok) {
    throw new Error(result.error || "FETCH_OVERVIEW_FAILED");
  }
  return result.data;
}

function UsageLogsViewContent({
  isAdmin,
  userId,
  providers,
  initialKeys,
  currencyCode = "USD",
  billingModelSource = "original",
  serverTimeZone,
  logsRefreshIntervalMs,
}: UsageLogsViewVirtualizedProps) {
  const t = useTranslations("dashboard");
  const tc = useTranslations("customs");
  const locale = useLocale();
  const router = useRouter();
  const _params = useSearchParams();
  const queryClientInstance = useQueryClient();
  const [isManualRefreshing, setIsManualRefreshing] = useState(false);
  // 手动刷新计数器：统计汇总面板（非 react-query）依赖它来与列表的手动刷新联动重拉。
  const [statsRefreshKey, setStatsRefreshKey] = useState(0);
  const refreshTimeoutRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  // 自动刷新偏好（模式 + 间隔）：本机偏好，存 localStorage；间隔为 0 即「关闭」。
  const refresh = useLogsRefreshPreference(userId, logsRefreshIntervalMs);
  const [streamStatus, setStreamStatus] = useState<UsageLogsStreamStatus>("idle");
  // 向下翻历史时暂停自动刷新（避免把用户正在看的位置顶走）。全屏与内嵌两个表格同时挂载，
  // 各报各的滚动位置：只认当前展示的那一份，否则隐藏那份的滚动位置会冻结全屏。
  const [browsingSources, setBrowsingSources] = useState({ inline: false, fullscreen: false });
  const handleInlineHistoryBrowsingChange = useCallback((browsing: boolean) => {
    setBrowsingSources((previous) =>
      previous.inline === browsing ? previous : { ...previous, inline: browsing }
    );
  }, []);
  const handleFullscreenHistoryBrowsingChange = useCallback((browsing: boolean) => {
    setBrowsingSources((previous) =>
      previous.fullscreen === browsing ? previous : { ...previous, fullscreen: browsing }
    );
  }, []);
  // 详情（Sheet）打开期间也暂停自动刷新：新行 prepend 会把正在看的那一行顶走，
  // 关闭详情后滚动锚点就对不上了。
  const [isDetailsOpen, setIsDetailsOpen] = useState(false);
  const handleDetailsOpenChange = useCallback((open: boolean) => {
    setIsDetailsOpen(open);
  }, []);
  const handleStreamStatusChange = useCallback((status: UsageLogsStreamStatus) => {
    setStreamStatus(status);
  }, []);
  // 开关关掉前的非零间隔：重新打开时回到用户上次选择，而不是回落到出厂值。
  const lastIntervalRef = useRef(DEFAULT_LOGS_REFRESH_INTERVAL_MS);
  useEffect(() => {
    if (refresh.intervalMs > 0) lastIntervalRef.current = refresh.intervalMs;
  }, [refresh.intervalMs]);

  const fullscreen = useFullscreen();
  const [isFullscreenOpen, setIsFullscreenOpen] = useState(false);
  const isHistoryBrowsing = isFullscreenOpen ? browsingSources.fullscreen : browsingSources.inline;
  const [hideProviderColumn, setHideProviderColumn] = useState(false);
  const wasInFullscreenRef = useRef(false);
  const [hiddenColumns, setHiddenColumns] = useState<LogsTableColumn[]>([]);

  // Load initial hidden columns from localStorage
  useEffect(() => {
    const stored = getHiddenColumns(userId, "usage-logs", COMPACT_DEFAULT_HIDDEN_COLUMNS);
    setHiddenColumns(stored);
  }, [userId]);

  const resetFullscreenState = useCallback(() => {
    setIsFullscreenOpen(false);
    setHideProviderColumn(false);
    wasInFullscreenRef.current = false;
  }, []);

  const msFormatter = useMemo(
    () =>
      new Intl.NumberFormat(locale, {
        style: "unit",
        unit: "millisecond",
        unitDisplay: "narrow",
        maximumFractionDigits: 0,
      }),
    [locale]
  );

  const secFormatter = useMemo(
    () =>
      new Intl.NumberFormat(locale, {
        style: "unit",
        unit: "second",
        unitDisplay: "narrow",
        maximumFractionDigits: 1,
      }),
    [locale]
  );

  const formatResponseTime = useCallback(
    (ms: number) => {
      if (ms < 1000) return msFormatter.format(ms);
      return secFormatter.format(ms / 1000);
    },
    [msFormatter, secFormatter]
  );

  const shouldFetchSettings = !currencyCode || !billingModelSource;
  const { data: systemSettings } = useQuery<SystemSettings>({
    queryKey: ["system-settings"],
    queryFn: getSystemSettings,
    enabled: shouldFetchSettings || isFullscreenOpen,
  });

  const resolvedCurrencyCode = currencyCode ?? systemSettings?.currencyDisplay ?? "USD";
  const resolvedBillingModelSource =
    billingModelSource ?? systemSettings?.billingModelSource ?? "original";

  const { data: providersData = EMPTY_PROVIDERS, isLoading: isProvidersLoading } = useQuery<
    ProviderDisplay[]
  >({
    queryKey: ["usage-log-providers"],
    queryFn: getProviders,
    enabled: isAdmin && providers === undefined,
    placeholderData: EMPTY_PROVIDERS,
  });

  const { data: keysResult, isLoading: isKeysLoading } = useQuery({
    queryKey: ["usage-log-keys", userId],
    queryFn: () => getKeys(userId),
    enabled: !isAdmin && initialKeys === undefined,
  });

  const resolvedProviders = providers ?? providersData;
  const resolvedKeys =
    initialKeys ?? (keysResult?.ok && keysResult.data ? keysResult.data : EMPTY_KEYS);

  // Use useSearchParams hook for client-side URL reactivity
  // Note: searchParams props from server don't update on client-side navigation
  const filters = useMemo<VirtualizedLogsTableFilters>(() => {
    const { page: _page, ...parsed } = parseLogsUrlFilters({
      userId: _params.get("userId") ?? undefined,
      keyId: _params.get("keyId") ?? undefined,
      providerId: _params.get("providerId") ?? undefined,
      sessionId: _params.get("sessionId") ?? undefined,
      startTime: _params.get("startTime") ?? undefined,
      endTime: _params.get("endTime") ?? undefined,
      statusCode: _params.get("statusCode") ?? undefined,
      model: _params.get("model") ?? undefined,
      actualResponseModelMismatch: _params.get("actualResponseModelMismatch") ?? undefined,
      endpoint: _params.get("endpoint") ?? undefined,
      minRetry: _params.get("minRetry") ?? undefined,
      replayFilter: _params.get("replayFilter") ?? undefined,
      conversionDirection: _params.get("conversionDirection") ?? undefined,
      conversionFilter: _params.get("conversionFilter") ?? undefined,
      page: _params.get("page") ?? undefined,
    });

    return parsed;
  }, [_params]);

  // 自动刷新总开关：关闭、翻历史、开详情三者任一都停；全屏概览与列表共用这一个判据。
  const autoRefreshEnabled = refresh.intervalMs > 0 && !isHistoryBrowsing && !isDetailsOpen;

  // 全屏概览：首次进入取一次（enabled 不随暂停变化，暂停时保留已取到的数据），
  // 轮询间隔跟随列表的自动刷新间隔；关闭/暂停时不再轮询。
  const { data: overviewData } = useQuery<OverviewData>({
    queryKey: ["overview-data"],
    queryFn: fetchOverviewData,
    enabled: isFullscreenOpen,
    refetchInterval: isFullscreenOpen && autoRefreshEnabled ? refresh.intervalMs : false,
    refetchOnWindowFocus: false,
  });

  // 自动刷新引擎：拉取模式按间隔取新行，推送模式订阅 SSE 信号后取新行；两者都另有
  // 首页兜底重取（覆盖在途行的用量/计费落库）。间隔为 0（关闭）或正在翻历史时不自刷。
  //
  // 全屏内与全屏外由**同一个**引擎驱动：两个表格读同一份 query 缓存，全屏只是换个展示容器；
  // 若各挂一份轮询，会回到「每 tick 重取所有页」的老行为，并可能双写同一缓存。
  const logsQueryKey = useMemo(() => [USAGE_LOGS_QUERY_KEY_PREFIX, filters], [filters]);
  const { manualRefresh } = useLogsRefreshEngine({
    queryKey: logsQueryKey,
    filters,
    mode: refresh.mode,
    intervalMs: refresh.intervalMs,
    enabled: autoRefreshEnabled,
    onStreamStatusChange: handleStreamStatusChange,
  });

  const handleAutoRefreshToggle = useCallback(
    (next: boolean) => {
      refresh.setIntervalMs(next ? lastIntervalRef.current : 0);
    },
    [refresh]
  );

  const handleManualRefresh = useCallback(async () => {
    setIsManualRefreshing(true);
    // 同时刷新底部调用历史（react-query）与顶部统计汇总（refreshKey 触发）。
    setStatsRefreshKey((k) => k + 1);
    // 先换代再清回首页重取（而非 invalidate）：invalidate 会留下「新页 0 + 旧页 1」，两者之间的行
    // 两边都不覆盖，滚动时会跳过一段；换代则让重取期间仍存活的自动请求一律作废，不会回写。
    // 理由与代价见 resetUsageLogsPages 与 manualRefresh 的注释。
    await manualRefresh(() => resetUsageLogsPages(queryClientInstance));
    if (refreshTimeoutRef.current) {
      clearTimeout(refreshTimeoutRef.current);
    }
    refreshTimeoutRef.current = setTimeout(() => setIsManualRefreshing(false), 500);
  }, [manualRefresh, queryClientInstance]);

  const handleEnterFullscreen = useCallback(async () => {
    if (!fullscreen.supported) return;

    wasInFullscreenRef.current = false;

    try {
      await fullscreen.request(document.documentElement);
      setIsFullscreenOpen(true);
    } catch (error) {
      console.error("[UsageLogsViewVirtualized] Failed to enter fullscreen", error);
      toast.error(t("logs.error.loadFailed"));
    }
  }, [fullscreen, t]);

  const handleExitFullscreen = useCallback(async () => {
    resetFullscreenState();
    await fullscreen.exit();
  }, [fullscreen, resetFullscreenState]);

  useEffect(() => {
    if (!isFullscreenOpen) return;

    if (fullscreen.isFullscreen) {
      wasInFullscreenRef.current = true;
      return;
    }

    if (wasInFullscreenRef.current) {
      resetFullscreenState();
    }
  }, [fullscreen.isFullscreen, isFullscreenOpen, resetFullscreenState]);

  useEffect(() => {
    if (!isFullscreenOpen) return;

    const onKeyDown = (event: KeyboardEvent) => {
      if (event.defaultPrevented) return;
      if (event.key === "Escape") {
        void handleExitFullscreen();
      }
    };

    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [handleExitFullscreen, isFullscreenOpen]);

  const handleFilterChange = (newFilters: Omit<typeof filters, "page">) => {
    const query = buildLogsUrlQuery(newFilters);
    router.push(`/dashboard/logs?${query.toString()}`);
  };

  // 快捷用户下拉即时生效：filters 本身不含 page，故换用户必然回到第一页。
  // 换用户即换维度，上一个用户的 keyId 对新用户无意义（会筛出空列表），一并清掉。
  const handleQuickUserChange = (nextUserId: number | undefined) => {
    handleFilterChange({ ...filters, userId: nextUserId, keyId: undefined });
  };

  useEffect(() => {
    return () => {
      if (refreshTimeoutRef.current) {
        clearTimeout(refreshTimeoutRef.current);
      }
    };
  }, []);

  const statsFilters = filters;

  const hasStatsFilters = Object.entries(statsFilters).some(
    ([key, value]) =>
      value !== undefined && value !== false && !(key === "replayFilter" && value === "all")
  );

  const activeFilterCount = useMemo(() => {
    let count = 0;
    if (statsFilters.startTime || statsFilters.endTime) count++;
    if (statsFilters.userId !== undefined) count++;
    if (statsFilters.keyId !== undefined) count++;
    if (statsFilters.providerId !== undefined) count++;
    if (statsFilters.sessionId) count++;
    if (statsFilters.statusCode !== undefined || statsFilters.excludeStatusCode200) count++;
    if (statsFilters.model) count++;
    if (statsFilters.actualResponseModelMismatch) count++;
    if (statsFilters.endpoint) count++;
    if (statsFilters.minRetryCount !== undefined && statsFilters.minRetryCount > 0) count++;
    if (statsFilters.replayFilter && statsFilters.replayFilter !== "all") count++;
    if (statsFilters.conversionDirection) count++;
    if (statsFilters.conversionFilter) count++;
    return count;
  }, [statsFilters]);
  const [isFilterOpen, setIsFilterOpen] = useState(activeFilterCount > 0);

  return (
    <>
      <div className="flex min-h-0 min-w-0 w-full max-w-full grow shrink-0 flex-col gap-2 overflow-x-clip">
        {/* Stats Summary */}
        {hasStatsFilters && (
          <UsageLogsStatsPanel
            filters={statsFilters}
            currencyCode={resolvedCurrencyCode}
            refreshKey={statsRefreshKey}
            autoRefreshIntervalMs={autoRefreshEnabled ? STATS_REFRESH_INTERVAL_MS : 0}
          />
        )}

        {/* Toolbar + Filter */}
        <Collapsible open={isFilterOpen} onOpenChange={setIsFilterOpen}>
          <div className="flex min-w-0 max-w-full flex-wrap items-center justify-between gap-2">
            {/* Left: Filter trigger + collapsed-state quick user filter */}
            <div className="flex min-w-0 max-w-full flex-wrap items-center gap-1.5 sm:gap-2">
              <CollapsibleTrigger asChild>
                <button
                  type="button"
                  className="inline-flex min-h-11 max-w-full items-center gap-1.5 rounded-lg border border-border/60 bg-card px-3 py-1.5 text-left text-sm text-muted-foreground hover:text-foreground hover:border-border cursor-pointer select-none transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2 sm:min-h-8"
                >
                  <Filter className="h-3.5 w-3.5 shrink-0" />
                  <span className="break-words whitespace-normal">{t("title.filterCriteria")}</span>
                  {activeFilterCount > 0 && (
                    <Badge
                      variant="secondary"
                      className="bg-primary/10 text-primary text-[10px] h-4.5 min-w-[18px] px-1 rounded-full"
                    >
                      {activeFilterCount}
                    </Badge>
                  )}
                  <ChevronDown
                    className={cn(
                      "h-3.5 w-3.5 text-muted-foreground/50 transition-transform duration-200",
                      isFilterOpen && "rotate-180"
                    )}
                  />
                </button>
              </CollapsibleTrigger>

              {isAdmin && !isFilterOpen && (
                <QuickUserFilter userId={filters.userId} onUserChange={handleQuickUserChange} />
              )}

              {/* 清除筛选不必先展开面板：有生效筛选时就地一键回到无筛选。 */}
              {activeFilterCount > 0 ? (
                <Button
                  variant="ghost"
                  size="sm"
                  className="min-h-11 gap-1 px-2 text-xs text-muted-foreground hover:text-foreground sm:min-h-8"
                  onClick={() => router.push("/dashboard/logs")}
                >
                  <X className="h-3.5 w-3.5" />
                  {t("logs.filters.reset")}
                </Button>
              ) : null}
            </div>

            {/* Right: Table controls */}
            <div className="flex min-w-0 max-w-full flex-wrap items-center justify-end gap-1 sm:gap-1.5">
              <ColumnVisibilityDropdown
                userId={userId}
                tableId="usage-logs"
                onVisibilityChange={setHiddenColumns}
              />

              <Button
                variant="ghost"
                size="icon"
                onClick={() => void handleEnterFullscreen()}
                className="h-11 w-11 sm:h-8 sm:w-8"
                aria-label={t("logs.actions.fullscreen")}
              >
                <Expand className="h-3.5 w-3.5" />
              </Button>

              <Button
                variant="ghost"
                size="icon"
                onClick={handleManualRefresh}
                className="h-11 w-11 sm:h-8 sm:w-8"
                disabled={isFullscreenOpen}
                aria-label={t("logs.actions.refresh")}
              >
                <RefreshCw className={cn("h-3.5 w-3.5", isManualRefreshing && "animate-spin")} />
              </Button>

              <label className="flex min-h-11 min-w-11 cursor-pointer items-center justify-center gap-1.5 ml-1 pl-2 border-l border-border/40 sm:min-h-0 sm:min-w-0">
                {refresh.intervalMs > 0 && (
                  <span className="relative flex h-1.5 w-1.5">
                    <span className="absolute inline-flex h-full w-full animate-ping rounded-full bg-emerald-400 opacity-75" />
                    <span className="relative inline-flex h-1.5 w-1.5 rounded-full bg-emerald-500" />
                  </span>
                )}
                <Switch
                  checked={refresh.intervalMs > 0}
                  onCheckedChange={handleAutoRefreshToggle}
                  disabled={isFullscreenOpen}
                  aria-label={
                    refresh.intervalMs > 0
                      ? t("logs.actions.stopAutoRefresh")
                      : t("logs.actions.startAutoRefresh")
                  }
                />
              </label>

              <LogsRefreshControl
                mode={refresh.mode}
                intervalMs={refresh.intervalMs}
                onModeChange={refresh.setMode}
                onIntervalChange={refresh.setIntervalMs}
                streamStatus={streamStatus}
                disabled={isFullscreenOpen}
              />
            </div>
          </div>

          <CollapsibleContent forceMount className={cn(!isFilterOpen && "hidden")}>
            <div className="mt-2 rounded-lg border border-border/60 bg-card/40 p-3 [&_input:not([type=checkbox])]:min-h-11 [&_button:not([role=checkbox]):not([role=switch])]:min-h-11 sm:[&_input:not([type=checkbox])]:min-h-0 sm:[&_button:not([role=checkbox]):not([role=switch])]:min-h-0">
              <UsageLogsFilters
                isAdmin={isAdmin}
                providers={resolvedProviders}
                initialKeys={resolvedKeys}
                filters={filters}
                onChange={handleFilterChange}
                onReset={() => router.push("/dashboard/logs")}
                isProvidersLoading={isProvidersLoading}
                isKeysLoading={isKeysLoading}
                serverTimeZone={serverTimeZone}
              />
            </div>
          </CollapsibleContent>
        </Collapsible>

        {/* Table */}
        <div className="flex min-h-0 min-w-0 w-full max-w-full grow shrink-0 flex-col overflow-hidden rounded-lg border border-border/60">
          <VirtualizedLogsTable
            filters={filters}
            currencyCode={resolvedCurrencyCode}
            billingModelSource={resolvedBillingModelSource}
            autoRefreshEnabled={false}
            hiddenColumns={hiddenColumns}
            serverTimeZone={serverTimeZone}
            compact
            fillViewport
            viewportFillKey={`${isFilterOpen}-${hasStatsFilters}-${activeFilterCount}`}
            onHistoryBrowsingChange={handleInlineHistoryBrowsingChange}
            onDetailsOpenChange={handleDetailsOpenChange}
            onApplyFilters={handleFilterChange}
          />
        </div>
      </div>

      {isFullscreenOpen ? (
        <div
          className="fixed inset-0 z-[70] bg-background flex flex-col"
          role="dialog"
          aria-modal="true"
        >
          <div className="h-14 border-b bg-background/95 backdrop-blur supports-[backdrop-filter]:bg-background/70 flex items-center justify-between px-6 gap-4">
            <div className="min-w-0">
              <div className="text-base font-semibold tracking-tight truncate">
                {systemSettings?.siteTitle ?? t("title.usageLogs")}
              </div>
            </div>

            <div className="flex items-center gap-4">
              <Button
                variant="outline"
                size="sm"
                onClick={() => void handleExitFullscreen()}
                className="gap-2"
              >
                <Minimize2 className="h-4 w-4" />
                {t("logs.actions.exitFullscreen")}
              </Button>

              <div className="hidden md:flex items-stretch h-full divide-x divide-border/50">
                <div className="px-5 flex flex-col justify-center">
                  <div className="text-[10px] uppercase tracking-wider text-muted-foreground font-semibold">
                    {tc("metrics.concurrent")}
                  </div>
                  <div className="font-mono text-xl font-bold tabular-nums leading-none">
                    {overviewData?.concurrentSessions ?? 0}
                  </div>
                </div>
                <div className="px-5 flex flex-col justify-center">
                  <div className="text-[10px] uppercase tracking-wider text-muted-foreground font-semibold">
                    {tc("metrics.todayRequests")}
                  </div>
                  <div className="font-mono text-xl font-bold tabular-nums leading-none">
                    {overviewData?.todayRequests ?? 0}
                  </div>
                </div>
                <div className="px-5 flex flex-col justify-center">
                  <div className="text-[10px] uppercase tracking-wider text-muted-foreground font-semibold">
                    {tc("metrics.todayCost")}
                  </div>
                  <div className="font-mono text-xl font-bold tabular-nums leading-none">
                    {formatCurrency(overviewData?.todayCost ?? 0, resolvedCurrencyCode, 2)}
                  </div>
                </div>
                <div className="pl-5 flex flex-col justify-center">
                  <div className="text-[10px] uppercase tracking-wider text-muted-foreground font-semibold">
                    {tc("metrics.avgResponse")}
                  </div>
                  <div className="font-mono text-xl font-bold tabular-nums leading-none">
                    {formatResponseTime(overviewData?.avgResponseTime ?? 0)}
                  </div>
                </div>
              </div>
            </div>
          </div>

          <div className="group fixed top-20 right-0 z-[80] flex items-start translate-x-[calc(100%-6px)] hover:translate-x-0 focus-within:translate-x-0 transition-transform duration-300">
            <div className="w-1.5 h-16 bg-primary/20 group-hover:bg-primary/50 rounded-l-sm mt-4" />
            <div className="bg-popover border border-r-0 shadow-xl rounded-l-lg p-4 w-72 flex flex-col gap-3">
              <div className="flex items-center justify-between gap-3">
                <div className="text-sm font-medium">{t("logs.table.hideProviderColumn")}</div>
                <Switch
                  checked={hideProviderColumn}
                  onCheckedChange={setHideProviderColumn}
                  aria-label={t("logs.table.hideProviderColumn")}
                />
              </div>
            </div>
          </div>

          <div className="flex-1 min-w-0 p-4">
            <VirtualizedLogsTable
              filters={filters}
              currencyCode={resolvedCurrencyCode}
              billingModelSource={resolvedBillingModelSource}
              autoRefreshEnabled={false}
              hideStatusBar={true}
              hideScrollToTop={true}
              hiddenColumns={hideProviderColumn ? ["provider"] : undefined}
              bodyClassName="h-[calc(var(--cch-viewport-height,100vh)_-_56px_-_32px_-_40px)]"
              serverTimeZone={serverTimeZone}
              compact
              onHistoryBrowsingChange={handleFullscreenHistoryBrowsingChange}
              onDetailsOpenChange={handleDetailsOpenChange}
              onApplyFilters={handleFilterChange}
            />
          </div>
        </div>
      ) : null}
    </>
  );
}

export function UsageLogsViewVirtualized(props: UsageLogsViewVirtualizedProps) {
  return <UsageLogsViewContent {...props} />;
}
