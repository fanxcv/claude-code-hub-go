package adminapi

import (
	"context"
	"testing"

	"github.com/fanxcv/claude-code-hub-go/go/internal/logx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/route"
)

// TestWireSimulatorSameProtocolWeightK 钉住同协议倍率真的从 Deps 流进模拟引擎的入参。
//
// 缺陷背景（2026-09-23）：引擎的档内份额改为按有效权重（同协议乘 K）计算之后，倍率若没人传，
// 模拟器就退化成原始权重（零值即关闭），同一组候选在预览 1:1、实选 2:1。
// 这里用**非默认的 3**：把接线硬编码成配置默认 2 会红。
func TestWireSimulatorSameProtocolWeightK(t *testing.T) {
	api := &dashboardAPI{deps: Deps{SameProtocolWeightK: 3}, logger: logx.New(nil)}
	options := route.SimulateOptions{}
	api.wireSimulatorDataSources(context.Background(), &options, nil)
	if options.SameProtocolWeightK != 3 {
		t.Fatalf("模拟入参的倍率 = %d，期望 3", options.SameProtocolWeightK)
	}

	// 未装配即关闭：引擎按原始权重算，行为与接线前一致。
	unwired := &dashboardAPI{deps: Deps{}, logger: logx.New(nil)}
	unwiredOptions := route.SimulateOptions{}
	unwired.wireSimulatorDataSources(context.Background(), &unwiredOptions, nil)
	if unwiredOptions.SameProtocolWeightK != 0 {
		t.Fatalf("未装配时倍率应为 0（关闭），实际 %d", unwiredOptions.SameProtocolWeightK)
	}
}
