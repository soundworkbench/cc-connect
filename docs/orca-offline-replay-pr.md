# 草稿 PR · Orca 共享桥离线收件与安全补投

目标分支为 `local`，工作分支为 `autoloop/cc-connect-127117`。本地 `origin/local` 和开发前 HEAD 均为 `dac00f700fea309fc6ec547ed86b0ad56b888ddd`。本文供外层创建草稿 PR 时使用。内层仅修改独立工作树，未提交、推送、创建远端 PR 或部署。

## 改动摘要

- `agent/orca` 的普通消息、决策卡和阻塞式卡片回答共用投递队列。目录按项目、机器人、Orca HOME 配置和发送方隔离。去重键由机器人、目标会话和原消息 ID 计算。阻塞式回答使用请求 ID，缺少平台 ID 的决策可用事项事件和选择派生标识。其他无 ID 的合成输入按独立请求处理。
- 每个会话独立按入队先后补投。连接被拒绝等明确离线错误会保留待投正文与必要附件路径。后续同会话消息排队，其他会话可以继续发送。初始化时从本实例队列启动恢复，无需用户再发消息。不会从历史会话或聊天记录生成任务。
- 普通消息使用原 `--chat`，未解析的 Home 使用该机器人默认路由。卡片用原 `--item` 和 `handoff`。重试前查询事项，已绑定的会话不匹配时终止。队列接收或去重后用 `NO_REPLY` 结束当前前台轮次。后台仅补投至 Orca，不把延迟结果转发到后续飞书轮次。
- CLI 标题使用不含正文的哈希标识，正文继续走标准输入。调用前将记录原子切换为仅核实状态。超时、中途断连、发送期间进程退出后，仅通过 `agent read` 读取目标会话最近至多 100 条记录核对用户消息中的该标识。若 Orca 未展示标题、记录已滑出窗口或无法核实，持续只读核查至上限并终止，可能漏投。不会凭空窗口、相同正文或助手复述重发指令。
- 队列位于 `<cc_data_dir>/orca-delivery/<实例摘要>/queue.json`。目录按 0700 创建，文件按 0600 创建，同目录临时文件同步后原子改名。仅明确待发的消息保留必要正文。已送达、拒绝、过期和重试耗尽后仅保留短哈希与时间戳。日志省略 CLI 原始错误、正文及附件名。原有本地附件生命周期不变。

## 配置

在已有 `[projects.agent.options]` 下可加以下两行。默认启用，现有配置无需改动。每个实例目录由单一桥进程管理。

```toml
replay_ttl_sec = 1200
replay_max_retries = 25
```

有效期可设 1 至 86400 秒。后台尝试上限可设 1 至 1000 次，包含仅核实的尝试。退避从 1 秒开始翻倍，封顶 60 秒，先到有效期或次数上限即终止。终态去重保留 24 小时。重启沿用记录中的绝对到期时间、下次尝试时间和已用次数。

## 离线实测

在当前任务工作树使用预置 Go 环境，新增用例仅使用内存 CLI 和临时目录。两项命令均首次退出 0，自修 0 轮。

| 命令 | 本次证据 |
| --- | --- |
| `go test -v ./agent/orca/...` | `PASS`，`ok github.com/chenhg5/cc-connect/agent/orca 2.502s`，21 个顶层测试、14 个子用例通过 |
| `go build ./...` | 退出 0。Go 提示预置只读模块缓存无法写入 stat cache，构建完成，未改缓存或重试 |

| 验收点 | 用例及结果 |
| --- | --- |
| 离线、恢复和进程重启 | `TestOfflineFIFOAndRestartWithoutNewSession` 验证首条离线、重复事件和后续消息按序处理，重建 Agent 后无需新会话，二次重启仍去重 |
| 结果不明 | `TestUncertainSendVerifiesReceiptWithoutResending` 覆盖立即核实与重启后核实，均仅调用一次发送。`TestDisconnectedSendStaysReadOnlyAndDoesNotBlockOtherChat` 验证另一会话可用 |
| 过期及次数上限 | `TestOfflineExpiryAndRetryLimit` 验证过期重启零补投、上限 2 次时总计 3 次发送、正文清除 |
| 多机器人和卡片 | `TestReplayBotSessionAndCardIsolation` 覆盖同 ID 跨机器人、会话和两类卡片。`TestReplayRejectsMovedCard` 验证改绑后零补投。`TestUnresolvedHomeDedupAfterRecovery` 验证 Home 恢复后去重 |
| 正常在线和隐私 | `TestOnlineConcurrentDuplicateAndCleanReceipt` 验证 8 个并发同 ID 事件仅发送一次。`TestDeliveryLogsAndJournalPrivacy` 与 `TestRejectedCommandRedactsDiagnosticsAndIsNotReplayed` 检查文件权限、日志和清理。已有引擎进度卡、附件与决策卡用例均通过 |

全仓测试及独立只读复审留给外层。本次未访问真实账号、生产数据或外部服务。模拟回执覆盖标识可见及不可核实两种情况，未在线验证真实 CLI 的标题呈现方式。

## 一键回退方案

在独立集成分支上，对未来包含本改动的单个提交执行 `git revert --no-edit <本次变更提交号>`，按既有审批流程构建并切回基线版本。当前未执行。旧版本不会读取新增队列。回退时先停止新版本的消费者，隔离该实例队列并按数据保留规则清理，避免重新启用时补发回退前的指令。无需迁移原会话库或回放历史记录。
