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
- Optional: `cake-compact` if you enable [context compaction](compaction.md).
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
ID. With no `-project` flag, the current directory becomes the first project
alias, derived from its basename. Use `-project` to add projects and
`-default-project` to choose a different default:

```sh
cake-bot setup \
  -project work="$HOME/Projects/work" \
  -project notes="$HOME/Notes" \
  -default-project work
```

Aliases use letters, digits, `_`, or `-`. They must be unique ignoring case,
and each must resolve to a different directory after symlinks; setup rejects
collisions instead of merging lanes. If `cake` is not on `PATH`, pass
`-cake /path/to/cake`.

Setup writes the configuration, token, environment file, and state path under
`$HOME/Library/Application Support/cake-bot` on macOS or
`${XDG_CONFIG_HOME:-$HOME/.config}/cake-bot` on Linux. The directory is mode
`0700`; the configuration, token, and env files are `0600`. It then installs
and starts a launchd or systemd user service. Pass `-service=false` to configure
only the foreground binary.

For scripted setup, supply a readable `-token-file` (or `TELEGRAM_BOT_TOKEN`),
plus `-owner-id`, `-project`, and `-service=false`; setup then makes no
interactive prompts. Existing setups are repaired in place; `-force` rewrites
the configuration. `-keep-old-binary` retains a `cake-telegram` executable
during migration.

## Remove or move a project

Remove the alias from `projects` in `config.json` and restart the service
(`cake-bot service restart`). On the next start the bridge retires that
project's saved path, lane, session, and topic binding; any Telegram topic is
left for you to delete. Retirement is refused while the lane has an active
task, a running compaction, queued messages, or a failed task waiting for retry
or discard. Restore the alias, start the bridge, and send `/stop <alias>` in
Telegram to clear the lane before removing it again.

Changing a configured alias's path in place is refused because the saved
conversation may belong to the old directory. To move a project, remove its
alias, restart once so the bridge retires the old state, then add the alias
with the new path and restart again. The project starts a fresh conversation.

## Add provider keys

launchd and systemd do not read your shell startup files. Setup creates a
private `env` file beside `config.json` and loads it into every cake and
cake-compact process. Add one `KEY=VALUE` per line:

```sh
# macOS
$EDITOR "$HOME/Library/Application Support/cake-bot/env"
chmod 600 "$HOME/Library/Application Support/cake-bot/env"
# Linux
$EDITOR "${XDG_CONFIG_HOME:-$HOME/.config}/cake-bot/env"
chmod 600 "${XDG_CONFIG_HOME:-$HOME/.config}/cake-bot/env"
```

The file is created at mode `0600`; `-check` rejects a looser mode. Blank lines
and `#` comments are ignored. Matching outer quotes are removed and `$` is not
expanded. The bridge itself does not use this file. `TELEGRAM_BOT_TOKEN` and
`CAKE_INTERACTION_CHANNEL` are removed from cake's child environment even if
present. The bot token stays in `bot-token` or the source passed to
`-token-file`. See [service.md](service.md#service-environment) for details.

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
environment-file permissions and sizes, cake and cake-compact resolution, state
parsing and permissions, and service status. It exits nonzero when a required
check fails; an inactive service and an unsupported service manager are
warnings so a foreground bridge still passes. A freshly configured host needs
one bridge start before `state.json` exists. State is read without the bridge's
exclusive lock and is never rewritten, chmodded, pruned, or migrated.

Output contains paths, modes, sizes, and variable counts, never token values,
provider keys, or environment-file contents. `-json` prints a stable report.
The default is offline; `-network` adds a `getMe` identity check. Use `-config`
or `-token-file` to inspect another installation.

## Commands and flags

| Command or flag | Purpose |
| --- | --- |
| `cake-bot` | Run the bridge in the foreground |
| `cake-bot setup` | Configure or repair an installation and its service |
| `cake-bot doctor` | Validate an installed bridge without a model call |
| `cake-bot service <action>` | `install`, `uninstall`, `restart`, or `status` |
| `cake-bot migrate` | Upgrade a `cake-telegram` installation |
| `cake-bot version` | Print version, revision, and modified state |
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

`-check` validates configuration and resolves the cake executable (and
`cake-compact` when compaction is enabled) without contacting Telegram or
calling a model. Run it against the installed files:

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
routing, Telegram, telemetry, and compaction settings. It does not print
`owner_id`, read the token, contact Telegram, or run cake.

`-check-bot` reads the token in-process, calls `getMe` with a 15-second
timeout, and prints `username` plus Telegram's `has_topics_enabled` and
`allows_users_to_create_topics` fields. Check it before enabling private
project topics. The token is never printed.

`-discover-owner` prints sender IDs from private messages to the bot. Send
`/start`, then use your own ID with `-owner-id`. Do not run discovery while the
bridge is running.

`-version` reports the build version and embedded revision without loading
configuration, reading the token, or running cake. A release binary reports the
tag; a local build reports its module version, which may be `(devel)`.

A token can alternatively come from `TELEGRAM_BOT_TOKEN`; `-token-file` takes
precedence and requires private file permissions. When neither is set, the
bridge tries `bot-token` next to the configuration, so `cake-bot -check-bot`
works against the installed token by default. The token is never printed, and
that environment variable is removed from cake's child environment. Keep the
token file out of project directories and do not ask cake to read it.

## Troubleshooting

- `cake executable not found`: install cake or rerun setup with `-cake`.
- `cake-compact executable not found`: install cake-compact or disable
  compaction.
- Setup cannot find the owner: send `/start` in the private chat, or pass
  `-owner-id`; multiple senders require choosing your own ID.
- The bridge does not answer `/status`: check `cake-bot service status`, then
  run `cake-bot logs` (or `cake-bot logs -f`) for the service log. On macOS,
  `pmset -g assertions | grep caffeinate` confirms the sleep assertion.
- Configuration moved: rerun `cake-bot service install` so the generated
  service file points at the new paths.
- A token file or environment file with loose permissions is rejected at
  startup. `setup` and `service install` can tighten the `env` file; `doctor`
  reports a loose state file. Fix either with `chmod 600` and restart.
