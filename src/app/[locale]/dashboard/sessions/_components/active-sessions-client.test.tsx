import { act } from "react";
import { createRoot } from "react-dom/client";
import { NextIntlClientProvider } from "next-intl";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import customsMessages from "@messages/en/customs.json";
import dashboardMessages from "@messages/en/dashboard.json";
import type { ActiveSessionInfo } from "@/types/session";

const queryState = vi.hoisted(() => ({
  sessions: {} as Record<string, unknown>,
  refetch: vi.fn(),
}));

vi.mock("@tanstack/react-query", () => ({
  useQuery: (options: { queryKey: string[] }) =>
    options.queryKey[0] === "all-sessions"
      ? queryState.sessions
      : { data: { currencyDisplay: "USD" } },
}));
vi.mock("@/i18n/routing", () => ({
  useRouter: () => ({ back: vi.fn() }),
  Link: ({ href, children }: { href: string; children: React.ReactNode }) => (
    <a href={href}>{children}</a>
  ),
}));
vi.mock("@/components/section", () => ({
  Section: ({ children }: { children: React.ReactNode }) => <section>{children}</section>,
}));

import { ActiveSessionsClient } from "./active-sessions-client";

const messages = {
  dashboard: dashboardMessages,
  customs: customsMessages,
};

function makeSession(
  overrides: Partial<ActiveSessionInfo> & { sessionId: string }
): ActiveSessionInfo {
  return {
    userName: "user-a",
    userId: 1,
    keyId: 10,
    keyName: "key-a",
    providerId: 1,
    providerName: "aggregate-provider",
    model: "aggregate-model",
    apiType: "chat",
    startTime: 1,
    status: "in_progress",
    ...overrides,
  };
}

function activityRowText(container: HTMLElement, sessionId: string): string {
  const mainRow = container.querySelector(`#session-${sessionId}`);
  return mainRow?.nextElementSibling?.textContent ?? "";
}

describe("ActiveSessionsClient", () => {
  let container: HTMLDivElement;

  beforeEach(() => {
    (
      globalThis as typeof globalThis & { IS_REACT_ACT_ENVIRONMENT: boolean }
    ).IS_REACT_ACT_ENVIRONMENT = true;
    queryState.refetch.mockReset();
    container = document.createElement("div");
    document.body.appendChild(container);
  });

  afterEach(() => container.remove());

  async function render() {
    const root = createRoot(container);
    await act(async () => {
      root.render(
        <NextIntlClientProvider locale="en" messages={messages}>
          <ActiveSessionsClient />
        </NextIntlClientProvider>
      );
    });
    return root;
  }

  async function renderSessions(active: ActiveSessionInfo[]) {
    queryState.sessions = {
      data: {
        active,
        inactive: [],
        totalActive: active.length,
        totalInactive: 0,
        hasMoreActive: false,
        hasMoreInactive: false,
      },
      isLoading: false,
      isFetching: false,
      error: null,
      refetch: queryState.refetch,
    };
    return render();
  }

  it("shows a localized timeout and an explicit retry command", async () => {
    queryState.sessions = {
      data: undefined,
      isLoading: false,
      isFetching: false,
      error: new Error("FETCH_SESSIONS_TIMEOUT"),
      refetch: queryState.refetch,
    };
    const root = await render();

    expect(container.textContent).toContain("The sessions request timed out");
    const retry = Array.from(container.querySelectorAll("button")).find(
      (button) => button.textContent?.trim() === "Retry"
    );
    await act(async () => retry?.dispatchEvent(new MouseEvent("click", { bubbles: true })));
    expect(queryState.refetch).toHaveBeenCalledTimes(1);
    await act(async () => root.unmount());
  });

  it("keeps existing rows visible during a background refresh", async () => {
    queryState.sessions = {
      data: {
        active: [{ sessionId: "session-existing" }],
        inactive: [],
        totalActive: 1,
        totalInactive: 0,
        hasMoreActive: false,
        hasMoreInactive: false,
      },
      isLoading: false,
      isFetching: true,
      error: null,
      refetch: queryState.refetch,
    };
    const root = await render();

    expect(container.textContent).toContain("session-existing");
    expect(container.textContent).toContain("Refreshing...");
    expect(container.textContent).not.toContain("loading");
    await act(async () => root.unmount());
  });

  it("keeps existing rows visible when a background refresh fails", async () => {
    queryState.sessions = {
      data: {
        active: [{ sessionId: "session-existing" }],
        inactive: [],
        totalActive: 1,
        totalInactive: 0,
        hasMoreActive: false,
        hasMoreInactive: false,
      },
      isLoading: false,
      isFetching: false,
      error: new Error("FETCH_SESSIONS_FAILED"),
      refetch: queryState.refetch,
    };
    const root = await render();

    expect(container.textContent).toContain("session-existing");
    expect(container.textContent).toContain("Failed to load sessions");
    const retry = Array.from(container.querySelectorAll("button")).find(
      (button) => button.textContent?.trim() === "Retry"
    );
    await act(async () => retry?.dispatchEvent(new MouseEvent("click", { bubbles: true })));
    expect(queryState.refetch).toHaveBeenCalledTimes(1);
    await act(async () => root.unmount());
  });

  it("renders legacy rows without an activity section", async () => {
    const root = await renderSessions([
      makeSession({
        sessionId: "legacy-sess-1",
        providerName: "legacy-provider",
        model: "legacy-model",
        costUsd: "0.5",
        durationMs: 2500,
        requestCount: 3,
      }),
    ]);

    expect(container.textContent).toContain("legacy-provider");
    expect(container.textContent).toContain("legacy-model");
    expect(container.textContent).toContain("$0.500000");
    expect(container.textContent).toContain("2.5s");
    expect(container.textContent).not.toContain("Latest request");
    expect(container.querySelector("#session-legacy-sess-1")).toBeNull();
    await act(async () => root.unmount());
  });

  it("shows request activity facts and unique visible parent/fork links", async () => {
    const root = await renderSessions([
      makeSession({
        sessionId: "parent-sess-1",
        startTime: 100,
        status: "completed",
        costUsd: "0.010000",
        activity: {
          stage: "completed",
          callKind: "normal",
          providerName: "provider-p",
          model: "model-p",
          clientTransport: "http",
          upstreamWsReused: true,
          threadId: "th1_parent_digest",
        },
      }),
      makeSession({
        sessionId: "child-sess-2",
        startTime: 200,
        costUsd: "0.020000",
        providerName: "aggregate-provider",
        model: "aggregate-model",
        activity: {
          stage: "streaming",
          callKind: "compaction",
          providerName: "route-provider",
          model: "route-model",
          clientTransport: "http",
          upstreamWsConnected: true,
          upstreamWsConnectMs: 35,
          attempts: 2,
          retries: 1,
          ttftMs: 1200,
          firstByteMs: 400,
          durationMs: 3500,
          outputTokens: 500,
          tokensPerSecond: 100,
          requestBytes: 1024,
          responseBytes: 2048,
          threadId: "th1_child_digest",
          parentThreadId: "th1_parent_digest",
        },
      }),
      makeSession({
        sessionId: "fork-sess-3",
        startTime: 150,
        costUsd: "0.030000",
        activity: {
          stage: "completed",
          callKind: "normal",
          threadId: "th1_fork_digest",
          forkedFromThreadId: "th1_parent_digest",
        },
      }),
      makeSession({
        sessionId: "other-sess-4",
        startTime: 50,
        keyId: 99,
        costUsd: "0.040000",
        activity: { stage: "routing", threadId: "th1_parent_digest" },
      }),
    ]);

    const parentActivity = activityRowText(container, "parent-sess-1");
    expect(parentActivity).toContain("Completed");
    expect(parentActivity).toContain("Normal call");
    expect(parentActivity).toContain("provider-p");
    expect(parentActivity).toContain("model-p");
    expect(parentActivity).toContain("WS reused");
    expect(parentActivity).toContain("Child");
    expect(parentActivity).toContain("child-sess-2...");
    expect(parentActivity).toContain("$0.020000");
    expect(parentActivity).toContain("Fork");
    expect(parentActivity).toContain("fork-sess-3...");
    expect(parentActivity).toContain("$0.030000");
    expect(parentActivity).not.toContain("other-sess-4");

    const childActivity = activityRowText(container, "child-sess-2");
    expect(childActivity).toContain("Streaming");
    expect(childActivity).toContain("Compaction");
    expect(childActivity).toContain("route-provider");
    expect(childActivity).toContain("route-model");
    expect(childActivity).toContain("HTTP");
    expect(childActivity).toContain("WS connected");
    expect(childActivity).toContain("Handshake");
    expect(childActivity).toContain("35ms");
    expect(childActivity).toContain("Attempts");
    expect(childActivity).toContain("Retries");
    expect(childActivity).toContain("First byte");
    expect(childActivity).toContain("400ms");
    expect(childActivity).toContain("TTFT");
    expect(childActivity).toContain("1.20s");
    expect(childActivity).toContain("Request duration");
    expect(childActivity).toContain("3.50s");
    expect(childActivity).toContain("TPS");
    expect(childActivity).toContain("100.0 tok/s");
    expect(childActivity).toContain("Output tokens");
    expect(childActivity).toContain("500");
    expect(childActivity).toContain("Request size");
    expect(childActivity).toContain("1.0 KB");
    expect(childActivity).toContain("Response size");
    expect(childActivity).toContain("2.0 KB");
    expect(childActivity).toContain("Parent");
    expect(childActivity).toContain("parent-sess-1...");
    expect(childActivity).toContain("$0.010000");

    const forkActivity = activityRowText(container, "fork-sess-3");
    expect(forkActivity).toContain("Forked from");
    expect(forkActivity).toContain("parent-sess-1...");
    expect(forkActivity).toContain("$0.010000");

    const partialActivity = activityRowText(container, "other-sess-4");
    expect(partialActivity).toContain("Routing");
    expect(partialActivity).not.toContain("Child");
    expect(partialActivity).not.toContain("Parent");
    expect(partialActivity).not.toContain("Forked from");
    expect(partialActivity).not.toContain("Attempts");
    expect(partialActivity).not.toContain("TTFT");
    expect(partialActivity).not.toContain("First byte");
    expect(partialActivity).not.toContain("Request duration");
    expect(partialActivity).not.toContain("Request size");
    expect(partialActivity).not.toContain("Response size");
    expect(partialActivity).not.toContain("Handshake");
    expect(partialActivity).not.toContain("0ms");
    expect(partialActivity).not.toContain("0.0 tok/s");
    expect(partialActivity).not.toContain("0 B");

    expect(container.textContent).toContain("aggregate-provider");
    expect(container.textContent).toContain("aggregate-model");
    expect(container.textContent).not.toContain("th1_");
    await act(async () => root.unmount());
  });

  it("distinguishes WS downgrade from a plain HTTP request and an unattempted WS", async () => {
    const root = await renderSessions([
      makeSession({
        sessionId: "downgrade-sess-5",
        startTime: 40,
        activity: {
          stage: "error",
          callKind: "normal",
          providerName: "route-provider",
          model: "route-model",
          clientTransport: "websocket",
          upstreamWsAttempted: true,
          downgradedToHttp: true,
          downgradeReason: "ws_upgrade_rejected",
        },
      }),
      makeSession({
        sessionId: "plain-http-sess-6",
        startTime: 30,
        activity: {
          stage: "completed",
          callKind: "normal",
          clientTransport: "http",
        },
      }),
      makeSession({
        sessionId: "not-attempted-sess-7",
        startTime: 20,
        activity: {
          stage: "completed",
          callKind: "normal",
          clientTransport: "http",
          upstreamWsAttempted: false,
        },
      }),
    ]);

    const downgrade = activityRowText(container, "downgrade-sess-5");
    expect(downgrade).toContain("WebSocket");
    expect(downgrade).toContain("HTTP (WS downgraded)");
    expect(downgrade).toContain("WebSocket upgrade rejected");
    expect(downgrade).not.toContain("WS attempted");
    expect(downgrade).not.toContain("WS reused");

    const plainHttp = activityRowText(container, "plain-http-sess-6");
    expect(plainHttp).toContain("HTTP");
    expect(plainHttp).not.toContain("downgraded");
    expect(plainHttp).not.toContain("WS not attempted");
    expect(plainHttp).not.toContain("WS attempted");

    const notAttempted = activityRowText(container, "not-attempted-sess-7");
    expect(notAttempted).toContain("WS not attempted");
    expect(notAttempted).not.toContain("downgraded");
    await act(async () => root.unmount());
  });

  it("does not guess when a thread digest is ambiguous or missing from visible rows", async () => {
    const root = await renderSessions([
      makeSession({
        sessionId: "ambig-a",
        startTime: 30,
        activity: { stage: "completed", threadId: "th1_dup" },
      }),
      makeSession({
        sessionId: "ambig-b",
        startTime: 20,
        activity: { stage: "completed", threadId: "th1_dup" },
      }),
      makeSession({
        sessionId: "ambig-child",
        startTime: 10,
        activity: {
          stage: "completed",
          threadId: "th1_child_2",
          parentThreadId: "th1_dup",
          forkedFromThreadId: "th1_missing",
        },
      }),
    ]);

    expect(activityRowText(container, "ambig-a")).not.toContain("Child");
    expect(activityRowText(container, "ambig-b")).not.toContain("Child");
    const childActivity = activityRowText(container, "ambig-child");
    expect(childActivity).not.toContain("Parent");
    expect(childActivity).not.toContain("Forked from");
    expect(childActivity).not.toContain("ambig-a");
    expect(childActivity).not.toContain("ambig-b");
    expect(container.textContent).not.toContain("th1_");
    await act(async () => root.unmount());
  });
});
