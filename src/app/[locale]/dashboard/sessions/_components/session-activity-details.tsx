"use client";

import { useTranslations } from "next-intl";
import { Badge } from "@/components/ui/badge";
import { cn } from "@/lib/utils";
import type { CurrencyCode } from "@/lib/utils/currency";
import { formatCurrency } from "@/lib/utils/currency";
import { formatDuration } from "@/lib/utils/performance-formatter";
import type { ActiveSessionInfo, SessionActivity } from "@/types/session";

export type VisibleThreadLinkKind = "parent" | "forkedFrom" | "child" | "fork";

export interface VisibleThreadLink {
  kind: VisibleThreadLinkKind;
  session: ActiveSessionInfo;
}

type UpstreamState = "downgraded" | "reused" | "connected" | "attempted" | "notAttempted" | "http";

const DOWNGRADE_REASONS = new Set([
  "setting_disabled",
  "provider_not_codex",
  "endpoint_ws_unsupported_cached",
  "ws_upgrade_rejected",
  "ws_closed_before_first_event",
  "ws_module_unavailable",
  "ws_not_yet_implemented",
  "ws_error_pre_first_event",
]);

const STAGE_BADGE_CLASS: Record<SessionActivity["stage"], string> = {
  routing: "border-sky-500/40 text-sky-700 dark:text-sky-400",
  waiting_upstream: "border-amber-500/40 text-amber-700 dark:text-amber-400",
  streaming: "border-emerald-500/40 text-emerald-700 dark:text-emerald-400",
  completed: "border-emerald-500/40 text-emerald-700 dark:text-emerald-400",
  error: "border-destructive/40 text-destructive",
};

const CALL_KIND_BADGE_CLASS: Record<NonNullable<SessionActivity["callKind"]>, string> = {
  normal: "text-muted-foreground",
  compaction: "border-violet-500/40 text-violet-700 dark:text-violet-400",
};

const UPSTREAM_LABEL_KEYS: Record<UpstreamState, string> = {
  downgraded: "activity.upstream.downgraded",
  reused: "activity.upstream.reused",
  connected: "activity.upstream.connected",
  attempted: "activity.upstream.attempted",
  notAttempted: "activity.upstream.notAttempted",
  http: "activity.transports.http",
};

const UPSTREAM_BADGE_CLASS: Partial<Record<UpstreamState, string>> = {
  downgraded: "border-amber-500/40 text-amber-700 dark:text-amber-400",
  reused: "border-emerald-500/40 text-emerald-700 dark:text-emerald-400",
  connected: "border-emerald-500/40 text-emerald-700 dark:text-emerald-400",
  attempted: "border-amber-500/40 text-amber-700 dark:text-amber-400",
};

function sameOwner(left: ActiveSessionInfo, right: ActiveSessionInfo): boolean {
  return (
    typeof left.userId === "number" &&
    typeof left.keyId === "number" &&
    left.userId === right.userId &&
    left.keyId === right.keyId
  );
}

// 仅在同一用户/Key 的已可见行中做唯一匹配；不查父、不猜多义摘要。
export function findVisibleThreadLinks(
  session: ActiveSessionInfo,
  sessions: ActiveSessionInfo[]
): VisibleThreadLink[] {
  const activity = session.activity;
  if (!activity) return [];

  const visible = sessions.filter((candidate) => sameOwner(session, candidate));
  const rowsByThreadId = new Map<string, ActiveSessionInfo[]>();
  for (const candidate of visible) {
    const threadId = candidate.activity?.threadId;
    if (!threadId) continue;
    const rows = rowsByThreadId.get(threadId) ?? [];
    rows.push(candidate);
    rowsByThreadId.set(threadId, rows);
  }
  const uniqueThreadSession = (threadId: string | undefined) => {
    if (!threadId) return undefined;
    const rows = rowsByThreadId.get(threadId) ?? [];
    return rows.length === 1 ? rows[0] : undefined;
  };

  const links: VisibleThreadLink[] = [];
  const addLink = (kind: VisibleThreadLinkKind, target: ActiveSessionInfo | undefined) => {
    if (!target || target.sessionId === session.sessionId) return;
    if (links.some((link) => link.kind === kind && link.session.sessionId === target.sessionId)) {
      return;
    }
    links.push({ kind, session: target });
  };

  addLink("parent", uniqueThreadSession(activity.parentThreadId));
  addLink("forkedFrom", uniqueThreadSession(activity.forkedFromThreadId));

  const ownThread = activity.threadId;
  if (ownThread && uniqueThreadSession(ownThread)?.sessionId === session.sessionId) {
    for (const candidate of visible) {
      if (candidate.sessionId === session.sessionId) continue;
      const candidateActivity = candidate.activity;
      if (!candidateActivity) continue;
      if (candidateActivity.parentThreadId === ownThread) addLink("child", candidate);
      if (candidateActivity.forkedFromThreadId === ownThread) addLink("fork", candidate);
    }
  }
  return links;
}

function resolveUpstreamState(activity: SessionActivity): UpstreamState | null {
  if (activity.downgradedToHttp === true) return "downgraded";
  if (activity.upstreamWsReused === true) return "reused";
  if (activity.upstreamWsConnected === true) return "connected";
  if (activity.upstreamWsAttempted === true) return "attempted";
  if (activity.upstreamWsAttempted === false) return "notAttempted";
  if (
    activity.clientTransport &&
    (activity.stage === "streaming" || activity.stage === "completed")
  ) {
    return "http";
  }
  return null;
}

function shortSessionLabel(session: ActiveSessionInfo): string {
  return `${(session.sessionFingerprint ?? session.sessionId).substring(0, 16)}...`;
}

function formatByteSize(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  if (bytes < 1024 * 1024 * 1024) return `${(bytes / (1024 * 1024)).toFixed(1)} MB`;
  return `${(bytes / (1024 * 1024 * 1024)).toFixed(1)} GB`;
}

function ActivityFact({
  label,
  value,
  mono,
  title,
  truncate,
}: {
  label: string;
  value: string | number;
  mono?: boolean;
  title?: string;
  truncate?: boolean;
}) {
  return (
    <span className="inline-flex items-baseline gap-1 whitespace-nowrap">
      <span className="text-muted-foreground">{label}</span>
      <span
        className={cn(
          "font-medium text-foreground",
          mono && "font-mono",
          truncate && "inline-block max-w-[200px] truncate align-bottom"
        )}
        title={title}
      >
        {value}
      </span>
    </span>
  );
}

interface SessionActivityDetailsProps {
  session: ActiveSessionInfo;
  sessions: ActiveSessionInfo[];
  currencyCode: CurrencyCode;
}

export function SessionActivityDetails({
  session,
  sessions,
  currencyCode,
}: SessionActivityDetailsProps) {
  const t = useTranslations("dashboard.sessions");
  const activity = session.activity;
  if (!activity) return null;

  const links = findVisibleThreadLinks(session, sessions);
  const stageKey = activity.stage;
  const stageClass = STAGE_BADGE_CLASS[stageKey];
  const callKind = activity.callKind;
  const callKindKnown = callKind === "normal" || callKind === "compaction";
  const clientTransport =
    activity.clientTransport === "http" || activity.clientTransport === "websocket"
      ? activity.clientTransport
      : undefined;
  const upstreamState = resolveUpstreamState(activity);
  const downgradeReason = activity.downgradeReason
    ? DOWNGRADE_REASONS.has(activity.downgradeReason)
      ? t(`activity.downgradeReasons.${activity.downgradeReason}`)
      : activity.downgradeReason
    : undefined;
  const hasMetrics = [
    activity.attempts,
    activity.retries,
    activity.upstreamWsConnectMs,
    activity.firstByteMs,
    activity.ttftMs,
    activity.durationMs,
    activity.tokensPerSecond,
    activity.outputTokens,
    activity.requestBytes,
    activity.responseBytes,
  ].some((value) => value != null);

  return (
    <div className="flex flex-col gap-1.5 whitespace-normal text-xs">
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
        <span className="font-medium text-muted-foreground">{t("activity.label")}</span>
        <Badge variant="outline" className={cn("font-mono", stageClass)}>
          {stageClass ? t(`activity.stage.${stageKey}`) : stageKey}
        </Badge>
        {callKindKnown ? (
          <Badge variant="outline" className={cn("font-normal", CALL_KIND_BADGE_CLASS[callKind])}>
            {t(`activity.callKind.${callKind}`)}
          </Badge>
        ) : null}
        {activity.providerName ? (
          <ActivityFact
            label={t("activity.fields.provider")}
            value={activity.providerName}
            title={activity.providerName}
            truncate
          />
        ) : null}
        {activity.model ? (
          <ActivityFact
            label={t("activity.fields.model")}
            value={activity.model}
            mono
            title={activity.model}
            truncate
          />
        ) : null}
        {clientTransport ? (
          <ActivityFact
            label={t("activity.fields.client")}
            value={t(`activity.transports.${clientTransport}`)}
          />
        ) : null}
        {upstreamState ? (
          <span className="inline-flex items-center gap-1 whitespace-nowrap">
            <span className="text-muted-foreground">{t("activity.fields.upstream")}</span>
            <Badge
              variant="outline"
              className={cn("font-normal", UPSTREAM_BADGE_CLASS[upstreamState])}
            >
              {t(UPSTREAM_LABEL_KEYS[upstreamState])}
              {upstreamState === "downgraded" && downgradeReason
                ? `: ${downgradeReason}`
                : ""}
            </Badge>
          </span>
        ) : null}
      </div>

      {hasMetrics ? (
        <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
          {activity.attempts != null ? (
            <ActivityFact label={t("activity.fields.attempts")} value={activity.attempts} mono />
          ) : null}
          {activity.retries != null ? (
            <ActivityFact label={t("activity.fields.retries")} value={activity.retries} mono />
          ) : null}
          {activity.upstreamWsConnectMs != null ? (
            <ActivityFact
              label={t("activity.fields.handshake")}
              value={formatDuration(activity.upstreamWsConnectMs)}
              mono
            />
          ) : null}
          {activity.firstByteMs != null ? (
            <ActivityFact
              label={t("activity.fields.firstByte")}
              value={formatDuration(activity.firstByteMs)}
              mono
            />
          ) : null}
          {activity.ttftMs != null ? (
            <ActivityFact
              label={t("activity.fields.ttft")}
              value={formatDuration(activity.ttftMs)}
              mono
            />
          ) : null}
          {activity.durationMs != null ? (
            <ActivityFact
              label={t("activity.fields.duration")}
              value={formatDuration(activity.durationMs)}
              mono
            />
          ) : null}
          {activity.tokensPerSecond != null ? (
            <ActivityFact
              label={t("activity.fields.tps")}
              value={t("activity.values.tps", { value: activity.tokensPerSecond.toFixed(1) })}
              mono
            />
          ) : null}
          {activity.outputTokens != null ? (
            <ActivityFact
              label={t("activity.fields.outputTokens")}
              value={activity.outputTokens.toLocaleString()}
              mono
            />
          ) : null}
          {activity.requestBytes != null ? (
            <ActivityFact
              label={t("activity.fields.requestBytes")}
              value={formatByteSize(activity.requestBytes)}
              mono
            />
          ) : null}
          {activity.responseBytes != null ? (
            <ActivityFact
              label={t("activity.fields.responseBytes")}
              value={formatByteSize(activity.responseBytes)}
              mono
            />
          ) : null}
        </div>
      ) : null}

      {links.length > 0 ? (
        <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
          {links.map((link) => (
            <span
              key={`${link.kind}-${link.session.sessionId}`}
              className="inline-flex items-center gap-1 whitespace-nowrap"
            >
              <span className="text-muted-foreground">{t(`activity.relations.${link.kind}`)}</span>
              <a
                href={`#session-${link.session.sessionId}`}
                title={link.session.sessionId}
                className="font-mono underline-offset-2 hover:underline"
              >
                {shortSessionLabel(link.session)}
              </a>
              <span className="font-mono text-muted-foreground" title={t("activity.fields.cost")}>
                {link.session.costUsd
                  ? formatCurrency(link.session.costUsd, currencyCode, 6)
                  : "-"}
              </span>
            </span>
          ))}
        </div>
      ) : null}
    </div>
  );
}
