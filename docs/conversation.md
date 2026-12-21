# Conversations, lanes, and routing

This document describes what happens after a message reaches the bridge. The
command table is in the [README](../README.md#conversation-controls).

## Project lanes

Each project has a lane with its own saved conversation. One turn runs per lane;
`lanes.max_concurrent` caps total concurrent turns and defaults to `1`. Up to
`lanes.max_pending_per_project` messages wait per lane, default `20`. A message
over the cap gets a queue-full reply and is not queued. `/status` shows the
current project first, then the other projects, with a short next-prompt
preview; `/queue` is an alias. While a turn is active, Telegram shows a typing
action refreshed every few seconds, and `/status` adds `working` with the
elapsed time, the last observed tool name, and `compacting context (~N tokens
before) for Xs` while Cake is compacting. Live progress stays in memory and
stops at completion, failure, cancellation, or shutdown; it is not restored
after a restart. Every non-empty assistant message cake streams is delivered as
its own reply as the turn runs; the final `task_complete` text is not sent again
when it matches the last delivered message.

Each lane keeps one long-lived `cake serve --stdio` owner, started or resumed
lazily from the lane's saved session UUID on the first task. The owner is reused
across turns in that directory and can return to idle without exiting. It is
retired after 10 minutes idle, when `lanes.max_resident_owners` (default `4`,
and never below `max_concurrent`) requires evicting an idle lane, after `/new`,
or on bridge shutdown. When the executable exits before a ready frame without a
serve handshake (for example, an older Cake without the `serve` subcommand), the
bridge falls back to one-shot `cake --output-format stream-json` runs and
remembers the fallback. A ready frame that is rejected, a context mismatch, or a
fatal serve error does not fall back. A ready owner reports its session ID
immediately, so the lane saves it before the prompt runs; an owner startup,
prompt rejection, or task failure is never retried automatically. `/stop` sends
an interrupt to the active task and waits for `task_complete` and `idle` (up to
three seconds, then it retires the owner) without killing a clean owner.

While a lane is busy, consecutive task messages coalesce when the lane frees
up. The turn receives numbered parts in arrival order plus the instruction that
later messages override earlier ones on conflict. A burst is one full-context
cake turn, not one turn per message. `/new` is a barrier: it waits separately
and splits a burst, then retires the lane's serve owner before saving the
cleared session so the next task starts a fresh conversation; it never resets
an owner in process. Each accepted source gets a thumbs-up reaction or a threaded
text receipt if reactions are unavailable. The bridge edits one queue update per
burst. If another project occupies the available slot, the update names it and
offers **Withdraw**. **Details** shows the saved session and scheduler capacity.
Set `lanes.coalesce` to `false` to run one turn per message.

An edit to a message that is still waiting replaces that queued part. An edit to
a message whose turn is already active is queued as a new task. Editing keeps
the original routing decision: a reply-routed message keeps an alias prefix in
its prompt, while a prefix-routed message strips its alias again. A burst's first
reply is threaded to its last source message and says how many messages it
handled.

A failed turn ends that turn; it does not hold the lane. The bridge retains the
failed prompt, attachments, and a bounded error for `/status` and the failure
notice. The next ordinary message, `/new`, or already queued follow-up proceeds
in chat order on the same saved session with the failed turn in history. The
failure notice offers a single **Try again** button, and `/status` offers the
same action. Attachments are retained with the failed job.

**Try again** re-enqueues the exact failed prompt and attachments once, behind
any active turn or queued follow-ups. Retrying may repeat partial file changes;
a retry runs as its own turn and is never coalesced with later messages. The
button is bound to the retained failure and bridge run, so a stale tap after a
newer failure, a successful turn, `/new`, or `/stop` is rejected. Failure
notices are plain text: terminal escape sequences and non-printing control
characters are stripped, repeated blank lines collapse to one, and notices are
cut at 1,500 characters with a `… (truncated)` marker. The `/status`
retained-error preview applies the same sanitization. The service log keeps the
captured stderr unchanged for diagnosis; with empty stderr the notice keeps
cake's exit status and generic error text.

Queued follow-ups continue in order after a failure unless `/stop` (or a queue
**Withdraw**) removes them. `/stop` is the single interrupt-and-clear control:
it cancels active work, clears pending messages, and drops the retained failure.
`/cancel` remains its alias. `/new` starts a fresh conversation after pending
work and clears the retained failure.

If cake rejects a resume because the saved session's project context changed,
the bridge clears that lane's saved session. The next task then starts a fresh
conversation instead of failing on the same stale session; queued follow-ups
proceed automatically. After a restart, an interrupted active turn is reported
once, retained as a failure with **Try again**, and never automatically rerun;
the lane stays usable and pending follow-ups proceed. Completed file changes
remain. `/resend` resends only failed or uncertain Telegram replies, not cake
work; `/status` shows the count and a **Resend failed replies** button when
needed. Cancellation does not undo completed changes.

## Routing

Routing is deterministic and never asks a model. A reply to a bridge message
sent for a project routes to that project. That applies to ordinary text and to
project controls such as `/new` and `/stop`; an explicit project
argument wins over the reply. If the reply binding expired or the project is
unavailable, the bridge saves your input and offers destination buttons. You
can choose once or dismiss, including after a restart. Otherwise a leading
configured alias such as `cake: ...` (case-insensitive) routes one message and
is removed from the prompt. Everything else goes to the default project. An
unknown alias stays in the prompt and uses the default. Explicit names and
prefixes prefer exact spelling, then a unique case-insensitive match. Ambiguous
names and invalid explicit targets open a picker. Set `routing.reply` or
`routing.prefix` to `false` to disable that rule.

In a shared chat with several projects, the pinned current-project message has
a **Switch project** button. `/project` or `/switch` sends an inline keyboard
with one button per alias. A tap sets the durable default project, confirms it,
and leaves every lane's queue and running turn untouched. The picker never
invokes cake. Buttons identify the configured alias, so a stale button for a
removed project is rejected. `/project cake` and `/switch cake` remain text
shortcuts.

When more than one project is configured, every project-addressed reply starts
with `project · `, including queue acknowledgements, project-control
confirmations, errors, and assistant output. This keeps a late result from
another lane recognizable. A single-project chat omits the label. The visible
label is presentation only; routing still uses the reply index and prefix rules.

## Global stop

`/stop all` and `/cancel all` ask before canceling. The confirmation lists the
affected active and waiting work and offers **Stop all projects** and
**Keep working**. It is bound to the work shown: if an active turn or queue
changes before you tap, the old buttons are rejected and nothing is stopped. A
second tap, a newer `/stop all`, or a bridge restart also expires the
confirmation. Confirming cancels active work and clears every queue and retained
failure; completed changes are not undone. If no lane has work, `/stop all`
replies that there is nothing to stop.

## Command menu

At startup cake-bot registers `/project`, `/new`, `/status`, `/stop`, and `/help`
in the owner's private-chat Telegram command menu. `/start` and the secondary
commands (`/switch`, `/queue`, `/cancel`, `/resend`, `/to`, `/bind`) still work
when typed but are omitted to keep the menu short. Registration is scoped to the
owner's chat, retried on every start, and best-effort: a Telegram API failure
is logged and polling continues, so the commands remain available when typed.

## Private project topics

Enable forum topics for your bot in Telegram, check that `-check-bot` reports
`has_topics_enabled: true`, then set `routing.topics` to `"auto"` and restart
the bridge. The default is `"off"`. The bridge provisions one topic per project
and reuses the saved binding and Cake conversation on restart. Open the command
menu and tap **project** to get the directory. Each button opens the
corresponding topic and shows its work state.

In a project topic, text and project controls address that project. In General
with several projects, sending ordinary text opens a one-time destination
picker. Output, queue notices and resends go to the selected topic. When private
topics are unavailable, the shared-chat picker remains available.

At startup the bridge retries a transient `getMe` failure with bounded backoff.
It caches the bot username in saved state; during a later outage, that cached
identity keeps existing topic bindings routing, while new topic creation waits
for a successful identity check. If `getMe` reports a different bot ID, the
bridge treats it as a new topic namespace: it clears old topic bindings and
stale Telegram thread/message references from queued work, retained failures,
and retained replies, then creates topics for the configured projects. A
definitive `has_topics_enabled=false` disables topic routing, clears the cached
bot identity, and logs the reason. A rejected bot token fails startup with a clear
error. When topic routing is disabled, the shared-chat picker remains
available.

If Telegram loses a topic-creation response, inspect the owner's chat for the
topic before creating a replacement. Open the intended topic and send
`/bind <project>` to attach it. Use the same command in a replacement for a
deleted topic after the active turn finishes. Rebinding redirects queued work,
retained failures, and retained output addressed to the old topic. Send
`/resend` to deliver retained replies. The bridge saves creation intent before
calling Telegram so restarting cannot create a duplicate.

## Attachments

A document or photo with an optional caption is downloaded before routing and
before the task is queued. The largest available photo rendition is used. The
saved file is private, and the prompt begins with
`[telegram attachment: /absolute/path]` followed by the caption. Attachment
messages follow reply, topic, and default routing; a caption is prompt content
and cannot carry a command or project alias. Files are capped at 10 MB. Voice,
audio, video, stickers, and other media receive a clear rejection. Unreferenced
files expire after seven days at startup; queued, active, retained failed-task,
and pending destination choices keep their files.

Documents always stay as file references in the prompt. Saved photos are also
sent as native `images` path attachments when the lane's `cake serve` owner
advertises the `image_attachments` feature in its ready frame. When the owner
omits that feature (for example a text-only model or a one-shot fallback),
photos stay as file references and the bridge sends a short notice that inline
image attachments are unavailable. If an owner that advertises the
feature rejects the prompt with `invalid_image` before acceptance, the bridge
retries once without inline images and sends a notice that the photo was sent
as a file reference instead. Images are never silently dropped. Queued jobs,
destination choices, failures, and coalesced bursts all retain the photo paths
together with the full attachment list.

## Access

Only messages and callback taps from the configured numeric owner ID in that
owner's private chat are accepted. Telegram bot chats pass through Telegram;
consider that when sending project contents or results. Groups and approval
buttons are not supported; project selection and queue controls are available
through inline buttons.
