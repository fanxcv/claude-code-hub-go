# 手机触控补验

真实浏览器复验发现 SelectTrigger 的默认 data-size 规则使 h-11 最终仅 36px，列菜单和状态入口宽约 38px，自动刷新开关本体不足 44px。最窄方案是在日志专用控件使用 min-height/min-width 保证手机触控下限；开关保留原轨道外观，以原生 label 扩大点击区域；共享表和详情仅 compact opt-in 增大手机入口宽度，sm 以上保持不变。复验补充：列菜单图标在手机隐藏计数后缺少可访问名称，复用既有中英 columnVisibility 词条作 aria-label；菜单选项与展开筛选内的输入/按钮只在本页手机端设置 44px 最小高度。真实 DOM 检查刷新方式、间隔、日期输入和筛选下拉均 44px；菜单可通过 PointerEvent 打开并恢复协议转换列（7/11 → 8/11），44px 菜单项受当前动画 transform .95 影响实际矩形约 41.8px，约 44px 目标仍成立。状态/会话/列菜单入口为 44×44px，开关轨道保持原尺寸，原生 label 53×44px，点击 label 后 auto-refresh true → false。共享活跃会话卡片和全局导航原有样式不在本轮改造范围。

运行：NODE_OPTIONS=--no-experimental-webstorage bun run test -- 使用记录视图与虚拟表定向测试，73 项通过、退出 0；后续仅新增筛选容器的手机最小高度，再定向复验视图。bun run build 的最终导出退出 0，原始日志保留在隔离树 tmp/astra-preview/ui-accepted-build.log。不是全仓测试或真实后端 E2E。
