"use client";

import { keepPreviousData, useQuery, useQueryClient } from "@tanstack/react-query";
import { useSearchParams } from "next/navigation";
import { useTranslations } from "next-intl";
import { useEffect } from "react";
import { Section } from "@/components/section";
import { QueryErrorState } from "@/components/ui/query-error-state";
import { UiSessionGate } from "@/components/ui-session-gate";
import { getModelPricesPaginated, getPriceVendors } from "@/lib/api-client/v1/actions/model-prices";
import type { ModelPriceSource } from "@/types/model-price";
import { SettingsPageHeader } from "../_components/settings-page-header";
import { ModelPriceDrawer } from "./_components/model-price-drawer";
import { DEFAULT_PRICE_PAGE_SIZE, PriceList } from "./_components/price-list";
import { PricesSkeleton } from "./_components/prices-skeleton";
import { SyncLiteLLMButton } from "./_components/sync-litellm-button";
import { UploadPriceDialog } from "./_components/upload-price-dialog";

/**
 * 价格表页。分页/搜索/source/vendor 的唯一真源是 URL：本页读 query 拉一页，
 * 列表组件只把交互写回 query，两边不各存一份。
 *
 * 取数失败就是失败：不再退回全量列表——那会把「第 3 页取不到」悄悄变成
 * 「整表都显示出来」，既看不出错了，也随表变大越拉越慢。
 */
export default function SettingsPricesPage() {
  const t = useTranslations("settings");

  return (
    <UiSessionGate requireRole="admin">
      <SettingsPageHeader
        title={t("prices.title")}
        description={t("prices.description")}
        icon="dollar-sign"
      />
      <SettingsPricesContent />
    </UiSessionGate>
  );
}

function SettingsPricesContent() {
  const t = useTranslations("settings");
  const tErrors = useTranslations("settings.errors");
  const searchParams = useSearchParams();
  const queryClient = useQueryClient();

  const requestedPage = parseInt(searchParams.get("page") || "1", 10);
  const requestedPageSize = parseInt(
    searchParams.get("pageSize") || searchParams.get("size") || String(DEFAULT_PRICE_PAGE_SIZE),
    10
  );
  const search = searchParams.get("search")?.trim() || undefined;
  const rawSource = searchParams.get("source");
  const source: ModelPriceSource | undefined =
    rawSource === "manual" || rawSource === "cloud" || rawSource === "litellm"
      ? rawSource
      : undefined;
  const vendor = searchParams.get("vendor")?.trim() || undefined;
  const isRequired = searchParams.get("required") === "true";

  const page = Number.isSafeInteger(requestedPage) && requestedPage > 0 ? requestedPage : 1;
  const pageSize =
    Number.isSafeInteger(requestedPageSize) && requestedPageSize > 0 && requestedPageSize <= 100
      ? requestedPageSize
      : DEFAULT_PRICE_PAGE_SIZE;

  const vendorsQuery = useQuery({
    queryKey: ["model-prices", "vendors"],
    queryFn: getPriceVendors,
  });
  const pricesQuery = useQuery({
    queryKey: ["model-prices", "paginated", page, pageSize, search, source, vendor],
    queryFn: () => getModelPricesPaginated({ page, pageSize, search, source, vendor }),
    placeholderData: keepPreviousData,
  });

  // 价格写入（同步/上传/增删改）后统一由这里失效重取，组件不再各自重拉。
  useEffect(() => {
    const handlePriceUpdated = () => {
      void queryClient.invalidateQueries({ queryKey: ["model-prices"] });
    };
    window.addEventListener("price-data-updated", handlePriceUpdated);
    return () => window.removeEventListener("price-data-updated", handlePriceUpdated);
  }, [queryClient]);

  if (pricesQuery.isLoading) return <PricesSkeleton />;

  const data = pricesQuery.data;
  if (pricesQuery.isError || !data) {
    return (
      <QueryErrorState
        message={tErrors("fetchFailed")}
        onRetry={() => void pricesQuery.refetch()}
      />
    );
  }

  return (
    <Section
      title={t("prices.section.title")}
      description={t("prices.section.description")}
      icon="dollar-sign"
      iconColor="text-[#E25706]"
      variant="default"
      actions={
        <div className="flex gap-2">
          <ModelPriceDrawer mode="create" />
          <SyncLiteLLMButton />
          <UploadPriceDialog defaultOpen={isRequired && data.total === 0} isRequired={isRequired} />
        </div>
      }
    >
      <PriceList
        prices={data.items}
        vendors={vendorsQuery.data}
        total={data.total}
        page={page}
        pageSize={pageSize}
        search={search ?? ""}
        source={source ?? ""}
        vendor={vendor ?? ""}
        isFetching={pricesQuery.isFetching}
      />
    </Section>
  );
}
