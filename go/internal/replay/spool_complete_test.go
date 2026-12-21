package replay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

var (
	testHashCompareDelete = redis.NewScript(luaCompareDelete).Hash()
	testHashHeartbeat     = redis.NewScript(luaHeartbeatOwned).Hash()
	testHashWriteOwned    = redis.NewScript(luaWriteOwned).Hash()
	testHashAbortOwned    = redis.NewScript(luaAbortOwned).Hash()
	testHashDiscardOwned  = redis.NewScript(luaDiscardOwned).Hash()
	testHashCompleteOwned = redis.NewScript(luaCompleteOwned).Hash()
	testHashReadOwned     = redis.NewScript(luaReadOwned).Hash()
)

// scriptTestRedis 是回放写入链的内存 Redis 替身：只实现本包 spool 用到的脚本，
// 语义按 store.go 的 Lua 对齐（owner fencing、LIST 追加/分页读取、meta 状态与释放）。
// 未实现的命令经内嵌 nil 接口 panic，避免测试悄悄绕过真实语义。
type scriptTestRedis struct {
	redis.UniversalClient

	mu      sync.Mutex
	strings map[string]string
	lists   map[string][]string

	blockWrites    chan struct{}
	writeStarted   chan struct{}
	writeStartOnce sync.Once
}

func newScriptTestRedis(blockWrites bool) *scriptTestRedis {
	client := &scriptTestRedis{
		strings: map[string]string{},
		lists:   map[string][]string{},
	}
	if blockWrites {
		client.blockWrites = make(chan struct{})
		client.writeStarted = make(chan struct{})
	}
	return client
}

func (r *scriptTestRedis) Close() error { return nil }

func (r *scriptTestRedis) unblockWrites() {
	if r.blockWrites == nil {
		return
	}
	select {
	case <-r.blockWrites:
	default:
		close(r.blockWrites)
	}
}

func (r *scriptTestRedis) SetNX(ctx context.Context, key string, value any, _ time.Duration) *redis.BoolCmd {
	cmd := redis.NewBoolCmd(ctx)
	r.mu.Lock()
	if _, exists := r.strings[key]; exists {
		cmd.SetVal(false)
	} else {
		r.strings[key] = fmt.Sprint(value)
		cmd.SetVal(true)
	}
	r.mu.Unlock()
	return cmd
}

func (r *scriptTestRedis) EvalSha(ctx context.Context, sha1 string, keys []string, args ...any) *redis.Cmd {
	switch sha1 {
	case testHashWriteOwned:
		return r.evalWriteOwned(ctx, keys, args)
	case testHashAbortOwned:
		return r.evalAbortOwned(ctx, keys, args)
	case testHashDiscardOwned:
		return r.evalDiscardOwned(ctx, keys, args)
	case testHashCompleteOwned:
		return r.evalCompleteOwned(ctx, keys, args)
	case testHashHeartbeat:
		return r.evalHeartbeat(ctx, keys, args)
	case testHashReadOwned:
		return r.evalReadOwned(ctx, keys, args)
	case testHashCompareDelete:
		return r.evalCompareDelete(ctx, keys, args)
	default:
		return newScriptCmd(ctx, nil, fmt.Errorf("scriptTestRedis: 未支持的脚本 %s", sha1))
	}
}

func (r *scriptTestRedis) evalWriteOwned(ctx context.Context, keys []string, args []any) *redis.Cmd {
	if r.blockWrites != nil {
		r.writeStartOnce.Do(func() { close(r.writeStarted) })
		select {
		case <-r.blockWrites:
		case <-ctx.Done():
			return newScriptCmd(ctx, nil, ctx.Err())
		}
	}
	if err := ctx.Err(); err != nil {
		return newScriptCmd(ctx, nil, err)
	}
	if len(keys) < 3 || len(args) < 4 {
		return newScriptCmd(ctx, nil, errors.New("scriptTestRedis: write_owned 参数不足"))
	}
	token := fmt.Sprint(args[0])
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.strings[keys[0]] != token {
		return newScriptCmd(ctx, int64(-1), nil)
	}
	if len(args) > 4 {
		list := r.lists[keys[2]]
		for _, value := range args[4:] {
			list = append(list, fmt.Sprint(value))
		}
		r.lists[keys[2]] = list
	}
	r.strings[keys[1]] = fmt.Sprint(args[3])
	return newScriptCmd(ctx, int64(len(r.lists[keys[2]])), nil)
}

func (r *scriptTestRedis) evalAbortOwned(ctx context.Context, keys []string, args []any) *redis.Cmd {
	if len(keys) < 3 || len(args) < 3 {
		return newScriptCmd(ctx, nil, errors.New("scriptTestRedis: abort_owned 参数不足"))
	}
	token := fmt.Sprint(args[0])
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.strings[keys[0]] != token {
		return newScriptCmd(ctx, int64(0), nil)
	}
	r.strings[keys[1]] = fmt.Sprint(args[2])
	delete(r.lists, keys[2])
	delete(r.strings, keys[0])
	return newScriptCmd(ctx, int64(1), nil)
}

func (r *scriptTestRedis) evalDiscardOwned(ctx context.Context, keys []string, args []any) *redis.Cmd {
	if len(keys) < 3 || len(args) < 1 {
		return newScriptCmd(ctx, nil, errors.New("scriptTestRedis: discard_owned 参数不足"))
	}
	token := fmt.Sprint(args[0])
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.strings[keys[0]] != token {
		return newScriptCmd(ctx, int64(0), nil)
	}
	delete(r.strings, keys[1])
	delete(r.lists, keys[2])
	delete(r.strings, keys[0])
	return newScriptCmd(ctx, int64(1), nil)
}

func (r *scriptTestRedis) evalCompleteOwned(ctx context.Context, keys []string, args []any) *redis.Cmd {
	if len(keys) < 3 || len(args) < 3 {
		return newScriptCmd(ctx, nil, errors.New("scriptTestRedis: complete_owned 参数不足"))
	}
	token := fmt.Sprint(args[0])
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.strings[keys[0]] != token {
		return newScriptCmd(ctx, int64(0), nil)
	}
	r.strings[keys[1]] = fmt.Sprint(args[2])
	delete(r.strings, keys[0])
	return newScriptCmd(ctx, int64(1), nil)
}

func (r *scriptTestRedis) evalHeartbeat(ctx context.Context, keys []string, args []any) *redis.Cmd {
	if len(keys) < 3 || len(args) < 4 {
		return newScriptCmd(ctx, nil, errors.New("scriptTestRedis: heartbeat 参数不足"))
	}
	token := fmt.Sprint(args[0])
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.strings[keys[0]] != token {
		return newScriptCmd(ctx, int64(0), nil)
	}
	if _, exists := r.strings[keys[1]]; !exists {
		return newScriptCmd(ctx, int64(0), nil)
	}
	return newScriptCmd(ctx, int64(1), nil)
}

func (r *scriptTestRedis) evalReadOwned(ctx context.Context, keys []string, args []any) *redis.Cmd {
	if len(keys) < 2 || len(args) < 3 {
		return newScriptCmd(ctx, nil, errors.New("scriptTestRedis: read_owned 参数不足"))
	}
	token := fmt.Sprint(args[0])
	from := scriptArgInt(args[1])
	to := scriptArgInt(args[2])
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.strings[keys[0]] != token {
		return newScriptCmd(ctx, []any{int64(0)}, nil)
	}
	list := r.lists[keys[1]]
	values := make([]any, 0, len(list))
	if from < 0 {
		from = int64(len(list)) + from
	}
	if to < 0 {
		to = int64(len(list)) + to
	}
	if from < 0 {
		from = 0
	}
	if to >= int64(len(list)) {
		to = int64(len(list)) - 1
	}
	for index := from; index <= to && index < int64(len(list)); index++ {
		values = append(values, list[index])
	}
	return newScriptCmd(ctx, []any{int64(1), values}, nil)
}

func (r *scriptTestRedis) evalCompareDelete(ctx context.Context, keys []string, args []any) *redis.Cmd {
	if len(keys) < 1 || len(args) < 1 {
		return newScriptCmd(ctx, nil, errors.New("scriptTestRedis: compare_delete 参数不足"))
	}
	token := fmt.Sprint(args[0])
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.strings[keys[0]] != token {
		return newScriptCmd(ctx, int64(0), nil)
	}
	delete(r.strings, keys[0])
	return newScriptCmd(ctx, int64(1), nil)
}

func newScriptCmd(ctx context.Context, value any, err error) *redis.Cmd {
	cmd := redis.NewCmd(ctx)
	if err != nil {
		cmd.SetErr(err)
	} else {
		cmd.SetVal(value)
	}
	return cmd
}

func scriptArgInt(value any) int64 {
	switch typed := value.(type) {
	case int64:
		return typed
	case int:
		return int64(typed)
	default:
		return 0
	}
}

func (r *scriptTestRedis) metaOf(t *testing.T, replayID string) *Meta {
	t.Helper()
	r.mu.Lock()
	raw, exists := r.strings[metaKey(replayID)]
	r.mu.Unlock()
	if !exists {
		return nil
	}
	var meta Meta
	if err := json.Unmarshal([]byte(raw), &meta); err != nil {
		t.Fatalf("解析 meta 失败: %v", err)
	}
	return &meta
}

func (r *scriptTestRedis) hasKey(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, exists := r.strings[key]
	return exists
}

func (r *scriptTestRedis) chunksOf(replayID string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.lists[chunksKey(replayID)]...)
}

func (r *scriptTestRedis) seedChunks(replayID string, chunks []string) {
	r.mu.Lock()
	r.lists[chunksKey(replayID)] = append([]string(nil), chunks...)
	r.mu.Unlock()
}

func newScriptTestStore(t *testing.T, client redis.UniversalClient) *Store {
	t.Helper()
	storeInstance, err := NewStore(StoreOptions{Redis: client, TTL: time.Minute})
	if err != nil {
		t.Fatalf("构造存储失败: %v", err)
	}
	return storeInstance
}

func waitWriteStarted(t *testing.T, client *scriptTestRedis) {
	t.Helper()
	select {
	case <-client.writeStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("写入链未进入首个写作业")
	}
}

func waitSpoolDone(t *testing.T, spool *Spool) {
	t.Helper()
	select {
	case <-spool.done:
	case <-time.After(2 * time.Second):
		t.Fatal("spool 写入链未在期限内退出")
	}
}

func waitQueuedOps(t *testing.T, spool *Spool, expected int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(spool.ops) >= expected {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("终态作业未在期限内入队，当前队列长度 %d", len(spool.ops))
}

// TestSpoolCompleteQueueFullCancelCleansUp：队列已满且终态尚未投递时，调用方取消/超时
// 必须幂等走既有 abort/cleanup/release 通路；恢复 writer 后释放 owner、并发名额并退出。
func TestSpoolCompleteQueueFullCancelCleansUp(t *testing.T) {
	cases := []struct {
		name    string
		newCtx  func() (context.Context, context.CancelFunc)
		wantErr error
	}{
		{
			name: "取消",
			newCtx: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, cancel
			},
			wantErr: context.Canceled,
		},
		{
			name: "超时",
			newCtx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 20*time.Millisecond)
			},
			wantErr: context.DeadlineExceeded,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := newScriptTestRedis(true)
			storeInstance := newScriptTestStore(t, client)
			identity := fixtureIdentity()
			const token = "owner-token"
			ctx := context.Background()
			if !storeInstance.TryClaimOwner(ctx, identity.ReplayID, token) {
				t.Fatal("claim 失败")
			}

			baselineSpools := ActiveSpoolCount()
			var inactiveCalls atomic.Int64
			var terminalCalls atomic.Int64
			spool := NewSpool(
				storeInstance, identity, token, 200,
				map[string]string{"content-type": "text/event-stream"}, DeliveryStream,
				SpoolOptions{
					MaxConcurrentSpools: 4,
					HeartbeatInterval:   time.Hour,
					OnInactive:          func() { inactiveCalls.Add(1) },
					OnTerminal:          func() { terminalCalls.Add(1) },
				},
			)
			if spool == nil {
				t.Fatal("spool 创建失败")
			}
			t.Cleanup(func() {
				client.unblockWrites()
				if !spool.IsReleased() {
					spool.Abort("test_cleanup")
				}
				select {
				case <-spool.done:
				case <-time.After(time.Second):
				}
			})

			waitWriteStarted(t, client)
			spool.Observe([]byte("data: pending\n\n"))
			for len(spool.ops) < cap(spool.ops) {
				spool.ops <- spoolOp{fn: func() {}}
			}
			if len(spool.ops) != cap(spool.ops) {
				t.Fatalf("队列未压满: %d/%d", len(spool.ops), cap(spool.ops))
			}

			completeCtx, cancel := tc.newCtx()
			defer cancel()
			err := spool.CompleteAndPersist(completeCtx, 9)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("终态投递应返回 %v，实际 %v", tc.wantErr, err)
			}

			spool.mu.Lock()
			terminal := spool.terminal
			aborting := spool.aborting
			cleanupRequested := spool.cleanupRequested
			spool.mu.Unlock()
			if !terminal || !aborting || !cleanupRequested {
				t.Fatalf("未登记清理：terminal=%v aborting=%v cleanup=%v", terminal, aborting, cleanupRequested)
			}
			if spool.IsReleased() {
				t.Fatal("writer 尚未恢复，不应提前释放")
			}
			if held := spool.HeldBytes(); held != 0 {
				t.Fatalf("未投递尾批应归还预算，实际持有 %d", held)
			}
			if err := spool.CompleteAndPersist(context.Background(), 9); err != nil {
				t.Fatalf("重复终态调用应幂等返回 nil: %v", err)
			}
			if ActiveSpoolCount() != baselineSpools+1 {
				t.Fatalf("恢复前仍应占用并发名额，当前 %d", ActiveSpoolCount())
			}

			client.unblockWrites()
			waitSpoolDone(t, spool)
			if !spool.IsReleased() {
				t.Fatal("清理后 spool 应已释放")
			}
			if ActiveSpoolCount() != baselineSpools {
				t.Fatalf("清理后应归还并发名额，当前 %d", ActiveSpoolCount())
			}
			if inactiveCalls.Load() != 1 || terminalCalls.Load() != 1 {
				t.Fatalf("回调次数不对：inactive=%d terminal=%d", inactiveCalls.Load(), terminalCalls.Load())
			}
			if client.hasKey(ownerKey(identity.ReplayID)) {
				t.Fatal("清理后 owner 租约应已释放")
			}
			if chunks := client.chunksOf(identity.ReplayID); len(chunks) != 0 {
				t.Fatalf("清理后不应残留响应块: %v", chunks)
			}
			meta := client.metaOf(t, identity.ReplayID)
			if meta == nil || meta.Status != MetaAborted || meta.AbortReason != "complete_not_enqueued" {
				t.Fatalf("热层应留下 aborted 终态，实际 %+v", meta)
			}
		})
	}
}

// TestSpoolCompleteAcceptedCancelStillPersists：终态作业已入队后调用方取消，只停止等待，
// 已受理作业必须继续持久化并置 completed，不得误删或写 aborted。
func TestSpoolCompleteAcceptedCancelStillPersists(t *testing.T) {
	client := newScriptTestRedis(true)
	storeInstance := newScriptTestStore(t, client)
	identity := fixtureIdentity()
	const token = "owner-token"
	ctx := context.Background()
	if !storeInstance.TryClaimOwner(ctx, identity.ReplayID, token) {
		t.Fatal("claim 失败")
	}

	var persistedMu sync.Mutex
	var persistedRows []PersistedRow
	storeInstance.persistCompleted = func(persistCtx context.Context, row PersistedRow) (PersistResult, error) {
		if err := persistCtx.Err(); err != nil {
			return "", err
		}
		persistedMu.Lock()
		persistedRows = append(persistedRows, row)
		persistedMu.Unlock()
		return PersistWritten, nil
	}

	baselineSpools := ActiveSpoolCount()
	var terminalCalls atomic.Int64
	spool := NewSpool(
		storeInstance, identity, token, 200,
		map[string]string{"content-type": "text/event-stream"}, DeliveryStream,
		SpoolOptions{
			MaxConcurrentSpools: 4,
			HeartbeatInterval:   time.Hour,
			OnTerminal:          func() { terminalCalls.Add(1) },
		},
	)
	if spool == nil {
		t.Fatal("spool 创建失败")
	}
	t.Cleanup(func() {
		client.unblockWrites()
		if !spool.IsReleased() {
			spool.Abort("test_cleanup")
		}
		select {
		case <-spool.done:
		case <-time.After(time.Second):
		}
	})

	waitWriteStarted(t, client)
	payload := "data: accepted\n\n"
	spool.Observe([]byte(payload))

	completeCtx, cancel := context.WithCancel(context.Background())
	resultCh := make(chan error, 1)
	go func() {
		resultCh <- spool.CompleteAndPersist(completeCtx, 42)
	}()
	waitQueuedOps(t, spool, 1)
	cancel()
	select {
	case err := <-resultCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("调用方取消应返回 context.Canceled，实际 %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("调用方取消后 CompleteAndPersist 未返回")
	}

	if spool.IsReleased() {
		t.Fatal("已入队终态不应因调用方取消提前释放")
	}
	spool.mu.Lock()
	cleanupRequested := spool.cleanupRequested
	spool.mu.Unlock()
	if cleanupRequested {
		t.Fatal("已入队终态不得登记清理")
	}

	client.unblockWrites()
	waitSpoolDone(t, spool)
	if !spool.IsReleased() {
		t.Fatal("持久化完成后 spool 应已释放")
	}
	if ActiveSpoolCount() != baselineSpools {
		t.Fatalf("完成后应归还并发名额，当前 %d", ActiveSpoolCount())
	}
	if terminalCalls.Load() != 1 {
		t.Fatalf("OnTerminal 应回调一次，实际 %d", terminalCalls.Load())
	}
	persistedMu.Lock()
	rows := append([]PersistedRow(nil), persistedRows...)
	persistedMu.Unlock()
	if len(rows) != 1 {
		t.Fatalf("已受理终态应恰好持久化一次，实际 %d", len(rows))
	}
	if rows[0].Payload != payload || rows[0].ByteSize != int64(len(payload)) {
		t.Fatalf("持久正文不一致: %+v", rows[0])
	}
	meta := client.metaOf(t, identity.ReplayID)
	if meta == nil || meta.Status != MetaCompleted {
		t.Fatalf("热层终态应为 completed，实际 %+v", meta)
	}
	if client.hasKey(ownerKey(identity.ReplayID)) {
		t.Fatal("completed 后 owner 租约应已释放")
	}
	if chunks := client.chunksOf(identity.ReplayID); len(chunks) == 0 {
		t.Fatal("completed 后热层响应块应保留")
	}
}
