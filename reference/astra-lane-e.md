# Lane E：使用记录页紧凑样板设计（修订 0）

基线：`217e1cbd06b3bf000ad78a2172258b859083f8fe`（工作树 `manager/v6/worker/9c1d7dae5e841530/8abfd09a6c1f061a`）。上游设计见 `docs/astra-audit-design.md` 的 E 节与 `/tmp/cch-ui-compact-astra.md`。只改本 worktree 的使用记录页及其直接专用组件/样式、相关单测、`messages/en`、`messages/zh-CN` 日志词条、本文件与离线预览 fixture/bootstrap；不动导航、其他页面、Go 后端或全站默认。

## 根因

1. **纵向堆叠与容器冗余**：`dashboard/logs/page.tsx` 用 `gap-4` 串联活跃会话与数据区；`usage-logs-view-virtualized.tsx` 的工具栏、筛选区（外层 `p-4` 卡片，内部四组 `rounded-xl` 玻璃卡片）和统计汇总（`rounded-xl`、`p-4` 指标卡套卡片）逐层增加留白和描边；筛选区与摘要带各自占高，首屏留给表格的空间被压缩。
2. **表体固定 600px**：`virtualized-logs-table.tsx` 的表体固定 `h-[600px] shrink-0`，短视口（1366×768 及扩展筛选后）不随剩余视口收敛，直接把页面撑出视口；宿主有增高余量时才靠 `grow` 拉长。
3. **长值只靠截断/悬浮**：表头与表体大量 `truncate`，供应商触发器、模型展示（`model-display-with-redirect.tsx`）直接截断长模型/供应商；表格列最小宽度总和偏小，模型/供应商未优先分配宽度。
4. **详情抽屉空间固定**：`error-details-dialog/index.tsx` 使用 `w-[95vw] sm:w-[480px] ... xl:w-[640px]`，移动端未接近全屏，内部边距与页签占位偏大；移动页签只显示图标隐藏文字，关闭按钮触控区仅 16px；错误摘要截断 200 字并 `line-clamp-3`。
5. **移动触控与换行**：工具栏左右两组不换行，英文长标签/控件在窄屏挤压；筛选触发、刷新、全屏、列可见性、刷新模式选择等控件触控区约 32px，低于约 44px 目标。

## 最窄方案

- **紧凑摘要带**：`UsageLogsStatsPanel` 改为单层圆角边框条，去掉套卡片与玻璃叠层，缩短标题区与内边距，保留全部指标（请求数、消耗、token 输入输出、缓存读写）；`page.tsx` 与视图根间距收紧。
- **连续自然换行工具栏**：工具栏左右组改为 `flex-wrap`，筛选触发、快捷用户、清除、列、全屏、刷新、开关、刷新模式在同一条可换行工具带；窄屏关键控件最小触控高/宽约 44px，桌面恢复 32px 紧凑高度；筛选触发/页签等补 `focus-visible` 环。
- **按需展开的筛选区**：保留折叠状态、四组筛选、快捷筛选、已生效筛选、导出、应用/重置；去掉 `p-4` 外套与玻璃卡片，分组压缩内边距并保留全部字段与权限（管理员用户、普通用户密钥）。
- **表体随剩余视口**：新增 `logs/_utils/logs-layout.ts` 纯函数 `computeLogsTableHeight` 与 `logs/_hooks/use-viewport-table-height.ts`，仅在日志页启用 `fillViewport`：测量滚动体顶部到视口底部并扣除底部间隙，最小 320px、最大不超过视口高；窗口 resize 与文档高度变化时重算；`/my-usage` 与全屏等未启用宿主仍走原 `h-[600px]/bodyClassName` 回退，不改变其他页面行为。
- **表密度与长值可达**：行高估计从 52px 收紧到 44px，并接入虚拟行动态测量（行内容换行增高时由虚拟列表测量，不写死单行高度）；扩大模型/供应商列宽与表格内部横向滚动最小宽度，供应商/模型/次级实际模型改为自然换行并移除截断，保留全部列、复制、筛选、详情入口与悬浮信息；数字列按内容收紧。
- **详情自适应**：抽屉移动端近全屏（`calc(100vw - 0.5rem)`、全高）并保留安全区，桌面宽度随断点自适应到 600–680px；移动页签显示完整文字与约 44px 触控区；关闭按钮放大到约 44px；摘要/内容间距收紧但字段不删；错误全文自然换行展示（不再截断 200 字与 `line-clamp`），保留原有跳转逻辑追踪按钮与 fake-200 提示。

## 边界

- 只写 `src/app/[locale]/dashboard/logs/**`、本页专用组件/样式、相关 `tests/unit/**`、`messages/en/dashboard.json`、`messages/zh-CN/dashboard.json` 的 `logs` 词条、`reference/astra-lane-e.md` 与 `reference/astra-lane-e/` 离线预览 fixture/bootstrap。
- 不改 `DashboardMain`/`DashboardHeader`/全局样式/UI 基础组件/其他页面/导航/Go/迁移；不改权限、查询、刷新、筛选语义、导出、分页/游标加载、审计损失/重试/错误字段与详情字段集合。
- 不缩字号伪装紧凑；长值用换行/加宽/表内横向滚动与完整详情兜底；中英同步、无 emoji；明暗样式使用既有语义 token。
- 不运行全仓 test/lint、不做真实 PG/Redis/上游 E2E、不做最终视觉验收；预览为离线静态导出 + 本地 mock，不冒充后端 E2E。

## 定向验收

1. 新增布局策略/组件行为回归：`computeLogsTableHeight` 对 1440×900、1366×768、手机与顶部变化的结果，以及 `fillViewport` 下滚动体高度随剩余视口设置、非启用宿主保留 600px 回退；工具栏换行/触控类与详情抽屉自适类可由组件渲染断言。
2. 保留现有使用记录页/虚拟表/筛选/详情/全屏/刷新/权限测试；更新因表体高度策略而变化的旧断言（不再钉死仅 600px）。
3. 跑受影响定向测试与窄 TypeScript 检查（不跑全仓 lint/test）。
4. 离线预览：`reference/astra-lane-e/fixture.mjs` 固定同一份脱敏长值数据（管理员/普通用户、中英、明暗、错误/重试/审计损失字段齐全），`preview-server.mjs` 注入 `window.__CCH_BOOTSTRAP__` 并 mock 日志页所需 `/api/v1` 完整形状；通过 `--dist` 指向基线导出或改后导出即可用同一 fixture 对照 before/after。Planner 负责集成后的唯一终局 UI 构建、本机预览与 browse 实测。

## 离线预览重跑说明

```bash
# 0) fixture/路由形状自检（无需构建、无网络）
node reference/astra-lane-e/preview-server.mjs --check

# 1) 改后导出（由 Planner 集成后执行唯一终局构建；本 lane 不重复跑最终视觉验收）
bun run build
node reference/astra-lane-e/preview-server.mjs --dist out --port 4173
# 或直接：node reference/astra-lane-e/preview-server.mjs --port 4173

# 2) 基线 before：在基线提交 217e1cbd 的导出目录上启动同一服务器与同一 fixture
node reference/astra-lane-e/preview-server.mjs --dist /path/to/baseline-out --port 4174
```

访问与切换：

- 管理员：`http://127.0.0.1:4173/en/dashboard/logs/`（默认）
- 普通用户：`.../en/dashboard/logs/?role=user`（bootstrap 注入 `role=user`、`key.canLoginWebUi=true`；后续请求用 cookie 保持角色）
- 中文：`http://127.0.0.1:4173/zh-CN/dashboard/logs/`（可拼 `?role=user&theme=dark`）
- 明暗：`?theme=dark` / `?theme=light` 注入 localStorage 与 `html.dark`；也可用页面右上角主题切换
- 对照：before 用 4174、after 用 4173，两边都加载同一 fixture 的 24 行长值日志（含超长模型/供应商/会话、>300 字错误、协议转换损失、竞速输家计费、重放、非计费、拦截行），mock 路由见 `preview-server.mjs` 的 `listMockRoutes()`。
- 该服务器只服务静态导出与内存 mock，不连 PG/Redis/上游；只用于 UI 布局与交互预览，不等价于后端 E2E。

