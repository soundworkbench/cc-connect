# Orca 离线持久化与按序补投（基于最新 `local` 适配）

本变更在最新 `local`（含 PR #7/#8/#9/#10）上实现飞书消息在 Orca 离线/断连期间的独立磁盘持久化队列、按会话严格去重与恢复连接后的按序安全补投，同时完整保留既有全部能力。

## 变更概要

- **独立磁盘队列与原子写盘（`agent/orca/delivery.go`）**：
  - 按 `sha256(project + "\x00" + bot_id)` 隔离存储于 `<data_dir>/orca-delivery/<scope>/queue.json`。
  - 通过同目录临时文件 + `fsync` + `os.Rename` 原子落盘；若检测到损坏文件自动备份为 `.corrupt.<ts>` 并安全重建。
- **按会话严格去重与 FIFO 补投**：
  - 基于 `(session_key, message_id)` 在待投递队列与已确认历史（上限 2048 条滚动保留）中双向去重。
  - 在线直通路径与离线补投路径确认成功后均落盘记录；跨会话互不影响，进程重启后不丢未投递消息、不重复投递已确认消息。
  - 若目标会话已有离线积压，新消息到达时先按序补投积压消息，防止乱序。
- **重启自动恢复（`core/interfaces.go`、`core/engine.go`、`agent/orca/agent.go`）**：
  - 在 `core` 新增可选能力接口 `AgentStarter`，`Engine.Start()` 阶段自动唤醒 `agent/orca` 后台补投器（指数退避），即使重启后尚无新消息也能自动恢复补投。
- **兼容性保持**：
  - **PR #7（`sync_async_replies`）**：后台补投成功后自动唤醒 `botPoller`，使异步回复及时推送给 owner。
  - **PR #8 / #10**：在线直通路径完整保留发送前基线（pre-send baseline）、换行保留、跨轮边界与 `::orca-visual{...}` 清洗。
  - **PR #9（私聊隔离）**：`verifyPrivate()` 保持 fail-closed，离线期间无法校验时不入队；若私聊消息在发送瞬间断连入队，补投前会再次校验 `user_session_map` 与会话状态，已关闭/移除/变为 Home Chat 时直接丢弃，绝不回落 Home Chat。

## 可选配置（`[projects.agent.options]`）

| 配置项 | 默认值 | 说明 |
| --- | ---: | --- |
| `offline_replay` | `true` | 是否启用离线持久化与自动补投（置 `false` 可立即关闭） |
| `offline_retry_ms` | `3000` | 后台补投初始重试间隔（毫秒） |
| `offline_max_retry_ms` | `30000` | 后台补投退避上限（毫秒） |
| `offline_max_queue` | `500` | 单 Bot 本地队列最大待投递条数 |

## 回退说明

1. **配置级即时止血（无需发版）**：在对应项目 `[projects.agent.options]` 中设置 `offline_replay = false` 并重启 `cc-connect`，即立刻退回原始直连发送行为；磁盘目录 `<data_dir>/orca-delivery/` 不会影响既有逻辑。
2. **代码级一键回退**：在代码托管平台对合入 PR 点击 **Revert**，或在回退分支执行 `git revert --no-edit <merge-commit-sha>` 后重新构建发布。
3. **清理残留队列（可选）**：如需彻底清除未投递缓存，可在确认无需补投后移除 `<data_dir>/orca-delivery/`。
