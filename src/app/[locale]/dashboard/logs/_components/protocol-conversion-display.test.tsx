import type { ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, test, vi } from "vitest";
import type { SpecialSetting } from "@/types/special-settings";
import { ProtocolConversionDisplay } from "./protocol-conversion-display";

vi.mock("next-intl", () => ({
  useTranslations: () => (key: string) => key,
}));

vi.mock("@/components/ui/tooltip", () => ({
  TooltipProvider: ({ children }: { children?: ReactNode }) => <div>{children}</div>,
  Tooltip: ({ children }: { children?: ReactNode }) => <div>{children}</div>,
  TooltipTrigger: ({ children }: { children?: ReactNode }) => <div>{children}</div>,
  TooltipContent: ({ children }: { children?: ReactNode }) => <div>{children}</div>,
}));

describe("ProtocolConversionDisplay", () => {
  test("无记录时留空（原生直通请求不显示任何标记）", () => {
    const html = renderToStaticMarkup(<ProtocolConversionDisplay specialSettings={null} />);

    expect(html).toBe("");
    expect(html).not.toContain('data-slot="protocol-conversion"');
  });

  test("有其它审计但无协议转换记录时不渲染", () => {
    const html = renderToStaticMarkup(
      <ProtocolConversionDisplay
        specialSettings={[
          { type: "codex_reasoning_effort", scope: "request", hit: true, effort: "high" },
        ]}
      />
    );

    expect(html).toBe("");
  });

  test("有协议转换记录时显示徽章并给出实际协议对", () => {
    const html = renderToStaticMarkup(
      <ProtocolConversionDisplay
        specialSettings={[
          {
            type: "protocol_conversion",
            scope: "request",
            hit: true,
            clientProtocol: "openai-responses",
            targetProtocol: "openai-chat",
          },
        ]}
      />
    );

    expect(html).toContain('data-slot="protocol-conversion"');
    expect(html).toContain(">badge<");
    expect(html).toContain(">tooltip<");
    expect(html).toContain("openai-responses");
    expect(html).toContain("openai-chat");
    expect(html).toContain("lucide-arrow-right");
    expect(html).toContain("relative z-20");
  });

  test("协议名为空白的脏记录不渲染", () => {
    const html = renderToStaticMarkup(
      <ProtocolConversionDisplay
        specialSettings={[
          {
            type: "protocol_conversion",
            scope: "request",
            hit: true,
            clientProtocol: "  ",
            targetProtocol: "openai-chat",
          },
        ]}
      />
    );

    expect(html).toBe("");
  });
});

describe("ProtocolConversionDisplay 失败态", () => {
  test("转换失败必须画失败徽章而不是留空（否则与「没转换」无法区分）", () => {
    const html = renderToStaticMarkup(
      <ProtocolConversionDisplay
        specialSettings={[
          {
            type: "protocol_conversion_failed",
            scope: "request",
            hit: true,
            clientProtocol: "anthropic-messages",
            targetProtocol: "openai-chat",
            phase: "body_conversion",
            reason: "forward: 请求正文不是合法 JSON 对象: unexpected end of JSON input",
            fallback: true,
          },
        ]}
      />
    );

    expect(html).not.toBe("");
    expect(html).toContain('data-slot="protocol-conversion-failed"');
    expect(html).toContain(">failedBadge<");
    // 协议对、阶段、原因三者都要在 tooltip 里，缺一项就定位不到问题。
    expect(html).toContain("anthropic-messages");
    expect(html).toContain("openai-chat");
    expect(html).toContain(">phase.body_conversion<");
    expect(html).toContain("unexpected end of JSON input");
    expect(html).toContain(">fallbackNotice<");
    // 失败与成功是互斥状态：不得同时画成功徽章。
    expect(html).not.toContain('data-slot="protocol-conversion"');
  });

  test("未知阶段按「未记录」展示，不编造阶段名", () => {
    // 故意用库里可能出现的未知值：读取侧必须屏蔽它（转成 null），而 TS 字面量类型会拒绝，
    // 故这里显式双重断言——本用例恰恰要验证「类型系统外的脏数据」被顶住。
    const dirty = {
      type: "protocol_conversion_failed",
      scope: "request",
      hit: true,
      clientProtocol: "anthropic-messages",
      targetProtocol: null,
      phase: "something_new",
      reason: null,
      fallback: true,
    } as unknown as SpecialSetting;
    const html = renderToStaticMarkup(<ProtocolConversionDisplay specialSettings={[dirty]} />);

    expect(html).toContain('data-slot="protocol-conversion-failed"');
    expect(html).toContain(">phase.unknown<");
    expect(html).toContain(">reasonUnknown<");
    // 目标协议缺失时不画半截协议对。
    expect(html).not.toContain("lucide-arrow-right");
  });

  test("两个都缺失时按未转换处理（陈旧数据的保守取值）", () => {
    const html = renderToStaticMarkup(<ProtocolConversionDisplay specialSettings={[]} />);
    expect(html).toBe("");
  });
});

describe("ProtocolConversionDisplay 损失态", () => {
  // 分组里必须至少有一条**改写档**（tool_call.id.rewritten）：只有降级/信息档时列表不画徽章，
  // tooltip 也就不存在。
  // 为何不用 image：image/rewritten 自 2026-09-22 起是信息档（data URL → base64 的表示归一，
  // 送达内容不变），拿它当改写档代表会让本用例失去对象。
  const lossEntry: SpecialSetting = {
    type: "protocol_conversion_loss",
    scope: "request",
    hit: true,
    clientProtocol: "openai-responses",
    targetProtocol: "openai-chat",
    total: 3,
    groups: [
      { capability: "tool_call.id.rewritten", action: "rewritten", count: 1 },
      { capability: "cache_control", action: "dropped", count: 2 },
    ],
  };

  test("有损失时与「已转换」徽章并存（两者都是事实，不得互相替代）", () => {
    const html = renderToStaticMarkup(
      <ProtocolConversionDisplay
        specialSettings={[
          {
            type: "protocol_conversion",
            scope: "request",
            hit: true,
            clientProtocol: "openai-responses",
            targetProtocol: "openai-chat",
          },
          lossEntry,
        ]}
      />
    );

    expect(html).toContain('data-slot="protocol-conversion"');
    expect(html).toContain('data-slot="protocol-conversion-loss"');
    expect(html).toContain(">lossBadge<");
    // 总数与逐组明细都要出现：只给总数定位不到丢的是哪类能力。
    expect(html).toContain("lossTotalLabel");
    expect(html).toContain("cache_control");
    expect(html).toContain("lossAction.dropped");
    expect(html).toContain("tool_call.id.rewritten");
    expect(html).toContain("lossAction.rewritten");
    expect(html).toContain("openai-responses");
    expect(html).toContain("openai-chat");
  });

  test("只有损失条目时也能单独渲染（不依赖成功徽章在场）", () => {
    const html = renderToStaticMarkup(<ProtocolConversionDisplay specialSettings={[lossEntry]} />);

    expect(html).toContain('data-slot="protocol-conversion-loss"');
    expect(html).not.toContain('data-slot="protocol-conversion"');
  });

  test("未知损失动作原样展示，不把整组丢出明细（少报比难看严重）", () => {
    // 能力取改写档（image）：整条只有未知动作的组时，列表上也看得见，才验得到「没被剔除」。
    const dirty = {
      type: "protocol_conversion_loss",
      scope: "request",
      hit: true,
      clientProtocol: "anthropic-messages",
      targetProtocol: "openai-chat",
      total: 1,
      groups: [{ capability: "image", action: "something_new", count: 1 }],
    } as unknown as SpecialSetting;
    const html = renderToStaticMarkup(<ProtocolConversionDisplay specialSettings={[dirty]} />);

    expect(html).toContain('data-slot="protocol-conversion-loss"');
    expect(html).toContain("something_new");
  });

  test("总数与明细皆无的脏记录不画「内容改写 0 项」噪声徽章", () => {
    const dirty = {
      type: "protocol_conversion_loss",
      scope: "request",
      hit: true,
      clientProtocol: "openai-responses",
      targetProtocol: "openai-chat",
      total: 0,
      groups: [],
    } as unknown as SpecialSetting;
    const html = renderToStaticMarkup(<ProtocolConversionDisplay specialSettings={[dirty]} />);

    expect(html).toBe("");
  });

  test("损失与失败同存时以失败为准（与后端互斥约定一致）", () => {
    const html = renderToStaticMarkup(
      <ProtocolConversionDisplay
        specialSettings={[
          {
            type: "protocol_conversion_failed",
            scope: "request",
            hit: true,
            clientProtocol: "anthropic-messages",
            targetProtocol: "openai-chat",
            phase: "body_conversion",
            reason: "unexpected end of JSON input",
            fallback: true,
          },
          lossEntry,
        ]}
      />
    );

    expect(html).toContain('data-slot="protocol-conversion-failed"');
    expect(html).not.toContain('data-slot="protocol-conversion-loss"');
  });
});

describe("ProtocolConversionDisplay 筛「有转换损失」时的档位提示", () => {
  // 列表的损失徽章只数改写档，而 conversionFilter=loss 按**审计条目**命中：
  // 改写档为 0 的行照样在结果里，若什么都不补，用户看不到它们为什么命中。
  const converted: SpecialSetting = {
    type: "protocol_conversion",
    scope: "request",
    hit: true,
    clientProtocol: "anthropic-messages",
    targetProtocol: "openai-chat",
  };

  /** cache_control/dropped 归降级档（缓存断点被丢），改写档为 0。 */
  const degradeOnly: SpecialSetting = {
    type: "protocol_conversion_loss",
    scope: "request",
    hit: true,
    clientProtocol: "anthropic-messages",
    targetProtocol: "openai-chat",
    total: 2,
    groups: [{ capability: "cache_control", action: "dropped", count: 2 }],
  };

  /** store/dropped 归信息档（恒 +1 开关被丢），改写档同样为 0。 */
  const infoOnly: SpecialSetting = {
    type: "protocol_conversion_loss",
    scope: "request",
    hit: true,
    clientProtocol: "openai-responses",
    targetProtocol: "openai-chat",
    total: 1,
    groups: [{ capability: "store", action: "dropped", count: 1 }],
  };

  function renderLoss(settings: SpecialSetting[], filter?: "failed" | "loss"): string {
    return renderToStaticMarkup(
      <ProtocolConversionDisplay specialSettings={settings} conversionFilter={filter} />
    );
  }

  test("筛选未开时默认列表一字不加（仍只有已转换徽章）", () => {
    const html = renderLoss([converted, degradeOnly]);

    expect(html).toContain('data-slot="protocol-conversion"');
    expect(html).not.toContain('data-slot="protocol-conversion-tier-only"');
    // 不额外套纵向容器：默认列表的 DOM 与改动前一致。
    expect(html).not.toContain("flex-col");
  });

  test("筛「仅转换失败」时也不加档位提示（它只解释有损失筛选的命中）", () => {
    const html = renderLoss([converted, degradeOnly], "failed");

    expect(html).not.toContain('data-slot="protocol-conversion-tier-only"');
  });

  test("筛「有转换损失」+ 只降级：已转换徽章下补「仅降级」并给出方向与逐组明细", () => {
    const html = renderLoss([converted, degradeOnly], "loss");

    expect(html).toContain('data-slot="protocol-conversion"');
    expect(html).toContain('data-slot="protocol-conversion-tier-only"');
    expect(html).toContain("lossTierOnly.degrade");
    expect(html).toContain("lossDirectionShort.request");
    // 复用损失明细：按档位与逐组列示，不另写一套概括。
    expect(html).toContain("lossTotalLabel");
    expect(html).toContain("lossTier.degrade");
    expect(html).toContain("cache_control");
    expect(html).toContain("lossAction.dropped");
    // 不画「内容改写 0 项」这类计数徽章：命中原因是档位，不是数量。
    expect(html).not.toContain('data-slot="protocol-conversion-loss"');
    expect(html).not.toContain("lossBadge");
  });

  test("筛「有转换损失」+ 全信息档：报「仅信息」而不是「仅降级」", () => {
    const html = renderLoss([converted, infoOnly], "loss");

    expect(html).toContain("lossTierOnly.info");
    expect(html).not.toContain("lossTierOnly.degrade");
    expect(html).toContain("store");
    expect(html).toContain("lossTier.info");
  });

  test("降级与信息档同在时只报降级（有降级即降级）", () => {
    const mixed: SpecialSetting = {
      type: "protocol_conversion_loss",
      scope: "request",
      hit: true,
      clientProtocol: "anthropic-messages",
      targetProtocol: "openai-chat",
      total: 3,
      groups: [
        { capability: "cache_control", action: "dropped", count: 2 },
        { capability: "store", action: "dropped", count: 1 },
      ],
    };
    const html = renderLoss([converted, mixed], "loss");

    expect(html).toContain("lossTierOnly.degrade");
    expect(html).not.toContain("lossTierOnly.info");
    // 信息档的账仍在明细里，不因徽章取了降级而消失。
    expect(html).toContain("store");
  });

  test("两个方向都带该档时方向线索为「双向」，明细按请求/响应分列", () => {
    const responseDegrade: SpecialSetting = {
      ...degradeOnly,
      direction: "response",
      clientProtocol: "openai-chat",
      targetProtocol: "anthropic-messages",
    };
    const html = renderLoss([converted, degradeOnly, responseDegrade], "loss");

    expect(html).toContain("lossDirectionShort.both");
    expect(html).toContain("lossDirection.request");
    expect(html).toContain("lossDirection.response");
  });

  test("只有响应侧带该档时方向线索为「响应」", () => {
    const responseInfo: SpecialSetting = { ...infoOnly, direction: "response" };
    const html = renderLoss([converted, responseInfo], "loss");

    expect(html).toContain("lossDirectionShort.response");
    expect(html).not.toContain("lossDirectionShort.request");
    expect(html).not.toContain("lossDirectionShort.both");
  });

  test("改写档大于 0 时仍只画原改写徽章（既有优先级不被筛选开关改写）", () => {
    const withRewrite: SpecialSetting = {
      ...degradeOnly,
      rewriteTotal: 1,
      groups: [
        { capability: "tool_call.id.rewritten", action: "rewritten", count: 1 },
        { capability: "cache_control", action: "dropped", count: 2 },
      ],
    };
    const html = renderLoss([converted, withRewrite], "loss");

    expect(html).toContain('data-slot="protocol-conversion-loss"');
    expect(html).not.toContain('data-slot="protocol-conversion-tier-only"');
  });

  test("转换失败仍以失败为准（不叠加档位提示）", () => {
    const failure: SpecialSetting = {
      type: "protocol_conversion_failed",
      scope: "request",
      hit: true,
      clientProtocol: "anthropic-messages",
      targetProtocol: "openai-chat",
      phase: "body_conversion",
      reason: "unexpected end of JSON input",
      fallback: true,
    };
    const html = renderLoss([failure, degradeOnly], "loss");

    expect(html).toContain('data-slot="protocol-conversion-failed"');
    expect(html).not.toContain('data-slot="protocol-conversion-tier-only"');
  });

  test("档位提示排在已转换徽章之下，且徽章等宽 10px 不换行、内边距不挤压文案", () => {
    const html = renderLoss([converted, degradeOnly], "loss");
    const container = document.createElement("div");
    container.innerHTML = html;

    const hint = container.querySelector('[data-slot="protocol-conversion-tier-only"]');
    if (!(hint instanceof HTMLSpanElement)) {
      throw new Error("档位提示徽章未渲染");
    }
    // 已转换徽章必须在场且在前：徽章讲「转换过」，提示讲「为什么算有损失」，位置不得颠倒。
    const success = container.querySelector('[data-slot="protocol-conversion"]');
    expect(success).not.toBeNull();
    expect(
      (success as Element).compareDocumentPosition(hint) & Node.DOCUMENT_POSITION_FOLLOWING
    ).toBeTruthy();

    // 两枚徽章的容器是纵向 flex：横排会溢出到隔壁列。
    let wrapper: Element | null = hint.parentElement;
    while (wrapper && !wrapper.className.includes("flex-col")) {
      wrapper = wrapper.parentElement;
    }
    expect(wrapper?.className).toContain("items-start");

    const badge = hint.querySelector('[data-slot="badge"]');
    if (!(badge instanceof HTMLSpanElement)) {
      throw new Error("档位提示徽章样式未渲染");
    }
    // 紧凑 + 不换行 + 虚线低干扰：宽度不得超过同列的损失徽章。
    expect(badge.className).toContain("whitespace-nowrap");
    expect(badge.className).toContain("text-[10px]");
    expect(badge.className).toContain("font-mono");
    expect(badge.className).toContain("border-dashed");
    expect(badge.className).toContain("gap-0");
    // 英文最长组合 Degraded·both 为 13 个等宽字符：96px 列宽去掉 px-1.5 后仅剩 84px，
    // 去掉徽章内边距避免内容被 overflow-hidden 截断或溢出到 Tokens 列。
    expect(badge.className).toContain("px-0");
  });
});
