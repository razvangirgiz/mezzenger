# Changelog

## Unreleased

- `mark_read` now warns that it can send read receipts even without `-allow-send`. Receipts respect `up_to` even if you read further offline. Group receipts are sent per author, and the result distinguishes a skipped receipt from a failed or partially completed send.

## 0.8.0 (2026-12-22)

- `mezzenger login` opens a separate browser window where you log in to Facebook. Copying cookies by hand is no longer needed; `-cookies` still works.
- A running server connects with a new login by itself. Restarting the MCP client is only needed after the first login.
- A desktop notification appears once when the live session expires. `MEZZENGER_NOTIFY=0` turns it off.
- `login` refuses an account other than the one the archive is already connected to.
- `get_status` lists the times when live was off and messages can be missing. `catch_up`, `work_inbox` and `feed` say when encrypted messages were lost to a new login, and when live has been off, so an agent does not report silence instead.

## 0.7.0 (2026-12-22)

- `tools/list` shows the 20 core tools by default (24 with sending enabled), about half the size of the full list. This hides the tools for tags, notes, facts and chat labels, and the older tool names. Set `MEZZENGER_COMPACT_TOOLS=0` if you use them. Direct calls work as before.
- `search` is faster: the word search runs while the model reads the query, vectors are compared on several cores, and a new message no longer reloads every stored vector.
- When `MEZZENGER_EMBED_URL` is on this machine, the first tool used after five minutes wakes the model in the background. The first search after a pause no longer has to wait for it to load, unless that search is the first call.
- On Linux, `get_status` could rarely call a working live session stale while other programs were taking and releasing file locks.
- Building from source needs Go 1.27 or later.
- mautrix-meta v0.2612.0 brings upstream fixes for registering an encrypted device and for group messages that some accounts did not receive.

## 0.6.0 (2026-12-21)

The first public release. Earlier versions were private, and their notes are kept here for reference.

- `login` expects cookies from facebook.com by default. Pass `-platform messenger` for cookies from messenger.com. Saved sessions are not affected.
- The offline templates of `suggest_reply` are in English, and in Romanian when the conversation is.
- Conversations are linked to live threads only after you confirm the exact destination with `link_chat` or `mezzenger link-chat`. Schema 19 clears links that older versions made by name. Update every binary that opens the archive, `memory-reader` included.
- `contrib/vision-embed` holds the source of the macOS helper that `search_by_image` needs.
- Dependencies and the Go toolchain are updated for known vulnerabilities.

## 0.5.0 (2026-12-19)

- Local image search, multilingual retrieval and a restricted read-only archive server.
- The `memory-reader` helper for local cross-platform search.
- Visibility rules apply before ranking, and withdrawn media no longer resurfaces through message tools.

## 0.4.1 (2026-11-19)

- Webhook posts are signed the [Standard Webhooks](https://www.standardwebhooks.com) way. This breaks receivers written for 0.4.0: `X-Mezzenger-Signature` and `X-Mezzenger-Delivery` are gone.
- `401`, `403` and `404` pause delivery and keep the events.

## 0.4.0 (2026-11-19)

- Outbound webhook for new live messages, with an outbox and retries.

## 0.3.0 (2026-11-09)

- `work_inbox`, feed checkpoints in save order, and live status in the inbox tools.
- Sending requires approval of a saved draft's exact recipient and revision.
- `demo` and `check-mcp`.
