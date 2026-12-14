import { describe, expect, test } from "vitest";
import { getTranslation } from "@/app/[locale]/dashboard/_components/user/forms/get-translation";

/**
 * 表单组件吃的是父级透传的词表对象，取不到就必须回落——统一后的查找逻辑只此一处，
 * 这里钉住它的取值语义（含 quick-expire-picker 那种无点号的扁平键）。
 */
describe("getTranslation", () => {
  const translations = {
    title: "Danger Zone",
    empty: "   ",
    count: 3,
    limit5h: { mode: { fixed: "Fixed window", rolling: "Rolling window" } },
  };

  test("按点路径取到嵌套词条", () => {
    expect(getTranslation(translations, "limit5h.mode.rolling", "fallback")).toBe("Rolling window");
  });

  test("无点号的扁平键同样可取", () => {
    expect(getTranslation(translations, "title", "fallback")).toBe("Danger Zone");
  });

  test("缺失、空白串、非字符串一律回落", () => {
    expect(getTranslation(translations, "limit5h.mode.none", "fallback")).toBe("fallback");
    expect(getTranslation(translations, "empty", "fallback")).toBe("fallback");
    expect(getTranslation(translations, "count", "fallback")).toBe("fallback");
    expect(getTranslation(translations, "limit5h.mode", "fallback")).toBe("fallback");
  });

  test("路径穿到非对象节点时不抛错", () => {
    expect(getTranslation(translations, "title.nested", "fallback")).toBe("fallback");
  });
});
