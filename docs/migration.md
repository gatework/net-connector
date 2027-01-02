# net-connector 迁移指南

## 迁移到 v0.36.0

### 交互脚本

- 在 `connector.Session` 上可先调用 `PreflightScript(ctx, sc)`。它按当前身份、角色和候选配置限制检查脚本，验证全部模式并预审已知业务命令。它不会切换模式、发送命令或触发 `CheckSend`。生命周期事件属于 `OpPreflight`，脚本策略仍收到 `OpScript`。实际执行仍调用 `RunScript(ctx, sc)`，重新预审并逐条检查展开后的命令。
- `terminal.ScriptStep` 与 `script.Step` 新增 `RequireMode` 和 `ExpectMode`，请使用具名字段构造。YAML 对应 `require_mode` 和 `expect_mode`。省略或设为 `any` 沿用旧行为。`mode` 允许导航，`require_mode` 只核对当前提示符。两者均指定具体模式时必须一致。`expect_mode` 检查返回的提示符。`config_sub` 匹配任一配置视图。涉及配置视图的命令需要可写会话。
- 设备意外退出配置视图时，显式模式检查会阻止后续命令，即使设置了 `continue`。模式不符返回 `CodeProtocol` 和 `unexpected_mode`。已有的设备拒绝保留原原因。失败步骤保留发送回执和已匹配证据，不发布捕获值。
- `until` 步骤不能设置具体的 `expect_mode`，紧随的应答不能设置具体的 `mode` 或 `require_mode`。请在最后一次应答上检查返回模式。真实提示符同时匹配提问规则时，按提示符处理。缺少预期提问会停止脚本，避免把应答当成下一条命令。
- `ConsistentLines` 只适用于规程成功签名。请移除脚本 `Expect` 和 `Until` 上的该字段。同一匹配内多个非空同名捕获值必须相同。互斥分支仍可共用捕获名。
- 候选配置平台在首条命令前检查所有步骤的模式、应答规则和风险声明。即便后续命令依赖运行时捕获，已知的配置操作也会提前返回 `candidate_control`。编辑候选配置请使用对应的候选配置接口。
- 只需判断是否含占位符时可用 `terminal.HasPlaceholders(text)`。需要变量列表时继续用 `terminal.Placeholders(text)`，名字按首次出现的顺序去重。

### 策略和回执

- `Preflight` 与 `PreflightSharedLocks` 对每次独立调用检查一次 `CheckOperation`，每条 `CheckPlan` 的 `Step` 都为 1。独立 `Write` 和 `Checkpoint` 的 `Save` 为假，只有独立保存和外层预审保留保存意图。`PreflightApply` 仍按整批编号并向子操作传递保存意图。按步号判断的策略应区分这两种调用。
- 扩展驱动在普通提交时返回有效的 `commit_pending` 会得到 `CodeUnconfirmed` 和 `commit_mismatch`。`ApplyReport.Saved` 为假，`CommitStage.Status` 为 `StagePending`。检查原始响应和 `PendingProof()`，另行核对版本和设备状态。不得自动重放或确认。
- `ssh.Dialer.Fetch` 已读完文件但远端关闭文件失败时返回已读字节数和 `CodeIncomplete`。请丢弃这次输出。TFTP 在下一次预约时清理过期且未认领的预约。停止等待后仍打算重试时可再次调用 `Wait`，确定放弃时请主动取消或释放。

## 迁移到 v0.35.0

- 原调用 `Session.Execute(ctx, p)` 保持可用。重复执行同一声明时可用 `p.Compile()` 取得只读计划，用 `Session.ValidateProcedurePlan(plan)` 检查目标会话的模式支持，再用 `Session.ExecutePlan(ctx, plan)` 执行。计划的零值无效。更改原声明后需要重新编译。
- 脚本可通过 `Session.ValidateScriptPlan(plan)` 提前校验模式。连接器在调用策略前完成这项检查。规程和脚本在首条命令前登记所有步骤的 `Reply.Value`，早期步骤也无法捕获这些值。
- 内置上传驱动优先处理设备报告的零字节或失败状态，命中失败签名时返回 `CodeRejected`。同一回包中重复出现的计数或文件名冲突时返回 `CodeUnconfirmed`。自定义驱动可为规程的成功签名设置 `ConsistentLines`，把带命名组的精确签名放在通用成功提示之前。其他类型的签名不支持此选项，默认行为保持不变。
- 脚本和规程应匹配设备实际输出。脱敏标记不再充当成功或失败依据。与已登记保护值有交集的捕获不能写入变量或回执。请避免把这类内容作为后续命令的参数。
- 独立保存及其预审均向策略和观察者传递 `Save=true`。私有候选部分加载后异常退出，只能在仍同步时丢弃。提交结果不明时会话关闭，请重新核查设备状态，避免重复提交。
- 中止后只有新提示符能证明恢复。H3C、H3C 无线和华为上传只接受传输步骤的成功证据。明确不支持 TFTP 时在预约前返回 `CodeUnsupported`。
- 普通 `Apply` 只在首行允许进入配置模式。批次未结束就回到操作视图时，后续行不再发送，返回 `CodeProtocol` 和 `unexpected_mode`，保留已发回执并跳过保存。`ContinueOnError` 只允许在配置视图内继续处理设备拒绝。需要退出后重新进入时，请拆成两个批次，检查前一批回执后再执行下一批。正常子视图切换和末行退出仍可使用。
- 每个模式至多声明一个 `ModeSpec`。同一模式可对应多条提示符规则。`ModeConfigSub` 要求当前视图的 `Configuring` 属性为真，显式声明优先于内置默认值。
- `ConfigPlan.VerifyOutput` 只在原始首行去除匹配记录提示符和完整命令的回显。优先使用 `RecordedPrompts.Before`，缺失时使用 `Prompt`。原始输出和摘要保持不变。
- 脚本只发布成功步骤的捕获值。缺少 `Until` 问题时，本步声明的变量不会保留旧值或写入新值，已命中的 `Expect` 仍可从 `Evidence` 查阅。
- `driver.Export.Timeout` 只约束实际传输命令及其交互。准备查询仍使用各自时限。之前依赖驱动把短时限延长到 3 分钟的调用方，可用零恢复平台默认值。负值在发送前报 `CodeInvalid`。`BackupOptions.Timeout` 的含义不变。
- 策略调用 `runtime.Goexit` 时，未正常完成的操作及其父操作在没有其他错误时记录 `CodeInternal`。释放名额的观察者异常退出后，仍可重复调用 `Close` 取得关闭错误。
- `Grammar.Login.Timeout` 不接受负值。使用零保留 30 秒默认时限。YAML 的 `answers[].limit` 请填写非负整数，省略或填零表示最多应答一次。
- `Grammar.RecordedResponse` 和 `ConfigPlan.Verify` 在过滤异步日志等内容之前执行命令的 `MaxOutput`。按传入正文的字节数计算，行间各计一个 LF，不补算未录制的回显或提示符。超限返回 `CodeLimit`，请检查采集范围和原始记录。
- `Backup.WaitReceipt` 对本次 TFTP 预约核对文件名和指定来源。错配时返回 `receipt_mismatch` 和原回执，调用方仍需清理回执中的文件。延迟回执不能单独证明备份成功。接收后读取文件遇到取消或超时，分别报告 `CodeCancelled` 或 `CodeTimeout`。

## 迁移到 v0.34.0

脚本可按步骤限制响应字节数。Go 中使用 `terminal.ScriptStep.MaxOutput`（`int64`），YAML 对应 `script.Step.MaxOutput`（`script.ByteLimit`）。请使用具名字段构造结构体。

```yaml
name: clock
steps:
  - send: display clock
    timeout: 15s
    idle: 5s
    max_output: 4096
```

省略或填零沿用会话与请求限额。正整数只能收紧当前步骤的上限，分页不会重置累计额度。所有步骤在首条发送前校验。超限返回 `CodeLimit`，保留发送回执，停止脚本，即使设置了 `continue` 也不会执行下一步。累计输出超限时尝试中止并重新同步，待匹配输入越界时关闭会话。请勿自动重放已发送的命令。

原来用负数选择默认值的调用方请改为零。会话超时与输出上限、命令和脚本的超时与空闲时限、备份超时、Telnet 连接超时、TFTP 文件上限、预约有效期与超时均拒绝负数。Telnet 保持构造函数签名，在拨号前返回错误。`PromptSettle` 的负值仍表示关闭稳定等待。

## 迁移到 netops v2

v0.29.0 与 `github.com/gatework/netops/v2` v2.0.0 及 `github.com/gatework/expect` v0.12.0 一起构建。升级应用时，先暂停变更并清点未决回执。在独立工作区完成下列迁移，再用模拟设备验证。回退前应人工确认已经发送的命令，禁止重放。

| 旧调用 | 更新方式 |
|---|---|
| `CanConnect(ctx, d) bool` | `CheckCredentials(ctx, d) error` 保留认证失败、凭据缺失、超时和取消的分类。自动刷新命中缓存或处于退避期时跳过检查。 |
| `Collect(ctx, commands)`、`CollectBounded` | 统一为 `Collect(ctx, commands, b)`。显式传入 `nil` 仍继承上下文预算。自定义会话要在保留每条结果前完成扣减。 |
| 使用默认选项绕过身份核对 | 所有写入要求已核验身份。未配置清单名称、无主机名提示符、匹配失败或 HA 角色无写权限都会拒绝写入。读取结果保留 `Session.Identity()` 与 `cache.Receipt.Identity`。 |
| `BackupOptions.Save`、`Backup.SaveStage` | 已移除。备份按所选来源读取现有内容。需要保存时，另建审批和回执，独立判断传输结果。 |
| `Options.Identity`、`IdentityPolicy`、`WithIdentity` | 移除身份强度选项。静默告警使用 `Options.SuppressIdentityWarning` 或 `bootstrap.WithoutIdentityWarning()`。告警与写入资格独立。 |
| `Save(ctx) error`、`ops.Saver` | 已审批部署与独立保存使用 `ops.ReviewedSaver`。先用 `CheckSave` 核对摘要，意图持久化后用 `ops.ConfirmSave` 调用 `SaveReviewed`。失败也要保留回执。直接调用底层 `Session.Save` 不提供审批保证。 |
| 从敏感命令正文读取结果 | 使用 `Verdict`、`Issues` 和规程的正向证据。敏感步骤省略正文、拒绝命名数据捕获，录像在第一次敏感写入前永久停止。 |
| 从通用采集恢复配置 | 使用授权的 `ConfigCapture` 或 `Backup`。普通查询可能已屏蔽会话凭据，有独立的查询摘要。 |
| 依赖原始环境或日志标签 | `WithRecorderProvider` 仅读取以下白名单。通过 `WithLogger` 注入应用日志，使用应用维护的关联标识，禁止把会话标签写入日志。 |

创建独立保存计划时调用 `connector.SaveDigest(driver)`。将摘要、目标设备、配置基线与调用方授权范围一起纳入计划。执行时获取目标租约，核对实时配置和获批摘要，并将获批规程摘要传给 `session.SaveReviewed(ctx, approved, register)`。回调 `register` 在策略允许首条业务命令后执行一次，持久化失败即终止。执行时不重新签发批准。

`Attempted` 表示传输层已经接手命令，`Sent` 表示完整写出，`Confirmed` 表示收到了驱动声明的成功证据。当前驱动没有独立回读启动配置，`StartupVerified` 保持为假。若 `Uncertain` 为真，先查询设备和执行记录再做人工处置。关闭失败单独报告。

## 从 v0.24.0 升级到 v0.25.0

本版要求 `github.com/gatework/netops v1.0.0`，沿用 `github.com/gatework/expect v0.10.0`。由于 netops 的模块路径不变，同一个构建中直接依赖 netops 的包也会选择 v1。请先读[切换与恢复手册](https://github.com/gatework/netops/blob/v1.0.0/docs/v1.md)，再在隔离分支验证。

```sh
GOWORK=off go get github.com/gatework/net-connector@v0.25.0 github.com/gatework/netops@v1.0.0
GOWORK=off go mod tidy
GOWORK=off go test -race ./...
```

- 会话继续实现 `ops.Session`。将对 `ops.ConfigReader` 的依赖切换至 `ops.ConfigCapturer`，用 `ops.CaptureConfig(ctx, session)` 同时取得经过核验的正文及原始响应。失败时只保留证据，不能使用正文。
- 先暂停写入，核实尚未完成的变更。v1 私有数据使用新目录，旧资料仅供离线核查。在新环境重新采集、生成计划和审批。回退二进制前先复核在途结果，严禁自动重放已发命令。
- 如应用仍依赖 netops v0 的 API 或数据格式，先固定 `net-connector v0.24.0` 及其依赖，待调用链迁移完毕再切换。

## 使用 netops v1 的平台能力

应用从 `github.com/gatework/net-connector/profiles` 选择平台能力。该包只提供命令、方言和解码函数。设备读写通过会话执行，邻居分组、描述审计和变更验证仍由 netops 负责。

| 原入口 | 应用入口 |
|---|---|
| `facts.Lookup(platform)` | `profiles.Facts(platform)` |
| `neighbor.Lookup(platform)` | `profiles.Neighbor(platform)` |
| `describe.Lookup(platform)` | `profiles.Description(platform)` |
| `iface.Key(name)` 等别名方法 | `profiles.Interfaces().Key(name)` |
| `config.Cisco()`、`config.Comware()` | `profiles.Cisco()`、`profiles.Comware()` |

读取设备事实时按探针命令的顺序提供等长的响应列表。描述变更通过 `change.NewCodec(describe.Fingerprint, describe.Decoder(profiles.Description))` 构建编解码器，再用 `codec.NewPlan` 生成计划。审批后重新采集邻居和配置。变更基线包含邻居的本地端口、远端系统、远端端口、机箱标识、协议和重复次数，记录顺序不影响判断。旧计划须重新审阅。

### 按需创建录像

`terminal.RecordWith(open)` 适配返回具体录像类型的工厂。直接提供工厂可使用 `bootstrap.WithRecorder`。依赖合并后环境设置的应用可使用 `bootstrap.WithRecorderProvider`。两者以最后一个选项为准。返回 nil 工厂表示禁用录像。已启用的工厂每次打开都必须返回有效对象或错误。

`EnvironmentPort` 首次普通在线初始化成功后复用拨号器。提供函数只收到独立的设置副本，键限于 `EXPECT_RECORD`、`EXPECT_RECORD_DIR`、`EXPECT_RECORD_REQUIRED`、`EXPECT_RECORD_MAX_SIZE`、`EXPECT_RECORD_MAX_AGE`、`EXPECT_RECORD_FORMATS`、`HOME` 和 `GATEWORK_ENVIRONMENT`。离线构造端口不解析设置。经 `WithCredentialFile` 固定部署凭据时不调用提供函数，也不启用录像。

使用 netops v1 的应用可以显式注入 `netops/store/recording`。需要录像时，在应用的有效环境中设置 `EXPECT_RECORD=on`。

```go
// nboot 为 netops/bootstrap，ncboot 为 net-connector/bootstrap。
target := recording.Target{
    Root: env.DataRoot(), Home: env.Home,
    Module: env.App, Environment: profile.Name,
}
port := ncboot.EnvironmentPort(env, profile, ncboot.WithRecorderProvider(target.Recorder))
```

指定模块时，录制结果默认进入对应环境数据库的私有表。只提供数据根目录时，文件默认写入 v1 数据目录下的 `expect`。设置 `EXPECT_RECORD_DIR` 可将这两种目标改为指定目录的 `v1` 子目录。清理不会读取或删除旧格式目录。文件权限为 0600，日期目录为 0700。默认格式为 `log,cast`，通过 `EXPECT_RECORD_FORMATS` 选用文本、asciicast v2 和只记方向、字节数及开闭事件的 `jsonl`。每种格式默认上限为 100 MiB（`EXPECT_RECORD_MAX_SIZE`）。默认保留 720 小时（`EXPECT_RECORD_MAX_AGE`），设置为 0 关闭清理。要求录像失败时终止会话可设置 `EXPECT_RECORD_REQUIRED=on`。

## 从 v0.23.0 升级到 v0.24.0

使用 `expect v0.10.0` 和 `netops v0.26.0`。应用继续通过工厂注入录像。`connector.NewDialerFromEnv` 仍可用。使用 `bootstrap.EnvironmentPort` 时，普通连接可共享拨号器，经 `WithCredentialFile` 固定部署凭据的调用单独组装且不录像。

| 原调用或做法 | 新入口 |
| --- | --- |
| 环境构造后自行核对提示符 | 连接器强制核对身份。仅需关闭警告时使用 `bootstrap.WithoutIdentityWarning()`。 |
| 自行包装驱动或复制厂商实现以匹配别名 | `Registry.WithAliases` 返回新注册表，保留原有能力。 |
| 应用解析终端语法或构造 `terminal.Response` | `driver.ReadConfigPlan(d)` 提供有序的 `Commands()` 和单步归档核验 `Verify(command, prompt, body)`。多步读取需运行完整过程。内建平台无提示符的旧资料仍可用 `bootstrap.CleanConfig`。 |

启用强制身份校验后，先检查清单设备名和提示符主机名是否一致。身份无法证明时仍可读取，变更会被拒绝。详情见[设计说明](design.md)。

### 本轮调用方切换

`ops.Dialer`、`ops.Session`、`ops.ConfigReader` 不变。新增字段的结构体应采用具名字段构造。

| 旧用法 | 迁移与约束 |
| --- | --- |
| 在策略、观察回调中读取 `ctx.Value` 或原始取消原因 | 在调用前使用 `connector.WithCorrelationID`，从 `Check`、`Event` 取 `CorrelationID`。仅允许 1 至 64 位 ASCII 字母、数字、点、下划线和连字符。其他值清空。每个会话与操作还有独立的 ID |
| `Script.PlannedCommands()` | 先 `plan, err := sc.Compile()`，用 `plan.Checks()` 查看已遮蔽的静态命令和原始步骤号，用 `RunScriptPlan` 执行。外部策略不能绑定接收原文的 `ValidateCommands`。使用连接器时继续调用 `Session.RunScript` |
| 对零值 `Response` 调用 `OK()` | 现在返回 false。收到响应也要检查返回错误，尤其是 `ExpectMode` 落点异常 |
| 用 `Write`、`Run`、脚本或候选正文发送锁、提交、退出等控制命令 | 候选平台仅允许驱动确认的普通读取走原始入口，不支持 `Until` 续答。私有候选使用 `Load`、`Commit`、`Discard`。Junos 正文仅允许 set、delete、activate、deactivate，PAN-OS 仅允许 set、delete。未配对引号、控制字符、分号、管道、与号、尖括号、反斜杠、反引号及花括号均拒绝 |
| `ConfirmCommit(ctx)`、驱动 `ConfirmProcedure()` | 使用 `proof, ok := s.PendingProof()` 保存原提交证明，复核设备后调用 `s.ConfirmCommit(ctx, proof)`。驱动 `ConfirmProcedure(commitID)` 必须能按 ID 条件确认且回显同一 ID。旧的时间、账号与倒计时不足以构造证明。内建 Junos 只支持普通提交，不要自动降级 |
| `Apply` 或 `Commit` 直接操作 PAN-OS | 先 `PreflightSharedCommit` 和 `PreflightSharedLocks`。业务侧管理审批、配置版本与归属，`LockShared` 接受 `driver.SharedLock`，`CommitShared` 接受 `[]change.Command`。连接器无法替调用方确认双锁。发现失锁或不明结果时停止，禁止重放 |
| 只检查 `Saved`、`RolledBack`、`Commit` | 同时检查 `err`、`NeedsReview()`、`CheckpointStage`、`SaveStage`、`RollbackStage`、`CommitStage`。空指针表示无该阶段回执。已证明的效果即使清理报错也要保留 |
| `transport.FetcherOf(d)` | 使用 `transport.Dial(ctx, d, target, auth, window)` 返回的 `Connection.Fetcher`，或由自定义拨号器显式设置。禁止回退到未拨通的端点 |
| 备份报错后直接忽略返回对象 | 可恢复 TFTP 通过 `WaitReceipt(ctx)` 领取迟到文件或 `ReleaseReceipt()` 放弃。仅在当前进程中有效。已交接的文件包含校验失败时的 `Received.Path`，清理由调用方负责，重复领取同一路径不产生新文件 |

### 升级顺序

1. 固定上述正式版本与本模块 v0.24.0，先编译所有使用公开接口的包。传输、脚本、策略与候选接口的迁移应在同一应用版本完成。
2. 检查现有待确认提交，在原有流程内核实归属并完成处置。不能用历史倒计时生成证明。检查 PAN-OS 双锁持有者和候选差异后再恢复写入。
3. 调用方先做只读对照，再演练写入中断、部分成功与回执迟到。独立构建使用 `GOWORK=off make check`，与跨仓联测分开记录。

## 应用接管会话录像

`net-connector v0.23.0` 使用 `expect v0.9.0` 提供的 `WithTap` 和 `WithRedaction`。旧版环境变量不会自动创建文件或写入环境数据库。已有文件由应用保管。

| 旧调用 | 新调用 |
|---|---|
| `record.Disabled()` | 省略 `Recorder` 字段。 |
| `connector.RecorderFromEnv`、`record.New`、`*record.Recorder` | 由应用解析配置并实现 `terminal.Recorder`。将工厂传给 `connector.Options.Recorder`、`terminal.Options.Recorder` 或 `bootstrap.WithRecorder`。 |
| `connectortest.Replay`、`CastSteps` | 由应用解码样本，再用 `connectortest.Start` 驱动脚本对端。 |

工厂为每个会话创建独立对象。打开成功后，终端负责在最后一次脱敏交付后调用一次 `Close`。`Sent` 表示待发送文本。确认写入量时检查操作回执。应用在方法返回后仍需使用字节时先复制，并为存储 I/O 设置时限。

```go
func sessionOptions(open terminal.Recorder) connector.Options {
    return connector.Options{Recorder: open}
}

func recordingPort(env nboot.Env, profile nboot.Environment, open terminal.Recorder) ops.Dialer {
    return ncboot.EnvironmentPort(env, profile, ncboot.WithRecorder(open))
}
```

`nboot` 指 `netops/bootstrap`，`ncboot` 指 `net-connector/bootstrap`。可运行的内存实现见 [terminal/replay_test.go](../terminal/replay_test.go)。

同级项目的迁移检查点如下。按应用的留存要求决定是否注入实现。

| 直接使用旧接口的项目 | 需要检查的调用 |
|---|---|
| `baseline`、`motor` | 删除显式禁用参数。 |
| `netops-cli` | 删除禁用参数。将 `record.ErrConfig` 的处理移至应用配置入口。 |
| `fabric`、`firemon` | 替换 `*record.Recorder` 与 `connector.RecorderFromEnv`，同步调整配置校验测试。 |
| `wireless` | 更新引导配置中的录像器类型，调整显式禁用和无效配置的测试。 |
| `swtele` | 测试中不再由拨号器报告 `record.ErrConfig`。 |

## 从 net-connector v0.21.0 迁移

`net-connector v0.22.0` 与 `netops v0.25.0` 配套使用。移除旧入口，保留 netops 的 `ops.Dialer`、`ops.Session`、`ops.ConfigReader`。升级前应核对所有直接或间接引用旧接口的模块。

```sh
GOWORK=off go get github.com/gatework/netops@v0.25.0 github.com/gatework/net-connector@v0.22.0
```

## API 对照

| 原调用 | 迁移方式 |
| --- | --- |
| `Options.Hooks`、`[]connector.Hooks` | 注册 `Options.Policies []connector.Policy` 与可选 `Options.Observe connector.Observer`。完整示例见 [ExamplePolicy](../connector/example_test.go)。 |
| `Before`、`BeforeCommand` | `CheckOperation`、`CheckPlan`、`CheckSend`。规则需覆盖预审和实际发送。不要在预审中计费、写入设备或占用不可重入的锁。 |
| `OnOpen`、`OnClose` | `CheckReady` 可拒绝已登录会话。观察 `SessionReady`、`SessionClosing`、`SessionClosed`。关闭不允许策略阻止。 |
| `After`、`AfterCommand`、`ObserverHooks` | `OperationFinished` 与 `TerminalEvent` 中的 `terminal.CommandDone`。用 `Attempted` 区分未发送与有写入证据的命令。 |
| `Operation`、`CommandInfo`、`Outcome` | `Check` 用于决策，`Event` 用于统计。错误和完整回执由操作的返回值交给业务调用方。 |
| 自定义 `transport.Dialer.Dial` 直接返回流 | 返回 `transport.Connection{Stream: stream, PasswordUsed: used}`。只有目标登录密码已交付时设置 `used`。失败时释放资源，认证后错误用 `transport.AfterAuthentication` 包装。 |
| `terminal.Options.Guard` 取得完整命令，`Observe` 无上下文 | 使用 `func(context.Context, terminal.CommandCheck) error` 和 `func(context.Context, terminal.Event)`。协议应答不进入策略。自建终端需传入 `terminal.Credentials.PasswordUsed`。 |
| 直接修改内建厂商对象的嵌入字段 | 通过厂商构造函数或 `vendors.Builtin().Lookup` 获取驱动。用 `driver.Override` 编辑独立语法副本，用 `driver.As[T]` 查询可选能力。 |
| 用 `Show` 执行锁定、变更或未知命令 | 运行配置平台通过 `Write`、`Apply` 或受守卫的 `Run` 变更。候选平台使用上文的专用事务入口。确认读命令有驱动规则及对话证据，再加入读取清单。未经确认的读取会返回 `not_read_only`，写保护可能更早拒绝。 |
| `bootstrap.OpenConfigurations(ctx, env, profile)` | `collection.OpenConfigurations(ctx, env, profile, ncboot.EnvironmentPort(env, profile))`。类型改为 `*collection.Configurations`，访问清单用 `Inventory()`。仅离线读可传 nil 拨号器。 |
| `Configurations.Collect` 依赖具体会话，或自行断言 `ConfigCapture` | 回调参数改为 `ops.Session`，附加证据用 `ReadAnnotated`。调用 `ops.CaptureConfig(ctx, s)` 获取校验后的文本和原始采集证据。能力缺失直接报告不支持。 |

使用环境端口时，先建立应用层引用，再按需解析凭据。

```go
// ncboot 对应 github.com/gatework/net-connector/bootstrap
// collection 对应 github.com/gatework/netops/collection
port := ncboot.EnvironmentPort(env, profile,
    ncboot.WithPolicies(policy), ncboot.WithObserver(observe))
source, err := collection.OpenConfigurations(ctx, env, profile, port)
if err != nil { return err }
for _, d := range source.Inventory().All() {
    observation, err := source.Read(ctx, d, cache.ModeOffline)
    if err != nil { return err }
    consume(observation)
}
```

`FromEnvironment` 也接受这两个选项。直接调用原参数列表依然有效。将构造函数作为函数值传递时，须调整函数签名或包一层闭包。

## 业务行为

- 用 `Session.Preflight` 预审独立的 `Write` 调用及可选检查点、保存。先申请业务锁再调用 `Apply` 的流程，改为先调用 `PreflightApply`。两者均不发送设备字节。实际操作重复核验，不能把预审成功当作长期授权。
- `apply.Run` 在实时基线检查后对可选 `apply.WritePreparer` 传入命令副本。演练和已满足的计划跳过该阶段。`ops.Deploy` 对实现 `ops.Preflighter` 的会话在创建检查点前执行预审。
- 敏感行须由生产方标记 `Sensitive`。策略看见 `secret.Mask`。候选整体提交接口仅接受普通字符串，带敏感标记的整批候选提交会被拒绝。不要清掉标记继续发送。
- 对 `ApplyReport` 使用 `Accepted()`、`Rejected`、`Unanswered()` 和 `Commit`。发送后断线时结合写入回执和最终配置复查。取得待确认提交的完整 `CommitProof` 后，另行校验再调用 `ConfirmCommit(ctx, proof)`。
- 事件处理须并发安全、迅速返回。跨 goroutine 到达顺序以同一会话的 `Sequence` 为准。禁止从回调重入该会话。观察默认关闭，无新增事件持久化。详见 [ADR 0004](adr/0004-lifecycle.md)。

## 按仓库切换

| 仓库 | 变更和回归重点 |
| --- | --- |
| netops | 配置采集服务、附证据读取和部署预审。保留原有核心端口。 |
| net-connector | 传输、登录、终端、驱动、公开回调、候选与备份。移除旧配置采集服务。 |
| wireless | 使用已有部署端口，核对控制器全量、单终端、漫游、射频和黑名单读取。 |
| fabric | 使用共享配置源，在创建检查点前核对整批命令和保存，真正下发时复核。 |
| firemon | 配置、版本和 HA 角色来自同一会话。运行配置预审包含保存。原有候选隔离要求继续有效。 |
| bam-cli | 从传输结果接管流，继续由调用方关闭。 |
| baseline | 配置源迁移。PAN-OS 加锁与解锁走 `LockShared`，检查双锁所有权，并在申请锁前预审真实提交。 |
| swtele | 统一使用 `ops.CaptureConfig`，保留部分采集结果。 |
| netops-cli | 整批脚本标为敏感，预审先于首条写入意图，部署后仍做配置回读。 |
| motor | 通过连接器执行整批脚本，直接使用终端的写入证据。读取回执也检查驱动权限。未能证明共享候选隔离时仅评估，拒绝下发。 |
| net-mcp | 间接依赖构建检查，无源码变更。 |

## 验证与发布顺序

在同一父目录放置上表各仓。联调至少需要 motor 在 go.mod 声明的 Go 1.27.4。脚本按当前工具链创建临时工作区，保留每个仓库已存在的 `go.work`。无参数执行全套竞态测试和 net-mcp 构建。传入命令可缩小验证范围。

```sh
./scripts/check-workspace.sh
./scripts/check-workspace.sh go test -race ./connector ../netops/ops ../firemon/deploy
./scripts/check-workspace.sh go -C ../net-mcp build -o /dev/null ./...
GOWORK=off make check
GOWORK=off make fuzz
```

1. 先验证上游各自的固定依赖，联调所有新源码。多模块工作区的测试不能代替单模块架构检查。
2. v0.25.0 依赖 netops v1.0.0 和 expect v0.10.0。先确认两者的正式标签可用，再发布连接器。每个模块都运行 `go mod tidy` 与 `GOWORK=off make check`。
3. 各应用按实际导入的包验证兼容性。先迁移仍依赖旧录像接口的包，再统一升级依赖它们的聚合工具。用真实已发布版本更新依赖，发布分支不保留本地替换。
4. 每一层用 `GOWORK=off go list -m all` 核对最终选择的版本。出现不一致时暂停切换，回退整套依赖与二进制。已下发的变更按执行记录和设备回读处理，不能因软件回退而重放命令。
