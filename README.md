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
| `juniper` | `juniper.Junos` | config、export、readonly、commit（exclusive、check、confirmed）、candidate、confirm、detect |
| `palo_alto` | `paloalto.PANOS` | config（set 格式，前后 `show config diff` 为空才接受）、export、readonly、commit、HA 角色、detect |
| `hillstone` | `hillstone.StoneOS` | config、save、export、readonly、HA 角色、detect |
| `fortinet` | `fortinet.FortiOS` | config、export、readonly、detect |
| `radware` | `radware.Alteon` | config、export、readonly、HA 角色 |
| `centec` / `topsec` | `centec.CNOS` / `topsec.TOS` | config、readonly（centec 另有 save、export、detect） |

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

## 策略、观察与模式切换

`Show` 与 `Collect` 要求驱动能确认每一条是读取命令。显式变更用 `Write`、`Apply` 或候选配置接口。批次中有未知命令时，`Collect` 在第一次读取前拒绝整批。

```go
// opts 已配置 Registry、Credentials 和 Transport。
opts.Policies = []connector.Policy{func(_ context.Context, c connector.Check) error {
    if c.Sensitive || (c.Phase != connector.CheckPlan && c.Phase != connector.CheckSend) {
        return nil
    }
    words := strings.Fields(c.Text)
    if len(words) > 0 && strings.EqualFold(words[0], "reload") {
        return errors.New("reload disabled")
    }
    return nil
}}
opts.Observe = func(ctx context.Context, e connector.Event) {
    if e.Kind == connector.OperationFinished {
        slog.InfoContext(ctx, "device operation", "session", e.SessionID,
            "operation", e.Op, "code", e.Code, "accepted", e.Accepted)
    }
}
d, err := connector.NewDialer(opts)
```

示例只演示可见命令的文字检查。敏感命令的文字已遮蔽，策略可按操作、设备和敏感标记限制。仅凭命令首词无法覆盖厂商别名。观察默认关闭，由调用方同步消费脱敏元数据。跨会话和并发拒绝可能同时触发回调。回调应迅速返回、响应取消，并避免重入同一会话。参见[完整示例](connector/example_test.go)与[跨仓迁移指南](docs/migration.md)。

`Apply`、`RunScript` 先检查整批可知的内容，随后对展开的实际命令逐次检查。预审拒绝不会进入配置模式。执行中拒绝会保留已收到的结果。调用方应同时检查错误、`Accepted()`、`Unanswered()` 和提交回执，避免重放结果未知的写入。

平台可以在 `terminal.Grammar` 中声明模式图（`Modes`、`Edges`、`Default`），例如带口令的 `enable` 边或 `tclsh` 模式；未声明时由 `Privilege`/`Config` 派生。模式图见 [ADR 0003](docs/adr/0003-learning-from-python-libraries.md)，生命周期和权限边界见 [ADR 0004](docs/adr/0004-lifecycle.md)。

打开的候选句柄独占会话。提交或丢弃候选后，可继续调用普通会话方法。存在未提交的候选时，关闭会话会丢弃它。

Junos 在排他配置模式中读取最新提交记录，再发送候选配置。如果设备已有待确认提交，`Commit` 返回 `rejected / commit_already_pending`。最新记录无法识别时返回 `unconfirmed`。调用 `Commit` 时，`driver.CommitOptions{Confirm: 5}` 表示保留五分钟回滚窗口。返回的 `Receipt.Evidence` 为 `commit_pending`，`Values["minutes"]` 为设备回显的分钟数。调用方验证变更后，在窗口内调用 `Session.ConfirmCommit(ctx)`，并检查其错误和 `commit_ok` 回执。

## 应用录像

默认不录像。需要回溯交互时，应用通过 `connector.Options.Recorder` 或 `bootstrap.WithRecorder` 为每个会话创建独立实现。`terminal.Recording` 只接收脱敏后的收发数据，会话刷新尾部后关闭它。存储位置、格式、时间限制和过期清理由应用管理。见[迁移说明](docs/migration.md#应用接管会话录像)。

## 跨仓联调

[审查记录](docs/review.md)列出问题优先级、代码位置、回归用例、基准数据和实机验证范围。

同级检出 expect、netops、net-connector、八个直接下游和 net-mcp 后，用 `./scripts/check-workspace.sh` 执行离线联调。只验证一个包可执行 `./scripts/check-workspace.sh go test -race ../baseline/internal/bootstrap`。脚本在临时目录生成独立的 `go.work`，退出时删除。正式依赖由各仓的 `GOWORK=off make check` 单独验证。

## 依赖

expect（流匹配、应答与脱敏）、netops（领域模型与端口）、golang.org/x/crypto/ssh、skeema/knownhosts、golang.org/x/text + saintfish/chardet（编码）、charmbracelet/x/ansi（控制序列）、pin/tftp/v3（TFTP 接收）、pkg/sftp（SFTP 拉取）、go.yaml.in/yaml/v3（脚本）、google/renameio（原子落盘）。测试使用 gliderlabs/ssh 与 goleak。
