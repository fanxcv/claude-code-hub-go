package dataplane

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/forward"
	"github.com/fanxcv/claude-code-hub-go/go/internal/guard"
	"github.com/fanxcv/claude-code-hub-go/go/internal/store"
)

const chatJSONStreamPONGBody = `{"id":"chatcmpl-pong","object":"chat.completion","created":1730000000,` +
	`"model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"PONG"},` +
	`"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":7,"total_tokens":19}}`

const chatJSONStreamPONGSSE = "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1730000000," +
	"\"model\":\"gpt-4o-mini\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"PONG\"},\"finish_reason\":null}]}\n\n" +
	"data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1730000000," +
	"\"model\":\"gpt-4o-mini\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
	"data: [DONE]\n\n"

// chatJSONEnforceSettings 显式钉住 enforce 模式（不依赖进程环境变量兜底）。
type chatJSONEnforceSettings struct{}

func (chatJSONEnforceSettings) FindSystemSettings(context.Context) (*store.SystemSettings, error) {
	return &store.SystemSettings{PassThroughUpstreamErrorMessage: true, StreamGateMode: "enforce"}, nil
}

// serveChatJSONStream 跑一次 /v1/messages 流式跨协议请求（上游固定为 OpenAI-compatible）。
func serveChatJSONStream(
	t *testing.T,
	upstreamURL string,
	settings guard.SettingsSource,
	maxResponseBytes int64,
) (*httptest.ResponseRecorder, *fakeSettler) {
	t.Helper()
	handler := newConversionHandler(t, upstreamURL, convert.ProviderOpenAICompatible, true).(*Handler)
	handler.options.Base.Settings = settings
	if maxResponseBytes > 0 {
		handler.options.Forward.Limits = forward.Limits{MaxResponseBytes: maxResponseBytes}
	}
	settler := &fakeSettler{}
	handler.options.Settlers = func(*RequestState) Settler { return settler }
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"gpt-5.6","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"x"}]}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Api-Key", "fake-client-key")
	handler.ServeHTTP(recorder, request)
	return recorder, settler
}

func requireChatJSONStreamOutcome(t *testing.T, settler *fakeSettler) forward.StreamOutcome {
	t.Helper()
	settler.mu.Lock()
	defer settler.mu.Unlock()
	if len(settler.stream) != 1 {
		t.Fatalf("流式终态应结算一次，实际 %d 次", len(settler.stream))
	}
	return settler.stream[0]
}

func newChatJSONUpstream(t *testing.T, contentType, body string) *httptest.Server {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(upstream.Close)
	return upstream
}

// TestCrossDialectDeclaredSSEChatJSONDeliversPONG 钉住真实 handler 下的错标 SSE：
// 上游 200 + text/event-stream、正文完整 Chat JSON 含 PONG；enforce 与 off 都必须交付正文与正常终止。
func TestCrossDialectDeclaredSSEChatJSONDeliversPONG(t *testing.T) {
	upstream := newChatJSONUpstream(t, "text/event-stream", chatJSONStreamPONGBody)
	for _, tc := range []struct {
		name     string
		settings guard.SettingsSource
	}{
		{name: "enforce", settings: chatJSONEnforceSettings{}},
		{name: "off", settings: streamGateOffSettings{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder, settler := serveChatJSONStream(t, upstream.URL, tc.settings, 0)
			if recorder.Code != http.StatusOK {
				t.Fatalf("状态码应为 200，收到 %d（%s）", recorder.Code, recorder.Body.String())
			}
			body := recorder.Body.String()
			if !strings.Contains(body, "PONG") {
				t.Fatalf("客户端没收到 PONG：%s", body)
			}
			if !strings.Contains(body, "event: message_stop") {
				t.Fatalf("客户端没收到 Anthropic 终止事件：%s", body)
			}
			if outcome := requireChatJSONStreamOutcome(t, settler); outcome.Kind != forward.TerminalCompleted {
				t.Fatalf("终态 = %q，期望 %q（%v）", outcome.Kind, forward.TerminalCompleted, outcome.Err)
			}
		})
	}
}

// TestCrossDialectNormalChatSSERemainsDelivered 钉住正常 Chat SSE 在兼容读取器下不被破坏：
// 两种模式都照常交付正文、正常终止与正常终态。
func TestCrossDialectNormalChatSSERemainsDelivered(t *testing.T) {
	upstream := newChatJSONUpstream(t, "text/event-stream", chatJSONStreamPONGSSE)
	for _, tc := range []struct {
		name     string
		settings guard.SettingsSource
	}{
		{name: "enforce", settings: chatJSONEnforceSettings{}},
		{name: "off", settings: streamGateOffSettings{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder, settler := serveChatJSONStream(t, upstream.URL, tc.settings, 0)
			if recorder.Code != http.StatusOK {
				t.Fatalf("状态码应为 200，收到 %d（%s）", recorder.Code, recorder.Body.String())
			}
			body := recorder.Body.String()
			if !strings.Contains(body, "PONG") || !strings.Contains(body, "event: message_stop") {
				t.Fatalf("正常 Chat SSE 未被正常回译：%s", body)
			}
			if outcome := requireChatJSONStreamOutcome(t, settler); outcome.Kind != forward.TerminalCompleted {
				t.Fatalf("终态 = %q，期望 %q（%v）", outcome.Kind, forward.TerminalCompleted, outcome.Err)
			}
		})
	}
}

// TestCrossDialectOffChatJSONErrorBodyDoesNotFakeSuccess 钉住 off 模式零有效帧不伪成功：
// 已发出的 200 头保持，但裸错误体不得补正常尾、不得泄露正文，终态不得是正常完成。
func TestCrossDialectOffChatJSONErrorBodyDoesNotFakeSuccess(t *testing.T) {
	const errorBody = `{"error":{"message":"boom-secret","type":"invalid_request_error"}}`
	upstream := newChatJSONUpstream(t, "application/json", errorBody)
	recorder, settler := serveChatJSONStream(t, upstream.URL, streamGateOffSettings{}, 0)

	if recorder.Code != http.StatusOK {
		t.Fatalf("off 已发头应保持 200，收到 %d", recorder.Code)
	}
	body := recorder.Body.String()
	if strings.Contains(body, "event: message_stop") {
		t.Fatalf("零有效帧不得补正常终止事件：%s", body)
	}
	if strings.Contains(body, "boom-secret") {
		t.Fatalf("不得把上游错误正文透给客户端：%s", body)
	}
	if outcome := requireChatJSONStreamOutcome(t, settler); outcome.Kind == forward.TerminalCompleted {
		t.Fatalf("零有效帧不得结算为正常完成：%+v", outcome)
	}
}

// TestCrossDialectOffChatJSONOverLimitDoesNotFakeSuccess 钉住 off 模式超限未转换不伪成功：
// 超过探查上限的完整 Chat JSON 原样交回，转换侧零有效帧不得补正常尾或泄露正文。
func TestCrossDialectOffChatJSONOverLimitDoesNotFakeSuccess(t *testing.T) {
	upstream := newChatJSONUpstream(t, "application/json", chatJSONStreamPONGBody)
	recorder, settler := serveChatJSONStream(t, upstream.URL, streamGateOffSettings{}, 32)

	if recorder.Code != http.StatusOK {
		t.Fatalf("off 已发头应保持 200，收到 %d", recorder.Code)
	}
	body := recorder.Body.String()
	if strings.Contains(body, "event: message_stop") {
		t.Fatalf("超限未转换不得补正常终止事件：%s", body)
	}
	if strings.Contains(body, "PONG") {
		t.Fatalf("不得把未转换正文透给客户端：%s", body)
	}
	if outcome := requireChatJSONStreamOutcome(t, settler); outcome.Kind == forward.TerminalCompleted {
		t.Fatalf("超限未转换不得结算为正常完成：%+v", outcome)
	}
}

// TestCrossDialectEnforceChatJSONErrorBodyFails 钉住 enforce 失败不降级：
// 裸错误体在门控阶段被拒，客户端拿到网关失败而不是 200 的伪流。
func TestCrossDialectEnforceChatJSONErrorBodyFails(t *testing.T) {
	const errorBody = `{"error":{"message":"boom","type":"invalid_request_error"}}`
	upstream := newChatJSONUpstream(t, "application/json", errorBody)
	recorder, _ := serveChatJSONStream(t, upstream.URL, chatJSONEnforceSettings{}, 0)

	if recorder.Code != http.StatusBadGateway {
		t.Fatalf("enforce 下裸错误体应失败为 502，收到 %d（%s）", recorder.Code, recorder.Body.String())
	}
	if strings.Contains(recorder.Body.String(), "event: message_stop") {
		t.Fatalf("enforce 失败不得降级成正常流：%s", recorder.Body.String())
	}
}
