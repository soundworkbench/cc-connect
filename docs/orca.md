# Orca Bot Adapter (`agent/orca`)

`agent/orca` connects an Orca Bot (via the official `orca` CLI) to `cc-connect` platforms such as Feishu/Lark.

## Containerized Orca & Attachment Directory Visibility

When a user sends images or files through Feishu, `agent/orca` saves them on the bridge host under:

- Default: `<data_dir>/orca-attachments/<msg_id>/`
- Custom: `<attachments_dir>/<msg_id>/` (when `attachments_dir` is set)

For ordinary messages, the saved paths are embedded in the message body sent to Orca so the bot can read them directly from disk.

If Orca runs inside a **container** with a different filesystem view from the bridge host, the bot cannot open an unmounted host path. Make the attachment directory visible inside the container using one of two approaches:

### Option 1: Mount at the same path

Mount the host attachment directory into the Orca container at the **same path** (optionally setting `attachments_dir` to a dedicated shared directory):

```toml
[projects.agent]
type = "orca"

[projects.agent.options]
bot_id = "<ORCA_BOT_ID>"
attachments_dir = "/srv/shared/orca-attachments"
```

### Option 2: Mount at a different path with `attachments_path_map`

Mount `attachments_dir` into the container at a different mount point and configure `attachments_path_map` so `agent/orca` rewrites host path prefixes to container-visible prefixes before sending the message to Orca:

```toml
[projects.agent]
type = "orca"

[projects.agent.options]
bot_id = "<ORCA_BOT_ID>"
attachments_dir = "/srv/shared/orca-attachments"
attachments_path_map = "/srv/shared/orca-attachments=/workspace/orca-attachments"
```

`attachments_path_map` supports:
- Single or comma/semicolon-separated `"hostPrefix=botPrefix"` string
- TOML string array: `["/host/a=/bot/a", "/host/b=/bot/b"]`
- TOML table: `{ "/host/a" = "/bot/a" }`

Matching respects path boundaries (e.g., `/a/b` matches `/a/b` and `/a/b/file.png`, not `/a/bc`) and applies the longest matching prefix first.

## Startup Self-Check

On startup, `agent/orca` inspects `orca_bin`:
- If `orca_bin` looks like a wrapper script or container invocation (e.g., `docker exec`) and neither `attachments_dir` nor `attachments_path_map` is configured, it logs a warning reminding you to mount the attachment directory or configure path mapping.
- If `attachments_path_map` is configured but does not cover `attachments_dir`, it logs a warning so path mismatches are caught immediately.

## Isolate members from the Home Chat

Only people in the project's `admin_from` use the bot's Home Chat. Set `admin_from` before upgrading: with it empty, nobody is an admin. Everyone else is a member and reaches only a session bound under `[projects.agent.options]`:

- `chat_session_map`: group chat ID to Orca chat UUID.
- `user_session_map`: sender open ID to Orca chat UUID, for private chats. Each person needs their own chat. Entries that share a UUID with another user or a group are ignored and logged.
- `user_name_map` (optional): open ID to the display name sent as `sender_name`.

A member without a binding gets `尚未开通`, including in a group missing from `chat_session_map`. The same happens in a private chat when the bound chat is missing or the Home Chat itself, or when the chat list cannot be read. If Orca has closed the bound chat after a period of inactivity, the bridge reopens that same chat and refuses the member only if that fails. The bridge checks this when it starts the session and again before each message. It never falls back to the Home Chat or creates a chat. Members' sessions get no Home decision cards and no worker progress.

Members may run only `/help`, `/whoami` and `/stop`. Cards answer to admins only, except that members may answer cards in their own bound private chat. Answers forwarded to Orca name the person who clicked. Platforms that cannot identify the clicker (currently all except Feishu/Lark) accept no card actions for Orca projects.

Set `inject_sender = true` on the project to prefix each message with the sender's ID, name, role and chat ID. The bridge writes this header itself, so a header typed into the message body does not change the role.

When Orca cannot be reached at all, a bound member's private message is kept instead (see below). It is sent only after the same checks have passed.

## Keep messages while Orca is offline

Messages typed by people are recorded under `<data_dir>/orca-outbox/` before they are sent. If Orca is unreachable, the sender is told that the message was saved. Once Orca answers again, the bridge sends the messages of each chat in order, one turn at a time, and posts each reply to the original conversation with a quote. This also works after a bridge restart. A message ID is delivered to a chat only once.

If a send was interrupted, the bridge looks for the message in the transcript first. It does not resend when it cannot tell, and asks the sender to check. Scheduled input is not kept.

Set `offline_queue = false` to turn this off. `offline_retry_ms` (default 5000) sets how often Orca is probed while messages are waiting. See [the design and rollback notes](orca-offline-replay-pr.md).

## Send asynchronous Home Chat replies to the owner

Set `sync_async_replies = true` under `[projects.agent.options]` to forward completed Home Chat replies after worker, mail or automation wakes. The default is `false`. The shared poller uses the same active and idle intervals as Needs-You discovery, even when `sync_needs_you` is off. It can deliver after a restart before the next user message.

Use one Feishu/Lark platform in the project. Set its `allow_from` to the owner's single `ou_` open ID. For a wider allowlist, set the project's `admin_from` to a single allowed owner open ID. This setting also grants privileged commands. Group-only platforms and ambiguous destinations receive nothing. The bridge addresses the owner by open ID even when the most recent conversation was a group.

On first use the bridge skips existing replies. It saves a cursor digest under `<data_dir>/orca-replies/` scoped to the project, bot and Home Chat. Empty replies, `NO_REPLY` and foreground completions advance the cursor. A failed DM is retried on a later poll. If the CLI omits IDs, identical prompts and replies can be indistinguishable. When the cursor falls outside the CLI history window, only the latest final reply is forwarded.
