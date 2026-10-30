# cake-telegram

A personal Telegram front end for the [cake CLI](https://github.com/travisennis/cake). Send a task from your phone, let cake work in a configured directory on your computer, and continue the conversation by replying.

The bridge runs one cake process per message. Follow-ups use `--resume` with the saved session UUID. After a clean turn it can run one `cake-compact` process to compact the conversation in place before the next message starts. Cake keeps its configured model, tools, sandbox, project instructions, and skills. The bridge does not override model, profile, or reasoning settings.

Requires macOS or Linux, Go 1.25+ to build, an installed/configured cake executable, and a Telegram bot token. Context compaction additionally requires `cake-compact`. There are no third-party Go dependencies. Your computer must be awake and online to work.

## Build

```sh
just hooks
just build
# Or: go build -o bin/cake-telegram ./cmd/cake-telegram
```

The executable is `bin/cake-telegram`. `just install` builds it into `~/bin`.
Run `just hooks` once per clone to install the `commit-msg` hook that requires
Conventional Commits.

## First-time setup on Trav's Mac

1. In Telegram, open the official **@BotFather**, send `/newbot`, and follow its prompts. Keep the resulting token private. No group access, webhook, or public server is needed. [Telegram's bot introduction](https://core.telegram.org/bots)
2. Store the token locally, outside the checkout. These commands prompt for it without displaying it or putting it in shell history (run in zsh):

   ```sh
   mkdir -p "$HOME/Library/Application Support/cake-telegram"
   chmod 700 "$HOME/Library/Application Support/cake-telegram"
   read -rs 'bot_token?Bot token: '; echo
   (umask 077; printf '%s' "$bot_token" > "$HOME/Library/Application Support/cake-telegram/bot-token")
   unset bot_token
   ```

3. Discover your numeric Telegram user ID:

   ```sh
   ./bin/cake-telegram -discover-owner \
     -token-file "$HOME/Library/Application Support/cake-telegram/bot-token"
   ```

   Open your new bot and send **`/start`** in its private chat. The command prints sender IDs; use your own. This command does not run cake. It leaves the matching update pending, so use `/start`, not a task or a test sentence. Do not run discovery while the bridge is running. If other people have messaged the bot, ensure you select your own ID.

4. Copy and edit the configuration:

   ```sh
   cp examples/config.json "$HOME/Library/Application Support/cake-telegram/config.json"
   chmod 600 "$HOME/Library/Application Support/cake-telegram/config.json"
   ```

   Replace `owner_id` with your ID. The example already selects `/Users/travisennis/Projects/cake/cake` and `/Users/travisennis/bin/cake`. Add other project aliases as desired. Project paths must be absolute existing directories. The saved state is tied to the owner and project paths; changing an existing binding requires a separate `state_path` to avoid mixing conversations.

5. Validate, then run in the foreground:

   ```sh
   ./bin/cake-telegram -config "$HOME/Library/Application Support/cake-telegram/config.json" -check
   ./bin/cake-telegram \
     -config "$HOME/Library/Application Support/cake-telegram/config.json" \
     -token-file "$HOME/Library/Application Support/cake-telegram/bot-token"
   ```

   `-check` validates configuration and resolves the cake executable (and `cake-compact` when compaction is enabled) without contacting Telegram or calling a model. Send `/status` to test connectivity without invoking cake. Sending ordinary text starts a real task using your normal cake provider and quota.

   To check the bot's topic capability without polling, sending a message, or loading project configuration:

   ```sh
   ./bin/cake-telegram -check-bot \
     -token-file "$HOME/Library/Application Support/cake-telegram/bot-token"
   ```

   `-check-bot` reads the token file in-process, calls `getMe` with a 15-second timeout, and prints only `username`, `has_topics_enabled`, and `allows_users_to_create_topics`. It never prints the token.

The token can alternatively be supplied through `TELEGRAM_BOT_TOKEN`; `-token-file` takes precedence and requires private file permissions. The token is never printed and that environment variable is removed from cake's child environment. The token file is still a local secret: keep it out of project directories and do not instruct cake to read it.

## Conversation controls

| Message | Behavior |
| --- | --- |
| Ordinary text | Queue a task in the selected project; continue that project's saved conversation |
| `/project` | Show selected project and available aliases |
| `/project cake` | Select a project and its saved conversation |
| `/new` | Start a fresh conversation in the selected project |
| `/status` | Show active or compacting work, queue length, and failed/uncertain replies |
| `/cancel` | Stop active work or compaction and clear queued follow-ups |
| `/retry` | Resend failed/uncertain replies; may duplicate a message already delivered |
| `/help` | Show commands |

Project switching and `/new` require idle work. One task runs at a time across all projects; up to 20 follow-ups can wait. Sending a message during a task queues it rather than steering the current turn. Failed or cancelled tasks clear queued follow-ups so instructions that assumed success are not executed. Cancellation does not undo completed changes. Attachments, images, voice input, group chats, and approval buttons are not supported.

Only messages from the configured numeric owner ID in that owner's private chat are accepted. Telegram bot chats pass through Telegram; consider that when sending project contents or results.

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
checkpoint in place and **keeps the session id**. The next queued message then
resumes the same conversation with the compacted context.

Compaction is serialized with turns. The turn's reply is queued first, so it
delivers while compaction runs, but the bridge does not start the next cake
process, accept a project switch, or start `/new` until the compactor settles.
`/status` shows `Compacting context in <project>`; `/cancel` stops the compactor
and clears queued follow-ups. A successful compaction produces one line with
the estimated before/after token counts. A no-op is silent. A failure produces
a warning and leaves the conversation unchanged; the turn itself still
succeeds.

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
complete or absent; the bridge reports the interrupted active task rather than
replaying it, and already completed file changes remain.

## Run in the background on macOS

After the foreground `/status` test succeeds:

```sh
just install
mkdir -p "$HOME/Library/LaunchAgents"
cp examples/com.travisennis.cake-telegram.plist "$HOME/Library/LaunchAgents/"
plutil -lint "$HOME/Library/LaunchAgents/com.travisennis.cake-telegram.plist"
launchctl bootstrap "gui/$(id -u)" "$HOME/Library/LaunchAgents/com.travisennis.cake-telegram.plist"
```

Stop the foreground instance first. The example plist uses Trav's paths and starts at login, restarting the bridge after an unexpected exit. It reads the token from the private file; the plist contains no token. It sets PATH for common Homebrew, Cargo, and `~/bin` tools. Add any environment variables cake needs to the service environment, or use cake's normal stored credentials. launchd does not source your shell startup files. Logs go to the dedicated Application Support directory.

Stop/unload:

```sh
launchctl bootout "gui/$(id -u)" "$HOME/Library/LaunchAgents/com.travisennis.cake-telegram.plist"
```

Restart after a binary/configuration update:

```sh
launchctl kickstart -k "gui/$(id -u)/com.travisennis.cake-telegram"
```

For Linux, use the same executable with a user systemd service and absolute config/token paths. The default configuration directory comes from Go's `os.UserConfigDir` (`$XDG_CONFIG_HOME` or `~/.config` on Linux); explicit paths work on both systems.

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

Incoming update offsets and queued tasks are persisted together before polling acknowledges them. The active task is persisted before launch, and its session ID is saved when cake reports it. After a restart, an interrupted active task is reported and its queued follow-ups are cleared; it is **never automatically rerun**. Already completed file changes remain. A hard kill of the bridge can leave its cake process alive; inspect local processes/work before restarting work in that case. Graceful shutdown waits for process cleanup.

Replies are plain text, split into individually persisted chunks of at most 4096 UTF-16 units. Telegram rate-limit responses get bounded retries. Other failures or a crash during a send retain the chunk as failed/uncertain; `/status` shows the count and `/retry` explicitly resends it. Exactly-once delivery cannot be guaranteed after an ambiguous network failure, so retrying may duplicate a chunk. Earlier successful chunks are not replayed. A permanently rejected chunk also stays available for explicit retry; inspect the local state/logs when necessary.

Ordinary pending work can resume after restart if no task was interrupted. Keep the private state file: deleting it loses conversation bindings and deduplication progress. Corrupt state fails closed. Telegram only retains unreceived updates for up to 24 hours. [Bot API](https://core.telegram.org/bots/api#getting-updates)

The adapter reads final `task_complete` output and does not forward reasoning or tool logs. Event size is capped at 4 MiB, so unusually large stream events (such as embedded images) stop the run with an error. Cake's execution failures are checked in its final event even when its process exits zero. No new approval mechanism is introduced: cake's existing tool and sandbox policies remain in effect.

## Verification

```sh
just check
```

Tests use fake cake and cake-compact processes, fake runners, and local HTTP fixtures. They do not contact Telegram or run models. Tests require permission to bind a loopback port. Coverage includes authorization, session continuation, queue/cancel behavior, restart recovery, state locking, subprocess cancellation, compaction triggering/gating/failure, response chunking, and delivery failures.

`just check` also requires Python 3 and tests the copyable interaction hook for
new/resumed turns, instruction edits, channel/event filtering, invalid input,
and missing or empty instructions.
