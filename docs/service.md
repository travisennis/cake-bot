# Background service

`cake-bot setup` installs and starts the per-user service. On macOS it writes
`$HOME/Library/LaunchAgents/com.travisennis.cake-bot.plist` and loads it with
launchd. On Linux it writes
`${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user/cake-bot.service` and enables it
with `systemctl --user`. The service runs the installed binary with the private
configuration and token paths, starts at login, and restarts after an unexpected
exit.

Pass `-service=false` to `setup` to configure only the foreground binary. Do not
also enable a Homebrew `brew services` entry.

## Manage it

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

`service install` repairs or reinstalls the service after moving the binary or
configuration; pass `-config` and `-token-file` for non-default paths.
`service stop` unloads the installed service without removing its service
file, and `service start` loads and starts it again. `service uninstall` stops
and removes the service file but leaves configuration, token, state, and logs
in place.

After upgrading the Homebrew formula, reinstall the service so the generated
file is refreshed and the bridge restarts:

```sh
brew upgrade travisennis/tap/cake-bot
cake-bot service install
```

For a source checkout:

```sh
just install
cake-bot service install
```

## Sleep and logging

On macOS the launchd job runs the bridge through `/usr/bin/caffeinate -s`. While
the service is loaded and the Mac is on AC power, the system does not idle-sleep,
so the bridge keeps polling Telegram; the display can still sleep. The assertion
is released when the service stops. On battery power, after an explicit Sleep,
or with the lid closed, macOS can still sleep and the bridge does not poll until
the Mac wakes. Confirm the assertion with:

```sh
pmset -g assertions | grep caffeinate
```

`cake-bot logs` prints the last 100 lines; pass `-n` for a different count
and `-follow` or `-f` to stream new lines until interrupted. The tail-style
`cake-bot logs -15` is accepted as `-n 15`. On macOS it tails
the launchd `service.log` in the cake-bot configuration directory. On Linux it
tails that file when it exists and otherwise reads the systemd user journal;
to keep the user service running after logout, enable lingering with:

```sh
loginctl enable-linger "$USER"
```

## Service environment

launchd and systemd do not source your shell startup files. `setup` creates a
private `env` file next to `config.json` and loads it into every cake process.
Add one `KEY=VALUE` per line:

```sh
# macOS
$EDITOR "$HOME/Library/Application Support/cake-bot/env"
chmod 600 "$HOME/Library/Application Support/cake-bot/env"
# Linux
$EDITOR "${XDG_CONFIG_HOME:-$HOME/.config}/cake-bot/env"
chmod 600 "${XDG_CONFIG_HOME:-$HOME/.config}/cake-bot/env"
cake-bot service restart
```

The file is created with mode `0600` and must be a regular file, not a symlink.
`-check` rejects a looser mode and `setup` or `service install` tightens it to
`0600` with a message. Blank lines and lines beginning with `#` are ignored.
Leading and trailing whitespace is trimmed from values, matching outer single
or double quotes are removed, and `$` is not expanded.

The bridge itself does not use this file. `TELEGRAM_BOT_TOKEN` and
`CAKE_INTERACTION_CHANNEL` placed there are removed from cake's child
environment. The bot token stays in `bot-token` (or the token source you pass).
`cake-bot -check` reports the environment file path and variable count without
printing values. Each `cake serve` owner receives this environment when it
starts, and Cake fixes its configuration, model, hooks, and working directory
for the owner's lifetime; restart the service after changing the env file or
Cake settings. Graceful service stops retire resident owners; the next start
resumes saved sessions with fresh owners. The generated service uses the path
of the installed executable, so rerun `cake-bot service install` after moving
the binary or its configuration.

If `service install` reports that the service did not stay loaded, read the
service log before retrying. For setup and diagnostics, see
[local-setup.md](local-setup.md).
