/**
 * 本文件专测「转换损失说明」的**文案语义**。
 *
 * 既有的 protocol-conversion-display.test.tsx 把 useTranslations mock 成键名（断言的是 `lossTooltip`
 * 这个键本身），因此验不到真实文案——文案里写「上游收到的东西变少了」也能长期全绿，而 `rewritten`
 * 覆盖 ID 规范化、data URL 重编码等**非删减**转换，运维照这行字会把纯改写误判成内容丢失。
 *
 * 故这里引真词表渲染，把「该说明不得声称内容变少、必须表述为与客户端请求存在差异」钉成断言，
 * 中英各一条。动作语义（丢弃/降级/改写）由逐组明细承担，故一并断言明细仍在场——否则把 tooltip
 * 改中性就等于把信息改没了。
 *
 * 能力取改写档（image）：降级/信息档的条目在列表上不画徽章，tooltip 根本不渲染，也就无从断言其措辞。
 */
import type { ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, test, vi } from "vitest";
import enDashboard from "@messages/en/dashboard.json";
import zhCNDashboard from "@messages/zh-CN/dashboard.json";
import type { SpecialSetting } from "@/types/special-settings";
import { ProtocolConversionDisplay } from "./protocol-conversion-display";

// vi.mock 的工厂会被提升到文件顶部，故真词表放在 vi.hoisted 的状态里，由每个用例切换。
const i18nState = vi.hoisted(() => ({ table: null as unknown }));

function lookup(root: unknown, path: string): unknown {
  return path.split(".").reduce<unknown>((node, part) => {
    if (typeof node !== "object" || node === null) {
      return undefined;
    }
    return (node as Record<string, unknown>)[part];
  }, root);
}

vi.mock("next-intl", () => ({
  useTranslations:
    (namespace: string) =>
    (key: string, params?: Record<string, unknown>): string => {
      const value = lookup(lookup(i18nState.table, namespace), key);
      if (typeof value !== "string") {
        return key;
      }
      return params
        ? value.replace(/\{(\w+)\}/g, (_match, name: string) => String(params[name]))
        : value;
    },
}));

// tooltip 内容经 mock 直接进静态标记（真 Radix tooltip 只在悬停时入 portal，静态渲染取不到）。
vi.mock("@/components/ui/tooltip", () => ({
  TooltipProvider: ({ children }: { children?: ReactNode }) => <div>{children}</div>,
  Tooltip: ({ children }: { children?: ReactNode }) => <div>{children}</div>,
  TooltipTrigger: ({ children }: { children?: ReactNode }) => <div>{children}</div>,
  TooltipContent: ({ children }: { children?: ReactNode }) => <div>{children}</div>,
}));

/** 只声明本用例真正读取的路径：两语词表的键集并不完全对齐（zh-CN 少若干键），用整体形状会误报。 */
interface LossWordingTable {
  logs: {
    protocolConversion: {
      lossTooltip: string;
      lossBadge: string;
      lossAction: { rewritten: string };
      lossTierOnly: { degrade: string; info: string };
      lossTierOnlyTooltip: string;
      lossDirectionShort: { request: string; response: string; both: string };
    };
  };
}

/** 每条：[locale, 真词表, 不得出现的「内容变少」类表述, 必须出现的「与客户端请求不一致」类表述]。 */
const locales: Array<[string, LossWordingTable, RegExp, RegExp]> = [
  ["zh-CN", zhCNDashboard, /变少|减少|更少|丢失/, /差异|不一致/],
  ["en", enDashboard, /\bless\b|\blost\b|\bloss\b|\breduc/i, /differ|mismatch/i],
];

/** 只含 `rewritten` 的损失条目：rewritten 是**非删减**转换，说明里不得暗示内容变少。
 *
 * 为何用 tool_call.id.rewritten 而不用 image：image/rewritten 自 2026-09-22 起是信息档
 * （data URL → base64 的表示归一，送达内容不变），仅含它的条目**不再画徽章**、也就没有 tooltip，
 * 拿它当夹具会让本用例失去对象；而 rewritten 这个动作本身仍是改写档（本例能力未列入档位表）。
 */
const rewrittenOnly: SpecialSetting = {
  type: "protocol_conversion_loss",
  scope: "request",
  hit: true,
  clientProtocol: "openai-responses",
  targetProtocol: "openai-chat",
  total: 1,
  groups: [{ capability: "tool_call.id.rewritten", action: "rewritten", count: 1 }],
};

describe("转换损失说明对 rewritten 的概括", () => {
  for (const [locale, table, forbidden, neutral] of locales) {
    test(`${locale}：仅 rewritten 时说明不得声称上游收到的内容变少`, () => {
      // 词表文件本身即 dashboard 命名空间，而组件取的是 "dashboard.logs.protocolConversion"，
      // 故这里按 next-intl 提供方那样再包一层。
      i18nState.table = { dashboard: table };

      const html = renderToStaticMarkup(
        <ProtocolConversionDisplay specialSettings={[rewrittenOnly]} />
      );
      const tooltip = table.logs.protocolConversion.lossTooltip;

      // 先把真文案钉进渲染结果：接线或本文件的 mock 断了，下面的语义断言就没有意义。
      expect(html).toContain(tooltip);
      // 禁止性判据在前：它是本用例的锚（改回「内容变少」的措辞必须先红在这里），
      // 正向判据只防止把 tooltip 改成不含差异语义的空话。
      expect(tooltip).not.toMatch(forbidden);
      expect(tooltip).toMatch(neutral);
      // 中性化 tooltip 不等于抹掉信息：动作语义仍须在逐组明细里出现。
      expect(html).toContain(table.logs.protocolConversion.lossAction.rewritten);
      expect(html).toContain("tool_call.id.rewritten");
    });
  }
});

/**
 * 筛「有转换损失」时的档位提示：该筛选按**审计条目**命中，改写档为 0 的行也在结果里。
 *
 * 这枚提示只说「哪一档、哪个方向」，不是第二个数字徽章：回填一个「内容改写 0 项」
 * 跟用户看到的东西对不上（列表本就不数降级/信息档），也容易把命中原因误导成「没损失」。
 * 同理它不得顺势断言请求成功——同一行可能是 500，转换有损与请求成败本就是两件事。
 */
describe("档位提示徽章的措辞", () => {
  const converted: SpecialSetting = {
    type: "protocol_conversion",
    scope: "request",
    hit: true,
    clientProtocol: "openai-responses",
    targetProtocol: "openai-chat",
  };

  /** cache_control/dropped：降级档（缓存断点被丢），改写档为 0。 */
  const requestDegrade: SpecialSetting = {
    type: "protocol_conversion_loss",
    scope: "request",
    hit: true,
    clientProtocol: "openai-responses",
    targetProtocol: "openai-chat",
    total: 2,
    groups: [{ capability: "cache_control", action: "dropped", count: 2 }],
  };

  /** store/dropped：信息档（恒 +1 开关被丢），改写档同样为 0。 */
  const requestInfo: SpecialSetting = {
    type: "protocol_conversion_loss",
    scope: "request",
    hit: true,
    clientProtocol: "openai-responses",
    targetProtocol: "openai-chat",
    total: 1,
    groups: [{ capability: "store", action: "dropped", count: 1 }],
  };

  const responseDegrade: SpecialSetting = {
    ...requestDegrade,
    direction: "response",
    clientProtocol: "openai-chat",
    targetProtocol: "openai-responses",
  };

  function renderHint(...settings: SpecialSetting[]): {
    html: string;
    hintText: string;
    paragraphs: Array<string | null>;
  } {
    const html = renderToStaticMarkup(
      <ProtocolConversionDisplay specialSettings={settings} conversionFilter="loss" />
    );
    const container = document.createElement("div");
    container.innerHTML = html;
    const hint = container.querySelector('[data-slot="protocol-conversion-tier-only"]');

    return {
      html,
      hintText: hint?.textContent ?? "",
      paragraphs: [...container.querySelectorAll("p")].map((node) => node.textContent),
    };
  }

  for (const [locale, table] of locales) {
    test(`${locale}：只降级时给「仅降级」+ 双向线索，不报改写 0 项`, () => {
      i18nState.table = { dashboard: table };
      const copy = table.logs.protocolConversion;
      // 先把真文案钉进渲染结果：接线或本文件的 mock 断了，下面的语义断言就没有意义。
      const { html, hintText } = renderHint(converted, requestDegrade, responseDegrade);

      expect(html).toContain(copy.lossTierOnly.degrade);
      expect(hintText).toContain(`${copy.lossTierOnly.degrade}·${copy.lossDirectionShort.both}`);
      // 命中原因不能回填一个计数：否则就会写出「内容改写 0 项」这类与列表口径打架的噪声。
      expect(html).not.toContain(copy.lossBadge.replace("{count}", "0"));
      expect(hintText).not.toMatch(/\d/);
    });

    test(`${locale}：全信息档时报「仅信息」，且说明不称请求成功`, () => {
      i18nState.table = { dashboard: table };
      const copy = table.logs.protocolConversion;
      const { hintText, paragraphs } = renderHint(converted, requestInfo);

      expect(hintText).toContain(`${copy.lossTierOnly.info}·${copy.lossDirectionShort.request}`);
      expect(hintText).not.toContain(copy.lossTierOnly.degrade);
      // 真文案在场（而非掉出键名）：方向分组与档位明细仍由既有 tooltip 承担。
      expect(paragraphs).toContain(copy.lossTierOnlyTooltip);
      // 不得顺势断言请求成败：同一行可能是 500，转换有损与请求成败是两件事。
      expect(copy.lossTierOnlyTooltip).not.toMatch(/成功|完成|succe|complet/i);
      expect(hintText).not.toMatch(/成功|完成|succe|complet/i);
    });
  }
});
