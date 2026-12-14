package forward

import (
	"context"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/gate"
)

// 本文件钉住输家 drain 的两条事实：观测方言取**该输家自己的计划**，以及绝对超时
// 能真正打断已阻塞的 Read（而不是等下一次读才检查）。

// closeRecordingSource 记录关源是否发生（drain 的两条收尾路径都必须关源）。
type closeRecordingSource struct {
	io.ReadCloser
	closed atomic.Bool
}

func (c *closeRecordingSource) Close() error {
	c.closed.Store(true)
	return c.ReadCloser.Close()
}

// newLoserDrainRace 构造只够跑 drainLoser 的竞速壳（客户端方言 Claude）。
func newLoserDrainRace() *hedgeRace {
	return &hedgeRace{
		options: StreamOptions{
			Format:    convert.FormatClaude,
			StartedAt: time.Now(),
			Now:       time.Now,
		},
		now: time.Now,
	}
}

// chatLoserPrefix / chatLoserTail 把同一条 Chat 上游流的用量拆在前缀与正文两段：
// 前缀（门控缓冲）只带 prompt_tokens，正文只带 completion_tokens。
const (
	chatLoserPrefix = "data: {\"id\":\"chatcmpl-1\",\"model\":\"gpt-5.6\",\"choices\":[],\"usage\":{\"prompt_tokens\":120}}\n\n"
	chatLoserTail   = "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"pong\"},\"finish_reason\":\"stop\"}],\"usage\":{\"completion_tokens\":42}}\n\ndata: [DONE]\n\n"
)

// TestHedgeLoserDrainUsesOwnPlanFormat 钉住方言取自输家自己的计划：Claude 客户端
// 竞速到 Chat 上游时，输家正文说的是 Chat 方言，按客户端方言解析会把 120/42 读成空。
func TestHedgeLoserDrainUsesOwnPlanFormat(t *testing.T) {
	conversion := convert.PlanConversion(convert.FormatClaude, convert.ProviderOpenAICompatible, true)
	if conversion == nil {
		t.Fatal("Claude 客户端到 openai-compatible 上游应当是「可转换」")
	}
	plan := &Plan{Protocol: convert.ProtocolOpenAIChat, Conversion: conversion}

	observation, drained := newLoserDrainRace().drainLoser(plan, &streamAttempt{
		Prefix: [][]byte{[]byte(chatLoserPrefix)},
		Source: io.NopCloser(strings.NewReader(chatLoserTail)),
	}, 2*time.Second, 1<<20)

	if !drained {
		t.Fatal("读到 EOF 的 drain 应标记为完整")
	}
	if !observation.UsageSeen {
		t.Fatalf("输家用量的方言取错（应按自己的计划解析 Chat 正文）: %+v", observation.Usage)
	}
	if observation.Usage.InputTokens == nil || *observation.Usage.InputTokens != 120 {
		t.Fatalf("输入用量 = %v，期望 120（前缀里的 prompt_tokens）", observation.Usage.InputTokens)
	}
	if observation.Usage.OutputTokens == nil || *observation.Usage.OutputTokens != 42 {
		t.Fatalf("输出用量 = %v，期望 42（正文里的 completion_tokens）", observation.Usage.OutputTokens)
	}
	if want := int64(len(chatLoserPrefix) + len(chatLoserTail)); observation.Bytes != want {
		t.Fatalf("观测字节 = %d，期望 %d（前缀与正文都必须喂进观测器）", observation.Bytes, want)
	}
	t.Logf("Chat 输家用量: input=%v output=%v", *observation.Usage.InputTokens, *observation.Usage.OutputTokens)
}

// TestHedgeLoserDrainKeepsNativeFormat 钉住原生路径不变：无转换时仍按客户端方言解析。
func TestHedgeLoserDrainKeepsNativeFormat(t *testing.T) {
	plan := &Plan{Protocol: convert.ProtocolAnthropicMessages}

	observation, drained := newLoserDrainRace().drainLoser(plan, &streamAttempt{
		Source: io.NopCloser(strings.NewReader(strings.Join(claudeStreamChunks(), ""))),
	}, 2*time.Second, 1<<20)

	if !drained {
		t.Fatal("读到 EOF 的 drain 应标记为完整")
	}
	if observation.Usage.InputTokens == nil || *observation.Usage.InputTokens != 12 {
		t.Fatalf("输入用量 = %v，期望 12（原生 Claude 口径不变）", observation.Usage.InputTokens)
	}
	if observation.Usage.OutputTokens == nil || *observation.Usage.OutputTokens != 7 {
		t.Fatalf("输出用量 = %v，期望 7（原生 Claude 口径不变）", observation.Usage.OutputTokens)
	}
}

// TestHedgeLoserDrainEmptyUsageFromSourceOnly 钉住「上游没报用量」：正文读尽但用量为空，
// 不得凭空造出用量。
func TestHedgeLoserDrainEmptyUsageFromSourceOnly(t *testing.T) {
	body := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-sonnet-4-5\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"pong\"}}\n\n"

	observation, drained := newLoserDrainRace().drainLoser(&Plan{Protocol: convert.ProtocolAnthropicMessages}, &streamAttempt{
		Source: io.NopCloser(strings.NewReader(body)),
	}, 2*time.Second, 1<<20)

	if !drained {
		t.Fatal("读到 EOF 的 drain 应标记为完整")
	}
	if observation.UsageSeen {
		t.Fatal("上游没报用量时不得置位 UsageSeen")
	}
	if !observation.Usage.IsEmpty() {
		t.Fatalf("上游没报用量时用量应为空: %+v", observation.Usage)
	}
}

// TestHedgeLoserDrainTimeoutInterruptsBlockedRead 钉住绝对上限：上游不吐字节、Read 阻塞时，
// 到点必须关源把阻塞的 Read 打断并返回（旧实现只在每次读前查表，会永远等下去）。
// 同时钉住超时路径仍要释放前缀租约。
func TestHedgeLoserDrainTimeoutInterruptsBlockedRead(t *testing.T) {
	budget := gate.NewBudget(func() int { return 1024 })
	lease, err := budget.Reserve(context.Background(), 16)
	if err != nil {
		t.Fatalf("预留前缀租约失败: %v", err)
	}
	reader, writer := io.Pipe()
	t.Cleanup(func() { _ = writer.Close() })
	source := &closeRecordingSource{ReadCloser: reader}

	type drainResult struct {
		observation Observation
		drained     bool
	}
	outCh := make(chan drainResult, 1)
	started := time.Now()
	go func() {
		observation, drained := newLoserDrainRace().drainLoser(
			&Plan{Protocol: convert.ProtocolAnthropicMessages},
			&streamAttempt{Source: source, Lease: lease},
			50*time.Millisecond, 1<<20,
		)
		outCh <- drainResult{observation: observation, drained: drained}
	}()

	var result drainResult
	select {
	case result = <-outCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("drainLoser 未在超时后返回：阻塞中的 Read 没有被真正打断（已等 %v）", time.Since(started))
	}
	t.Logf("阻塞的 Read 在 %v 后被打断（上限 50ms）", time.Since(started))

	if result.drained {
		t.Fatal("超时的 drain 不得标记为完整")
	}
	if !source.closed.Load() {
		t.Fatal("超时后必须关源（否则连接与在飞名额都留在上游）")
	}
	if remaining := budget.Snapshot().ReservedBytes; remaining != 0 {
		t.Fatalf("超时路径仍占用前缀预算 %d 字节，应为 0", remaining)
	}
	if !result.observation.Usage.IsEmpty() {
		t.Fatalf("没有正文时用量应为空: %+v", result.observation.Usage)
	}
}

// TestHedgeLoserBillTimeoutReleasesSlotExactlyOnce 钉住计费路径的超时收尾：drain 超时后
// 仍恰好计费一次（带「不完整」事实）、归还并发名额、关源，且不重复计费。
func TestHedgeLoserBillTimeoutReleasesSlotExactlyOnce(t *testing.T) {
	pc := newTestPctx(t)
	if err := pc.SetMessageRequestID(9901); err != nil {
		t.Fatalf("写入请求行 id 失败: %v", err)
	}
	recorder := newBillRecorder()
	race := newLoserDrainRace()
	race.ctx = context.Background()
	race.pc = pc
	race.cfg = HedgeOptions{BillLosers: true, LoserBiller: recorder}
	race.active = 1

	reader, writer := io.Pipe()
	t.Cleanup(func() { _ = writer.Close() })
	source := &closeRecordingSource{ReadCloser: reader}
	attempt := &hedgeAttempt{
		seq:      1,
		provider: Provider{ID: 7, Name: "供应商甲"},
		plan:     &Plan{Protocol: convert.ProtocolAnthropicMessages},
	}

	done := make(chan struct{})
	started := time.Now()
	go func() {
		race.billLoser(attempt, &streamAttempt{Source: source}, 50*time.Millisecond, 1<<20)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("billLoser 未在 drain 超时后返回（已等 %v）", time.Since(started))
	}
	t.Logf("billLoser 在 %v 后返回（drain 上限 50ms）", time.Since(started))

	recorder.waitBill(t)
	if count := recorder.billCount(); count != 1 {
		t.Fatalf("输家计费次数 = %d，期望恰好 1 次", count)
	}
	bill := recorder.last()
	if bill.DrainComplete {
		t.Fatal("超时的 drain 不得标记为完整")
	}
	if bill.RequestID != 9901 || bill.ProviderID != 7 || bill.Sequence != 1 {
		t.Fatalf("计费条目归属错误: %+v", bill)
	}
	race.mu.Lock()
	active := race.active
	race.mu.Unlock()
	if active != 0 {
		t.Fatalf("并发计数 = %d，期望 0（超时路径必须归零）", active)
	}
	if !source.closed.Load() {
		t.Fatal("计费路径收尾必须关源")
	}
	select {
	case <-recorder.done:
		t.Fatal("输家被重复计费")
	case <-time.After(50 * time.Millisecond):
	}
}
