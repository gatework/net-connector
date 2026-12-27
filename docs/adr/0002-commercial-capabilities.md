# ADR 0002：商用化正确性修复与能力补齐

日期：2026-11-21　状态：已采纳

## 背景

从商用网络运维产品视角审查 v0.10.x 后，发现会导致误写、误备份的缺陷：

- HA 备机可以 Save、Checkpoint、Rollback。
- 中止后没有回到提示符，会话仍被当作可用。
- 截断的配置被当作完整备份。
- `ops.Backup` 绕过平台的配置读取。
- Close 不退出配置模式，也不登出。
- Comware/VRP 导出写死启动文件名，且只认设备回显。

另外还缺批量下发、交互脚本、TFTP 服务端核验、设备身份校验、平台自动识别、逐设备传输与并发护栏、可观测钩子等能力。

## 决策

1. **写保护统一**：`Session.guardWrite` 覆盖所有变更：Write、Save、Commit、Checkpoint、Rollback、Apply，以及含非只读步骤的脚本。Export 只读取设备文件，不受 HA 限制。
2. **失步熔断**：超时、流关闭、中止后未找回提示符，都会把会话标记为 broken。之后的每次调用返回 `session_closed`/`desynced`，不发送任何字节。
3. **完整性**：`family.ConfigRead.Trailer` 按语料证据要求结尾行（Comware/VRP `return`、IOS `end`、StoneOS `End`、Alteon `script end`），缺失时报 `incomplete`/`config_truncated`。没有证据的平台不做判定。netops 新增可选端口 `ops.ConfigReader`，`ops.Backup` 优先使用它。
4. **登出**：`Grammar.Logout` 尽力而为。Close 先离开配置模式，再发登出命令，最多等 3 秒等待设备挂断。
5. **规程捕获**：`Command.Capture` 用命名组把值注入后续步骤的 `{name}`，捕获值必须是安全单词。Comware/VRP 导出先 `display startup` 取得真实的启动文件名。
6. **批量下发**：`Session.Apply` 按已声明的能力组合策略。候选平台原子提交；其余平台进入一次配置模式，逐行给出判定，按 Stop/Continue/Rollback 策略处理，最后可选保存。
7. **交互脚本**：`terminal.Script` 复用同一个引擎。`script` 包用严格 YAML 解码，变量必须闭合；破坏性应答需要所在步骤 `allow: disruptive`。
8. **备份闭环**：`transfer` 定义 Receipt、Reservation、Receiver 契约，`transfer/tftp` 是只收不发的 TFTP 服务端：
   - 一次性文件名，来源地址必须是预约的对端；
   - 大小上限，SHA-256，原子落盘。

   `Session.Backup(ViaTFTP)` 要求服务端回执，并且与设备回显的字节数一致。
9. **身份钉扎、逐设备传输与并发、观测**：
   - 早期方案使用 `Options.Identity` 比对前缀。自 v0.29.0 起，写入必须符合[强制身份核验规则](../design.md)，单独的前缀匹配不足以证明身份。
   - `TransportFor`/`PortFor` 按设备选择传输与端口；`transport.Fallback` 只在认证前的失败上降级；
   - `PerDevice` 限制每台设备的并发会话，防止耗尽 VTY；
   - `Observer` 接收逐命令事件，不含设备原文。
10. **自动识别**：`driver.Fingerprint`（探测命令 + 版本特征）。`Dialer.Detect` 用合并后的方言登录一次，按注册表顺序发送各个不同的探测命令。

## 后果

- `driver.Export.Protocol` 改为 `driver.Protocol` 类型；删除 `h3c.StartupFile`；能力矩阵新增 `detect`。
- 所有 connector 对话测试都以平台的登出挂断结束。
- 新依赖：`github.com/pin/tftp/v3`、`github.com/pkg/sftp`（`Backup(ViaSFTP)`，设备文件路径由运维给出）。`renameio` 与 `go.yaml.in/yaml/v3` 转为直接依赖。
- Cisco IOS-XR/ASA 不纳入（用户决定）。所有新能力只有脚本对话证据，未经实机验证。
