# Adapt a project for Telegram

A project can behave differently when cake is driven through Telegram while
keeping its normal local CLI workflows. This approach was exercised in
`book-agent` and confirmed during hands-on Telegram use.
It is opt-in: adding a project to the bridge configuration does not install
instructions in that project.

## How it works

1. cake-bot sets `CAKE_INTERACTION_CHANNEL=telegram` in every cake child,
   including resumed conversations. It replaces any inherited channel value.
2. A project `UserPromptSubmit` hook checks that marker and returns JSON with
   `additional_context`.
3. Cake adds that text as developer context before sending the prompt to the
   model. The project's existing system prompt, AGENTS.md, tools, skills, model
   configuration, and sandbox settings remain in place.

The environment marker is a bridge convention, not a built-in cake flag or an
instruction visible to the model by itself. The hook supplies the instructions.
Without the marker, the example hook emits nothing. The hook is registered for
the project, so it also runs on local CLI invocations; when its files are valid
it is inert locally, but `fail_closed` blocks the turn if Python or
`telegram.md` is missing or broken. Use `UserPromptSubmit`, rather than only
session creation, so instruction edits apply to the next turn of an existing
conversation.

## Install in a project

Requires Python 3 available on the bridge process's PATH. The
`cake-bot project add -hook` command checks for `python3` before writing
configuration. The bridge must include the channel-marker change (commit
`63181f1` or later); restart an older running bridge after installing the
updated executable.

From the target project's root, copy these example files, replacing
`/path/to/cake-bot` with the location of this repository:

```sh
mkdir -p .cake/hooks
cp /path/to/cake-bot/examples/interaction-context/interaction_context.py .cake/hooks/
cp /path/to/cake-bot/examples/interaction-context/telegram.md .cake/hooks/
```

If the project is already configured in cake-bot, `cake-bot project add -hook`
does the copy, registers the hook, and runs `cake trust` instead. It preserves
an existing `telegram.md` and merges into an existing `hooks.json`; review and
tune the Markdown afterward. The manual steps below remain useful when
inspecting or adapting an installation.

The Python command invokes the hook directly, so it does not need executable
permissions. The Markdown instructions are resolved beside the hook script.

If the project has no `.cake/hooks.json`, copy the example:

```sh
cp /path/to/cake-bot/examples/interaction-context/hooks.json .cake/hooks.json
```

**If a hook file already exists, merge the `UserPromptSubmit` entry into its
`hooks` object. Do not overwrite existing events or commands.** If that event
already exists, append the example entry to its array. Register the command
once; global and project hook files are additive.

The full example registration is:

```json
{
  "version": 1,
  "hooks": {
    "UserPromptSubmit": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "python3 .cake/hooks/interaction_context.py",
            "timeout": 5,
            "fail_closed": true
          }
        ]
      }
    ]
  }
}
```

`fail_closed` stops the request if the hook fails, instead of silently running
without the intended context. Hook commands are trusted host-side executables,
not model-sandboxed tools; keep this hook limited to reading its instructions
and emitting JSON.

## Trust the project

Every regular file under `.cake/` is authority-bearing project configuration,
and cake records the trusted snapshot per project root. A fresh clone is
untrusted, and adding or editing `.cake/hooks.json`, `.cake/hooks/telegram.md`,
or any other file under `.cake/` invalidates the previous record. Trust is not
per-hook: the whole project snapshot changes.

From the target project root, after copying the hook files and after every
edit to `telegram.md`, run:

```sh
cake trust
cake trust --status
```

`cake trust` records the current snapshot. `cake trust --status` reports
`not_required`, `trusted`, `untrusted`, `changed`, or `invalid`; the JSON form
includes `invalid_reason` for a malformed or unsafe trust record. Use
`cake trust --status --json` for the authority files and changed paths. Run it
before trying the hook from Telegram so the next turn can load the new context.

Cake fails closed with exit status 3 when the project snapshot is untrusted:

```text
Error: Project configuration requires trust before it can be used:
  .cake/hooks.json

Run `cake trust` to review and trust this snapshot.
```

After a hook edit, the same exit status reports the changed file instead:

```text
Error: Project configuration changed since it was trusted:
  modified: .cake/hooks/telegram.md

Run `cake trust` again to review the new snapshot.
```

cake-bot does not pass `--trust-project` or set `CAKE_TRUST_PROJECT=1`, so a
trusted snapshot must exist on disk. Updating the hook or its Markdown needs
no bridge restart because cake reads the files on the next turn, but it does
need another `cake trust`; otherwise the next Telegram turn fails with that
diagnostic instead of silently skipping the hook.

## Adapt the project instructions

Edit `.cake/hooks/telegram.md` for the project's actual workflows. The example
covers concise responses, public URLs, no desktop GUI handoffs, honest treatment
of local files, and text-only delivery. These are behavior preferences, not a
technical prohibition on opening a browser.

Add an explicit exception to the project's `AGENTS.md` so existing workflow
guides that say “open the browser” do not conflict:

```markdown
## Interaction channel

When the current invocation's hook context identifies Telegram, the user is
remote. Follow that context instead of desktop/browser handoffs in this file
or routed guides: return URLs in chat, keep replies concise, and do not open
the host GUI. A generated local page is not automatically accessible remotely.
Preserve all existing verification, authorization, and data-handling rules.
Ordinary local CLI invocations retain the desktop workflows.
```

In `book-agent`, this means returning Goodreads/StoryGraph links, using an
existing `--print` option for download URLs, and using existing `--no-open`
options when local page generation is requested. Another project should name
its own supported commands and alternatives, rather than copy book-specific
flags or invent them.

Avoid replacing the system prompt just to add channel behavior. A custom system
prompt replaces cake's built-in prompt and is saved at session creation; its
later edits do not update resumed sessions. Hook context is additive and read
on each invocation. If moving existing Telegram advice out of a system prompt,
preserve the project's unrelated role instructions. Old sessions retain their
original system prompt, but receive the current hook context on the next turn.
If old instructions still conflict, `/new` creates a fresh session.

## Verify without model calls

From the target project root, run:

```sh
printf '%s\n' '{"hook_event_name":"UserPromptSubmit","session_id":"test"}' |
  env CAKE_INTERACTION_CHANNEL=telegram python3 .cake/hooks/interaction_context.py
```

Expect exactly one JSON object containing `additional_context` and your remote
instructions. Repeat with a different session ID to represent a resumed turn;
the instructions should still be emitted. These direct checks test the hook,
not cake's complete invocation path.

Check the local path:

```sh
printf '%s\n' '{"hook_event_name":"UserPromptSubmit","session_id":"test"}' |
  env -u CAKE_INTERACTION_CHANNEL python3 .cake/hooks/interaction_context.py
```

Expect no stdout and exit status zero. Unknown channels should also emit
nothing. Invalid input, missing instructions, and empty instructions should
fail rather than silently omit Telegram context.

`cake-bot doctor` also reports `hook:<alias>`, `trust:<alias>`, and `python3`
for an installed hook. It validates the version and basic entry shape of
`.cake/hooks.json` and `.cake/hooks.local.json`, reports an empty or missing
script or Markdown file as an error when the hook is registered, and notes a
registration without `fail_closed`. An unregistered optional hook, including a
partial file set, is a warning. Untrusted, changed, and invalid trust records
fail the report. The `python3` check uses the invoking shell's PATH; confirm the
service PATH separately (see `docs/service.md`). Pass `-run-hooks` to execute an
installed hook with a sample `UserPromptSubmit` event and verify that it emits
`additional_context`; this runs project code and is not the default.

## Try it from Telegram

Ensure the project is in the bridge's `projects` map, restarting the bridge if
you changed that configuration. Then select `/project your-alias` while idle.
No `/new` is needed just to activate this hook. Changing the hook or its
Markdown does not require restarting the bridge, but it does require rerunning
`cake trust` in the project root; the next cake invocation reads both.

Try a task that normally opens a browser. Check that the reply contains the
useful URL and no desktop application launches. Follow up using “the same
item” to check conversation continuity. Ask about a local page to check that
it is not presented as a phone-accessible link. Also confirm that necessary
errors or caveats are not lost in the shorter replies.

These are real tasks and consume the configured model's normal quota. Do not
include a model/profile/reasoning override merely to test the channel. Keep
initial tasks small and read-only. Local CLI verification should have the
marker unset; avoid placing it in your global shell configuration.

The book-agent pilot returned browser links, preserved context on follow-ups,
and explained local-page limitations. Its first answers were wordier than
needed. Adding “lead with the URL; omit unnecessary browser explanations and
follow-up offers” reduced the next resumed answer to a label and link. Tune
against actual replies rather than assuming a word limit alone is sufficient.

## Disable or troubleshoot

- Remove only this hook registration to disable the behavior, leaving other
  hooks intact. Remove the matching AGENTS.md exception when retiring it.
- If remote behavior is absent, verify the updated bridge is running, the
  selected project's working directory is correct, and the direct hook command
  succeeds. The environment variable alone does not change model behavior.
- If startup fails, check Python availability, the hook path, valid JSON, and
  the presence of the sibling `telegram.md`. Keep stdout exclusively for the
  JSON response; diagnostics belong on stderr.
- If cake exits with status 3, run `cake trust --status --json` in the project
  root, then `cake trust`. The status output names the changed authority file;
  editing `.cake/hooks/telegram.md` and adding `.cake/hooks.json` both change
  the snapshot. A bridge restart does not replace a missing trust record.
- A current turn is unaffected by files edited after it started. Test on the
  next message. Hook edits should not require clearing conversation history.
- This hook does not add file delivery, remote hosting, new approval flows, or
  enforced GUI restrictions. Those would be separate features.
