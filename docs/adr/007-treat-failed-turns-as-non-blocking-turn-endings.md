---
status: accepted
date: 2026-12-20
decision-makers: Travis Ennis
---
# Treat failed turns as non-blocking turn endings

## Context and Problem Statement

A failed turn used to set `lane.Held`. While held, the lane refused new tasks and `/new`, retained pending work and a failed job, and required a multi-button workflow (`Retry failed task`, `Resume project` or `Run N waiting`, `Discard failed task`, pending discard) or `/resume` (alias `/continue`) or `/stop`. A retained failure also blocked removing a project.

That made a failure a mode of the conversation rather than the end of a turn. `cake-repl` already has the simpler model: a failed turn ends and the next message continues the saved session with the failed turn in history. The bridge also exposed overlapping names: `/retry` in the command menu resent failed Telegram replies, not the failed task, while the failure notice offered "Retry failed task"; `/resume` did not retry.

## Decision Drivers

- A failed turn should leave the lane usable and the next message should continue the saved conversation.
- Never automatically replay a failed or interrupted task; retrying must be an explicit user action.
- Keep queued follow-ups in chat order and preserve the existing coalescing behavior.
- Keep one clear interrupt-and-clear control (`/stop`) and distinct names for task retry and Telegram delivery resend.
- Keep durable state and migration safe for existing state files.

## Considered Options

1. Keep the held-lane hold and only rename commands. Rejected: the lane would still block new work and the multi-button failure workflow would remain.
2. Hold queued follow-ups until the next message arrives, without a command. Rejected as the initial model: it adds a hidden pause that is harder to explain than chat order; `/stop` and queue **Withdraw** already let the user remove queued work.
3. Treat a failed turn as an ordinary turn ending, retain the failure for display and explicit retry, and let queued work continue. Chosen.

## Decision Outcome

Adopt the non-blocking failure model.

- A failed turn clears `Active` and ends the turn. It records the failed job and bounded error in `Lane.Failed` for `/status` and the failure notice, but does not set `Held` and does not block new messages, `/new`, queued follow-ups, or project removal.
- The failure notice carries a single **Try again** button. `/status` repeats **Try again** and offers **Withdraw** for queued work. **Try again** re-enqueues the exact failed job (prompt, attachments, images, source metadata) once, behind any active turn and queued follow-ups. The retry job runs as its own turn and is not coalesced with later messages.
- Retry and withdraw callback keys are snapshotted from their own state (`Failed` for retry, `Pending` for withdraw) and the bridge run, not the whole lane. A retry remains valid while unrelated work runs, and becomes stale after a newer failure, a successful turn, `/new`, `/stop`, or a restart.
- Queued follow-ups continue in order after a failure unless `/stop` or **Withdraw** clears them. Success clears the retained failure; `/new` and `/stop` also clear it.
- Restart recovery reports an interrupted active task once, retains it as a failure with **Try again**, never automatically reruns it, and lets pending work continue.
- Remove `/resume`, `/continue`, and `/resume all`. Keep `/stop` (and its `/cancel` alias) as the single interrupt-and-clear control.
- Rename the Telegram delivery recovery command from `/retry` to `/resend`, offer **Resend failed replies** in `/status` when needed, and remove `/resend` from the primary command menu. The menu is `/project`, `/new`, `/status`, `/stop`, `/help`.
- Legacy `held` fields decode and are cleared by lane migration; they are omitted on the next save. Retained `failed` records are display/action state only.

This supersedes ADR-002's failure-hold decision and ADR-004's `/resume`/`/continue` command scope. ADR-002's per-project lanes, deterministic routing and coalescing, and ADR-004's reply routing and `/stop` scoping remain in force.

## Consequences

- A failed turn no longer pauses a project; the user can reply naturally, and queued follow-ups are not stranded.
- Retry is available only through an explicit action and may repeat partial file changes; the user-visible warning remains.
- `/resume` and `/continue` are unknown commands after upgrade. Users should send a new message or tap **Try again**; `/stop` clears queued work and the retained failure.
- `cake-bot project remove` and `doctor` no longer treat a retained failed task as unfinished work.
- The state schema version is unchanged; older files with `held` decode and migrate cleanly.

## Verification

- `internal/bridge/failed_test.go` covers non-blocking failure, queued follow-ups, next-message continuation on a saved session, `/new`, `Try again` ordering and exact job retention, stale buttons, legacy `held`, and status display.
- Bridge tests cover restart interruption with automatic pending work and explicit retry, context mismatch clearing, removed commands, status/delivery resend, and the primary menu/help.
- State tests cover legacy `held` decode/clear/omit and removal of a failed-only lane.
- `just ci` passes.
