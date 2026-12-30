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
  stream-json output. Native compaction was disabled by default in 0.2.0.
- Cake 0.4.0 enables adaptive compaction by default for supported persisted
  sessions, including soft and mid-task threshold scheduling. Upgrade older
  Cake builds for adaptive scheduling and default-on behavior.
- Cake builds without `cake serve` still work through one-shot fallback runs,
  and both paths decode the same compaction lifecycle records.
- Configure compaction in Cake's settings. Current Cake enables it by default;
  set `[compaction] enabled = false` to opt out explicitly while existing
  checkpoints remain restorable. cake-bot passes no compaction flags and never
  overrides Cake's model, profile, or reasoning selection.

## Behavior in the bridge

- cake-bot decodes `compaction_start`, `compaction`, and `compaction_end`
  forward-compatibly in both the per-lane `cake serve` owner and the one-shot
  fallback. Only assistant `message` records are delivered as replies; the
  generated summary text and retained-tail payloads are never decoded into the
  result, stored in state, logged, or sent to Telegram.
- While Cake is compacting, `/status` adds live progress:
  `compacting context (~120k tokens before) for 2s`. Progress is in-memory only
  and is cleared when the lifecycle ends, the task finishes, the lane is
  canceled, or the bridge stops.
- After a non-canceled task, each committed checkpoint adds one line to a plain
  Telegram notice, for example
  `Context compacted: ~120k → ~24k tokens in 5s.` Repeated committed checkpoints
  in one task produce one line each. A failed compaction adds
  `Context compaction failed; the task continued.` No-op, no-fit, and
  interrupted outcomes stay silent in Telegram.
- The service log records bounded compaction diagnostics for every outcome:
  status, trigger, before/after tokens, duration, retained and retired counts,
  basis, failure class and reason, summary input/cached/output/reasoning/total
  tokens, summary time, and model/model config. Chat notices omit trigger, basis,
  token-usage breakdown, model, failure class, and reason.
- Compaction runs inside the same cake task as the turn. `/stop` sends the serve
  owner an interrupt with `keep_queue: false` and waits for its interrupted
  `task_complete` and `idle` before force-killing the owner if it does not
  settle within three seconds; queued follow-ups are cleared. The owner remains
  reusable after a clean interrupt, and a later task resumes the same session.
  `/new` retires the lane's owner before starting a fresh session.
- A compaction no-op or failure never fails the turn. A recoverable mid-task
  failure below the safety limit lets the task continue. If the cake process
  exits or is interrupted during compaction, restart recovery treats it like
  any interrupted active task: it is reported once, retained as a failure with
  an explicit **Try again** button, pending work continues, and the task is
  never automatically replayed.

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
  and the bridge omits the field when saving. Live compaction progress is
  reconstructed from the stream, not persisted.
- The old `binary`, `threshold_percent`, `keep_tokens`, and `enabled` values are
  not migrated because Cake owns compaction policy. A compaction no-op or
  failure never fails a turn.
- Unknown top-level configuration fields are still rejected, so typos are
  caught by `-check` and `doctor`.

## Rollback

Setting Cake's `[compaction] enabled = false` stops new native checkpoints
without deleting or bypassing existing ones; set it back to `true` to resume.

To return to between-turn compaction while `cake-compact` is still available:

1. Stop the bridge and install `cake-bot` `v0.2.0` and `cake-compact`.
2. Set Cake's `[compaction] enabled = false` so native compaction does not also
   run. Never run both compactors in one session.
3. Restore the legacy top-level `"compaction"` object in `config.json` and
   remove `lanes.max_resident_owners`; `v0.2.0` rejects that newer key.
4. Restore the pre-upgrade `<state_path>.v2.bak` backup to `state_path`.
   Current state is schema 4 and is rejected by `v0.2.0`; changes persisted
   after the backup are lost. If no schema 2 backup exists, use a fresh
   `state_path`.

For installation and diagnostics, see [local-setup.md](local-setup.md).
