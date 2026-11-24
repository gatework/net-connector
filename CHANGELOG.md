# 变更记录

## 未发布

商用化修复与能力补齐，见 [ADR 0002](docs/adr/0002-commercial-capabilities.md)。

- 依赖：固定已发布的 expect v0.3.0 与 netops v0.5.2（`ops.ConfigReader` 自 v0.4.0 起提供），`make check` 以 `GOWORK=off` 直接通过。

- 命令与应答保持同步（expect v0.3.0）：
  - 提示符需静默确认（`terminal.Options.PromptSettle`，默认 50ms）：输出恰好在行首类似提示符的文字处断块时，不再提前结束命令、截断输出。
  - 发送命令前丢弃残留输入（迟到的输出、异步消息、重绘的提示符），不再被下一条命令当作应答。`Grammar.EchoSync` 改为以命令回显为锚点，只在回显形态经实机确认的平台开启。
  - 匹配基于屏幕显示的文本：带颜色的提示符和重绘的分页能正确匹配，录像仍保留原始字节。
  - `terminal.Options.Charset` 声明 GB18030、GBK、Big5 设备，`Response.Encoding` 报告声明的编码。
  - `Healthy` 同时要求设备侧存活；`terminal.Session.Done`、`connector.Session.Done` 在设备断开时关闭；断开后的命令不再发送，直接失败。
  - `connectortest.Later` 和 `Step.Wait` 用于模拟迟到的输出。
  - 录像回归：`connectortest.Replay` 把 expect 录制的 cast 录像变成脚本设备，被遮蔽的密钥按通配符核对（`Step.Masked`）。真机上录下的会话可以作为离线回归测试保留。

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
