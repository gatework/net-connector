# 术语

| 术语 | 含义 |
|---|---|
| 平台（Platform） | 规范平台键，如 `h3c`、`cisco_nxos`，与 netops `device.Device.Platform` 共用词汇。 |
| 驱动（Driver） | 一个平台对象：平台键 + Grammar，外加按证据声明的可选能力。 |
| 方言（Grammar） | 设备 CLI 的声明式描述：登录对话、各模式提示符、提权、分页、错误/告警签名、异步日志、问题形状与应答规则。 |
| 签名（Signature） | 一条可识别的设备话语及其稳定原因（Reason），如 `invalid_input`、`save_ok`。 |
| 规则（Rule） | 对某个问题的自动应答，带风险等级（routine / disruptive）与次数上限。 |
| 规程（Procedure） | 需要正向证据的长操作：保存、提交、检查点、回滚、导出。 |
| 回执（Receipt） | 规程成功的证据：匹配的签名与捕获值（字节数、作业号）。 |
| 模式（Mode） | 提示符所示的 CLI 模式：user、privileged、config、config_sub。 |
| 固定提示符 | 登录后学到主机名并将提示符正则固定到该主机名，避免输出中的 `#`、`>` 被误认。 |
| 登录状态（LoginState） | 登录后得知的设备状态，如 HA 角色及是否可写。 |
| 失步（Desynced） | 会话不再确知设备所处状态（超时、流关闭、中止未回到提示符）；此后拒绝一切调用，不发送字节。 |
| 结尾行（Trailer） | 证明配置完整打印的最后一行，如 Comware `return`、IOS `end`。 |
| 下发集（ConfigSet） | 一台设备的一组配置行及其错误策略（停止 / 继续 / 回滚到检查点）。 |
| 交互脚本（Script） | 运维编写的发送 / 应答 / 期望 / 捕获步骤序列，经同一引擎执行。 |
| 接收回执（transfer.Receipt） | 服务端对一次设备上传的证据：一次性文件名、来源地址、字节数、SHA-256。 |
| 身份钉扎（Identity） | 比对提示符主机名与清单名称，不符时拒绝变更。 |
| 指纹（Fingerprint） | 平台识别用的探测命令与版本输出特征。 |
