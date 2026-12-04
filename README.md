# cake-bot

A personal Telegram front end for the [cake CLI](https://github.com/travisennis/cake). Send a task from your phone, let cake work in a configured directory on your computer, and continue the conversation by replying.

The bridge schedules one cake process per turn in each project lane. Follow-ups use `--resume` with the saved session UUID, and a burst of messages queued while a lane is busy runs as one turn by default. After a clean turn it can run one `cake-compact` process to compact the conversation in place before the next turn starts. Cake keeps its configured model, tools, sandbox, project instructions, and skills. The bridge does not override model, profile, or reasoning settings.

Requires macOS or Linux, Go 1.25+ to build, an installed/configured cake executable, and a Telegram bot token. Context compaction additionally requires `cake-compact`. There are no third-party Go dependencies. Your computer must be awake and online to work; on AC power the installed macOS service prevents idle system sleep while the bridge runs.

## Install

Prebuilt binaries are published on the
[GitHub releases page](https://github.com/travisennis/cake-bot/releases). Each
`v*` release ships macOS and Linux archives for `amd64` and `arm64`, plus
`checksums.txt`.

Homebrew:

```sh
brew tap travisennis/tap
brew install travisennis/tap/cake-bot
```

Use the full formula name; `cake` by itself is a different Homebrew package.

Direct install into `${BIN_DIR:-$HOME/.local/bin}`:

```sh
curl -fsSL https://raw.githubusercontent.com/travisennis/homebrew-tap/master/install.sh |
  sh -s -- cake-bot
```

Then run `cake-bot setup` (see below). Setup installs the background service;
Homebrew users should not also use `brew services`.

### Build from source

```sh
just hooks
just build
# Or: go build -o bin/cake-bot ./cmd/cake-bot
```

The executable is `bin/cake-bot`. `just install` builds it into `~/bin`.
Run `just hooks` once per clone to install the `commit-msg` hook that requires
Conventional Commits.

## Upgrade from cake-telegram

For a normal upgrade, run `cake-bot setup` and skip `cake-bot migrate`.
Setup detects a `.../cake-telegram` data directory and migrates it before
writing or installing anything else, then reuses the migrated configuration
and installs the renamed service without asking for the token again.

Use the standalone migration only when you want to preview the move or
separate the data move from service installation:

```sh
cake-bot migrate -dry-run   # show the planned move
cake-bot migrate            # stop the old service, move data, remove old binary
cake-bot setup              # install the renamed service
```

Migration unloads the old `com.travisennis.cake-telegram` LaunchAgent (or the
`cake-telegram.service` user unit), moves the data directory to `.../cake-bot`,
rewrites an explicit legacy `state_path`, preserves the token, projects, saved
sessions, and lanes, and removes `cake-telegram` from the standard user install
locations. On macOS, environment variables in the old LaunchAgent's
`EnvironmentVariables` dictionary are copied into the new private `env` file
(except `PATH`, `TELEGRAM_BOT_TOKEN`, and `CAKE_INTERACTION_CHANNEL`) so a
provider key does not disappear with the old service. If the new directory
already has data, migration leaves both directories untouched rather than
overwrite anything.

After migration, open the bot and send `/status`; the new service should answer
with the same projects and conversations. Remove any old binary outside the
standard locations yourself.

## First-time setup

1. In Telegram, open the official **@BotFather**, send `/newbot`, and follow
   its prompts. Keep the resulting token private. No group access, webhook, or
   public server is needed. [Telegram's bot introduction](https://core.telegram.org/bots)

2. Run setup from the project directory that should be the default:

   ```sh
   cd ~/Projects/my-project
   cake-bot setup
   ```

   Setup prompts for the token without echoing it, verifies it with `getMe`,
   asks you to send `/start` to the bot, and records your numeric owner ID.
   Stop any other polling bridge or webhook for the same bot first; Telegram
   allows only one `getUpdates` consumer. The current directory becomes the
   first project alias. Add more with `-project alias=/absolute/path`
   (repeatable), or set a different default with `-default-project`. Aliases
   must be unique ignoring case, and each must resolve to a different directory
   after symlinks; setup rejects collisions instead of merging lanes. If `cake`
   is not on `PATH`, pass `-cake /path/to/cake`.

   Setup writes the configuration, token, environment file, and state path
   under `~/Library/Application Support/cake-bot` on macOS or
   `~/.config/cake-bot` on Linux, with the directory at `0700` and the files
   at `0600`. It then installs and starts a launchd or systemd user service.
   Pass `-service=false` to configure only the foreground binary.

   For scripted setup, supply `-token-file`, `-owner-id`, `-project`, and
   `-service=false`; setup then makes no interactive prompts.

3. Add any provider keys cake reads from the environment to the private
   `env` file next to `config.json`; see [Service environment](#service-environment).
   Then open the bot and send `/status`. This checks the service without
   invoking a model. Ordinary text starts a real cake task with your
   configured provider and quota.

## Diagnostics

Run `doctor` after an upgrade as the acceptance check for an installed bridge:

```sh
cake-bot doctor
cake-bot doctor -json
cake-bot doctor -network
```

`doctor` validates the configuration, project paths, default project, token and
environment file permissions and sizes, cake and cake-compact resolution, state
parsing and permissions, and the background service status. It exits nonzero
when a required check fails; an inactive service and unsupported service
manager are warnings so a foreground bridge still passes. A freshly configured
host needs one bridge start so `state.json` exists. State is parsed without the
bridge's exclusive lock and is never rewritten, chmodded, pruned, or migrated.

Output never includes token values, provider keys, or full environment file
contents: only paths, modes, sizes, and variable counts. `-json` prints a stable
machine-readable report. The default is offline and does not run cake or contact
Telegram; `-network` opts into a `getMe` identity check. Use `-config` or
`-token-file` to inspect another installation.

Validate or run the bridge in the foreground:

```sh
export CAKE_BOT_DIR="$HOME/Library/Application Support/cake-bot"  # Linux: ~/.config/cake-bot
cake-bot -config "$CAKE_BOT_DIR/config.json" -check
cake-bot -config "$CAKE_BOT_DIR/config.json" -token-file "$CAKE_BOT_DIR/bot-token"
```

`-check` validates configuration and resolves the cake executable (and
`cake-compact` when compaction is enabled) without contacting Telegram or
calling a model. Send `/status` to test connectivity without invoking cake.
Sending ordinary text starts a real task using your normal cake provider and
quota.

To print the resolved non-secret configuration without reading the token,
contacting Telegram, or checking executables:

```sh
cake-bot -config "$CAKE_BOT_DIR/config.json" -show-config
```

`-show-config` applies defaults and resolves project symlinks, then prints the
configuration path, project aliases and paths, default project, cake binary,
state path, lanes, routing, telegram, telemetry, and compaction settings. It does not print
`owner_id`, read the token, contact Telegram, or run cake. Use it to inspect the
deployed configuration without opening the file.

To check the bot credentials and identity without polling, sending a message,
or loading project configuration:

```sh
cake-bot -check-bot -token-file "$CAKE_BOT_DIR/bot-token"
```

`-check-bot` reads the token file in-process, calls `getMe` with a 15-second
timeout, and prints `username` plus Telegram's `has_topics_enabled` and
`allows_users_to_create_topics` fields. Check this before enabling private
project topics. The command never prints the token.

To rediscover the owner ID without starting the bridge:

```sh
cake-bot -discover-owner -token-file "$CAKE_BOT_DIR/bot-token"
```

Send `/start` in the bot's private chat. The command prints sender IDs and does
not run cake. Do not run discovery while the bridge is running. If several
people have messaged the bot, select your own ID or pass `-owner-id` to setup.

To verify the build version and embedded revision without loading
configuration, reading the token, contacting Telegram, or running cake:

```sh
cake-bot -version
command -v cake-bot && "$(command -v cake-bot)" -version
```

The release binary reports the tag in `version:` and the build revision in
`revision:`; a local build reports its module version, which may be `(devel)`.

A bot token can alternatively be supplied through `TELEGRAM_BOT_TOKEN`;
`-token-file` takes precedence and requires private file permissions. When no
`-token-file` is passed and `TELEGRAM_BOT_TOKEN` is unset, the bridge also tries
`bot-token` next to the configuration file, so `cake-bot -check-bot` works
against the installed token by default. The token is never printed and that
environment variable is removed from cake's child environment. The token file
is still a local secret: keep it out of project directories and do not instruct
cake to read it.

## Conversation controls

| Message | Behavior |
| --- | --- |
| Ordinary text | Route to a project lane and queue a task; consecutive queued tasks run as one cake turn |
| `/project` | Show the current project and, with several projects, inline buttons for switching |
| `/project cake` | Set the default project; queued work is unchanged |
| `/switch` | Alias for `/project`; `/switch cake` selects a project |
| `/to cake <task>` | Send a single task to cake and keep the current selection |
| `/new` | Start a fresh conversation in the replied-to project, or the default lane, after its pending work |
| `/new cake` | Queue a fresh conversation in the named lane after its pending work |
| `/status` | Show the current project first with its state, live elapsed time and last tool while working, next queued prompt, last turn summary, and retained failed task, then other projects; include failed/uncertain replies |
| `/queue` | Alias for `/status` |
| `/resume` | Release the replied-to project, or the default lane, if held and run its pending messages |
| `/resume cake` | Release the named lane if held |
| `/resume all` | Release every held lane |
| `/continue` | Compatibility alias for `/resume` |
| `/stop` | Stop the replied-to project, or the default lane, and clear its queue |
| `/stop cake` | Stop the named lane and clear its queue |
| `/stop all` | Ask for confirmation, then stop every lane and clear every queue |
| `/cancel` | Compatibility alias for `/stop` |
| `/resend`, `/retry` | Resend failed/uncertain replies; may duplicate a message already delivered |
| `/help` | Show commands |

At startup cake-bot registers `/project`, `/new`, `/status`, `/resume`, `/stop`, `/retry`, and `/help` in the owner's private-chat Telegram command menu. `/start` and the compatibility aliases (`/switch`, `/queue`, `/continue`, `/cancel`) still work when typed but are omitted to keep the menu short. Registration is scoped to the owner's chat, retried on every start, and best-effort: a Telegram API failure is logged and polling continues, so the commands remain available when typed.

Routing is deterministic and never asks a model. A reply to a bridge message sent for a project routes to that project. That applies to ordinary text and to project controls such as `/new`, `/resume`, and `/stop`; an explicit project argument wins over the reply. If the reply binding expired or the project is unavailable, the bridge saves your input and offers destination buttons. You can choose once or dismiss, including after a restart. Otherwise a leading configured alias such as `cake: ...` (case-insensitive) routes one message and is removed from the prompt. Everything else goes to the default project. An unknown alias stays in the prompt and uses the default. Explicit names and prefixes prefer exact spelling, then a unique case-insensitive match. Ambiguous names and invalid explicit targets open a picker. Set `routing.reply` or `routing.prefix` to `false` to disable that rule.

In a shared chat with several projects, the pinned current-project message has a **Switch project** button. `/project` or `/switch` sends an inline keyboard with one button per alias. A tap sets the durable default project, confirms it, and leaves every lane's queue and running turn untouched. The picker never invokes cake. Buttons identify the configured alias, so a stale button for a removed project is rejected. `/project cake` and `/switch cake` remain text shortcuts.

`/stop all` and `/cancel all` ask before canceling. The confirmation lists the affected active, paused, and waiting work and offers **Stop all projects** and **Keep working**. It is bound to the work shown: if an active turn, queue, or held lane changes before you tap, the old buttons are rejected and nothing is stopped. A second tap, a newer `/stop all`, or a bridge restart also expires the confirmation. Confirming cancels active work and clears every queue; completed changes are not undone. If no lane has work, `/stop all` replies that there is nothing to stop.

When more than one project is configured, every project-addressed reply starts with `project · `, including queue acknowledgements, project-control confirmations, errors, and assistant output. This keeps a late result from another lane recognizable. A single-project chat omits the label. The visible label is presentation only; routing still uses the reply index and prefix rules.

Each project has a lane with its own saved conversation. One turn runs per lane; `lanes.max_concurrent` caps total concurrent turns and defaults to `1`. Up to `lanes.max_pending_per_project` messages wait per lane, default `20`. A message over the cap gets a queue-full reply and is not queued. `/status` shows the current project first, then the other projects, with a short next-prompt preview; `/queue` is an alias. While a turn is active, Telegram shows a typing action refreshed every few seconds, and `/status` adds `working` with the elapsed time and the last observed tool name. Live progress stays in memory and stops at completion, failure, cancellation, or shutdown; it is not restored after a restart. Every non-empty assistant message cake streams is delivered as its own reply as the turn runs; the final `task_complete` text is not sent again when it matches the last delivered message.

While a lane is busy, consecutive task messages coalesce when the lane frees up. The turn receives numbered parts in arrival order plus the instruction that later messages override earlier ones on conflict. A burst is one full-context cake turn, not one turn per message. `/new` is a barrier: it waits separately and splits a burst. Each accepted source gets a thumbs-up reaction or a threaded text receipt if reactions are unavailable. The bridge edits one queue update per burst. If another project occupies the available slot, the update names it and offers **Withdraw**. **Details** shows the saved session and scheduler capacity. Set `lanes.coalesce` to `false` to run one turn per message.

An edit to a message that is still waiting replaces that queued part. An edit to a message whose turn is already active is queued as a new task. A burst's first reply is threaded to its last source message and says how many messages it handled.

A failed turn holds its lane, retains its prompt and error, and keeps pending follow-ups. Its notice and `/status` offer **Retry failed task**, **Run pending**, **Discard failed task**, and a pending-work discard. A changed lane expires the old buttons. Retrying may repeat partial file changes; the failed task runs alone before queued follow-ups. While a lane is held, new tasks and `/new` for it are refused. `/resume` releases the lane, clears the retained failure, and runs pending messages without retrying; `/stop` drops all of it instead. `/continue` and `/cancel` remain aliases for those commands. If cake rejects a resume because the saved session's project context changed, the bridge clears that lane's saved session before holding it. The next continued or new task then starts a fresh conversation instead of failing on the same stale session. After a restart, an interrupted active turn is reported and its lane is held; the active turn is never automatically rerun. Completed file changes remain. `/retry` resends only failed or uncertain Telegram replies, not cake work. Cancellation does not undo completed changes.

Only messages and callback taps from the configured numeric owner ID in that owner's private chat are accepted. Telegram bot chats pass through Telegram; consider that when sending project contents or results. Attachments, images, voice input, group chats, and approval buttons are not supported; project selection and queue controls are available through inline buttons.

## Lane and routing configuration

The optional blocks in `examples/config.json` show the defaults:

```json
"lanes": {
  "max_concurrent": 1,
  "max_pending_per_project": 20,
  "coalesce": true
},
"routing": {
  "topics": "off",
  "reply": true,
  "prefix": true
},
"telemetry": {
  "footer": true
},
"telegram": {
  "format": "html"
}
```

`max_concurrent` and `max_pending_per_project` must be at least `1`. `coalesce` groups a queued burst into one turn; `false` runs one message per turn. `routing.reply` and `routing.prefix` enable project selection by reply metadata and alias prefix independently. Omit any block or field to use the defaults shown.

Project aliases must be unique ignoring case, and each alias must resolve to a distinct directory after symlinks. Config load and setup reject collisions instead of merging lanes.

When `telemetry.footer` is true, a completed turn ends with one compact summary: elapsed time, turns, tool calls, token totals, and the resolved cake model. A turn with policy-denied tool calls also gets a warning naming the count and a bounded sample of labels. `/status` keeps the last turn summary per project even when the footer is disabled. These values are read from cake's `task_start` and `task_complete` records; the bridge never passes model, profile, or reasoning-effort overrides.

`telegram.format` defaults to `"html"`. Assistant messages render fenced code, inline code, bold, italic, links, and headings as Telegram HTML; operational replies such as status, queue notices, and errors are HTML-escaped. If Telegram rejects a message's HTML, the bridge retries that chunk once as plain text and logs the fallback. Set the format to `"plain"` to restore literal Markdown output.

### Private project topics

Enable forum topics for your bot in Telegram, check that `-check-bot` reports `has_topics_enabled: true`, then set `routing.topics` to `"auto"` and restart the bridge. The default is `"off"`. The bridge provisions one topic per project and reuses the saved binding and Cake conversation on restart. Open the command menu and tap **project** to get the directory. Each button opens the corresponding topic and shows its work state.

In a project topic, text and project controls address that project. In General with several projects, sending ordinary text opens a one-time destination picker. Output, queue notices and resends go to the selected topic. When private topics are unavailable, the shared-chat picker remains available.

At startup the bridge retries a transient `getMe` failure with bounded backoff. It caches the bot username in saved state; during a later outage, that cached identity keeps existing topic bindings routing, while new topic creation waits for a successful identity check. A definitive `has_topics_enabled=false` disables topic routing and logs the reason. A rejected bot token fails startup with a clear error. When topic routing is disabled, the shared-chat picker remains available.

If Telegram loses a topic-creation response, inspect the owner's chat for the topic before creating a replacement. Open the intended topic and send `/bind <project>` to attach it. Use the same command in a replacement for a deleted topic after the active turn finishes. Rebinding redirects queued work and retained output addressed to the old topic. Send `/resend` to deliver retained replies. The bridge saves creation intent before calling Telegram so restarting cannot create a duplicate.

## Context compaction

Long conversations eventually exceed cake's context window. With compaction
enabled, the bridge runs [cake-compact](https://github.com/travisennis/cake-compact)
after every clean turn that has a session id:

```sh
cake-compact compact -json -threshold -threshold-percent 80 -keep-tokens 20000 \
  -cake-bin /path/to/cake -- <session-id>
```

The compactor runs in the selected project directory and decides from the
session's fuller estimate whether it is over the line. Below the threshold it
returns `compacted:false` in roughly the time it takes to load and plan the
session; the bridge stays silent. Above it, the compactor appends one
checkpoint in place and **keeps the session id**. The next queued turn then
resumes the same conversation with the compacted context.

Compaction is serialized with turns. The turn's replies are queued as they
are produced, so they deliver while compaction runs, but the bridge does not
start that lane's next cake process or `/new` until the compactor settles.
Other project lanes can continue. `/status` shows the lane as `summarizing context`;
`/stop` stops the compactor and clears queued follow-ups. A successful
compaction produces one line with the estimated before/after token counts. A
no-op is silent. A failure produces a warning and leaves the conversation
unchanged; the turn itself still succeeds.

The bridge never passes summary model, profile, or reasoning-effort overrides.
The compactor uses its own defaults and cake's normal configuration. It inherits
the bridge's environment except `TELEGRAM_BOT_TOKEN` and
`CAKE_INTERACTION_CHANNEL`, runs in its own process group, and has its output and
stderr bounded. `cake-compact` applies its own 5-minute default timeout.

Configuration (disabled by default so existing setups are unchanged):

```json
"compaction": {
  "enabled": true,
  "binary": "cake-compact",
  "threshold_percent": 80,
  "keep_tokens": 20000
}
```

`binary` is resolved with `PATH` and validated by `-check` only when compaction
is enabled. Omit `keep_tokens` to let the compactor choose its default
(`20000` or one quarter of the model window). The compactor must support
`cake sessions checkpoint`; an older cake/compactor pair reports a failure that
does not affect the conversation.

If the bridge restarts during compaction, the checkpoint append is either
complete or absent; the bridge reports the interrupted active task, holds that
lane, and keeps its pending work rather than replaying the task. Already
completed file changes remain.

## Background service

`cake-bot setup` installs and starts the per-user service. On macOS it writes
`~/Library/LaunchAgents/com.travisennis.cake-bot.plist` and loads it with
launchd; on Linux it writes `$XDG_CONFIG_HOME/systemd/user/cake-bot.service`
(default `~/.config/systemd/user/cake-bot.service`) and enables it with
`systemctl --user`. The service runs the installed binary with the private
config and token paths, starts at login, and restarts after an unexpected exit.

On macOS the launchd job runs the bridge through `/usr/bin/caffeinate -s`.
While the service is loaded and the Mac is on AC power, the system does not
idle-sleep, so the bridge keeps polling Telegram; the display can still sleep.
The assertion is released when the service stops. On battery power, after an
explicit Sleep, or with the lid closed, macOS can still sleep and the bridge
will not poll until the Mac wakes. Confirm the assertion with
`pmset -g assertions | grep caffeinate`.

Manage it with:

```sh
cake-bot service status
cake-bot service restart
cake-bot service install
cake-bot service uninstall
```

`service install` repairs or reinstalls the service after moving the binary or
configuration. `service uninstall` stops and removes the service file but
leaves configuration, token, state, and logs in place. Do not also enable a
Homebrew `brew services` entry.

After upgrading the Homebrew formula, reinstall the service so the generated
service file is refreshed and the bridge restarts:

```sh
brew upgrade travisennis/tap/cake-bot
cake-bot service install
```

`service install` rewrites the launchd plist or systemd unit and restarts the
service; pass `-config` and `-token-file` if you use non-default paths.

For a source checkout, rebuild and reinstall the service:

```sh
just install
cake-bot service install
```

On macOS the service log is `service.log` in the cake-bot configuration
directory. On Linux use `journalctl --user -u cake-bot -f`; to keep the user
service running after logout, enable lingering with `loginctl enable-linger
"$USER"`.

### Service environment

launchd and systemd do not source your shell startup files. `setup` creates a
private `env` file next to `config.json` and loads it into every cake and
cake-compact process. Add one `KEY=VALUE` per line, for example:

```sh
$EDITOR "$CAKE_BOT_DIR/env"
chmod 600 "$CAKE_BOT_DIR/env"
# OPENCODE_ZEN_API_TOKEN=...
cake-bot service restart
```

The file is created with mode `0600`; `-check` rejects a looser mode and
`setup` or `service install` tightens it to `0600` with a message. Blank lines
and lines beginning with `#` are ignored. Leading and trailing whitespace is
trimmed from values, matching outer single or double quotes are removed, and
`$` is not expanded. The bridge itself does not use this file, and
`TELEGRAM_BOT_TOKEN` or `CAKE_INTERACTION_CHANNEL` placed there is removed from
cake's child environment. The bot token stays in `bot-token` (or the token
source you pass).

`cake-bot setup` prints the exact `-check` and `-check-bot` commands, and
`cake-bot -check` reports the environment file path and variable count without
printing values. When cake fails because an environment variable is missing,
the Telegram reply names the env file and asks you to restart the bridge.
`service install` verifies that the service stayed loaded; if it reports a
failure, read the service log before retrying.

The generated service uses the path of the installed executable. Run
`cake-bot service install` again after moving the binary or its configuration.

## Project-specific interaction behavior

Every new or resumed cake process receives `CAKE_INTERACTION_CHANNEL=telegram`.
A project can use a `UserPromptSubmit` hook to add concise-response and remote
workflow instructions while preserving its normal local CLI behavior.

The [project interaction guide](docs/project-interaction-context.md) includes
[copyable hook examples](examples/interaction-context/), setup and verification
steps, and lessons from the successful `book-agent` trial. Each project opts in;
the marker alone does not instruct the model or restrict tools.

## Recovery and delivery guarantees

State uses private files, atomic writes with fsync, and a process-lifetime advisory lock. A second bridge using the same state file fails immediately. Use only one listener per bot token; Telegram polling conflicts if another instance is already polling or a webhook is configured.

State files carry `schema_version: 1`. Before migrating an older file, the bridge writes a one-time `<state_path>.v<old>.bak` backup with mode `0600`; it never overwrites an existing backup. A file from a newer schema fails startup with an actionable error and is left untouched. Destination pickers expire after 24 hours and are capped at 100, oldest first. Failed or uncertain replies are capped at 200 entries or 1 MiB serialized, oldest first. The durable outbox accepts at most 1,000 replies or 4 MiB serialized; a reply that would exceed either cap is refused and logged instead of evicting pending delivery work. Pruning runs at load/startup and after delivery; queued jobs, active jobs, failed-task recovery state, and pending delivery are never pruned.

Incoming update offsets and queued tasks are persisted together before polling acknowledges them. The active task is persisted before launch, and its session ID is saved when cake reports it. State records every project lane and its pending jobs. After a restart, an interrupted active task is reported, its lane is held, and its pending follow-ups are retained for `/resume` or `/stop`; the active task is **never automatically rerun**. If no active task was interrupted, pending lane work resumes. Already completed file changes remain. A hard kill of the bridge can leave its cake process alive; inspect local processes/work before restarting work in that case. Graceful shutdown waits for process cleanup.

Replies are split into individually persisted chunks of at most 4096 UTF-16 units; interactive replies may also carry an inline keyboard on the first chunk. Assistant Markdown is rendered as Telegram HTML by default, with a plain-text fallback; set `telegram.format` to `"plain"` to disable rendering. Each assistant message is added to the durable outbox before cake continues, so a restart can still deliver messages the turn already produced. Telegram rate-limit responses get bounded `retry_after`-aware retries on sends, edits, reactions, and pins, with per-chat pacing. Polling treats a 401 as fatal, backs off a 409 conflict, honors 429 `retry_after`, and uses jittered exponential backoff for transport and 5xx failures. Other failures or a crash during a send retain the chunk as failed/uncertain; `/status` shows the count and `/retry` explicitly resends it. Exactly-once delivery cannot be guaranteed after an ambiguous network failure, so retrying may duplicate a chunk. Earlier successful chunks are not replayed. A permanently rejected chunk also stays available for explicit retry; inspect the local state/logs when necessary.

Ordinary pending lane work resumes after a restart if no task was interrupted and no lane was already held. A held lane waits for `/resume`; `/stop` drops its queue instead. Keep the private state file: deleting it loses conversation bindings, lane queues, and deduplication progress. Corrupt state fails closed. Telegram only retains unreceived updates for up to 24 hours. [Bot API](https://core.telegram.org/bots/api#getting-updates)

The adapter forwards every non-empty assistant `message` record from stream-json and does not forward reasoning or tool logs. Function-call records contribute only the tool name to live status; their arguments and outputs are never decoded, stored, logged, or sent. It uses final `task_complete` output for the turn outcome and does not repeat text that was already delivered as the last assistant message. Event size is capped at 64 MiB, so unusually large stream events (such as embedded images) stop the run with an error. Cake's execution failures are checked in its final event even when its process exits zero. No new approval mechanism is introduced: cake's existing tool and sandbox policies remain in effect.

## Verification

```sh
just ci
```

Tests use fake cake and cake-compact processes, fake runners, and local HTTP fixtures. They do not contact Telegram or run models. Tests require permission to bind a loopback port. Coverage includes authorization, reply/prefix routing, destination labels, the inline project picker, global-stop confirmation, Telegram command-menu registration and failure handling, project lanes, live typing and `/status` progress, coalescing and edited messages, queue/resume/stop behavior, restart recovery, state locking, subprocess cancellation, compaction triggering/gating/failure, response chunking, delivery failures, loading the example configuration, private environment-file parsing and propagation, setup validation, doctor acceptance reports, and service liveness checks. Setup, launchd/systemd service generation, and cake-telegram migration use temporary homes and fake command runners.

`just ci` also requires Python 3 and tests the copyable interaction hook for
new/resumed turns, instruction edits, channel/event filtering, invalid input,
and missing or empty instructions.
