import type {
  ConversionFailurePhase,
  ConversionLossAction,
  ConversionLossDirection,
  ConversionLossSeverity,
  ProtocolConversionLossSpecialSetting,
  SpecialSetting,
} from "@/types/special-settings";

/** 使用记录中「该请求确实经过了协议转换」的信息。 */
export interface ProtocolConversionInfo {
  /** 客户端入站协议线，如 openai-responses。 */
  clientProtocol: string;
  /** 本次实际上游协议线，如 openai-chat。 */
  targetProtocol: string;
}

/** 使用记录中「本想转换但失败了」的信息。 */
export interface ProtocolConversionFailureInfo {
  /** 客户端入站协议线；无法判定时为 null。 */
  clientProtocol: string | null;
  /** 原本要转到的上游协议线；无法判定时为 null。 */
  targetProtocol: string | null;
  /** 失败阶段；缺值时为 null（展示时退用通用文案，不编造阶段）。 */
  phase: ConversionFailurePhase | null;
  /** 失败原因（后端已脱敏并定长）；缺值时为 null。 */
  reason: string | null;
  /** 本次是否已回退为原生直通。 */
  fallback: boolean;
}

/** 某一组损失：同一能力 + 同一动作的聚合计数。 */
export interface ProtocolConversionLossGroupInfo {
  /** 能力标识（Go 的 `convert.Loss*` 常量，如 cache_control）。 */
  capability: string;
  /** 已知三态之一；库里出现未知动作时原样保留（机器标识符，与协议名同口径展示）。 */
  action: string;
  /** 该组聚合到的损失条目数。 */
  count: number;
  /** 档位：列表徽章只数 rewrite，故每组必须给出确定档位（后端未给时按能力名推导）。 */
  severity: ConversionLossSeverity;
}

/** 某一方向（请求侧/响应侧）的损失明细。 */
export interface ProtocolConversionLossDirectionInfo {
  direction: ConversionLossDirection;
  /** 该方向的客户端入站协议线；缺值时为 null。 */
  clientProtocol: string | null;
  /** 该方向的目标上游协议线；缺值时为 null。 */
  targetProtocol: string | null;
  /** 该方向**未聚合**的损失条目数（全部档位）。 */
  total: number;
  /** 该方向三档各自合计。 */
  rewriteTotal: number;
  degradeTotal: number;
  infoTotal: number;
  /** 按 (capability, action) 聚合的分组；空数组表示只知总数、没有可展示的明细。 */
  groups: ProtocolConversionLossGroupInfo[];
}

/** 使用记录中「本次转换丢/降/改了哪些能力」的信息。 */
export interface ProtocolConversionLossInfo {
  /** 两方向合计的**未聚合**损失条目数（全部档位）。 */
  total: number;
  /** 两方向合计的改写档条目数：列表徽章只展示这一个数。 */
  rewriteTotal: number;
  /**
   * 按方向拆开的明细，请求侧在前。历史条目（无 `direction`）归请求侧；
   * 同方向多条按 (capability, action) 合并计数，不取第一条。
   */
  directions: ProtocolConversionLossDirectionInfo[];
}

/** 已知损失动作（与 Go 的 `convert.LossAction` 同取值域）；未知值不被剔除，见 `getProtocolConversionLoss`。 */
export const LOSS_ACTIONS: readonly ConversionLossAction[] = ["dropped", "downgraded", "rewritten"];

/** 已知损失档位（与 Go 的 `convert.LossSeverity` 同取值域）；顺序即 tooltip 里的展示顺序。 */
export const LOSS_SEVERITIES: readonly ConversionLossSeverity[] = ["rewrite", "degrade", "info"];

/** 损失方向；顺序即 tooltip 里的展示顺序（历史条目落在请求侧）。 */
export const LOSS_DIRECTIONS: readonly ConversionLossDirection[] = ["request", "response"];

/** 过滤非字符串及空白值，避免把无效协议名或能力名画到表里。 */
function normalizeNonEmptyString(value: unknown): string | null {
  if (typeof value !== "string") {
    return null;
  }

  const trimmed = value.trim();
  return trimmed.length > 0 ? trimmed : null;
}

/** 只接受正有限数：计数为 0 或非法时视作「没有这一项」，不编造 0。 */
function normalizePositiveCount(value: unknown): number | null {
  return typeof value === "number" && Number.isFinite(value) && value > 0 ? value : null;
}

/** 合计允许为 0（「本档无损失」是合法事实），但不接受负数与非法值。 */
function normalizeNonNegativeCount(value: unknown): number | null {
  return typeof value === "number" && Number.isFinite(value) && value >= 0 ? value : null;
}

/**
 * 历史条目的档位推导：**直接消费 Go 生成的档位表**，本文件不再手抄一份。
 *
 * 为何需要推导：`severity` 是后加的字段，库里已落库的历史损失条目没有它；推导表是这些行的
 * 唯一档位来源。若把历史条目整条不显示、或把几十条降级当作改写报出来，两者都比多一次查表差。
 *
 * 为何用生成物而非手写表：这份表以前是手抄的，与 Go 的 `convert.LossSeverityOf` 只靠注释互相
 * 指认，于是分叉了——一侧按族前缀匹配、一侧按精确名，库里出现未列出的新名（`thinking.new`、
 * `store.new`）时两侧判档不同：Go 判 rewrite、此处判 degrade/info ⇒ 改写档合计算成 0 ⇒ 徽章
 * 不画，真损失被降噪吞掉。现在真源只有 Go 一处，本文件读取 `loss-severity.gen.ts`（由
 * `go run ./cmd/lossseverity` 生成），是否同步由 `go test ./internal/convert/` 逐字节钉住。
 *
 * 判档顺序与 Go 的 `LossSeverityOf` 同构：先查 (能力, 动作) 例外表，再查能力名表，未命中一律
 * rewrite（宁可多画也不漏报）。两张表都是 `Partial`，故「未列出」在本文件里是真实的缺键，
 * 靠 `??` 落到下一层，而不是靠约定。
 */
import {
  LOSS_SEVERITY_BY_CAPABILITY,
  LOSS_SEVERITY_BY_CAPABILITY_ACTION,
} from "@/lib/utils/loss-severity.gen";

/** 按 (能力, 动作) 推导档位。 */
function lossSeverityForGroup(capability: string, action: string): ConversionLossSeverity {
  return (
    LOSS_SEVERITY_BY_CAPABILITY_ACTION[capability]?.[action] ??
    LOSS_SEVERITY_BY_CAPABILITY[capability] ??
    "rewrite"
  );
}

/** 后端给的档位优先（宽进严出：未知取值当作未给，退回按 (能力, 动作) 推导）。 */
function normalizeSeverity(
  value: unknown,
  capability: string,
  action: string
): ConversionLossSeverity {
  return (
    LOSS_SEVERITIES.find((candidate) => candidate === value) ??
    lossSeverityForGroup(capability, action)
  );
}

/**
 * 从使用记录审计中读取协议转换信息。
 *
 * 只有确实发生转换的请求才由 forwarder 写入该记录；未转换的请求返回 null
 * （不写 hit:false 反向标记，故此处也不会看到「未转换」的记录）。
 */
export function getProtocolConversion(
  specialSettings: SpecialSetting[] | null | undefined
): ProtocolConversionInfo | null {
  if (!Array.isArray(specialSettings)) {
    return null;
  }

  for (const setting of specialSettings) {
    if (setting.type !== "protocol_conversion") {
      continue;
    }

    const clientProtocol = normalizeNonEmptyString(setting.clientProtocol);
    const targetProtocol = normalizeNonEmptyString(setting.targetProtocol);
    if (clientProtocol && targetProtocol) {
      return { clientProtocol, targetProtocol };
    }
  }

  return null;
}

/** 合法阶段取值集（宽进严出：库里出现未知值时按 null 处理，不把它画到表上）。 */
const FAILURE_PHASES: readonly ConversionFailurePhase[] = ["path_resolution", "body_conversion"];

/**
 * 从使用记录审计中读取协议转换**失败**信息。
 *
 * 与 `getProtocolConversion` 互斥（同一次尝试只会有一条）：这里返回非空就说明本次**没有**
 * 成功转换，展示层必须据此画失败态——否则转换失败会被渲染成「无转换」，用户再也看不到它。
 */
export function getProtocolConversionFailure(
  specialSettings: SpecialSetting[] | null | undefined
): ProtocolConversionFailureInfo | null {
  if (!Array.isArray(specialSettings)) {
    return null;
  }

  for (const setting of specialSettings) {
    if (setting.type !== "protocol_conversion_failed") {
      continue;
    }

    const phase = FAILURE_PHASES.find((candidate) => candidate === setting.phase) ?? null;
    const reason =
      typeof setting.reason === "string" && setting.reason.trim().length > 0
        ? setting.reason.trim()
        : null;

    return {
      clientProtocol: normalizeNonEmptyString(setting.clientProtocol),
      // 失败时 targetProtocol 可能缺失（阶段在判定目标线之前），故不做「两个都要有」的过滤。
      targetProtocol: normalizeNonEmptyString(setting.targetProtocol),
      phase,
      reason,
      fallback: setting.fallback === true,
    };
  }

  return null;
}

/** 历史条目没有 `direction`；未知取值也按请求侧处理（宁可多报，不可少报）。 */
function normalizeLossDirection(value: unknown): ConversionLossDirection {
  return value === "response" ? "response" : "request";
}

/** 同方向多条损失审计的累加器；groups 用 Map 以便按 (能力, 动作) 合并计数。 */
interface LossAccumulator {
  direction: ConversionLossDirection;
  clientProtocol: string | null;
  targetProtocol: string | null;
  total: number;
  rewriteTotal: number;
  degradeTotal: number;
  infoTotal: number;
  groups: Map<string, ProtocolConversionLossGroupInfo>;
}

function createLossAccumulator(direction: ConversionLossDirection): LossAccumulator {
  return {
    direction,
    clientProtocol: null,
    targetProtocol: null,
    total: 0,
    rewriteTotal: 0,
    degradeTotal: 0,
    infoTotal: 0,
    groups: new Map(),
  };
}

/**
 * 把一条损失审计并入同方向的累加器；总数与明细皆无的脏记录返回 false（不建立该方向）。
 *
 * 同方向多条按 (能力, 动作) 合并计数：只取第一条会让另一条的损失消失，而两条可能来自同一请求
 * 的不同尝试，合并后的合计才是该方向真正丢了多少。
 */
function addLossSetting(
  accumulator: LossAccumulator,
  setting: ProtocolConversionLossSpecialSetting
): boolean {
  let total = normalizePositiveCount(setting.total) ?? 0;
  const computedTotals: Record<ConversionLossSeverity, number> = {
    rewrite: 0,
    degrade: 0,
    info: 0,
  };
  let groupCount = 0;
  if (Array.isArray(setting.groups)) {
    for (const group of setting.groups) {
      const capability = normalizeNonEmptyString(group.capability);
      const action = normalizeNonEmptyString(group.action);
      const count = normalizePositiveCount(group.count);
      if (!capability || !action || count === null) {
        continue;
      }
      groupCount += 1;
      const severity = normalizeSeverity(group.severity, capability, action);
      computedTotals[severity] += count;
      const key = `${capability}\u0000${action}`;
      const merged = accumulator.groups.get(key);
      if (merged) {
        merged.count += count;
      } else {
        accumulator.groups.set(key, { capability, action, count, severity });
      }
    }
  }

  // 总数与明细都没有的脏记录当作「没有这条审计」，不画一个「内容改写 0 项」的噪声徽章。
  if (total === 0 && groupCount === 0) {
    return false;
  }

  // 计数恒为正，故「有明细却报总数 0」可证伪：按明细求和，不把 0 当事实展示。
  if (total === 0) {
    total = computedTotals.rewrite + computedTotals.degrade + computedTotals.info;
  }

  accumulator.total += total;
  accumulator.rewriteTotal +=
    normalizeNonNegativeCount(setting.rewriteTotal) ??
    (groupCount === 0 ? total : computedTotals.rewrite);
  accumulator.degradeTotal +=
    normalizeNonNegativeCount(setting.degradeTotal) ?? computedTotals.degrade;
  accumulator.infoTotal += normalizeNonNegativeCount(setting.infoTotal) ?? computedTotals.info;
  accumulator.clientProtocol ??= normalizeNonEmptyString(setting.clientProtocol);
  accumulator.targetProtocol ??= normalizeNonEmptyString(setting.targetProtocol);
  return true;
}

/**
 * 从使用记录审计中读取协议转换**损失**信息。
 *
 * 与 `getProtocolConversionFailure` 不会同时命中：转换失败时根本没有损失集（转换没做，无从丢），
 * 而转换成功且零损失时后端不写本条。故读到它就意味着「转换发生了，但有损」。
 *
 * **按方向区分**：同一次请求可能在请求侧与响应侧各写一条（后者带 `direction: "response"`），
 * 历史条目没有 `direction`，一律归请求侧。此处不取第一条：同方向多条合并计数，两方向分别保留，
 * 否则后一条的损失会在界面上消失。
 *
 * 宽进严出：只剔除「不可能成立」的项（能力名为空、计数非正数），未知动作**原样保留**——
 * 丢掉整组会让损失被少报，而动作名与协议名同属机器标识符，直接展示不损失可读性。
 *
 * 档位：优先读后端给的 `severity`，缺失时按 (能力, 动作) 推导（历史条目没有该字段，见
 * `loss-severity.gen.ts`）。
 * 三档合计同样先读后端声明，缺失时按分组现算；**没有明细只有总数**时把总数归入改写档，
 * 宁可多画一个徽章，也不让整条损失从列表里消失。
 */
export function getProtocolConversionLoss(
  specialSettings: SpecialSetting[] | null | undefined
): ProtocolConversionLossInfo | null {
  if (!Array.isArray(specialSettings)) {
    return null;
  }

  const accumulators: Record<ConversionLossDirection, LossAccumulator | null> = {
    request: null,
    response: null,
  };
  for (const setting of specialSettings) {
    if (setting.type !== "protocol_conversion_loss") {
      continue;
    }

    const direction = normalizeLossDirection(setting.direction);
    const accumulator = accumulators[direction] ?? createLossAccumulator(direction);
    if (addLossSetting(accumulator, setting)) {
      accumulators[direction] = accumulator;
    }
  }

  const directions = LOSS_DIRECTIONS.flatMap((direction): ProtocolConversionLossDirectionInfo[] => {
    const accumulator = accumulators[direction];
    if (!accumulator) {
      return [];
    }
    return [
      {
        direction: accumulator.direction,
        clientProtocol: accumulator.clientProtocol,
        targetProtocol: accumulator.targetProtocol,
        total: accumulator.total,
        rewriteTotal: accumulator.rewriteTotal,
        degradeTotal: accumulator.degradeTotal,
        infoTotal: accumulator.infoTotal,
        groups: [...accumulator.groups.values()],
      },
    ];
  });
  if (directions.length === 0) {
    return null;
  }

  return {
    total: directions.reduce((sum, direction) => sum + direction.total, 0),
    rewriteTotal: directions.reduce((sum, direction) => sum + direction.rewriteTotal, 0),
    directions,
  };
}
