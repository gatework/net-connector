# ADR 0003：借鉴主流 Python 网络库

日期：2026-11-24　状态：已采纳

## 背景

目标是把设备操作归一成高阶抽象：登录、下发、交互确认、异常拦截、备份、保存，以及覆盖完整生命周期的钩子。为此逐一核对了广泛部署的 Python 模块的源码：

- netmiko：`base_connection.py`、`cisco_base_connection.py`、`ssh_dispatcher.py`、`ssh_autodetect.py`；
- scrapli：`2024.07.30.post1` 经典 Python 版，以及 main 分支 v2 的 YAML 定义；还有 scrapli_cfg；
- NAPALM：`base.py`、`exceptions.py`；
- Nornir：`processor.py`、`task.py`；
- Ansible：`plugins/terminal`、`plugins/cliconf`。

## 对照

| 概念 | netmiko | scrapli | NAPALM / Ansible / Nornir | net-connector |
|---|---|---|---|---|
| 生命周期钩子 | 无；靠子类覆写 `session_preparation`/`cleanup`/`special_login_handler` | `on_init`/`on_open`/`on_close`（只在连接时）；v2 为 `on_open_instructions` | Ansible `on_open_shell`/`on_become`；Nornir 有任务级 Processor | `Hooks`：会话、操作、逐条命令三层，可否决 |
| 错误识别 | `send_command` 不识别；`send_config_set(error_pattern)` 抛异常后停在配置模式 | `failed_when_contains`，单次调用时替换平台默认值 | Ansible `terminal_stderr_re` | `Grammar.Errors` 按行签名、有稳定 Reason；`Command.Fail` 单次追加 |
| 交互确认 | 无通用机制；`send_multiline` 的 `[cmd, expect]` 对 | `send_interactive`；v2 `read_with_callbacks` | Ansible `prompt`/`answer` | `Rules`（风险分级、次数上限）、`Script` 与 `Until` |
| 模式 | 固定的 `enable`/`config_mode`，以子串判定 | `PrivilegeLevel` 树；v2 为 `modes`/`accessible_modes` 有向图 | Ansible `on_become` | `Modes`/`Edges`/`Default` 图，旧字段自动派生 |
| 候选配置 | 只有 `commit()` | scrapli_cfg：load/diff/commit/abort | NAPALM `load_merge_candidate`/`compare_config`/`commit_config(revert_in)`/`confirm_commit`/`discard_config` | `Session.Candidate` 句柄、`ConfirmCommit` |
| 能力声明 | 抛 `NotImplementedError` | 无 | NAPALM 抛 `NotImplementedError`；cliconf `get_capabilities` | 可选接口 + `driver.Capabilities` 矩阵 |
| 正向证据、失步熔断、HA 写保护 | 无 | 无 | 无 | 有（ADR 0002） |

## 决策

1. **钩子**仿 `net/http/httptrace.ClientTrace`，用可选函数字段组成的结构体，分三层：
   - `OnOpen`/`OnClose`；
   - 每个操作的 `Before`/`After`；
   - 每条命令的 `BeforeCommand`/`AfterCommand`。

   钩子可以否决，但不能改写。理由：钩子若能改写命令或结果，正向证据、审计与写保护都会失去意义。内建守卫先执行，否决时不发送任何字节。

   对照的五个库都没有逐条命令的前后钩子，这是本模块新增的能力。

2. **失败模式采用追加而非替换**：`Command.Fail` 与平台 Errors 一并判定。scrapli 的单次 `failed_when_contains` 会替换平台默认值，调用方想补一条规则时容易把平台原有的错误识别丢掉。

3. **多段对话只在脚本中提供**：`ScriptStep.Until` 对应 netmiko 的 `[cmd, expect]`。`Session.Run` 不提供这种能力，因为停在非提示符状态的会话一旦交还给调用方就会失步。
   - 脚本不能结束在对话中途；
   - 对话中途失败时，中止并重新同步。

4. **候选配置**沿用 NAPALM 语义：`Commit(Confirm)` 只是"带回滚提交"，必须另行 `ConfirmCommit`。
   - 修复了 Junos 旧实现中 `commit confirmed N` 之后立即 `commit` 的问题，旧实现使确认窗口失效。
   - 只为私有且退出即丢弃的候选声明能力：目前只有 Junos。
   - PAN-OS 的候选是共享的，且没有丢弃的对话证据，因此不声明。
   - Diff 等有对话证据时再声明。

5. **模式图**参考 scrapli 的 v2 有向图，而不是 2.x 的 `previous_priv` 树：有向边可以表达不对称的进出命令。
   - 每走一条边都从实际落点重新规划（同 `acquire_priv` 循环），并限制步数。
   - 派生图保留旧字段的宽容语义：没有声明路径的操作模式之间不移动。
   - 显式图严格判定，报 `unknown_mode`、`no_path`、`unexpected_mode`。

## 不借鉴

- netmiko 以子串判定模式（`check_string in output`），基类默认值恒为真；在"超时即读完"的 `send_command_timing` 下，错误回显会被当作正常输出。
- netmiko 的 `fast_cli`/`send_config_set` 遗留模式一次写入全部行，scrapli 的 `eager` 不等待提示符：两者都需要实机证据才能安全使用，见后续项。
- scrapli 在 `send_configs` 中 `stop_on_failed` 后 `_abort_config` 默认什么也不做：本模块的 Apply 显式选择 Stop/Continue/Rollback，失败后一定离开配置模式。

## 后续项（需要实机或实验室对话证据）

- 更多模式：Comware `super`、IOS tclsh、Junos `start shell`、FortiOS vdom。
- Junos `show | compare` 与 PAN-OS 的候选 Diff 和丢弃。
- 配置替换回滚（Comware `rollback configuration`、IOS `configure replace`）。
- 流水线下发（多行连发、按回显核对）。
