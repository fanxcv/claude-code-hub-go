import { useCallback, useMemo, useState } from "react";
import { resolveProviderGroupsWithDefault } from "@/lib/utils/provider-group";
import type { ProviderDisplay } from "@/types/provider";

// 勾选只操作可见行；预览和提交保留隐藏行，但剔除已删除或移出当前分组的成员。
export function useProviderSelection(providers: ProviderDisplay[], visible = providers) {
  const [ids, setIds] = useState<Set<number>>(new Set());
  const selectedProviders = useMemo(() => providers.filter((p) => ids.has(p.id)), [providers, ids]);
  const selectedProviderIds = useMemo(
    () => new Set(selectedProviders.map((p) => p.id)),
    [selectedProviders]
  );
  const visibleCount = visible.reduce((count, p) => count + Number(ids.has(p.id)), 0);

  const clearSelection = useCallback(() => setIds(new Set()), []);
  const select = useCallback((targets: number[], checked?: boolean) => {
    setIds((prev) => {
      const next = new Set(prev);
      for (const id of targets) {
        if (checked ?? !prev.has(id)) next.add(id);
        else next.delete(id);
      }
      return next;
    });
  }, []);
  const handleSelectProvider = useCallback(
    (id: number, checked: boolean) => select([id], checked),
    [select]
  );

  return {
    selectedProviders,
    selectedProviderIds,
    clearSelection,
    allSelected: visible.length > 0 && visibleCount === visible.length,
    hiddenSelectedCount: selectedProviderIds.size - visibleCount,
    handleSelectProvider,
    handleSelectAll: (checked: boolean) =>
      select(
        visible.map((p) => p.id),
        checked
      ),
    handleInvertSelection: () => select(visible.map((p) => p.id)),
    handleSelectByType: (type: ProviderDisplay["providerType"]) =>
      select(
        visible.filter((p) => p.providerType === type).map((p) => p.id),
        true
      ),
    handleSelectByGroup: (group: string) =>
      select(
        visible
          .filter((p) => resolveProviderGroupsWithDefault(p.groupTag).includes(group))
          .map((p) => p.id),
        true
      ),
  };
}
