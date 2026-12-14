"use client";

import { AlertTriangle, ArrowRight, TrendingDown } from "lucide-react";
import { useTranslations } from "next-intl";
import { Badge } from "@/components/ui/badge";
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from "@/components/ui/tooltip";
import type { ConversionFilter } from "@/lib/constants/usage-logs.constants";
import {
  getProtocolConversion,
  getProtocolConversionFailure,
  getProtocolConversionLoss,
  LOSS_ACTIONS,
  LOSS_SEVERITIES,
  type ProtocolConversionFailureInfo,
  type ProtocolConversionLossInfo,
} from "@/lib/utils/protocol-conversion";
import type {
  ConversionLossDirection,
  ConversionLossSeverity,
  SpecialSetting,
} from "@/types/special-settings";

/** 协议转换展示属性。 */
interface ProtocolConversionDisplayProps {
  /** 使用记录中的请求审计。 */
  specialSettings: SpecialSetting[] | null | undefined;
  /**
   * 当前筛选的转换档位。只在 `loss` 时补一枚档位提示徽章：该筛选按**审计条目**命中，与档位无关，
   * 而损失徽章只数改写档，故「只降级/只信息」的行在列表里看不出为什么命中（默认列表不画它）。
   */
  conversionFilter?: ConversionFilter;
}

/**
 * 在使用记录中展示「该请求是否经过协议转换」。
 *
 * 四种状态（前两种**互斥**，由后端同一次写入的二选一保证；损失徽章与「已转换」**并存**）：
 *  - 已转换：`protocol_conversion` 存在，tooltip 给出实际协议对；
 *  - **转换损失**：`protocol_conversion_loss` 存在 —— 转换确实发生了，但丢/降/改了若干能力。
 *    这一态若是留空，界面上就和「转换干净」完全一样，用户再也查不到跨线转换在丢东西
 *    （这正是本条审计存在的理由）；
 *    但**只画改写档**：降级/信息档（每回合一次的 thinking 降级、恒 +1 的 store）不是「内容被改」，
 *    把它们也画上会让几乎每一行都挂个两位数，真损失反而被淹没（它们仍列在 tooltip 与详情里）。
 *  - **转换失败**：`protocol_conversion_failed` 存在 —— 画一个**显式失败徽章**并在 tooltip 里
 *    给出阶段与原因。这一态若是留空，界面上就和「没转换」完全一样；
 *  - 未转换（原生同协议）：三者都不存在 → 留空。
 *
 * 另有一枚**只在 `conversionFilter=loss` 时**出现的档位提示徽章（见 `ProtocolConversionTierOnlyBadge`），
 * 与「已转换」徽章并存：它解释的是列表行的**命中原因**，不是又一档损失。
 */
export function ProtocolConversionDisplay({
  specialSettings,
  conversionFilter,
}: ProtocolConversionDisplayProps) {
  const failure = getProtocolConversionFailure(specialSettings);
  if (failure) {
    return <ProtocolConversionFailureBadge failure={failure} />;
  }

  const loss = getProtocolConversionLoss(specialSettings);
  const successBadge = <ProtocolConversionSuccessBadge specialSettings={specialSettings} />;
  if (!loss) {
    return successBadge;
  }

  // 改写档为 0 就不画损失徽章（降级/信息档的账仍留在 tooltip 与详情里）；
  // 只有筛「有转换损失」时才补档位提示，默认列表因此一字不变。
  const tierOnly =
    loss.rewriteTotal === 0 && conversionFilter === "loss" ? tierOnlySeverity(loss) : null;
  if (loss.rewriteTotal === 0 && tierOnly === null) {
    return successBadge;
  }

  // 有损失时纵向排两枚徽章：该列默认 min-w-[64px]，筛「有转换损失」时 96px，横排会溢出到隔壁列。
  return (
    <span className="inline-flex flex-col items-start gap-0.5">
      {successBadge}
      {tierOnly === null ? (
        <ProtocolConversionLossBadge loss={loss} />
      ) : (
        <ProtocolConversionTierOnlyBadge loss={loss} tier={tierOnly} />
      )}
    </span>
  );
}

/**
 * 改写档为 0 时，命中「有转换损失」筛选的差异落在哪一档：有降级就报降级（可能同时有信息档），
 * 全信息档才报信息。两档皆无（脏记录只给了总数与零合计）时返回 null —— 不编造档位。
 */
function tierOnlySeverity(loss: ProtocolConversionLossInfo): ConversionLossSeverity | null {
  if (loss.directions.some((direction) => direction.degradeTotal > 0)) {
    return "degrade";
  }
  return loss.directions.some((direction) => direction.infoTotal > 0) ? "info" : null;
}

/** 已转换徽章（与 Node 同形，保持既有外观）。 */
function ProtocolConversionSuccessBadge({
  specialSettings,
}: {
  specialSettings: SpecialSetting[] | null | undefined;
}) {
  const t = useTranslations("dashboard.logs.protocolConversion");
  const conversion = getProtocolConversion(specialSettings);

  if (!conversion) {
    return null;
  }

  return (
    <TooltipProvider>
      <Tooltip delayDuration={250}>
        <TooltipTrigger asChild>
          <span
            className="relative z-20 inline-flex items-center gap-1 whitespace-nowrap"
            data-slot="protocol-conversion"
          >
            <Badge
              variant="outline"
              className="w-fit border-sky-200 bg-sky-50 px-1 text-[10px] leading-tight text-sky-700 dark:border-sky-800 dark:bg-sky-950/30 dark:text-sky-300"
            >
              {t("badge")}
            </Badge>
          </span>
        </TooltipTrigger>
        <TooltipContent className="max-w-xs space-y-1">
          <p className="text-xs">{t("tooltip")}</p>
          <p className="inline-flex items-center gap-1 font-mono text-xs text-muted-foreground">
            <span>{conversion.clientProtocol}</span>
            <ArrowRight className="h-3 w-3 shrink-0" aria-hidden="true" />
            <span>{conversion.targetProtocol}</span>
          </p>
        </TooltipContent>
      </Tooltip>
    </TooltipProvider>
  );
}

/**
 * 转换损失徽章。
 *
 * 与成功徽章**并存**（不是替代）：转换确实发生了，只是过程中改了东西，两者都是事实。
 * 颜色用橙色（而非失败态的了琥珀色）：琥珀说的是「转换没生效、已回退」，本条说的是「转换生效但有损」，
 * 两件事的排查方向不同，用同一色会让运维把它们混为一谈。
 * 数字只数**改写档**（内容被改写/删除、客户端显式给的参数被丢），降级与信息档按三档分列在 tooltip 里；
 * 同一请求可能同时有请求侧与响应侧两条损失，徽章取两方向改写档合计，tooltip 按方向分列。
 * 逐组明细放 tooltip（组数上界 63 组，不会把提示栏刷满）。
 */
function ProtocolConversionLossBadge({ loss }: { loss: ProtocolConversionLossInfo }) {
  const t = useTranslations("dashboard.logs.protocolConversion");

  return (
    <TooltipProvider>
      <Tooltip delayDuration={250}>
        <TooltipTrigger asChild>
          <span
            className="relative z-20 inline-flex items-center gap-1 whitespace-nowrap"
            data-slot="protocol-conversion-loss"
          >
            <Badge
              variant="outline"
              className="w-fit gap-1 border-orange-200 bg-orange-50 px-1 text-[10px] leading-tight text-orange-700 dark:border-orange-800 dark:bg-orange-950/30 dark:text-orange-300"
            >
              <TrendingDown className="h-2.5 w-2.5 shrink-0" aria-hidden="true" />
              {t("lossBadge", { count: loss.rewriteTotal })}
            </Badge>
          </span>
        </TooltipTrigger>
        <TooltipContent className="max-w-sm space-y-1">
          <p className="text-xs">{t("lossTooltip")}</p>
          <ProtocolConversionLossBreakdown loss={loss} />
        </TooltipContent>
      </Tooltip>
    </TooltipProvider>
  );
}

/**
 * 档位提示徽章：只说明「这一行为什么算有损失」，不重复数字、不说请求成败。
 *
 * 为何按筛选项开关：`conversionFilter=loss` 按**审计条目**命中，与档位无关；而损失徽章只数改写档，
 * 于是「只降级/只信息」的行在列表里与干净转换长得一模一样，用户查不到命中原因。默认列表不画它，
 * 免得给每一行都挂一枚没有筛选语境的说明。
 * 故刻意低干扰：虚线灰边、无图标、无数字——它是筛选说明，不是又一条损失计数。
 * 方向线索只指向真正带该档条目的方向：请求侧有降级、响应侧只有信息时不该说「双向」。
 */
function ProtocolConversionTierOnlyBadge({
  loss,
  tier,
}: {
  loss: ProtocolConversionLossInfo;
  tier: ConversionLossSeverity;
}) {
  const t = useTranslations("dashboard.logs.protocolConversion");
  const directions = loss.directions.filter(
    (direction) => (tier === "degrade" ? direction.degradeTotal : direction.infoTotal) > 0
  );
  const scope: ConversionLossDirection | "both" =
    directions.length > 1 ? "both" : (directions[0]?.direction ?? "request");

  return (
    <TooltipProvider>
      <Tooltip delayDuration={250}>
        <TooltipTrigger asChild>
          <span
            className="relative z-20 inline-flex items-center gap-1 whitespace-nowrap"
            data-slot="protocol-conversion-tier-only"
          >
            <Badge
              variant="outline"
              className="w-fit gap-0 border-dashed bg-muted/40 px-0 text-[10px] leading-tight font-mono font-normal text-muted-foreground dark:border-muted-foreground/40"
            >
              {t(`lossTierOnly.${tier}`)}
              <span className="text-muted-foreground/70">·{t(`lossDirectionShort.${scope}`)}</span>
            </Badge>
          </span>
        </TooltipTrigger>
        <TooltipContent className="max-w-sm space-y-1">
          <p className="text-xs">{t("lossTierOnlyTooltip")}</p>
          <ProtocolConversionLossBreakdown loss={loss} />
        </TooltipContent>
      </Tooltip>
    </TooltipProvider>
  );
}

/**
 * 逐方向、逐档位的损失明细：损失徽章与档位提示徽章的 tooltip 共用同一份，口径不得两处各写一份。
 */
function ProtocolConversionLossBreakdown({ loss }: { loss: ProtocolConversionLossInfo }) {
  const t = useTranslations("dashboard.logs.protocolConversion");

  // 未知动作原样展示（机器标识符）：剔除整组会让损失被少报，而少报比难看严重。
  const actionLabel = (action: string): string =>
    LOSS_ACTIONS.some((known) => known === action) ? t(`lossAction.${action}`) : action;

  return (
    <>
      {loss.directions.map((direction) => {
        const tierTotals: Record<ConversionLossSeverity, number> = {
          rewrite: direction.rewriteTotal,
          degrade: direction.degradeTotal,
          info: direction.infoTotal,
        };

        return (
          <div key={direction.direction} className="space-y-1">
            <p className="text-xs font-medium">{t(`lossDirection.${direction.direction}`)}</p>
            {direction.clientProtocol && direction.targetProtocol ? (
              <p className="inline-flex items-center gap-1 font-mono text-xs text-muted-foreground">
                <span>{direction.clientProtocol}</span>
                <ArrowRight className="h-3 w-3 shrink-0" aria-hidden="true" />
                <span>{direction.targetProtocol}</span>
              </p>
            ) : null}
            <p className="text-xs">
              <span className="text-muted-foreground">{t("lossTotalLabel")}：</span>
              {direction.total}
            </p>
            {direction.groups.length > 0 ? (
              <div className="space-y-1">
                {LOSS_SEVERITIES.map((severity) => {
                  const tierGroups = direction.groups.filter(
                    (group) => group.severity === severity
                  );
                  if (tierGroups.length === 0) {
                    return null;
                  }

                  return (
                    <div key={severity} className="space-y-0.5">
                      <p className="text-xs">
                        <span className="text-muted-foreground">{t(`lossTier.${severity}`)}：</span>
                        {tierTotals[severity]}
                      </p>
                      {tierGroups.map((group) => (
                        <p
                          key={`${group.capability}:${group.action}`}
                          className="font-mono text-xs text-muted-foreground"
                        >
                          {group.capability} × {actionLabel(group.action)} × {group.count}
                        </p>
                      ))}
                    </div>
                  );
                })}
              </div>
            ) : null}
          </div>
        );
      })}
    </>
  );
}

/**
 * 转换失败徽章。
 *
 * 颜色用琥珀（而非红色）：请求**并没有失败**——它按 Node 语义回退成了原生直通并照常完成，
 * 用红色会让运维误以为这次调用挂了。真正的事实是「转换没生效，值得查一眼」。
 */
function ProtocolConversionFailureBadge({ failure }: { failure: ProtocolConversionFailureInfo }) {
  const t = useTranslations("dashboard.logs.protocolConversion");

  return (
    <TooltipProvider>
      <Tooltip delayDuration={250}>
        <TooltipTrigger asChild>
          <span
            className="relative z-20 inline-flex items-center gap-1 whitespace-nowrap"
            data-slot="protocol-conversion-failed"
          >
            <Badge
              variant="outline"
              className="w-fit gap-1 border-amber-300 bg-amber-50 px-1 text-[10px] leading-tight text-amber-800 dark:border-amber-800 dark:bg-amber-950/30 dark:text-amber-300"
            >
              <AlertTriangle className="h-2.5 w-2.5 shrink-0" aria-hidden="true" />
              {t("failedBadge")}
            </Badge>
          </span>
        </TooltipTrigger>
        <TooltipContent className="max-w-sm space-y-1">
          <p className="text-xs">{t("failedTooltip")}</p>
          {failure.clientProtocol && failure.targetProtocol ? (
            <p className="inline-flex items-center gap-1 font-mono text-xs text-muted-foreground">
              <span>{failure.clientProtocol}</span>
              <ArrowRight className="h-3 w-3 shrink-0" aria-hidden="true" />
              <span>{failure.targetProtocol}</span>
            </p>
          ) : null}
          <p className="text-xs">
            <span className="text-muted-foreground">{t("phaseLabel")}：</span>
            {failure.phase ? t(`phase.${failure.phase}`) : t("phase.unknown")}
          </p>
          <p className="text-xs break-words">
            <span className="text-muted-foreground">{t("reasonLabel")}：</span>
            {failure.reason ?? t("reasonUnknown")}
          </p>
          {failure.fallback ? (
            <p className="text-xs text-muted-foreground">{t("fallbackNotice")}</p>
          ) : null}
        </TooltipContent>
      </Tooltip>
    </TooltipProvider>
  );
}
