# MCP 服务中的设备连接

## 使用边界

MCP 只调用已登记的领域操作。领域模块核对授权、环境、设备范围和业务参数，再由受信任的装配代码提供驱动、凭据及拨号器。服务不开放任意 CLI 命令、脚本、自动应答、凭据、本地文件系统路径或终端句柄。修改配置仍须遵循所在领域的审批、租约与执行回执流程。

## 已支持

- 通过 `Dialer.Open` 或 `Dialer.Port().Open` 限定会话所有权。调用方分别处理操作错误和关闭错误。手动使用 `Dial` 的调用方负责关闭会话。
- 服务启动时构造 `connector.NewLimiter`，每次请求通过 `connector.WithLimiter` 注入同一个实例，跨拨号器限制总连接和每个地址的连接。拨号器内的 `PerDevice` 仍然生效。独立 SFTP 连接也计入配额，详见[路由、连接数和回收](design.md#路由连接数和回收)。会话同一时间只接纳一个业务操作。取消、超时或失步后应检查错误与回执，不能重放不确定的写入。
- `Collect` 在发送前检查整批命令的只读属性。驱动规则控制分页、未知问题和成功证据。单条命令的期限覆盖模式切换、分页和自动应答。登录横幅和每条响应分别受 `MaxOutput` 约束。
- 在每个顶层请求创建 `budget.New(budget.Limits{})`，用 `budget.WithContext` 传递。命令的 `MaxOutput` 只能降低会话上限。登录、准备、识别与采集按实际响应消耗额度。每次交互都要先取得在途额度，读取时限制待匹配和输出字节，保留前原子核对余额。文件传输还受独立大小上限约束。共享连接池不意味着共享不同请求的字节额度。
- 会话装饰器统一实现 `Collect(ctx, commands, b)`，转发时保留请求上下文和显式预算。将 `Session.Identity()` 传给查询结果，避免把未核验身份的采集结果当成变更授权。
- 观察者接收元数据。策略可以否决操作，不能修改即将发送的命令。原始输出和凭据不得进入服务错误或遥测。

## 本轮修正

1. `Collect` 先复制出只读命令序列，并在校验、策略检查、执行和采集回执中共用该序列。即使没有安装策略或观察者，回调复用调用方切片也不会改变后续命令。显式重复的读取按原顺序分别记录，跨请求去重由领域调度方决定。
2. 在调用观察者之前先登记异常退出时的清理动作。登录完成、操作开始或结束、登出开始时，若观察者调用 `runtime.Goexit`，清理逻辑仍会执行。使用同一拨号器的后续请求可再次拿到设备配额。
3. 自动应答送达后若设备在最终确认前断开，保留已发送的规则名及原命令写入量。回执维持 `Unanswered`，不把已应答视为保存成功。超限响应也不能当作完整证据使用。
4. 传输完成回调正常返回前，SSH、Telnet 和测试拨号器持有连接。回调异常退出时关闭未交付的流。分页、回复或提问期间的观察者退出会使会话失效，禁止继续发命令或尝试登出。观察事件保留已发送、结果未知的事实。
5. 必需接口中的有类型 nil 值在装配时被拒绝。动态路由返回 nil 时使用默认传输。凭据、拨号、文件下载错误仅公开稳定分类及允许的原因，保留底层错误链和认证后禁止重试的约束。取消后才返回的文件不能确认备份成功。
6. 终端日志仅转发允许的流元数据，省略命令及回显长度、累计流量、规则名称和诊断尾部。应用只应记录公开错误，不能记录解包后的适配器原文。

## 缺口与验收

连接配额的边界是同一服务进程内的共享实例。持续服务还需在上层协调多进程并发、请求总期限和多命令的总输出。回调应及时返回，异常退出清理无法解决永久阻塞。真实设备的 HA 切换、断线后候选状态和厂商分页格式仍需在获准的实验环境核对。

在本模块目录执行以下离线检查。

```sh
go test -race -p 1 -parallel 2 -shuffle=on -count=1 ./...
golangci-lint run -j 1 ./...
```

| 验收项 | 回归测试 |
|---|---|
| 校验身份和保存规程，登记失败零发送 | `TestIdentityAlwaysGuardsWrites`、`TestReviewedSave` |
| 预算覆盖登录、识别、文件及嵌套读取 | `TestPreparationAndDetectionShareBudget`、`TestSFTPUsesAvailableBudgetWithoutWaiting`、`TestCollectionBudget` |
| 整批只读预检、回调复用切片、重复命令顺序 | `TestReadEntrypointsRejectChanges`、`TestCollectKeepsReviewedCommands` |
| 路由端口校验和回调隔离 | `TestInvalidRouteDoesNotLookupCredentials`、`TestRouteCallbacksReceiveIndependentDevices` |
| 跨拨号器配额、独立文件连接和等待取消 | `TestSharedLimiter`、`TestFileConnectionDoesNotWaitOnOwnSlot`、`TestLimiterWaiterHoldsNeitherPool` |
| 设备断开后的最后一条应答、写入量与关闭错误 | `TestPeerDisconnectRetiresAfterFlight`、`TestIdleDisconnectRetainsCloseEvidence`、`TestCloseAfterPeerDisconnectCancelsFetch` |
| 观察者退出后释放、等待取消和并发配额 | `TestObserverExitReleasesSession`、`TestSlotsWaitersShareOneLimit` |
| 断线回执、输出限额和分页总期限 | `TestUnansweredProcedureRetainsDeliveredReplies`、`TestRunOutputLimit`、`TestCommandTimeoutIncludesAllPages` |
| 并发关闭和写入证据 | `TestCloseRetainsAcceptedLineAndOnlyCleansUp`、`TestApplyUnansweredLine` |
| 拨号完成和交互中途退出 | `TestConnectedObserverExitClosesRoot`、`TestConnectedObserverExitClosesSocket`、`TestObserverExitDuringDialogue` |
| 扩展依赖、错误链与取消 | `TestDialerTypedNilDependencies`、`TestCredentialBoundary`、`TestDialBoundaryPreservesCodesWithoutAdapterText`、`TestSession_CloseCancelsFetch` |
| 登录与敏感命令的调试日志 | `TestSensitiveSendLengthsOmittedFromDebugLog` |
