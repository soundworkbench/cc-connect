# 草稿 PR · 飞书 2.0 卡片续执行 CRM 跟进

目标分支为 `local`，任务分支为 `autoloop/cc-connect-127092`。开发基线为 `0e608d9e60dbe9a795d2c67b854ed7f05dd9117e`。

## 启用与停用

沿用飞书长连接的 `card.action.trigger` 订阅。启动时从部署环境读取以下配置。

| 变量 | 用途 |
| --- | --- |
| `CRM_BRIDGE_BASE_URL` | 工作伙伴内网网关根地址，可含路径前缀。生产部署应使用 HTTPS。留空时不加载工作区映射，CRM 默认关闭。 |
| `CRM_BRIDGE_WORKSPACE_TOKENS` | 由部署端安全注入的 JSON 对象，键为飞书操作人的 open_id 或 union_id，值为该用户的工作区令牌。优先按 open_id 查找，找不到时使用事件中的 union_id。没有全局兜底令牌。 |

环境配置作用于本进程的飞书实例。改动后重启服务生效。关闭时只有识别出的 CRM 操作会收到未配置提示，普通消息及审批卡沿用原流程。不要把实际映射写入仓库、工单或日志。

## 与 workpartner PR #216 联调

以下为待双方验证的接口约定。本仓离线测试使用模拟网关和虚构用户。

1. 在隔离测试环境启用 #216，给两个测试用户各配置独立工作区。让网关发出一张跟进确认卡。下拉框及按钮的 `action.value` 都应带相同的 `draft_id` 和归属信息。可用 `owner_open_id`、`owner_union_id`、`owner` 或个人 `session_key`。如使用 union_id，须确认飞书事件的 `operator` 提供该字段。缺少归属或存在冲突时拒绝执行。
2. 选择名为 `selected_entity_key` 的 `select_static`，核对仅收到选择提示，网关调用次数为零。选择按草稿及操作人暂存于内存，30 分钟后失效，成功处理后清除。更换操作人点击原卡，核对拒绝提示和零写入。
3. 用草稿本人点击带 `mode=commit`、`explicit_confirm=true` 的确认按钮。网关延迟时也应在 3 秒内看到处理中。检查 `POST /api/plugin/work-partner/v1/tools/call` 使用对应工作区的 Bearer 鉴权，请求体仅含 `tool=crm_commit_followup` 及 `arguments`。核对原字段保留、无 `union_id`，且 `overrides.selected_entity_key` 优先取表单值，其次取暂存值。
4. 分别用新草稿验证 `followup_only` 仅记跟进、`discard` 忽略草稿。用同一草稿重复确认，核对网关防重和实际记录数。核对成功或防重返回的 `followup_no` 或 `followup_id`、`duplicate` 或 `deduped` 标志与操作人私信一致，撤回窗口从首次入库起算。示例响应为 `{"ok":true,"result":{"followup_no":"F-42","duplicate":false}}`。验证网关失败仅收到核对提示，群聊无私密结果。
5. 移除网关地址重启，复测普通消息与审批决定卡，再点 CRM 卡确认无网关请求。

## 基线测试修正

- 配置矩阵对齐现有默认值 `quiet / true / false`，保留附件开启和 legacy 卡片断言，未改生产默认值。
- 密钥保存与更新各自异步投递通知。测试先等保存通知送达，再触发更新，保留顺序、通知内容及卡片、通知、日志均不回显明文的断言。

## 内层离线验证

| 命令 | 结果 |
| --- | --- |
| `go test -v -run TestCRM ./platform/feishu/...` | 6 组通过，0.071 秒。HTTP 500 来自内存模拟的失败场景。 |
| `go test ./tests/release_local/config_matrix/...` | 通过，0.006 秒。 |
| `go test -c ./core` | 编译通过，未执行测试。 |
| `go build ./...` | 退出码 0。只读模块缓存无法写入 stat cache，构建完成。 |

全仓测试、独立只读复审和跨仓联调待外层执行。
