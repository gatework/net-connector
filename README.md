# net-connector

网络设备交互模块：以面向对象的方式抽象异构多厂商、多型号设备的登录、命令执行、配置读取、保存/提交、检查点与配置导出。它是 netops 的设备端口实现，fabric、wireless、firemon 等工具经它与设备对话。

```
工具（fabric / wireless / firemon）── 组装 ──▶ netops ops（采集、变更、备份……）
                                                 │ ops.Dialer / ops.Session
net-connector ─────────────────── 实现 ──────────┘
  connector  会话门面：登录/登出、Collect/Write/Apply/Save/Commit/Candidate/Export/Backup/Checkpoint/RunScript/Detect，生命周期钩子
  script     YAML 交互脚本
  transfer   上传契约；transfer/tftp 只收 TFTP 服务端（一次性文件名、回执）
  vendors    12 个内建平台 + 注册表（清单识别顺序）
  driver     平台契约与可选能力接口
  terminal   CLI 对话引擎：Grammar 数据 + 唯一解释器
  transport  ssh（x/crypto/ssh）、telnet
```

## 用法

```go
ssh, err := sshtransport.New(sshtransport.Options{KnownHosts: "~/.config/tool/known_hosts", HostKeys: sshtransport.AcceptNew})
if err != nil { return err }
d, err := connector.NewDialer(connector.Options{
    Registry:    vendors.Builtin(),
    Credentials: credential.Env{Environ: env},
    Transport:   transport.Retrying{Dialer: ssh, Retries: 1},
})
if err != nil { return err }

// 交给 netops 用例
report, err := ops.Collect(ctx, ops.CollectRequest{Dialer: d.Port(), ...})

// 或直接使用会话
opErr, closeErr := d.Open(ctx, dev, func(ctx context.Context, s *connector.Session) error {
    cfg, err := s.Config(ctx)
    ...
    return s.Save(ctx)
})
```

`vendors.Builtin()` 同时实现 netops `inventory.Classifier`，可直接注入 `inventory.Netdisco` 做平台识别。

## 内建平台

| 平台键 | 类型 | 能力 |
|---|---|---|
| `h3c_wireless` / `h3c` | `h3c.Wireless` / `h3c.Switch` | config、save、export(TFTP)、readonly、detect |
| `cisco_nxos` | `cisco.NXOS` | config、save、export、checkpoint、readonly、detect |
| `cisco_ios` | `cisco.IOS` | config、save、export、readonly（enable 提权）、detect |
| `huawei` | `huawei.VRP` | config、save、export、readonly、detect |
| `juniper` | `juniper.Junos` | config、commit（exclusive、check、confirmed）、candidate、confirm、detect |
| `palo_alto` | `paloalto.PANOS` | config（set 格式，前后 `show config diff` 为空才接受）、commit、HA 角色、detect |
| `hillstone` | `hillstone.StoneOS` | config、save、HA 角色、detect |
| `fortinet` | `fortinet.FortiOS` | config、detect |
| `radware` | `radware.Alteon` | config、HA 角色 |
| `centec` / `topsec` | `centec.CNOS` / `topsec.TOS` | config（centec 另有 save） |

`detect` 表示该平台有版本指纹，可供 `Dialer.Detect` 识别（centec 也有指纹，topsec、radware 没有）。配置结尾行完整性校验覆盖 Comware/VRP、IOS、StoneOS、Alteon。能力矩阵由 `driver.Capabilities` 生成并在 `vendors` 测试中固定。所有对话证据来自脚本化设备（`connectortest`），未经实机验证。

## 批量下发、脚本与备份

```go
rep, err := s.Apply(ctx, connector.ConfigSet{Lines: change.Commands("interface Gi1/0/1", "description uplink"), OnError: connector.StopOnError, Save: true})

sc, err := script.Load("rotate-ntp.yaml") // 严格 YAML，破坏性应答需 allow: disruptive
res, err := s.RunScript(ctx, sc)

srv, err := tftp.Listen(ctx, tftp.Options{Advertise: "192.0.2.9", Dir: spool}) // 组合根注入 connector.Options.Receiver
b, err := s.Backup(ctx, connector.BackupOptions{Via: connector.ViaTFTP})
b, err = s.Backup(ctx, connector.BackupOptions{Via: connector.ViaSFTP, Path: "flash:/startup.cfg"}) // 设备需开启 SFTP 或 SCP 服务
```

## 钩子、候选配置与模式图

```go
audit := connector.Hooks{
    Before: func(ctx context.Context, op connector.Operation) error {
        return policy.Allow(op) // 非 nil 即否决：不发送任何字节
    },
    BeforeCommand: func(ctx context.Context, dev device.Device, cmd connector.CommandInfo) error {
        if strings.HasPrefix(cmd.Text, "reload") { return errForbidden }
        return nil
    },
    After: func(ctx context.Context, op connector.Operation, out connector.Outcome) { log(op, out) },
}
d, _ := connector.NewDialer(connector.Options{..., Hooks: []connector.Hooks{audit}})

c, _ := s.Candidate(ctx)                      // Junos：configure exclusive
defer c.Close(ctx)                             // 未提交即丢弃
c.Load(ctx, change.Commands("set system ntp server 192.0.2.1")...)
cm, _ := c.Commit(ctx, driver.CommitOptions{Confirm: 5}) // 5 分钟内不确认就自动回滚
// ……另开会话确认设备仍可达……
s.ConfirmCommit(ctx)
```

平台可以在 `terminal.Grammar` 中声明模式图（`Modes`、`Edges`、`Default`），例如带口令的 `enable` 边或 `tclsh` 模式；未声明时由 `Privilege`/`Config` 派生。设计取舍见 [ADR 0003](docs/adr/0003-learning-from-python-libraries.md)。

Junos 在排他配置模式中读取最新提交记录，再发送候选配置。如果设备已有待确认提交，`Commit` 返回 `rejected / commit_already_pending`。最新记录无法识别时返回 `unconfirmed`。调用 `Commit` 时，`driver.CommitOptions{Confirm: 5}` 表示保留五分钟回滚窗口。返回的 `Receipt.Evidence` 为 `commit_pending`，`Values["minutes"]` 为设备回显的分钟数。调用方验证变更后，在窗口内调用 `Session.ConfirmCommit(ctx)`，并检查其错误和 `commit_ok` 回执。

## 依赖

expect（流匹配、会话录像与脱敏）、netops（领域模型与端口）、golang.org/x/crypto/ssh、skeema/knownhosts、golang.org/x/text + saintfish/chardet（编码）、charmbracelet/x/ansi（控制序列）、pin/tftp/v3（TFTP 接收）、pkg/sftp（SFTP 拉取）、go.yaml.in/yaml/v3（脚本）、google/renameio（原子落盘）。测试使用 gliderlabs/ssh 与 goleak。
