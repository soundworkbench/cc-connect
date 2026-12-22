# 九桥共用的 Orca 适配器候选版本

目标分支为 `ref/pr5-with-patches`。任务分支 `autoloop/cc-connect-127165` 的起点和本地 `origin/ref/pr5-with-patches` 均为 `e9110c5ee3a4ee8b48101e101b2a9a97375f53fd`。基线已包含 PR #2、#3 和 #5。以下核对基于六份离线差异和模拟测试，未连接线上九个桥。

## 历史功能核对

| 参考提交 | 合入行为 | 核对用例 |
| --- | --- | --- |
| `ebbd7482` | `/usage` 按 Bot 查询服务商额度，Bot 信息缓存 5 分钟。支持自定义 `usage_cmd`，Antigravity 缺少快照时尝试 `agy -p /usage`。支持卡片和文本。 | `TestAgentGetUsage_PrimaryAccountListAndCache`、`TestAgentGetUsage_AntigravityFallbackToAgyCLI`、`TestEngineCmdUsage_OrcaCardAndText` |
| `2e5369d1` | 共享轮询发现活跃工兵才读取一次 `worktree ps`，把工具步骤或最近进展分发给订阅会话。排除主会话和已知属于其他 Bot 的工作树。无匹配时保留原进度。命令耗时不会误报模型慢。 | `TestListWorkEnrichesActiveWorkersFromWorktreePS`、`TestListWorkSkipsWorktreePSWhenNoActiveWorkersAndHandlesPSFailure`、`TestWorkerProgressExcludesOtherBotsAndPrivateInputs`、`TestTaskStartedAndProgressPreserveStepCommand` |
| `cd4e8c6b` | 普通聊天直接发给对应会话。插话用 `agent send --now`，按回执用 `agent wait` 等待。插话另开一轮时，保留前一轮进度并等待后一轮结果。空闲或插话失败交由引擎排队。 | `TestMidTurnSteerMergedIntoTurn1`、`TestMidTurnSteer0540RaceTurn2NeverDropped`、`TestSteerEdgeCasesAndWaitExitCodes` |
| `4fc61946` | `attachments_dir` 控制宿主机落盘位置，`attachments_path_map` 按最长完整路径前缀改写。启动时检查包装脚本与映射范围，实际挂载仍需部署方确认。参见 [附件示例](orca.md)。 | `TestAttachmentsPathMapParsingAndRewriting`、`TestCustomAttachmentsDirAndPathMapEndToEnd`、`TestAttachmentVisibilityStartupCheck` |
| `94495399` | 飞书群消息在 `allow_chat` 范围内使用 `group_allow_from`，未配置时沿用 `allow_from`。私聊和普通卡片仍按 `allow_from` 校验。发送人头按 `admin_from` 标记角色。映射群聊不订阅主会话工兵或决策，限制会话列表和切换范围，启动失败不回落主会话。 | `TestGroupACL_*`、`TestBuildSenderPrompt_RoleOwnerAndMember`、`TestInitialSessionResolver_*`、`TestNonHomeSession_*`、`TestBotPollerIsolatedChatNeverSubscribes` |
| `e73180d6` | 原卡绑定项目、会话、事项、问题和回执。提交前持久化意图，接受后按事件查询状态。跨会话完成或重启后只更新原卡。提交结果不明时提示核验，禁止自动重投。 | `TestDecisionCrossChatCompletionWithoutAssistant`、`TestDecisionSubmissionRequiresBoundReceipt`、`TestDecisionTimeoutRecoveryWithoutResubmission`、`TestDecisionTracking*`、`TestCUJ_Decision1_ChatContinuesWhileChoiceRuns` |

九桥共用同一构建产物，各自沿用独立配置和数据目录。放开群成员前，应在飞书平台选项中限定 `allow_chat`，并在对应 Agent 选项中用 `chat_session_map` 为每个开放群指定独立的非 Home 会话。已有本地会话 ID 与映射冲突时，以配置的映射为准。未映射的聊天沿用原来的会话选择规则。

## 既有能力与轮询边界

- PR #2 保留飞书 2.0 CRM 回调及工作区、草稿归属校验。普通决策回调仍走决策处理入口。
- PR #3 的普通决策、阻塞问答和带回执的决策共用待办同步指令。带回执的提交复用核验事项时读到的 Version，要求 Bot 先按预期版本执行 `in-progress`，再继续推进。
- 已知回执的状态跟踪复用核心决策调度器。首次受理立即核对，后续按 30 秒重试间隔或决策事件唤醒。无截止时间的未点击卡、空库和已完成卡均不安排周期查询。终态写卡失败仅重试原卡更新。此机制与 PR #5 发现新待办的列表查询相互独立。
- 每个 Agent 最多启动一个主会话轮询器，第一次注册时通过原有 orcaClient 读取基线。后续会话复用最近的快照。只向已成功发送过消息且仍存活的会话广播 Bot 级变化。每个会话独立处理工兵状态、决策去重与回复路由。单轮同一事项只取一次详情。
- 前台继续独立读取聊天记录。发送成功、决定回传和轮次正常结束通过容量为 1 的通知通道唤醒轮询器。在途工兵或进行中的轮次维持活跃频率。连续两次成功查询均无在途工兵，且空闲满两分钟才暂停工兵查询。查询失败不计为空。发现新决策时也恢复工兵查询。
- 关闭会话或取消其父上下文都会注销订阅。最后一个主会话退出时取消 CLI 上下文、停止计时器并等待轮询器退出。没有已发送消息的会话时只等待通知。
- `core/task_cards.go` 中的摘要请求与平台写入分别计数。HTTP 401、403、404、410 或不支持的操作立即熔断，其他错误连续 3 次熔断，成功清零。摘要失败停用该卡定时刷新，只接收真实进度与终态。平台更新失效时移除活跃、跟随和恢复记录，迟到的进度不会重开同一张卡。每次熔断记录一次，失败写入不记为更新成功。

## 默认配置

均在 `[projects.agent.options]` 下设置。现有部署无需改配置。

| 配置 | 默认 | 含义 |
| --- | ---: | --- |
| work_poll_interval_ms | 2000 | 活跃工兵查询，兼容 work_poll_ms |
| item_poll_interval_ms | 3000 | 活跃决策查询，兼容 item_poll_ms |
| idle_after_ms | 120000 | 进入轻空闲 |
| idle_item_poll_ms | 15000 | 轻空闲决策查询 |
| deep_idle_after_ms | 600000 | 进入深空闲，自最近活动算起 |
| deep_idle_item_poll_ms | 60000 | 深空闲决策查询 |
| sync_needs_you | true | 关闭新待办发现，不影响已受理的回执跟踪 |

有效长名称优先。空闲阶段不会缩短查询间隔，决策查询间隔上限 60 秒。这个上限指轮询调度，实际送达还受 CLI 耗时、服务可用性与平台投递影响。工兵休眠期间没有独立的工兵发现请求，外部单独启动的工兵需要下一次活动唤醒查询。

## 负载估算

以 9 个 Bot 各有 1 个已发言会话、无在途工兵、无新事件估算。旧循环每 2 秒检查一次，3 秒的决策间隔通常落在第 4 秒。每个会话每分钟约 30 次工兵列表加 15 次决策列表。9 个 Bot 共约 405 次。轻空闲合计 36 次，减少约 91.1%。深空闲合计 9 次，减少约 97.8%。旧会话更多时，旧开销随会话数增长，新开销随 Agent 数增长。

若每次 CLI 的 CPU 成本近似相同，且 208% 的基线全部用于上述轮询，则对应轻空闲约 18.5%、深空闲约 4.6%。这是轮询成本的线性估算。要让整机相关进程在深空闲时降幅超过 90%，按上述模型，原 CPU 中轮询占比须超过约 92%。持续活跃时每个 Bot 默认每分钟约 50 次列表查询。如果工兵持续在途，还会增加约 30 次工作树查询。消息触发的刷新、前台对话、额度查询和未完结决策的详情查询另计。未连接生产环境，实际 CPU 降幅待按相同会话数和活跃比例测量。

## 离线验证

新增测试使用 Go 虚拟时钟、内存 CLI、模拟摘要函数和内存平台。双会话在 6 秒窗口内合计查工兵 3 次、决策 2 次、同一事项详情 1 次。轻空闲 8 分钟查决策 32 次，深空闲 2 分钟查 2 次，两个窗口均无工兵列表调用。另覆盖深空闲自动决策、发言唤醒、持续 11 分钟的工兵及完成回报、决策回调和最后订阅退出。

模拟摘要网关拒绝后，5 分钟只发起 1 次摘要请求，周期更新 0 次，真实进度与结束各更新 1 次。模拟平台拒绝后只尝试 1 次，连续临时故障尝试 3 次，同一管理器内健康卡继续更新。

飞书测试通过内存 HTTP 传输模拟通讯录拒绝、群成员分页和卡片回调。决策测试使用虚拟时钟，空库、待用户点击和已完成阶段分别推进一小时，状态查询均不增加。并发重复点击只提交一次，重启后可继续更新原消息。

按顶层用例计，共 84 项通过。耗时为 Go 输出的包测试时间。

| 本轮离线命令 | 退出码 | 结果 |
| --- | ---: | --- |
| `go build ./...` | 0 | 构建通过 |
| `go test -v ./agent/orca/...` | 0 | 43 项，1.104s |
| `go test -v -run "^Test(GroupACL\|CRM)" ./platform/feishu/...` | 0 | 9 项，0.975s |
| `go test -v -run "^Test(DecisionTracking\|InitialSessionResolver\|TaskCardProgressHTTP403\|TaskCardRefreshFailureIsolated)" ./core/...` | 0 | 8 项，0.023s |
| `go test -v -run "^Test(BuildSenderPrompt\|CUJ_Decision1_\|TaskStartedAndProgressPreserveStepCommand)" ./core/...` | 0 | 12 项，0.053s |
| `go test -v -run "^Test(DecisionCard\|DecisionTap\|DecisionDeadline\|DecisionSurvives\|DecisionAndForm\|AskUserQuestionBecomesDecisionCards\|VoidDecision\|MultiDecision\|DangerDecision)" ./core/...` | 0 | 12 项，1.595s |

模块缓存只读，Go 提示无法写入 stat 缓存。构建成功，未下载依赖。全仓 `go test ./...` 留给外层具备回环网络的离线环境。此处仅核验独立工作树，未提交、推送或创建 PR。

## 一键回退

如以单个压缩提交合入，可在代码托管平台对该 PR 使用 **Revert** 创建回退 PR，或在回退分支运行 `git revert --no-edit <合入提交SHA>`。部署回退按原审批流程选择各桥升级前配套的二进制和配置。保留当前决策文件，避免用旧快照覆盖已经提交的回执。

决策文件新增可选的 `tracking` 字段。旧版仍能识别 `delivered`，但不支持跟踪的版本会停止更新未完结卡，并可能在写入时丢弃跟踪字段。回退前应保存当前文件并记录未完成事项，逐项核验，避免重复提交。未执行部署或回退。
