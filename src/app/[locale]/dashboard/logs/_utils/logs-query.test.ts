import { describe, expect, it } from "vitest";
import { buildLogsUrlQuery, parseLogsUrlFilters } from "./logs-query";

describe("logs-query", () => {
  it("builds query params for every logs filter field", () => {
    const query = buildLogsUrlQuery({
      userId: 2,
      keyId: 3,
      providerId: 4,
      sessionId: "session-abc",
      startTime: 1000,
      endTime: 2000,
      statusCode: 500,
      model: "claude-sonnet",
      actualResponseModelMismatch: undefined,
      endpoint: "/v1/messages",
      minRetryCount: 1,
      replayFilter: "replay",
      conversionDirection: "anthropic-messages:openai-chat",
      conversionFilter: "failed",
      page: 3,
    });

    expect(query.toString()).toBe(
      "userId=2&keyId=3&providerId=4&sessionId=session-abc&startTime=1000&endTime=2000&statusCode=500&model=claude-sonnet&endpoint=%2Fv1%2Fmessages&minRetry=1&replayFilter=replay&conversionDirection=anthropic-messages%3Aopenai-chat&conversionFilter=failed&page=3"
    );
  });

  it("uses !200 when excluding successful status codes", () => {
    const query = buildLogsUrlQuery({
      statusCode: 500,
      excludeStatusCode200: true,
    });

    expect(query.toString()).toBe("statusCode=%21200");
  });

  it("parses logs url filters back from search params", () => {
    expect(
      parseLogsUrlFilters({
        userId: "2",
        keyId: "3",
        providerId: "4",
        sessionId: " session-abc ",
        startTime: "1000",
        endTime: "2000",
        statusCode: "!200",
        model: "claude-sonnet",
        endpoint: "/v1/messages",
        minRetry: "1",
        replayFilter: "non-replay",
        conversionDirection: "openai-responses:anthropic-messages",
        conversionFilter: "loss",
        page: "3",
      })
    ).toEqual({
      userId: 2,
      keyId: 3,
      providerId: 4,
      sessionId: "session-abc",
      startTime: 1000,
      endTime: 2000,
      statusCode: undefined,
      excludeStatusCode200: true,
      model: "claude-sonnet",
      actualResponseModelMismatch: undefined,
      endpoint: "/v1/messages",
      minRetryCount: 1,
      replayFilter: "non-replay",
      conversionDirection: "openai-responses:anthropic-messages",
      conversionFilter: "loss",
      page: 3,
    });
  });

  it("ignores invalid Replay filter values", () => {
    expect(parseLogsUrlFilters({ replayFilter: "invalid" }).replayFilter).toBeUndefined();
  });

  it("omits conversion filters when they are not set", () => {
    const query = buildLogsUrlQuery({});
    expect(query.get("conversionDirection")).toBeNull();
    expect(query.get("conversionFilter")).toBeNull();
  });

  it("ignores invalid conversion filter values", () => {
    expect(
      parseLogsUrlFilters({
        conversionDirection: "anthropic-messages:anthropic-messages",
        conversionFilter: "all",
      })
    ).toEqual(
      expect.objectContaining({
        conversionDirection: undefined,
        conversionFilter: undefined,
      })
    );
  });

  it("roundtrips every conversion direction", () => {
    for (const direction of [
      "anthropic-messages:openai-chat",
      "anthropic-messages:openai-responses",
      "openai-chat:anthropic-messages",
      "openai-chat:openai-responses",
      "openai-responses:anthropic-messages",
      "openai-responses:openai-chat",
    ] as const) {
      const query = buildLogsUrlQuery({ conversionDirection: direction });
      expect(parseLogsUrlFilters(Object.fromEntries(query.entries())).conversionDirection).toBe(
        direction
      );
    }
  });
});
