// 使用记录页离线预览的唯一 fixture：before/after 两份静态导出共用同一份脱敏数据。
// 所有域名/IP/凭据均为文档占位值，不含真实环境信息。

const NOW = Date.parse("2026-01-15T12:00:00.000Z");
const LONG_MODEL =
  "anthropic/claude-sonnet-4-5-20250929-enterprise-region-audit-alias-with-a-very-long-model-identifier";
const LONG_PROVIDER =
  "provider-enterprise-region-ap-southeast-with-a-very-long-routing-path-01";
const LONG_SESSION =
  "session-long-identifier-20260115-prefix-affinity-demo-0123456789abcdef0123456789abcdef";
const LONG_ERROR =
  "Upstream returned HTTP 502 after streaming 2048 bytes: proxy route /v1/messages -> example.com/gateway/anthropic/v1/messages failed during upstream_receive. " +
  "This deliberately long error sentence verifies that the complete error remains reachable in the compact summary and detail drawer without a 200-character ellipsis. ".repeat(
    2
  );

function iso(minutesAgo) {
  return new Date(NOW - minutesAgo * 60_000).toISOString();
}

function costBreakdown(overrides = {}) {
  return {
    input: "0.001200",
    output: "0.002400",
    cache_creation: "0.000300",
    cache_creation_5m: "0.000300",
    cache_creation_1h: "0",
    cache_read: "0.000120",
    base_total: "0.004020",
    provider_multiplier: 1,
    group_multiplier: 1,
    total: "0.004020",
    ...overrides,
  };
}

function providerChain(statusCode = 200, overrides = {}) {
  return [
    {
      id: 101,
      name: LONG_PROVIDER,
      vendorId: 1,
      providerType: "claude",
      endpointId: 1,
      endpointUrl: "https://api.example.com/anthropic",
      reason: statusCode >= 400 ? "retry_failed" : "initial_selection",
      selectionMethod: "weighted_random",
      priority: 0,
      weight: 1,
      costMultiplier: 1,
      groupTag: "default",
      circuitState: "closed",
      circuitFailureCount: statusCode >= 400 ? 1 : 0,
      circuitFailureThreshold: 5,
      timestamp: NOW - 600_000,
      attemptNumber: 1,
      statusCode,
      errorMessage:
        statusCode >= 400
          ? LONG_ERROR
          : undefined,
      ...overrides,
    },
  ];
}

function makeLog(index, overrides = {}) {
  const statusCode = overrides.statusCode ?? 200;
  const isError = statusCode >= 400;
  const errorMessage = overrides.errorMessage ?? (isError ? LONG_ERROR : null);
  const cost = costBreakdown();
  return {
    id: index + 1,
    createdAt: iso(index * 3 + 1),
    sessionId: index % 3 === 0 ? null : LONG_SESSION,
    sourceSessionId: index % 3 === 0 ? null : `${LONG_SESSION}-physical`,
    sourceSessionIds: index % 3 === 0 ? undefined : [`${LONG_SESSION}-physical`],
    sessionIdentityKind: index % 3 === 0 ? null : "session_id",
    requestSequence: index % 3 === 0 ? null : index + 1,
    userName: index % 2 === 0 ? "preview-admin" : "preview-user-with-long-name",
    keyName: index % 2 === 0 ? "key-primary-0123456789" : "key-readonly-abcdef012345",
    providerName: index % 4 === 3 ? null : LONG_PROVIDER,
    model: index % 4 === 3 ? null : LONG_MODEL,
    originalModel: index % 5 === 0 ? "claude-sonnet-4-5-20250929" : null,
    actualResponseModel:
      index % 5 === 0 ? `${LONG_MODEL}-actual-response-returned-by-upstream` : null,
    endpoint:
      index % 4 === 3
        ? "/v1/messages/count_tokens"
        : index % 2 === 0
          ? "/v1/messages"
          : "/v1/chat/completions",
    statusCode,
    inputTokens: 1200 + index * 17,
    outputTokens: 340 + index * 11,
    cacheCreationInputTokens: 40,
    cacheReadInputTokens: 120,
    cacheCreation5mInputTokens: 40,
    cacheCreation1hInputTokens: 0,
    cacheTtlApplied: "5m",
    theoreticalCacheTokens: 160,
    cacheScoreEligible: true,
    cacheScoreExcludedReason: null,
    cacheInputTotal: 1360,
    actualCacheRate: 0.12,
    theoreticalCacheRate: 0.2,
    requestCacheCoefficientBp: 10000,
    requestCacheMetricAvailability: "available",
    totalTokens: 1540 + index * 28,
    costUsd: "0.004020",
    costMultiplier: "1",
    groupCostMultiplier: "1",
    costBreakdown: cost,
    hedgeLosers:
      index % 6 === 5
        ? [
            {
              providerId: 102,
              providerName: `${LONG_PROVIDER}-hedge-loser`,
              attemptNumber: 2,
              costUsd: "0.001100",
              inputTokens: 200,
              outputTokens: 100,
              cacheCreationInputTokens: 0,
              cacheReadInputTokens: 0,
            },
          ]
        : null,
    durationMs: 1800 + index * 30,
    ttftMs: 300 + index * 5,
    firstByteMs: 320 + index * 5,
    errorMessage,
    providerChain: providerChain(statusCode, overrides.providerChainItem ?? {}),
    routingTrace: {
      version: 1,
      mode: "discovery",
      startedAt: NOW - 600_000 - 1800,
      updatedAt: NOW - 600_000,
      discoveryEnabled: true,
      eligible: true,
      events: [
        {
          type: "request_started",
          at: NOW - 600_000 - 1800,
          elapsedMs: 0,
          provider: { id: 101, name: LONG_PROVIDER },
        },
        {
          type: "attempt_started",
          at: NOW - 600_000 - 1700,
          elapsedMs: 100,
          attemptId: "attempt-1",
          attemptKind: "normal",
          round: 0,
          provider: { id: 101, name: LONG_PROVIDER },
        },
        {
          type: "attempt_finished",
          at: NOW - 600_000 - 200,
          elapsedMs: 1600,
          attemptId: "attempt-1",
          outcome: isError ? "failed" : "winner",
          statusCode,
          provider: { id: 101, name: LONG_PROVIDER },
        },
        {
          type: "winner_committed",
          at: NOW - 600_000 - 150,
          elapsedMs: 1650,
          attemptId: "attempt-1",
          attemptKind: "normal",
          provider: { id: 101, name: LONG_PROVIDER },
        },
        {
          type: "request_finished",
          at: NOW - 600_000,
          elapsedMs: 1800,
          outcome: isError ? "failed" : "success",
          statusCode,
        },
      ],
      summary: {
        rounds: 0,
        attemptsPerRequest: 1,
        winnerProviderId: isError ? undefined : 101,
        winnerOrigin: "normal",
        outcome: isError ? "failed" : "success",
        statusCode,
      },
    },
    blockedBy: null,
    blockedReason: null,
    isReplay: index % 7 === 6,
    replaySourceRequestId: index % 7 === 6 ? 9000 + index : null,
    userAgent: "preview-client/1.0 (offline fixture)",
    clientIp: "198.51.100.7",
    messagesCount: 4 + (index % 5),
    context1mApplied: index % 8 === 7,
    swapCacheTtlApplied: false,
    specialSettings:
      index % 4 === 1
        ? [
            {
              type: "protocol_conversion",
              scope: "request",
              hit: true,
              clientProtocol: "openai-responses",
              targetProtocol: "openai-chat",
            },
            {
              type: "protocol_conversion_loss",
              scope: "request",
              hit: true,
              direction: "request",
              clientProtocol: "openai-responses",
              targetProtocol: "openai-chat",
              total: 3,
              rewriteTotal: 1,
              degradeTotal: 1,
              infoTotal: 1,
              groups: [
                { capability: "cache_control", action: "dropped", count: 1, severity: "rewrite" },
                { capability: "thinking.signature", action: "downgraded", count: 1, severity: "degrade" },
                { capability: "store", action: "rewritten", count: 1, severity: "info" },
              ],
            },
            {
              type: "codex_reasoning_effort",
              scope: "request",
              hit: true,
              effort: "high",
            },
            {
              type: "provider_parameter_override",
              scope: "provider",
              providerId: 101,
              providerName: LONG_PROVIDER,
              providerType: "claude",
              hit: true,
              changed: true,
              changes: [
                { path: "reasoning.effort", before: "high", after: "max", changed: true },
              ],
            },
            {
              type: "pricing_resolution",
              scope: "billing",
              hit: true,
              modelName: LONG_MODEL,
              resolvedModelName: LONG_MODEL,
              resolvedPricingProviderKey: "preview-pricing-provider",
              source: "cloud_exact",
            },
          ]
        : index % 9 === 8
          ? [
              {
                type: "protocol_conversion_failed",
                scope: "request",
                hit: true,
                clientProtocol: "openai-responses",
                targetProtocol: "openai-chat",
                phase: "body_conversion",
                reason: "tool arguments could not be decoded",
                fallback: true,
              },
            ]
          : null,
    anthropicEffort: index % 4 === 1 ? "high" : null,
    ...overrides,
  };
}

function buildLogs() {
  const logs = [];
  for (let index = 0; index < 24; index += 1) {
    const overrides = {};
    if (index === 1) overrides.statusCode = 502;
    if (index === 2) {
      overrides.statusCode = 429;
      overrides.errorMessage = "rate limit exceeded for preview fixture";
    }
    if (index === 5) overrides.blockedBy = "sensitive_word";
    if (index === 5) {
      overrides.statusCode = 400;
      overrides.blockedReason = JSON.stringify({ rule: "preview-sensitive", action: "block" });
      overrides.errorMessage = "Blocked by preview sensitive word rule";
    }
    if (index === 8) {
      overrides.statusCode = 500;
      overrides.isReplay = false;
      overrides.specialSettings = [
        {
          type: "protocol_conversion_failed",
          scope: "request",
          hit: true,
          clientProtocol: "openai-responses",
          targetProtocol: "openai-chat",
          phase: "body_conversion",
          reason: "tool arguments could not be decoded",
          fallback: true,
        },
      ];
    }
    logs.push(makeLog(index, overrides));
  }
  return logs;
}

const LOGS = buildLogs();
const STATS = {
  totalRequests: 128,
  totalCost: 1.234567,
  totalTokens: 987654,
  totalInputTokens: 654321,
  totalOutputTokens: 123456,
  totalCacheCreationTokens: 12000,
  totalCacheReadTokens: 198777,
  totalCacheCreation5mTokens: 9000,
  totalCacheCreation1hTokens: 3000,
};

const USERS = [
  { id: 1, name: "preview-admin", role: "admin" },
  { id: 2, name: "preview-user-with-long-name", role: "user" },
];
const KEYS = [
  { id: 11, userId: 1, name: "key-primary-0123456789", key: "sk-preview-placeholder", isEnabled: true, canLoginWebUi: true },
  { id: 22, userId: 2, name: "key-readonly-abcdef012345", key: "sk-preview-placeholder", isEnabled: true, canLoginWebUi: true },
];
const PROVIDERS = [
  {
    id: 101,
    name: LONG_PROVIDER,
    url: "https://api.example.com",
    maskedKey: "sk-***-preview",
    isEnabled: true,
    weight: 1,
    priority: 0,
    groupPriorities: null,
    costMultiplier: 1,
    groupTag: "default",
    providerType: "claude",
    providerVendorId: 1,
    preserveClientIp: false,
  },
  {
    id: 102,
    name: `${LONG_PROVIDER}-hedge-loser`,
    url: "https://backup.example.com",
    maskedKey: "sk-***-preview",
    isEnabled: true,
    weight: 1,
    priority: 1,
    groupPriorities: null,
    costMultiplier: 1,
    groupTag: "default",
    providerType: "openai-compatible",
    providerVendorId: 2,
    preserveClientIp: false,
  },
];
const ACTIVE_SESSIONS = [
  {
    sessionId: LONG_SESSION,
    userName: "preview-admin",
    userId: 1,
    keyId: 11,
    keyName: "key-primary-0123456789",
    providerId: 101,
    providerName: LONG_PROVIDER,
    model: LONG_MODEL,
    apiType: "chat",
    startTime: NOW - 120_000,
    inputTokens: 2000,
    outputTokens: 800,
    cacheCreationInputTokens: 100,
    cacheReadInputTokens: 400,
    totalTokens: 2800,
    costUsd: "0.012300",
    status: "in_progress",
    durationMs: 120_000,
    requestCount: 3,
    concurrentCount: 1,
  },
];
const SETTINGS = {
  id: 1,
  siteTitle: "CC Hub Preview",
  allowGlobalUsageView: true,
  currencyDisplay: "USD",
  billingModelSource: "original",
  codexPriorityBillingSource: "requested",
  billNonSuccessfulRequests: false,
  billHedgeLosers: true,
  legacyHedgeMaxInFlight: 2,
  timezone: "UTC",
  enableClientVersionCheck: false,
  verboseProviderError: false,
  passThroughUpstreamErrorMessage: true,
  enableHttp2: true,
  enableOpenaiResponsesWebsocket: true,
  enableHighConcurrencyMode: false,
  interceptAnthropicWarmupRequests: false,
  enableThinkingSignatureRectifier: true,
  enableThinkingBudgetRectifier: true,
  enableThinkingEffortConflictRectifier: true,
  enableGeminiFunctionIdRectifier: true,
  enableBillingHeaderRectifier: true,
  enableResponseInputRectifier: true,
  allowNonConversationEndpointProviderFallback: true,
  fakeStreamingWhitelist: [],
  enableCodexSessionIdCompletion: true,
  enableClaudeMetadataUserIdInjection: true,
  enableResponseFixer: true,
  responseFixerConfig: { fixTruncatedJson: true, fixMalformedUtf8: true },
  ipExtractionConfig: null,
  ipGeoLookupEnabled: false,
};
const OVERVIEW = {
  concurrentSessions: 1,
  todayRequests: 128,
  todayCost: 1.234567,
  avgResponseTime: 2100,
  todayErrorRate: 3.1,
  yesterdaySamePeriodRequests: 100,
  yesterdaySamePeriodCost: 1.0,
  yesterdaySamePeriodAvgResponseTime: 2200,
  recentMinuteRequests: 4,
};

export const FIXTURE = {
  logs: LOGS,
  stats: STATS,
  users: USERS,
  keys: KEYS,
  providers: PROVIDERS,
  activeSessions: ACTIVE_SESSIONS,
  settings: SETTINGS,
  overview: OVERVIEW,
  sourceSessionIdsByIdentity: { [LONG_SESSION]: [`${LONG_SESSION}-physical`] },
  modelOptions: [LONG_MODEL, "claude-sonnet-4-5-20250929", "gpt-5.4"],
  statusCodeOptions: [200, 400, 429, 500, 502],
  endpointOptions: ["/v1/messages", "/v1/chat/completions", "/v1/responses", "/v1beta"],
  sessionIdOptions: [LONG_SESSION],
};

export function buildBootstrap(role = "admin", locale = "en") {
  const user =
    role === "user"
      ? { id: 2, name: "preview-user-with-long-name", role: "user" }
      : { id: 1, name: "preview-admin", role: "admin" };
  return {
    session: {
      user,
      key: { canLoginWebUi: true },
    },
    siteTitle: "CC Hub Preview",
    timeZone: "UTC",
    locale,
  };
}

export function listMockRoutes() {
  return [
    "GET /api/v1/system/settings",
    "GET /api/v1/system/display-settings",
    "GET /api/v1/system/timezone",
    "GET /api/v1/sessions",
    "GET /api/v1/usage-logs",
    "GET /api/v1/usage-logs/stats",
    "GET /api/v1/usage-logs/filter-options",
    "GET /api/v1/usage-logs/models",
    "GET /api/v1/usage-logs/status-codes",
    "GET /api/v1/usage-logs/endpoints",
    "GET /api/v1/usage-logs/session-id-suggestions",
    "POST /api/v1/usage-logs/exports",
    "GET /api/v1/usage-logs/exports/:jobId",
    "GET /api/v1/providers",
    "GET /api/v1/users:filter-search",
    "GET /api/v1/users/:userId/keys",
    "GET /api/v1/dashboard/overview",
    "GET /api/v1/me/metadata",
    "GET /api/v1/sessions/:sessionId/messages/exists",
    "GET /api/v1/sessions/:sessionId/origin-chain",
  ];
}

export function selectMockResponse(pathname, role = "admin") {
  if (pathname === "/api/v1/system/settings" || pathname === "/api/v1/system/display-settings") {
    return FIXTURE.settings;
  }
  if (pathname === "/api/v1/system/timezone") return { timeZone: "UTC" };
  if (pathname === "/api/v1/sessions") return { items: FIXTURE.activeSessions };
  if (pathname === "/api/v1/usage-logs") {
    return {
      logs: FIXTURE.logs,
      sourceSessionIdsByIdentity: FIXTURE.sourceSessionIdsByIdentity,
      nextCursor: null,
      hasMore: false,
      pageInfo: { page: 1, pageSize: 50, total: FIXTURE.logs.length, totalPages: 1 },
    };
  }
  if (pathname === "/api/v1/usage-logs/stats") return FIXTURE.stats;
  if (pathname === "/api/v1/usage-logs/filter-options") {
    return {
      users: FIXTURE.users,
      providers: FIXTURE.providers,
      models: FIXTURE.modelOptions,
      statusCodes: FIXTURE.statusCodeOptions,
      endpoints: FIXTURE.endpointOptions,
    };
  }
  if (pathname === "/api/v1/usage-logs/models") return { items: FIXTURE.modelOptions };
  if (pathname === "/api/v1/usage-logs/status-codes") return { items: FIXTURE.statusCodeOptions };
  if (pathname === "/api/v1/usage-logs/endpoints") return { items: FIXTURE.endpointOptions };
  if (pathname === "/api/v1/usage-logs/session-id-suggestions") {
    return { items: FIXTURE.sessionIdOptions };
  }
  if (pathname === "/api/v1/providers") return { items: FIXTURE.providers };
  if (pathname === "/api/v1/users:filter-search") return { items: FIXTURE.users };
  if (/^\/api\/v1\/users\/\d+\/keys$/.test(pathname)) {
    const userId = Number(pathname.split("/")[4]);
    return { items: FIXTURE.keys.filter((key) => key.userId === userId) };
  }
  if (pathname === "/api/v1/dashboard/overview") return FIXTURE.overview;
  if (pathname === "/api/v1/me/metadata") {
    return { userName: role === "user" ? "preview-user-with-long-name" : "preview-admin" };
  }
  if (/\/messages\/exists$/.test(pathname)) return { exists: false };
  if (/\/origin-chain$/.test(pathname)) return { items: [] };
  if (pathname === "/api/v1/usage-logs/exports") return { jobId: "preview-export" };
  if (/^\/api\/v1\/usage-logs\/exports\/[^/]+$/.test(pathname)) {
    return {
      jobId: "preview-export",
      status: "completed",
      processedRows: FIXTURE.logs.length,
      totalRows: FIXTURE.logs.length,
      progressPercent: 100,
      format: "csv",
    };
  }
  return undefined;
}
