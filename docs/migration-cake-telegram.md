# Upgrade from cake-telegram

Normal upgrades do not need the standalone migration command. Run
`cake-bot setup` and skip `cake-bot migrate`.

Setup detects a `cake-telegram` data directory and migrates it before writing
or installing anything else. It then reuses the migrated configuration and
installs the renamed service without asking for the token again.

Use the standalone migration only when you want to preview the move or separate
the data move from service installation:

```sh
cake-bot migrate -dry-run   # show the planned move
cake-bot migrate            # stop the old service, move data, remove old binary
cake-bot setup              # install the renamed service
```

Migration unloads the old `com.travisennis.cake-telegram` LaunchAgent or the
`cake-telegram.service` user unit, moves the data directory to `cake-bot`,
rewrites an explicit legacy `state_path`, and preserves the token, projects,
saved sessions, and lanes. It removes `cake-telegram` from the standard user
install locations:

- `$HOME/bin/cake-telegram`
- `$HOME/.local/bin/cake-telegram`
- `$HOME/go/bin/cake-telegram`

Pass `-keep-old-binary` to leave the executable in place. Anything outside
those locations must be removed yourself.

On macOS, environment variables in the old LaunchAgent's
`EnvironmentVariables` dictionary are copied into the new private `env` file.
`PATH`, `TELEGRAM_BOT_TOKEN`, and `CAKE_INTERACTION_CHANNEL` are not copied, so
a provider key does not disappear with the old service.

If the new data directory already has data, migration leaves both directories
untouched rather than overwriting anything. Resolve the conflict first, then
rerun setup.

After migration, open the bot and send `/status`; the new service should answer
with the same projects and conversations. If it does not, run `cake-bot doctor`
and see [local-setup.md](local-setup.md) and [service.md](service.md).
