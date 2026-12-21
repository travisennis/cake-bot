---
status: accepted
date: 2026-10-30
decision-makers: Travis Ennis
---
# Route Telegram updates by project lane and coalesce queued follow-ups

## Context and Problem Statement

`cake-bot` has one global queue and one active job. Every message is bound
to the selected project at enqueue time, one cake process runs across all
projects, and `/project` and `/new` refuse while any work is active or queued.
A failed turn clears every queued follow-up. The bridge cannot inspect the
queue, edit a waiting message, or hold dependent follow-ups for an explicit
retry. Messages sent during a turn are queued, not seen by that turn.

Telegram now supports forum topics in private chats with bots. `getMe` returns
`has_topics_enabled` and `allows_users_to_create_topics`; `createForumTopic`
creates a topic in a private chat; `message_thread_id` routes a message to a
topic. That offers one thread per project without requiring `/project`. Reply
metadata and configured project aliases provide fallback routing when topics
are unavailable or unwanted.

The bridge needs a queue model that matches how a person talks to a bot:
several projects, bursts of thought, and occasional corrections, without
spending a separate cake turn per message.

## Decision Drivers

- Preserve the owner-only private-chat model, one state file, and the existing
  cake invocation contract.
- Keep at most one cake process per project lane, with a configurable global
  cap; the default must not multiply provider spend.
- Make routing deterministic and offline; never call a model to choose a
  project.
- Keep the queue durable, inspectable, and safe across restarts and failures.
- Make topics strictly optional; reply and prefix routing must work without
  them.
- Do not add mid-turn steering here. That requires a cake-side input channel
  and is a separate decision.
- Do not pass model, profile, or reasoning-effort overrides to cake.

## Considered Options

- **Keep the global FIFO.** Rejected: it blocks unrelated projects, turns a
  burst into multiple full-context turns, and discards useful follow-ups on
  failure.
- **Per-project lanes with deterministic routing and coalescing (chosen).**
  Lanes bound work to a project; routing picks the lane; coalescing turns a
  burst into one cake turn.
- **Run every message concurrently.** Rejected: unbounded cake processes,
  provider spend, CPU, and Telegram rate limits. A capped lane scheduler keeps
  the option without making it the default.
- **Route with an LLM.** Rejected: costs quota, is nondeterministic, and can
  misroute work. Alias and topic metadata are sufficient.
- **Topics only.** Rejected: topic mode may be disabled, and not every user
  wants topics. Reply and prefix routing must remain first-class.
- **Bridge-only mid-turn steering.** Deferred: cancelling and resuming a
  process is an escape hatch, not steering. The cake-side decision is separate.

## Decision Outcome

Adopt a lane scheduler, deterministic project routing, and per-lane queue
coalescing, all inside `cake-bot`. No cake core change is required.

### Lane model

- A lane exists for every configured project. A lane owns its pending jobs, at
  most one active job, and its saved cake session through the existing
  `Sessions` map.
- `max_concurrent` defaults to `1`, so existing capacity and spend behavior
  are unchanged. When raised, at most one job per lane and at most
  `max_concurrent` jobs overall may run. The scheduler chooses ready lanes
  round-robin, oldest job first within a lane, so one busy project cannot
  starve another.
- A job is bound to a lane when it is enqueued. `/project` only changes the
  default lane for unrouted messages; it never blocks and never moves queued
  work.
- `/new` clears the target lane's saved session and waits only for that lane
  to be idle. `/new` with no argument targets the default lane.
- `/cancel` with no argument cancels every active lane and clears every queue,
  preserving today's safety behavior. `/cancel <project>` cancels one lane;
  `/cancel all` is an explicit alias for the global form.
- A failed active job puts its lane in a held state. Pending jobs remain
  durable, with a reply explaining that `/continue` releases the lane and
  `/cancel` drops it. A restart after an interrupted active job does the same;
  it never replays the active job. This replaces silent queue clearing with an
  explicit decision.

### Routing

Routing precedence is:

1. **Topic.** A message carrying `message_thread_id` maps to the project bound
   to that topic.
2. **Reply.** A message whose `reply_to_message` is a bot message recorded in
   the reply index maps to that message's project.
3. **Alias prefix.** A leading, case-insensitive configured alias followed by
   `:` selects that project for this message only. The prefix is stripped from
   the prompt.
4. **Default lane.** The selected project handles everything else.

If an alias is unknown, the text is left unchanged and goes to the default
lane. Routing never changes the default lane and never emits a model call.

Topic mode is `off` by default and has one opt-in value, `auto`. With `auto`,
the bridge calls `getMe` at startup:

- If `has_topics_enabled` is false, log a warning and keep topic routing off.
- If it is true, ensure one topic per configured project. Existing topic ids
  live in state; missing topics are created with `createForumTopic`. A creation
  failure logs a warning and falls back to reply/prefix routing for that
  project.
- The General topic (no thread id) is the default lane. All outgoing messages
  for a topic route carry its `message_thread_id`.
- `allows_users_to_create_topics` is recorded and shown by the diagnostic; it
  affects the user's ability to create topics, not the bridge's fallback.

Reply routing requires the bot to know its own message ids. `sendMessage`
returns the sent message, and the bridge persists a bounded reply index from
bot message id to project. The index is capped and evicted oldest-first; an
evicted reply falls back to the next routing rule. Replies sent by the bridge
use `reply_parameters` to the source update when possible so the conversation
stays visually attached.

The bridge must not assume topic capability. The value is a startup check, not
a configuration promise. A bot whose `getMe.has_topics_enabled` is false still
gets reply and prefix routing.

### Queue coalescing

- While a lane is busy, consecutive task messages accumulate in that lane.
  Commands are barriers: they are queued as separate control jobs and are
  never merged into a task prompt.
- When the lane becomes free, the accumulated task messages become one job:
  numbered parts in arrival order, with the instruction that later messages
  override earlier ones on conflict. One cake process and one full-context
  turn replace N turns.
- Each lane keeps at most 20 pending messages, matching the current cap. A
  message over the cap gets the existing queue-full reply; the bridge never
  drops a queued message silently. A coalesced group never exceeds the cap.
- A Telegram `edited_message` updates a message that is still queued or
  coalesced but not yet started. If its job is already active, the edit is
  treated as a new message so the running turn is never rewritten.
- The final reply is threaded to the last source message of the job. A
  coalesced job's reply identifies that multiple messages were handled; no
  per-part acknowledgement is sent while it is queued.

### Configuration and state

New configuration blocks, all optional and defaulted in `config.Load`:

```json
"lanes": {
  "max_concurrent": 1,
  "max_pending_per_project": 20,
  "coalesce": true
},
"routing": {
  "topics": "off",
  "reply": true,
  "prefix": true
}
```

State gains lane records, topic bindings, the bot id, and the bounded reply
index. The old `queue`, `active`, and `project` fields remain readable for one
migration: on load, old queue entries are assigned to their recorded projects
and the old active job becomes the active job of its lane. After the first
save, only the lane representation is written. Unknown or removed projects
fail closed as they do today.

### Preflight capability check

The bot's topic capability must be recorded before enabling `topics: "auto"`.
`getMe` was not reachable from the authoring shell because the token lives
under `~/Library/Application Support/cake-bot` and the Cake sandbox denies
that path. Build the bridge and run its diagnostic from a normal terminal:

```sh
./bin/cake-bot -check-bot \
  -token-file "$HOME/Library/Application Support/cake-bot/bot-token"
```

`-check-bot` reads the token file in-process, calls `getMe` with a 15-second
timeout, and prints only `username`, `has_topics_enabled`, and
`allows_users_to_create_topics`. It does not poll, send a message, load project
configuration, or run cake. Never put the token in shell argv, shell history,
or a curl config. Before the check, revoke any token that has appeared in a
transcript or chat and replace the token file, then record the result before
turning topics on. Task 007 delivers this diagnostic; task 004 depends on it.
If topic mode is unavailable, leave it off; the rest of this decision is
unchanged.

**Result (2026-10-30):** `TLE_CakeBot` reports `has_topics_enabled=false` and
`allows_users_to_create_topics=false`. Topic mode stays off; task 004 is
blocked until the bot capability changes. Reply/prefix routing and lanes are
unaffected.

### Work breakdown

- **002** — lane state and serialized scheduler, migration, `/status`,
  `/queue`, and cancellation scope.
- **003** — reply-index and alias-prefix routing.
- **004** — opt-in private-chat topics and startup capability detection, using
  `GetMe` from task 007.
- **007** — token-safe `-check-bot` diagnostic built before the lane work.
- **005** — per-lane coalescing, edited messages, failure hold, and
  `/continue`.
- **006** — README, example configuration, help text, and generated indexes.

## Consequences

- The bridge gains a scheduler and a richer state schema; the event loop still
  owns all mutations, and every transition persists before launch.
- With the default `max_concurrent: 1`, messages still wait, but they no longer
  block unrelated projects, and a burst costs one turn instead of N.
- Coalescing changes prompt shape and makes "later wins" explicit; the reply
  identifies a multi-message job.
- Topic mode is opt-in and creates visible chat structure. A failed creation or
  a disabled bot falls back without failing the bridge.
- `/cancel` remains global by default for spend safety; per-lane cancellation
  is explicit.
- Failure handling becomes deliberately two-step. A held lane may sit idle
  until `/continue`, which is safer than executing follow-ups that assumed a
  failed task succeeded.
- No cake core change is required. True mid-turn steering remains a separate
  cake-side design.

## Verification

- Unit tests cover lane scheduling, the global cap, round-robin fairness,
  old-state migration, routing precedence, topic fallback, reply-index bounds,
  coalescing with command barriers, edited messages, failure hold/release, and
  restart recovery.
- `-check-bot` is covered with fake `getMe` responses for enabled/disabled
  topics and with a context timeout; it never prints the token.
- Tests use fake Telegram and runner implementations; no real model calls and
  no real bot token.
- `go test -race ./...`, `go vet ./...`, `go build ./...`, and `just check`
  pass.
- A manual smoke test with a real bot is optional and must not run a paid cake
  turn unless explicitly requested.

## Non-goals

- Mid-turn steering of an active cake process.
- Outbound media and voice attachments; inbound documents and photos are added
  by [ADR-005](005-store-inbound-telegram-attachments-beside-bridge-state.md).
- Group chats or multi-user authorization.
- Natural-language or LLM-based project routing.
- Unbounded concurrency or parallel turns within one project.
- Per-lane model, profile, or reasoning overrides.

## Update 2026-12-20

[ADR-007](007-treat-failed-turns-as-non-blocking-turn-endings.md) supersedes the
failure hold and `/continue` command from this decision. A failed turn now ends
and leaves the lane usable; retained failures are display/action state only,
queued follow-ups continue, and retry is an explicit **Try again** action. The
per-project lanes, deterministic routing, bounded coalescing, and restart-safety
invariant (never automatically replay an interrupted or failed task) remain in
force.

[ADR-008](008-make-project-topics-the-primary-multi-project-mode.md) makes
private project topics the primary multi-project mode and removes General's
current/default-lane assumption. Fresh multi-project setup selects topics when
Telegram reports support; General is a lobby that opens topics and does not
mutate a default; shared chat remains the single-project and fallback mode.
Per-project lanes, coalescing, reply/prefix routing, and restart safety remain.
