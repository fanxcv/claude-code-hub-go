export const SESSION_ID_SUGGESTION_MIN_LEN = 2;
export const SESSION_ID_SUGGESTION_MAX_LEN = 128;
export const SESSION_ID_SUGGESTION_LIMIT = 20;

/** 协议转换方向（`客户端协议:目标协议`）：三种协议线两两互转，共六种。 */
export const CONVERSION_DIRECTIONS = [
  "anthropic-messages:openai-chat",
  "anthropic-messages:openai-responses",
  "openai-chat:anthropic-messages",
  "openai-chat:openai-responses",
  "openai-responses:anthropic-messages",
  "openai-responses:openai-chat",
] as const;

export type ConversionDirection = (typeof CONVERSION_DIRECTIONS)[number];

/** 协议转换结果筛选：仅转换失败 / 仅有转换损失；「全部」即不带该参数。 */
export const CONVERSION_FILTERS = ["failed", "loss"] as const;

export type ConversionFilter = (typeof CONVERSION_FILTERS)[number];
