# Make projects visible in cake-bot

**Implementation plan · 2026-12-02 · Slice 1 started 2026-12-03**

Give each configured project a named topic in the owner's private Telegram chat. Opening a topic selects both the working directory and the project's saved Cake conversation. In a chat without topics, show the current project and make switching a single tap.

**First-release acceptance test:** With `cake` running and capacity set to one, open `cake-repl`, send a task, see why it is waiting, and withdraw it. The original `cake` task finishes normally. A person should be able to do this from their phone without looking up a command.

**Status 2026-12-03:** Reply-routed `/new`, `/resume`, and `/stop` are implemented in [ADR-004](adr/004-route-project-controls-by-reply-and-scope-stop-to-one-project.md). Current-first `/status` with short queue previews and `/queue` as an alias is implemented. Destination labels for project-addressed replies are implemented. The inline project picker is implemented for `/project` and `/switch`. Global-stop confirmation is implemented for `/stop all` and `/cancel all`. The primary commands are registered in Telegram's owner-scoped command menu. Slice 1 is complete.

## First slice: command routing and visibility

With two configured projects, make `cake` current and reply to a recorded `cake-repl` result. `/new`, `/resume`, and `/stop` now resolve that project, including their compatibility aliases, and leave the other project's session, queue, and running job untouched. A reply to a project that can no longer be resolved asks for a destination instead.

The current routing and scheduler decision already describes optional topics and deliberately assigns General to the default project. ADR-004 records the revised command scope; record General behavior when implementing topics. [Current routing decision](adr/002-route-telegram-updates-by-project-lane-and-coalesce-queued-follow-ups.md)

## Current-first status

`/status` now leads with the current project's state and next queued prompt, lists the other projects below, and treats `/queue` as an alias. Visible states are `working`, `summarizing context`, `paused after an error`, `N waiting`, and `ready`. Queue previews are flattened to one line and truncated to 60 characters. The view is computed from durable lane state and never calls Cake.

## Destination labels

When several projects are configured, project-addressed replies lead with `project · `: queue acknowledgements, project-control confirmations, errors, and assistant output. A single-project chat omits the label. The label is presentation only; routing still uses the durable reply index.

## Project picker

`/project` and `/switch` with no argument show the current project and an inline keyboard with one button per configured alias. A tap makes that project the durable default, replies with the resolved directory, and leaves every lane's queue and running turn untouched. The picker never invokes Cake. Callback buttons carry the alias, so a button for a project removed from the configuration is rejected. `/project <name>` and `/switch <name>` remain text shortcuts. A single-project chat lists that project without a redundant button.

## Global-stop confirmation

`/stop all` and `/cancel all` list the affected active, paused, and waiting work and send **Stop all projects** and **Keep working** buttons. The token is bound to a hash of the lanes, queues, and active turns shown. Confirming cancels active work and clears every queue; keeping leaves everything unchanged. A changed queue, a second tap, a newer `/stop all`, or a bridge restart makes the old buttons stale, and a stale tap changes nothing. No-work requests reply directly that there is nothing to stop. The confirmation never invokes Cake and is not persisted across a restart.

## Command menu

At startup the bridge registers `/project`, `/new`, `/status`, `/resume`, `/stop`, `/retry`, and `/help` in the owner's private-chat Telegram command menu. `/start` and the compatibility aliases (`/switch`, `/queue`, `/continue`, `/cancel`) remain usable when typed. Registration is scoped to the owner, retried on each start, and best-effort: a Telegram API failure is logged and polling continues.

## What Trav sees

| Situation | Interaction |
| --- | --- |
| One project | `/start` says “You’re in cake-bot. Send a task.” Plain text continues that conversation. Omit repeated project labels. |
| Several projects with topics | `/start` in General shows project buttons with short states such as **cake · working** and **cake-repl · ready**. Tap a project to open its topic. Returning to the topic resumes the same conversation. |
| Task typed in General | Keep the text and offer **Send to cake** and **Send to cake-repl**. One tap submits it once. Subsequent updates and results appear in the chosen topic. |
| Several projects in a shared chat | Pin a compact **Current project · cake-repl** message with **Switch project**. Update it when switching. Label project replies so a late result from `cake` remains recognizable. |
| Following up during a run | Acknowledge the source and update one receipt for the burst, e.g. “cake-repl · 3 follow-ups saved for the next turn.” If another project occupies the only slot, say “cake-repl is waiting for cake to finish.” |
| Project pauses | “cake-repl paused after an error. Two messages are waiting.” Offer **Run 2 waiting messages**, **Discard 2 messages**, and **Details**. After a restart, explain that the interrupted task may have changed files. Running the waiting messages releases those follow-ups only. |
| Global stop | `/stop all` lists the affected lanes and offers **Stop all projects** and **Keep working**. Confirming cancels active work and clears queues; a stale or repeated tap changes nothing. |

## Routing and command contract

- In a bound topic, plain text, replies, and project controls act on that topic. Direct someone asking for a different project to its topic or the directory. In General, global views and the picker are available. An unrecognized topic must resolve its destination before work starts.
- In the shared chat, a valid explicit project argument selects that project. For an unqualified task or project control, a recognized reply selects the source project. A recognized alias prefix selects a one-off destination for ordinary text when reply routing has not already selected one. Otherwise use the visible current project. One-off sends leave the current selection in place. Honor existing routing settings.
- `/switch` opens the picker and `/switch cake-repl` selects a project. Keep `/project` as an alias. Support `/to cake-repl <task>` in the shared chat. An invalid explicit alias opens the picker with the task preserved. Prefer exact alias matches, then a unique case-insensitive match. Ask the user to choose among ambiguous matches. Treat prose such as “Note: this fails on Linux” as ordinary text.
- If someone replies to an old bot result whose project can no longer be resolved, preserve the input and ask for a destination. Apply the same rule to commands, particularly Stop. The reply index has a bounded history.
- `/new` starts a fresh conversation in the resolved project after its pending work. Tell the user when that will happen. `/resume` (alias `/continue`) releases waiting work after an error. Keep existing explicit targets where applicable.
- `/stop` and `/cancel` have identical project scope. Show the effect of the action, e.g. **Stop cake-repl and clear 2 waiting** or **Discard 1 waiting message** if nothing is running there. `/stop all` and `/cancel all` show the affected work and require **Stop all projects** or **Keep working**. Explain the change to existing users in help and release notes.
- `/status` shows the current project's work and next queued prompt as a short preview. In the shared chat or General, include the other projects underneath. Inside a topic, offer **All projects** for the overview. Fold `/queue` into this view and keep the command as an alias. Put session IDs and scheduler capacity in **Details**. Use “working,” “waiting,” “paused after an error,” and “summarizing context” in visible text.
- `/resend` (alias `/retry`) retries Telegram delivery. Identify the affected project or projects and flag possible duplicates when delivery was uncertain. Keep the operation distinct from rerunning a Cake task.

## Implementation order

### 1. Make project controls predictable

Share project resolution across task and command handlers. Introduce the command aliases, change cancellation scope, and render current-first status, short queue previews, and destination labels. Keep the persisted current selection across restarts. Describe `default_project` in `-show-config` as the initial selection. Keep the existing per-project sessions, queue ordering, coalescing, concurrency cap, and edit behavior.

Add inline buttons where this slice needs them, starting with project selection and global-stop confirmation. The bridge registers the primary commands in Telegram's owner-scoped command menu at startup. Implement callbacks through the existing owner-only private-chat update path. Bind each button to the project, work, and choice it represents. A second tap, stale confirmation, or restart must never apply an old action to newly queued work. An unresolved destination must survive polling acknowledgement until the owner chooses or dismisses it.

**Done when** replying “fix it” and replying `/stop` to the same project result target the same project, a canceled confirmation changes nothing, and legacy `/cancel` follows the new scope. The picker works without invoking Cake, and the command menu lists the primary controls.

### 2. Give each project a private-chat topic

Implement the optional topic mode outlined in the existing ADR. The October 30 diagnostic found topics disabled on Trav's bot. Telegram added private-topic settings and a topic sidebar on November 22. Use the existing read-only `-check-bot` diagnostic to determine deployment capability at rollout. Make enabling topic mode an explicit setup choice. The shared-chat picker remains usable when topics are disabled or provisioning fails. [Telegram bot settings](https://core.telegram.org/bots/api#setmysettings) · [Topic creation and links](https://core.telegram.org/bots/api#createforumtopic)

Persist each project-to-topic binding and reuse it on restart. Carry the destination thread through queued work, the durable outbox, chunked replies, failure notices, and resends, including work submitted from General. Link the directory buttons to the topics. Reuse each project's existing Cake session when first opening its topic. Handle deleted topics and ambiguous creation failures explicitly so recovery preserves the project binding and avoids silently sending work elsewhere.

**Done when** switching between two topics restores the expected project conversations, delayed outputs arrive in their originating topics, and the shared-chat flow passes with topic capability disabled.

### 3. Finish queue feedback and recovery

Give every accepted source message a lightweight receipt, including each member of a coalesced burst. Use a supported reaction when available and a text or edited-status fallback. Maintain one readable queue update per burst. Keep assistant output flowing as it does today. A typing indicator is optional polish after wait reasons and receipts are reliable. [Assistant message delivery decision](adr/003-forward-every-assistant-message.md)

Add contextual withdraw, resume, discard, and details buttons. Make counts match the work acted on. A waiting project should offer withdrawal directly from its status. An interrupted turn stays paused for an explicit choice. Feedback delivery failures must never enqueue a second Cake run.

**Done when** the first-release acceptance test passes, a three-message burst gets three receipts and one coalesced turn, and recovery buttons explain exactly which pending work will run or be discarded.

## Implementation map and verification

| Location | Work |
| --- | --- |
| `internal/bridge/bridge.go` | Start with `handle`, `routeMessage`, `enqueueTask`, `cancelLane`, and `replyTo`. Cover edited messages, scheduler transitions, startup recovery, and delivery retries. |
| `internal/state/state.go` | Extend existing state for topic bindings, pending choices, inline reply buttons, and delivery destinations. Load old state with its sessions, current selection, queues, and unsent replies intact. |
| `internal/telegram/client.go` | Poll callback queries, render buttons, answer callbacks, send to threads, and register commands. Exercise receipts and edited feedback through fake HTTP. |
| `internal/config/config.go`, `cmd/cake-bot`, `examples/config.json`, `README.md` | Document opt-in topics, capability checks, the initial project, migration of command scope, and the single-project and shared-chat paths. |

Use fake Telegram and Cake fixtures for each slice. Exercise single and multiple projects, expired reply bindings, ambiguous aliases, duplicate callbacks, an edited queued message, a failed turn with follow-ups, an interrupted turn, a delayed result after switching projects, and delivery after a restart. Reopen state written by the previous version. Run `just check` from the repository root for the hook tests, Go race tests, vet, and build.

Keep conversation history browsing (`/sessions` and `/back`), group forums, and separate bots per project for a later decision. The first release succeeds when Trav can choose, follow, and stop work across projects entirely within the owner-only private chat.
