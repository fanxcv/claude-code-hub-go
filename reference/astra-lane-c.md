# Lane C：WS 终态与兼容别名（mgr-qc7 r0）

基线：`217e1cbd06b3bf000ad78a2172258b859083f8fe`（隔离 worktree，仅 `go/internal/ws/**`、`go/internal/upws/**` 与本文件）。

## 根因（核对当前代码）

### 客户端 WS（`go/internal/ws`）

1. `turn.go` 的 `terminalEventTypes` 只含 `response.completed` / `response.failed` /
   `response.incomplete` / `error`，不含 `response.done` 与 `response.error`。上游以
   `response.done` 收尾时 `terminal` 保持 false，`finish()` 在 SSE 结束时误报
   `stream_ended_without_terminal` 并按 1011 关闭连接；只有 `response.error` 时也会走同一误判。
2. `sendEvent` 先原样转发帧、再按 `probe.Type` 调用 `markTerminal`，而 `markTerminal`
   无条件覆盖 `terminalType`。上游先发 `error` / `response.failed`、再发带完整 response 对象的
   `response.completed` 时，后到成功会把终态归因覆盖为 completed，`captureSSECompleted` 还会
   写入候选快照，`finish()` -> `commitContinuation()` 将其提交为下轮可续接历史；客户端同时
   收到相互矛盾的两次终态。
3. 只有 `[DONE]` 时 `sendEvent` 合成 `{"type":"response.completed","response":null}`：既凭空
   造了成功事件，又因 `response:null` 无法生成续接快照（`captureResponseObject` 拒绝），
   且无对象的结束被伪装成成功对象。
4. 非终态业务帧（如 `response.output_text.done`、`response.custom_tool_call_input.done` 等）
   本身不结束本轮；改动不得把任意 `*.done` 或未知业务帧当作终态。

### 上游 WS（`go/internal/upws`）

1. `frame.go` 的 `errorSeen` 只在 `frameEventType(frame) == "error"` 时置位，漏掉
   `response.error`（以及显式错误别名 `response.failed`；虽然后者是终态）。错误帧后随
   `response.completed` 时可能被当成干净完成消费。
2. `frameReader.Close()` 的干净复用条件 `terminal == "response.completed" && eofRead &&
   !readFailed` 只在 `lease != nil` 时额外检查 `!errorSeen`。WS 入口连接级会话槽（`slot !=
   nil`、无 lease）在出现过 `error` 后仍会把上游连接放回空闲槽复用（仅丢了 history），
   违反“出错上游连接不得作为干净会话复用”。
3. `terminalEventType` 不识别 `response.done` 兼容别名：上游以 `response.done` 收尾时读取不会
   在终态停止。上游错误连接（`error` / `response.error` / `response.failed` /
   `response.incomplete` / `response.done`）不得进入干净复用；只有 `response.completed` 且
   无错误事件才可归还连接与历史。

## 最窄方案

1. 客户端 WS 引入明确的终态分类（严格按事件类型精确匹配，不做子串/后缀匹配）：
   - 可信完成：`response.completed`；兼容完成：`response.done`（带完整 `status=completed`、
     `id`、`output` 数组的 response 对象时才生成续接候选；无对象/无完整证据时仅作为
     “结束但无可续接对象”，不生成快照、不虚构对象）。
   - 失败：`error`、`response.error`、`response.failed`；不完整终态：`response.incomplete`
     （均锁定为非成功终态）。
   - `[DONE]`：以 `{"type":"response.done"}` 结束本轮（不合成 `response.completed` 及
     `response:null`），不提交历史；已有终态时忽略。
   - 未知业务帧：原样转发，不设置终态、不提前结束。
2. 失败/不完整粘滞：首次非成功终态锁定 `terminalType` 与 `failureLocked`，清空续接候选；
   此后迟到的成功终态帧不再转发、不再捕获快照，`commitContinuation` 直接清空历史；非终态
   通知仍可转发。成功终态已出现后若又收到失败终态，失败优先锁定并阻止历史提交。底层数据面
   照常完成计量与收尾。
3. 上游 WS：`error` / `response.error` / `response.failed` 均置位 `errorSeen`；`Close()` 对
   所有会话槽（含无 lease 的 WS 入口槽）要求 `!errorSeen` 才视为干净复用；`terminalEventType`
   纳入 `response.done`，但干净复用仍只属于 `response.completed && !errorSeen`，其余终态/错误
   一律关闭上游连接，不再归还槽位，也不生成原生增量历史。
4. 保持 `previous_response_id` 展开/命中/未命中语义、`store:false` 连接局部快照、身份隔离键、
   槽位并发独占、TID/空闲上限与 HTTP 池契约不变。

## 边界

- 仅修改 `go/internal/ws/**`、`go/internal/upws/**` 与 `reference/astra-lane-c.md`。
- 不触碰 `convert`、`gate`、`forward`、计费/重试/身份/连接池契约；不新增共享 convert helper。
- 不引入新外部依赖，不访问真实数据库、Redis 或上游；仅定向包测试并带 `-timeout`。

## 定向验收

- 客户端 WS 真实帧行为：`error`/`response.failed` 后迟到 `response.completed` 不覆盖失败
  终态且不提交续接历史（下一轮 `previous_response_id` 未命中）；`response.done` 无对象结束不
  报缺终态且无快照；`[DONE]` 仅产出 `response.done`（无虚构成功对象）且无快照；`response.error`
  作为失败终态；`response.output_text.done` 等未知业务帧不提前结束；失败粘滞后非终态帧仍透传。
- 上游 WS：`error`/`response.error` 后随 `response.completed` 的连接不得复用到下一轮；保留
  现有 `previous_response_id`、原生增量、身份隔离与干净 `response.completed` 复用测试。
- 运行：
  - `cd go && /root/.local/share/mise/installs/go/1.25.8/bin/go test -count=1 -timeout 120s ./internal/ws`
  - `cd go && /root/.local/share/mise/installs/go/1.25.8/bin/go test -count=1 -timeout 120s ./internal/upws`
