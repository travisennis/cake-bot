---
status: accepted
date: 2026-11-12
decision-makers: Travis Ennis
---
# Forward every assistant message from stream-json

## Context and Problem Statement

The bridge's runner consumed cake's `stream-json` output only to find the final
`task_complete` record and deliberately discarded every intermediate event. A
turn can contain several assistant messages: narration before tool calls,
Stop-hook follow-up responses, and the final answer. On Telegram the user saw
only the last one, so intermediate progress and answers were lost. Sending only
the final message also makes a long tool-heavy turn look stalled.

## Decision Drivers

- Show every assistant message the model produced, in order.
- Do not forward reasoning, tool logs, or other stream metadata.
- Keep delivery durable and ordered across restarts.
- Do not repeat the final answer when `task_complete` carries the same text.
- Keep the existing single-message-per-turn behavior when cake emits no
  assistant `message` records.

## Decision Outcome

The runner parses `message` records with role `assistant`, ignores empty
content, and invokes an `onAssistant` callback for each one before reading the
next record. The bridge persists each callback as an outbox reply before
acknowledging it, then delivers the outbox in order through the existing
chunking, retry, and `/resend` paths. Each message is threaded to the job's
source message like the existing reply.

When `task_complete` arrives, its `result` is sent only when it differs from
the last forwarded assistant message. This suppresses the normal duplicate
while still surfacing a final result that cake reports separately. A turn with
no forwarded assistant messages keeps the previous behavior: one reply with
the task result, the "finished without a text response" placeholder, or the
task error notice.

For a coalesced burst, the "Handled N queued messages as one turn" notice is
prepended to the first forwarded assistant message instead of the final one.

## Consequences

- A turn now produces as many Telegram messages as the model produced
  assistant text blocks, increasing notification volume and rate-limit
  pressure. The existing client retries bounded 429 responses.
- Each forwarded message is durable before cake continues, so an interrupted
  turn may deliver messages it already produced when the bridge restarts.
- The reply index records every forwarded message, so replying to any of them
  routes to the same project.
- The adapter still ignores reasoning and tool records, and the final
  `task_complete` remains the outcome channel for errors and session IDs.
