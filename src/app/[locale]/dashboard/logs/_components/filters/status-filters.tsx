"use client";

import { useTranslations } from "next-intl";
import { useMemo } from "react";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import {
  CONVERSION_DIRECTIONS,
  CONVERSION_FILTERS,
  type ConversionDirection,
  type ConversionFilter,
} from "@/lib/constants/usage-logs.constants";
import { useLazyStatusCodes } from "../../_hooks/use-lazy-filter-options";
import type { UsageLogFilters } from "./types";

// Common status codes (shown immediately without loading)
const COMMON_STATUS_CODES: number[] = [200, 400, 401, 429, 500];

interface StatusFiltersProps {
  filters: UsageLogFilters;
  onFiltersChange: (filters: UsageLogFilters) => void;
}

export function StatusFilters({ filters, onFiltersChange }: StatusFiltersProps) {
  const t = useTranslations("dashboard");

  const {
    data: dynamicStatusCodes,
    isLoading: isStatusCodesLoading,
    onOpenChange: onStatusCodesOpenChange,
  } = useLazyStatusCodes();

  // Merge hard-coded and dynamic status codes (deduplicated)
  const allStatusCodes = useMemo(() => {
    const dynamicOnly = dynamicStatusCodes.filter((code) => !COMMON_STATUS_CODES.includes(code));
    return dynamicOnly;
  }, [dynamicStatusCodes]);

  const handleStatusCodeChange = (value: string) => {
    onFiltersChange({
      ...filters,
      statusCode:
        value && value !== "!200" && value !== "__all__" ? parseInt(value, 10) : undefined,
      excludeStatusCode200: value === "!200",
    });
  };

  const handleMinRetryCountChange = (e: React.ChangeEvent<HTMLInputElement>) => {
    onFiltersChange({
      ...filters,
      minRetryCount: e.target.value ? parseInt(e.target.value, 10) : undefined,
    });
  };

  const handleReplayFilterChange = (value: string) => {
    onFiltersChange({
      ...filters,
      replayFilter: value as NonNullable<UsageLogFilters["replayFilter"]>,
    });
  };

  const handleConversionDirectionChange = (value: string) => {
    onFiltersChange({
      ...filters,
      conversionDirection: value === "all" ? undefined : (value as ConversionDirection),
    });
  };

  const handleConversionFilterChange = (value: string) => {
    onFiltersChange({
      ...filters,
      conversionFilter: value === "all" ? undefined : (value as ConversionFilter),
    });
  };

  return (
    <div className="grid gap-4 sm:grid-cols-2">
      {/* Status code selector */}
      <div className="space-y-2">
        <Label>{t("logs.filters.statusCode")}</Label>
        <Select
          value={
            filters.excludeStatusCode200 ? "!200" : filters.statusCode?.toString() || "__all__"
          }
          onValueChange={handleStatusCodeChange}
          onOpenChange={onStatusCodesOpenChange}
        >
          <SelectTrigger>
            <SelectValue placeholder={t("logs.filters.allStatusCodes")} />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="__all__">{t("logs.filters.allStatusCodes")}</SelectItem>
            <SelectItem value="!200">{t("logs.statusCodes.not200")}</SelectItem>
            <SelectItem value="200">{t("logs.statusCodes.200")}</SelectItem>
            <SelectItem value="400">{t("logs.statusCodes.400")}</SelectItem>
            <SelectItem value="401">{t("logs.statusCodes.401")}</SelectItem>
            <SelectItem value="429">{t("logs.statusCodes.429")}</SelectItem>
            <SelectItem value="500">{t("logs.statusCodes.500")}</SelectItem>
            {allStatusCodes.map((code) => (
              <SelectItem key={code} value={code.toString()}>
                {code}
              </SelectItem>
            ))}
            {isStatusCodesLoading && (
              <div className="p-2 text-center text-muted-foreground text-sm">
                {t("logs.stats.loading")}
              </div>
            )}
          </SelectContent>
        </Select>
      </div>

      {/* Min retry count input */}
      <div className="space-y-2">
        <Label>{t("logs.filters.minRetryCount")}</Label>
        <Input
          type="number"
          min={0}
          inputMode="numeric"
          value={filters.minRetryCount?.toString() ?? ""}
          placeholder={t("logs.filters.minRetryCountPlaceholder")}
          onChange={handleMinRetryCountChange}
        />
      </div>

      {/* Replay audit selector */}
      <div className="space-y-2">
        <Label>{t("logs.filters.replay.label")}</Label>
        <Select value={filters.replayFilter ?? "all"} onValueChange={handleReplayFilterChange}>
          <SelectTrigger>
            <SelectValue placeholder={t("logs.filters.replay.all")} />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all">{t("logs.filters.replay.all")}</SelectItem>
            <SelectItem value="replay">{t("logs.filters.replay.only")}</SelectItem>
            <SelectItem value="non-replay">{t("logs.filters.replay.exclude")}</SelectItem>
          </SelectContent>
        </Select>
      </div>

      {/* Protocol conversion direction selector */}
      <div className="space-y-2">
        <Label>{t("logs.filters.conversionDirection.label")}</Label>
        <Select
          value={filters.conversionDirection ?? "all"}
          onValueChange={handleConversionDirectionChange}
        >
          <SelectTrigger>
            <SelectValue placeholder={t("logs.filters.conversionDirection.all")} />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all">{t("logs.filters.conversionDirection.all")}</SelectItem>
            {CONVERSION_DIRECTIONS.map((direction) => {
              const [client, target] = direction.split(":");
              return (
                <SelectItem key={direction} value={direction}>
                  {t("logs.filters.conversionDirection.pair", { client, target })}
                </SelectItem>
              );
            })}
          </SelectContent>
        </Select>
      </div>

      {/* Protocol conversion outcome selector */}
      <div className="space-y-2">
        <Label>{t("logs.filters.conversionFilter.label")}</Label>
        <Select
          value={filters.conversionFilter ?? "all"}
          onValueChange={handleConversionFilterChange}
        >
          <SelectTrigger>
            <SelectValue placeholder={t("logs.filters.conversionFilter.all")} />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all">{t("logs.filters.conversionFilter.all")}</SelectItem>
            {CONVERSION_FILTERS.map((filter) => (
              <SelectItem key={filter} value={filter}>
                {t(`logs.filters.conversionFilter.${filter}`)}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      </div>
    </div>
  );
}
