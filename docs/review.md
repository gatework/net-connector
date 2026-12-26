# 网络 CLI 交互审查记录

本页保留 v0.22.0 的历史审查结果。当前候选以[本轮复核](domain-review.md)为准。

审查对象为本轮开始时的本地工作树，包含尚未发布的改动。迁移基线为下游使用的 v0.21.0。可从[设计决策](adr/0004-lifecycle.md)查阅执行顺序，从[迁移说明](migration.md)查阅外部调用变化。

## 问题和复查入口

| 优先级 | 发现及影响 | 实现位置 | 回归证据 |
| --- | --- | --- | --- |
| P0 | SSH 密码和 CLI 密码曾各自计数。跳板认证后的转发错误也可能触发重试。 | `transport/ssh/auth.go`、`transport/transport.go`、`terminal/session_login.go` | `TestDialer_DialSSHAndCLIPassword`、`TestGraphPasswordSharesAuthenticationBudget`、SSH 跳板和重试测试 |
| P0 | 已准入的操作可能在关闭后继续变更。等待 TFTP 回执和 SFTP 下载也需要取消。 | `connector/lifecycle.go`、`terminal/session.go`、`connector/backup.go` | `TestSession_CloseCancelsUnsentCommit`、`TestCloseRetainsAcceptedLineAndOnlyCleansUp`、`connector/transfer_cancel_test.go` |
| P0 | 仅靠登录时角色会错过运行中主备切换。读取入口曾可发送变更。 | `connector/guard.go`、`terminal.Session.arrive`、`driver.PromptInspector` | `TestRoleLossDuringBatch`、`TestLoginRetainsEarlierHAEvidence`、`TestReadEntrypointsRejectChanges` |
| P0 | 逐条策略可能在首条变更之后才发现静态拒绝条件。 | `connector/preflight.go`、`connector/apply.go`、`netops/apply` 和 `netops/ops` | `TestApplyPolicyStages`、`TestCandidatePreflightChecksActualProcedure`、`TestDeploymentReviewsBatchBeforeCheckpoint`、`TestRuntimeCaptureIsCheckedBeforeSend` |
| P1 | 原回调能取得会话、命令、错误对象和回执。 | `connector/hooks.go`、`terminal/events.go`、`transport/trace.go` | `TestObserverMetadataAndContext`、`TestPolicyMasksAndIsolates`、`TestSensitiveWriteDoesNotDiscloseLengths` |
| P1 | 未获应答的行容易被当成已接受。设备声称上传完成也不能证明服务端已收到文件。 | `ApplyReport.Accepted`、`Unanswered`、`Backup`、motor 和 baseline 收据转换 | 断线、确认后退出失败、TFTP 回执取消和 SFTP 成功对照 |
| P1 | 厂商可导出的嵌入字段允许调用方改变共享能力。包装驱动可能无限解包。 | `vendors/internal/family`、`driver/registry.go`、`driver.As` | `driver/registry_test.go`、`vendors/vendors_test.go`、`vendors/readonly_test.go` |
| P1 | 清单、缓存和归档依赖具体会话，容易混用不同设备或视图的证据。 | `netops/collection`、`ops.CaptureConfig`、`bootstrap.EnvironmentPort` | 延迟拨号、缺失能力、部分结果和身份冲突见 `netops/collection/session_test.go` |
| P2 | 预审为每行分配完整终端命令，即使行中没有签名和规则。 | `connector.commandList` 按索引读取冻结输入，两趟检查共用源数据 | `BenchmarkPreflight` |

## 厂商边界

内建注册表保持 12 个平台的分类优先级。所有平台保留配置读取和只读分类。TFTP 导出仍限原有 11 个平台，Topsec 未声明。检测、保存、检查点、回滚和提交的逐平台能力以 [注册表测试](../vendors/vendors_test.go) 为准。

- PAN-OS 和 StoneOS 解析每次观察到的角色。未知标记按只读处理，缺少标记时保留已有证据。Alteon 仍使用登录横幅。没有角色证据的平台不能推断主备变化。
- Junos 只额外识别经过核对的配置显示管道。Alteon 的菜单查询使用确切命令和锚定模式。测试包含变更菜单、路径跳转、重定向、换行和控制字符反例。
- 对外提供的驱动、策略和传输实现仍需遵守接口契约。语法副本和有界解包保护内建配置，无法保证任意第三方对象内部的线程安全。

## 性能复核

在 Darwin arm64 上用 Go 1.27.5、`-benchmem` 和 benchstat 比较。第一组整套测试与多仓编译重叠，1 MiB 的时间明显波动。第二组设 `GOMAXPROCS=2`，轮换两份测试二进制的先后顺序，各运行 8 轮。读取和渲染耗时的差异均未达到统计显著，1 MiB 常规读取的分配量约为 7.26 MiB。首组 1000 步规程约 51 秒，主要成本是逐条等待提示符稳定。没有为提高基准成绩缩短设备等待时间。

新接口单独比较预审的两种实现，使用 6 轮 300 ms 样本。下表为每批分配字节数和分配次数的中位数，不包含登录和设备 I/O。空策略和空观察者无法代表真实业务回调的耗时。

| 输入 | 初版完整命令副本 | 按需取行 | 分配次数 |
| --- | ---: | ---: | ---: |
| 1 行 | 768 B | 648 B | 10 |
| 100 行 | 14.61 KiB | 3.23 KiB | 10 |
| 1000 行 | 136.61 KiB | 24.61 KiB | 10 |

```sh
GOWORK=off go test -run '^$' -bench '^BenchmarkPreflight$' -benchmem -benchtime=300ms -count=6 ./connector
GOWORK=off go test -run '^$' -bench '^Benchmark(Response|Run|Procedure)$' -benchmem -benchtime=300ms -count=8 ./terminal
GOWORK=off go test -race -shuffle=on -count=100 -timeout=30m ./connector ./terminal
```

## 验证边界

逐字节对话证明命令顺序、未发送路径和证据保留。本地 SSH 测试使用回环服务。取消测试还使用受控的阻塞传输和接收端。尚无本次改动的真实设备或实验室兼容结论。上线前需用目标固件核对登录横幅、主备切换、模式落点、锁释放、提交和文件回执。发生写后断线应回读核验，禁止自动重放。
