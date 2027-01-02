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
  profiles   平台探针、接口别名、配置方言和描述命令语法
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
    if s.Identity() != cache.IdentityMatched {
        // 在查询结果中保留身份状态，阻止后续变更。
        return failure.New(failure.CodeDrifted, "device identity")
    }
    _, err := s.Collect(ctx, commands, budget.FromContext(ctx))
    return err
})
```

`vendors.Builtin()` 同时实现 netops `inventory.Classifier`，可直接注入 `inventory.Netdisco` 做平台识别。

### 前台只读采集的连接与输出预算

独立命令在解析实际并发数后调用一次 `bootstrap.LocalCollection(ctx, workers)`，将返回的上下文传给本轮所有设备和分组。先调用 `ServiceLimits.Local` 会保留较小的外层限制。MCP、托管任务、写操作和定时任务仍使用原有入口。

设备任务由调用方的工作池调度。前台连接池至少保留 16 个会话槽，每个管理地址仍限 2 个会话。普通终端对话默认按 64 MiB 预留在途额度。50 路按 3,200 MiB 记账，按需使用，不预先分配缓冲区。本地整轮累计原始输出上限随并发数增长，最低 256 MiB，最高 1 GiB。单设备仍为 128 MiB，编码结果仍为 32 MiB。调用方传入的连接池和输出预算优先，不能通过嵌套采集重置。

当前版本使用的 netops 和 expect 依赖见 [go.mod](go.mod)。应用可用 `bootstrap.ServiceLimits` 管理并发和请求预算，用 `bootstrap.WithCredentialSettings` 绑定当前设置文件。应用可以独立使用 `profiles` 包解析已有回显。升级前请核对[端口和数据迁移](docs/migration.md)及[平台能力迁移](docs/migration.md#使用-netops-v1-的平台能力)。

## 会话约束

写操作要求清单名称与设备身份一致且 HA 角色允许写入。只读诊断可通过 `Session.Identity()` 查看 `matched`、`mismatch` 或 `unavailable`。外部传入的请求预算覆盖登录、准备、识别、命令读取和文件传输。普通备份从不执行保存。单独保存需先审批设备、配置和厂商规程，再通过 `SaveReviewed` 在首条保存命令前登记执行意图。详见[升级步骤](docs/migration.md#迁移到-netops-v2)。

## 内建平台

| 平台键 | 类型 | 能力 |
|---|---|---|
| `h3c_wireless` / `h3c` | `h3c.Wireless` / `h3c.Switch` | config、save、export(TFTP)、readonly、detect |
| `cisco_nxos` | `cisco.NXOS` | config、save、export、checkpoint、readonly、detect |
| `cisco_ios` | `cisco.IOS` | config、save、export、readonly（enable 提权）、detect |
| `huawei` | `huawei.VRP` | config、save、export、readonly、detect |
| `juniper` | `juniper.Junos` | config、export、readonly、commit（exclusive、check）、candidate、detect |
| `palo_alto` | `paloalto.PANOS` | config（六步模式核验及前后空差异）、export、readonly、shared_commit、共享锁操作、HA 角色、detect |
| `hillstone` | `hillstone.StoneOS` | config、save、export、readonly、HA 角色、detect |
| `fortinet` | `fortinet.FortiOS` | config、export、readonly、detect |
| `radware` | `radware.Alteon` | config、export、readonly、HA 角色 |
| `centec` / `topsec` | `centec.CNOS` / `topsec.TOS` | config、readonly（centec 另有 save、export、detect） |

`detect` 表示该平台有版本指纹，可供 `Dialer.Detect` 识别（centec 也有指纹，topsec、radware 没有）。配置结尾行完整性校验覆盖 Comware/VRP、IOS、StoneOS、Alteon。能力矩阵由 `driver.Capabilities` 生成并在 `vendors` 测试中固定。所有对话证据来自脚本化设备（`connectortest`），未经实机验证。

## 批量下发、脚本与备份

```go
rep, err := s.Apply(ctx, connector.ConfigSet{Lines: change.Commands("interface Gi1/0/1", "description uplink"), OnError: connector.StopOnError, Save: true})

srv, err := tftp.Listen(ctx, tftp.Options{Advertise: "192.0.2.9", Dir: spool}) // 组合根注入 connector.Options.Receiver
b, err := s.Backup(ctx, connector.BackupOptions{Via: connector.ViaTFTP})
b, err = s.Backup(ctx, connector.BackupOptions{Via: connector.ViaSFTP, Path: "flash:/startup.cfg"}) // 设备需开启 SFTP 或 SCP 服务
```

脚本可在当前会话上单独预审。预审不会切换视图或发送命令。执行时仍会重新检查权限和实际命令。

```go
sc, err := script.Load("rotate-ntp.yaml")
if err != nil {
    return err
}
if err := s.PreflightScript(ctx, sc); err != nil {
    return err
}
res, err := s.RunScript(ctx, sc)
```

在[脚本示例](script/testdata/rotate-ntp.yaml)中，第一条变更用 `mode: config` 进入配置视图。下一条用 `require_mode: config` 要求设备仍在原视图。两步都用 `expect_mode: config` 核对返回的提示符。模式不符立即停止，已发步骤的回执仍可从 `res.Steps` 查看。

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

`Apply`、`RunScript` 先检查整批可知的内容，随后对展开的实际命令逐次检查。预审拒绝不会进入配置模式。执行中拒绝会保留已收到的结果。调用方应同时检查错误、`Accepted()`、`Unanswered()`、`NeedsReview()` 和各阶段回执，避免重放结果未知的写入。

平台可以在 `terminal.Grammar` 中声明模式图（`Modes`、`Edges`、`Default`），例如带口令的 `enable` 边或 `tclsh` 模式；未声明时由 `Privilege`/`Config` 派生。模式图见 [ADR 0003](docs/adr/0003-learning-from-python-libraries.md)，生命周期和权限边界见 [ADR 0004](docs/adr/0004-lifecycle.md)。

私有候选独占会话。一次加载已向设备发送命令后发生失败，只允许丢弃并重新打开。零发送的输入错误可以修正重试。候选平台的原始命令仅接受已确认的常规只读操作，事务控制使用专用入口。

Junos 保留普通提交。无法可靠识别目标提交时，禁止启动回滚窗口或自动确认。PAN-OS 共享候选必须由业务工具核对双锁归属、审批与配置证据，再调用 `CommitShared`。断线后候选可能保留。参见 [ADR 0005](docs/adr/0005-procedure-evidence.md)。

## 应用录像

默认不录像。需要回溯交互时，应用通过 `connector.Options.Recorder` 或 `bootstrap.WithRecorder` 为每个会话创建独立实现。需要读取有效设置时可注入 `bootstrap.WithRecorderProvider`。使用固定部署凭据时始终禁用环境录像。`terminal.Recording` 只接收脱敏后的收发数据，会话刷新尾部后关闭它。存储位置、格式、时间限制和过期清理由应用管理。见[迁移说明](docs/migration.md#应用接管会话录像)。

## 跨仓联调

[MCP 服务接入与验收](docs/mcp-readiness.md)说明操作边界与会话保障。[领域审查记录](docs/domain-review.md)给出问题与回归用例。[上一轮审查](docs/review.md)保留历史基线。

同级检出 expect、netops、net-connector、八个直接下游和 net-mcp 后，用 `./scripts/check-workspace.sh` 执行离线联调。只验证一个包可执行 `./scripts/check-workspace.sh go test -race ../baseline/internal/bootstrap`。脚本在临时目录生成独立的 `go.work`，退出时删除。正式依赖由各仓的 `GOWORK=off make check` 单独验证。

## 依赖

expect（流匹配、应答与脱敏）、netops（领域模型与端口）、gotextfsm（平台探针模板）、golang.org/x/crypto/ssh、skeema/knownhosts、golang.org/x/text + saintfish/chardet（编码）、charmbracelet/x/ansi（控制序列）、pin/tftp/v3（TFTP 接收）、pkg/sftp（SFTP 拉取）、go.yaml.in/yaml/v3（脚本）、google/renameio（原子落盘）。测试使用 gliderlabs/ssh 与 goleak。
