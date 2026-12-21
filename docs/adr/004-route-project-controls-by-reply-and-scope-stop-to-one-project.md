---
status: accepted
date: 2026-12-03
decision-makers: Travis Ennis
---
# Route project controls by reply and scope stop to one project

## Context and Problem Statement

ADR-002 assigned bare `/cancel` global scope and made `/project`, `/new`, and
`/continue` default-lane controls. The command switch ran before reply and
prefix routing, so a command replying to a result from another project still
acted on the current project, while bare `/cancel` acted on every project.
The multi-project UX work makes project controls symmetric with task routing
so a person can follow and stop work from the project they are looking at.

## Decision Drivers

- A recognized reply must mean the same project for tasks and controls.
- An explicit project argument must stay authoritative.
- Preserve the compatibility aliases and the durable lane model.
- Keep one project's cancellation from silently stopping another.
- Keep global cancellation available, but explicit.
- No model call and no stored-state schema change.

## Decision Outcome

Slash commands that act on a project resolve their target in this order:

1. A valid explicit project argument.
2. A reply to a bridge message recorded for a project, when `routing.reply`
   is enabled.
3. The current project.

`/new` uses this resolution before its pending-work barrier. `/resume` and its
alias `/continue` release the resolved project's held lane. `/stop` and its
alias `/cancel` stop the resolved project's active or compacting work and clear
its queue. Bare `/stop` and `/cancel` therefore act on one project, not every
lane. `/resume all` and `/stop all` remain the explicit global forms, and
`/cancel all` remains an alias for `/stop all`. A reply recorded for a project
that is no longer configured is unresolved: the command preserves its input
and asks for an explicit project instead of acting on another lane.

Help and user-facing failure text use `/resume` and `/stop` as the primary
names and list `/continue` and `/cancel` as compatibility aliases.

In the shared private chat, unbound messages and commands continue to use the
current project. In topic mode, a bound topic selects its project before these
rules. Topic mode, the project picker, and General's multi-project status view
are implemented in the bridge and its workflow tests; this decision records
the command scope.

## Consequences

- Replying `/stop` to a project's result stops that project, even when another
  project is current.
- Bare `/cancel` no longer clears every lane. Existing users must use
  `/stop all` or `/cancel all` for global cancellation; help and release notes
  must explain the change.
- Explicit project arguments and existing aliases keep working.
- The stored-state schema, scheduler capacity, lane ordering, and cake
  invocations are unchanged.

## Verification

`internal/bridge/bridge_test.go` covers two projects with `cake` current and a
recorded `cake-repl` result: reply-routed `/new`, `/resume` with `/continue`,
`/stop` with `/cancel`, bare `/stop` scoped to the current project, explicit
argument precedence, the `routing.reply` setting, a reply to a removed
project, and untouched sessions, queues, and running jobs in the other
project.

## Update 2026-12-03

The project picker is now implemented as `/project` and `/switch` inline
callback buttons. It changes only the durable default project. The reply
outbox persists button rows so a failed send can retry with its keyboard; the
command-target resolution above is unchanged.

`/stop all` and `/cancel all` now show the affected lanes and require a
**Stop all projects** or **Keep working** callback. The confirmation token is
bound to a hash of the lanes, queues, and active turns shown, so changed work,
a second tap, a newer request, or a restart invalidates the old buttons. This
adds no stored-state field and does not change single-project `/stop`
behavior. See the README's conversation controls and
`internal/bridge/project_flow_test.go`.

## Project topics and unresolved destinations

In the shared chat, an expired or removed project binding opens a durable
destination choice for the original task or control. Explicit aliases prefer
an exact match, followed by a unique case-insensitive match. The bridge saves
the choice with the polling offset and consumes it alongside the selected
operation. Stop choices check the displayed work again at tap time.

With `routing.topics` set to `auto` and Telegram topic support available,
a bound topic owns its project controls and conversation. For multiple
projects, General opens a destination picker for ordinary text. This updates
the General default in ADR-002. Each accepted job and queued reply records
its destination thread. An explicit owner `/bind` repairs a lost creation
response or a deleted topic. Creation intent survives a restart.

The shared chat pins its current selection. Every accepted source gets a
receipt and a coalesced burst shares an editable queue update. Withdrawal and
recovery buttons apply to the displayed pending work and expire on restart.

## Update 2026-12-20

[ADR-007](007-treat-failed-turns-as-non-blocking-turn-endings.md) removes
`/resume`, `/resume all`, and `/continue` along with the held-lane state they
released. `/new` and `/stop` keep the reply, explicit-argument, and topic
routing above; `/stop` is the single interrupt-and-clear control and `/resend`
now names Telegram delivery recovery.

[ADR-008](008-make-project-topics-the-primary-multi-project-mode.md) makes a
bound project topic authoritative: explicit project arguments, replies, and
prefixes cannot redirect work out of it. `/new`, `/status`, and `/stop` are
self-scoped and argument-free inside a topic; General becomes a lobby without a
current/default lane and keeps `/stop all`. Shared chat keeps the reply and
explicit-argument routing above. `/bind` remains the topic repair command,
`/project` is the advertised navigation command, and `/switch` remains a silent
alias.
