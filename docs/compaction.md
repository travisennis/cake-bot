# Context compaction

Compaction is Cake's in-run responsibility. cake-bot never discovers,
configures, or runs [`cake-compact`](https://github.com/travisennis/cake-compact);
the bridge has no compaction settings of its own and never reads or writes Cake
session files. During a long task, Cake compacts its own context before a
provider request when its configured policy decides the transcript is over the
limit.

## Requirements

- Native compaction requires Cake 0.2.0 or newer, which emits the
  `compaction_start`, `compaction`, and `compaction_end` lifecycle events on the
  stream-json output. Native compaction is disabled by default in that release.
- Adaptive compaction scheduling is in newer Cake builds; upgrade Cake for
  threshold-based scheduling.
- Configure compaction in Cake's settings: set `[compaction] enabled = true` to
  turn it on, or `[compaction] enabled = false` to opt out explicitly. cake-bot
  passes no compaction flags and never overrides Cake's model, profile, or
  reasoning selection.

## Behavior in the bridge

- cake-bot decodes compaction lifecycle events forward-compatibly and ignores
  them. Only assistant `message` records are delivered to Telegram, so a
  generated summary never appears as a reply.
- Compaction runs inside the same cake task as the turn. `/status` shows the
  normal running task, never a separate summarizing phase; `/stop` and a lane
  stop cancel the cake task, including any in-run compaction, and clear queued
  follow-ups.
- The next queued turn resumes the same session id after the compacted turn
  completes. A compaction no-op is silent.
- If the cake process exits or is interrupted during compaction, restart
  recovery treats it like any interrupted active task: the lane is held, its
  pending work is retained, and the task is never replayed.

## Migration from wrapper settings

Releases before this change ran `cake-compact` after every clean turn and read a
top-level `"compaction"` object from `config.json`, with `enabled`, `binary`,
`threshold_percent`, and `keep_tokens` fields. Those settings are no longer
supported:

- The old top-level object is accepted for compatibility and ignored. The
  bridge prints one warning on stderr naming the config path and pointing to
  Cake's settings; startup, `-check`, `-show-config`, setup, project commands,
  and `doctor` do not fail because of it. Remove the block at your convenience.
- `cake-compact` is no longer resolved or run. `-check` and `doctor` no longer
  look for it, and `doctor` reports a legacy compaction block as a configuration
  warning rather than an error. Remove `cake-compact` from your install if
  nothing else uses it.
- State files from older releases may carry `"compacting": true` on a lane.
  They still load; lane migration clears the flag, project removal ignores it,
  and the bridge omits the field when saving.
- The old `binary`, `threshold_percent`, `keep_tokens`, and `enabled` values are
  not migrated because Cake owns compaction policy. A compaction no-op or
  failure never fails a turn.
- Unknown top-level configuration fields are still rejected, so typos are
  caught by `-check` and `doctor`.

For installation and diagnostics, see [local-setup.md](local-setup.md).
