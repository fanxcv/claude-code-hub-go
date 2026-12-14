/**
 * 表单类组件把 i18n 词表当 `translations` 形参传入（不直接调 `useTranslations`），
 * 取值一律走这里：按点路径取，缺失或空串回落。
 */
export function getTranslation(
  translations: Record<string, unknown>,
  path: string,
  fallback: string
): string {
  const value = path.split(".").reduce<unknown>((acc, key) => {
    if (acc && typeof acc === "object" && key in (acc as Record<string, unknown>)) {
      return (acc as Record<string, unknown>)[key];
    }
    return undefined;
  }, translations);
  return typeof value === "string" && value.trim() ? value : fallback;
}
