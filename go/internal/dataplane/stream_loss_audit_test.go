package dataplane

import (
	"context"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/logx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/specialsettings"
)

// 本文件钉住流式响应损失的交付侧接缝：流结束（含客户端中断）统一追加**一次**，
// 方向恒为 response，零损失零追加。
//
// 与非流式那条（response.go 的 applyNonStream → recordResponseConversionLoss）是同一份审计、
// 同一个方向：区别只在时点——流式要等流结束才知道丢了什么，故不能在首帧就写。

// TestConversionLossFromStreamPipeIsSingleResponseEntry 钉住「同一条损失重复出现也只落一条」。
func TestConversionLossFromStreamPipeIsSingleResponseEntry(t *testing.T) {
	pipe := newLossPipe(t, chatLateReasoningStream())
	handler, appends, appended := newStreamLossHandler(t)
	state := requestStateWithRowID(t, 4321)
	plan := &convert.ConversionPlan{
		ClientProtocol: convert.ProtocolAnthropicMessages,
		TargetProtocol: convert.ProtocolOpenAIChat,
	}

	handler.recordStreamConversionLoss(context.Background(), state, plan, pipe)

	if appends() != 1 {
		t.Fatalf("一条流只该追加一次，实际 %d 次", appends())
	}
	entries := decodeEntries(t, appended())
	if len(entries) != 1 {
		t.Fatalf("响应侧应恰好一条条目，实际 %v", entryTypes(entries))
	}
	entry := entries[0]
	for key, want := range map[string]any{
		"type":           specialsettings.TypeProtocolConversionLoss,
		"direction":      "response",
		"clientProtocol": "anthropic-messages",
		"targetProtocol": "openai-chat",
	} {
		if entry[key] != want {
			t.Errorf("字段 %s 应为 %v，实际 %v（全条目 %v）", key, want, entry[key], entry)
		}
	}
	// 三次迟到推理在流里各丢一次，但审计只认「这类能力丢了」：total 与分组计数都是 1。
	if entry["total"] != float64(1) {
		t.Errorf("同一类别多次出现应折成 1 条，实际 total=%v", entry["total"])
	}
	groups, ok := entry["groups"].([]any)
	if !ok || len(groups) != 1 {
		t.Fatalf("应恰好一组，实际 %v", entry["groups"])
	}
	group, ok := groups[0].(map[string]any)
	if !ok {
		t.Fatalf("分组不是对象：%v", groups[0])
	}
	if group["capability"] != convert.LossThinkingBlock || group["action"] != string(convert.LossDropped) ||
		group["count"] != float64(1) {
		t.Errorf("分组应为 %s/%s×1，实际 %v", convert.LossThinkingBlock, convert.LossDropped, group)
	}
}

// TestConversionLossFromStreamPipeIsZeroWhenClean 钉住「零损失零追加」：无损流不写空条目。
func TestConversionLossFromStreamPipeIsZeroWhenClean(t *testing.T) {
	pipe := newLossPipe(t, chatTextStream())
	handler, appends, appended := newStreamLossHandler(t)

	if pipe.Loss() != nil {
		t.Fatalf("无损流不得产出损失集，实际 %+v", pipe.Loss().Entries)
	}
	handler.recordStreamConversionLoss(context.Background(), requestStateWithRowID(t, 4321),
		&convert.ConversionPlan{
			ClientProtocol: convert.ProtocolAnthropicMessages,
			TargetProtocol: convert.ProtocolOpenAIChat,
		}, pipe)

	if appends() != 0 || appended() != nil {
		t.Fatalf("零损失不得追加条目，实际 %d 次 / %s", appends(), appended())
	}
}

// TestConversionLossFromStreamPipeSurvivesClientInterrupt 钉住「中断也追加」。
//
// 客户端断开时请求上下文已被取消，而流式损失大半恰好发生在断流时：那次 UPDATE 必须照写，
// 否则「流断了」与「流干净」在日志里无法区分。
func TestConversionLossFromStreamPipeSurvivesClientInterrupt(t *testing.T) {
	pipe := newLossPipe(t, chatLateReasoningStream())
	handler, appends, appended := newStreamLossHandler(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	handler.recordStreamConversionLoss(ctx, requestStateWithRowID(t, 4321),
		&convert.ConversionPlan{
			ClientProtocol: convert.ProtocolAnthropicMessages,
			TargetProtocol: convert.ProtocolOpenAIChat,
		}, pipe)

	if appends() != 1 {
		t.Fatalf("中断的流仍须追加一次损失，实际 %d 次", appends())
	}
	if findEntryOrNil(decodeEntries(t, appended()), specialsettings.TypeProtocolConversionLoss) == nil {
		t.Fatalf("中断的流应留下损失条目，实际 %s", appended())
	}
}

// newLossPipe 用真实流式转换管道跑一段上游字节，返回带损失的管道。
func newLossPipe(t *testing.T, upstream string) *convert.StreamPipe {
	t.Helper()
	pipe, ok := convert.NewStreamPipe(convert.ProtocolOpenAIChat, convert.ProtocolAnthropicMessages,
		convert.ConvertCtx{
			ClientFormat: convert.FormatClaude,
			TargetProto:  convert.ProtocolOpenAIChat,
			Model:        "m",
			Stream:       true,
		})
	if !ok {
		t.Fatalf("建管道失败：chat -> anthropic")
	}
	pipe.Push([]byte(upstream))
	pipe.Flush()
	return pipe
}

// newStreamLossHandler 建一个只关心审计追加的 handler，返回追加计数与最后一次载荷的读取函数。
func newStreamLossHandler(t *testing.T) (*Handler, func() int, func() []byte) {
	t.Helper()
	var appended []byte
	appends := 0
	handler := &Handler{
		options: Options{ResponseFix: ResponseFixWiring{
			AppendSpecialSettings: func(ctx context.Context, id int64, entries []byte) error {
				if id != 4321 {
					t.Errorf("审计应追加到本次请求行，收到 id=%d", id)
				}
				if ctx.Err() != nil {
					t.Errorf("落库上下文不得沿用已取消的请求上下文：%v", ctx.Err())
				}
				// WithoutCancel 只脱取消、不脱截止时间：无 deadline 的写入能无限占住收尾路径。
				if deadline, ok := ctx.Deadline(); !ok {
					t.Errorf("落库上下文必须有截止时间")
				} else if remaining := time.Until(deadline); remaining <= 0 || remaining > 5*time.Second {
					t.Errorf("落库上下文上界应在 (0, 5s]，实际 %v", remaining)
				}
				appends++
				appended = entries
				return nil
			},
		}},
		logger: logx.New(nil),
	}
	return handler, func() int { return appends }, func() []byte { return appended }
}

// chatLateReasoningStream 是「文本已开始后连来三帧推理」的 chat 上游字节。
func chatLateReasoningStream() string {
	return chatDeltaFrame(`{"role":"assistant","content":""}`) +
		chatDeltaFrame(`{"content":"PONG"}`) +
		chatDeltaFrame(`{"reasoning_content":"迟到一"}`) +
		chatDeltaFrame(`{"reasoning_content":"迟到二"}`) +
		chatDeltaFrame(`{"reasoning_content":"迟到三"}`) +
		"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"
}

// chatTextStream 是只有正文的无损 chat 上游字节。
func chatTextStream() string {
	return chatDeltaFrame(`{"role":"assistant","content":""}`) +
		chatDeltaFrame(`{"content":"PONG"}`) +
		"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"
}

func chatDeltaFrame(delta string) string {
	return "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"m\"," +
		"\"choices\":[{\"index\":0,\"delta\":" + delta + "}]}\n\n"
}
