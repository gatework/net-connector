# 设备会话复审与验收索引

本轮在 v0.23.0 上集成，以 v0.22.0 及上轮隔离候选为两个对照点。上轮已收紧强制身份校验，拒绝无主机名或任意前缀。截断需驱动宽度声明与独立完整身份佐证。上轮还在发送前复查缓冲的角色证据，并引入单步归档读取计划。本次保留 v0.23.0 的环境拨号入口和应用录像工厂。相应回归位于 `connector/guard_test.go`、`connector/hooks_test.go` 和 `driver/config_plan_test.go`。

以下问题在上轮候选仍需处理。编号用于本轮追踪，整改后的模型见 [ADR 0005](adr/0005-procedure-evidence.md)，调用方变动见[迁移指南](migration.md)。

| 编号 | 风险与结论 | 代码与复核入口 |
| --- | --- | --- |
| P01 | 共用首次拨号器会混用部署凭据和录像。固定凭据按调用组装，普通初始化等待可取消 | `bootstrap/environment.go`、`TestEnvironmentPortConcurrentPins`、`TestEnvironmentPortWaiterCanCancel` |
| P02 | 上下文值和取消原因可带出私有数据。回调只保留期限、取消和显式关联信息 | `connector/callback.go`、`TestHookIsolation`、`TestPolicyReceivesCancellationWithoutCause` |
| P03 | 旧问题的应答、分页和密码可能发给新提示符。匹配处理器内发送也核对待处理输入 | `expect/sync.go`、`terminal/boundary_test.go` 的过期应答及凭据测试 |
| P04 | 捕获失败后可能误用同名旧值，预审也曾压缩步骤号。编译与执行共用计划并保留源步骤 | `terminal/script.go`、`TestScriptFailedCaptureForgetsEarlierBinding`、`TestRuntimeCaptureIsCheckedBeforeSend` |
| P05 | 无效候选正文及原始命令可绕过事务。使用逐行动词白名单、专用入口及动态命令检查 | `driver/candidate.go`、`connector/candidate_boundary_test.go` |
| P06 | 加载部分生效后仍能提交。失败后只允许丢弃，保留模式异常前的设备回答 | `TestPartialCandidateVetoRequiresDiscard`、`TestCandidateKeepsReplyOnWrongMode` |
| P07 | 确认最新提交可能误确认他人变更。绑定身份、唯一提交、期限和同标识回执，内建 Junos 暂停带窗口提交 | `connector/candidate_confirm.go`、`TestRevisionConfirmationAcrossSessions`、`TestCommitRequiresRequestedProof` |
| P08 | 共享候选隔离由应用证明。专用锁动作不接受任意原文，工具在提交前重验双锁 | `vendors/paloalto/candidate.go`、`baseline/internal/bootstrap/candidate_test.go` |
| P09 | 脱敏文本比较及二次构造不能保证执行相同内容。冻结完整规程，发送仍走实时策略 | `connector/procedure.go`、`TestApplyUsesReviewedSnapshot` |
| P10 | 预审忽略后续规程的未知模式，错误落点仍可能继续。预检查模式并核对实际落点 | `TestApplyRejectsUnknownSaveModeBeforeConfiguration`、`TestProcedureModeConstraints` |
| P11 | 空响应被当作成功，未尝试与已发未答混淆。按命令及回执区分 | `TestZeroResponseHasNoVerdict`、`TestApplyModeFailureDoesNotCountBodyLine` |
| P12 | 保存、检查点和回滚丢失回执。逐阶段保留证据、拒绝与清理结果 | `connector/stage.go`、`TestApplyLostSave`、`TestApplyCheckpointAndRollbackEvidence` |
| P13 | 在线与离线读取使用两套判定。绑定顺序、正文范围和证据，拒绝敏感计划及不完整的多步重建 | `TestLivePlanBindsOrderedEvidence`、`TestPANOSConfigModeBoundaries` |
| P14 | 从组合传输推测拉取路由会选错连接。成功拨号返回实际能力，无法拉取时禁止先保存 | `TestDialPreservesSelectedFetcher`、`TestBackupRejectsMissingRouteBeforeSave` |
| P15 | SCP 控制行与最终应答缺少边界。限制控制行并核对完整 ACK | `transport/ssh/scp_test.go` |
| P16 | TFTP 超时与迟到文件的责任不明确。交接或释放均可在会话关闭后执行，不能单凭文件把失败改判成功 | `TestBackupCanSettleLateReceiptAfterClose`、`TestReleaseTransfersSpoolOwnershipOnce` |

## 投产前复核

先用逐字节对话、回环服务和竞态检测验收操作语义。随后在隔离设备验证真实提示符、分页、断线、角色切换和 PAN-OS 双锁列表，分别保留设备及接收端凭证。所有跨仓演练都应区分本地候选和正式标签。正式发布前必须在不含工作区或本地替换的检出上重跑 `GOWORK=off make check`，核对所有直接下游。
