# Context compaction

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
checkpoint in place and keeps the session id. The next queued turn then resumes
the same conversation with the compacted context.

Compaction is serialized with turns. The turn's replies are queued as they are
produced, so they deliver while compaction runs, but the bridge does not start
that lane's next cake process or `/new` until the compactor settles. Other
project lanes can continue. `/status` shows the lane as `summarizing context`;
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
is enabled. Omit `keep_tokens` to let the compactor choose its default (`20000`
or one quarter of the model window). The compactor must support
`cake sessions checkpoint`; an older cake/compactor pair reports a failure that
does not affect the conversation.

If the bridge restarts during compaction, the checkpoint append is either
complete or absent; the bridge reports the interrupted active task, holds that
lane, and keeps its pending work rather than replaying the task. Already
completed file changes remain.

For installation and diagnostics, see [local-setup.md](local-setup.md).
