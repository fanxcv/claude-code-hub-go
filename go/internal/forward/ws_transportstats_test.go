package forward

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/coder/websocket"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/pctx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/transportstats"
	"github.com/fanxcv/claude-code-hub-go/go/internal/transportstats/transportstatstest"
	"github.com/fanxcv/claude-code-hub-go/go/internal/upws"
)

// 本文件钉住上游 WS 累计计数只跟真实分支走：走成记 reused/new，握手失败记回落，
// 资格不成立（未发起握手）什么都不记，且入站是 HTTP 还是 WS 分开计。
// backoffSkipped 与这些分档互斥：命中退避时只加它自己，不加回落也不加握手失败。
func TestWSAttemptCountsRealBranches(t *testing.T) {
	provider := Provider{ID: 7, Type: convert.ProviderCodex}
	cases := []struct {
		name              string
		websocketInbound  bool
		handshakeRejected bool
		wantBranch        string
	}{
		{name: "websocket 入站成功新建", websocketInbound: true, wantBranch: "new"},
		{name: "websocket 入站握手失败回落", websocketInbound: true, handshakeRejected: true, wantBranch: "downgraded"},
		{name: "http 入站成功新建", wantBranch: "new"},
		{name: "http 入站握手失败回落", handshakeRejected: true, wantBranch: "downgraded"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			server := wsStatsServer(t, testCase.handshakeRejected)
			deps := wsTestDeps(func(context.Context, *pctx.Context, Provider) bool { return true })
			pc := wsTestContext(t, "websocket")
			plan := wsTestPlan(t, server.URL+"/v1/responses")
			inbound := "websocket"
			if !testCase.websocketInbound {
				deps.WSHTTPSessions = upws.NewHTTPSessionPool(upws.HTTPSessionPoolOptions{MaxSessions: 4})
				pc = wsStatsHTTPInboundContext(t)
				plan.ClientStream = true
				inbound = "http"
			}

			before := transportstats.Snapshot()
			outcome := &AttemptOutcome{ProviderID: 7, EndpointID: 9}
			response := deps.wsAttempt(context.Background(), pc, provider, plan, outcome)
			if testCase.handshakeRejected {
				if response != nil || outcome.WS == nil || !outcome.WS.DowngradedToHTTP {
					t.Fatalf("握手被拒时应回落 HTTP，得到 response=%v facts=%+v", response != nil, outcome.WS)
				}
			} else {
				if response == nil || outcome.WS == nil || !outcome.WS.Connected {
					t.Fatalf("假上游正常回帧时应走成 WS，得到 response=%v facts=%+v", response != nil, outcome.WS)
				}
				_ = response.Body.Close()
			}

			after := transportstats.Snapshot()
			transportstatstest.AssertDelta(t, before, after, 1, "ws", inbound, testCase.wantBranch)
			for _, branch := range []string{"reused", "new", "downgraded", "uncertain", "backoffSkipped"} {
				if branch == testCase.wantBranch {
					continue
				}
				transportstatstest.AssertDelta(t, before, after, 0, "ws", inbound, branch)
			}
			otherInbound := "http"
			if inbound == "http" {
				otherInbound = "websocket"
			}
			transportstatstest.AssertDelta(t, before, after, 0, "ws", otherInbound, testCase.wantBranch)
		})
	}
}

func TestWSAttemptSkipCountsNothing(t *testing.T) {
	deps := wsTestDeps(func(context.Context, *pctx.Context, Provider) bool { return false })
	before := transportstats.Snapshot()
	outcome := &AttemptOutcome{ProviderID: 7, EndpointID: 9}
	response := deps.wsAttempt(context.Background(), wsTestContext(t, "websocket"),
		Provider{ID: 7, Type: convert.ProviderCodex}, wsTestPlan(t, "http://127.0.0.1:1/v1/responses"), outcome)
	if response != nil || outcome.WS != nil {
		t.Fatalf("资格不成立时不得发起握手，得到 response=%v facts=%+v", response != nil, outcome.WS)
	}

	after := transportstats.Snapshot()
	for _, inbound := range []string{"http", "websocket"} {
		for _, branch := range []string{"reused", "new", "downgraded", "uncertain", "backoffSkipped"} {
			transportstatstest.AssertDelta(t, before, after, 0, "ws", inbound, branch)
		}
	}
}

// TestWSAttemptBackoffSkipCountsSeparately 钉住退避跳过与真实回落互斥：连续真实握手被拒的
// 那几轮逐轮只记 downgraded；窗口内的那一轮没拨号、不留链事实，只记一次 backoffSkipped，
// 不得顺带记成握手失败、回落或复用。
func TestWSAttemptBackoffSkipCountsSeparately(t *testing.T) {
	server := wsStatsServer(t, true)
	deps := wsTestDeps(func(context.Context, *pctx.Context, Provider) bool { return true })
	provider := Provider{ID: 7, Type: convert.ProviderCodex}
	plan := wsTestPlan(t, server.URL+"/v1/responses")

	skipped := false
	// 最多 6 轮：连续 3 次真实失败后即进入退避窗口，后面每轮都应落在跳过档，留有余量。
	for round := 1; round <= 6; round++ {
		before := transportstats.Snapshot()
		outcome := &AttemptOutcome{ProviderID: 7, EndpointID: 9}
		response, _, failure := deps.wsAttemptChecked(context.Background(),
			wsTestContext(t, "websocket"), provider, plan, outcome)
		after := transportstats.Snapshot()
		if response != nil || failure != nil {
			t.Fatalf("第 %d 轮握手被拒时不应当成成功或不可重放失败: response=%v failure=%v", round, response != nil, failure)
		}
		if outcome.WS == nil {
			skipped = true
			transportstatstest.AssertDelta(t, before, after, 1, "ws", "websocket", "backoffSkipped")
			for _, branch := range []string{"reused", "new", "downgraded", "uncertain"} {
				transportstatstest.AssertDelta(t, before, after, 0, "ws", "websocket", branch)
			}
			transportstatstest.AssertDelta(t, before, after, 0, "ws", "http", "backoffSkipped")
			continue
		}
		if !outcome.WS.Attempted || !outcome.WS.DowngradedToHTTP {
			t.Fatalf("第 %d 轮应是真实握手失败后的回落，得到 %+v", round, outcome.WS)
		}
		transportstatstest.AssertDelta(t, before, after, 0, "ws", "websocket", "backoffSkipped")
		transportstatstest.AssertDelta(t, before, after, 1, "ws", "websocket", "downgraded")
	}
	if !skipped {
		t.Fatal("连续真实握手失败后应命中退避，未观测到 backoffSkipped")
	}
}

func wsStatsServer(t *testing.T, handshakeRejected bool) *httptest.Server {
	t.Helper()
	if handshakeRejected {
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			writer.WriteHeader(http.StatusUnauthorized)
		}))
		t.Cleanup(server.Close)
		return server
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		conn, err := websocket.Accept(writer, request, &websocket.AcceptOptions{OriginPatterns: []string{"*"}})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		if _, _, err := conn.Read(request.Context()); err != nil {
			return
		}
		_ = conn.Write(request.Context(), websocket.MessageText, []byte(`{"type":"response.output_text.delta","delta":"hi"}`))
		_ = conn.Write(request.Context(), websocket.MessageText, []byte(`{"type":"response.completed","response":{}}`))
	}))
	t.Cleanup(server.Close)
	return server
}

func wsStatsHTTPInboundContext(t *testing.T) *pctx.Context {
	t.Helper()
	headers := http.Header{}
	headers.Set("session-id", "sess-stats")
	pc, err := pctx.New(pctx.Init{Method: http.MethodPost, Path: "/v1/responses", Headers: headers})
	if err != nil {
		t.Fatalf("构造 pctx 失败: %v", err)
	}
	pc.SetAuth(pctx.AuthState{UserID: 1, KeyID: 2})
	return pc
}
