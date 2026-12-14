"use client";

import { formatInTimeZone } from "date-fns-tz";
import {
  ArrowRightLeft,
  Braces,
  ChevronLeft,
  ChevronRight,
  Code2,
  Database,
  DollarSign,
  Eye,
  FileText,
  Info,
  Monitor,
  MoreHorizontal,
  Package,
  Pencil,
  Search,
  Sparkles,
  Terminal,
  Trash2,
} from "lucide-react";
import { useLocale, useTimeZone, useTranslations } from "next-intl";
import { useCallback, useEffect, useState } from "react";
import { toast } from "sonner";
import { ModelVendorIcon } from "@/components/customs/model-vendor-icon";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { Input } from "@/components/ui/input";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import type { CloudVendorSummary } from "@/lib/price-sync/cpt-convert";
import { copyToClipboard } from "@/lib/utils/clipboard";
import { resolvePricingForModelRecords } from "@/lib/utils/pricing-resolution";
import type { ModelPrice, ModelPriceSource } from "@/types/model-price";
import { DeleteModelDialog } from "./delete-model-dialog";
import { ModelPriceDetailsDialog } from "./model-price-details-dialog";
import { ModelPriceDrawer } from "./model-price-drawer";
import { ProviderPricingDialog } from "./provider-pricing-dialog";

/** 分页页宽默认值（与 `settings/prices/page.tsx` 的 URL 解析同口径）。 */
export const DEFAULT_PRICE_PAGE_SIZE = 50;

interface PriceListProps {
  prices: ModelPrice[];
  vendors?: CloudVendorSummary[];
  total: number;
  page: number;
  pageSize: number;
  search: string;
  source: ModelPriceSource | "";
  vendor: string;
  /** 上层查询是否在拉取（翻页/筛选时保留旧行并提示）。 */
  isFetching: boolean;
}

// 快捷筛选按钮最多展示的 vendor 数,其余进入下拉
const QUICK_VENDOR_BUTTON_COUNT = 12;

/**
 * 价格列表。分页/搜索/筛选的唯一真源是 URL：组件只负责把交互写成 query，
 * 数据由 `settings/prices/page.tsx` 的同一个查询按键拉取，不在组件内再存一份。
 */
export function PriceList({
  prices,
  vendors = [],
  total,
  page,
  pageSize,
  search,
  source,
  vendor,
  isFetching,
}: PriceListProps) {
  const t = useTranslations("settings.prices");
  const tCommon = useTranslations("common");
  const _locale = useLocale();
  const timeZone = useTimeZone() ?? "UTC";
  const [searchTerm, setSearchTerm] = useState(search);

  // 计算总页数
  const totalPages = Math.ceil(total / pageSize);

  /** 把分页/搜索/筛选写成 URL 参数；其余入口参数（如 required）原样保留。 */
  const applyQuery = useCallback(
    (next: {
      page?: number;
      pageSize?: number;
      search?: string;
      source?: ModelPriceSource | "";
      vendor?: string;
    }) => {
      const params = new URLSearchParams(window.location.search);
      const setOrDelete = (key: string, value: string) => {
        if (value) params.set(key, value);
        else params.delete(key);
      };

      setOrDelete("search", (next.search ?? search).trim());
      setOrDelete("source", next.source ?? source);
      setOrDelete("vendor", next.vendor ?? vendor);

      const nextPage = next.page ?? page;
      const nextPageSize = next.pageSize ?? pageSize;
      setOrDelete("page", nextPage > 1 ? String(nextPage) : "");
      setOrDelete("pageSize", nextPageSize !== DEFAULT_PRICE_PAGE_SIZE ? String(nextPageSize) : "");
      params.delete("size");
      params.delete("litellmProvider");

      const query = params.toString();
      const { pathname, hash } = window.location;
      window.history.replaceState(null, "", pathname + (query ? `?${query}` : "") + hash);
    },
    [page, pageSize, search, source, vendor]
  );

  // URL 里的搜索词变了（返回/前进、清除筛选）时同步输入框
  useEffect(() => {
    setSearchTerm(search);
  }, [search]);

  // 防抖后的搜索词与 URL 不一致才写入（避免与上面回填互相触发）
  useEffect(() => {
    if (searchTerm.trim() === search) return;
    const timer = setTimeout(() => applyQuery({ search: searchTerm, page: 1 }), 500);
    return () => clearTimeout(timer);
  }, [applyQuery, searchTerm, search]);

  // 搜索输入处理（只更新输入框，防抖后再写 URL）
  const handleSearchChange = (value: string) => {
    setSearchTerm(value);
  };

  // 页面大小变化处理
  const handlePageSizeChange = (newPageSize: number) => {
    const lastPage = Math.max(1, Math.ceil(total / newPageSize));
    applyQuery({ pageSize: newPageSize, page: Math.min(page, lastPage) });
  };

  // 页面跳转处理
  const handlePageChange = (newPage: number) => {
    if (newPage < 1 || newPage > totalPages) return;
    applyQuery({ page: newPage });
  };

  // 移除客户端过滤逻辑（现在由后端处理）
  const filteredPrices = prices;

  /**
   * 格式化价格显示为每百万token的价格
   */
  const formatPrice = (value?: number): string => {
    if (value === undefined || value === null) return "-";
    // 将每token的价格转换为每百万token的价格
    const pricePerMillion = value * 1000000;
    // 格式化为合适的小数位数
    if (pricePerMillion < 0.01) {
      return pricePerMillion.toFixed(4);
    } else if (pricePerMillion < 1) {
      return pricePerMillion.toFixed(3);
    } else if (pricePerMillion < 100) {
      return pricePerMillion.toFixed(2);
    } else {
      return pricePerMillion.toFixed(0);
    }
  };

  /**
   * 格式化标量价格（用于 /img、/req 等）
   */
  const formatScalarPrice = (value?: number): string => {
    if (typeof value !== "number" || !Number.isFinite(value) || value < 0) {
      return "-";
    }
    if (value < 0.01) return value.toFixed(4);
    if (value < 1) return value.toFixed(3);
    if (value < 100) return value.toFixed(2);
    return value.toFixed(0);
  };

  const formatPerMillionTokenPriceLabel = (value?: number): string => {
    const formatted = formatPrice(value);
    if (formatted === "-") return "-";
    return `$${formatted}/M`;
  };

  const formatPerImagePriceLabel = (value?: number): string => {
    const formatted = formatScalarPrice(value);
    if (formatted === "-") return "-";
    return `$${formatted}/img`;
  };

  const formatPerRequestPriceLabel = (value?: number): string => {
    const formatted = formatScalarPrice(value);
    if (formatted === "-") return "-";
    return `$${formatted}/req`;
  };

  const handleCopyModelId = useCallback(
    async (modelId: string) => {
      const ok = await copyToClipboard(modelId);
      if (ok) {
        toast.success(tCommon("copySuccess"));
        return;
      }
      toast.error(tCommon("copyFailed"));
    },
    [tCommon]
  );

  const capabilityItems: Array<{
    key:
      | "supports_assistant_prefill"
      | "supports_computer_use"
      | "supports_function_calling"
      | "supports_pdf_input"
      | "supports_prompt_caching"
      | "supports_reasoning"
      | "supports_response_schema"
      | "supports_tool_choice"
      | "supports_vision";
    icon: React.ComponentType<{ className?: string }>;
    label: string;
  }> = [
    { key: "supports_function_calling", icon: Code2, label: t("capabilities.functionCalling") },
    { key: "supports_tool_choice", icon: Terminal, label: t("capabilities.toolChoice") },
    { key: "supports_response_schema", icon: Braces, label: t("capabilities.responseSchema") },
    { key: "supports_prompt_caching", icon: Database, label: t("capabilities.promptCaching") },
    { key: "supports_vision", icon: Eye, label: t("capabilities.vision") },
    { key: "supports_pdf_input", icon: FileText, label: t("capabilities.pdfInput") },
    { key: "supports_reasoning", icon: Sparkles, label: t("capabilities.reasoning") },
    { key: "supports_computer_use", icon: Monitor, label: t("capabilities.computerUse") },
    { key: "supports_assistant_prefill", icon: Pencil, label: t("capabilities.assistantPrefill") },
  ];

  const applyFilters = useCallback(
    (next: { source: ModelPriceSource | ""; vendor: string }) => {
      applyQuery({ ...next, search: searchTerm, page: 1 });
    },
    [applyQuery, searchTerm]
  );

  const quickVendors = vendors.slice(0, QUICK_VENDOR_BUTTON_COUNT);
  const moreVendors = vendors.slice(QUICK_VENDOR_BUTTON_COUNT);
  const activeVendorInMore = moreVendors.some((item) => item.vendor === vendor);

  return (
    <div className="space-y-4">
      {/* 快捷筛选 */}
      <div className="flex flex-wrap items-center gap-2">
        <Button
          type="button"
          variant={!source && !vendor ? "default" : "outline"}
          size="sm"
          onClick={() => applyFilters({ source: "", vendor: "" })}
        >
          {t("filters.all")}
        </Button>

        <Button
          type="button"
          variant={source === "manual" ? "default" : "outline"}
          size="sm"
          onClick={() =>
            applyFilters({
              source: source === "manual" ? "" : "manual",
              vendor: "",
            })
          }
        >
          <Package className="h-4 w-4 mr-2" />
          {t("filters.local")}
        </Button>

        {quickVendors.map((item) => (
          <Button
            key={item.vendor}
            type="button"
            variant={vendor === item.vendor ? "default" : "outline"}
            size="sm"
            onClick={() =>
              applyFilters({
                source: "",
                vendor: vendor === item.vendor ? "" : item.vendor,
              })
            }
          >
            <ModelVendorIcon
              modelId={item.vendor}
              vendor={item.vendor}
              iconFile={item.icon}
              iconMono={item.iconMono}
              className="h-4 w-4 mr-2 shrink-0"
            />
            {item.name}
          </Button>
        ))}

        {moreVendors.length > 0 ? (
          <Select
            value={activeVendorInMore ? vendor : ""}
            onValueChange={(value) =>
              applyFilters({ source: "", vendor: value === "__none__" ? "" : value })
            }
          >
            <SelectTrigger
              size="sm"
              className={`w-auto min-w-32 ${activeVendorInMore ? "border-primary" : ""}`}
            >
              <SelectValue placeholder={t("filters.moreVendors")} />
            </SelectTrigger>
            <SelectContent>
              {activeVendorInMore ? (
                <SelectItem value="__none__">{t("filters.all")}</SelectItem>
              ) : null}
              {moreVendors.map((item) => (
                <SelectItem key={item.vendor} value={item.vendor}>
                  <span className="flex items-center gap-2">
                    <ModelVendorIcon
                      modelId={item.vendor}
                      vendor={item.vendor}
                      iconFile={item.icon}
                      iconMono={item.iconMono}
                      className="h-4 w-4 shrink-0"
                    />
                    {item.name}
                    <span className="text-xs text-muted-foreground">{item.modelCount}</span>
                  </span>
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        ) : null}
      </div>

      {/* 搜索和页面大小控制 */}
      <div className="flex items-center gap-4">
        <div className="relative flex-1">
          <Search className="absolute left-3 top-1/2 -translate-y-1/2 h-4 w-4 text-muted-foreground" />
          <Input
            placeholder={t("searchPlaceholder")}
            value={searchTerm}
            onChange={(e) => handleSearchChange(e.target.value)}
            className="pl-9 bg-white/[0.02] border-white/10 focus:border-[#E25706]/50 focus:ring-[#E25706]/20"
          />
        </div>
        <div className="flex items-center gap-2">
          <span className="text-sm text-muted-foreground">{t("pagination.perPageLabel")}</span>
          <Select
            value={pageSize.toString()}
            onValueChange={(value) => handlePageSizeChange(parseInt(value, 10))}
          >
            <SelectTrigger className="w-20 bg-white/[0.02] border-white/10">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="20">20</SelectItem>
              <SelectItem value="50">50</SelectItem>
              <SelectItem value="100">100</SelectItem>
            </SelectContent>
          </Select>
        </div>
      </div>

      {/* 价格表格 */}
      <div className="rounded-lg overflow-x-auto overflow-y-hidden border border-white/10 bg-white/[0.02]">
        <table className="w-full min-w-[76rem] table-fixed">
          <thead>
            <tr className="border-b border-white/10">
              <th className="py-3 px-4 text-left text-xs font-semibold text-muted-foreground uppercase tracking-wide w-72">
                {t("table.modelName")}
              </th>
              <th className="py-3 px-4 text-left text-xs font-semibold text-muted-foreground uppercase tracking-wide w-40">
                {t("table.capabilities")}
              </th>
              <th className="py-3 px-4 text-right text-xs font-semibold text-muted-foreground uppercase tracking-wide w-48">
                {t("table.price")}
              </th>
              <th className="py-3 px-4 text-right text-xs font-semibold text-muted-foreground uppercase tracking-wide w-36">
                {t("table.cacheReadPrice")}
              </th>
              <th className="py-3 px-4 text-right text-xs font-semibold text-muted-foreground uppercase tracking-wide w-44">
                {t("table.cacheCreationPrice")}
              </th>
              <th className="py-3 px-4 text-left text-xs font-semibold text-muted-foreground uppercase tracking-wide w-32">
                {t("table.updatedAt")}
              </th>
              <th className="py-3 px-4 text-left text-xs font-semibold text-muted-foreground uppercase tracking-wide w-20">
                {t("table.actions")}
              </th>
            </tr>
          </thead>
          <tbody>
            {isFetching ? (
              <tr>
                <td colSpan={7} className="text-center py-8">
                  <div className="flex items-center justify-center gap-2 text-muted-foreground">
                    <div className="animate-spin rounded-full h-6 w-6 border-b-2 border-current"></div>
                    <span>{t("table.loading")}</span>
                  </div>
                </td>
              </tr>
            ) : filteredPrices.length > 0 ? (
              filteredPrices.map((price) => {
                const displayPricing = resolvePricingForModelRecords({
                  provider: null,
                  primaryModelName: price.modelName,
                  fallbackModelName: null,
                  primaryRecord: price,
                  fallbackRecord: null,
                });
                const displayPriceData = displayPricing?.priceData ?? price.priceData;
                const displayPricingProviderKey =
                  displayPricing?.resolvedPricingProviderKey ??
                  (typeof displayPriceData.selected_pricing_provider === "string"
                    ? displayPriceData.selected_pricing_provider
                    : null);

                const vendorSlug =
                  typeof price.priceData.vendor === "string" ? price.priceData.vendor : null;
                const isOfficialPricing =
                  displayPricing?.source === "cloud_official" ||
                  displayPricing?.pricingNode?.official === true;
                const pricingProviderCount = price.priceData.pricing
                  ? Object.keys(price.priceData.pricing).length
                  : 0;
                // 带斜杠的模型 ID 分段展示:弱化前缀,突出最后一段
                const lastSlashIndex = price.modelName.lastIndexOf("/");
                const modelIdPrefix =
                  lastSlashIndex >= 0 ? price.modelName.slice(0, lastSlashIndex + 1) : "";
                const modelIdBase =
                  lastSlashIndex >= 0 ? price.modelName.slice(lastSlashIndex + 1) : price.modelName;

                return (
                  <tr
                    key={price.id}
                    className="border-b border-white/5 hover:bg-white/[0.02] transition-colors"
                  >
                    <td className="py-3 px-4 text-sm text-foreground whitespace-normal break-words">
                      <div className="flex flex-wrap items-center gap-2">
                        <ModelVendorIcon
                          modelId={price.modelName}
                          vendor={vendorSlug}
                          iconFile={
                            typeof price.priceData.vendor_icon === "string"
                              ? price.priceData.vendor_icon
                              : null
                          }
                          iconMono={price.priceData.vendor_icon_mono === true}
                          className="h-4 w-4 shrink-0"
                        />
                        <span className="font-medium">
                          {price.priceData.display_name?.trim() || price.modelName}
                        </span>
                        {vendorSlug ? (
                          <Badge variant="secondary" className="font-mono text-xs">
                            {vendorSlug}
                          </Badge>
                        ) : price.priceData.litellm_provider ? (
                          <Badge variant="secondary" className="font-mono text-xs">
                            {price.priceData.litellm_provider}
                          </Badge>
                        ) : null}
                        {displayPricingProviderKey &&
                        displayPricingProviderKey !== vendorSlug &&
                        displayPricingProviderKey !== price.priceData.litellm_provider ? (
                          <Badge variant="outline" className="font-mono text-xs">
                            {displayPricingProviderKey}
                          </Badge>
                        ) : null}
                        {isOfficialPricing ? (
                          <Badge className="border-transparent bg-[#E25706]/15 text-[#E25706]">
                            {t("badges.official")}
                          </Badge>
                        ) : null}
                        {pricingProviderCount > 1 ? (
                          <Badge variant="outline">
                            {t("badges.multiWithCount", { count: pricingProviderCount })}
                          </Badge>
                        ) : null}
                        {price.source === "manual" && (
                          <Badge variant="outline">{t("badges.local")}</Badge>
                        )}
                      </div>
                      <div className="mt-1">
                        <Tooltip>
                          <TooltipTrigger asChild>
                            <button
                              type="button"
                              aria-label={t("table.copyModelId")}
                              className="max-w-full break-all text-left font-mono text-xs text-muted-foreground hover:text-foreground hover:underline focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2"
                              onClick={() => handleCopyModelId(price.modelName)}
                            >
                              {modelIdPrefix ? (
                                <span className="text-muted-foreground/60">{modelIdPrefix}</span>
                              ) : null}
                              {modelIdBase}
                            </button>
                          </TooltipTrigger>
                          <TooltipContent sideOffset={4}>{t("table.copyModelId")}</TooltipContent>
                        </Tooltip>
                      </div>
                    </td>
                    <td className="py-3 px-4 text-sm text-foreground">
                      <div className="flex flex-wrap gap-1">
                        {capabilityItems.map(({ key, icon: Icon, label }) => {
                          const enabled = price.priceData[key] === true;
                          const status = enabled
                            ? t("capabilities.statusSupported")
                            : t("capabilities.statusUnsupported");
                          const tooltipText = t("capabilities.tooltip", { label, status });
                          return (
                            <Tooltip key={key}>
                              <TooltipTrigger asChild>
                                <button
                                  type="button"
                                  aria-label={tooltipText}
                                  className={`inline-flex h-7 w-7 items-center justify-center rounded-md border transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2 ${
                                    enabled
                                      ? "bg-[#E25706]/10 text-[#E25706] border-[#E25706]/20"
                                      : "bg-muted/30 text-muted-foreground/40 border-transparent"
                                  }`}
                                >
                                  <Icon className="h-4 w-4" aria-hidden="true" />
                                </button>
                              </TooltipTrigger>
                              <TooltipContent sideOffset={4}>{tooltipText}</TooltipContent>
                            </Tooltip>
                          );
                        })}
                      </div>
                    </td>
                    <td className="py-3 px-4 font-mono text-sm text-right">
                      <div className="space-y-1">
                        <div className="flex items-center justify-end gap-2">
                          <span className="text-xs text-muted-foreground">
                            {t("table.priceInput")}
                          </span>
                          <span className="text-muted-foreground">
                            {displayPriceData.mode === "image_generation"
                              ? "-"
                              : formatPerMillionTokenPriceLabel(
                                  displayPriceData.input_cost_per_token
                                )}
                          </span>
                        </div>
                        <div className="flex items-center justify-end gap-2">
                          <span className="text-xs text-muted-foreground">
                            {t("table.priceOutput")}
                          </span>
                          <span className="text-muted-foreground">
                            {displayPriceData.mode === "image_generation"
                              ? formatPerImagePriceLabel(displayPriceData.output_cost_per_image)
                              : formatPerMillionTokenPriceLabel(
                                  displayPriceData.output_cost_per_token
                                )}
                          </span>
                        </div>
                        {formatPerRequestPriceLabel(displayPriceData.input_cost_per_request) !==
                        "-" ? (
                          <div className="flex items-center justify-end gap-2">
                            <span className="text-xs text-muted-foreground">
                              {t("table.pricePerRequest")}
                            </span>
                            <span className="text-muted-foreground">
                              {formatPerRequestPriceLabel(displayPriceData.input_cost_per_request)}
                            </span>
                          </div>
                        ) : null}
                      </div>
                    </td>
                    <td className="py-3 px-4 font-mono text-sm text-right">
                      <span className="text-muted-foreground">
                        {displayPriceData.supports_prompt_caching === true
                          ? formatPerMillionTokenPriceLabel(
                              displayPriceData.cache_read_input_token_cost
                            )
                          : "-"}
                      </span>
                    </td>
                    <td className="py-3 px-4 font-mono text-sm text-right">
                      {displayPriceData.supports_prompt_caching === true ? (
                        <div className="space-y-1">
                          <div className="flex items-center justify-end gap-2">
                            <span className="text-xs text-muted-foreground">
                              {t("table.cache5m")}
                            </span>
                            <span className="text-muted-foreground">
                              {formatPerMillionTokenPriceLabel(
                                displayPriceData.cache_creation_input_token_cost
                              )}
                            </span>
                          </div>
                          <div className="flex items-center justify-end gap-2">
                            <span className="text-xs text-muted-foreground">
                              {t("table.cache1h")}
                            </span>
                            <span className="text-muted-foreground">
                              {formatPerMillionTokenPriceLabel(
                                displayPriceData.cache_creation_input_token_cost_above_1hr
                              )}
                            </span>
                          </div>
                        </div>
                      ) : (
                        <span className="text-muted-foreground">-</span>
                      )}
                    </td>
                    <td className="py-3 px-4 text-sm text-muted-foreground">
                      {formatInTimeZone(
                        new Date(price.updatedAt ?? price.createdAt),
                        timeZone,
                        "yyyy-MM-dd"
                      )}
                    </td>
                    <td className="py-3 px-4">
                      <DropdownMenu>
                        <DropdownMenuTrigger asChild>
                          <Button
                            variant="ghost"
                            size="icon"
                            className="h-8 w-8"
                            aria-label={t("actions.more")}
                          >
                            <MoreHorizontal className="h-4 w-4" />
                          </Button>
                        </DropdownMenuTrigger>
                        <DropdownMenuContent align="end">
                          <ModelPriceDetailsDialog
                            price={price}
                            trigger={
                              <DropdownMenuItem onSelect={(e) => e.preventDefault()}>
                                <Info className="h-4 w-4 mr-2" />
                                {t("actions.viewDetails")}
                              </DropdownMenuItem>
                            }
                          />
                          {price.priceData.pricing &&
                          Object.keys(price.priceData.pricing).length > 0 ? (
                            <ProviderPricingDialog
                              price={price}
                              trigger={
                                <DropdownMenuItem onSelect={(e) => e.preventDefault()}>
                                  <ArrowRightLeft className="h-4 w-4 mr-2" />
                                  {t("actions.comparePricing")}
                                </DropdownMenuItem>
                              }
                            />
                          ) : null}
                          <ModelPriceDrawer
                            mode="edit"
                            initialData={price}
                            trigger={
                              <DropdownMenuItem onSelect={(e) => e.preventDefault()}>
                                <Pencil className="h-4 w-4 mr-2" />
                                {t("actions.edit")}
                              </DropdownMenuItem>
                            }
                          />
                          <DeleteModelDialog
                            modelName={price.modelName}
                            onSuccess={() => {
                              // 删掉本页最后一行时退一页（同一 URL 真源，刷新由上层查询负责）
                              const willBeEmpty = filteredPrices.length <= 1 && page > 1;
                              if (willBeEmpty) applyQuery({ page: page - 1 });
                            }}
                            trigger={
                              <DropdownMenuItem
                                onSelect={(e) => e.preventDefault()}
                                className="text-destructive focus:text-destructive"
                              >
                                <Trash2 className="h-4 w-4 mr-2" />
                                {t("actions.delete")}
                              </DropdownMenuItem>
                            }
                          />
                        </DropdownMenuContent>
                      </DropdownMenu>
                    </td>
                  </tr>
                );
              })
            ) : (
              <tr>
                <td colSpan={7} className="text-center py-8">
                  <div className="flex flex-col items-center gap-2 text-muted-foreground">
                    {searchTerm ? (
                      <>
                        <Search className="h-8 w-8 opacity-50" />
                        <p>{t("table.noMatch")}</p>
                      </>
                    ) : (
                      <>
                        <Package className="h-8 w-8 opacity-50" />
                        <p>{t("table.noDataTitle")}</p>
                        <p className="text-sm">{t("table.noDataHint")}</p>
                      </>
                    )}
                  </div>
                </td>
              </tr>
            )}
          </tbody>
        </table>
      </div>

      {/* 分页控件 */}
      {totalPages > 1 && (
        <div className="flex items-center justify-between">
          <div className="text-sm text-muted-foreground">
            {t("pagination.showing", {
              from: (page - 1) * pageSize + 1,
              to: Math.min(page * pageSize, total),
              total: total,
            })}
          </div>
          <div className="flex items-center gap-2">
            <Button
              variant="outline"
              size="sm"
              onClick={() => handlePageChange(page - 1)}
              disabled={page <= 1 || isFetching}
            >
              <ChevronLeft className="h-4 w-4" />
              {t("pagination.previous")}
            </Button>

            <div className="flex items-center gap-1">
              {/* 页码显示逻辑 */}
              {Array.from({ length: Math.min(5, totalPages) }, (_, i) => {
                let pageNum;
                if (totalPages <= 5) {
                  pageNum = i + 1;
                } else if (page <= 3) {
                  pageNum = i + 1;
                } else if (page >= totalPages - 2) {
                  pageNum = totalPages - 4 + i;
                } else {
                  pageNum = page - 2 + i;
                }

                return (
                  <Button
                    key={pageNum}
                    variant={page === pageNum ? "default" : "outline"}
                    size="sm"
                    onClick={() => handlePageChange(pageNum)}
                    disabled={isFetching}
                    className="w-8 h-8"
                  >
                    {pageNum}
                  </Button>
                );
              })}
            </div>

            <Button
              variant="outline"
              size="sm"
              onClick={() => handlePageChange(page + 1)}
              disabled={page >= totalPages || isFetching}
            >
              {t("pagination.next")}
              <ChevronRight className="h-4 w-4" />
            </Button>
          </div>
        </div>
      )}

      {/* 统计信息 */}
      <div className="flex items-center justify-between text-sm text-muted-foreground">
        <div className="flex items-center gap-1">
          <DollarSign className="h-4 w-4" />
          <span>{t("stats.totalModels", { count: total })}</span>
          {searchTerm && (
            <span className="text-muted-foreground">
              ({t("stats.searchResults", { count: filteredPrices.length })})
            </span>
          )}
        </div>
        <div>
          {t("stats.lastUpdated", {
            time:
              prices.length > 0
                ? formatInTimeZone(
                    new Date(
                      Math.max(...prices.map((p) => new Date(p.updatedAt ?? p.createdAt).getTime()))
                    ),
                    timeZone,
                    "yyyy-MM-dd"
                  )
                : "-",
          })}
        </div>
      </div>
    </div>
  );
}
