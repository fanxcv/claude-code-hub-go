import { describe, expect, test } from "vitest";
import { toKeyDialogUser } from "@/app/[locale]/dashboard/_components/user/add-key-dialog";
import type { UserDisplay } from "@/types/user";

/**
 * 建 key 表单的「继承用户限额」提示读的是这份上下文。两个入口（自助建 key、管理员给某人建 key）
 * 共用同一份映射，字段漏传就会让提示静默消失，故在此钉住六个限额字段的透传与空值归一。
 */
describe("toKeyDialogUser", () => {
  test("六个限额字段与分组原样透传", () => {
    expect(
      toKeyDialogUser({
        id: 7,
        providerGroup: "vip",
        limit5hUsd: 1.5,
        limitWeeklyUsd: 10,
        limitMonthlyUsd: 20,
        limitTotalUsd: 30,
        limitConcurrentSessions: 4,
      } as UserDisplay)
    ).toEqual({
      id: 7,
      providerGroup: "vip",
      limit5hUsd: 1.5,
      limitWeeklyUsd: 10,
      limitMonthlyUsd: 20,
      limitTotalUsd: 30,
      limitConcurrentSessions: 4,
    });
  });

  test("空分组归为 null、空限额归为 undefined（表单按「未设置」处理）", () => {
    expect(
      toKeyDialogUser({ id: 8, providerGroup: null, limit5hUsd: null } as unknown as UserDisplay)
    ).toEqual({
      id: 8,
      providerGroup: null,
      limit5hUsd: undefined,
      limitWeeklyUsd: undefined,
      limitMonthlyUsd: undefined,
      limitTotalUsd: undefined,
      limitConcurrentSessions: undefined,
    });
  });
});
