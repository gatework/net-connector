# 变更记录

## v0.36.0（2027-01-02）

- 新增 `connector.Session.PreflightScript`，可在当前会话上预审脚本且不发送命令。Go 和 YAML 脚本支持发送前、返回后的模式检查。新字段与策略步号变化见[迁移指南](docs/migration.md)。
- 设备已经返回提示符时，重叠的 `Until` 和自动应答规则不再触发发送。同一次匹配中同名捕获值互相冲突时不采信结果。脚本编译拒绝仅适用于规程成功证据的 `ConsistentLines`。
- 独立写入和共享锁按每次调用预审，检查点与保存分开标记。命令、脚本、提交和候选加载在调用时钟等回调前复制输入。
- 普通提交意外获得待确认回执时返回 `CodeUnconfirmed`，保留可核验的待确认版本和截止时间，阻止重复提交。
- SFTP 远端关闭文件失败时不再返回成功。TFTP 在新预约时回收过期且无人认领的旧预约。两种接口都在启动传输前拒绝带类型的空指针。
- 脚本在一次遍历中校验并绑定已知命令。运行时复用静态命令和已匹配主机的提示符规则。只需判断文本是否含变量时可用 `terminal.HasPlaceholders`。
- `scripts/check-workspace.sh` 在符号链接目录下使用一致的物理路径，避免 Go 误判当前模块不属于工作区。

## v0.35.0（2027-01-01）

- 升级 expect 至 v0.12.3，修复可选回显、流式预览和终端重绘时的等待与转发行为。升级前请核对[迁移指南](docs/migration.md)中的应答保护、配置批次和导出时限变化。
- 新增可跨会话复用的 `terminal.ProcedurePlan`。预审和执行共用编译结果，保存审批摘要沿用原格式。
- 规程和脚本按实际回显取证，首条命令前保护全部步骤的应答值。脚本校验模式后才进入策略预审。中止后必须收到新的提示符才能恢复会话，期间的角色降级会持续禁止写入。
- 候选配置异常中断时按已发命令限制后续操作。保留设备拒绝和模式错误，统一保存预审与执行的保存标志。保存登记回调异常退出时记录内部错误。
- 上传成功证据限定到传输步骤，明确拒绝零字节和错误状态。用 `Signature.ConsistentLines` 核对重复回执，计数或文件名冲突时不确认上传。仅支持其他协议的驱动不再预约 TFTP 接收资源。
- 普通配置批次中途离开配置视图时停批并保留已发回执，禁止自动重进和保存。拒绝重复的模式声明。
- 离线核验识别首行的提示符加命令回显，保留原始采集证据。脚本通过全部步骤条件后才发布该步捕获值。
- 统一内置驱动的导出时限。正数只约束传输命令，零沿用平台默认值，负数在执行前拒绝。
- 策略回调异常退出时标记受影响的操作。释放连接名额的观察者提前退出时，后续关闭调用仍可取得原始错误。
- 离线回放和配置核验按命令的 `MaxOutput` 检查原始正文，超限停止判定。
- 在会话开始前拒绝负数登录超时。脚本拒绝小数应答次数，防止 YAML 静默截断。
- TFTP 备份以预约时的文件名和来源核验即时及延迟回执。读取文件时取消或超时保留对应错误分类和回执。

## v0.34.0（2027-01-01）

- 为 Go 与 YAML 脚本添加逐步骤响应上限。分页共用额度，超限保留发送回执并停止后续步骤。
- 统一校验会话、命令、备份和传输的负数限制。旧调用方选择默认值时请使用零，详见[迁移指南](docs/migration.md)。
- 升级 expect 至 v0.12.2，修复组合回显选项并减少纯文本采集的内存分配。

## v0.33.0（2026-12-31）

- 新增驱动可选接口 `TelemetryReader`、`RoutingReader` 和 `DependentReader`，供 SWTele 生成运行态、路由及条件采集清单。
- 校验各平台的只读声明和返回值隔离。沿用现有命令范围，未新增默认采集或自动执行。

## v0.32.0（2026-12-28）

- 托管设备连接统一使用 NetOps 会话额度。连接失败、截止和关闭时归还名额，清理期间禁止新建已取消的任务会话。
- 在共享服务连接池内同时执行环境上限、地址上限及回显预算。新增多进程并发、冲突和异常退出回收测试。
- 新增前台只读采集预算 `bootstrap.LocalCollection`。按工作池宽度同时预留连接和命令在途额度。维持每设备、服务请求和外层预算的限制。

- 托管采集支持连接错峰与按设备退避。只在实际尝试连接后更新失败记录，排队超时不会阻止后续设备采集。
- 新增 `profiles.WithVersionDialects`，按已知平台的语法规则比较配置版本，未知平台按原文比较，原始证据保持不变。依赖升级至 netops v2.12.0。

## v0.31.1（2026-12-27）

- 升级到 netops v2.9.0、expect v0.12.1 和 go-standards v1.4.0，校验独立模块依赖和包边界。设备会话和写入权限保持不变。

## v0.31.0（2026-12-27）

- 复用已编译的方言匹配规则，保留调用者修改返回数据时的隔离性。

## v0.30.0（2026-12-26）

- 升级至 netops/v2 v2.1.0。新增 `WithCredentialSettings`，按选中的设置文件定位可选环境变量文件。停用自动查找时保留显式配置的文件。
- 在 bootstrap 中提供共享 ServiceLimits。独立 CLI 与托管服务可从同一配置装配设备预算，避免每个业务入口重建限制。

## v0.29.0（2026-12-26）

- 切换 netops v2 和 expect v0.12，统一采集预算和凭据检查端口。登录、识别和传输加入请求预算，SSH 在拨号前校验跳板地址。
- 写操作强制验证身份与 HA 权限。读取回执提供身份状态。录像配置只接收白名单，流日志过滤预置属性及每条事件的属性。
- 移除 `Options.Identity` 等身份强度选项。`SuppressIdentityWarning` 仅控制告警。终端按渲染后的字节计算输出上限。
- 移除组合备份保存，提供单独的保存规程摘要、发送前登记与结果回执。详见[迁移指南](docs/migration.md#迁移到-netops-v2)。

## v0.28.0（2026-12-26）

- 最低构建版本统一为 Go 1.27.0，CI 使用 Go 1.27.x。

## v0.27.0（2026-12-26）

- 新增 `connector.NewLimiter` 和 `WithLimiter`，多个拨号器可共享总连接数和单管理地址配额。拨号、平台探测及独立 SFTP 下载同时遵守共享限额和拨号器的 `PerDevice`。
- 使用 `ViaSFTP` 时，CLI 和文件下载各需一个连接。启用总连接或单设备限额时，每项至少设为 2。名额不足时在保存前返回 `CodeBusy`。详见[连接数与回收](docs/design.md#路由连接数和回收)。
- `Session.CollectBounded` 和配置读取按请求预算限制回显，`terminal.Command.MaxOutput` 可收紧单条命令的输出上限。超限时保留此前已完成的响应。
- 在读取凭据前校验路由和端口，隔离路由回调对设备标签的修改。对端断开后先处理在途回执，再释放连接名额。显式关闭仍可取消独立下载或上传回执等待。

## v0.26.0（2026-12-26）

- 统一校验扩展依赖，保留多重错误原因，对外只提供安全的错误信息。
- SSH、Telnet、终端和备份按资源归属清理。发送结果不明时停止后续对话，避免重复执行。

## v0.25.0（2026-12-25）

- 依赖升级到 `netops v1.0.0`，继续使用 `expect v0.10.0`。netops 的配置读取端口、计划和私有数据目录发生变化。升级前请核对[迁移指南](docs/migration.md)。
- 新增 `profiles` 包，承接平台探针、接口别名、配置方言与描述语法。配置脱敏覆盖带空格及未知编码的值。邻居解析拒绝记录与总数相矛盾的回显。
- `terminal.RecordWith` 支持返回具体类型的录像工厂。`bootstrap.WithRecorderProvider` 延迟解析合并后的普通环境设置。默认不录像，固定部署凭据的会话不调用提供函数。

## v0.24.0（2026-12-25）

- 使用 `expect v0.10.0` 和 `netops v0.26.0`。强制身份校验拒绝无证据的前缀。发送命令、密码和自动应答前复核待处理输入。
- 破坏性变更见[迁移指南](docs/migration.md)。候选控制改走专用入口。私有候选加载部分失败后仅可丢弃。Junos 仅开放普通提交，PAN-OS 共享候选需业务方负责双锁和归属核对。
- 按调用隔离固定部署凭据。策略与观察回调仅接收取消、期限与显式关联标识。脚本预审与执行共用编译结果，阶段回执保留已发生的效果。
- 统一配置读取与归档核验。SSH 文件拉取绑定实际拨通的连接，SCP 检查控制行和最终应答。TFTP 支持领取或释放迟到回执。

## v0.23.0（2026-12-25）

- 采用 `expect v0.9.0`，移除录像存储引入的 SQLite 间接依赖。
- 破坏性变更。默认不再录制会话，移除 `connector.RecorderFromEnv`、内置 cast 回放和对 `expect/record` 的依赖。应用显式注入 `terminal.Recorder`。见[录像迁移](docs/migration.md#应用接管会话录像)。
- 在读取设备首包前注册凭据与配置密文规则。关闭会话时先交付脱敏尾部，再关闭应用提供的接收器。
- 应用录像回调发生 panic 或提前退出时，释放传输和设备连接名额，保留可检查的失败原因。

## v0.22.0（2026-12-25）

- 升级传输依赖到 `golang.org/x/net v0.64.0` 和 `golang.org/x/crypto v0.60.0`，清理配置采集迁出后不再需要的数据库间接依赖。
- 破坏性变更详见[迁移指南](docs/migration.md)。使用 `Policy` 和 `Observer` 分离策略与观察，传输返回 `transport.Connection`，内建驱动改用私有组合。清单、缓存与配置归档入口移到 `netops/collection`。
- 统一 SSH 与带内密码额度。每次提示符更新可用的 HA 证据，写权限一旦丢失就保持只读。读取入口拒绝未获驱动确认的命令。
- 整批预审后逐条复核。关闭会取消进行中的等待和传输，保留已发送命令的判定、字节数和提交期限。备份完成事件要求完整回执。

- 关闭会话时仅忽略传输层的正常断线。必需录像关闭失败时，即使返回 EOF 或管道已关闭，调用方仍能检查原始错误。
- TFTP 预约到期时，已开始的文件提交不再阻塞等待。超时后文件仍可能提交成功，稍后可再次调用 `Wait` 读取回执。
- `driver.BuildBase` 为运行时语法返回校验错误。内置厂商改用 `driver.MustNewBase`，旧的 `driver.NewBase` 保留原有行为并标记为弃用。

## v0.21.0（2026-12-03）

- 设备会话可将脱敏录像写到所选环境的私有数据库，支持既有的文件记录设置。
- 离线配置读取按设备身份、平台和视图匹配已验证的环境观测。

## v0.20.0（2026-12-02）

- 同一设备会话在一项操作完整结束后才接受下一项操作，并发调用保持命令、回显和回执的对应关系。
- 关闭会话时，预期的断线不再掩盖同时发生的记录或清理错误。由环境创建的会话使用所选环境下的工具目录保存录像。

## v0.19.0（2026-12-02）

- 恢复六个厂商驱动的原生配置导出、文件名与内容回执校验，以及 SSH 归档工作进程所需的认证通道。终端沿用逐命令写入回执，远端传输凭据参与会话脱敏。

## v0.18.0（2026-12-02）

- 增加命令回显同步、提示符静默确认和显式字符集。连接可通过 `Done` 观察关闭。离线测试可重放 Expect cast，同时保留逐条命令的写入回执。

## v0.17.0（2026-12-02）

- 下发前校验检查点、回滚和确认提交能力。逐行下发回执记录行号、已写字节和发送完成状态，断线或超时的行标为 `terminal.Unanswered`。
- Junos 确认提交回执保留设备认可的时段和分钟数。回退期限从该提交命令的发送起点计算，退出配置模式失败也能查到。
- 重复关闭同一会话返回首次关闭结果，登出、关闭钩子和配额释放各执行一次。厂商驱动使用 `driver.Confirmer` 替换已移除的 `driver.CommitConfirmer`。
- 更新 Expect v0.6.0 和 NetOps v0.18.1。

## v0.16.2（2026-12-02）

- 更新 NetOps v0.17.0，统一配置读取与只读命令的依赖。多步配置仍通过驱动的完整性和候选配置校验。

## v0.16.1（2026-12-02）

- 多步配置读取的正文必须通过整组校验。PAN-OS 回复截断、候选配置变化或后置检查失败时，原始回执保留失败信息，离线查询可继续使用此前已验证的正文。

## v0.16.0（2026-12-01）

- 环境查询在需要联机时装配连接。配置采集复用单次设备登录，保留配置观测时间与会话关闭结果。固定回显可以通过平台驱动的配置完整性检查。

## v0.15.0（2026-12-01）

- 新增环境设备清单、SSH 连接和配置读取入口。离线命中配置缓存时跳过凭据加载；实时读取返回本次采集结果。
- `Session.ConfigCapture` 返回配置正文和原始命令回显，支持同一会话内按配置选择后续探测。

## v0.14.0（2026-12-01）

- CLI 可通过 `NewDialerFromEnv` 复用凭据与会话录制设置。显式提供的凭据和录制器优先。
- 更新 Expect v0.5.0 和 NetOps v0.11.0。

## v0.13.1（2026-12-01）

- 更新共享 NetOps 依赖至 v0.10.0。

## v0.13.0（2026-11-30）

- SFTP 备份通过 `Backup.Binary` 返回非文本文件的原始字节。未知备份方式在保存配置前返回参数错误。
- 更新 Expect v0.4.2 和 NetOps v0.6.0。

## v0.12.1（2026-11-30）

- 更新 NetOps 至 v0.5.4，包含快照读取与缓存清理修复。

## v0.12.0（2026-11-30）

破坏性版本：商用化修复与能力补齐（[ADR 0002](docs/adr/0002-commercial-capabilities.md)），以及借鉴主流 Python 网络库的钩子、候选配置与模式图（[ADR 0003](docs/adr/0003-learning-from-python-libraries.md)）。破坏性改动见下方"破坏性"条目。

- 依赖：固定已发布的 expect v0.4.1 与 netops v0.5.3（v0.5.x 新增事件、调度、设备租约、生命周期、权限与报表；`ops.ConfigReader` 自 v0.4.0 起提供），`make check` 以 `GOWORK=off` 直接通过。

- 修复：
  - HA 备机此前可以 Save、Checkpoint、Rollback，现在与 Write、Commit 一样拒绝。
  - 会话失步（超时、流关闭、中止后未回到提示符）后不再继续发送，返回 `desynced`。
  - 缺少结尾行的配置报 `config_truncated`。
  - Close 先离开配置模式并登出（`Grammar.Logout`），之后才关流。
  - 关闭错误的判定改为 `errors.Is`，不再匹配字符串。
  - Comware/VRP 导出先 `display startup` 取启动文件名。
- 新增：
  - `Session.Apply`：批量下发，支持停止、继续、回滚到检查点。
  - `terminal.Script`/`Session.RunScript` 与 `script` 包（YAML）。
  - `transfer`/`transfer/tftp` 与 `Session.Backup(ViaTFTP)`：以服务端回执核验 TFTP 备份。
  - `Session.Backup(ViaSFTP)`、`transport.Fetcher`/`FetcherOf`、`transport/ssh.Dialer.Fetch`（pkg/sftp，无 SFTP 时回落 `scp -f`）：拉取运维指定的设备文件，错误不携带设备原文。
  - `Options.Identity`、`TransportFor`、`PortFor`、`PerDevice`、`Observer`。
  - `transport.Fallback`。
  - `driver.Detector`/`Fingerprint` 与 `Dialer.Detect`。
  - `Command.Capture`：规程内的步骤间捕获。
  - `Session.Healthy`、`Session.CloseContext`。
  - 生命周期钩子 `connector.Hooks`（仿 `httptrace.ClientTrace`，见 [ADR 0003](docs/adr/0003-learning-from-python-libraries.md)）：
    - `OnOpen`/`OnClose`：会话打开后、关闭前；
    - `Before`/`After`：每个操作，Before 可否决，After 总会调用；
    - `BeforeCommand`/`AfterCommand`：逐条命令，BeforeCommand 可否决。
    - 钩子在内建守卫之后执行，不能改写命令或结果；被否决的操作不发送任何字节，报 `vetoed`。
    - 另有 `terminal.Options.Guard`。
  - 单次调用模式：`terminal.Command.Fail`/`ScriptStep.Fail`（YAML `fail:`）在平台 Errors 之外追加失败签名，只追加不替换；`ScriptStep.Until`（YAML `until:`）让步骤停在设备提问处，用于多段对话，脚本不能停在对话中途，对话中途失败会中止并重新同步。
  - 候选配置工作流（NAPALM 式）：`Session.Candidate` 返回句柄，提供 `Load`、`Commit`、`Discard`、`Close`（未提交即丢弃）；`Session.ConfirmCommit`、`PendingCommit`、`ApplyReport.Deadline`。驱动能力为 `driver.Candidate`/`driver.Confirmer`，本轮只有 Junos 声明：PAN-OS 候选是共享的，且没有丢弃的对话证据，不声明。
- 修复（破坏性）：Junos `CommitOptions.Confirm` 原来发出 `commit confirmed N` 后立即 `commit`，确认窗口与自动回滚形同虚设；现在只发 `commit confirmed N`，回执为 `commit_confirmed`（`confirm_minutes`），需在窗口内调用 `ConfirmCommit`。
  - 声明式模式图（scrapli 式）：`Grammar.Modes`（`ModeSpec`：是否为配置模式、提示符排除）、`Edges`（`Edge`：发送、只发一次的密码、失败签名）、`Default`（登录后进入的模式）。
    - 按最短路径逐边切换，每走一步都从实际落点重新规划。
    - 未声明 Edges 的平台由 `Privilege`/`Config` 派生出等价的图，12 个平台的逐字节对话不变。
    - 新增 `Session.Configuring`、`ModeConfiguring`、`Leave`。
    - YAML `mode:` 可以写平台声明的任意模式名；平台没有的模式报 `unknown_mode`，不可达报 `no_path`，落点不符报 `unexpected_mode`。
- 破坏性：
  - `terminal.Mode` 改为字符串类型（取值 `user`/`privileged`/`config`/`config_sub` 不变；`Response.Mode` 的 JSON 由整数改为字符串）。
  - 在配置子视图中请求 `config` 时，现在先离开配置、再重新进入；原来是在子视图里直接发送 `Config.Enter`，IOS 会拒绝。
  - `connector.Options.Observer` 改为 `Options.Hooks`（`connector.ObserverHooks` 可适配原有的 Observer）。
  - `driver.Export.Protocol` 改为 `driver.Protocol`。
  - 删除 `h3c.StartupFile`。
  - `ConfigRead.CleanConfig` 的空配置错误改为 `driver.ErrIncomplete`。

- 未确认的提交保留已收到的回执。

## v0.11.0（2026-11-30）

- 将会话引擎 `github.com/gatework/expect` 更新到 `v0.4.1`，纳入写入中断、取消与超时、缓冲保留及录像失败处理修复。

- Junos 的 `CommitOptions.Confirm` 现在保留设备回滚窗口。依赖原先自动确认行为的调用方，应在验证变更后显式调用 `ConfirmCommit`。
- HA 备机在发送前拦截写操作；原始命令和采集入口仅接受驱动声明的只读命令。命令超时覆盖发送和分页；失去提示符同步的会话会关闭。
- SSH 限制凭据重复发送，建连超时覆盖跳板和 shell 启动。Telnet 修正包含 0xff 的终端窗口尺寸协商。

- 将共享运维内核 netops 更新到 v0.5.1（新增事件、调度、设备租约、生命周期、权限与报表能力；本模块实现的 `ops` 端口不变）。

## v0.10.3（2026-11-21）

- 将会话引擎 `github.com/gatework/expect` 更新到 `v0.2.0`。新录像默认保存到 `~/.local/share/gatework/expect`，也可以继续通过 `EXPECT_RECORD_DIR` 指定目录。
- 由 expect 收集命令输出，分页提示和末尾提示符继续从输出中排除。跨页输出超过 `MaxOutput` 时仍返回 `CodeLimit`，并尝试恢复会话同步。

## v0.10.2（2026-11-20）

- 将共享运维内核 netops 更新到 v0.3.0。

## v0.10.1（2026-11-20）

- 流引擎由 go-expect 换为 `github.com/gatework/expect`；每个会话默认录像（`connector.Options.Recorder`、`terminal.Options.Recorder/Label`，`EXPECT_RECORD_*`）。
- `terminal.Grammar.Redact` 可遮蔽录像中的配置密文。有捕获组时遮蔽子匹配，否则遮蔽整个匹配。脱敏规则在读取设备输出前生效。

## v0.10.0（2026-11-20）

以 netops 为内核的重写，破坏性变更，见 [ADR 0001](docs/adr/0001-rewrite.md)。

- 新分层：`transport`（x/crypto/ssh、telnet）、`terminal`（Grammar + 单一对话引擎）、`driver`（契约与可选能力）、`vendors`（12 个平台）、`connector`（实现 netops 端口）、`connectortest`（逐字节脚本设备）。
- 交互模型：凭据单次发送、锁定识别、未知问题中止、破坏性问题需显式允许、规程正向证据、HA 备机拒写、GB18030/Big5 解码。
- 移除：netman、tftp-archive、fleet、topology、transfer、facts、inventory、netdisco、storage、config、parallel、textfsm、archive；相应能力迁往 netops 或后续轮次。
