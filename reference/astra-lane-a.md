# Lane A 协议连贯性实施记录（mgr-qc7 r0）

基线：`217e1cbd06b3bf000ad78a2172258b859083f8fe`（含已批准 `docs/astra-audit-design.md`）。仅实施设计 A，不触碰计费、重试、WS、预算与回放。

## 根因

1. 传输 EOF 等同协议完成：Anthropic 解码器在未见 `message_stop` 时由 `Flush` 补普通 `ChunkEnd`；Chat 解码器只要已有内容就补普通尾；Responses 解码器未见任何终态帧也补普通 `ChunkEnd`。跨线编码器据此补出成功终止事件。
2. Responses 并行工具跨线到 Messages：Messages 编码器只有单个活动块，第二个 `BlockStart` 会关闭首块，首块后续参数增量因索引不匹配被丢弃。
3. `custom_tool_call` 的增量 `response.custom_tool_call_input.delta` 直接作为工具参数 JSON 输出，而完整值与请求侧统一包装为 `{"input":...}`，两条路径编码不一致。
4. 错误别名：`gate/classify` 已把 `response.error` 归为错误，但 Responses 解码器仅处理 `response.failed` / `error`，且未按门控同口径识别载荷顶层非空错误对象；Anthropic 解码器也未覆盖 `response.error` 别名。
5. `event: message` 归一：门控终态判定 `effectiveEventType` 已对空事件名或 `message` 回退载荷 `type`，但内容/错误分类的 `effectiveEventName` 仍优先非空事件名；解码器也存在事件名优先或与门控不同的回退顺序，导致合法载荷被中性化或未知事件被放行。

## 最窄方案

1. 三个流式解码器在 `Flush` 时区分完成、失败与缺尾：
   - 只有观察到本协议真实完成证据才发普通 `ChunkEnd`：Anthropic `message_stop`；Chat 非空 `finish_reason` 或 `[DONE]`；Responses `response.completed` / `incomplete` / `done`。
   - 缺尾 EOF 仅关闭已交付内容并输出 `ChunkEnd{Failed:true}`，不补成功终止帧、不重放、不改用量。
   - 失败成为不可逆状态：识别 `error` / `response.error` / `response.failed` 及门控同口径的顶层非空 `error` / `response.error` 载荷；失败后丢弃后续帧与成功终态。
2. Anthropic 流式编码器增加有界延迟工具块队列：首工具保持活动流出，后续工具块及其参数按首次出现顺序暂存；活动工具收尾后按序提升/补齐，流结束时按序整块交付。单块与总量均设硬上限，超限记录既有工具参数损失能力并进入失败态，不补成功终止帧。
3. Responses 解码器对 `custom_tool_call` 统一按 `{"input":"..."}` 增量编码：首次交付发出前缀，增量逐片做与 `MarshalCompact` 相同的 JSON 字符串转义，收尾只闭合一次；声明式完整值（done/item/completed）继续通过同一 JSON 文本对账，不重复追加。缺少 done 时在块关闭处补齐合法闭合。
4. 错误判据与门控对齐：共享明确错误事件集合，并将顶层非空错误对象视为错误；可恢复子工具失败（无顶层错误对象）不升级为整轮失败。
5. 解码器与门控共用“仅空白或 `message` 事件名回退到载荷顶层 `type`”归一规则；未知事件保持中性，错误优先级不变。门控的 `IsCleanResponsesCompletion`、`IsResponsesIncompleteCompletion`、`IsRequestEchoFrame` 同步使用该归一。

## 边界

- 仅修改 `go/internal/convert/**`、`go/internal/gate/classify.go` 与分类/转换专用测试。
- 不修改计费、重试、WS、upws、预算、回放与 `dataplane/forward`。
- 不新增跨语言损失能力，仅复用既有 `LossUnknownFieldTool` / 现有 `streamLoss` 通道。
- 保留合法 `finish_reason`、显式截断（length/content_filter 等）及既有正常完成语义；冻结语料与既有正常语料输出不变。

## 定向验收细化

- 截断：三上游线各自在正文后无终止事件 EOF，六条跨线方向均保留已交付正文且不出现成功终止帧；Chat 显式 finish 与 Responses completed 反向仍正常。
- 失败粘滞：正文后收到 `response.error` 别名或顶层错误对象，再收到成功终态也不得输出成功尾；错误原文不外泄。
- 并行工具：Responses 两 function_call 交错参数（含首块关闭后次块继续增量）转 Messages，两调用 id/name 完整且拼接参数为合法完整 JSON；超硬上限明确失败。
- 自定义工具：含引号、反斜杠、换行、非 ASCII 的 input 逐片拼接与完整值一致为 `{"input":"..."}`；覆盖 done 与缺 done 场景，不重复追加。
- `event: message`：解码器与门控对合法载荷类型归一一致，内容可提交/解码、错误仍优先、未知事件保持中性。
- 命令：仅跑受影响定向包测试（带 `-timeout`），不做全仓 test/lint 或真实外部依赖测试。

## 实施落点

- `go/internal/convert/stream.go`：新增帧事件归一、顶层错误对象判定与非空值判定共同助手。
- `go/internal/convert/stream_anthropic.go`：解码器缺 `message_stop` 的 EOF 按失败收尾；终态元数据缓存到 `message_stop`，错误别名与顶层错误对象优先且粘滞；编码器增加有界延迟工具块队列（单块 64 KiB、总量 1 MiB、最多 64 块），超限复用既有 `LossUnknownFieldTool` 并进入失败态。
- `go/internal/convert/stream_chat.go`：缺 `finish_reason` 与 `[DONE]` 的正文 EOF 保留内容但以 `ChunkEnd Failed` 收尾；`[DONE]` 计入协议结束证据。
- `go/internal/convert/stream_responses.go`、`stream_responses_custom.go`：错误别名 `response.error` 与顶层错误对象对齐门控并粘滞；缺终态 EOF 关闭块后失败；`custom_tool_call` 自由文本增量统一按 `{"input":...}` 转义增量编码并只闭合一次，声明式完整值继续对账。
- `go/internal/gate/classify.go`：内容/错误/计量/诊断与终态判定共用“空事件名或明确 `message` 回退载荷 `type`”口径；未知事件保持中性，错误优先。
- 测试：新增 `stream_lane_a_continuity_test.go`、`classify_message_event_test.go`；更新旧缺尾兼容、自定义工具完整值断言与截断收尾测试。

## 定向验证记录

- `cd go && gofmt -l internal/convert internal/gate`：无输出（退出 0）。
- `cd go && go test -count=1 -timeout 120s ./internal/convert ./internal/gate`：两个受影包均 `ok`（退出 0）。
- `cd go && go vet ./internal/convert ./internal/gate`：通过（退出 0）。
- `cd go && go test -count=1 -timeout 120s -run '^(TestCrossDialect|TestStreamAdmission|TestStreamErrorMessage)' ./internal/dataplane`：`ok`（退出 0，仅验证受影响的下游流式转换路径）。
- 定向正则 `TestLaneA|TestRunCommitsOnGenericMessage|TestRunRejectsGenericMessage|TestClassifyMessageEventFallback|TestResponsesCustomToolCallStreamsToolCall` 全部 PASS（退出 0）。

## 残余风险

- `custom_tool_call` 目标线仍降级为普通工具调用（沿用既有非流式路径），Codex 原生 `custom_tool_call` 往返形态未在本 lane 恢复。
- 延迟工具块总内存上限按“单块 64 KiB / 总数 64 / 总量 1 MiB”固定，未提供配置化；超限只发失败尾，不向客户端发目标协议显式错误事件。
- 缺尾 EOF 仅在解码器层阻止成功终止帧并通过 `ChunkEnd Failed` 传递，目标协议侧沿用既有失败收尾形状（不附成功标记）；未新增跨线错误对象或跨语言损失能力。
