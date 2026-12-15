# Responses 上游传输偏好（CCH_RESPONSES_TRANSPORTS）

v1 用进程级环境变量按**供应商数字 ID** 显式声明 Responses 传输偏好，把「是否允许尝试上游
WebSocket」与供应商类型解耦；不新增数据库表，也不新增管理面 UI。

## 配置格式

```dotenv
CCH_RESPONSES_TRANSPORTS=1=http,2=ws-prefer,3=auto
```

- 条目以逗号分隔，形如 `<供应商ID>=<策略>`；空白会去掉，策略只接受小写 `http`、`ws-prefer`、`auto`。
- 未设置、空串或某供应商未出现在表中，等同于 `auto`。
- 供应商 ID 必须是正整数；未知策略、空条目、空 ID、重复 ID、格式错误都会让进程**启动失败**
  （坏配置不会意外放开上游 WS）。
- 该变量是 Go 专有配置，不进 `go/env-parity.txt` 的契约清单。

## 策略语义

| 策略 | 上游 WS 资格 | 说明 |
| --- | --- | --- |
| `auto`（缺省） | 保持现状：仅 `codex` 在真实 WS 客户端且全局开关开启时尝试 | 其他供应商类型与未声明渠道完全维持原行为 |
| `http` | 禁止尝试上游 WS，只走 HTTP | 对 `codex` 同样生效 |
| `ws-prefer` | 真实 WS 客户端、全局开关允许、且渠道支持 Responses 时尝试 | `codex` 原生支持；`openai-compatible` 由该声明同时声明支持 `/v1/responses` 的 WS 与 HTTP SSE |

全局开关 `system_settings.enable_openai_responses_websocket` 是否决档：关闭时任何策略都不会
发起上游 WS 握手（`auto`/`ws-prefer` 均不例外）。客户端不是真实 WS 请求时也一律不尝试上游 WS。

## `ws-prefer` 的 `openai-compatible` 渠道

显式 `ws-prefer` 的 `openai-compatible` 供应商同时声明了两种 `/v1/responses` 上游形态：
WebSocket 与 HTTP SSE。为满足这条声明并避免把 Chat 正文发到 WS 上：

- 仅在 **WS 入站轮次**、且仍处于原有协议转换 / 路由准入允许范围内（候选须已通过既有选路与
  `protocol_conversion_enabled` 准入）时，计划按 **Responses 原始协议**编译：跳过
  Responses→Chat 转换，路径保持 `/v1/responses`，正文保持 Responses 形态。
- 握手成功时发送 Responses `response.create` 首帧；握手失败或端点命中「不支持 WS」缓存时回落
  HTTP，沿用同一份计划发送正确的 Responses SSE 请求。
- 不伪造 `provider.Type`，不绕过鉴权、路由过滤或协议转换准入。
- 普通 HTTP 请求、其他客户端协议、其他供应商类型与未声明的 Chat-only 渠道维持原有行为
  （包括原有的 Responses→Chat 转换）。

## 启用、回落与关闭

1. 打开全局开关 `enable_openai_responses_websocket`。
2. 需要给 `codex` 关闭上游 WS：设为 `<id>=http`；设为 `<id>=auto` 或删除条目恢复现状。
3. 需要让 `openai-compatible` 渠道尝试上游 WS：设为 `<id>=ws-prefer`（并确保该渠道通过既有的
   Responses 路由/转换准入）。设为 `auto`（或删除条目）即恢复现状：不尝试上游 WS、维持既有转换与
   HTTP 行为；设为 `http` 也可显式禁止。
4. 上游 WS 握手失败会记录端点级短期「不支持 WS」缓存并回落 HTTP SSE；回落本身不计供应商熔断失败。

## 上游 WS 连接复用与生命周期

只把同一条真实入站 WS 连接上的上游 Responses WS 连接留作复用（每个入口连接槽至多保留一条
空闲连接）；槽绑定入口连接的生命周期上下文，不按 `session_id` 或请求头跨连接共享。供应商 ID、
端点 ID、目标 URL、最终握手头（含鉴权与自定义头）或代理环境任一变化都不会复用旧连接。

- 仅当一轮干净消费完 `response.completed` 并关闭响应体后，连接才归还为空闲并开始计空闲上限
  **30 秒**；超过上限只关闭这条到期的空闲连接。
- 下一轮取走连接、身份不匹配或入口连接断开时立即撤销空闲计时并关闭对应空闲连接；旧计时器
  不会影响已经租出的连接或之后新归还的连接。活跃请求不挂空闲计时器，慢而正常的响应不受影响。
- 本版不做探活：空闲期间不发送 ping 或心跳；若上游已在空闲期断开连接，槽内仍可能保留至下一轮
  取走或 30 秒到期。取走后发送首帧失败按「请求帧已开始发出、结果不确定」处理。
- 增量续写（`cch_continuation` / `previous_response_id`）是网关在同一入口连接内局部展开为完整
  输入后再发上游，不依赖上游连接状态，也不在上游连接之间迁移。
- 明确禁止重放边界：请求帧一旦开始发往上游（新建或复用的连接均同），后续失败结果不确定，
  不得自动重试、切换连接或回落 HTTP 重放；只有请求帧尚未发出前的失败（如握手失败或端点命中
  「不支持 WS」缓存）才可回落 HTTP SSE。

## 验证

最小验证用例（只跑新增前缀）：

```bash
cd go && go test -mod=readonly -count=1 -timeout 90s -run '^TestResponsesTransport' ./internal/config ./internal/dataplane ./internal/forward
```
