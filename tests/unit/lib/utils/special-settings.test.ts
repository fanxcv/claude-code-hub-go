import { describe, expect, test } from "vitest";
import type { SpecialSetting } from "@/types/special-settings";
import {
  buildUnifiedSpecialSettings,
  hasPriorityServiceTierSpecialSetting,
  hasUltrafastServiceTierSpecialSetting,
} from "@/lib/utils/special-settings";

describe("buildUnifiedSpecialSettings", () => {
  test("无任何输入时应返回 null", () => {
    expect(buildUnifiedSpecialSettings({ existing: null })).toBe(null);
  });

  test("blockedBy=warmup 时应派生 guard_intercept 特殊设置", () => {
    const settings = buildUnifiedSpecialSettings({
      existing: null,
      blockedBy: "warmup",
      blockedReason: JSON.stringify({ reason: "anthropic_warmup_intercepted" }),
      statusCode: 200,
    });

    expect(settings).not.toBeNull();
    expect(settings).toEqual(
      expect.arrayContaining([
        expect.objectContaining({
          type: "guard_intercept",
          scope: "guard",
          hit: true,
          guard: "warmup",
          action: "intercept_response",
          statusCode: 200,
        }),
      ])
    );
  });

  test("blockedBy=sensitive_word 时应派生 guard_intercept 特殊设置", () => {
    const settings = buildUnifiedSpecialSettings({
      existing: null,
      blockedBy: "sensitive_word",
      blockedReason: JSON.stringify({ word: "x" }),
      statusCode: 400,
    });

    expect(settings).not.toBeNull();
    expect(settings).toEqual(
      expect.arrayContaining([
        expect.objectContaining({
          type: "guard_intercept",
          scope: "guard",
          hit: true,
          guard: "sensitive_word",
          action: "block_request",
          statusCode: 400,
        }),
      ])
    );
  });

  test("cacheTtlApplied 存在时应派生 anthropic_cache_ttl_header_override 特殊设置", () => {
    const settings = buildUnifiedSpecialSettings({
      existing: null,
      cacheTtlApplied: "1h",
    });

    expect(settings).not.toBeNull();
    expect(settings).toEqual(
      expect.arrayContaining([
        expect.objectContaining({
          type: "anthropic_cache_ttl_header_override",
          scope: "request_header",
          hit: true,
          ttl: "1h",
        }),
      ])
    );
  });

  test("context1mApplied=true no longer derives header override (1M context GA)", () => {
    const settings = buildUnifiedSpecialSettings({
      existing: null,
      context1mApplied: true,
    });

    expect(settings).toBe(null);
  });

  test("应合并 existing specialSettings 与派生 specialSettings", () => {
    const existing: SpecialSetting[] = [
      {
        type: "provider_parameter_override",
        scope: "provider",
        providerId: 1,
        providerName: "p",
        providerType: "codex",
        hit: true,
        changed: true,
        changes: [{ path: "temperature", before: 1, after: 0.2, changed: true }],
      },
    ];

    const settings = buildUnifiedSpecialSettings({
      existing,
      blockedBy: "warmup",
      blockedReason: JSON.stringify({ reason: "anthropic_warmup_intercepted" }),
      statusCode: 200,
    });

    expect(settings).not.toBeNull();
    expect(settings).toEqual(
      expect.arrayContaining([
        expect.objectContaining({ type: "provider_parameter_override" }),
        expect.objectContaining({ type: "guard_intercept", guard: "warmup" }),
      ])
    );
  });

  test("应对重复的派生项去重（例如 existing 已包含同类 guard_intercept）", () => {
    const existing: SpecialSetting[] = [
      {
        type: "guard_intercept",
        scope: "guard",
        hit: true,
        guard: "warmup",
        action: "intercept_response",
        statusCode: 200,
        reason: JSON.stringify({ reason: "anthropic_warmup_intercepted" }),
      },
    ];

    const settings = buildUnifiedSpecialSettings({
      existing,
      blockedBy: "warmup",
      blockedReason: JSON.stringify({ reason: "anthropic_warmup_intercepted" }),
      statusCode: 200,
    });

    expect(settings).not.toBeNull();
    expect(settings?.filter((s) => s.type === "guard_intercept").length).toBe(1);
  });

  test("thinking_placeholder_signature_rectifier 应原样保留，且同块数条目折叠为一条", () => {
    // Go 侧新增的主动型剥离条目：前端无专属展示，走通用渲染 + 统一化流程，
    // 故此用例只钉住「不被丢弃」与去重口径（块数相同折叠、不同则各自保留）。
    const entry = (removedPlaceholderThinkingBlocks: number): SpecialSetting => ({
      type: "thinking_placeholder_signature_rectifier",
      scope: "request",
      hit: true,
      removedPlaceholderThinkingBlocks,
    });

    const settings = buildUnifiedSpecialSettings({
      existing: [entry(1), entry(1), entry(2)],
    });

    expect(settings).not.toBeNull();
    expect(settings).toEqual([entry(1), entry(2)]);
  });

  test("guard_intercept 去重时不应受 reason 差异影响", () => {
    const existing: SpecialSetting[] = [
      {
        type: "guard_intercept",
        scope: "guard",
        hit: true,
        guard: "warmup",
        action: "intercept_response",
        statusCode: 200,
        reason: JSON.stringify({ reason: "a" }),
      },
    ];

    const settings = buildUnifiedSpecialSettings({
      existing,
      blockedBy: "warmup",
      blockedReason: JSON.stringify({ reason: "b" }),
      statusCode: 200,
    });

    expect(settings).not.toBeNull();
    expect(settings?.filter((s) => s.type === "guard_intercept").length).toBe(1);
  });
});

describe("hasPriorityServiceTierSpecialSetting", () => {
  test("returns true when codex actual service tier is priority", () => {
    expect(
      hasPriorityServiceTierSpecialSetting([
        {
          type: "codex_service_tier_result",
          scope: "response",
          hit: true,
          requestedServiceTier: "default",
          actualServiceTier: "priority",
          billingSourcePreference: "actual",
          resolvedFrom: "actual",
          effectivePriority: true,
        },
      ])
    ).toBe(true);
  });

  test("returns true when billing follows requested priority even if actual tier is downgraded", () => {
    expect(
      hasPriorityServiceTierSpecialSetting([
        {
          type: "provider_parameter_override",
          scope: "provider",
          providerId: 1,
          providerName: "p",
          providerType: "codex",
          hit: true,
          changed: true,
          changes: [{ path: "service_tier", before: null, after: "priority", changed: true }],
        },
        {
          type: "codex_service_tier_result",
          scope: "response",
          hit: true,
          requestedServiceTier: "priority",
          actualServiceTier: "default",
          billingSourcePreference: "requested",
          resolvedFrom: "requested",
          effectivePriority: true,
        },
      ])
    ).toBe(true);
  });

  test("treats fast as the renamed priority tier in actual tier and override changes", () => {
    expect(
      hasPriorityServiceTierSpecialSetting([
        {
          type: "codex_service_tier_result",
          scope: "response",
          hit: true,
          requestedServiceTier: "fast",
          actualServiceTier: "fast",
          billingSourcePreference: null,
          resolvedFrom: null,
          effectivePriority: false,
        },
      ])
    ).toBe(true);

    expect(
      hasPriorityServiceTierSpecialSetting([
        {
          type: "provider_parameter_override",
          scope: "provider",
          providerId: 1,
          providerName: "p",
          providerType: "codex",
          hit: true,
          changed: true,
          changes: [{ path: "service_tier", before: null, after: "fast", changed: true }],
        },
      ])
    ).toBe(true);
  });

  test("treats ultrafast as a distinct tier for the ultra fast badge", () => {
    expect(
      hasUltrafastServiceTierSpecialSetting([
        {
          type: "provider_parameter_override",
          scope: "provider",
          providerId: 1,
          providerName: "p",
          providerType: "codex",
          hit: true,
          changed: true,
          changes: [{ path: "service_tier", before: null, after: "ultrafast", changed: true }],
        },
      ])
    ).toBe(true);
    expect(
      hasPriorityServiceTierSpecialSetting([
        {
          type: "provider_parameter_override",
          scope: "provider",
          providerId: 1,
          providerName: "p",
          providerType: "codex",
          hit: true,
          changed: true,
          changes: [{ path: "service_tier", before: null, after: "ultrafast", changed: true }],
        },
      ])
    ).toBe(false);
  });

  test("returns false when billing follows actual non-priority tier", () => {
    expect(
      hasPriorityServiceTierSpecialSetting([
        {
          type: "codex_service_tier_result",
          scope: "response",
          hit: true,
          requestedServiceTier: "priority",
          actualServiceTier: "default",
          billingSourcePreference: "actual",
          resolvedFrom: "actual",
          effectivePriority: false,
        },
      ])
    ).toBe(false);
  });
});
