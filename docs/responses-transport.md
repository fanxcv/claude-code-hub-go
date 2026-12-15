# Responses 上游传输（自动 WebSocket 与协议计划）

Responses 上游 WebSocket 不再需要环境变量或供应商名单：对合规 Responses WS 客户端，以及
已认证且具备完整会话隔离的流式 HTTP `POST /v1/responses` 客户端，网关自动在支持的供应商上
尝试上游 Responses WS；不支持或握手失败时安全回落到原本的 HTTP 计划，HTTP 客户端仍收到 SSE。
不新增环境变量，也不按供应商 ID 强制指定传输方式。

## 自动资格

以下条件全部成立才尝试上游 WS：

- 入口是真实 Responses WebSocket 客户端（`internal/ws` 隧道标记，外部无法伪造）；或已认证的
  流式 HTTP `POST /v1/responses`（非 WS、非 multipart、非 `/v1/responses/compact`）。HTTP 入口
  还必须同时满足：
  - `pc.Auth()` 的 UserID 与 KeyID 均为非零；
  - 请求带 Codex 标准稳定会话头（`Session-Id` / `Thread-Id`，兼容 `session_id` / `thread_id` /
    `x-session-id`），且不依赖客户可伪造的 `x-cch-*` 头；
  - 正文显式 `stream:true`（由转发层按 `plan.ClientStream` 判定）。
- 管理员全局开关 `system_settings.enable_openai_responses_websocket` 开启。它是**否决档**，
  关闭时任何供应商、任何请求都不发起 WS 握手。
- 供应商类型为 `codex`（原生 Responses）或 `openai-compatible`，且仍在既有路由/协议转换
  准入允许范围内。`openai-compatible` 只有在客户端为 Responses 协议且
  `protocol_conversion_enabled` 允许转换时，才会派生 Responses 原始协议计划；不伪造供应商
  类型，不绕过鉴权、路由过滤或转换准入。
- 上游端点未命中「不支持 WS」的短期失败缓存。

普通 HTTP 非流式请求、Chat / Messages / Gemini 入口、其他客户端协议/供应商类型与其他家族
维持原有行为；WS 资格判定不改写它们。HTTP 入口的流式请求走成上游 WS 时，链事实里的
`clientTransport` 仍据实写 `http`，不伪称 `websocket`。

## 协议计划与回落边界

网关保留原正常 `BuildPlan` 的 HTTP 计划，只有在 WS 资格成立时才按入口与准入临时派生一份
仅用于 WS 握手的计划：

| 供应商 | 原正常 HTTP 计划 | WS 临时计划 |
| --- | --- | --- |
| `codex` | Responses | Responses（同原计划） |
| `openai-compatible`（允许转换的 Responses 入站） | Responses→Chat 转换后的 Chat 计划 | Responses 原始协议计划（跳过转换，路径 `/v1/responses`，正文为原始 Responses body） |

- WS 握手成功时，下游门控、响应处理、日志与结算都按该 WS 实际使用的计划处理。
- 握手被拒、端点命中「不支持 WS」缓存或任何**请求帧尚未发出**的失败，回落使用原本的 HTTP
  计划：对 Chat-only 的 `openai-compatible` 渠道就是原 `/v1/chat/completions` 的 Chat 转换
  请求，**不会**把 `/v1/responses` HTTP 请求误发给 Chat-only 渠道，也**不会**把 Chat body
  作为 WS 首帧发出。
- 请求帧一旦开始发往上游（新建或复用连接均同），后续失败结果不确定，不得自动重试、切换
  连接或回落 HTTP 重放；唯一例外是上游原生增量的明确 miss/不支持恢复（见下文）。回落本身
  不计供应商熔断失败。
- 串行流式与竞速（hedge）共用同一次 WS 尝试与临时计划派生逻辑。

## 上游原生增量（自动）

WS 尝试固定携带 `NativeDelta: true`，交由 `upws` 独立判定与安全降级（无需渠道配置）。
它只在复用同一条上游 WS、且真实出站 body 显式 `store:false`、无 `conversation`、无
`previous_response_id`、模型与语义参数及历史 `input + output` 均匹配时，才缩为标准
`previous_response_id` + 新增 `input`；任何不确定、不匹配或新连接都发全量原始 body，HTTP
回落永远使用完整原计划。明确 `previous_response_not_found` 且尚未向客户端传任何事件时
至多在同一连接重发一次全量，其他错误、已收到输出或第二次 miss 不再重放。原生增量只发
debug 级诊断，不记录请求正文或凭据。

## 入口恢复（C）与上游原生增量（D）的分工

两段互不依赖，只使用标准 Responses WebSocket 协议字段（首帧 `response.create`，不新增私有
字段、头或路径）：

- **C 入口（`go/internal/ws`）**：只在真实入站 WS 连接上处理标准 `store:false` 无状态轮次。
  客户端可只发标准 `previous_response_id` + 新增 `input`，入口在转交正常数据面 handler 前，
  按连接局部快照把完整无状态请求补齐，照常鉴权、路由、计费与协议转换；未知或失效的 previous
  在 handler 前返回标准 `previous_response_not_found`。原生 `store:true`、未显式 `false` 或带
  `conversation` 等显式状态的请求不擅改其语义。
- **D 上游（`go/internal/upws`）**：在 forward 准备好真实出站 body 后独立判定是否可缩为
  `previous_response_id` 增量，并负责安全降级回全量。

## 上游 WS 连接复用与生命周期

真实入站 WS 连接与已认证 HTTP 会话各自独立，不互相共享连接或槽位。

- **WS 入口**：只把同一条真实入站 WS 连接上的上游 Responses WS 连接留作复用（每个入口连接槽
  至多保留一条空闲连接）；槽绑定入口连接的生命周期上下文，不按 `session_id` 或请求头跨连接共享。
- **HTTP 入口**：按「UserID + KeyID + 标准会话头组合 + 供应商/端点/目标 URL/最终握手头」计算
  哈希隔离键，映射到装配实例内的小有界会话池（默认上限 128 个会话，不落全局长期池）；每个
  会话槽复用既有 `upws.sessionSlot` 的 `identityKey`、并发独占与空闲计时器。池内不保存请求
  上下文或凭据明文，也不为请求启动额外 goroutine。标准 Codex 的每轮元数据/请求标识头（如
  `x-codex-turn-metadata`、`x-client-request-id`、`x-codex-window-id`）不参与会话归属，但鉴权、
  身份、端点、会话与语义头均参与隔离；无标准会话头、鉴权身份不完整或无法确认会话时不触发。
- 任一身份维度（供应商 ID、端点 ID、目标 URL、最终握手头含鉴权与自定义头、代理环境）变化
  都不会复用旧连接。
- 仅当一轮干净消费完 `response.completed` 并关闭响应体后，连接才归还为空闲并开始计空闲上限
  **30 秒**；超过上限只关闭这条到期的空闲连接。HTTP 会话槽按同一空闲上限淘汰并关闭，池满时
  先淘汰最久未用的空闲会话；正被借用的槽不会被淘汰或误关。
- 同一 HTTP 会话的并发请求不能交错使用同一 socket：后到的并发请求拿不到独占槽时回落原 HTTP
  路线；槽的关闭不随单个 POST 的 `ctx.Cancel` 结束，本轮取消/超时仍按原请求 context 处理。
- 下一轮取走连接、身份不匹配或入口连接断开时立即撤销空闲计时并关闭对应空闲连接；旧计时器
  不会影响已经租出的连接或之后新归还的连接。活跃请求不挂空闲计时器，慢而正常的响应不受影响。
- 本版不做探活：空闲期间不发送 ping 或心跳；若上游已在空闲期断开连接，槽内仍可能保留至下一轮
  取走或 30 秒到期。取走后发送首帧失败按「请求帧已开始发出、结果不确定」处理，不回落 HTTP 二次生成。
- 增量续写由入口与上游各自按连接局部快照展开/收缩，不跨 socket/会话共享，也不在服务端落库；
  跨连接、换身份、换会话或原生状态请求不重用历史。

本版上游 Responses WS 复用覆盖真实入站 WS 连接级槽与已认证 HTTP 流式会话级有界池；不包含
HTTP 入站 TCP 连接池。

## 验证

最小验证用例（只跑定向前缀）：

```bash
cd go && go test -mod=readonly -count=1 -timeout 90s -run '^(TestWSHTTPAuto|TestUpstreamWSProductionWiringNail|TestWSAutoEligibility)' ./internal/dataplane ./internal/forward ./internal/upws
cd go && go test -mod=readonly -count=1 -timeout 90s -run '^(TestWSAuto|TestWSNativeDelta|TestResponsesTransport|TestUpstreamWSProductionWiringNail)' ./internal/config ./internal/forward ./internal/dataplane
```
