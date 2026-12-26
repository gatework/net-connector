# net-connector 迁移指南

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
| 用 `Show` 执行锁定、变更或未知命令 | 将变更送至 `Write`、`Apply` 或受守卫的 `Run`。确认读命令有驱动规则及对话证据，再加入读取清单。未经确认的读取会返回 `not_read_only`，写保护可能更早拒绝。 |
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
- 对 `ApplyReport` 使用 `Accepted()`、`Rejected`、`Unanswered()` 和 `Commit`。发送后断线时结合写入回执和最终配置复查。已收到待确认提交证据时保留 `Deadline`，另行校验后才调用 `ConfirmCommit`。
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
| baseline | 配置源迁移。PAN-OS 加锁与解锁走显式敏感写入，检查锁所有权，并在申请锁前预审真实提交。 |
| swtele | 统一使用 `ops.CaptureConfig`，保留部分采集结果。 |
| netops-cli | 整批脚本标为敏感，预审先于首条写入意图，部署后仍做配置回读。 |
| motor | 通过连接器执行整批脚本，直接使用终端的写入证据。读取回执也检查驱动权限。 |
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

1. 先验证 netops 和 net-connector 各自的固定依赖，联调所有新源码。多模块工作区的测试不能代替单模块架构检查。
2. 获得发布授权后先发布 netops，再让 net-connector 固定该正式版本并发布。保留已有 expect 正式依赖。每个模块都运行 `go mod tidy` 与 `GOWORK=off make check`。
3. 同一升级窗口先更新 wireless、fabric、firemon、bam-cli，再更新依赖它们的 baseline、swtele、motor，然后更新 netops-cli 和间接依赖 net-mcp。用真实已发布版本更新依赖，发布分支不保留本地替换。
4. 每一层用 `GOWORK=off go list -m all` 核对最终选择的版本。出现不一致时暂停切换，回退整套依赖与二进制。已下发的变更按执行记录和设备回读处理，不能因软件回退而重放命令。
