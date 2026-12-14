import type { CurrencyCode } from "@/lib/utils";
import { DISCOVERY_FIELD_LIMITS } from "@/lib/validation/discovery-settings";
import { DEFAULT_IP_EXTRACTION_CONFIG, type IpExtractionConfig } from "@/types/ip-extraction";
import type {
  BillingModelSource,
  CodexPriorityBillingSource,
  FakeStreamingWhitelistEntry,
  ResponseFixerConfig,
  StreamGateSettingMode,
  SystemSettings,
} from "@/types/system-config";

/**
 * 系统设置表单的草稿与提交补丁。
 *
 * 两件事在这里一次做净：
 * - **草稿基线**：`createSettingsDraft` 把接口值（含 null / 缺字段）摊成「表单上看到的值」，
 *   表单状态全部由它初始化，提交时拿当前值与之相减——用户没碰过的项（包括继承自环境变量、
 *   或接口没返回的未知值）不会因为带了显示用默认值而被写回数据库。
 * - **补丁**：`buildSettingsPatch` 产出与 `PUT /api/v1/system/settings` 同形状的对象；
 *   接口是「出现即写、缺席即不动」的部分更新，所以只发改动项就不会顺带覆盖他项。
 */

export type SystemSettingsFormSource = Pick<
  SystemSettings,
  | "siteTitle"
  | "allowGlobalUsageView"
  | "currencyDisplay"
  | "billingModelSource"
  | "codexPriorityBillingSource"
  | "billNonSuccessfulRequests"
  | "billHedgeLosers"
  | "legacyHedgeMaxInFlight"
  | "discoveryEnabled"
  | "discoveryConcurrency"
  | "maxDiscoveryRounds"
  | "discoverySlaMs"
  | "stickySlaMs"
  | "racingTotalTimeoutMs"
  | "stickyTimeoutCooldownMs"
  | "timezone"
  | "verboseProviderError"
  | "passThroughUpstreamErrorMessage"
  | "enableHttp2"
  | "enableOpenaiResponsesWebsocket"
  | "enableHighConcurrencyMode"
  | "interceptAnthropicWarmupRequests"
  | "enableThinkingSignatureRectifier"
  | "enableBillingHeaderRectifier"
  | "enableResponseInputRectifier"
  | "enableThinkingBudgetRectifier"
  | "enableThinkingEffortConflictRectifier"
  | "enableGeminiFunctionIdRectifier"
  | "allowNonConversationEndpointProviderFallback"
  | "fakeStreamingWhitelist"
  | "streamGateMode"
  | "affinityEnabled"
  | "affinityIgnoreClientSessionId"
  | "providerLiveStatsEnabled"
  | "replayEnabled"
  | "replayCacheTtlMinutes"
  | "cacheEffectivenessEnabled"
  | "enableCodexSessionIdCompletion"
  | "enableClaudeMetadataUserIdInjection"
  | "enableResponseFixer"
  | "responseFixerConfig"
  | "quotaDbRefreshIntervalSeconds"
  | "quotaLeasePercent5h"
  | "quotaLeasePercentDaily"
  | "quotaLeasePercentWeekly"
  | "quotaLeasePercentMonthly"
  | "quotaLeaseCapUsd"
  | "ipGeoLookupEnabled"
  | "ipExtractionConfig"
>;

/** 数字输入框的原始值：空串表示用户清空了输入框。 */
export type SettingsNumberInput = number | "";

export interface SettingsDraft {
  siteTitle: string;
  allowGlobalUsageView: boolean;
  currencyDisplay: CurrencyCode;
  billingModelSource: BillingModelSource;
  codexPriorityBillingSource: CodexPriorityBillingSource;
  billNonSuccessfulRequests: boolean;
  billHedgeLosers: boolean;
  legacyHedgeMaxInFlight: SettingsNumberInput;
  discoveryEnabled: boolean;
  discoveryConcurrency: SettingsNumberInput;
  maxDiscoveryRounds: SettingsNumberInput;
  discoverySlaMs: SettingsNumberInput;
  stickySlaMs: SettingsNumberInput;
  racingTotalTimeoutMs: SettingsNumberInput;
  stickyTimeoutCooldownMs: SettingsNumberInput;
  timezone: string | null;
  verboseProviderError: boolean;
  passThroughUpstreamErrorMessage: boolean;
  enableHttp2: boolean;
  enableOpenaiResponsesWebsocket: boolean;
  enableHighConcurrencyMode: boolean;
  interceptAnthropicWarmupRequests: boolean;
  enableThinkingSignatureRectifier: boolean;
  enableBillingHeaderRectifier: boolean;
  enableResponseInputRectifier: boolean;
  enableThinkingBudgetRectifier: boolean;
  enableThinkingEffortConflictRectifier: boolean;
  enableGeminiFunctionIdRectifier: boolean;
  allowNonConversationEndpointProviderFallback: boolean;
  fakeStreamingWhitelist: FakeStreamingWhitelistEntry[];
  streamGateMode: StreamGateSettingMode;
  affinityEnabled: boolean;
  affinityIgnoreClientSessionId: boolean;
  providerLiveStatsEnabled: boolean;
  replayEnabled: boolean | null;
  replayCacheTtlMinutes: string;
  cacheEffectivenessEnabled: boolean | null;
  enableCodexSessionIdCompletion: boolean;
  enableClaudeMetadataUserIdInjection: boolean;
  enableResponseFixer: boolean;
  responseFixerConfig: ResponseFixerConfig;
  quotaDbRefreshIntervalSeconds: string;
  quotaLeasePercent5h: number;
  quotaLeasePercentDaily: number;
  quotaLeasePercentWeekly: number;
  quotaLeasePercentMonthly: number;
  quotaLeaseCapUsd: string;
  ipGeoLookupEnabled: boolean;
  ipExtractionConfig: string;
}

export type SettingsPatch = Record<string, unknown>;

export interface SettingsFieldError {
  /** 表单里的字段（用于高亮与定位）。 */
  field: keyof SettingsDraft;
  /** 文案键，取 `settings.config.form` 下的已有键。 */
  messageKey:
    | "siteTitleRequired"
    | "replayCacheTtlInvalid"
    | "legacyHedgeMaxInFlightInvalid"
    | "discoverySettingsInvalid"
    | "discoveryWindowInvalid"
    | "ipLoggingInvalidJson"
    | "ipLoggingInvalidShape";
  /** `ipLoggingInvalidJson` 需要的解析器原文。 */
  detail?: string;
}

export interface SettingsPatchResult {
  patch: SettingsPatch;
  error: SettingsFieldError | null;
}

/** 解析错误时高亮定位用的 DOM id（与表单控件的 id 一致）。 */
export const SETTINGS_FIELD_ANCHOR_IDS: Partial<Record<keyof SettingsDraft, string>> = {
  siteTitle: "site-title",
  legacyHedgeMaxInFlight: "legacy-hedge-max-in-flight",
  discoveryEnabled: "discovery-enabled",
  discoveryConcurrency: "discovery-discoveryConcurrency",
  maxDiscoveryRounds: "discovery-maxDiscoveryRounds",
  discoverySlaMs: "discovery-discoverySlaMs",
  stickySlaMs: "discovery-stickySlaMs",
  racingTotalTimeoutMs: "discovery-racingTotalTimeoutMs",
  stickyTimeoutCooldownMs: "discovery-stickyTimeoutCooldownMs",
  replayCacheTtlMinutes: "replay-cache-ttl-minutes",
  ipExtractionConfig: "ip-extraction-config",
};

export function formatIpExtractionConfig(config: IpExtractionConfig): string {
  return JSON.stringify(config, null, 2);
}

export const DEFAULT_IP_EXTRACTION_CONFIG_TEXT = formatIpExtractionConfig(
  DEFAULT_IP_EXTRACTION_CONFIG
);

export function clampQuotaDbRefreshIntervalSeconds(raw: string): number {
  const parsed = Number(raw);
  if (!Number.isFinite(parsed)) return 1;
  const rounded = Math.round(parsed);
  return Math.min(300, Math.max(1, rounded));
}

/**
 * 把接口值摊成表单草稿。所有 `?? 默认值` 只出现在这里：
 * 它既是输入框的初始值，也是「未改动」的判定基线，因此默认值不会被当成用户输入提交。
 */
export function createSettingsDraft(source: SystemSettingsFormSource): SettingsDraft {
  return {
    siteTitle: source.siteTitle,
    allowGlobalUsageView: source.allowGlobalUsageView,
    currencyDisplay: source.currencyDisplay,
    billingModelSource: source.billingModelSource,
    codexPriorityBillingSource: source.codexPriorityBillingSource,
    billNonSuccessfulRequests: source.billNonSuccessfulRequests,
    billHedgeLosers: source.billHedgeLosers,
    legacyHedgeMaxInFlight: source.legacyHedgeMaxInFlight ?? 2,
    discoveryEnabled: source.discoveryEnabled,
    discoveryConcurrency: source.discoveryConcurrency,
    maxDiscoveryRounds: source.maxDiscoveryRounds,
    discoverySlaMs: source.discoverySlaMs,
    stickySlaMs: source.stickySlaMs,
    racingTotalTimeoutMs: source.racingTotalTimeoutMs,
    stickyTimeoutCooldownMs: source.stickyTimeoutCooldownMs,
    timezone: source.timezone,
    verboseProviderError: source.verboseProviderError,
    passThroughUpstreamErrorMessage: source.passThroughUpstreamErrorMessage,
    enableHttp2: source.enableHttp2,
    enableOpenaiResponsesWebsocket: source.enableOpenaiResponsesWebsocket,
    enableHighConcurrencyMode: source.enableHighConcurrencyMode,
    interceptAnthropicWarmupRequests: source.interceptAnthropicWarmupRequests,
    enableThinkingSignatureRectifier: source.enableThinkingSignatureRectifier,
    enableBillingHeaderRectifier: source.enableBillingHeaderRectifier,
    enableResponseInputRectifier: source.enableResponseInputRectifier,
    enableThinkingBudgetRectifier: source.enableThinkingBudgetRectifier,
    enableThinkingEffortConflictRectifier: source.enableThinkingEffortConflictRectifier,
    enableGeminiFunctionIdRectifier: source.enableGeminiFunctionIdRectifier,
    allowNonConversationEndpointProviderFallback:
      source.allowNonConversationEndpointProviderFallback,
    fakeStreamingWhitelist: (source.fakeStreamingWhitelist ?? []).map((entry) => ({
      model: entry.model,
      groupTags: [...entry.groupTags],
    })),
    streamGateMode: source.streamGateMode,
    affinityEnabled: source.affinityEnabled,
    affinityIgnoreClientSessionId: source.affinityIgnoreClientSessionId,
    providerLiveStatsEnabled: source.providerLiveStatsEnabled,
    replayEnabled: source.replayEnabled ?? null,
    replayCacheTtlMinutes: String(source.replayCacheTtlMinutes),
    cacheEffectivenessEnabled: source.cacheEffectivenessEnabled ?? null,
    enableCodexSessionIdCompletion: source.enableCodexSessionIdCompletion,
    enableClaudeMetadataUserIdInjection: source.enableClaudeMetadataUserIdInjection,
    enableResponseFixer: source.enableResponseFixer,
    responseFixerConfig: source.responseFixerConfig,
    quotaDbRefreshIntervalSeconds: String(source.quotaDbRefreshIntervalSeconds ?? 10),
    quotaLeasePercent5h: source.quotaLeasePercent5h ?? 0.05,
    quotaLeasePercentDaily: source.quotaLeasePercentDaily ?? 0.05,
    quotaLeasePercentWeekly: source.quotaLeasePercentWeekly ?? 0.05,
    quotaLeasePercentMonthly: source.quotaLeasePercentMonthly ?? 0.05,
    quotaLeaseCapUsd: source.quotaLeaseCapUsd != null ? String(source.quotaLeaseCapUsd) : "",
    ipGeoLookupEnabled: source.ipGeoLookupEnabled ?? true,
    ipExtractionConfig: formatIpExtractionConfig(
      source.ipExtractionConfig ?? DEFAULT_IP_EXTRACTION_CONFIG
    ),
  };
}

/**
 * 同一模型重复出现时合并分组标签，空 `groupTags`（全部群组）吸收显式标签，
 * 因为服务端 schema 拒绝重复项。
 */
export function sanitizeFakeStreamingWhitelist(
  entries: FakeStreamingWhitelistEntry[]
): FakeStreamingWhitelistEntry[] {
  const merged = new Map<string, Set<string>>();
  const allGroupsModels = new Set<string>();
  const order: string[] = [];
  for (const entry of entries) {
    const model = entry.model.trim();
    if (!model) continue;
    if (!merged.has(model)) {
      merged.set(model, new Set<string>());
      order.push(model);
    }
    if (entry.groupTags.length === 0) {
      allGroupsModels.add(model);
      continue;
    }
    if (allGroupsModels.has(model)) continue;
    const groups = merged.get(model);
    if (!groups) continue;
    for (const tag of entry.groupTags) {
      const trimmed = tag.trim();
      if (trimmed) groups.add(trimmed);
    }
  }
  return order.map((model) => ({
    model,
    groupTags: allGroupsModels.has(model) ? [] : Array.from(merged.get(model) ?? new Set<string>()),
  }));
}

function parseIpExtractionConfig(text: string): {
  config: IpExtractionConfig | null;
  error: SettingsFieldError | null;
} {
  const trimmed = text.trim();
  if (!trimmed) return { config: null, error: null };

  let parsed: unknown;
  try {
    parsed = JSON.parse(trimmed);
  } catch (error) {
    return {
      config: null,
      error: {
        field: "ipExtractionConfig",
        messageKey: "ipLoggingInvalidJson",
        detail: error instanceof Error ? error.message : String(error),
      },
    };
  }
  if (
    !parsed ||
    typeof parsed !== "object" ||
    !Array.isArray((parsed as { headers?: unknown }).headers)
  ) {
    return {
      config: null,
      error: { field: "ipExtractionConfig", messageKey: "ipLoggingInvalidShape" },
    };
  }
  return { config: parsed as IpExtractionConfig, error: null };
}

/** 草稿 -> 提交形状。校验失败时返回第一条错误，`patch` 仅供校验通过时使用。 */
export function buildSettingsPatch(draft: SettingsDraft): SettingsPatchResult {
  if (!draft.siteTitle.trim()) {
    return { patch: {}, error: { field: "siteTitle", messageKey: "siteTitleRequired" } };
  }

  const legacyHedgeMaxInFlight = Number(draft.legacyHedgeMaxInFlight);
  if (
    !Number.isSafeInteger(legacyHedgeMaxInFlight) ||
    legacyHedgeMaxInFlight < 1 ||
    legacyHedgeMaxInFlight > 4
  ) {
    return {
      patch: {},
      error: { field: "legacyHedgeMaxInFlight", messageKey: "legacyHedgeMaxInFlightInvalid" },
    };
  }

  const discoveryConfig = {
    discoveryConcurrency: Number(draft.discoveryConcurrency),
    maxDiscoveryRounds: Number(draft.maxDiscoveryRounds),
    discoverySlaMs: Number(draft.discoverySlaMs),
    stickySlaMs: Number(draft.stickySlaMs),
    racingTotalTimeoutMs: Number(draft.racingTotalTimeoutMs),
    stickyTimeoutCooldownMs: Number(draft.stickyTimeoutCooldownMs),
  };
  if (draft.discoveryEnabled) {
    for (const [field, value] of Object.entries(discoveryConfig)) {
      const [min, max] = DISCOVERY_FIELD_LIMITS[field as keyof typeof DISCOVERY_FIELD_LIMITS];
      if (!Number.isSafeInteger(value) || value < min || value > max) {
        return {
          patch: {},
          error: {
            field: field as keyof SettingsDraft,
            messageKey: "discoverySettingsInvalid",
          },
        };
      }
    }
    if (
      discoveryConfig.racingTotalTimeoutMs <
      discoveryConfig.stickySlaMs +
        discoveryConfig.maxDiscoveryRounds * discoveryConfig.discoverySlaMs
    ) {
      return {
        patch: {},
        error: { field: "racingTotalTimeoutMs", messageKey: "discoveryWindowInvalid" },
      };
    }
  }

  const ipExtraction = parseIpExtractionConfig(draft.ipExtractionConfig);
  if (ipExtraction.error) return { patch: {}, error: ipExtraction.error };

  const patch: SettingsPatch = {
    siteTitle: draft.siteTitle,
    allowGlobalUsageView: draft.allowGlobalUsageView,
    currencyDisplay: draft.currencyDisplay,
    billingModelSource: draft.billingModelSource,
    codexPriorityBillingSource: draft.codexPriorityBillingSource,
    billNonSuccessfulRequests: draft.billNonSuccessfulRequests,
    billHedgeLosers: draft.billHedgeLosers,
    legacyHedgeMaxInFlight,
    discoveryEnabled: draft.discoveryEnabled,
    ...(draft.discoveryEnabled ? discoveryConfig : {}),
    timezone: draft.timezone,
    verboseProviderError: draft.verboseProviderError,
    passThroughUpstreamErrorMessage: draft.passThroughUpstreamErrorMessage,
    enableHttp2: draft.enableHttp2,
    enableOpenaiResponsesWebsocket: draft.enableOpenaiResponsesWebsocket,
    enableHighConcurrencyMode: draft.enableHighConcurrencyMode,
    interceptAnthropicWarmupRequests: draft.interceptAnthropicWarmupRequests,
    enableThinkingSignatureRectifier: draft.enableThinkingSignatureRectifier,
    enableBillingHeaderRectifier: draft.enableBillingHeaderRectifier,
    enableResponseInputRectifier: draft.enableResponseInputRectifier,
    enableThinkingBudgetRectifier: draft.enableThinkingBudgetRectifier,
    enableThinkingEffortConflictRectifier: draft.enableThinkingEffortConflictRectifier,
    enableGeminiFunctionIdRectifier: draft.enableGeminiFunctionIdRectifier,
    allowNonConversationEndpointProviderFallback:
      draft.allowNonConversationEndpointProviderFallback,
    fakeStreamingWhitelist: sanitizeFakeStreamingWhitelist(draft.fakeStreamingWhitelist),
    streamGateMode: draft.streamGateMode,
    affinityEnabled: draft.affinityEnabled,
    affinityIgnoreClientSessionId: draft.affinityIgnoreClientSessionId,
    providerLiveStatsEnabled: draft.providerLiveStatsEnabled,
    replayEnabled: draft.replayEnabled,
    replayCacheTtlMinutes: Number(draft.replayCacheTtlMinutes),
    cacheEffectivenessEnabled: draft.cacheEffectivenessEnabled,
    enableCodexSessionIdCompletion: draft.enableCodexSessionIdCompletion,
    enableClaudeMetadataUserIdInjection: draft.enableClaudeMetadataUserIdInjection,
    enableResponseFixer: draft.enableResponseFixer,
    responseFixerConfig: draft.responseFixerConfig,
    quotaDbRefreshIntervalSeconds: clampQuotaDbRefreshIntervalSeconds(
      draft.quotaDbRefreshIntervalSeconds
    ),
    quotaLeasePercent5h: draft.quotaLeasePercent5h,
    quotaLeasePercentDaily: draft.quotaLeasePercentDaily,
    quotaLeasePercentWeekly: draft.quotaLeasePercentWeekly,
    quotaLeasePercentMonthly: draft.quotaLeasePercentMonthly,
    quotaLeaseCapUsd:
      draft.quotaLeaseCapUsd.trim() === "" ? null : parseFloat(draft.quotaLeaseCapUsd),
    ipGeoLookupEnabled: draft.ipGeoLookupEnabled,
    ipExtractionConfig: ipExtraction.config,
  };
  return { patch, error: null };
}

/**
 * 当前补丁相对基线补丁的差集。基线里没有的键（例如刚开的 discovery 数字项）也算改动；
 * 当前里没有的键（例如刚关掉的 discovery 数字项）不产生删除——服务端缺席即不动。
 */
export function diffSettingsPatch(current: SettingsPatch, baseline: SettingsPatch): SettingsPatch {
  const patch: SettingsPatch = {};
  for (const [key, value] of Object.entries(current)) {
    if (JSON.stringify(value) === JSON.stringify(baseline[key])) continue;
    patch[key] = value;
  }
  return patch;
}

export interface SettingsGroup {
  id: "site" | "billing" | "discovery" | "request" | "quota" | "ip";
  /** 快速定位的滚动目标（组内第一个控件的 id）。 */
  anchorId: string;
  /** `settings.config.form` 下的组名键。 */
  labelKey:
    | "groupSite"
    | "groupBilling"
    | "groupDiscovery"
    | "groupRequest"
    | "groupQuota"
    | "groupIp";
  /** 该组在提交补丁里的字段；顺序与表单 DOM 一致。 */
  fields: ReadonlyArray<keyof SettingsDraft>;
}

/**
 * 分组只做定位与「改动标记」，不改变控件顺序与布局。
 */
export const SYSTEM_SETTINGS_GROUPS: ReadonlyArray<SettingsGroup> = [
  {
    id: "site",
    anchorId: "site-title",
    labelKey: "groupSite",
    fields: [
      "siteTitle",
      "currencyDisplay",
      "billingModelSource",
      "codexPriorityBillingSource",
      "timezone",
    ],
  },
  {
    id: "billing",
    anchorId: "allow-global-usage",
    labelKey: "groupBilling",
    fields: [
      "allowGlobalUsageView",
      "billNonSuccessfulRequests",
      "billHedgeLosers",
      "legacyHedgeMaxInFlight",
    ],
  },
  {
    id: "discovery",
    anchorId: "discovery-enabled",
    labelKey: "groupDiscovery",
    fields: [
      "discoveryEnabled",
      "discoveryConcurrency",
      "maxDiscoveryRounds",
      "discoverySlaMs",
      "stickySlaMs",
      "racingTotalTimeoutMs",
      "stickyTimeoutCooldownMs",
    ],
  },
  {
    id: "request",
    anchorId: "verbose-provider-error",
    labelKey: "groupRequest",
    fields: [
      "verboseProviderError",
      "passThroughUpstreamErrorMessage",
      "enableHttp2",
      "enableOpenaiResponsesWebsocket",
      "enableHighConcurrencyMode",
      "interceptAnthropicWarmupRequests",
      "enableThinkingSignatureRectifier",
      "enableThinkingBudgetRectifier",
      "enableThinkingEffortConflictRectifier",
      "enableGeminiFunctionIdRectifier",
      "enableBillingHeaderRectifier",
      "enableResponseInputRectifier",
      "allowNonConversationEndpointProviderFallback",
      "fakeStreamingWhitelist",
      "streamGateMode",
      "affinityEnabled",
      "affinityIgnoreClientSessionId",
      "providerLiveStatsEnabled",
      "replayEnabled",
      "replayCacheTtlMinutes",
      "cacheEffectivenessEnabled",
      "enableCodexSessionIdCompletion",
      "enableClaudeMetadataUserIdInjection",
      "enableResponseFixer",
      "responseFixerConfig",
    ],
  },
  {
    id: "quota",
    anchorId: "quota-lease-section",
    labelKey: "groupQuota",
    fields: [
      "quotaDbRefreshIntervalSeconds",
      "quotaLeasePercent5h",
      "quotaLeasePercentDaily",
      "quotaLeasePercentWeekly",
      "quotaLeasePercentMonthly",
      "quotaLeaseCapUsd",
    ],
  },
  {
    id: "ip",
    anchorId: "ip-geo-lookup-enabled",
    labelKey: "groupIp",
    fields: ["ipGeoLookupEnabled", "ipExtractionConfig"],
  },
];

/** 与基线相比发生变化的字段（与校验无关，用于改动提示）。 */
export function dirtySettingsFields(
  current: SettingsDraft,
  baseline: SettingsDraft
): Set<keyof SettingsDraft> {
  const dirty = new Set<keyof SettingsDraft>();
  for (const key of Object.keys(current) as Array<keyof SettingsDraft>) {
    if (JSON.stringify(current[key]) !== JSON.stringify(baseline[key])) dirty.add(key);
  }
  return dirty;
}

/** 改动字段所属的组（用于导航上的改动点）。 */
export function changedSettingsGroups(
  fields: Iterable<keyof SettingsDraft>
): Set<SettingsGroup["id"]> {
  const dirty = new Set(fields);
  const groups = new Set<SettingsGroup["id"]>();
  for (const group of SYSTEM_SETTINGS_GROUPS) {
    if (group.fields.some((field) => dirty.has(field))) groups.add(group.id);
  }
  return groups;
}
