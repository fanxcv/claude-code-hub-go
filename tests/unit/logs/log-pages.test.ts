import { describe, expect, test } from "vitest";
import {
  LOGS_PAGE_SIZE,
  mergeNewLogs,
  nextPageCursor,
  replaceFirstPage,
  type UsageLogsPages,
} from "@/app/[locale]/dashboard/logs/_utils/logs-refresh";
import type { UsageLogRow, UsageLogsBatchResult } from "@/types/usage-logs";

/** 服务端全量：id 300..1，时间随 id 单调（毫秒精度，300 行不会跨秒溢出）。 */
const ALL_IDS = Array.from({ length: 300 }, (_, index) => 300 - index);

function timeOf(id: number): string {
  return new Date(Date.UTC(2026, 0, 1) + id).toISOString();
}

interface RowOptions {
  createdAtRaw?: string;
  sessionId?: string | null;
  sourceSessionId?: string | null;
  sourceSessionIds?: string[];
  statusCode?: number | null;
}

function makeRow(id: number, options: RowOptions = {}): UsageLogRow {
  return {
    id,
    createdAt: new Date(timeOf(id)),
    sessionId: options.sessionId ?? null,
    sourceSessionId: options.sourceSessionId ?? null,
    sourceSessionIds: options.sourceSessionIds,
    statusCode: options.statusCode ?? 200,
    ...(options.createdAtRaw ? { createdAtRaw: options.createdAtRaw } : {}),
  } as unknown as UsageLogRow;
}

/** 服务端一页：末页也照常带尾行游标（这正是「末页空请求」的来源）。 */
function serverPage(
  ids: number[],
  options: {
    hasMore?: boolean;
    rows?: UsageLogRow[];
    sourceSessionIdsByIdentity?: Record<string, string[]>;
  } = {}
): UsageLogsBatchResult {
  const logs = options.rows ?? ids.map((id) => makeRow(id));
  const tail = logs[logs.length - 1];
  return {
    logs,
    nextCursor: tail ? { createdAt: timeOf(tail.id), id: tail.id } : null,
    hasMore: options.hasMore ?? ids.length > 0,
    sourceSessionIdsByIdentity: options.sourceSessionIdsByIdentity ?? {},
  };
}

function pagesOf(...groups: UsageLogsBatchResult[]): UsageLogsPages {
  return { pages: groups, pageParams: groups.map(() => undefined) };
}

function pageIds(page: UsageLogsBatchResult): number[] {
  return page.logs.map((log) => log.id);
}

function allIds(pages: UsageLogsPages): number[] {
  return pages.pages.flatMap(pageIds);
}

function duplicates(ids: number[]): number[] {
  const seen = new Set<number>();
  const repeated: number[] = [];
  for (const id of ids) {
    if (seen.has(id)) repeated.push(id);
    else seen.add(id);
  }
  return repeated;
}

/** 服务端语义：返回严格旧于游标的 `LOGS_PAGE_SIZE` 行（本夹具时间随 id 单调，等价于 id < 游标 id）。 */
function fetchServerPage(cursor: { id: number }): UsageLogsBatchResult {
  const remaining = ALL_IDS.filter((id) => id < cursor.id);
  return serverPage(remaining.slice(0, LOGS_PAGE_SIZE), {
    hasMore: remaining.length > LOGS_PAGE_SIZE,
  });
}

describe("LP01 首页溢出后仍能连续取回 300–1", () => {
  test("100 行 + 四批 50：裁剪后两次续取取到 1，无漏无重且末页不再发空请求", () => {
    // 首屏两页 = 100..51、50..1。
    let pages = pagesOf(serverPage(ALL_IDS.slice(200, 250)), serverPage(ALL_IDS.slice(250, 300)));

    // 四批增量各 50 行（150..101、200..151、250..201、300..251）。
    for (const start of [150, 100, 50, 0]) {
      const batch = serverPage(ALL_IDS.slice(start, start + 50));
      pages = mergeNewLogs(pages, { ...batch, nextCursor: null, hasMore: false }) as UsageLogsPages;
    }

    // 溢出后只剩一页连续的 200 行，游标重建为真实尾行 101；后页与 pageParams 一并丢弃。
    expect(pages.pages).toHaveLength(1);
    expect(pageIds(pages.pages[0])).toEqual(ALL_IDS.slice(0, 200));
    expect(pages.pages[0].nextCursor).toEqual({ createdAt: timeOf(101), id: 101 });
    expect(pages.pages[0].hasMore).toBe(true);
    expect(pages.pageParams).toHaveLength(1);

    let requests = 0;
    const collected = allIds(pages);
    for (;;) {
      const last = pages.pages[pages.pages.length - 1];
      const cursor = nextPageCursor(last);
      if (!cursor) break;
      requests += 1;
      const next = fetchServerPage(cursor);
      pages = { pages: [...pages.pages, next], pageParams: [...pages.pageParams, cursor] };
      collected.push(...pageIds(next));
    }

    // 截断后只需两次续取（100..51、50..1）；末页 hasMore=false 即便带游标也不再请求。
    expect(requests).toBe(2);
    expect(collected).toEqual(ALL_IDS);
    expect(duplicates(collected)).toEqual([]);
    expect(nextPageCursor(pages.pages[pages.pages.length - 1])).toBeUndefined();
  });
});

describe("LP02 同 ID 终态原位更新", () => {
  test("增量带回终态时就地换值，不新增、不移动、不动游标", () => {
    const first = serverPage([200, 199]);
    first.logs = [makeRow(200), makeRow(199, { statusCode: null })];
    const pages = pagesOf(first, serverPage([198]));

    const merged = mergeNewLogs(pages, {
      logs: [makeRow(199, { statusCode: 200 })],
      nextCursor: null,
      hasMore: false,
    }) as UsageLogsPages;

    expect(pageIds(merged.pages[0])).toEqual([200, 199]);
    expect(merged.pages[0].logs[1].statusCode).toBe(200);
    expect(merged.pages[0].nextCursor).toEqual(first.nextCursor);
    expect(merged.pageParams).toEqual(pages.pageParams);
  });

  test("首页重取同样原位换值（终态不改 id）", () => {
    const pages = pagesOf(serverPage([200, 199]));
    pages.pages[0].logs = [makeRow(200, { statusCode: null }), makeRow(199)];

    const refreshed = replaceFirstPage(pages, serverPage([200])) as UsageLogsPages;

    expect(pageIds(refreshed.pages[0])).toEqual([200, 199]);
    expect(refreshed.pages[0].logs[0].statusCode).toBe(200);
  });
});

describe("LP03 突发与时间乱序", () => {
  test("无交集突发：以服务端页重新起链，续取连续且无重复", () => {
    const pages = pagesOf(serverPage(ALL_IDS.slice(200, 250)), serverPage(ALL_IDS.slice(250, 300)));

    // 一次来了 50 行新记录（160..111），与已加载的 100..1 没有交集：中间 110..101 未知。
    const refreshed = replaceFirstPage(
      pages,
      serverPage(ALL_IDS.slice(140, 190))
    ) as UsageLogsPages;

    expect(refreshed.pages).toHaveLength(1);
    expect(pageIds(refreshed.pages[0])).toEqual(ALL_IDS.slice(140, 190));
    expect(refreshed.pageParams).toEqual([undefined]);

    let current = refreshed;
    const collected = allIds(current);
    for (;;) {
      const cursor = nextPageCursor(current.pages[current.pages.length - 1]);
      if (!cursor) break;
      const next = fetchServerPage(cursor);
      current = {
        pages: [...current.pages, next],
        pageParams: [...current.pageParams, cursor],
      };
      collected.push(...pageIds(next));
    }

    expect(collected).toEqual(ALL_IDS.filter((id) => id <= 160));
    expect(duplicates(collected)).toEqual([]);
  });

  test("归页按 (created_at, id)：同毫秒边界不按 id 大小判归属", () => {
    const first = serverPage([], {
      rows: [
        makeRow(50, { createdAtRaw: "2026-01-01T00:00:00.000500Z" }),
        makeRow(40, { createdAtRaw: "2026-01-01T00:00:00.000100Z" }),
      ],
    });
    const second = serverPage([], {
      rows: [makeRow(30, { createdAtRaw: "2026-01-01T00:00:00.000001Z" })],
    });
    const merged = mergeNewLogs(pagesOf(first, second), {
      logs: [
        makeRow(45, { createdAtRaw: "2026-01-01T00:00:00.000300Z" }),
        makeRow(35, { createdAtRaw: "2026-01-01T00:00:00.000200Z" }),
        makeRow(25, { createdAtRaw: "2026-01-01T00:00:00.000050Z" }),
      ],
      nextCursor: null,
      hasMore: false,
    }) as UsageLogsPages;

    // 45/35 比首页尾行（40）新 ⇒ 进首页，且按时间排在 40 前面（35 的 id 小于 40）。
    expect(pageIds(merged.pages[0])).toEqual([50, 45, 35, 40]);
    // 25 比首页尾行旧、比第二页尾行（30）新 ⇒ 归第二页（只按 id 会被丢弃）。
    expect(pageIds(merged.pages[1])).toEqual([25, 30]);
    expect(duplicates(allIds(merged))).toEqual([]);
  });
});

describe("LP06 缺时间尾行的上界", () => {
  test("尾行缺时间戳时首页有硬上限：既不裁剪拼断链，也不无限增长", () => {
    const nullTimeRows = (ids: number[]) =>
      ids.map((id) => ({ ...makeRow(id), createdAt: null }) as UsageLogRow);

    let pages = pagesOf(serverPage([], { rows: nullTimeRows(ALL_IDS.slice(0, 200)) }));
    const originalCursor = pages.pages[0].nextCursor;

    // 五轮各 50 行新记录：前四轮把首页推到硬上限（400），第五轮必须不再增长。
    for (let round = 0; round < 5; round += 1) {
      const incomingIds = Array.from({ length: 50 }, (_, index) => 401 + round * 50 + index);
      pages = mergeNewLogs(pages, {
        logs: nullTimeRows(incomingIds),
        nextCursor: null,
        hasMore: false,
      }) as UsageLogsPages;
    }

    expect(pages.pages).toHaveLength(1);
    expect(pages.pages[0].logs).toHaveLength(400);
    // 缺时间尾行重建不出游标，就不许伪造一个：原游标与后页保持不动。
    expect(pages.pages[0].nextCursor).toEqual(originalCursor);
    expect(pages.pageParams).toHaveLength(1);
  });
});

describe("LP04 身份映射上界", () => {
  test("逐页只保留现存 sessionId 的映射，新值优先", () => {
    const first = serverPage([], {
      rows: [makeRow(100, { sessionId: "s100" }), makeRow(99, { sessionId: "s99" })],
      sourceSessionIdsByIdentity: { s100: ["c1"], s99: ["c2"], ghost: ["x"] },
    });
    const second = serverPage([], {
      rows: [makeRow(98, { sessionId: "s98" })],
      sourceSessionIdsByIdentity: { s98: ["c3"] },
    });

    const merged = mergeNewLogs(pagesOf(first, second), {
      logs: [makeRow(101, { sessionId: "s100" })],
      nextCursor: null,
      hasMore: false,
      sourceSessionIdsByIdentity: { s100: ["c1", "c9"], ghost: ["x"] },
    }) as UsageLogsPages;

    expect(merged.pages[0].sourceSessionIdsByIdentity).toEqual({
      s100: ["c1", "c9"],
      s99: ["c2"],
    });
    expect(merged.pages[1].sourceSessionIdsByIdentity).toEqual({ s98: ["c3"] });
  });

  test("被裁掉的后页连同其身份映射一起消失", () => {
    const first = serverPage([], {
      rows: ALL_IDS.slice(0, 200).map((id) => makeRow(id, { sessionId: `s${id}` })),
      sourceSessionIdsByIdentity: { s101: ["c101"] },
    });
    const second = serverPage([], {
      rows: [makeRow(100, { sessionId: "old" })],
      sourceSessionIdsByIdentity: { old: ["c-old"] },
    });

    const merged = mergeNewLogs(pagesOf(first, second), {
      logs: Array.from({ length: 50 }, (_, index) =>
        makeRow(350 - index, { sessionId: `s${350 - index}` })
      ),
      nextCursor: null,
      hasMore: false,
    }) as UsageLogsPages;

    expect(merged.pages).toHaveLength(1);
    const heldIdentities = new Set(merged.pages[0].logs.map((log) => log.sessionId));
    const mappedIdentities = Object.keys(merged.pages[0].sourceSessionIdsByIdentity ?? {});
    expect(heldIdentities.has("old")).toBe(false);
    expect(mappedIdentities.every((identity) => heldIdentities.has(identity))).toBe(true);
    expect(mappedIdentities).not.toContain("old");
  });
});

describe("LP05 筛选与历史定位保持", () => {
  test("合并只在顶部增行：行 id、来源身份与 pageParams 不变，窗口外的行被丢弃", () => {
    const first = serverPage([], {
      rows: [
        makeRow(120, {
          sessionId: "s120",
          sourceSessionId: "c120",
          sourceSessionIds: ["c120"],
        }),
        makeRow(119, {
          sessionId: "s119",
          sourceSessionId: "c119",
          sourceSessionIds: ["c119"],
        }),
      ],
    });
    const second = serverPage([], { hasMore: true, rows: [makeRow(118, { sessionId: "s118" })] });
    const pages = pagesOf(first, second);

    const merged = mergeNewLogs(pages, {
      logs: [makeRow(121, { sessionId: "s121", sourceSessionId: "c121" })],
      nextCursor: null,
      hasMore: false,
    }) as UsageLogsPages;

    expect(merged.pageParams).toEqual(pages.pageParams);
    expect(pageIds(merged.pages[0])).toEqual([121, 120, 119]);
    expect(merged.pages[0].logs[1]).toMatchObject({
      id: 120,
      sessionId: "s120",
      sourceSessionId: "c120",
      sourceSessionIds: ["c120"],
    });

    // 窗口外的行（旧于最后一页尾行 118）不塞进首页：否则列表会跳位，历史定位随之丢失。
    const outside = mergeNewLogs(merged, {
      logs: [makeRow(110)],
      nextCursor: null,
      hasMore: false,
    }) as UsageLogsPages;
    expect(allIds(outside)).not.toContain(110);

    const exhausted = pagesOf(first, { ...second, hasMore: false });
    const late = mergeNewLogs(exhausted, serverPage([110])) as UsageLogsPages;
    expect(pageIds(late.pages[1])).toEqual([118, 110]);
    expect(late.pages[1].nextCursor).toBeNull();
  });
});
