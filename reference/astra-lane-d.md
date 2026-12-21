# Lane D：性能先测后改（Astra 性能八项）

基线：`217e1cbd06b3bf000ad78a2172258b859083f8fe`（隔离分支 `manager/v6/worker/de713932fb5c9580/8abfd09a6c1f061a`）。
范围：仅 `gate/budget*`、`forward/**`、`dataplane/**`、`ingress/**`、`pctx/**`、`guard/**`、`store/**` 与本文档；不碰 classify、convert、replay、ws、upws、UI，不访问真实 PG/Redis/上游，不做生产测量。

## 1. 根因与最窄方案

### 第 7 项（预算锁内 LoadEnv，本次实施）
- 根因：`gate/budget.go` 的 `DefaultBudget()` 把 `ResolveGlobalPrebufferByteCap` 作为 `resolveLimit` 传入；`Reserve`、`Snapshot`、`drainWaitersLocked` 在 `Budget.mu` 锁内每次调用它，后者执行 `config.LoadEnv(os.LookupEnv)`，遍历 65 条 env 规格并反射赋值。热路径每次预算操作都重复解析进程级不可变配置，且放大锁持有时间。
- 最窄方案：保持 `NewBudget(func() int)` 注入接口与 FIFO 行为不变；`DefaultBudget()` 在单例创建时解析一次全局限额，把固定值闭包交给预算。`ResolveGlobalPrebufferByteCap()` 保留原有按环境解析与非法回退出厂默认的语义，供配置校验与显式读取使用。配置真源仍是 `config.LoadEnv`，启动后 env 不变，符合真实配置生命周期。
- 不变量：有效配置仍生效（默认/自定义合法值）；非法配置仍回退出厂默认；测试注入（`NewBudget` 动态/固定函数）保留；FIFO 不放宽；并发准入不变；不新增缓存失效或跨域 API。
- 定向验收：可重跑 benchmark 展示 before/after；单例后续 env 变化不影响已建限额；保留 `TestResolveGlobalPrebufferByteCap`、FIFO、并发准入、失败释放测试。

### 第 3 项（本地门控排队误开 hedge，本次实施）
- 根因：`gate.Options.OnBudgetWaitStart/End` 已在 `gate/gate.go` 就绪，但 `forward/stream.go` 的 `gateOptions` 没有接线；竞速路径 `forward/hedge.go` 的阈值定时器在拨号前启动，门控 `Reserve` 本地排队期间未暂停，导致本地预算排队时长被算进首字节阈值，误触发备选上游。
- 最窄方案：在 forward 为每次竞速 attempt 增加可暂停阈值计时器（`attemptThreshold`），只在 `Run` 的本地预算等待回调期间暂停并记录剩余时长，等待结束按剩余时长恢复；真实上游慢与硬故障的计时、候选上限、不可重放限制、取消顺序不变。串行路径不启动竞速计时器，不接线暂停（无对象可暂停）。
- 边界：不修改 gate 包既有等待回调语义、不修改选路/重试/熔断/计费判定、不改变硬故障竞速边界。
- 定向验收：受控预算等待复现：Waiting=1 时触发阈值计时器不得增加尝试或启动备选；预算释放后首个尝试可正常完成；无预算等待时阈值到期仍启动备选（真实上游慢保持竞速）。记录 Waiting、尝试数、Select 次数。

### 第 2 项（未知长度/压缩正文预算低估，测量+设计，未改契约）
- 根因：`guard/adapters_body.go` `reservationBytes` 对无编码用 content-length，对压缩带长度只用压缩体，对未知长度申请 0；读取后未按实际解码量补足；0 成本还跳过 `ingress/memory.go` 压力判断。单请求仍有解压上限与并发解压限流，但不能等价为全局解码驻留保护。
- 本次：窄离线量化当前记账与解码量差异（明文/gzip/无长度），保留既有 `TestBodyReservationMatrix` 契约；不改成预占上限或分段租约（会改准入/错误语义，需要单独设计）。

### 第 4 项（诊断快照持有正文树，测量+设计，未改契约）
- 根因：`dataplane/dataplane.go` 先 `captureRequestSnapshot` 把正文树 map 放进请求状态，`guard/adapters_body.go` `ReleaseTree` 只清访问器引用；启用调试工件的大正文长流仍持有完整树直到收尾。另 `session.ResponseArtifacts` 逐字段脱敏/完整 Marshal 后才判 32 KiB 上限。
- 本次：窄离线验证快照引用在 `ReleaseTree` 后仍可达并量化保留对象；不改诊断工件权限/TTL/脱敏/超限删除语义，不做提前生成有界快照的架构改写。

### 第 1、6 项（归 B）
- 第 1 项回放终态投递超时清理、第 6 项回放身份与持久化放大：按分工由 B lane 处理；D 不修改 replay 文件，不做重复实现。

### 第 5、8 项（仅证据清单，不改池/批 SQL）
- 第 5 项：现有指标/证据与缺口见下方第 5 节，不改连接池默认或 Writer 分道。
- 第 8 项：现有指标/证据与缺口见下方第 5 节，不改异步终态队列或批 SQL；不虚报吞吐。

## 2. 改前基准（第 7 项）

命令（基线代码 + 新增 benchmark 夹具后执行，退出码 0）：
`cd go && /root/.local/share/mise/installs/go/1.25.8/bin/go test -run '^$' -bench 'BenchmarkBudget' -benchmem -benchtime=200ms -count=3 -timeout 120s ./internal/gate`

原始摘要（before，Go 1.25.8，i7-12700，12 线程）：
- BenchmarkBudgetDefaultReserveRelease-16：11471 / 10815 / 10507 ns/op，944 B/op，37 allocs/op
- BenchmarkBudgetDefaultSnapshot-16：10417 / 10436 / 10188 ns/op，920 B/op，36 allocs/op
- BenchmarkBudgetInjectedReserveRelease-16（对照）：36.21 / 36.18 / 35.94 ns/op，24 B/op，1 allocs/op

## 3. 改后基准与验证（第 7 项）

同一命令（after，退出码 0）原始摘要：
- BenchmarkBudgetDefaultReserveRelease-16：42.17 / 51.24 / 51.16 ns/op，24 B/op，1 allocs/op
- BenchmarkBudgetDefaultSnapshot-16：14.11 / 13.54 / 13.01 ns/op，0 B/op，0 allocs/op
- BenchmarkBudgetInjectedReserveRelease-16（对照）：39.99 / 40.39 / 38.91 ns/op，24 B/op，1 allocs/op

定向验证：
- `go test -count=1 -timeout 120s ./internal/gate`：退出码 0（含原有 FIFO/并发准入/失败释放/注入用例，新增 `TestDefaultBudgetLimitStaysFixedAfterInit` 与 benchmark）。
- 结论：默认预算 Reserve/Release 约 10.5–11.5 µs/op 降至约 42–51 ns/op（约 220 倍），39 allocs/op 降至 1；Snapshot 约 10.2–10.4 µs/op 降至约 13–14 ns/op，36 allocs/op 降至 0。对照注入组基本持平，说明收益来自移除锁内反复 LoadEnv，不是锁/记账语义变化。
- 局限：这是微基准（单进程、空载、默认 256 MiB 限额、200ms 样本），不代表生产端到端吞吐或尾延迟；未测量真实多核争用与配置失效频率；Result 仅证明默认预算解析生命周期变更。

## 4. 第 3 项受控实验

- 修复前（基线 + 新用例）：`go test -run 'TestHedgeLocalBudgetWaitDoesNotLaunchAlternative' -count=1 -timeout 60s -v ./internal/forward` 退出码 1，失败点：`hedge_budget_wait_test.go:55 本地预算排队期间不应触发备选选路`（受控复现：Waiting=1 时阈值计时器触发备选）。
- 修复后：同一用例与 `TestHedgeThresholdStillLaunchesWhenUpstreamSlow`、`TestHedgeRunGateKeepsInFlightReadBytes` 全部通过（退出码 0）。
  - 本地等待场景：预算 Waiting=1 时触发阈值计时器后 Select 0 次、尝试数 1、胜者仍为首个供应商；预算释放后正常完成。
  - 真实上游慢场景：无本地等待时阈值到期仍调用 Select 1 次并由备选胜出，未改变硬故障/真实慢竞速边界。
- 全 forward 包：`go test -count=1 -timeout 180s ./internal/forward` 退出码 0（10.455s）；`-race` 跑两条新 hedge 用例退出码 0。
- 局限：Controlled 实验使用手动阈值计时器与受控预算占位，未在真实网络/生产并发下测首内容时间和额外连接数；未改变 gate 包既有 Snapshot→Reserve 并发窗口（如其他 goroutine 在两者间抢占预算导致实际排队但未触发回调，仍是既有边界，需后续按负载证据评估）。

## 5. 第 2/4/5/8 项离线测量与缺失证据

### 第 2 项：未知长度与压缩正文成本记账
命令：`go test -run 'TestMeasureBodyBudgetAccounting' -count=1 -timeout 120s -v ./internal/guard`（退出码 0）
- 1 MiB JSON 正文，乘数 3，单请求上限 100 MiB：
  - 明文带长度：wire=1048576 decoded=1048576 activeCost=3145728（= decoded×3）
  - gzip 带长度：wire=1077 decoded=1048576 activeCost=3231（= compressed×3；相对解码后成本仅 0.1%）
  - 明文无长度：wire=1048576 decoded=1048576 activeCost=0
  - gzip 无长度：wire=1077 decoded=1048576 activeCost=0
- 结论：当前契约下未知长度按 0、压缩体按压缩长度记账，读取后未补足；单请求仍有 100 MiB 上限与解压并发限制，但不能作为全局解码驻留保护。未修改 `guard/adapters_body.go`/`ingress` 准入契约（会涉及分段增长租约、压力复核与 413/503 区分，属跨契约设计）。仍待真实大正文/压缩并发负载与堆/GC 证据后再评估。

### 第 4 项：诊断快照持有正文树
命令：`go test -run 'TestMeasureDiagnosticSnapshotRetainsBodyTree' -count=1 -timeout 120s -v ./internal/guard`（退出码 0）
- 512 KiB 正文：`snapshot tree retained: payload=524288 heapDelta=533592`；`ReleaseTree` 后访问器不再返回树，但快照引用的同一 map 仍保留 messages 树。
- 结论：只证明结构持有与离线堆量级，未改诊断工件语义（权限/TTL/脱敏/超限删除）；提前生成有界脱敏快照需另设最小设计与负载证据。仍待真实启用诊断工件的高并发长流驻留测量。

### 第 5 项：Writer 争用（仅列现有指标/缺失证据，未改）
- 现有配置与指标：默认总池 40（Data 31 / Control 8 / Writer 1），Writer outstanding 上限 32；准入统计在 store/ingress 的 Stats/连接池观测面；终态与竞速输家成本走 Writer；可用性投影（`jobs/availproj_consume`）每轮最多 20 批×300 条且事务走 Writer。
- 缺失真实负载证据：投影积压窗口下的 Writer Outstanding、pool admission 拒绝计数、终态条件更新/结算耗时分位、回放收尾耗时；未做真实 PG 测试，未改池默认或批 SQL。

### 第 8 项：异步终态串行队列（仅列现有指标/缺失证据，未改）
- 现有实现与指标：默认 sync 模式；异步队列容量 20,000、批大小 128、间隔 200ms、单 worker 逐项处理，满队列降回同步；可观测 Pending、最老待写时间、降级与失败数（需按现有终态队列/日志指标采集）。
- 缺失真实负载证据：异步部署下的真实 Pending/最老待写时间、满队列降级次数、单条 settle/SQL 等待分布与积压吞吐；未改批 SQL、未虚报吞吐。

## 6. 八项状态

1. 回放完成入队超时清理：归 B，D 未改（未动 replay）。
2. 未知长度/压缩正文预算低估：已离线量化（见上），未改准入契约；仍待真实负载结论。
3. 本地门控排队误开 hedge：已实施并定向验证（受控复现、修复、真实慢回归、forward 全包与 race 通过）。
4. 诊断快照持有正文树：已离线量化（见上），未改诊断契约；仍待真实负载结论。
5. Writer 争用：仅列现有指标与缺失真实负载证据，未改池默认/批 SQL，仍待负载验证。
6. 回放身份与持久化放大：归 B，D 未改。
7. 预算锁内 LoadEnv：已实施构造期固定限额并基准验证（约 220× 降耗时、allocs 39→1）。
8. 异步终态串行队列：仅列现有指标与缺失真实负载证据，未改批 SQL，仍待负载验证。
