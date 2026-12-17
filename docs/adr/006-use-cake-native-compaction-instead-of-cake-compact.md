---
status: accepted
date: 2026-12-17
decision-makers: Travis Ennis
---
# Use Cake native compaction instead of cake-compact

## Context and Problem Statement

Cake 0.2.0 ships core-native context compaction in the agent loop and emits `compaction_start`, `compaction`, and `compaction_end` events on stream-json output before a request is sent. The bridge still invoked the external `cake-compact` wrapper after every clean turn and carried compaction settings, scheduling, status text, and cancellation handling of its own. That duplicates Cake's trigger policy and writes to sessions through a separate process that can race the next turn's session lock.

## Decision Drivers

- Cake owns session writes and compaction policy; the bridge should not run a second compactor or read or write session files.
- Cake's configured model, profile, and reasoning selection is authoritative; the bridge must not override it or maintain a second compaction configuration.
- Legacy installations must keep working: old config files with a top-level `compaction` object should load with a warning, and old state files with a lane `compacting` flag must decode.
- Compaction must remain cancellable with the task and must never fail or change the user's turn.

## Considered Options

1. Keep `cake-compact` and also accept Cake's native lifecycle events. Rejected: two compactor implementations, duplicated policy, and the external process races the session lock.
2. Require a bridge-side compaction setting while calling Cake. Rejected: Cake's settings are authoritative and the bridge must not override model or reasoning selection.
3. Remove wrapper integration and let Cake own compaction. Chosen.

## Decision Outcome

Chosen option 3. cake-bot no longer invokes or discovers `cake-compact`, no longer has compaction configuration settings, and no longer runs or schedules a separate summarizing phase. Cake's native compaction is configured in Cake's own settings; native compaction requires Cake 0.2.0 or newer and is disabled by default there, with adaptive scheduling in newer Cake builds. An operator opts out explicitly with `[compaction] enabled = false` in Cake's settings.

The bridge adopts one long-lived `cake serve --stdio` owner per project lane when the executable supports it, falling back to one-shot stream-json runs when serve is unavailable, and decodes compaction lifecycle records forward-compatibly in both paths. Only assistant `message` records are delivered, so a generated summary never appears as a Telegram reply; summary text and retained-tail payloads are not stored or logged. Live compaction adds `/status` progress (`compacting context (~N tokens before) for Xs`), and non-canceled tasks receive short plain notices for committed checkpoints and failed compaction while no-op, no-fit, and interrupted outcomes stay silent in chat. Detailed lifecycle metadata is written only to the service log.

Compaction runs inside the cake task. `/stop` sends the serve owner an interrupt and waits for its `task_complete` and `idle` before forcing termination, `/new` retires the lane owner and starts a fresh session, and a no-op or failure never fails the turn. Restart recovery treats an interrupted compaction like any interrupted active task and never replays it.

A legacy top-level `compaction` object in `config.json` is ignored with one warning naming Cake's settings; unknown configuration fields remain rejected. Legacy lane `compacting` state still decodes, is cleared by lane migration, and is omitted on save. Unknown state fields are still rejected so corrupt or newer state fails closed.

## Consequences

The bridge has one fewer subprocess to install, resolve, and supervise, and compaction is a Cake responsibility. Existing `config.json` files with a `compaction` object load with a warning. Old installations must configure Cake's settings to keep compacting long conversations; until then Cake's default leaves compaction off. Historical ADR-001 is superseded because its trigger and wrapper are gone.

## More Information

- Supersedes [ADR-001](001-run-post-turn-compaction-through-cake-compact.md).
