---
status: accepted
date: 2026-12-06
---
# Store inbound Telegram attachments beside bridge state

## Context and Problem Statement

The bridge rejects non-text messages, but a phone front end needs screenshots,
logs, and PDFs as task inputs. Attachments must be private, size-bounded,
survive a restart while their task is queued, and never create a
path-traversal or token-logging surface.

## Decision Drivers

- One owner, one polling bridge, and no second file-serving service.
- The bot token must never enter a model prompt, a log, or a download error.
- A queued attachment must remain readable until its turn runs, including
  across a bridge restart.
- Cake must be able to read the saved path without widening its sandbox beyond
  the attachment directory.
- The bridge should not interpret file contents; it stores bytes and passes a
  path.
- Orphaned files must not grow without bound.

## Considered Options

1. Pass Telegram `file_id` values to cake and let the model download them. This
   would give the model process the bot token and a new network surface.
2. Put file bytes into the prompt. This spends context on binary data, cannot
   carry large files, and loses the original file.
3. Save files inside the project directory. This pollutes the repository and
   risks committing downloaded content.
4. Save files beside the bridge state and grant cake read-only access to that
   directory. This keeps the token in the bridge, gives the model a stable path,
   and preserves queued work across restart.

## Decision Outcome

Chosen option 4. Inbound documents and the largest available photo rendition
are downloaded to `attachments/` beside `state_path`, with a `0700` directory
and `0600` regular files. Names are generated; the remote path contributes only
a sanitized extension. The prompt begins with
`[telegram attachment: /absolute/path]` followed by the caption when present.

Each queued job records its attachment paths. Destination choices record them
too, so a delayed project selection does not lose the file. The state schema
moves to version 2; older files are backed up before migration, and a newer
schema fails closed. The cake runner passes `--add-dir <attachments>` so the
file is readable inside the existing sandbox policy.

Voice, audio, video, stickers, and other media are rejected with a reply.
Downloads enforce a 10 MB cap before and during transfer. Startup removes
unreferenced regular files older than seven days, but never a file referenced
by pending, active, failed-task, or destination-choice state. Cleanup does not
follow symlinks and does not remove directories or other non-regular entries.

## Consequences

- Good: the bot token never leaves the bridge, and cake receives only a path.
- Good: attachments survive queueing and restart with their jobs.
- Good: a hard size cap and TTL bound disk use.
- Bad: a download blocks the bridge event loop; the cap and the HTTP timeout
  bound the delay.
- Bad: state files from this release cannot be read by earlier versions; the
  schema error tells the operator to upgrade or use a separate `state_path`.
- Bad: attachment files remain on disk until the startup cleanup, including
  files whose destination picker was dismissed.

## Verification

- Telegram client tests cover document/photo decoding, `getFile`, bounded
  downloads, and an error that does not contain the token-bearing URL.
- Bridge tests cover document and photo intake, largest-rendition selection,
  caption prompts, unsupported media, oversize rejection, download failure,
  path traversal, symlinked storage, cleanup references, choice retention, and
  coalesced attachment lists.
- State persistence tests cover attachment references in pending, active, and
  failed jobs.
- Runner tests cover the `--add-dir` argument.

## Non-goals

- Voice, audio, video, stickers, albums, or media-group assembly.
- Sending project files back through Telegram.
- Interpreting, executing, or previewing attachment contents in the bridge.
- A configurable retention period or size cap.
