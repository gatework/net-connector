# net-connector 设计

## 目标

以网络管理员的视角，把"与一台设备对话"这件事建模成数据 + 唯一引擎：厂商只描述它的 CLI 长什么样、哪些话意味着什么，会话引擎负责登录、执行、应答、判定。业务流程（采集、变更、备份、拓扑修正）全部在 netops 与工具中，经 `ops.Dialer`/`ops.Session` 端口使用本模块。

## 分层

| 包 | 职责 | 依赖 |
|---|---|---|
| `transport` | 打开到设备的字节流；SSH（x/crypto/ssh、knownhosts、跳板机、旧算法显式开启）、Telnet（最小 RFC 854 协商）；认证前连接失败线性退避重试 | netops `failure`、`secret`、`store/disk` |
| `transfer` | 上传预约、取消、接收与回执，包含只收 TFTP 服务端 | netops 存储及失败码 |
| `terminal` | Grammar/Rule/Signature/Procedure 数据模型；Session 引擎：登录、提权、模式切换、命令执行、规程判定、渲染与解码 | expect、netops `failure`、`secret` |
| `driver` | `Driver`（平台键 + Grammar）与可选能力接口；内建平台通过私有字段组合能力；`Registry`（有序、实现 netops `inventory.Classifier`）；`Override` 站点定制 | `terminal` |
| `profiles` | 按平台提供配置方言、接口别名、设备事实与邻居探针、描述命令语法 | netops 的纯领域包、gotextfsm |
| `vendors/*` | 各厂商家族：方言组装、规程构造、HA 角色解析、清单识别 | `driver`、`terminal`、`vendors/internal/family` |
| `connector` | `Dialer` 配置凭据、选定会话的传输和目标，负责登录与并发准入。`Session` 实现 `ops.Session`，持有设备操作权限和当前候选配置的所有权。 | 以上全部（除具体厂商与传输实现） |

`bootstrap` 组装环境凭据、可选应用钩子和拨号端口。清单、缓存、配置归档和多设备调度由 netops 或具体应用持有。`netops/collection` 通过 `ops.Dialer` 获取会话，在 `ops.ConfigCapturer` 可用时读取带设备证据的配置。

## 交互模型

一次会话分 7 个阶段，每个阶段是"签名集合 + 处置策略"：

1. 连接：拒绝/不可达/超时可重试；主机密钥按策略（strict / accept-new / replace）。
2. 登录前：横幅、"Press RETURN"、免责声明按 `Login.Banner` 规则应答。
3. 认证：SSH 密码、键盘交互与目标 CLI 共用一次登录密码额度。密钥登录未消耗密码时允许一次带内提示。跳板按独立连接计数。失败、锁定和密码过期分别报告。
4. 提示符与模式：各模式提示符正则以 `{host}` 占位；登录后固定主机名；`role`、`pending` 命名组承载 HA 与未提交标记；提权（enable）密码只发一次。
5. 会话准备：关闭分页、加宽终端；失败即会话失败。
6. 命令执行：分页兜底（文本不入响应）、错误回显（拒绝，保留会话）、告警与异步日志（入 Notices）、已登记问题按风险应答、未登记问题中止（发送 Ctrl-C 并重新同步提示符）、长时间静默按 `Idle` 判为停滞。命令发送和分页应答共用绝对截止时间。发送后超时、取消或中止未能恢复提示符时关闭会话。
7. 长操作：`Procedure` 先查失败签名再要求成功签名，命名组进入回执。

## 路由、连接数和回收

`Options.Port` 为零时使用传输的默认端口。`PortFor` 返回零时沿用 `Port`。非零端口限 1 至 65535。静态配置在构造拨号器时校验，动态路由在登录或探测读取凭据之前校验。`TransportFor` 和 `PortFor` 各自收到独立的设备副本，修改标签不会改变后续路由和凭据选择。

服务启动时调用一次 `limits, err := connector.NewLimiter(32, 2)`，处理构造错误后，在每个请求入口执行 `ctx = connector.WithLimiter(ctx, limits)`。这个例子在所有使用该实例的拨号器之间最多允许 32 个连接，每个管理地址最多 2 个。零值取消对应维度的限制，负数返回 `CodeInvalid`。各进程独立计数。

- `Dial`、`Open` 和 `Detect` 同时遵守共享配额和该拨号器的 `Options.PerDevice`。同一 IPv4 地址及其 IPv6 映射共用名额。等待期间不占用另一配额，等待超时或取消返回 `CodeBusy`，可用 `errors.Is` 查上下文原因。
- `ViaSFTP` 在原 CLI 连接之外还需要一个连接，沿用登录时的两层限额。即使备份改用另一上下文也一样。若没有空位，在任何可选的保存动作之前直接返回 `CodeBusy`，避免等待自己正在占用的名额。使用此功能时，两层非零单设备限额与总限额都须至少为 2。TFTP 接收不占用额外设备连接。
- 设备断开后，`Session.Done` 可以早于末条回答的解析结束。会话等待当前操作生成回执后关闭流、录像并归还名额。自动清理只保留关联标识，调用方仍需调用 `Close` 或 `CloseContext` 等待清理并读取完整关闭错误。多次关闭共用同一结果。CLI 已断开时，显式关闭仍会取消独立下载和上传回执等待。

## 会话录像

默认不录像。应用可通过 `bootstrap.WithRecorder` 或 `connector.Options.Recorder` 提供 `terminal.Recorder`。终端为每次会话调用工厂并取得独立的 `terminal.Recording`。先校验语法、安装首包脱敏配置，再启动读泵。若会话构造失败，终端释放已经取得的录像对象，传输仍归调用方。正常关闭先刷新脱敏尾部，再关闭录像对象，错误链保留各个失败原因。

工厂打开和关闭的异常转为不含回调原文的错误。登录、准备、探测或退出期间若应用通过 `runtime.Goexit` 结束当前调用，连接和设备名额仍然释放。同一目标在 `PerDevice=1` 下能再次拨号（`TestRecorder_AbortedLifecycle`、`TestRecorder_SendGoexit`）。

应用决定是否启用录像、写入何处、采用什么格式和保存多久。工厂可能并发调用。每个接收器的方法按交互顺序串行调用，需快速返回，不得重入会话。传入的字节只读，跨调用使用前自行复制。返回错误使会话退役，容许丢失的应用需在自身实现内处理错误。

凭据、标记为 `Sensitive` 的完整命令及其原样回显、`Grammar.Redact` 匹配的配置密文在录像中遮蔽。敏感命令的响应隐藏命令并省略 `Raw`。测试使用内存接收器。

## 安全不变量

见 [AGENTS.md](../AGENTS.md)。凭据查询、传输和下载适配器返回的错误在边界重新包装。对外只打印固定操作名、失败码和允许公开的原因。原因为第三方私文时不转发。追踪根因使用 `errors.Is` 和 `errors.As`，多分支分类使用 `failure.Classify`。解包后的第三方错误可能含凭据，不能直接记录。

传输层在完成观察者返回后才移交连接。SSH、Telnet 和测试拨号器在返回时使用 `transport.Attempt.Handoff`。自定义拨号器也应在交付成功的流时使用该方法，拨号失败时先自行清理资源。终端观察者在交互途中调用 `runtime.Goexit` 时，流立即关闭，避免向尚待应答的问题发送登出文字。

终端日志仅从流引擎接收操作名、阶段、失败类型、耗时和生命周期计数等元数据。逐次字节数、累计流量、诊断尾部和自定义规则名不进入应用日志。

## 证据层次

- `connectortest`：脚本化设备逐字节校验会话发送的每一个字节（包括"没有发送第二次密码""没有回答 y"）。
- `transport/ssh` 测试使用进程内 gliderlabs/ssh 服务验证认证、主机密钥策略、跳板机。
- 以上都不是实机证据；平台能力仅在有对话证据时声明，实机验证需在实验室补充。

## 会话生命周期与商用能力（ADR 0002）

- **失步熔断**：超时、流关闭、中止后未回到提示符时，`terminal.Session` 进入 broken 状态，之后的调用一律返回 `desynced` 且不发送任何字节；`Healthy()` 可查询。
- **登出**：Close 先回到非配置模式（Junos 独占候选经 `discard_uncommitted` 丢弃），再发送 `Grammar.Logout` 并等待设备挂断（最多 3 秒），然后关流。
- **写保护**：`guardWrite` 统一拦截 HA 备机与身份不符的会话。两类会话均可读取和导出配置。TFTP 或 SFTP 备份显式启用 `Save` 时，先检查会话写权限。
- **批量下发**（`Session.Apply`）：
  - 私有候选按规程加载和提交。共享候选经业务工具验证双锁和配置后走 `CommitShared`。
  - 其余平台：进入一次配置模式，以 `ModeConfigSub` 逐行发送（保持在当前子视图），记录每一行的判定，按 Stop/Continue/Rollback 策略处理，离开配置模式后可选保存。
- **交互脚本**（`terminal.Script`，YAML 见 `script`）：每步复用终端引擎，支持 Expect/Reject 签名、Capture 变量和 `{{.var}}` 占位。涉及配置模式、自定义应答、对话续接、命令模板或未经驱动确认的只读命令时，整个脚本需要可写会话。
- **规程捕获**（`Command.Capture`）：步骤间以 `{name}` 传递安全单词，如 Comware/VRP 的启动文件名。
- **备份**（`Session.Backup`）：
  - ViaSession 读取并校验结尾行。
  - ViaSFTP 使用成功拨号返回的 `transport.Connection.Fetcher`。内建 SSH 通过 SFTP 拉取，目标无子系统时在同一连接上使用 SCP。控制行限 4 KiB，最终 ACK 必须完整。文件路径由运维指定，大小受 `MaxOutput` 约束，回执保留字节数与摘要。
  - ViaTFTP 在可选保存前预约上传并验证导出参数。支持自选文件名的设备使用 `transfer.Receiver`。PAN-OS 发送 `running-config.xml`，需要实现 `transfer.FixedReceiver` 的接收端和明确的来源地址。不同来源可并行发送同名文件，每次上传拥有独立的本地文件。设备回显的目标文件名和字节数须与预约、接收端回执一致。返回配置前按回执核对落盘文件的长度和 SHA-256。旧接收端省略摘要时仍核对长度。
- **强制身份核验**。清单名和提示符主机名必须完整匹配（忽略大小写）。截断只接受驱动声明的长度，且本次登录横幅中必须有唯一的完整名称证据。无法证明时只允许读取。
- **身份、传输、并发**：`Options.Identity`、`TransportFor`/`PortFor`、`transport.Fallback`（仅认证前降级）、`PerDevice`。
- **自动识别**（`Dialer.Detect`）：合并各平台的登录与提示符方言登录一次，按注册表顺序发送各个不同的 `driver.Fingerprint` 探测命令。

## 会话、策略与候选配置

[ADR 0004](adr/0004-lifecycle.md) 定义了并发、关闭、权限和证据约束。[迁移指南](migration.md) 列出公开 API 和调用方的变化。

- **会话所有权**。每次操作取得唯一执行权。并发调用立即收到 `busy`。候选句柄在多次调用间保留独占权。关闭会拒绝新操作、取消当前传输和等待，排空后只对健康流执行有界清理。流关闭后释放设备配额。
- **策略**。内建守卫通过后才依注册顺序检查 `connector.Check`。可检查登录准入、就绪、静态命令和实际发送。策略失败或 panic 都阻止该步骤。敏感命令仅有遮蔽文本。
- **观察**。`Options.Observe` 同步接收关联的 `connector.Event`。终端和传输事件报告认证机制、问题、分页、应答、模式边和实际落点。事件没有设备、原文、凭据或回执值。观察者不能否决操作，默认关闭，与会话录像独立。
- **权限**。登录时检查身份。声明了 `driver.PromptInspector` 的平台在每次识别提示符后更新角色证据。一旦降为只读，当前会话不能重新获取写权限。显式写入和每次发送都复核守卫。读取入口 `Show`、`Collect` 对未知命令一律拒绝。
- **批次**。对可确定的命令、保存和检查点等依赖步骤先做预审。实际发送前检查展开的命令及此刻的权限。已发送的行、未知结果、提交回执和确认期限独立保留。
- **模式图**（`Grammar.Modes`/`Edges`/`Default`）：
  - `enter` 用 BFS 求最短路径，只取第一条边执行，然后从实际落点重新规划，步数有上限。
  - 带 `Password` 的边只发送一次凭据；停在原模式即认证失败。
  - `ModeSpec.Exclude` 用于在提示符表达式重叠时重新归类模式。
  - 旧的 `Privilege`/`Config` 会派生出等价的图；派生图中，没有声明路径的操作模式之间不移动。
- **单次调用模式**：`Command.Fail` 只追加、不替换平台 Errors；`ScriptStep.Until` 让脚本步骤停在设备提问处，会话在对话中途标记为 talking，脚本不能停在对话中途。
- **候选配置**。`Session.Candidate` 用于私有候选。一次加载已经发出命令后失败，句柄转为只可丢弃。共享候选需要显式业务隔离。跨会话确认需提供 `CommitProof`，内建 Junos 尚无唯一提交证据。具体状态和恢复规则见 [ADR 0005](adr/0005-procedure-evidence.md)。

## 尚未覆盖

- Comware 归档回滚、VRP 两阶段提交（`commit`）、FortiOS 保存语义：缺少对话证据，暂不声明。
- 事实（型号/序列号/版本）解析在 netops `facts`；本模块只负责执行其只读命令（`Session.Collect`）。
- netman CLI 待后续轮次在 netops 之上重建；TFTP 服务端核验已由 `transfer/tftp` 提供，归档仍在 netops `store/archive`。
- 批量粘贴（流水线下发）、Comware/IOS 配置替换回滚尚未实现：二者都需要实机或实验室对话证据（legacy 中没有）。
- NX-OS、Junos、PAN-OS、FortiOS、TOS、Centec 没有结尾行证据，配置完整性不做判定。
- 更多模式（Comware `super`、tclsh、Junos shell、FortiOS vdom）和 Junos/PAN-OS 候选 Diff 都需要对话证据，见 ADR 0003 后续项。
