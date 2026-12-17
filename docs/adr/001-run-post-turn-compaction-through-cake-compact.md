---
status: superseded by ADR-006
date: 2026-12-17
decision-makers: Travis Ennis
---
# Run post-turn compaction through cake-compact

## Context and Problem Statement

`cake-bot` runs one cake process per message and resumes the saved session
UUID. A long conversation keeps resending a growing transcript until the
provider rejects the request. `cake-repl` already solves this with the external
`cake-compact` wrapper, which appends an in-place checkpoint through
`cake sessions checkpoint`. Cake's core-native compaction is not wired yet, and
`cake sessions compact` does not exist, so the wrapper is the only automatic
between-turn mechanism available to the bridge.

The bridge has no `turn_usage` measurement today: the runner deliberately
discards intermediate stream events. It must decide how to use the compactor
without adding a second source of context accounting.

## Decision Drivers

- Long Telegram conversations must survive the context window without changing
  the session identity or losing raw history.
- Compaction spends model quota and writes to the session file, so it must be
  opt-in and disabled by default.
- The bridge must not read or write cake session files itself; the compactor
  owns that protocol.
- Compaction must not race the next cake invocation's session lock.
- A failed or no-op compaction must never fail the user's turn.
- The bridge must not override cake's model, profile, or reasoning selection.

## Considered Options

- **Route every turn through `cake-compact run`.** Rejected: it uses a buffered
  JSON result, so the bridge would lose `task_start`, mid-run session
  persistence, stream-json cancellation behavior, and its restart guarantees.
- **Compact from a `SessionEnd` hook.** Rejected: the hook runs inside the cake
  process while the session writer is held, with a best-effort timeout much
  shorter than a summary call.
- **Wait for core-native compaction.** Not available: `cake sessions compact`
  is unimplemented and cake's agent loop still reports that compaction is not
  wired.
- **Run `cake-compact compact` after each clean turn (chosen).** It reuses the
  supported checkpoint verb, keeps cake's turn path unchanged, and lets the
  compactor decide from the session's fuller estimate.

## Decision Outcome

Add an opt-in `compaction` configuration block. After a clean `task_complete`
with a session id, the bridge starts:

```sh
cake-compact compact -json -threshold \
  -threshold-percent <percent> [-keep-tokens <n>] \
  -cake-bin <cake> -- <session-id>
```

in the selected project directory.

- **Always call.** The bridge invokes the compactor after every clean turn and
  relies on `-threshold` plus the compactor's `compacted:false` result below the
  line. It does not parse `turn_usage` or duplicate trigger policy.
- **Post-turn placement.** The turn's reply is queued before compaction starts,
  so the user sees the answer immediately. The next queued turn, `/project`, and
  `/new` wait until the compactor settles; `/status` reports the compacting
  phase. `-fork` is never passed and the session id never changes.
- **One bad result cannot fail the turn.** Only an in-place document whose
  source and result session ids match is accepted. A no-op is silent; a
  failure, cancellation, or mismatched document produces at most one warning
  and leaves the conversation unchanged.
- **Cancellation and teardown.** The job context reaches the compactor, so
  `/cancel` and bridge shutdown stop it. It runs in its own process group with
  bounded output and stderr, and a late descendant is reaped.
- **Environment and model selection.** The compactor receives the bridge's
  merged environment, including the private `env` file next to `config.json`,
  except `TELEGRAM_BOT_TOKEN` and `CAKE_INTERACTION_CHANNEL`, so the summarizer
  cannot see the bot token. The bridge passes no summarizer model, profile, or
  reasoning-effort flags; the compactor applies its own defaults.

## Consequences

The bridge gains one subprocess per clean turn when enabled; below threshold it
loads and plans the session without a model call. A summary call runs only when
the compactor agrees the session is over the line. The bridge's restart
recovery treats an interrupted compaction like any interrupted active task:
queued follow-ups are cleared and the task is never replayed. The checkpoint
append itself is atomic, so the session is either compacted or unchanged.

Revisit this decision when core-native compaction lands and `cake sessions
compact` or an equivalent pre-request path is available. At that point the
bridge can drop the external subprocess and rely on cake's own trigger.

## Supersession

Superseded by [ADR-006](006-use-cake-native-compaction-instead-of-cake-compact.md).
