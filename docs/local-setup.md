# First-time setup

This guide configures one Telegram bot for one owner and one or more project
directories. For build prerequisites, see the [README](../README.md). For
service management, see [service.md](service.md); for an older installation,
see [migration-cake-telegram.md](migration-cake-telegram.md).

## Prerequisites

- macOS or Linux.
- A configured `cake` executable on `PATH`, or its absolute path for `-cake`.
  Cake keeps its normal model, tools, sandbox, project instructions, and skills;
  cake-bot does not override any of them.
- A Telegram bot token from [@BotFather](https://core.telegram.org/bots).
- Optional: Cake 0.2.0 or newer for [native context compaction](compaction.md)
  lifecycle events. Cake 0.4.0 enables adaptive compaction by default for
  supported persisted sessions; set `[compaction] enabled = false` to opt out.
- Go only when building from source.

Your computer must be awake and online to work. The installed macOS service
prevents idle system sleep on AC power while it runs.

## Create the bot

In Telegram, open the official **@BotFather**, send `/newbot`, and follow the
prompts. Keep the token private. No group access, webhook, or public server is
needed.

Stop any other polling bridge or webhook for the same bot before setup. Telegram
allows only one `getUpdates` consumer, so a second poller conflicts with the
bridge.

## Run setup

Run setup from the directory that should be the default project:

```sh
cd "$HOME/Projects/my-project"
cake-bot setup
```

Setup prompts for the token without echoing it, verifies it with `getMe`, asks
you to send `/start` in the bot's private chat, and records your numeric owner
ID. When setup configures two or more projects and `getMe` reports
`has_topics_enabled: true`, it writes `routing.topics: "auto"`; single-project
setup and bots without topic support keep `"off"`. Setup does not create
topics; the bridge creates or reuses one private topic per project at startup.
Existing configurations are preserved, and only `-force` recomputes this
default. To enable topics for an existing multi-project setup, set
`routing.topics` to `"auto"` and restart the bridge. With no `-project` flag,
the current directory becomes the first project alias, derived from its
basename. Use `-project` to add projects and `-default-project` to choose a
different default:

```sh
cake-bot setup \
  -project work="$HOME/Projects/work" \
  -project notes="$HOME/Notes" \
  -default-project work
```

Aliases use letters, digits, `_`, or `-`. They must be unique ignoring case,
may not be `all` or start with `-`, and each must resolve to a different
directory after symlinks; setup rejects collisions instead of merging lanes.
If `cake` is not on `PATH`, pass `-cake /path/to/cake`.

Setup writes the configuration, token, environment file, and state path under
`$HOME/Library/Application Support/cake-bot` on macOS or
`${XDG_CONFIG_HOME:-$HOME/.config}/cake-bot` on Linux. The directory is mode
`0700`; the configuration, token, and env files are `0600`. Pass `-config` to
place the configuration and its companion files beside another path instead;
setup then leaves the default directory and any legacy `cake-telegram` data
alone. It then installs and starts a launchd or systemd user service. Pass
`-service=false` to configure only the foreground binary.

For scripted setup, supply a readable `-token-file` (or `TELEGRAM_BOT_TOKEN`),
plus `-owner-id`, `-project`, and `-service=false`; setup then makes no
interactive prompts. Existing setups are repaired in place; `-force` rewrites
the configuration. Repairing an existing setup validates the token even with
`-service=false`; if the token file is missing and `TELEGRAM_BOT_TOKEN` is set,
setup writes it to the token path with mode `0600`. `-keep-old-binary` retains a
`cake-telegram` executable during migration.

## Add, remove, or move a project

After setup, manage projects without editing `config.json`:

```sh
cake-bot project add "$HOME/Projects/work" -alias work
cake-bot project add "$HOME/Notes" -alias notes -default
cake-bot project list
cake-bot project remove notes -default cake
```

`project add` defaults to the current directory when no path is given and
derives the alias from the directory basename. `-alias` overrides it;
`-default` changes the configuration default, which selects the initial project
for new shared-chat state (the running bridge keeps its live default until
`/project` changes it in shared chat), and
`-dry-run` prints the planned change without writing. The command is
idempotent, rejects case-only alias collisions, duplicate resolved directories,
the reserved alias `all`, and aliases starting with `-`, backs up the previous
configuration to `config.json.bak`, and asks for a bridge restart so the new
alias is visible. With `-hook`, it checks for `python3`, installs and merges the
Telegram interaction hook, then runs `cake trust`; an untrusted, changed, or
invalid project snapshot requires `-trust` after review. An existing
registration in `.cake/hooks.local.json` is respected instead of adding a
duplicate. Hook and configuration writes are rolled back together if the hook
installation or trust fails.

`project list` prints the configured aliases and paths with `*` on the
configuration default; `-json` emits a stable array for scripts.

`project remove` refuses to remove the last project and refuses a lane with an
active task or queued messages. It checks that state before stopping a running
service, so the refusal does not interrupt the current turn; `-dry-run` reports
the same blocker without changing anything. A retained failed-task record is
display/action state only and does not block removal. Clear a busy lane with
`/stop` in its project topic or `/stop <alias>` in shared chat first. The
command then stops the service, retires the
project's saved path, lane, session, topic binding, receipts, queued replies,
and default selection, and restarts a service that was running. It backs up the
configuration to `config.json.bak` and the pre-removal state to
`state.json.remove.bak`; a
refused removal does not leave the state backup behind. It leaves the Telegram
topic, project files, `.cake` hook trust, and cake session transcripts
untouched; delete the topic in Telegram if desired. When only one project
remains in shared-chat mode, startup edits the old project-picker message to
remove its buttons.

To move a project, remove its alias, then add the same or a new alias at the
new path. The old saved conversation is retired and the project starts fresh.
Changing a configured alias's path in place is still refused because the saved
conversation may belong to the old directory. Manual config edits are also
supported: remove the alias and restart, and startup will retire idle state;
use the command when the service is running or the lane may be busy.

## Add provider keys

launchd and systemd do not read your shell startup files. Setup creates a
private `env` file beside `config.json` and loads it into every cake process.
Add one `KEY=VALUE` per line:

```sh
# macOS
$EDITOR "$HOME/Library/Application Support/cake-bot/env"
chmod 600 "$HOME/Library/Application Support/cake-bot/env"
# Linux
$EDITOR "${XDG_CONFIG_HOME:-$HOME/.config}/cake-bot/env"
chmod 600 "${XDG_CONFIG_HOME:-$HOME/.config}/cake-bot/env"
```

The file is created at mode `0600`; it must be a regular file, not a symlink,
and `-check` rejects a looser mode. Blank lines and `#` comments are ignored.
Matching outer quotes are removed and `$` is not expanded. The bridge itself
does not use this file. `TELEGRAM_BOT_TOKEN` and `CAKE_INTERACTION_CHANNEL` are
removed from cake's child environment even if present. The bot token stays in
`bot-token` or the source passed to `-token-file`. See
[service.md](service.md#service-environment) for details.

## Verify

Open the bot and send `/status`. This checks the service and configuration
without invoking a model. Ordinary text starts a real cake task using your
configured provider and quota.

Run the offline acceptance check after setup or an upgrade:

```sh
cake-bot doctor
cake-bot doctor -json
cake-bot doctor -network
```

`doctor` validates the configuration, project paths and default, token and
environment-file permissions and sizes, cake resolution, state parsing and
permissions, and service status. A legacy top-level `compaction` object is a
warning, not an error. It compares saved project state
with the configuration: an idle removed project is a retirement warning, while
unfinished work or a moved path is an error that startup would also refuse. A
saved `owner_id` that differs from the configured owner is also an error
because startup refuses it; use a separate `state_path` or restore `owner_id`. For
projects with a `.cake` directory it runs `cake trust --status` and reports
untrusted, changed, or invalid snapshots; when the Telegram interaction hook is
installed it checks the hook files, registration, versions in `hooks.json` and
`hooks.local.json`, and `python3` resolution. The `python3` check uses the
invoking shell's PATH, not necessarily the service PATH. These trust checks are
local subprocesses and do not contact Telegram or invoke a model. It exits
nonzero when a required check fails; an inactive service, an unregistered
optional hook, and an unsupported service manager are warnings so a foreground
bridge still passes. A freshly configured host needs one bridge start before
`state.json` exists. State is read without the bridge's exclusive lock and is
never rewritten, chmodded, pruned, or migrated.

Output contains paths, modes, sizes, and variable counts, never token values,
provider keys, or environment-file contents. `-json` prints a stable report.
The default is offline and static. `-network` adds a `getMe` identity check.
`-run-hooks` executes installed project hooks with a sample
`UserPromptSubmit` event and verifies the JSON context; it runs project code,
so it is opt-in. Use `-config` or `-token-file` to inspect another installation.

## Commands and flags

| Command or flag | Purpose |
| --- | --- |
| `cake-bot` | Run the bridge in the foreground |
| `cake-bot setup` | Configure or repair an installation and its service |
| `cake-bot doctor` | Validate an installed bridge without a model call |
| `cake-bot doctor -run-hooks` | Also execute installed project hooks with a sample event |
| `cake-bot service <action>` | `install`, `uninstall`, `start`, `stop`, `restart`, or `status` |
| `cake-bot project <action>` | `add`, `remove`, or `list` configured projects |
| `cake-bot project add -hook` | Install/merge and trust the Telegram interaction hook |
| `cake-bot project add -default` | Make the added project the configuration default |
| `cake-bot project remove -default <alias>` | Choose the new default when removing the current one |
| `cake-bot project list -json` | Print a stable project array for scripts |
| `cake-bot logs` | Tail the installed service log (`-n` lines, `-f` to follow, `-config` for another installation) |
| `cake-bot migrate` | Upgrade a `cake-telegram` installation |
| `cake-bot version` | Print version, revision, and modified state |
| `cake-bot help` | Print the command list |
| `cake-bot doctor -json` | Print the doctor report as stable JSON |
| `cake-bot doctor -network` | Add a Telegram `getMe` identity check |
| `-project alias=/path` | Add a project; repeatable; defaults to the current directory |
| `-default-project` | Choose the initial project alias |
| `-cake` | Cake executable name or path |
| `-owner-id` | Numeric Telegram user ID; skips `/start` discovery |
| `-service=false` | Configure only; do not install a background service |
| `-force` | Rewrite an existing configuration |
| `-keep-old-binary` | Keep an old `cake-telegram` executable during migration |
| `-check` | Validate config, env file, and executables; no network or model |
| `-check-bot` | Print `getMe` identity and topic capability; no polling |
| `-show-config` | Print resolved non-secret configuration |
| `-discover-owner` | Print sender IDs from private messages; no cake run |
| `-token-file` | Read the bot token from a private file |
| `-config` | Use a non-default configuration path |

`-check` validates configuration and resolves the cake executable without
contacting Telegram, reading the token file, or calling a model. Run
`cake-bot doctor` for token, environment, state, and service readiness. A
legacy `compaction` block is ignored with a warning. Run it against the
installed files:

```sh
# macOS
CAKE_BOT_DIR="$HOME/Library/Application Support/cake-bot"
# Linux
# CAKE_BOT_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/cake-bot"
cake-bot -config "$CAKE_BOT_DIR/config.json" -check
```

To run the foreground bridge with the installed files:

```sh
cake-bot -config "$CAKE_BOT_DIR/config.json" \
  -token-file "$CAKE_BOT_DIR/bot-token"
```

`-show-config` applies defaults and resolves project symlinks, then prints the
configuration path, projects and default, cake binary, state path, lanes,
routing, Telegram, and telemetry settings. It does not print `owner_id`, read
the token, contact Telegram, or run cake. A legacy `compaction` block is ignored
with a warning.

`-check-bot` reads the token in-process, calls `getMe` with a 15-second
timeout, and prints `username` plus Telegram's `has_topics_enabled` and
`allows_users_to_create_topics` fields. Setup uses these fields when selecting
the initial topic setting; check it before enabling topics in an existing
configuration. The token is never printed.

`-discover-owner` prints sender IDs from private messages to the bot. Send
`/start`, then use your own ID with `-owner-id`. Do not run discovery while the
bridge is running.

`-version` reports the build version and embedded revision without loading
configuration, reading the token, or running cake. A release binary reports the
tag; a local build reports its module version, which may be `(devel)`.

A token can alternatively come from `TELEGRAM_BOT_TOKEN`; `-token-file` takes
precedence and requires a private regular file (not a symlink) with mode `0600`
or stricter and at most 4096 bytes. When neither is set, the bridge tries
`bot-token` next to the configuration, so `cake-bot -check-bot` works against
the installed token by default. The token is never printed, and that environment
variable is removed from cake's child environment. Keep the token file out of
project directories and do not ask cake to read it.

## Troubleshooting

- `cake executable not found`: install cake or rerun setup with `-cake`.
- `warning: ignoring "compaction" settings`: remove the old top-level
  `compaction` block from `config.json`; configure compaction in Cake's settings
  instead.
- Setup cannot find the owner: send `/start` in the private chat, or pass
  `-owner-id`; multiple senders require choosing your own ID.
- The bridge does not answer `/status`: check `cake-bot service status`, then
  run `cake-bot logs` (or `cake-bot logs -f`) for the service log. On macOS,
  `pmset -g assertions | grep caffeinate` confirms the sleep assertion.
- Configuration moved: rerun `cake-bot service install` so the generated
  service file points at the new paths.
- A token file that is a symlink, a non-regular file, empty, larger than 4096
  bytes, or has loose permissions is rejected. A loose `env` file is also
  rejected at startup. `setup` and `service install` can tighten the `env`
  file; `doctor` reports a loose state file. Fix the token or env file with
  `chmod 600` (replace a symlinked token file with a regular file) and restart.
