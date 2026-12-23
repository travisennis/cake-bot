# Recovery and delivery guarantees

State uses private files, atomic writes with fsync, and a process-lifetime
advisory lock. A second bridge using the same state file fails immediately. Use
only one listener per bot token; Telegram polling conflicts if another instance
is already polling or a webhook is configured.

State files carry `schema_version: 4`. Before migrating an older file, the
bridge writes a one-time `<state_path>.v<old>.bak` backup with mode `0600`; it
never overwrites an existing backup. A file from a newer schema fails startup
with an actionable error and is left untouched. Older lane fields
(`pause_update_id`, `compacting`, `held`, `failed_at`, `session_id`, and single
`update_id`) still decode; lane migration clears them and the next save omits
them. Destination pickers expire after 24 hours and are capped at 100, oldest
first. Failed or uncertain replies are capped at 200 entries or 1 MiB
serialized, oldest first. The reply index keeps at most 200 delivered bot
messages for reply routing, oldest first; an evicted reply falls back to the
destination picker. The durable outbox
accepts at most 1,000 replies or 4 MiB serialized; a reply that would exceed
either cap is refused and logged instead of evicting pending delivery work.
Pruning runs at load/startup and after delivery; queued jobs, active jobs,
retained failed-task records, and pending delivery are never pruned.

Removing a configured project retires its saved path, lane, session, topic
binding, reply routing, burst receipts, queued and failed replies, and default
selection, but only when the lane and any legacy queue have no active or queued
work. A retained failure is display/action state only and does not block
retirement. `cake-bot project remove` checks that work
before stopping the service, performs the retirement while it is stopped, and
restarts a service that was running; a manual config edit lets the next start
retire idle state. A project whose configured path changes is rejected instead
of silently resuming the old conversation in the new directory.

Inbound documents and photos live under `attachments/` beside `state_path`,
with a `0700` directory and `0600` files. Jobs and destination choices keep the
full attachment list plus the subset of Telegram photo paths eligible for native
serve image attachments; schema 3 added the photo image references, and
schema 4 records whether an alias prefix was stripped when a job was routed.
Startup removes unreferenced regular files older than seven days; it never
removes a file referenced by a queued, active, retained failed-task, or
destination-picker record, and it never follows a symlink.

Incoming update offsets and queued tasks are persisted together before polling
acknowledges them. The active task is persisted before launch, and its session
ID is saved as soon as a serve owner reports ready and again on `task_start`
when cake reports it. State records every project lane and its pending jobs.
Resident serve owners are in memory only: graceful shutdown retires them after
active task results settle, and a restart always starts fresh owners from the
saved session IDs. A serve owner treats stdin EOF as shutdown, so an owner whose
bridge pipe closes stops instead of continuing work. MCP server status,
reconnect progress, notices, and their message IDs are also memory-only and are
not added to schema 4; only ordinary outbox replies are persisted, with the
notice correlation key omitted from the state file. A restart drops notices and
any pending reconnect, so stale buttons from the previous run are rejected.
After a restart, an interrupted active task is reported once, retained as a
failed task with an explicit **Try again** button, and **never automatically
rerun**; the lane stays usable and pending follow-ups run automatically.
Already completed file changes remain. A hard kill of the bridge can
leave a cake process briefly alive; inspect local processes/work before
restarting work in that case. Graceful shutdown waits for process cleanup.

Replies are split into individually persisted chunks of at most 4096 UTF-16
units; interactive replies may also carry an inline keyboard on the first
chunk. Assistant Markdown is rendered as Telegram HTML by default, with a
plain-text fallback; set `telegram.format` to `"plain"` to disable rendering.
Each assistant message is added to the durable outbox before cake continues, so
a restart can still deliver messages the turn already produced. Telegram
rate-limit responses get bounded `retry_after`-aware retries on sends, edits,
reactions, and pins, with per-chat pacing. Polling treats a 401 as fatal, backs
off a 409 conflict, honors 429 `retry_after`, and uses jittered exponential
backoff for transport and 5xx failures. Other failures or a crash during a send
retain the chunk as failed/uncertain; `/status` shows the count and offers a
**Resend failed replies** button, and `/resend` explicitly resends it.
Exactly-once delivery cannot be guaranteed after an ambiguous network failure,
so retrying may duplicate a chunk. Earlier successful chunks are not replayed. A
permanently rejected chunk also stays available for explicit resend; inspect the
local state/logs when necessary.

Queued lane work resumes after a restart whether or not an active task was
interrupted. `/stop` clears a queue and drops a retained failure instead. Keep
the private state file: deleting it loses conversation bindings, lane queues,
and deduplication progress. Corrupt state fails closed.
Telegram only retains unreceived updates for up to 24 hours. See the
[Bot API](https://core.telegram.org/bots/api#getting-updates).

Images are sent inline only when the ready owner advertises `image_attachments`.
If the owner omits the feature, the run falls back to one-shot, or Cake rejects
an image before `prompt_accepted`, the bridge keeps the file-reference prompt
and posts a short visible fallback notice; an `invalid_image` rejection is
retried once without inline images, while a failure after acceptance is never
replayed.

MCP status frames (`mcp_server_status`) and explicit reconnect frames
(`mcp_reconnect_result` and nonfatal `mcp_reconnect` `serve_error` rejections)
are decoded control frames like any other: unknown frame types and fields are
ignored, and `mcp_reconnect` is sent only after an explicit button or command
to a current owner that advertises the feature. The runner pins the lane's owner
against idle expiry and resident eviction while a reconnect is in flight and
fails the waiting request if the owner exits or is replaced. A reconnect is
never queued, automatically retried, or replayed after a failed result. Notice
sends and edits use the durable outbox: if an initial notice or edit is lost or
ambiguous, the reply stays in failed replies for the existing `/status` and
`/resend` flow, which may duplicate a message on retry. Owner retirement,
replacement, `/new`, `/bind`, and bridge shutdown clear active notices with an
edit (a topic rebind posts the current warning in the new topic) and ignore
late events from the old owner ID. Service logs include only the safe
server name, state, reason code, and rejection code — never hints, server
message text, raw stderr, or credentials.

The adapter forwards every non-empty assistant `message` record from stream-json
and does not forward reasoning or tool logs. Function-call records contribute
only the tool name to live status; their arguments and outputs are never
decoded, stored, logged, or sent. Compaction lifecycle records contribute bounded
diagnostics to the service log and short turn notices; generated summary text
and retained-tail payloads are never stored, logged, or forwarded. It uses final
`task_complete` output for the turn outcome and does not repeat text that was
already delivered as the last assistant message. Event size is capped at 64
MiB, so unusually large stream events (such as embedded images) stop the run
with an error. Cake's execution failures are checked in its final event even
when its process exits zero. No new approval mechanism is introduced: cake's
existing tool and sandbox policies remain in effect.

For lane state and command behavior, see
[conversation.md](conversation.md).
