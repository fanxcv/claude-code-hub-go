# Lane E 浏览器复验返工设计（修订 0）

基线：`9a940fb3406eee98733e3f39bb35835020d5ab4b`（含 `dd65f41`/`0806cdb`/`f297aee` 整合）。证据来自 Planner 静态导出预览：同一脱敏长值 fixture，before 1440×900 zh/admin/light `tableTop=318, tableHeight=600, rowHeight=52, visibleRows=11`；draft-after `tableTop=306, tableHeight=600, visibleRows=4, rowHeights=[139,129,129,129]`；before 手机 390×844 `document.scrollWidth=460`。本文件只记录本次返工设计，不替代原 E 设计。

## 根因核实

1. **表体高度未在加载后重测**：`useViewportTableHeight` 的 effect 只在 `[enabled, targetRef, layoutKey]` 变化时运行；`VirtualizedLogsTable` 首次 `isLoading=true` 返回加载态，滚动体尚未挂载，`targetRef.current` 为空后 effect 直接返回。数据就绪后 `layoutKey`（筛选态）未变，`ResizeObserver` 只观察 `body/documentElement`，页面高度未变时不触发，最终 `height` 保持 `null`，表体停在类兜底 `h-[600px]`。
2. **紧凑列宽过窄导致反向换行**：默认隐藏 IP 后，1440 视口下紧凑列 `provider=140/1.8`、`model=150/1.7` 左右，长供应商 72 字被折成 6 行、长模型 100 字 4 行，再叠加 137 字实际响应模型次级行，行高 129–139px；`visibleRows` 从 11 跌到 4。
3. **次要字段常驻**：供应商路由徽标在行内与名称抢宽，实际响应模型次级行常驻在模型单元格，两者都不是首屏必需，完整值在详情抽屉与现有 popover/tooltip 中已可承载。
4. **手机页横溢**：基线工具栏不换行导致 460px；当前 `flex-wrap` 已改善，但 flex 链缺少 `min-w-0`/`max-w-full`，且表格内层 `min-w` 需确保只在局部滚动容器内生效；另需显式防止页面级横溢回归，同时保持表格内横向滚动。

## 最窄方案

### 1. Hook 在加载后挂接 ref 测量

- `useViewportTableHeight` 改为返回 `{ height, targetRef }`：`targetRef` 是 callback ref，滚动体在加载完成真正挂载时触发 `setTarget`。
- 测量 effect 依赖 `[enabled, target, layoutKey]`：`target` 从 `null` 变为 DOM 节点时即按 `getBoundingClientRect().top` 与 `window.visualViewport?.height ?? innerHeight` 计算；同时监听 `resize`、`visualViewport.resize`，并用 `ResizeObserver` 观察目标元素、`body` 与 `documentElement`。不依赖 resize 事件触发首次加载后测量。
- 表格把 `parentRef.current = node` 与 hook 的 `targetRef(node)` 合并到一个 callback ref，保持虚拟列表滚动容器引用不变；`!fillViewport` 宿主不调用 hook target ref，行为与默认 600px 完全不变。

### 2. 紧凑表格列宽与行高

- compact 列最小宽与 flex 权重按长值 2 行目标重排（时间 48、用户 112、密钥 96、Session 84、IP 96、供应商 300、模型 430、思考 60、协议 64、Tokens 64、缓存 68、成本 78、性能 84、状态 60）；实际最小宽由纯函数 `computeCompactLogsTableMinWidth` 按当前隐藏列动态求和，默认可见列在 1440 下约 1340px，可落入视口；1366 与全量列仅在表格局部横向滚动。
- 行内只保留主值，且不缩字号、不新增 `truncate`/`line-clamp`：
  - 供应商 discovery 路由徽标在 compact 行内改为 8px 路由色点（保留 `data-testid`/`data-route-mode`/`data-winner-origin`/`title`，按钮 `aria-label` 仍含完整路由描述；完整路由与完整供应商在点击 popover 及详情中可见）。
  - 模型实际响应不一致的次级长行在 compact 行内不再常驻；完整值通过现有 model 单元格 tooltip（新增完整 actual 文本）、原生 `title` 与详情摘要（`break-all` 自然换行）可达。
  - 供应商筛选按钮在 compact 中绝对定位到单元格右侧，不占名称宽度。
- 行高保持 compact 估计 44px，行类增加 `leading-tight`，两行主值（约 35px）+ `py-1`（8px）不超过 44px，虚拟行测量后稳定 44px；默认宿主保持 52px、无 `py`/动态测量，不受影响。
- 默认隐藏列（仅使用记录页 compact）：`ip`（原有）+ `performance`、`protocolConversion`、`reasoningEffort` 改为 compact 默认隐藏，仍可在列可见性下拉逐项恢复并持久化（`getHiddenColumns` 增加可选 fallback 参数，默认仍为 `["ip"]`；my-usage 显式传隐藏列，不受影响）。这样核心首屏（时间/用户/密钥/Session/供应商/模型/Tokens/缓存/成本/状态）在 1440 无横滚、1366 仅极小局部滚动；原审计字段均保留在详情与列开关中。

### 3. 手机与详情可达性

- 详情抽屉 compact 已是近全屏（`calc(100vw-0.5rem)`、全高、关闭按钮 44px、页签 44px）；补强 `SummaryTab` compact 下 Session/模型审计/对冲表供应商名 `break-all`/自然换行完整展示，不靠省略号。
- 日志页与视图/表格 flex 链补 `min-w-0 max-w-full` 与根级 `overflow-x-clip`，工具栏保持自然换行与 44px 触控控件；表体局部 `overflow-x-auto` 承担宽表滚动，页面不新增/保留横向溢出。
- 不修改全站样式、DashboardMain/Header、权限、筛选/分页/刷新/导出语义，不动 my-usage 默认。

## 定向验收

1. 新增真实 hook 回归：先以加载态渲染（ref 为空），再切到数据态挂接 callback ref，不派发 resize 事件即可得到 `computeLogsTableHeight` 计算高度，并覆盖 `layoutKey` 变更重测与禁用返回 null。
2. 更新/补充表组件与布局纯函数回归：默认 52px/900px 与无动态测量不变；compact 44px、动态测量、按隐藏列计算最小宽、两行主值类与次级字段披露；手机工具栏/页根防溢类断言。
3. 仅跑受影响定向测试与窄 typecheck；不导出 build、不起浏览器，由 Planner 对唯一终局 after 做视觉复验；原 before 证据不重复。
