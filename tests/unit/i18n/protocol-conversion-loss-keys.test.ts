import { describe, expect, it } from "vitest";

import enDashboard from "../../../messages/en/dashboard.json";
import zhCNDashboard from "../../../messages/zh-CN/dashboard.json";

/**
 * 损失动作取值域镜像 Go 的 `convert.LossAction`（go/internal/convert/hub.go）。
 *
 * 钉住它的理由与 pricing-source-keys.test.ts 相同：界面用 `t(\`lossAction.${action}\`)`
 * 拼键，Go 侧新增一个动作而词表没跟上时，界面上会掉出键名而不是文案——这类缺口
 * typecheck 看不见（动态键），只能靠词表覆盖断言拦下。
 */
const LOSS_ACTIONS = ["dropped", "downgraded", "rewritten"] as const;

/**
 * 损失档位取值域镜像 Go 的 `convert.LossSeverity`，理由同 LOSS_ACTIONS：
 * 界面用 `t(`lossTier.${severity}`)` 拼键，Go 侧新增档位而词表没跟上时，界面上会掉出键名。
 */
const LOSS_SEVERITIES = ["rewrite", "degrade", "info"] as const;

/**
 * 损失方向取值域：历史条目无 direction（请求侧），响应侧由后端显式写入。
 * 界面用 `t(`lossDirection.${direction}`)` 拼键，同样需要词表覆盖。
 */
const LOSS_DIRECTIONS = ["request", "response"] as const;

/**
 * 档位提示徽章的键域：改写档为 0 时它说明该行为什么命中「有转换损失」筛选。
 * 只可能报降级/信息两档（画它的前提就是改写档为 0），方向线索三取一。
 */
const TIER_ONLY = ["degrade", "info"] as const;
const DIRECTION_SHORT = ["request", "response", "both"] as const;

const dashboards = {
  en: enDashboard,
  "zh-CN": zhCNDashboard,
};

describe("dashboard protocol conversion loss translations", () => {
  for (const [locale, dashboard] of Object.entries(dashboards)) {
    const conversion = dashboard.logs.protocolConversion;

    it(`${locale} covers every loss action`, () => {
      expect(Object.keys(conversion.lossAction).sort(), `${locale} loss action keys`).toEqual(
        [...LOSS_ACTIONS].sort()
      );
      for (const action of LOSS_ACTIONS) {
        expect(conversion.lossAction[action].trim(), `${locale} ${action}`).not.toBe("");
      }
    });

    it(`${locale} covers every loss severity`, () => {
      expect(Object.keys(conversion.lossTier).sort(), `${locale} loss tier keys`).toEqual(
        [...LOSS_SEVERITIES].sort()
      );
      for (const severity of LOSS_SEVERITIES) {
        expect(conversion.lossTier[severity].trim(), `${locale} ${severity}`).not.toBe("");
      }
    });

    it(`${locale} covers every loss direction`, () => {
      expect(Object.keys(conversion.lossDirection).sort(), `${locale} loss direction keys`).toEqual(
        [...LOSS_DIRECTIONS].sort()
      );
      for (const direction of LOSS_DIRECTIONS) {
        expect(conversion.lossDirection[direction].trim(), `${locale} ${direction}`).not.toBe("");
      }
    });

    it(`${locale} keeps the loss badge count placeholder`, () => {
      // 徽章文案必须保留 {count}：丢了占位符就只剩一句「内容改写 项」，看不出改了多少。
      expect(conversion.lossBadge).toContain("{count}");
      expect(conversion.lossTooltip.trim()).not.toBe("");
      expect(conversion.lossTotalLabel.trim()).not.toBe("");
    });

    it(`${locale} covers the tier-only hint keys`, () => {
      // 筛「有转换损失」时的档位提示：档位与方向都是动态拼键，缺一个就掉出键名。
      expect(Object.keys(conversion.lossTierOnly).sort(), `${locale} tier-only keys`).toEqual(
        [...TIER_ONLY].sort()
      );
      for (const tier of TIER_ONLY) {
        expect(conversion.lossTierOnly[tier].trim(), `${locale} ${tier}`).not.toBe("");
      }
      expect(
        Object.keys(conversion.lossDirectionShort).sort(),
        `${locale} direction-short keys`
      ).toEqual([...DIRECTION_SHORT].sort());
      for (const direction of DIRECTION_SHORT) {
        expect(conversion.lossDirectionShort[direction].trim(), `${locale} ${direction}`).not.toBe(
          ""
        );
      }
      expect(conversion.lossTierOnlyTooltip.trim(), `${locale} tier-only tooltip`).not.toBe("");
    });
  }
});
