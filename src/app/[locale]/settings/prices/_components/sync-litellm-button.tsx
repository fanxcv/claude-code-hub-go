"use client";

import { RefreshCw } from "lucide-react";
import { useRouter } from "next/navigation";
import { useTranslations } from "next-intl";
import { useState } from "react";
import { toast } from "sonner";
import { Button } from "@/components/ui/button";
import {
  checkLiteLLMSyncConflicts,
  syncLiteLLMPrices,
} from "@/lib/api-client/v1/actions/model-prices";
import { useSubmitLock } from "@/lib/hooks/use-submit-lock";
import type { SyncConflict } from "@/types/model-price";
import { SyncConflictDialog } from "./sync-conflict-dialog";

type SyncPhase = "idle" | "checking" | "syncing";

/**
 * 云端价格表同步按钮。
 *
 * 冲突检查与同步共用一把在途锁：连点、或在同步进行中确认冲突弹窗，都只会发一次请求。
 * 结果口径：只要有模型失败就只报「部分失败」（已写入数量放在描述里），不另发成功提示。
 */
export function SyncLiteLLMButton() {
  const t = useTranslations("settings");
  const router = useRouter();
  const { pending, run } = useSubmitLock();
  const [phase, setPhase] = useState<SyncPhase>("idle");

  const [conflictDialogOpen, setConflictDialogOpen] = useState(false);
  const [conflicts, setConflicts] = useState<SyncConflict[]>([]);

  const doSync = async (overwriteManual?: string[]) => {
    setPhase("syncing");
    try {
      const response = await syncLiteLLMPrices(overwriteManual);

      if (!response.ok) {
        console.error("云端价格表同步失败:", response.error);
        toast.error(t("prices.sync.failed"));
        return;
      }

      if (!response.data) {
        toast.error(t("prices.sync.failedNoResult"));
        return;
      }

      const { added, updated, unchanged, failed, skippedConflicts } = response.data;
      const summary = t("prices.sync.successWithChanges", {
        added: added.length,
        updated: updated.length,
        unchanged: unchanged.length,
      });

      if (failed.length > 0) {
        // 失败优先且唯一：不再同时弹「同步成功」，避免把部分失败说成全部成功。
        toast.error(t("prices.sync.partialFailure", { failed: failed.length }), {
          description:
            failed.length <= 5
              ? `${summary}\n${t("prices.sync.failedModels", { models: failed.join(", ") })}`
              : summary,
          duration: 5000,
        });
      } else if (added.length > 0 || updated.length > 0) {
        const skipped = skippedConflicts?.length
          ? ` (${t("prices.sync.skippedConflicts", { count: skippedConflicts.length })})`
          : "";
        toast.success(`${summary}${skipped}`);
      } else if (unchanged.length > 0) {
        toast.info(t("prices.sync.successNoChanges", { unchanged: unchanged.length }));
      } else {
        toast.warning(t("prices.sync.noModels"));
      }

      router.refresh();
      window.dispatchEvent(new Event("price-data-updated"));
    } catch (error) {
      console.error("云端价格表同步失败:", error);
      toast.error(t("prices.sync.failed"));
    } finally {
      setPhase("idle");
    }
  };

  const handleSync = () =>
    run(async () => {
      setPhase("checking");
      try {
        const checkResult = await checkLiteLLMSyncConflicts();

        if (!checkResult.ok) {
          console.error("云端价格表冲突检查失败:", checkResult.error);
          toast.error(t("prices.sync.failed"));
          return;
        }

        if (checkResult.data?.hasConflicts && checkResult.data.conflicts.length > 0) {
          setConflicts(checkResult.data.conflicts);
          setConflictDialogOpen(true);
          return;
        }

        await doSync();
      } catch (error) {
        console.error("云端价格表冲突检查失败:", error);
        toast.error(t("prices.sync.failed"));
      } finally {
        setPhase("idle");
      }
    });

  const handleConflictConfirm = (selectedModels: string[]) => {
    setConflictDialogOpen(false);
    void run(() => doSync(selectedModels));
  };

  return (
    <>
      <Button variant="outline" size="sm" onClick={handleSync} disabled={pending}>
        <RefreshCw className={`h-4 w-4 mr-2 ${pending ? "animate-spin" : ""}`} />
        {phase === "checking"
          ? t("prices.sync.checking")
          : phase === "syncing"
            ? t("prices.sync.syncing")
            : t("prices.sync.button")}
      </Button>

      <SyncConflictDialog
        open={conflictDialogOpen}
        onOpenChange={setConflictDialogOpen}
        conflicts={conflicts}
        onConfirm={handleConflictConfirm}
        isLoading={phase === "syncing"}
      />
    </>
  );
}
