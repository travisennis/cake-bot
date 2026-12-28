# cake-bot

A personal Telegram front end for the [cake CLI](https://github.com/travisennis/cake). Send a task from your phone, let cake work in a configured directory on your computer, and continue the conversation by replying.

The bridge keeps one long-lived `cake serve` owner per project lane (falling back to one-shot `cake` runs for builds without `serve`), resumes the saved session for follow-ups, and coalesces a queued burst into one turn. Idle owners retire after 10 minutes or when the resident bound is reached. Cake keeps its configured model, tools, sandbox, project instructions, and skills; the bridge never overrides model, profile, or reasoning settings.

**Who this is for:** one owner in a private Telegram chat.
Documents and photos are supported as prompt inputs. Groups, voice/audio/video,
stickers, and approval buttons are not supported. Your computer must be awake
and online to work.

> **Before setup:** stop any other polling bridge or webhook for the same bot. Telegram allows one `getUpdates` consumer.

## Build and run

Requires macOS or Linux, a configured `cake` executable, and a Telegram bot token. Context compaction is Cake's in-run responsibility; native compaction requires Cake 0.2.0 or newer. Go 1.25+ is needed only to build from source.

Homebrew:

```sh
brew tap travisennis/tap
brew install travisennis/tap/cake-bot
```

Use the full formula name; `cake` alone is a different Homebrew package. Direct install into `${BIN_DIR:-$HOME/.local/bin}`:

```sh
curl -fsSL https://raw.githubusercontent.com/travisennis/homebrew-tap/master/install.sh |
  sh -s -- cake-bot
```

From source:

```sh
just hooks
just build
```

The executable is `bin/cake-bot`; `just install` builds it into `~/bin`. Tests use fake cake processes and local HTTP fixtures; they do not contact Telegram or run models. `just ci` runs formatting, Python hook tests, race tests, vet, build, and the version check.

| Command | Purpose |
| --- | --- |
| `cake-bot` | Run the bridge in the foreground |
| `cake-bot setup` | Configure or repair the installation and service |
| `cake-bot doctor` | Validate an installed bridge without a model call |
| `cake-bot service <action>` | `install`, `uninstall`, `start`, `stop`, `restart`, or `status` |
| `cake-bot project <action>` | `add`, `remove`, or `list` configured projects |
| `cake-bot logs` | Tail the installed service log (`-n` lines, `-f` to follow, `-config` for another installation) |
| `cake-bot migrate` | Upgrade a `cake-telegram` installation |
| `cake-bot version` | Print the build version |
| `cake-bot help` | Print the command list |

## First run

1. Open the official **@BotFather** in Telegram, send `/newbot`, and keep the token private. No group access, webhook, or public server is needed.
2. Run setup from the directory that should be the default project:

   ```sh
   cd "$HOME/Projects/my-project"
   cake-bot setup
   ```

   Setup verifies the token, waits for `/start` in the bot's private chat, records your owner ID, and installs a launchd or systemd user service. Add projects with `-project alias=/absolute/path`, choose a default with `-default-project`, and pass `-service=false` for a foreground-only install. A fresh setup with two or more projects enables private project topics automatically when Telegram reports `has_topics_enabled`; otherwise `routing.topics` stays `"off"`.

   After setup, add or remove projects without editing `config.json`. If you later add a second project to an existing setup, enable topics by setting `routing.topics` to `"auto"` in `config.json` and restarting the bridge.

   ```sh
   cake-bot project add [directory] -alias name -default
   cake-bot project add [directory] -hook
   cake-bot project remove <alias> -default <remaining>
   cake-bot project list
   ```

   `-hook` installs the opt-in Telegram interaction hook and trusts the new snapshot; review and tune `.cake/hooks/telegram.md` afterward. If the project already has an untrusted or changed `.cake` snapshot, inspect `cake trust --status` and rerun with `-trust`. See [project interaction](docs/project-interaction-context.md).
3. Add provider keys cake reads from the environment to the private `env` file beside `config.json`; launchd and systemd do not read shell startup files.
4. Send `/status` to check the service without invoking a model. Ordinary text starts a real cake task using your configured provider and quota.

Detailed setup, paths, diagnostics, and troubleshooting are in [docs/local-setup.md](docs/local-setup.md).

## Conversation controls

| Message | Behavior |
| --- | --- |
| Ordinary text | In a project topic, queue there; in General or shared chat, use the chosen/default project. Consecutive queued tasks run as one cake turn |
| Document or photo | Save the file privately and queue its caption (or an attachment note) with the same routing |
| `/project` | Show projects: in topic mode open a project topic; in shared chat switch the default |
| `/new` | Start a fresh conversation in a project topic after its pending work |
| `/status`, `/queue` | In a project topic show only that lane; in General or shared chat show all lanes and delivery failures |
| `/stop` | Stop the project and clear its queue and retained failure |
| `/stop all` | Confirm, then stop every lane and clear every queue |
| `/cancel` | Compatibility alias for `/stop` |
| `/resend` | Resend failed or uncertain Telegram replies; may duplicate a delivered message |
| `/mcp reconnect <server>` | Explicitly reconnect one unavailable MCP server in the current project lane |
| `/help` | Show commands |

At startup the bridge registers `/project`, `/new`, `/status`, `/stop`, and `/help` in the owner's private-chat menu; `/start` and other typed aliases still work. `/mcp reconnect <server>` is typed only and is never added to the menu. Routing is deterministic and never asks a model. In a project topic, that project always wins: prefixes, replies, and explicit project arguments cannot redirect work out of it, and `/new`, `/status`, `/stop`, and `/mcp reconnect` are self-scoped. General is the lobby: `/project` opens project topics with lane state, `/status` is a flat all-project overview, ordinary text or attachments open a one-time destination picker, and `/stop all` remains available without changing a default project. Shared chat keeps reply, prefix, and default-project routing. A failed turn does not pause the project: the next message or queued follow-up continues the saved conversation, and the failure notice offers a single **Try again** button that re-enqueues the failed prompt in chat order. See [docs/conversation.md](docs/conversation.md) for routing, pickers, queue coalescing, topic repair, and failure handling.

## Attachments

Send one document or photo, with an optional caption, and the bridge downloads
it before queueing the task. Files are stored beside `state_path` under
`attachments/` with mode `0600`, and the prompt starts with
`[telegram attachment: /absolute/path]` followed by the caption. Documents stay
as file references. When the lane's Cake owner advertises `image_attachments`,
a saved photo is also sent as a native image path. Otherwise the photo stays a
file reference with a short visible notice; if Cake rejects an inline photo
before acceptance, the bridge retries without images and sends a similar notice.
Cake receives read-only access to that directory. The limit is 10 MB; voice,
audio, video, stickers, and other media are rejected with a reply. Unreferenced
files older than seven days are removed at startup; queued, active, retained
failed-task, and pending destination choices keep their files.

## Lanes and routing

| Setting | Default | Behavior |
| --- | --- | --- |
| `lanes.max_concurrent` | `1` | Total concurrent cake turns |
| `lanes.max_pending_per_project` | `20` | Messages that may wait per lane |
| `lanes.max_resident_owners` | `4` | Resident serve owners; at least `max_concurrent`; idle owners expire after 10 minutes |
| `lanes.coalesce` | `true` | Run a queued burst as one full-context turn |
| `routing.reply` | `true` | Route a reply to the project of the message it answers |
| `routing.prefix` | `true` | Let a leading alias route one message |
| `routing.topics` | `"off"` | `"auto"` enables private project topics; fresh multi-project setup selects it when Telegram supports topics |
| `telemetry.footer` | `true` | Append elapsed time, turns, tools, tokens, and model after a turn |
| `telegram.format` | `"html"` | Render Markdown as Telegram HTML; `"plain"` disables rendering |

Project aliases use letters, digits, `_`, or `-`; they must be unique ignoring case, may not be `all` or start with `-`, and each must resolve to a distinct directory after symlinks. Configuration load and setup reject collisions instead of merging lanes. With several projects in shared chat, project-addressed replies start with `project · `; replies inside a project's own topic omit it. The defaults are in [examples/config.json](examples/config.json).

## Context compaction

Compaction is Cake's in-run responsibility. cake-bot never runs `cake-compact`, has no compaction settings, and never reads or writes Cake session files. Enable native compaction in Cake's settings (`[compaction] enabled = true`); it is off by default in Cake 0.2.0, the minimum Cake release with the native compaction lifecycle events. Adaptive scheduling needs a newer Cake build; opt out explicitly with `[compaction] enabled = false` in Cake's settings.

Compaction runs inside the cake task: `/status` shows `compacting context` progress, and after a turn the bridge adds a short plain notice for committed or failed checkpoints without ever forwarding the generated summary. `/stop` interrupts the task and waits for Cake to close it; a no-op or failure never fails the turn. An older `config.json` with a top-level `"compaction"` object still loads: the bridge ignores the object with a warning on stderr and continues to use Cake's settings. See [docs/compaction.md](docs/compaction.md).

## Background service

`cake-bot setup` installs a per-user launchd or systemd service, starts it at login, and restarts it after an unexpected exit. Manage it with:

```sh
cake-bot service status
cake-bot service restart
cake-bot service start
cake-bot service stop
cake-bot service install
cake-bot service uninstall
cake-bot logs
cake-bot logs -f
```

To upgrade a running install, replace the binary (`brew upgrade travisennis/tap/cake-bot`, rerun the install script, or `git pull && just install`), then run `cake-bot service install` to rewrite the service file and restart the bridge on the new build. Configuration, token, env, and state are kept; do not rerun `setup`. See [docs/service.md](docs/service.md#upgrade).

On macOS the service runs through `caffeinate -s`, which prevents idle system sleep on AC power; on battery or with the lid closed the Mac can still sleep. Provider keys go in the private `env` file, not a shell profile. See [docs/service.md](docs/service.md).

## Recovery and delivery

State is private, written atomically, and locked to one bridge process; use one poller per bot token. After a restart, an interrupted active task is reported once and retained as a failure with an explicit **Try again** button, never rerun automatically; the lane stays usable and queued work continues. Replies are persisted before delivery, so a restart can still send them; an ambiguous network failure can duplicate a chunk on `/resend`. Full state, outbox, and event guarantees are in [docs/recovery.md](docs/recovery.md).

## Project-specific behavior

Every cake child receives `CAKE_INTERACTION_CHANNEL=telegram`. A project can opt into a `UserPromptSubmit` hook that adds remote-workflow instructions when the channel is Telegram. The hook needs Python and a trusted `.cake` snapshot; it emits nothing for a valid local run, but `fail_closed` blocks the turn if the hook fails. See the [project interaction guide](docs/project-interaction-context.md).

## Docs

| Document | Contents |
| --- | --- |
| [First-time setup](docs/local-setup.md) | Bot creation, setup flags, paths, diagnostics, troubleshooting |
| [Conversations](docs/conversation.md) | Lanes, routing, private topics, queue behavior, failures, MCP notices |
| [Compaction](docs/compaction.md) | Cake-native compaction, stream behavior, migration from wrapper settings |
| [Background service](docs/service.md) | launchd/systemd, sleep, logs, service environment |
| [Recovery](docs/recovery.md) | State schema, outbox, restart behavior, delivery guarantees |
| [Migration](docs/migration-cake-telegram.md) | Upgrading a `cake-telegram` installation |
| [Project interaction](docs/project-interaction-context.md) | Opt-in Telegram context hook and examples |

## License

MIT. See [LICENSE](LICENSE).
