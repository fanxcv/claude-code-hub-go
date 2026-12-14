package terminal

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/store"
)

// 本文件是「终态 + 成本同语句提交」的真库回归：单元测试只能钉语句形状与副作用闸门，
// 而并发争抢、语句失败时的回滚、以及触发器（账本与 outbox）的产物只能在真库里看。
//
// 门控照仓内既有惯例：未设置 CCH_TEST_DSN 时整组跳过（CI 不注入）。
// 隔离库要求：已迁移（drizzle 全部迁移已应用），且允许测试建行/删行。

func newPGRow(t *testing.T, pools *store.Pools, key string) store.MessageRequest {
	t.Helper()
	model := "go-terminal-atomic-it"
	endpoint := "/v1/messages"
	row, err := pools.CreateMessageRequest(context.Background(), store.CreateMessageRequestData{
		ProviderID: 1,
		UserID:     1,
		Key:        key,
		Model:      &model,
		Endpoint:   &endpoint,
	})
	if err != nil {
		t.Fatalf("建行失败: %v", err)
	}
	cleanupRequest(t, pools, row.ID, key)
	return row
}

func atomicCost(total string) *Cost {
	return &Cost{Total: total, Breakdown: []byte(`{"total":` + total + `}`)}
}

func atomicPGSettlement(total string) Settlement {
	return Settlement{
		StatusCode:    200,
		DurationMS:    intPtr(37),
		ProviderChain: []byte(`[{"id":1,"reason":"request_success","statusCode":200}]`),
		Cost:          atomicCost(total),
	}
}

func newAtomicPGSettler(pools *store.Pools) *Settler {
	return New(StoreWriter{Pools: pools}, Options{
		MaxAttempts: DefaultMaxAttempts,
		Backoff:     func(int) time.Duration { return 0 },
	})
}

// atomicRowFacts 是一次原子提交在库里留下的三处事实。
type atomicRowFacts struct {
	statusCode *int
	costUSD    *string
	losers     int
	ledgerCost *string
	ledger     int
	outbox     int
}

func readAtomicRowFacts(t *testing.T, pools *store.Pools, id int64) atomicRowFacts {
	t.Helper()
	pool, err := pools.Control()
	if err != nil {
		t.Fatalf("取分道失败: %v", err)
	}
	var facts atomicRowFacts
	if err := pool.QueryRow(context.Background(),
		`SELECT status_code, cost_usd::text, COALESCE(jsonb_array_length(hedge_losers), 0)
		 FROM message_request WHERE id = $1`, id,
	).Scan(&facts.statusCode, &facts.costUSD, &facts.losers); err != nil {
		t.Fatalf("读回终态行失败: %v", err)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT (SELECT COUNT(*) FROM usage_ledger WHERE request_id = $1),
		        (SELECT COUNT(*) FROM outbox_events
		          WHERE aggregate_id = $1 AND event_type = 'request_finalized'),
		        (SELECT cost_usd::text FROM usage_ledger WHERE request_id = $1)`,
		id,
	).Scan(&facts.ledger, &facts.outbox, &facts.ledgerCost); err != nil {
		t.Fatalf("读回账本/outbox 失败: %v", err)
	}
	return facts
}

// 0116 和 0120 捕获投影异常，仅发 WARNING。不能把主行提交当作投影已更新。
func TestPGAtomicFinalizeWarnings(t *testing.T) {
	pools := integrationPools(t)
	settler := newAtomicPGSettler(pools)
	for _, tc := range []struct {
		name       string
		chain      string
		wantOutbox int
	}{
		{"账本供应商编号溢出", `[{"id":2147483648,"statusCode":200}]`, 1},
		{"成功率状态码溢出", `[{"id":1,"statusCode":2147483648}]`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := newPGRow(t, pools, itKey(t))
			before := readAtomicRowFacts(t, pools, row.ID)
			patch := atomicPGSettlement("1.25")
			patch.ProviderChain = []byte(tc.chain)
			settled, err := settler.Settle(context.Background(), row.ID, patch)
			if err != nil || !settled.Committed || !settled.CostWritten || settled.Attempts != 1 {
				t.Fatalf("投影警告不应回滚或重试主行：%+v err=%v", settled, err)
			}
			after := readAtomicRowFacts(t, pools, row.ID)
			if after.statusCode == nil || *after.statusCode != 200 || after.costUSD == nil || !strings.HasPrefix(*after.costUSD, "1.25") {
				t.Fatal("主行终态或成本未提交")
			}
			if after.ledger != before.ledger || !reflect.DeepEqual(after.ledgerCost, before.ledgerCost) || after.outbox != tc.wantOutbox {
				t.Fatalf("应保留原账本，outbox=%d；实际账本行数=%d，outbox=%d", tc.wantOutbox, after.ledger, after.outbox)
			}
		})
	}
}

// 两种 hedge 到达顺序都必须给出同一个总额，且重复投递不重复计费。
func TestPGAtomicFinalizeHedge(t *testing.T) {
	pools := integrationPools(t)
	ctx := context.Background()
	settler := newAtomicPGSettler(pools)
	loser := store.HedgeLoserEntry{ProviderID: 7, AttemptNumber: 1}

	t.Run("输家先到", func(t *testing.T) {
		key := itKey(t)
		row := newPGRow(t, pools, key)
		if err := pools.AddHedgeLoserCost(ctx, row.ID, "0.5", loser); err != nil {
			t.Fatalf("累加输家成本失败: %v", err)
		}
		result, err := settler.Settle(ctx, row.ID, atomicPGSettlement("1.25"))
		if err != nil {
			t.Fatalf("结算失败: %v", err)
		}
		if !result.Committed || !result.CostWritten {
			t.Fatalf("应赢得终态并写入成本: %+v", result)
		}
		facts := readAtomicRowFacts(t, pools, row.ID)
		if facts.statusCode == nil || *facts.statusCode != 200 {
			t.Fatalf("status_code = %v, want 200", facts.statusCode)
		}
		// winner 1.25 + 已入库的输家 0.5 = 1.75：同语句读到的 hedge_losers 必须被合计进去。
		if facts.costUSD == nil || !strings.HasPrefix(*facts.costUSD, "1.75") {
			t.Fatalf("cost_usd = %v, want 1.75", facts.costUSD)
		}
		assertAtomicProjection(t, facts, "1.75")
	})

	t.Run("胜者先到", func(t *testing.T) {
		key := itKey(t)
		row := newPGRow(t, pools, key)
		if _, err := settler.Settle(ctx, row.ID, atomicPGSettlement("1.25")); err != nil {
			t.Fatalf("结算失败: %v", err)
		}
		// 胜者那一笔先写：此时行上没有输家，合计为 0。
		if facts := readAtomicRowFacts(t, pools, row.ID); facts.costUSD == nil || !strings.HasPrefix(*facts.costUSD, "1.25") {
			t.Fatalf("胜者先到的 cost_usd = %v, want 1.25", facts.costUSD)
		}

		if err := pools.AddHedgeLoserCost(ctx, row.ID, "0.5", loser); err != nil {
			t.Fatalf("累加输家成本失败: %v", err)
		}
		// 同一输家重复投递必须被幂等谓词挡住（否则一次竞速会被计两遍）。
		if err := pools.AddHedgeLoserCost(ctx, row.ID, "0.5", loser); err != nil {
			t.Fatalf("重复累加输家成本失败: %v", err)
		}
		facts := readAtomicRowFacts(t, pools, row.ID)
		if facts.costUSD == nil || !strings.HasPrefix(*facts.costUSD, "1.75") {
			t.Fatalf("输家后到的 cost_usd = %v, want 1.75", facts.costUSD)
		}
		if facts.losers != 1 {
			t.Fatalf("重复投递让 hedge_losers 变成 %d 条，want 1", facts.losers)
		}
		assertAtomicProjection(t, facts, "1.75")

		// 重复的终态投递不得改写任何一列，也不得让账本/outbox 翻倍。
		if _, err := settler.Settle(ctx, row.ID, atomicPGSettlement("9.99")); !errors.Is(err, ErrNotSettled) {
			t.Fatalf("重复终态投递应返回 ErrNotSettled，实际 %v", err)
		}
		after := readAtomicRowFacts(t, pools, row.ID)
		if after.costUSD == nil || !strings.HasPrefix(*after.costUSD, "1.75") {
			t.Fatalf("重复投递改写了成本：%v", after.costUSD)
		}
		assertAtomicProjection(t, after, "1.75")
	})
}

func assertAtomicProjection(t *testing.T, facts atomicRowFacts, wantCostPrefix string) {
	t.Helper()
	if facts.ledger != 1 || facts.outbox != 1 {
		t.Fatalf("三表应按既有投影政策一致：ledger=%d outbox=%d, want 1/1", facts.ledger, facts.outbox)
	}
	if facts.ledgerCost == nil || !strings.HasPrefix(*facts.ledgerCost, wantCostPrefix) {
		t.Fatalf("账本成本 = %v, want %s（终态与成本必须同一批进账本）", facts.ledgerCost, wantCostPrefix)
	}
}

// 并发争抢只有一家赢，坏明细硬错误整句回滚——两者都是「同语句」才成立的性质。
func TestPGAtomicFinalizeRaceRollback(t *testing.T) {
	pools := integrationPools(t)
	ctx := context.Background()
	settler := newAtomicPGSettler(pools)

	t.Run("并发争抢只有一家提交", func(t *testing.T) {
		key := itKey(t)
		row := newPGRow(t, pools, key)

		const racers = 4
		var wg sync.WaitGroup
		results := make([]Result, racers)
		errs := make([]error, racers)
		totals := make([]string, racers)
		for index := 0; index < racers; index++ {
			totals[index] = fmt.Sprintf("0.%d", index+1)
			wg.Add(1)
			go func(index int) {
				defer wg.Done()
				results[index], errs[index] = settler.Settle(ctx, row.ID, atomicPGSettlement(totals[index]))
			}(index)
		}
		wg.Wait()

		committed, cost := 0, ""
		for index := range results {
			switch {
			case errs[index] == nil && results[index].Committed:
				committed++
				cost = totals[index]
				if !results[index].CostWritten {
					t.Fatalf("赢下终态的那家必须同时写入了成本: %+v", results[index])
				}
			case errors.Is(errs[index], ErrNotSettled) && !results[index].Committed:
			default:
				t.Fatalf("并发结算出现了第三种结局: %+v err=%v", results[index], errs[index])
			}
		}
		if committed != 1 {
			t.Fatalf("终态谓词只应让一家赢，实际 %d 家", committed)
		}
		facts := readAtomicRowFacts(t, pools, row.ID)
		if facts.costUSD == nil || !strings.HasPrefix(*facts.costUSD, cost) {
			t.Fatalf("cost_usd = %v, want 胜者的 %s（输家不得覆盖）", facts.costUSD, cost)
		}
		assertAtomicProjection(t, facts, cost)
	})

	t.Run("坏明细整句回滚后可重投", func(t *testing.T) {
		key := itKey(t)
		row := newPGRow(t, pools, key)

		bad := atomicPGSettlement("1.25")
		bad.Cost = &Cost{Total: "1.25", Breakdown: []byte(`{"total":`)} // 非法 jsonb：服务端 22P02
		result, err := settler.Settle(ctx, row.ID, bad)
		if err == nil {
			t.Fatal("非法明细必须让整句失败")
		}
		if !store.IsPermanentError(err) {
			t.Fatalf("非法明细应被判为永久错误，实际 %v", err)
		}
		if result.Attempts != 1 {
			t.Fatalf("永久错误不得重试，实际尝试 %d 次", result.Attempts)
		}
		// 关键性质：终态没有一半落库。行仍是未终态、也没留下半笔成本。
		if facts := readAtomicRowFacts(t, pools, row.ID); facts.statusCode != nil || facts.costUSD != nil {
			t.Fatalf("失败语句留下了半状态: status=%v cost=%v", facts.statusCode, facts.costUSD)
		}

		if _, err := settler.Settle(ctx, row.ID, atomicPGSettlement("1.25")); err != nil {
			t.Fatalf("改正后重投应成功: %v", err)
		}
		facts := readAtomicRowFacts(t, pools, row.ID)
		if facts.statusCode == nil || *facts.statusCode != 200 {
			t.Fatalf("重投后 status_code = %v, want 200", facts.statusCode)
		}
		assertAtomicProjection(t, facts, "1.25")
	})
}
