/**
 * 专测损失条目的**方向**读取：同一请求可能两条（请求侧 / 响应侧）。
 *
 * 历史条目没有 `direction`，一律归请求侧；响应侧由后端显式写 `direction: "response"`。
 * 读取侧不得只取第一条——否则响应侧的损失会在界面上完全消失，而它同样是「转换改了东西」的事实。
 */
import { describe, expect, test } from "vitest";
import type {
  ProtocolConversionLossSpecialSetting,
  SpecialSetting,
} from "@/types/special-settings";
import { getProtocolConversionLoss } from "@/lib/utils/protocol-conversion";

function loss(
  overrides: Partial<ProtocolConversionLossSpecialSetting> = {}
): ProtocolConversionLossSpecialSetting {
  return {
    type: "protocol_conversion_loss",
    scope: "request",
    hit: true,
    total: 1,
    groups: [{ capability: "top_k", action: "dropped", count: 1 }],
    ...overrides,
  };
}

describe("协议转换损失的方向读取", () => {
  test("历史条目没有 direction 时归请求侧", () => {
    const info = getProtocolConversionLoss([
      loss({ clientProtocol: "openai-responses", targetProtocol: "openai-chat" }),
    ]);

    expect(info?.directions).toHaveLength(1);
    expect(info?.directions[0]?.direction).toBe("request");
    expect(info?.directions[0]?.clientProtocol).toBe("openai-responses");
    expect(info?.directions[0]?.targetProtocol).toBe("openai-chat");
    expect(info?.rewriteTotal).toBe(1);
  });

  test("只有响应侧损失时单独展示（新契约）", () => {
    const info = getProtocolConversionLoss([
      loss({
        direction: "response",
        clientProtocol: "openai-chat",
        targetProtocol: "openai-responses",
      }),
    ]);

    expect(info?.directions.map((direction) => direction.direction)).toEqual(["response"]);
    expect(info?.directions[0]?.targetProtocol).toBe("openai-responses");
  });

  test("同一行请求侧 + 响应侧两条都保留，徽章口径为两方向改写档合计", () => {
    const info = getProtocolConversionLoss([
      loss({
        total: 3,
        groups: [
          { capability: "top_k", action: "dropped", count: 2 },
          { capability: "thinking.block", action: "downgraded", count: 1 },
        ],
      }),
      loss({
        direction: "response",
        total: 4,
        groups: [{ capability: "tool_call.id.rewritten", action: "rewritten", count: 4 }],
      }),
    ]);

    expect(info?.directions.map((direction) => direction.direction)).toEqual([
      "request",
      "response",
    ]);
    // 只取第一条会得到 2；两方向合计才是列表徽章该画的数。
    expect(info?.rewriteTotal).toBe(6);
    expect(info?.total).toBe(7);
    expect(info?.directions[0]?.rewriteTotal).toBe(2);
    expect(info?.directions[0]?.degradeTotal).toBe(1);
    expect(info?.directions[1]?.rewriteTotal).toBe(4);
  });

  test("同方向多条按 (能力, 动作) 合并计数，不丢后一条", () => {
    const info = getProtocolConversionLoss([
      loss({ total: 2, groups: [{ capability: "top_k", action: "dropped", count: 2 }] }),
      loss({
        total: 4,
        groups: [
          { capability: "top_k", action: "dropped", count: 3 },
          { capability: "cache_control", action: "dropped", count: 1 },
        ],
      }),
    ]);

    expect(info?.directions).toHaveLength(1);
    const request = info?.directions[0];
    expect(request?.total).toBe(6);
    expect(request?.rewriteTotal).toBe(5);
    expect(request?.degradeTotal).toBe(1);
    expect(request?.groups).toEqual([
      { capability: "top_k", action: "dropped", count: 5, severity: "rewrite" },
      { capability: "cache_control", action: "dropped", count: 1, severity: "degrade" },
    ]);
  });

  test("同方向多条的三档合计各自相加（后端声明的合计优先于现算）", () => {
    const info = getProtocolConversionLoss([
      loss({
        total: 1,
        rewriteTotal: 1,
        groups: [{ capability: "cache_control", action: "dropped", count: 1, severity: "rewrite" }],
      }),
      loss({
        total: 2,
        rewriteTotal: 1,
        degradeTotal: 1,
        groups: [
          { capability: "thinking.block", action: "downgraded", count: 1, severity: "degrade" },
          { capability: "top_k", action: "dropped", count: 1, severity: "rewrite" },
        ],
      }),
    ]);

    const request = info?.directions[0];
    expect(request?.rewriteTotal).toBe(2);
    expect(request?.degradeTotal).toBe(1);
    expect(request?.infoTotal).toBe(0);
  });

  test("无效条目被跳过：空能力、非正计数、空记录都不建立方向", () => {
    const dirty = {
      type: "protocol_conversion_loss",
      scope: "request",
      hit: true,
      total: 0,
      groups: [
        { capability: "  ", action: "dropped", count: 1 },
        { capability: "cache_control", action: "dropped", count: 0 },
      ],
    } as unknown as SpecialSetting;

    expect(getProtocolConversionLoss([dirty])).toBeNull();
  });

  test("未知方向按请求侧处理（宁可多报，不可少报）", () => {
    const dirty = { ...loss(), direction: "sideways" } as unknown as SpecialSetting;

    expect(getProtocolConversionLoss([dirty])?.directions[0]?.direction).toBe("request");
  });
});
