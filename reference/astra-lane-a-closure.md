# Lane A 收口缺口返工记录（mgr-qc7 r0）

基线：`80888481f939d7bc5117a28e390d648bf9789d08`（已含 lane A 提交 `4285d630aafd593d4497d574841a9d43bee99d9e`）。仅补流式失败收口，不触碰 gate、forward、账本、WS 与 UI。

## 根因

Lane A 让三个解码器在缺少真实终止证据或上游失败时输出 `ChunkEnd{Failed:true}`，但三线编码器收到该标记后只压掉正常终止帧并直接结束流。客户端看到的是传输层 EOF：已有正文保留，却没有任何协议层失败信号，无法区分「完整响应」与「半截流被静默断开」。Anthropic 编码器自身的延迟工具暂存越界路径（`failDeferredTool`）同样只关块停流，没有协议失败帧。

## 最窄方案

复用现有 `ChunkEnd.Failed` 与编码器既有失败态，不改变解码判定、重试与计量：

- Anthropic 编码器：在 `ChunkEnd{Failed:true}` 与延迟工具暂存越界失败处，关闭当前块后发一次 `event: error`，载荷为 `{"type":"error","error":{"type":"api_error","message":"<通用文案>"}}`。
- OpenAI Chat 编码器：在 `ChunkEnd{Failed:true}` 时发一次顶层 error 对象 SSE（`data: {"error":{"type":"server_error","message":"<通用文案>"}}`），不发 `finish_reason` 与 `[DONE]`。
- OpenAI Responses 编码器：在 `ChunkEnd{Failed:true}` 时关闭块后发一次 `response.failed` 终态事件，`response.status=failed` 且带 `error:{code:"server_error",message:"<通用文案>"}`，不发 `response.completed` / `response.incomplete`。
- 三线共用一条固定通用文案，不带任何上游原文、错误体、渠道/URL/凭据信息；不新增损失能力、词表或对外接口。
- 失败帧发出后编码器进入终态：后续 `Push` 忽略，`Flush` 不再补成功终止帧，也不重复发失败帧。
- 正常真实完成路径（真实 `message_stop` / `finish_reason`+`[DONE]` / `response.completed`）保持不变。

## 边界

- 写域仅 `go/internal/convert/**` 与本文件。
- 不改 `go/internal/gate`、`go/internal/forward`、账本、WS、UI 与全仓其他包。
- 不重试、不重放、不改用量/计费与损失条目；超限仍复用既有 `LossUnknownFieldTool` / `LossUnknownFieldContent`。
- 不新增跨语言 loss 能力或 i18n 词表；失败帧文案固定为通用可理解消息。

## 定向验证记录

- `cd go && /root/.local/share/mise/installs/go/1.25.8/bin/gofmt -l internal/convert`：无输出（退出 0）。
- `cd go && /root/.local/share/mise/installs/go/1.25.8/bin/go test -count=1 -timeout 120s -run 'TestCrossLineStreamFailureFrameClosure|TestCrossLineStreamErrorTerminatesWithoutSuccess|TestCrossLineStreamNormalTerminatesAndMissingTailFails|TestResponsesFailedEmitsNoNormalTerminator|TestResponsesCompletedStillTerminatesNormally|TestLaneA' ./internal/convert`：`ok`（退出 0），覆盖既有截断/失败粘滞回归与新增三线失败帧收口断言。
- `cd go && /root/.local/share/mise/installs/go/1.25.8/bin/go test -count=1 -timeout 120s ./internal/convert`：`ok`（退出 0），含既有 Lane A 回归、Chat 交错工具超限与新增失败帧用例。
- `cd go && /root/.local/share/mise/installs/go/1.25.8/bin/go vet ./internal/convert`：无输出（退出 0）。
- 新增 `stream_failure_frame_test.go` 的 18 个子用例全部 PASS（退出 0）：六条跨线方向 × 缺尾 EOF / 上游错误 / 正常完成，验证正文不丢、合法失败帧恰一次且居末、无成功尾；正常完成仍发目标协议终止帧。
- 未运行全仓 test/lint、未重复 bench、未访问真实外部依赖。
