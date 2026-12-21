# Lane B 回放收尾：根因、最窄方案、边界与验收

基线：分支 `manager/v6/worker/d4ebd38f18b4fdb4/8abfd09a6c1f061a`，HEAD `217e1cbd06b3bf000ad78a2172258b859083f8fe`。设计依据：`docs/astra-audit-design.md` B 节与 `/tmp/cch-astra-core-audit.task-1.md` 第 1、6 项、`/tmp/cch-astra-audit/summary.md`。

## 根因

1. `go/internal/replay/spool.go` 的 `CompleteAndPersist` 在把终态作业投递进 `ops`（容量 64）之前，已持锁置 `terminal=true`，并把 `pending` 收成尾批、把 `batchBytes` 计入 `queuedBytes`。
2. 投递 select 若因队列已满且 `ctx.Done()`/`s.done` 先返回，当前只返回错误：没有归还 `batchBytes`，没有登记清理，也没有释放 spool。此后 `terminal=true` 使 `Observe` 忽略后续正文、重复 `CompleteAndPersist` 静默返回 nil；`aborting` 仍为 false，心跳继续续租；写入链恢复后也不会退出，持续占用 goroutine、owner 租约与并发 spool 名额。真实 Redis 阻塞或队列满时，该条路径会留下无法自愈的活跃 spool。
3. 反之，尾批作业一旦成功放入 `ops`，它已是合法终态：调用方取消/超时只能停止等待，不能当作放弃持久化，也不能删除已受理的终态。当前 `finalize` 直接使用调用方 `ctx`，调用方取消会连带取消已入队作业的 Redis/PG 调用，导致已受理终态无法完成。
4. 既有清理通路是 `requestCleanup(reason, deleteEntry)` 置位 + 唤醒写入链，由写入链在作业/tick 边界执行 `maybeCleanup()`：按 `deleteEntry` 走 `AbortOwned`/`ReleaseOwner`，再走幂等 `release()`（取消 spool ctx、关闭 stopCh、归还并发名额、回调 `OnTerminal`）。本修复复用该通路，不新建后台回收系统。

## 最窄方案

1. **尚未投递的失败**：在 `CompleteAndPersist` 首个 select 进入 `ctx.Done()` 或 `s.done` 分支时，调用新增的内部方法（如 `abortUnqueued`）：
   - 归还本次收集的 `batchBytes`（`unreserve`）；
   - 置 `aborting=true`、`notifyInactiveLocked()` 一次、清空 pending（幂等，重复调用无副作用）；
   - 调用既有 `requestCleanup(reason, true)`，由写入链恢复后执行既有 `AbortOwned`/`ReleaseOwner` 清理并 `release()` 退出。
   重复调用受 `terminal`、`cleanupRequested`、`released` 保护，幂等。
2. **已投递后调用方取消/超时**：首个 select 成功投递后，尾批与持久化作业以 spool 生命周期 `s.ctx` 执行（仅 `release()` 取消），不再受调用方等待 ctx 撤销；调用方仍可在等待 `done` 时返回 `ctx.Err()`，但队列作业继续合法持久化，不触发清理/误删。保留既有 `DiscardOwned`（durable winner 冲突）、`AbortOwned`、`CompleteOwned`、`ReleaseOwner` 与全局 `withDurablePersistence` 串行语义，不改 Lua/键形制/owner token fencing。
3. **测试缝**：仅新增 `Store` 内部未导出持久化注入点（nil 时走真实 PG 的 `PersistCompleted`），用于离线验证已受理终态确实落库；其余 Redis 命令由测试内嵌 `redis.UniversalClient` 的 EFSHA 替身执行与既有 Lua 等价的最小状态机。生产装配不变。
4. **性能第 6 项**：新增身份推导与 spool 终态读取/持久化的窄 benchmark（离线、不连真 Redis/PG）。只测量并记录 B/op、ns/op、分配量；在没有明确收益证据前不扩大改造范围，不改变字节级身份一致性、owner 校验与持久化串行保护。

## 边界

- 只改 `go/internal/replay/**` 与本报 `reference/astra-lane-b.md`；不触碰 `dataplane`、`convert`、`ws`、UI 或其他工作树/原仓。
- 不新增后台回收系统，不改变 `Spool`/`Store` 对外接口语义，不改 Node 对齐的 Redis 键形制、Lua 脚本、TTL 与 owner 语义。
- 不访问真实 PostgreSQL/Redis/上游；只跑 `go/internal/replay` 定向测试与 benchmark。
- 旧审计用例是旧缺陷的复现证据，不把其“未释放/未清理”断言带入新回归；新测试断言修复后的状态。

## 定向验收

- 离线真实 `Spool`（真实 writer goroutine 与容量 64 的 `ops` 队列）：
  - 队列已满且终态尚未投递时，ctx 取消与超时均返回 ctx 错误、立即幂等登记清理；恢复 writer 后写入链退出，释放 owner、并发 spool 名额与本地字节，热层不残留 owning/chunks，重复完成调用幂等。
  - 终态作业已投递后调用方取消：等待方得到 ctx 错误，但作业继续完成持久化并置 completed，不写 aborted、不误删已受理终态。
- `go test -timeout 120s ./internal/replay` 通过；相关 `go vet ./internal/replay` 与 `gofmt -l go/internal/replay` 干净。
- 窄 benchmark 记录身份推导与持久化路径的实测数据，并在本文件补充结果与是否需要后续优化的结论。

## 实施记录与实测结果

- 代码：`go/internal/replay/spool.go` 的 `CompleteAndPersist` 在首个 select 的 `ctx.Done()`/`s.done` 分支调用 `abortUnqueued(batchBytes, "complete_not_enqueued")`；`abortUnqueued` 归还尾批预算、置 `aborting`、触发一次 `OnInactive`、清空 pending，并复用 `requestCleanup(reason, true)` 由写入链执行既有 `AbortOwned`/`ReleaseOwner` 清理与 `release()`。已成功投递的 `finalize` 改用 spool 生命周期 `s.ctx` 执行，调用方取消只停止等待。
- `go/internal/replay/store.go`：仅新增未导出 `persistCompleted` 测试注入点（nil 时走原 PG 路径），未改变生产行为与接口。
- 回归：`go/internal/replay/spool_complete_test.go` 用内嵌 `redis.UniversalClient` 的脚本替身跑真实 `Spool` 写入链与真实容量 64 的 `ops` 队列，覆盖取消/超时未入队清理、恢复 writer 后释放 owner/并发名额/响应块、幂等重复完成，以及已入队取消仍持久化 completed 不误删。
- 第 6 项窄 benchmark：`go/internal/replay/replay_bench_test.go`（`BenchmarkDeriveIdentity`、`BenchmarkSpoolReadAllOwned`）。离线执行：

```text
cd go && go test -timeout 120s -count=1 -bench 'BenchmarkDeriveIdentity|BenchmarkSpoolReadAllOwned' -benchmem -run '^$' ./internal/replay

BenchmarkDeriveIdentity/small-1KiB-16      81181   14073 ns/op    13869 B/op   79 allocs/op
BenchmarkDeriveIdentity/large-16KiB-16      7736  161816 ns/op   177228 B/op   83 allocs/op
BenchmarkSpoolReadAllOwned/chunk-64KiB-16   5694  226422 ns/op 4631.07 MB/s 2116329 B/op 48 allocs/op
BenchmarkSpoolReadAllOwned/chunk-4KiB-16    2671  422282 ns/op 2483.12 MB/s 3182081 B/op 572 allocs/op
```

- 结论：窄测确认细碎 chunk 会增加收尾重建的分配与约 1.9 倍耗时，但本轮目标是收尾回收缺口；第 6 项只保留可复跑基线与定量数据，不做会触及字节级身份一致性、owner 校验或持久化串行保护的扩改。
