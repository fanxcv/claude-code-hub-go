# 集成复核：竞速计时器代次隔离

## 根因与最窄修正

门控本地等待会暂停首字节阈值计时器，再用剩余时长恢复。`time.AfterFunc` 的 `Stop` 不能撤回已排入执行队列的回调；旧回调若在恢复后执行，仅看 `paused` 会误触发备选。每次安装计时器记录代次，暂停时使旧代次失效，回调持锁核对代次后才触发。保留真实到期、剩余时长、单次触发与停止语义，不改变路由、上游重试或预算配置。

## 定向验收

`TestAttemptThresholdIgnoresQueuedCallbackAfterResume` 捕获真实计时器适配层的两代回调：暂停恢复后执行旧回调不得触发，当前代回调执行两次只触发一次。集成 forward 包测试已经通过；另对这一新增用例进行 race 检查。验证命令与退出码汇总在最终验收记录。

修正 Lane D 文档中两处分配次数笔误：原始基准为 37→1，不是 39→1；不重复基准实验。

## UI 浏览器测量补强

第一轮返工后真实 1440 预览仍测到 69px 行、8 行，不能验收：供应商按钮自带 20px 行距，主值三行；长用户名亦三行。另 compact 行把已测 virtualRow.size 当 minHeight，放宽列后仍不能缩回，形成测量反馈锁定。最窄修正为 compact 用户列 128px、供应商列 320px，主值沿原字号采用 leading-tight；compact minHeight 固定为 44px 基线而不是上次测量值，内容仍自然撑高而不裁切。默认宿主仍固定原测量高度，不受影响。可见列总最小宽 1376px，由表内承担必要横滚，不制造页面溢出。组件回归特意在虚拟项给出旧 52px 时断言 compact 仍以 44px 为最小值，防止反馈锁定重现。

定向布局、表组件、供应商 popover 三文件 85 用例通过（退出 0）。另加载后 ref hook 用例通过；视图 20 用例通过。第一次视图检查因 Node 26 实验性 WebStorage 覆盖 happy-dom 导致 localStorage undefined（退出 1）；仅复验失败文件时禁用该实验特性（NODE_OPTIONS=--no-experimental-webstorage），不改业务或测试断言以掩盖故障。整合接缝中的可选列偏好 fallback 参数保留共享默认值，Planner 核对后接纳该最小 opt-in 接缝。
