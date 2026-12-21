---
status: accepted
date: 2026-12-20
decision-makers: Travis Ennis
---
# Make project topics the primary multi-project mode

## Context and Problem Statement

Private project topics and shared-chat routing existed as peer models. A bound
topic could still be redirected by a prefix alias or an explicit project
argument. General carried a current/default lane even though its project
directory opened topics. `/status` used current/other framing, fresh setups
always wrote `routing.topics: "off"` even for supported multi-project bots, and
`/to` and `/bind` crowded the main help and README as if they were ordinary
controls.

That made the user reason about two routing models at once: the topic they were
looking at and the shared-chat default lane. It also left the more natural
multi-project structure undiscovered unless the owner edited `config.json`.

## Decision Drivers

- Give multiple projects one primary mental model: one private Telegram topic
  per project.
- Keep shared chat as the simple single-project mode and as the fallback when
  topics are off or unavailable, preserving reply, prefix, and default routing.
- Make topic identity authoritative inside a project topic and remove hidden
  default-lane mutation from General.
- Keep setup declarations honest: choose a default only from capability and
  project count already known during token verification, and let the running
  bridge verify capability and create topics.
- Preserve existing configurations, topic bindings, the state schema, and
  failure handling from ADR-007.
- Keep an explicit repair path for lost, deleted, or recreated topics without
  advertising it as a primary command.

## Considered Options

- **Keep both models as peers and only revise documentation.** Rejected: the
  routing ambiguity, default-lane mutation in General, and confusing status
  framing would remain.
- **Remove shared chat and require topics everywhere.** Rejected: single-project
  chats are simpler in one conversation, and shared chat is needed when
  Telegram reports topics unavailable or a previous setup has no valid topic
  bindings.
- **Make project topics primary when usable, with General as a lobby and shared
  chat as fallback.** Chosen.

## Decision Outcome

- Fresh setup writes `routing.topics: "auto"` only when it configures more than
  one project and the `getMe` result already returned by token verification
  reports `has_topics_enabled: true`; otherwise it writes `"off"`. Setup does
  not create topics. Existing configurations are untouched except an explicit
  `-force` rewrite. At startup the bridge verifies capability, creates or reuses
  one private topic per project, and degrades to shared chat when topics are
  unavailable.
- In a bound project topic, the topic's project is authoritative. Text,
  attachments, replies, leading aliases, and explicit project arguments cannot
  redirect work out of it; a prefix stays in the prompt. `/new`, `/status`, and
  `/stop` (and their `/queue` and `/cancel` aliases) are self-scoped and accept
  no project argument. `/stop all` points to General. `/status` shows only that
  lane, and replies inside the project's own topic omit the `project · ` label.
  `/project` only opens the topic directory and never changes a default lane.
- General becomes the topic-mode lobby and has no current or default project.
  `/project` shows tappable rows with lane state that open project topics;
  `/status` is a flat all-project overview without current/other framing.
  Ordinary text or attachments open the one-message destination picker, and
  selecting a destination queues in that project topic without mutating the
  default. Cross-project controls such as `/stop all` remain available. `/new`
  and bare `/stop` direct the owner to a project topic.
- Shared chat keeps reply, prefix, and default-project routing and the
  `project · ` label when several projects are configured. Cross-project
  contexts such as a General picker acknowledgement keep the label; a project's
  own topic does not.
- `/to` and `/bind` leave the main help and README surface. `/bind` remains the
  documented repair command for lost or recreated topics. `/switch` remains a
  silent alias for `/project`. The primary menu stays `/project`, `/new`,
  `/status`, `/stop`, and `/help`.
- The state schema and existing topic bindings do not change. Slice 1's
  non-blocking failure behavior and explicit **Try again** action remain in
  force.

This updates ADR-002's General default-lane assumption and ADR-004's topic and
explicit-argument precedence for project topics and command scoping.

## Consequences

- Multi-project users get one conversation per project without learning a
  default-switching model first; single-project, unsupported, and existing
  shared-chat setups retain the simpler behavior.
- A topic cannot accidentally receive work intended for another project, and
  General navigation cannot silently change where later shared-chat messages go.
- `/switch`, `/queue`, `/cancel`, `/resend`, and shared-chat `/to` remain typed
  compatibility behavior, but only the five primary commands are advertised.
- The default lane remains in persisted state for shared-chat fallback and is
  not removed from the schema.
- Losing a topic still requires the owner to open a replacement and run `/bind`;
  the bridge does not guess a replacement topic.

## Verification

- Bridge tests cover topic-authoritative text, replies, prefixes, and rejected
  project arguments; self-scoped topic `/new`, `/status`, `/stop`, `/queue`, and
  `/stop all`; own-topic label suppression; General's topic directory, flat
  status, one-time picker, unchanged default lane, `/stop all`, and topic-repair
  guidance; the **All projects** callback moving the overview to General; and
  shared-chat fallback behavior.
- Setup tests cover multiple projects with topic support, single-project setup,
  unsupported bots, existing configuration preservation, and `-force`
  recomputation.
- `just ci` passes.
