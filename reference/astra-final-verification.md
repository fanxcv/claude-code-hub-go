# Astra 审查实施与验收记录（mgr-qc7，revision 0）

## 交付边界

固定基线：`9d560b9b62ed43f1303db00c9441d079709c0f3d`。在 Manager 分配的隔离分支实施，原仓 main 保持该基线且工作区干净；不合并、不 push、不发版。源码变更限协议转换/门控分类、回放、WS、预算与竞速、使用记录页紧凑样板。共享日志组件的紧凑行为为显式 opt-in，其他调用保留默认布局。未更改池默认、批量终态 SQL、生产库或迁移。

验证均为定向离线测试、微基准或本机 UI mock 预览。没有真实 PostgreSQL、Redis、供应商上游或生产负载验证；没有运行全仓 test/lint。允许的 UI 导出构建不等于全仓测试。

## 客户端七项

| 项 | 处置 | 行为证据 |
| --- | --- | --- |
| 1 截断 EOF 被补成功 | 已修 | 三 decoder 区分真实完成与缺尾，保留正文并标记失败；三 encoder 发一次脱敏协议失败帧，Flush 不补成功。六条跨线方向的缺尾/上游失败/正常完成共 18 子例通过。 |
| 2 并行工具参数丢失 | 已修 | Responses 两 call 交错输入转 Messages 保留各自参数和块生命周期；延迟暂存上限为每工具 64 KiB、总 1 MiB、64 块，越界协议失败而非无界缓存。 |
| 3 自定义工具增量编码不一致 | 已修 | delta 与完整参数沿原始字符串输入语义统一为 input 编码，含转义行为回归。 |
| 4 错误别名被变成功 | 已修 | 顶层 error 与报告失败别名归一为粘滞失败；未知业务帧不当正文或完成，目标线不发成功尾。 |
| 5 WS 迟来成功覆盖失败 | 已修 | 失败及首次归因粘滞，迟来 completed 不提交续接历史；真实客户端帧回归验证 previous_response_id 不可命中失败轮。 |
| 6 WS/HTTP 结束别名不一致 | 已修 | 区分可信完成、无响应对象的 done/[DONE]、failed/incomplete/error；无对象不造成功响应，出错上游连接不可当干净会话复用；既有续接/复用测试通过。 |
| 7 event:message 挡首内容 | 已修 | decoder 与 gate 按合法 payload.type 一致分类包装帧，正文可提交，未知仍中性；相关 gate 与转换测试通过。 |

细节及命令见 `reference/astra-lane-a.md`、`reference/astra-lane-a-closure.md`、`reference/astra-lane-c.md`。失败收口不新增计费、重试或 loss 能力；已存在的转换损失审计保留。

## 性能八项

| 项 | 状态与证据 | 未实施/边界 |
| --- | --- | --- |
| 1 回放满队列取消遗留 spool | 已修，真实 writer goroutine + 容量 64 队列 + Redis 脚本替身回归 | 尚未入队取消走既有幂等 abort/cleanup/release；恢复 writer 后退出、释放 owner/并发槽/无效 spool。已入队仅停止等待，合法 durable 终态继续持久化、不误删。未连真实 Redis。 |
| 2 未知长度/压缩正文预算低估 | 已离线量化，未改准入契约 | 1 MiB decoded 正文、乘数 3：已知普通正文记 3,145,728 bytes；gzip wire 1,077 bytes 记 3,231；未知长度记 0。证实低估结构，不等于生产内存瓶颈。下一步需明确 decoded 预算、413/503 与流式准入设计及负载证据。 |
| 3 本地 gate 等待误开 hedge | 已修并受控复现 | 等待期间 Waiting=1、备选选择=0、尝试=1；释放后首尝试胜；真实上游慢的对照仍开备选。暂停/恢复阈值采用剩余时间，集成复核再加计时器代次隔离，已排队旧回调无效。Snapshot→Reserve 竞争窗口仍属现有边界，未声称彻底解决所有排队场景。 |
| 4 诊断快照持有正文树 | 已离线量化，未改诊断契约 | 512 KiB 样本 ReleaseTree 后诊断引用仍持有，heap 差约 533,592 bytes。未改保留期、脱敏与权限；下一步先设计有界摘要/TTL，再负载确认。 |
| 5 单连接 Writer 争用 | 已核实现有拓扑，仍待真实负载 | 默认池 40：Data 31/Control 8/Writer 1，Writer outstanding 32，投影每轮至多 20×300。待采集 Writer 队列/拒绝、结算分位、投影积压与回放收尾耗时。未改池默认；静态竞争不冒充实测饱和。 |
| 6 Replay 身份/持久化放大 | 已离线微测，未扩改 | 身份 1 KiB 14,073 ns/13,869 B/79 alloc；16 KiB 161,816 ns/177,228 B/83 alloc。1 MiB spool read：64 KiB chunk 226,422 ns/48 alloc；4 KiB 422,282 ns/572 alloc。脚本替身不代表真实 Redis I/O；无实证收益不改身份或分块契约。 |
| 7 预算锁内解析全量环境 | 已修，有同机 before/after 微基准 | 默认 Reserve/Release 10,507–11,471 ns、944 B、37 alloc → 42–51 ns、24 B、1 alloc；Snapshot 10,188–10,436 ns、920 B、36 alloc → 13–14 ns、0 B、0 alloc。默认单例限额按进程配置生命周期固定，NewBudget 动态注入与 FIFO 保留。不是生产吞吐提高 220 倍的声明。 |
| 8 串行异步终态非批 SQL | 已核实现有实现，仍待真实负载 | 默认 sync；async 容量 20,000、批 128、间隔 200ms，单 worker 逐项 SQL，满降同步。待 Pending/最老待写时间/降级失败/SQL 等待和吞吐证据；不增加批 SQL，不虚报吞吐。 |

完整实验与可重跑 benchmark 命令见 `reference/astra-lane-b.md`、`reference/astra-lane-d.md`；计时器补强见 `reference/astra-integration-review.md`。

## 定向检查（实际退出码）

Go 使用已安装的 Go 1.25.8 二进制。以下均退出 0；不重复无变化的 worker 检查，只有整合接缝及返工受影响范围复验。

- convert：`go test -count=1 -timeout 120s ./internal/convert`，`go vet ./internal/convert`；18 子例与 Lane A 既有回归通过，见 closure 记录。
- 整合：`go test -count=1 -timeout 180s ./internal/replay ./internal/ws ./internal/upws ./internal/forward ./internal/gate`，五包通过。
- 相关数据面：`go test -count=1 -timeout 120s -run '^(TestCrossDialect|TestStreamAdmission|TestStreamErrorMessage)' ./internal/dataplane`，通过。
- 静态：`go vet ./internal/replay ./internal/ws ./internal/upws ./internal/forward ./internal/gate`，通过。
- 新增计时器代次用例：`go test -race -count=1 -timeout 120s -run '^TestAttemptThresholdIgnoresQueuedCallbackAfterResume$' ./internal/forward`，通过。
- 性能 7 前后：`go test -run '^$' -bench BenchmarkBudget -benchmem -benchtime=200ms -count=3 -timeout 120s ./internal/gate`，两次退出 0。
- 性能 6：`go test -timeout 120s -count=1 -bench 'BenchmarkDeriveIdentity|BenchmarkSpoolReadAllOwned' -benchmem -run '^$' ./internal/replay`，退出 0。

原始整合日志保留于隔离树 tmp/astra-preview 下 go-integration.log、go-dataplane.log、go-vet.log；微基准原始摘要在 lane 记录。截图与构建日志为本机验收产物，不提交生成物。

## 使用记录页终局 UI 验收

使用同一份 24 行脱敏长值 fixture，通过 browse MCP 在真实浏览器中完成 before/after 截图、DOM 尺寸与交互检查；Planner 已实际读取下列全部截图。不是凭 CSS 推断视觉结果。本轮没有新增用户文案，复用既有中英词条（含列菜单可访问名称），因此语言 JSON 无差异；没有硬编码新文案或 emoji。

| 视口 / 语言 / 用户 / 主题 | before：首行 top / 表高 / 完整可见行 | after：首行 top / 表高 / 完整可见行 | 页面横向溢出 |
| --- | --- | --- | --- |
| 1440×900 / zh-CN / admin / light | 318 / 600 / 11 | 306 / 582 / 12 | 前后均无 |
| 1366×768 / en / admin / dark | 318 / 600 / 8 | 306 / 450 / 10 | 前后均无 |
| 1920×1080 / en / user / light | 318 / 729 / 14 | 306 / 762 / 16 | 前后均无 |
| 390×844 / zh-CN / user / dark | 356 / 600 / 9 | 434 / 398 / 8 | before 文档宽 460；after 375，无页面横溢出 |

桌面行高由 52px 降为实测 45px（44px 内容估计加边框），主要模型/供应商保留 14px 原字号与完整自然换行；较窄桌面只允许表格内部横向滚动，不扩大页面。表高随剩余视口变化，不再钉死 600px。手机自然换行工具栏与 44px 触控优先，因此不宣称手机首屏行数增加：8 行换取无页面横溢出与可操作性。共享活跃会话卡片、全局导航的既有布局未改。

截图均位于隔离树 tmp/astra-preview：before-1440-zh-admin-light.png / after-1440-zh-admin-light.png；before-1366-en-admin-dark.png / after-1366-en-admin-dark.png；before-wide-en-user-light.png / after-wide-en-user-light.png；before-phone-zh-user-dark.png / after-phone-zh-user-dark.png。手机详情另有 after-phone-details-top.png、after-phone-details-long-fields.png。完整 DOM 指标、文件清单与提交清单保留在该目录的 browser-evidence.json / delivery-manifest.json。

实际交互及信息可达性：

- 手机从表内水平滚动后的 502 状态打开详情；抽屉实测 382×844、视口 390×844，无详情内部横向溢出；三页签均高 44px。概览滚动至底，完整长模型、供应商、会话身份、Endpoint、长错误尾句与 protocol_conversion_loss / thinking.signature 审计都可达，未截为 200 字。图像已核对全文自然换行。
- 决策链页签实际打开，长供应商名、轮次、HTTP 502 与失败状态可见；性能页签保留 TTFB、TTFT、生成时间、总耗时和输出速率。概览、链、性能均无抽屉横向溢出。
- 手机筛选展开后日期输入/选择器实测均 44px，页面宽 375，无横溢出；列菜单入口 44×44、有中英文可访问名称，实际恢复协议转换列后计数 7/11 → 8/11，表头出现该列。菜单 CSS 最小 44px，当前动画 transform .95 下矩形约 41.8px。
- 主要日志操作（筛选、列、全屏、刷新、状态、会话）手机入口约 44px；自动刷新轨道保留原外观，以 53×44px 原生 label 扩大点击范围，实际点击后 true → false。未把共享活跃会话卡片的原有 32px 链接冒充 44px 改造。
- 管理员英文界面实际出现 All Users 快捷筛选，普通用户界面不显示；普通用户截图以 URL、bootstrap 与导航身份确认，不能根据 fixture 中混合的行用户名猜角色。mock 返回的混合行不是数据库授权验证。
- MCP 键盘 Tab 调用后会话链接处于 focus-visible，实测 outline 为 auto 1px，可辨；明暗与英文长词由两组桌面及手机截图核对。原生全屏需要浏览器用户激活，本轮 MCP 点击未能进入，未将该项声称为真实全屏验收；正常/全屏入口的 compact opt-in 由定向组件回归核对。

初次 after 长字段撑行导致 1440 宽可见行从 11 降至 4（draft-after-1440.png），已明确拒收并定点返工。随后发现虚拟行 minHeight 使用测量值形成反馈、手机选择器默认规则覆盖高度、列菜单隐藏文字后缺名称，均仅复验受影响部分。before 导出与已通过的桌面截图复用，不重复基线或无变化测试。

UI 实际命令与退出码：

- `node reference/astra-lane-e/preview-server.mjs --check`：退出 0，logs=24、users=2、routes=20。
- `bun run build`：基线与受影响 after 导出均退出 0；最终源码导出日志为 tmp/astra-preview/ui-accepted-build.log，70 个页面、488 个嵌入文件。构建明确跳过 TypeScript 验证，未将其充当类型检查。
- `./node_modules/.bin/tsc -p tmp/astra-preview/tsconfig.logs.json --pretty false`：日志页源文件及其导入闭包的窄类型检查，退出 0；不包含其他页面或测试入口，不改依赖/锁文件。
- `NODE_OPTIONS=--no-experimental-webstorage bun run test -- 'src/app/[locale]/dashboard/logs/_components/usage-logs-view-virtualized.test.tsx' 'src/app/[locale]/dashboard/logs/_components/virtualized-logs-table.test.tsx'`：73 项通过、退出 0；后续仅筛选容器最小高度返工，再单独复验视图 20 项，退出 0。
- 布局策略/虚拟表/供应商弹层受影响检查：85 项通过；手机触控首次返工的两组件检查 80 项通过；加载后挂 ref 测高 hook 两项通过，均复用原始通过记录。
- 初次视图检查因 Node 26 实验性 WebStorage 屏蔽 window.localStorage 出现两项环境失败；加上述 NODE_OPTIONS 后仅复验失败文件 20 项通过，未通过修改业务逻辑掩盖环境问题。
- 定向文档/敏感信息检查：`NODE_OPTIONS=--no-experimental-webstorage bun run test -- tests/unit/docs/doc-paths.test.ts tests/unit/docs/sensitive-patterns.test.ts` 初次退出 1：敏感信息钉子通过，文档路径钉子发现 lane E 设计用花括号/竖线简写了两处语言目录。将其展开为真实中英路径后，仅复验 `tests/unit/docs/doc-paths.test.ts`，退出 0；没有放松测试规则。

预览 PID 497914、508961 已确认属于本轮 preview-server 后终止并确认退出，浏览器自建 tab 1695637855 已关闭。没有触碰其他进程/标签页。

## UI 预览重跑方式

1. 安装仓库锁定版本依赖（本轮仅复用同版本依赖，未改依赖或锁文件），运行 `bun run build` 生成静态导出 out 与 Go 页面嵌入构建产物。
2. 运行 `node reference/astra-lane-e/preview-server.mjs --check` 检查 bootstrap/logs 等 mock 路由形状。
3. 运行 `node reference/astra-lane-e/preview-server.mjs --dist out --port 18732`，只监听 loopback。访问例如 http://127.0.0.1:18732/en/dashboard/logs/?role=admin&theme=dark；locale 可选 en/zh-CN，role 可选 admin/user，theme 可选 light/dark。
4. 本轮 before 使用同一 fixture、基线导出保存在隔离树 tmp/astra-preview/before-out，命令相同，仅改为 `--dist tmp/astra-preview/before-out --port 18731`。截图及 DOM 指标在该 tmp 目录；它们是本机验收产物，不作为源码提交。
5. 使用完终止本机预览进程。API 为 fixture，普通用户 mock 返回值并未模拟数据库行级授权；界面用户能力的验证不得解释为真实后端权限 E2E。

## 残余风险

- 所有数据库/Redis/供应商相关证据是离线行为与替身测试，不替代真实后端 E2E、真实断连/租约竞争或生产吞吐证据。
- 性能 2/4 的准入与诊断策略未实施，5/8 仍缺真实负载证据；6 没有贸然优化。门控 Snapshot→Reserve 的并发窗口保留。
- UI 只覆盖使用记录页样板，不代表全站改造；mock 用户模式验证的是界面能力，不证明真实后端鉴权或数据隔离。
