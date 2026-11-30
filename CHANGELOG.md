# 变更记录

## 未发布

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
