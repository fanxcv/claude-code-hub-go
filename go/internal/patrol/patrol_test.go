package patrol

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/logx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/store"
)

// fakeStore 是 UnsettledStore 的内存实现：它按与 SQL 相同的语义过滤（双过期 + (created_at,id)
// 游标 + 扫描版本 CAS），因此分页、上界与「续租即落败」逻辑可以在没有数据库的情况下被钉住。
type fakeStore struct {
	mu        sync.Mutex
	rows      []store.UnsettledRequest
	listCalls []listCall
	listErr   error
	// gapRows 是成本缺口扫描的候选集；gapErr 注入查询失败。
	gapRows  []store.CostGapRequest
	gapErr   error
	gapCalls []listCall
	// repairErr 按 id 注入补写错误；applyLost 按 id 注入「谓词未命中」。
	repairErr map[int64]error
	applyLost map[int64]bool
	// renewAfterScan 按 id 模拟「扫描之后有实例续了租」：补写前把活性时间戳推到现在。
	renewAfterScan map[int64]bool
	patches        map[int64]store.DetailsPatch
	calls          []int64
	now            time.Time
}

type listCall struct {
	cutoff time.Time
	after  store.UnsettledCursor
	limit  int
}

// fakeStoreNow 与各用例注入的巡检时钟同值，用来模拟库时钟的过期判定。
var fakeStoreNow = time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)

func newFakeStore(rows ...store.UnsettledRequest) *fakeStore {
	return &fakeStore{
		rows:           rows,
		repairErr:      map[int64]error{},
		applyLost:      map[int64]bool{},
		renewAfterScan: map[int64]bool{},
		patches:        map[int64]store.DetailsPatch{},
		now:            fakeStoreNow,
	}
}

func (f *fakeStore) ListUnsettledRequests(
	_ context.Context,
	staleAfter time.Duration,
	after store.UnsettledCursor,
	limit int,
) ([]store.UnsettledRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	staleBefore := f.now.Add(-staleAfter)
	f.listCalls = append(f.listCalls, listCall{cutoff: staleBefore, after: after, limit: limit})
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := make([]store.UnsettledRequest, 0, limit)
	for _, row := range f.rows {
		if !row.CreatedAt.Before(staleBefore) {
			continue
		}
		if !row.UpdatedAt.Before(staleBefore) {
			continue
		}
		if after.ID != 0 || !after.CreatedAt.IsZero() {
			if !(row.CreatedAt.After(after.CreatedAt) ||
				(row.CreatedAt.Equal(after.CreatedAt) && row.ID > after.ID)) {
				continue
			}
		}
		out = append(out, row)
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

// ListCostGapRequests 按与 SQL 相同的语义过滤（阈值 + (created_at,id) 游标）。
func (f *fakeStore) ListCostGapRequests(
	_ context.Context,
	cutoff time.Time,
	after store.UnsettledCursor,
	limit int,
) ([]store.CostGapRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gapCalls = append(f.gapCalls, listCall{cutoff: cutoff, after: after, limit: limit})
	if f.gapErr != nil {
		return nil, f.gapErr
	}
	out := make([]store.CostGapRequest, 0, limit)
	for _, row := range f.gapRows {
		if !row.CreatedAt.Before(cutoff) {
			continue
		}
		if after.ID != 0 || !after.CreatedAt.IsZero() {
			if !(row.CreatedAt.After(after.CreatedAt) ||
				(row.CreatedAt.Equal(after.CreatedAt) && row.ID > after.ID)) {
				continue
			}
		}
		out = append(out, row)
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

// unsettledOnlyStore 只实现 UnsettledStore：用于钉住「可选能力缺失时跳过扫描」。
type unsettledOnlyStore struct{ inner *fakeStore }

func (s unsettledOnlyStore) ListUnsettledRequests(
	ctx context.Context,
	staleAfter time.Duration,
	after store.UnsettledCursor,
	limit int,
) ([]store.UnsettledRequest, error) {
	return s.inner.ListUnsettledRequests(ctx, staleAfter, after, limit)
}

func (s unsettledOnlyStore) RepairUnsettled(
	ctx context.Context,
	id int64,
	patch store.DetailsPatch,
	staleAfter time.Duration,
	seenUpdatedAt time.Time,
) (bool, error) {
	return s.inner.RepairUnsettled(ctx, id, patch, staleAfter, seenUpdatedAt)
}

func (f *fakeStore) RepairUnsettled(
	_ context.Context,
	id int64,
	patch store.DetailsPatch,
	staleAfter time.Duration,
	seenUpdatedAt time.Time,
) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, id)
	if err := f.repairErr[id]; err != nil {
		return false, err
	}
	if f.applyLost[id] {
		return false, nil
	}
	for index := range f.rows {
		if f.rows[index].ID != id {
			continue
		}
		if f.renewAfterScan[id] {
			f.rows[index].UpdatedAt = f.now
		}
		row := f.rows[index]
		// 与 SQL 的 CAS 同义：扫描版本变了（续租）、或已不再双过期，都不写。
		if !row.UpdatedAt.Equal(seenUpdatedAt) {
			return false, nil
		}
		if !row.UpdatedAt.Before(f.now.Add(-staleAfter)) {
			return false, nil
		}
		f.patches[id] = patch
		return true, nil
	}
	return false, nil
}

func (f *fakeStore) snapshot() ([]int64, map[int64]store.DetailsPatch, []listCall) {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := append([]int64(nil), f.calls...)
	patches := make(map[int64]store.DetailsPatch, len(f.patches))
	for id, patch := range f.patches {
		patches[id] = patch
	}
	return calls, patches, append([]listCall(nil), f.listCalls...)
}

func newPatrol(t *testing.T, options Options) *Patrol {
	t.Helper()
	options.Logger = nil
	runner, err := New(options)
	if err != nil {
		t.Fatalf("构造巡检失败: %v", err)
	}
	return runner
}

// TestRunOncePagesBoundedByMaxRows 钉住三层上界里的两层：单页批量与单轮总行数。
func TestRunOncePagesBoundedByMaxRows(t *testing.T) {
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	rows := []store.UnsettledRequest{
		{ID: 1, CreatedAt: old},
		{ID: 2, CreatedAt: old.Add(time.Second)},
		{ID: 3, CreatedAt: old.Add(2 * time.Second)},
		{ID: 4, CreatedAt: old.Add(3 * time.Second)},
	}
	fake := newFakeStore(rows...)
	runner := newPatrol(t, Options{
		Store:           fake,
		UnsettledAfter:  time.Hour,
		BatchSize:       2,
		MaxRowsPerRound: 3,
		Now:             func() time.Time { return time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC) },
	})

	result, err := runner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("巡检轮次报错: %v", err)
	}
	if result.Found != 3 || result.Repaired != 3 {
		t.Fatalf("本应只处理 3 行（maxRowsPerRound），实际 found=%d repaired=%d", result.Found, result.Repaired)
	}
	calls, patches, listCalls := fake.snapshot()
	if len(calls) != 3 {
		t.Fatalf("补写调用数应为 3，实际 %d", len(calls))
	}
	if _, touched := patches[4]; touched {
		t.Fatal("超出单轮上限的第 4 行不应被补写")
	}
	if len(listCalls) != 2 {
		t.Fatalf("应分两页取（3 行 / 每页 2），实际 %d 页", len(listCalls))
	}
	if listCalls[1].after.ID != 2 {
		t.Fatalf("第二页游标应停在上一页最后一行 id=2，实际 %d", listCalls[1].after.ID)
	}
	if listCalls[1].limit != 1 {
		t.Fatalf("第二页的批量应被剩余额度收窄到 1，实际 %d", listCalls[1].limit)
	}
}

// TestRunOnceList failure 只返回错误、不 panic，且不补写任何行。
func TestRunOnceListFailureIsReportedNotPanicked(t *testing.T) {
	fake := newFakeStore(store.UnsettledRequest{ID: 1, CreatedAt: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)})
	fake.listErr = errors.New("库连接断了")
	runner := newPatrol(t, Options{Store: fake, UnsettledAfter: time.Hour})

	result, err := runner.RunOnce(context.Background())
	if err == nil {
		t.Fatal("查询失败必须返回错误，而不是当成「没有候选」")
	}
	if result.Found != 0 || result.Repaired != 0 {
		t.Fatalf("查询失败时不应产生补写，实际 found=%d repaired=%d", result.Found, result.Repaired)
	}
	if calls, _, _ := fake.snapshot(); len(calls) != 0 {
		t.Fatalf("查询失败时不应调用补写，实际 %d 次", len(calls))
	}
}

// TestRunOnceRepairFailureDoesNotBlockLaterRows：单行报错要计数并继续，游标仍推进。
func TestRunOnceRepairFailureDoesNotBlockLaterRows(t *testing.T) {
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	fake := newFakeStore(
		store.UnsettledRequest{ID: 1, CreatedAt: old},
		store.UnsettledRequest{ID: 2, CreatedAt: old.Add(time.Second)},
	)
	fake.repairErr[1] = errors.New("约束冲突")
	runner := newPatrol(t, Options{Store: fake, UnsettledAfter: time.Hour, BatchSize: 10})

	result, err := runner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("单行失败不应让整轮报错: %v", err)
	}
	if result.Failed != 1 || result.Repaired != 1 {
		t.Fatalf("应恰好 1 失败 1 成功，实际 failed=%d repaired=%d", result.Failed, result.Repaired)
	}
	_, patches, _ := fake.snapshot()
	if _, ok := patches[2]; !ok {
		t.Fatal("第一行失败后，第二行仍应被补写")
	}
}

// TestConcurrentRoundsDoNotDoubleRepair：谓词未命中的一轮要计 Skipped，而不是 Failed 或重复补写。
func TestConcurrentRoundsDoNotDoubleRepair(t *testing.T) {
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	fake := newFakeStore(store.UnsettledRequest{ID: 7, CreatedAt: old})
	fake.applyLost[7] = true
	runner := newPatrol(t, Options{Store: fake, UnsettledAfter: time.Hour})

	result, err := runner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("巡检轮次报错: %v", err)
	}
	if result.Skipped != 1 || result.Repaired != 0 || result.Failed != 0 {
		t.Fatalf("谓词未命中应只计 skipped，实际 %+v", result)
	}
}

// TestRepairPatchMatchesNodeSemantics 钉住终态口径与「不写监视列之外的东西」。
func TestRepairPatchMatchesNodeSemantics(t *testing.T) {
	if RepairStatusCode != 499 || RepairErrorMessage != "CLIENT_ABORTED" {
		t.Fatalf("终态口径必须与 Node response-handler 的客户端中断分支一致，实际 %d/%q",
			RepairStatusCode, RepairErrorMessage)
	}
	row := store.UnsettledRequest{
		ID:        42,
		CreatedAt: time.Date(2026, 9, 12, 11, 30, 0, 0, time.UTC),
	}
	runner := newPatrol(t, Options{
		Store:          newFakeStore(),
		UnsettledAfter: 30 * time.Minute,
		Now:            func() time.Time { return time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC) },
	})
	patch := runner.repairPatch(row)

	if patch.StatusCode == nil || *patch.StatusCode != 499 {
		t.Fatalf("补写必须带 499 终态，实际 %v", patch.StatusCode)
	}
	if patch.ErrorMessage == nil || *patch.ErrorMessage != "CLIENT_ABORTED" {
		t.Fatalf("error_message 必须与 Node 同字面（它同时是账本 is_success 判据），实际 %v", patch.ErrorMessage)
	}
	if patch.ErrorStack == nil || !strings.HasPrefix(*patch.ErrorStack, MarkerPrefix) {
		t.Fatalf("error_stack 必须带可追溯标记前缀 %q，实际 %v", MarkerPrefix, patch.ErrorStack)
	}
	if !strings.Contains(*patch.ErrorStack, "age_ms=1800000") {
		t.Fatalf("标记应含真实年龄，实际 %q", *patch.ErrorStack)
	}
	// 不变量 P2/P3：同语句不得带 duration_ms（无从知道，编造比留空更糟），也不得带任何成本列。
	query, args := store.BuildRepairUnsettledQuery(row.ID, patch, 30*time.Minute, row.UpdatedAt)
	for _, want := range []string{
		"status_code IS NULL",
		"deleted_at IS NULL",
		`COALESCE("updated_at", created_at)`,
		"IS NOT DISTINCT FROM",
		"RETURNING id",
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("补写必须带 CAS 谓词 %q，实际 %s", want, query)
		}
	}
	if strings.Contains(query, "duration_ms") || strings.Contains(query, "cost_usd") {
		t.Fatalf("补写不得触碰 duration_ms 或成本列，实际 %s", query)
	}
	if len(args) != 6 {
		t.Fatalf("参数应为 status/error_message/error_stack/id/阈值/扫描版本六条，实际 %d", len(args))
	}
	if seen, ok := args[5].(time.Time); !ok || !seen.Equal(row.UpdatedAt) {
		t.Fatalf("最后一条参数必须是扫描时看到的活性时间戳，实际 %v", args[5])
	}
}

// TestStopIsBounded 钉住「停巡检有界」：不得让退出序列等一个真实间隔。
func TestStopIsBounded(t *testing.T) {
	fake := newFakeStore()
	runner := newPatrol(t, Options{
		Store:          fake,
		UnsettledAfter: time.Hour,
		Interval:       5 * time.Millisecond,
	})
	runner.Start(context.Background())
	time.Sleep(20 * time.Millisecond)

	started := time.Now()
	runner.Stop()
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("Stop 必须有界，实际等待 %s", elapsed)
	}
	// 幂等：重复 Stop 不阻塞、不 panic。
	runner.Stop()
}

// TestRunOnceReportsCostGapWithoutRepair 钉住成本缺口那一步：计数 + 告警，但不碰任何行。
func TestRunOnceReportsCostGapWithoutRepair(t *testing.T) {
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	fake := newFakeStore()
	fake.gapRows = []store.CostGapRequest{
		{ID: 11, CreatedAt: old, Reason: store.CostGapWriteFailed},
		{ID: 12, CreatedAt: old.Add(time.Second), Reason: store.CostGapWriteFailed, OnlyLosers: true},
		{ID: 13, CreatedAt: old.Add(2 * time.Second), Reason: store.CostGapNoUsage},
	}
	var logs strings.Builder
	runner, err := New(Options{
		Store:          fake,
		Logger:         logx.New(&logs),
		UnsettledAfter: time.Hour,
		CostGapAfter:   time.Hour,
		Now:            func() time.Time { return time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("构造巡检失败: %v", err)
	}

	result, err := runner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("巡检轮次报错: %v", err)
	}
	if result.CostGapFound != 3 {
		t.Fatalf("应扫到 3 行成本缺口，实际 %d", result.CostGapFound)
	}
	if result.CostGapByReason[store.CostGapWriteFailed] != 2 || result.CostGapByReason[store.CostGapNoUsage] != 1 {
		t.Fatalf("缺口必须按可证事实分开计数，实际 %+v", result.CostGapByReason)
	}
	if result.CostGapOnlyLosers != 1 {
		t.Fatalf("「只有输家成本已写」的行应单独计数，实际 %d", result.CostGapOnlyLosers)
	}
	if result.Repaired != 0 || result.Found != 0 {
		t.Fatalf("成本缺口不得触发补写，实际 %+v", result)
	}
	if calls, _, _ := fake.snapshot(); len(calls) != 0 {
		t.Fatalf("成本缺口阶段不得调用 RepairUnsettled，实际 %d 次", len(calls))
	}
	log := logs.String()
	if !strings.Contains(log, "patrol_cost_gap_found") || !strings.Contains(log, "\"found\":3") {
		t.Fatalf("应发出带行数的结构化告警，实际日志: %s", log)
	}
	if !strings.Contains(log, "sampleIds") && !strings.Contains(log, "samples") {
		t.Fatalf("告警应带样本 id，实际日志: %s", log)
	}
	if !strings.Contains(log, "byReason") || !strings.Contains(log, "onlyLosers") {
		t.Fatalf("告警应带分类计数与输家标记，实际日志: %s", log)
	}
}

// TestRunOnceCostGapPagesBounded 钉住成本缺口扫描与未终态扫描同一套上界：批量 × 单轮总行数。
func TestRunOnceCostGapPagesBounded(t *testing.T) {
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	fake := newFakeStore()
	for i := int64(1); i <= 5; i++ {
		fake.gapRows = append(fake.gapRows, store.CostGapRequest{ID: i, CreatedAt: old.Add(time.Duration(i) * time.Second)})
	}
	runner := newPatrol(t, Options{
		Store:           fake,
		UnsettledAfter:  time.Hour,
		CostGapAfter:    time.Hour,
		BatchSize:       2,
		MaxRowsPerRound: 3,
		Now:             func() time.Time { return time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC) },
	})

	result, err := runner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("巡检轮次报错: %v", err)
	}
	if result.CostGapFound != 3 {
		t.Fatalf("单轮总行数上限 3 应生效，实际 %d", result.CostGapFound)
	}
	if len(fake.gapCalls) != 2 {
		t.Fatalf("应分两页取（3 行 / 每页 2），实际 %d 页", len(fake.gapCalls))
	}
	if fake.gapCalls[1].after.ID != 2 {
		t.Fatalf("第二页游标应停在上一页最后一行 id=2，实际 %d", fake.gapCalls[1].after.ID)
	}
	if fake.gapCalls[1].limit != 1 {
		t.Fatalf("第二页批量应被剩余额度收窄到 1，实际 %d", fake.gapCalls[1].limit)
	}
}

// TestRunOnceSkipsCostGapWhenStoreLacksCapability：存储没实现可选接口时跳过该阶段，不报错。
func TestRunOnceSkipsCostGapWhenStoreLacksCapability(t *testing.T) {
	fake := newFakeStore()
	runner := newPatrol(t, Options{Store: unsettledOnlyStore{inner: fake}, UnsettledAfter: time.Hour})

	result, err := runner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("巡检轮次报错: %v", err)
	}
	if result.CostGapFound != 0 {
		t.Fatalf("缺能力时不得报缺口，实际 %d", result.CostGapFound)
	}
}

// TestRunOnceCostGapScanFailureDoesNotFailRound：扫描查询失败只告警，不把整轮判死。
func TestRunOnceCostGapScanFailureDoesNotFailRound(t *testing.T) {
	fake := newFakeStore()
	fake.gapErr = errors.New("库连接断了")
	var logs strings.Builder
	runner, err := New(Options{
		Store:          fake,
		Logger:         logx.New(&logs),
		UnsettledAfter: time.Hour,
	})
	if err != nil {
		t.Fatalf("构造巡检失败: %v", err)
	}

	result, err := runner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("扫描失败不应让整轮报错: %v", err)
	}
	if result.CostGapFound != 0 {
		t.Fatalf("扫描失败时缺口计数应为 0，实际 %d", result.CostGapFound)
	}
	if !strings.Contains(logs.String(), "patrol_cost_gap_scan_failed") {
		t.Fatalf("扫描失败应有结构化告警，实际日志: %s", logs.String())
	}
}

// TestRunOnceCostGapExpectedOnlyStaysQuiet：纯「非计费」「无用量」这类设计性空值不得每轮
// Warn（否则真缺口被淹掉），但计数必须如实返回，降到 debug 后仍能查到同一条结构化事实。
func TestRunOnceCostGapExpectedOnlyStaysQuiet(t *testing.T) {
	previousLevel := logx.CurrentLevel()
	if !logx.SetLevel(string(logx.LevelInfo)) {
		t.Fatalf("设置 info 日志级别失败: %s", previousLevel)
	}
	t.Cleanup(func() { logx.SetLevel(previousLevel) })

	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	fake := newFakeStore()
	fake.gapRows = []store.CostGapRequest{
		{ID: 21, CreatedAt: old, Reason: store.CostGapNonBillable},
		{ID: 22, CreatedAt: old.Add(time.Second), Reason: store.CostGapNoUsage},
	}
	var logs strings.Builder
	runner, err := New(Options{
		Store:          fake,
		Logger:         logx.New(&logs),
		UnsettledAfter: time.Hour,
		CostGapAfter:   time.Hour,
		Now:            func() time.Time { return fakeStoreNow },
	})
	if err != nil {
		t.Fatalf("构造巡检失败: %v", err)
	}

	result, err := runner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("巡检轮次报错: %v", err)
	}
	if result.CostGapFound != 2 || result.CostGapByReason[store.CostGapNonBillable] != 1 ||
		result.CostGapByReason[store.CostGapNoUsage] != 1 {
		t.Fatalf("设计性空值仍须按分类计数，实际 %+v", result)
	}
	if strings.Contains(logs.String(), "patrol_cost_gap_found") {
		t.Fatalf("纯预期缺口在 info 级别不得告警，实际日志: %s", logs.String())
	}

	logs.Reset()
	if !logx.SetLevel(string(logx.LevelDebug)) {
		t.Fatal("设置 debug 日志级别失败")
	}
	if _, err := runner.RunOnce(context.Background()); err != nil {
		t.Fatalf("巡检轮次报错: %v", err)
	}
	log := logs.String()
	if !strings.Contains(log, `"level":"debug"`) || !strings.Contains(log, "patrol_cost_gap_found") {
		t.Fatalf("降级后仍应保留同一条结构化事实，实际日志: %s", log)
	}
	if !strings.Contains(log, "byReason") || !strings.Contains(log, "samples") || !strings.Contains(log, `"found":2`) {
		t.Fatalf("降级日志应保留行数、分类计数与样本，实际日志: %s", log)
	}
}

// TestRunOnceCostGapAlertWorthyStaysWarn：疑似写失败、缺价、未知分类、只有输家成本，以及
// 预期与异常混在同一批里，都仍须 Warn——降噪不得把少账线索一起降掉。
func TestRunOnceCostGapAlertWorthyStaysWarn(t *testing.T) {
	previousLevel := logx.CurrentLevel()
	if !logx.SetLevel(string(logx.LevelInfo)) {
		t.Fatalf("设置 info 日志级别失败: %s", previousLevel)
	}
	t.Cleanup(func() { logx.SetLevel(previousLevel) })

	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		rows []store.CostGapRequest
	}{
		{name: "疑似写失败", rows: []store.CostGapRequest{
			{ID: 31, CreatedAt: old, Reason: store.CostGapWriteFailed},
		}},
		{name: "缺价", rows: []store.CostGapRequest{
			{ID: 41, CreatedAt: old, Reason: store.CostGapPendingPrice},
		}},
		{name: "未知分类", rows: []store.CostGapRequest{
			{ID: 51, CreatedAt: old, Reason: store.CostGapUnknown},
		}},
		{name: "只有输家成本", rows: []store.CostGapRequest{
			{ID: 61, CreatedAt: old, Reason: store.CostGapWriteFailed, OnlyLosers: true},
		}},
		{name: "预期与异常混合", rows: []store.CostGapRequest{
			{ID: 71, CreatedAt: old, Reason: store.CostGapNoUsage},
			{ID: 72, CreatedAt: old.Add(time.Second), Reason: store.CostGapWriteFailed},
		}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			fake := newFakeStore()
			fake.gapRows = testCase.rows
			var logs strings.Builder
			runner, err := New(Options{
				Store:          fake,
				Logger:         logx.New(&logs),
				UnsettledAfter: time.Hour,
				CostGapAfter:   time.Hour,
				Now:            func() time.Time { return fakeStoreNow },
			})
			if err != nil {
				t.Fatalf("构造巡检失败: %v", err)
			}
			if _, err := runner.RunOnce(context.Background()); err != nil {
				t.Fatalf("巡检轮次报错: %v", err)
			}
			log := logs.String()
			if !strings.Contains(log, `"level":"warn"`) || !strings.Contains(log, "patrol_cost_gap_found") {
				t.Fatalf("应仍按 warn 告警，实际日志: %s", log)
			}
		})
	}
}

// TestNewRejectsZeroThreshold：阈值为 0 会把刚开行的请求当成丢失，必须在构造期拒绝。
func TestNewRejectsZeroThreshold(t *testing.T) {
	if _, err := New(Options{Store: newFakeStore(), UnsettledAfter: 0}); err == nil {
		t.Fatal("阈值为 0 必须被拒绝")
	}
	if _, err := New(Options{UnsettledAfter: time.Hour}); err == nil {
		t.Fatal("缺存储必须被拒绝")
	}
}
