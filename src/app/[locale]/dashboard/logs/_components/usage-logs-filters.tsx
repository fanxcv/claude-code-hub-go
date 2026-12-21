"use client";

import { format } from "date-fns";
import { ChevronDown, Clock, Download, Network, Server, User } from "lucide-react";
import { useTranslations } from "next-intl";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { toast } from "sonner";
import { Button } from "@/components/ui/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { Progress } from "@/components/ui/progress";
import {
  downloadUsageLogsExport,
  getUsageLogsExportStatus,
  startUsageLogsExport,
  type UsageLogsExportStatus,
} from "@/lib/api-client/v1/actions/usage-logs";
import { getErrorMessage } from "@/lib/utils/error-messages";
import type { Key } from "@/types/key";
import type { ProviderDisplay } from "@/types/provider";
import { detectQuickTimePreset, getQuickTimeRange } from "../_utils/time-range";
import { ActiveFiltersDisplay } from "./filters/active-filters-display";
import { FilterSection } from "./filters/filter-section";
import { IdentityFilters } from "./filters/identity-filters";
import { type FilterPreset, QuickFiltersBar } from "./filters/quick-filters-bar";
import { RequestFilters } from "./filters/request-filters";
import { StatusFilters } from "./filters/status-filters";
import { TimeFilters } from "./filters/time-filters";
import type { UsageLogFilters } from "./filters/types";

// Valid keys for UsageLogFilters - strip any runtime-leaked fields like 'page'
const VALID_FILTER_KEYS: (keyof UsageLogFilters)[] = [
  "userId",
  "keyId",
  "providerId",
  "sessionId",
  "startTime",
  "endTime",
  "statusCode",
  "excludeStatusCode200",
  "model",
  "actualResponseModelMismatch",
  "endpoint",
  "minRetryCount",
  "replayFilter",
  "conversionDirection",
  "conversionFilter",
];

function sanitizeFilters(filters: UsageLogFilters): UsageLogFilters {
  const result: UsageLogFilters = {};
  for (const key of VALID_FILTER_KEYS) {
    if (filters[key] !== undefined) {
      (result as Record<string, unknown>)[key] = filters[key];
    }
  }
  return result;
}

interface UsageLogsFiltersProps {
  isAdmin: boolean;
  providers: ProviderDisplay[];
  initialKeys: Key[];
  isProvidersLoading?: boolean;
  isKeysLoading?: boolean;
  filters: UsageLogFilters;
  onChange: (filters: UsageLogFilters) => void;
  onReset: () => void;
  serverTimeZone?: string;
}

export function UsageLogsFilters({
  isAdmin,
  providers,
  initialKeys,
  isProvidersLoading = false,
  isKeysLoading = false,
  filters,
  onChange,
  onReset,
  serverTimeZone,
}: UsageLogsFiltersProps) {
  const t = useTranslations("dashboard");
  const tErrors = useTranslations("errors");

  const [localFilters, setLocalFilters] = useState<UsageLogFilters>(filters);
  const [isExporting, setIsExporting] = useState(false);
  const [exportStatus, setExportStatus] = useState<UsageLogsExportStatus | null>(null);
  // 导出结果就地展示（就在触发钮旁边）：只看底部 toast 容易错过，而进度条完成即消失。
  const [exportResult, setExportResult] = useState<"success" | "error" | null>(null);
  const exportRunIdRef = useRef(0);
  const exportResultTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  useEffect(
    () => () => {
      if (exportResultTimerRef.current !== null) clearTimeout(exportResultTimerRef.current);
    },
    []
  );

  // Track users and keys for display name resolution
  const [availableUsers, setAvailableUsers] = useState<Array<{ id: number; name: string }>>([]);
  const [keys, setKeys] = useState<Key[]>(initialKeys);

  const userMap = useMemo(
    () => new Map(availableUsers.map((user) => [user.id, user.name])),
    [availableUsers]
  );

  const keyMap = useMemo(() => new Map(keys.map((key) => [key.id, key.name])), [keys]);

  const providerMap = useMemo(
    () => new Map(providers.map((provider) => [provider.id, provider.name])),
    [providers]
  );

  const displayNames = useMemo(
    () => ({
      getUserName: (id: number) => userMap.get(id),
      getKeyName: (id: number) => keyMap.get(id),
      getProviderName: (id: number) => providerMap.get(id),
    }),
    [userMap, keyMap, providerMap]
  );

  // Count active filters for each section
  const timeActiveCount = useMemo(() => {
    let count = 0;
    if (localFilters.startTime && localFilters.endTime) count++;
    return count;
  }, [localFilters.startTime, localFilters.endTime]);

  const identityActiveCount = useMemo(() => {
    let count = 0;
    if (isAdmin && localFilters.userId !== undefined) count++;
    if (localFilters.keyId !== undefined) count++;
    return count;
  }, [isAdmin, localFilters.userId, localFilters.keyId]);

  const requestActiveCount = useMemo(() => {
    let count = 0;
    if (isAdmin && localFilters.providerId !== undefined) count++;
    if (localFilters.model) count++;
    if (localFilters.actualResponseModelMismatch) count++;
    if (localFilters.endpoint) count++;
    if (localFilters.sessionId) count++;
    return count;
  }, [
    isAdmin,
    localFilters.providerId,
    localFilters.model,
    localFilters.actualResponseModelMismatch,
    localFilters.endpoint,
    localFilters.sessionId,
  ]);

  const statusActiveCount = useMemo(() => {
    let count = 0;
    if (localFilters.statusCode !== undefined || localFilters.excludeStatusCode200) count++;
    if (localFilters.minRetryCount !== undefined && localFilters.minRetryCount > 0) count++;
    if (localFilters.replayFilter && localFilters.replayFilter !== "all") count++;
    if (localFilters.conversionDirection) count++;
    if (localFilters.conversionFilter) count++;
    return count;
  }, [
    localFilters.statusCode,
    localFilters.excludeStatusCode200,
    localFilters.minRetryCount,
    localFilters.replayFilter,
    localFilters.conversionDirection,
    localFilters.conversionFilter,
  ]);

  // Quick filter highlight states are derived from the actual filter values, so the quick
  // filters bar, date range picker and time inputs always stay in sync no matter which
  // control changed the underlying range.
  const activePresets = useMemo<ReadonlySet<FilterPreset>>(() => {
    const presets = new Set<FilterPreset>();
    const timePreset = detectQuickTimePreset(
      localFilters.startTime,
      localFilters.endTime,
      serverTimeZone
    );
    if (timePreset) presets.add(timePreset);
    if (localFilters.excludeStatusCode200) presets.add("errors-only");
    if (localFilters.minRetryCount !== undefined && localFilters.minRetryCount > 0) {
      presets.add("show-retries");
    }
    return presets;
  }, [
    localFilters.startTime,
    localFilters.endTime,
    localFilters.excludeStatusCode200,
    localFilters.minRetryCount,
    serverTimeZone,
  ]);

  useEffect(() => {
    setLocalFilters(filters);
  }, [filters]);

  useEffect(() => {
    return () => {
      exportRunIdRef.current += 1;
    };
  }, []);

  const handleApply = useCallback(() => {
    onChange(sanitizeFilters(localFilters));
  }, [localFilters, onChange]);

  const handleReset = useCallback(() => {
    exportRunIdRef.current += 1;
    setLocalFilters({});
    setKeys([]);
    setIsExporting(false);
    setExportStatus(null);
    onReset();
  }, [onReset]);

  const downloadBlob = useCallback((blob: Blob, extension: string) => {
    const url = window.URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = url;
    a.download = `usage-logs-${format(new Date(), "yyyy-MM-dd-HHmmss")}.${extension}`;
    document.body.appendChild(a);
    a.click();
    document.body.removeChild(a);
    window.URL.revokeObjectURL(url);
  }, []);

  const handleExport = async (exportFormat: "csv" | "xlsx") => {
    const runId = exportRunIdRef.current + 1;
    exportRunIdRef.current = runId;
    setIsExporting(true);
    setExportResult(null);
    setExportStatus({
      jobId: "",
      status: "queued",
      processedRows: 0,
      totalRows: 0,
      progressPercent: 0,
      format: exportFormat,
    });

    let downloaded = false;
    try {
      const exportFilters = sanitizeFilters(localFilters);
      const startResult = await startUsageLogsExport({ ...exportFilters, format: exportFormat });
      if (exportRunIdRef.current !== runId) {
        return;
      }

      if (!startResult.ok) {
        setExportStatus(null);
        console.error("Failed to start usage logs export", startResult.error);
        toast.error(t("logs.filters.exportError"));
        return;
      }

      const jobId = startResult.data.jobId;
      const EXPORT_TIMEOUT_MS = 10 * 60 * 1000;
      const deadline = Date.now() + EXPORT_TIMEOUT_MS;

      while (true) {
        if (exportRunIdRef.current !== runId) {
          return;
        }

        if (Date.now() > deadline) {
          setExportStatus(null);
          toast.error(t("logs.filters.exportError"));
          return;
        }

        const statusResult = await getUsageLogsExportStatus(jobId);
        if (exportRunIdRef.current !== runId) {
          return;
        }

        if (!statusResult.ok) {
          setExportStatus(null);
          toast.error(t("logs.filters.exportError"));
          return;
        }

        setExportStatus(statusResult.data);

        if (statusResult.data.status === "failed") {
          toast.error(statusResult.data.error || t("logs.filters.exportError"));
          return;
        }

        if (statusResult.data.status === "completed") {
          break;
        }

        await new Promise((resolve) => window.setTimeout(resolve, 800));
      }

      const downloadResult = await downloadUsageLogsExport(jobId);
      if (exportRunIdRef.current !== runId) {
        return;
      }

      if (!downloadResult.ok) {
        toast.error(
          downloadResult.errorCode
            ? getErrorMessage(tErrors, downloadResult.errorCode, downloadResult.errorParams)
            : t("logs.filters.exportError")
        );
        return;
      }

      downloadBlob(downloadResult.data.blob, exportFormat === "xlsx" ? "xlsx" : "csv");
      downloaded = true;

      toast.success(t("logs.filters.exportSuccess"));
    } catch (error) {
      console.error("Export failed:", error);
      toast.error(t("logs.filters.exportError"));
    } finally {
      if (exportRunIdRef.current === runId) {
        setExportStatus(null);
        setIsExporting(false);
        setExportResult(downloaded ? "success" : "error");
        if (exportResultTimerRef.current !== null) clearTimeout(exportResultTimerRef.current);
        exportResultTimerRef.current = setTimeout(() => setExportResult(null), 5000);
      }
    }
  };

  const handlePresetToggle = useCallback(
    (preset: FilterPreset) => {
      const isActive = activePresets.has(preset);

      setLocalFilters((prev) => {
        const next = { ...prev };

        if (preset === "today" || preset === "this-week") {
          if (isActive) {
            delete next.startTime;
            delete next.endTime;
          } else {
            const range = getQuickTimeRange(preset, serverTimeZone);
            if (!range) return prev;
            next.startTime = range.startTime;
            next.endTime = range.endTime;
          }
        } else if (preset === "errors-only") {
          if (isActive) {
            delete next.excludeStatusCode200;
          } else {
            next.excludeStatusCode200 = true;
            next.statusCode = undefined;
          }
        } else if (preset === "show-retries") {
          if (isActive) {
            delete next.minRetryCount;
          } else {
            next.minRetryCount = 1;
          }
        }

        return next;
      });
    },
    [activePresets, serverTimeZone]
  );

  const handleRemoveFilter = useCallback((key: keyof UsageLogFilters) => {
    setLocalFilters((prev) => {
      const next = { ...prev };
      delete next[key];
      return next;
    });
  }, []);

  return (
    <div className="space-y-3">
      {/* Quick Filters Bar */}
      <QuickFiltersBar activePresets={activePresets} onPresetToggle={handlePresetToggle} />

      {/* Active Filters Display */}
      <ActiveFiltersDisplay
        filters={localFilters}
        onRemove={handleRemoveFilter}
        onClearAll={handleReset}
        displayNames={displayNames}
        isAdmin={isAdmin}
        serverTimeZone={serverTimeZone}
      />

      {/* Filter Sections */}
      <div className="grid gap-3 lg:grid-cols-2">
        {/* Time Range Section */}
        <FilterSection
          title={t("logs.filters.groups.time")}
          description={t("logs.filters.groups.timeDesc")}
          icon={Clock}
          activeCount={timeActiveCount}
          defaultOpen={true}
        >
          <TimeFilters
            filters={localFilters}
            onFiltersChange={setLocalFilters}
            serverTimeZone={serverTimeZone}
          />
        </FilterSection>

        {/* Identity Section (Admin only for User, all for Key) */}
        <FilterSection
          title={t("logs.filters.groups.identity")}
          description={t("logs.filters.groups.identityDesc")}
          icon={User}
          activeCount={identityActiveCount}
          defaultOpen={true}
        >
          <IdentityFilters
            isAdmin={isAdmin}
            filters={localFilters}
            onFiltersChange={setLocalFilters}
            initialKeys={initialKeys}
            isKeysLoading={isKeysLoading}
            onKeysChange={setKeys}
            onUsersChange={setAvailableUsers}
          />
        </FilterSection>

        {/* Request Section */}
        <FilterSection
          title={t("logs.filters.groups.request")}
          description={t("logs.filters.groups.requestDesc")}
          icon={Network}
          activeCount={requestActiveCount}
          defaultOpen={false}
        >
          <RequestFilters
            isAdmin={isAdmin}
            filters={localFilters}
            onFiltersChange={setLocalFilters}
            providers={providers}
            isProvidersLoading={isProvidersLoading}
          />
        </FilterSection>

        {/* Status Section */}
        <FilterSection
          title={t("logs.filters.groups.status")}
          description={t("logs.filters.groups.statusDesc")}
          icon={Server}
          activeCount={statusActiveCount}
          defaultOpen={false}
        >
          <StatusFilters filters={localFilters} onFiltersChange={setLocalFilters} />
        </FilterSection>
      </div>

      {/* Action Buttons */}
      <div className="flex flex-wrap items-center gap-2 pt-1">
        <Button className="min-h-11 sm:min-h-8" onClick={handleApply}>
          {t("logs.filters.apply")}
        </Button>
        <Button variant="outline" className="min-h-11 sm:min-h-8" onClick={handleReset}>
          {t("logs.filters.reset")}
        </Button>
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <Button variant="outline" className="min-h-11 sm:min-h-8" disabled={isExporting}>
              <Download className="mr-2 h-4 w-4" aria-hidden="true" />
              {isExporting ? t("logs.filters.exporting") : t("logs.filters.export")}
              <ChevronDown className="ml-2 h-4 w-4" aria-hidden="true" />
            </Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="start">
            <DropdownMenuItem onSelect={() => handleExport("csv")} disabled={isExporting}>
              {t("logs.filters.exportAsCsv")}
            </DropdownMenuItem>
            <DropdownMenuItem onSelect={() => handleExport("xlsx")} disabled={isExporting}>
              {t("logs.filters.exportAsXlsx")}
            </DropdownMenuItem>
          </DropdownMenuContent>
        </DropdownMenu>
        {isExporting && exportStatus ? (
          <div className="min-w-[220px] flex-1 space-y-1 rounded-md border border-border/60 bg-muted/30 p-3">
            <div className="flex items-center justify-between gap-3 text-xs text-muted-foreground">
              <span>
                {exportStatus.totalRows > 0
                  ? t("logs.filters.exportProgress", {
                      current: exportStatus.processedRows,
                      total: exportStatus.totalRows,
                    })
                  : t("logs.filters.exportPreparing")}
              </span>
              <span>{exportStatus.progressPercent}%</span>
            </div>
            <Progress value={Math.max(exportStatus.progressPercent, 2)} />
          </div>
        ) : null}
        {exportResult ? (
          <span
            role="status"
            className={
              exportResult === "success" ? "text-xs text-emerald-600" : "text-xs text-destructive"
            }
          >
            {exportResult === "success"
              ? t("logs.filters.exportSuccess")
              : t("logs.filters.exportError")}
          </span>
        ) : null}
      </div>
    </div>
  );
}
