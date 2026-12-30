# MCP tools

Mezzenger runs a local MCP server over stdin/stdout. It reads a SQLite archive of Messenger conversations and returns bounded results: a compact text block for the model, plus structured content for clients that use it.

## What the agent can and cannot do

- It can read archived conversations, contacts, messages, reactions and group members. It can save tags, notes and facts locally and draft a reply with `suggest_reply`.
- With a live connection, [`mark_read`](#mark_read) can send Facebook read receipts even when message sending is off. `read_messages` leaves the read marker alone.
- It cannot delete a conversation, leave or manage a group, block anyone, or write to a chat that is not end-to-end encrypted on Messenger (those come from the inbox socket, which mezzenger only reads).
- Without a live session it cannot fetch new messages; the archive is as fresh as the last import. With a session, `serve` appends new encrypted messages as they arrive, and it stores photos and files from the inbox socket on chats that are not encrypted.
- Sending messages, quoted replies, files, reactions, edits and unsends requires `-allow-send` or `MEZZENGER_ALLOW_SEND=1`. Each starts as a draft that the user approves by default.
- Both draft sends and read receipts need a live destination. A chat whose id starts with `fb:live:` identifies its own destination. For an imported chat the owner must confirm the exact live thread with `link_chat` or `mezzenger link-chat`. Matching names are never proof.

Without a live session, all message content stays on the machine and the server makes no network requests. With a session, the live client connects to Messenger; messages are decrypted locally and written to the same database.

Imported conversations are read up to their newest message, because the export has no read receipts. `catch_up` therefore reports activity that arrives after the import, not the history itself.

## Read-only local archive

For a local client that only combines search results from existing archives, use

```sh
go build -tags sqlite_fts5 -o mezzenger ./cmd/mezzenger
./mezzenger serve -archive-only -read-only -db /absolute/path/to/mezzenger.db
```

This separate stdio server accepts only these two tools and always includes structured results.

- `search` takes `query`, `match` (`auto`, `words` or `hybrid`), `limit`, `include_context`, `full_text`, `since`, `until` and `timezone`. It reuses existing full-text indexes and local lexical ranking, including previously extracted transcripts, OCR and document text. Hybrid ranking reports `keyword_fallback`. There is no embedding service or media processing.
- For related words in direct text messages, the read-only reader also accepts `concepts` with `match="words"`. Keep the original question in `query` and supply up to 18 groups of 1–16 spelling variants or translations from a local vocabulary. Each form contains 1–40 letters or digits. An example is `[["plată","payment"],["tren","train"]]`. Matching ignores case and diacritics and requires at least one complete word in the message. Distinct concepts and rare matches carry more weight. A chat name can boost a text match. Ranking favors the best matches across concepts and chats. This mode returns up to 50 results without context, attachments or pagination. The reader scans up to 50,000 recent eligible messages or 32 MiB of text, skipping individual messages larger than 64 KiB. It sets `scan_capped` when a scan limit interrupts or skips content, and `has_more` when more matches were ranked than fit in the requested limit.
- `find_contact` takes a `name`, optional `kind: "person"` and `limit`. It returns visible direct chat IDs with `kind: "contact"` and a `has_more` flag. It never uses notes or relationship evidence.

Search is always broad. Both tools exclude private and no-catchup chats even when named. Blocked authors are filtered from group results and context. There are no chat, sender or tag overrides. Local attachment paths are omitted. Each call opens a new SQLite read transaction so aliases, privacy labels and messages share one snapshot. Commits from another process appear on the next call.

Use an existing, trusted, current-schema archive. The process neither opens a live session nor starts any worker. It ignores send, webhook and embedding configuration. It never creates or migrates the database, changes permissions, or updates indexes. A separate importer or live server remains responsible for freshness.

When upgrading from schema 18 to 19, update the writer and the read-only tools together, including `memory-reader`. Open the archive with the new writer first, then reconnect the readers. The migration keeps message history and clears automatic links on imported conversations. Confirm the exact live destination with `link_chat` before using those conversations for live sends or read receipts.

For an active WAL database, keep the existing `-wal` and `-shm` beside it. SQLite opens it with `mode=ro` and `query_only`, reads committed WAL pages and may coordinate reader locks and read marks in shared memory. It does not write database pages or append to the WAL. For a closed, checkpointed archive with no sidecars, each call uses a guarded immutable snapshot to avoid creating files. A lone sidecar, pending rollback journal, symlink in place of a file, incompatible schema, replaced archive or change to a closed file during a read causes an error. Reopen the ordinary writer for recovery and reconnect after replacing the archive.

## Client setup

Claude Desktop, Claude Code and other MCP clients launch the binary and speak JSON-RPC over stdin/stdout.

```json
{
  "mcpServers": {
    "mezzenger": {
      "command": "/absolute/path/to/mezzenger",
      "args": ["-db", "/absolute/path/to/mezzenger.db"]
    }
  }
}
```

The `-db` argument is optional; the default is `mezzenger/mezzenger.db` under the user config directory. Several server processes can share one database. One of them holds `live.lock` and runs the live client. The others read the archive and that client's status, and take the lock if the holder exits.

`serve` starts live when `session.json` exists next to the database and this process gets the lock. The process answers `initialize` and `tools/list` before that connection and the inbox load. Until the socket is up, `archive_overview` says `live: connecting`, and `send_message` returns that same state instead of waiting. Use `-session path` to point elsewhere. `-allow-send` or `MEZZENGER_ALLOW_SEND=1` registers `send_message`. Without a session it serves the archive only. If the encrypted socket drops, serve reconnects with backoff until the session is logged out or expired. A replaced stream is not that expiry. `archive_overview` reports the state, and on a follower it names the pid that owns live.

## Catalog and migration

`tools/list` shows the core tools by default, about half the size of the full list. Start the server with `MEZZENGER_COMPACT_TOOLS=0` or `-compact-tools=false` to list every tool. This setting applies to every client of that server process. It is independent of `-compact-output` and `MEZZENGER_ANSWER_FORMAT`.

| Listed by default | Tools |
| --- | --- |
| Search and read | `search`, `search_by_image`, `read_messages`, `get_message`, `get_media` |
| Browse | `list_chats`, `find_contacts`, `get_contact`, `get_group_info`, `get_status` |
| Inbox | `catch_up`, `work_inbox`, `unread_digest`, `feed`, `summarize_chat`, `mark_read` |
| Drafts | `suggest_reply`, `save_reply_draft`, `list_reply_drafts` |
| Live links | `link_chat` |
| Only with sending enabled | `send_message`, `react_to_message`, `edit_message`, `unsend_message` |

The full list adds the tools that write contact tags, notes, facts, next steps and chat labels, their suggestions and proposals, and the older names `search_messages`, `semantic_search`, `find_contact`, `get_attachment` and `archive_overview`. The server accepts direct calls to every registered name either way, but most assistants only call tools they see in the list, so ask for the full list if you use those. Sending still requires its own opt-in. The flag overrides the environment. Reconnect and refresh client tool definitions after a change. Apply access controls separately at the gateway for both discovery and calls.

### Date filters

`search`, `search_by_image`, `search_messages`, `semantic_search` and `read_messages` use the same bounds, including for nearby messages and later updates.

- `since` is inclusive. A date starts at the first instant of the local day.
- A date-only `until` now **includes that entire day**. The server stops before the next local day, even across daylight saving changes. For one day, pass the same date for both bounds.
- An `until` with a time remains **exclusive**. To keep the old date-only cutoff, change `"until":"2024-10-27"` to `"until":"2024-10-27 00:00"` or use the corresponding RFC3339 timestamp.
- Optional `timezone` is an IANA name such as `Europe/Berlin` or `UTC`. It applies to dates and times without offsets and defaults to the server's time zone. Invalid names return an error. RFC3339 offsets take precedence. Returned times still use the server offset.
- `timezone` also applies to a timestamp in `read_messages.after`, to `catch_up.since` and to `summarize_chat.since` and its calendar-day calculation. Relative hours and cursors keep their original meaning. `mark_read.up_to` is unchanged.

For example, the following `read_messages` window covers 25 hours, from 22:00 UTC on October 26 up to but excluding 23:00 UTC on October 27.

```json
{"chat_id":"sample-chat","since":"2024-10-27","until":"2024-10-27","timezone":"Europe/Berlin"}
```

## Conventions

- Chat ids and message ids are opaque strings. Pass them back exactly as returned.
- Times are ISO 8601 with the offset of the machine running the server (`2026-10-24T18:32:00+03:00`). Tool parameters also accept `2026-10-24 18:30` and `2026-10-24`, interpreted according to the [date filters](#date-filters).
- Cursors are opaque and only valid for the tool that returned them.
- Long message text is shortened with a note like `[+840 chars; get_message chat_id=100005 message_id=mid.123]`. `get_message` returns the full text.
- `from_me` marks the user's own messages; those are shown as `You`.
- `send_message` is absent unless sending was enabled. When it is registered, it returns a `message_id` and stores the sent text locally. It requires approval of the saved revision, a connected session and a linked conversation.

## Workflow

1. `get_status` when the archive may be empty or stale.
2. `work_inbox` to see who likely needs a reply and what next steps are open. Use `catch_up` for unread messages.
3. `triage_inbox` (in the full list) to label recent or unread conversations and propose contact tags. Accept or reject the proposals. It does not send.
4. `feed` when a routine polls for new messages. Keep the returned `next_cursor` and pass it back. The first call, with no cursor, is the latest window.
5. `read_messages` with the returned `chat_id` for the conversation itself. Use `unread_only` to start at the last read point, or `since` for a specific window.
6. `find_contacts` when only a name is known, then `read_messages` or `search` with `chat_id`. `get_contact` for that person's profile: identity, tags, note, facts, open next steps and recent messages. `work_inbox` also shows open next steps. `get_group_info` when the question is who is in a group.
7. `search` to find something said long ago. It returns chat ids and the messages around each match.
8. Use `mark_read` only when the user wants to mark the chat read. This can send read receipts.
9. `suggest_reply` to draft a reply from the conversation and the person's profile. It does not send. Show the draft before anything is sent.
10. `save_reply_draft` to save the chosen text. Call `send_message` with the saved id and revision. The client asks the user to approve the recipient and text. If the client cannot show the dialog, use `mezzenger approve-draft` and call `send_message` again.

When `find_contacts` returns a person without a `chat_id`, pass their `contact_id` to `search` as `sender_id` to see what they wrote in groups.

## Tools

### catch_up

Unread incoming messages after the last read point, newest conversations first. Conversations where you sent the last message are skipped, ignoring replies you unsent. Group events do not affect whether a chat is included or count as unread.

| Parameter | Meaning |
| --- | --- |
| `limit` | Conversations to return, 1-50. Default 15. |
| `hours` | Recent window in hours, a positive integer. Default 24 if neither window parameter is supplied. |
| `since` | Inclusive start of the recent window. Use RFC3339 or a local date/time such as `2026-10-20`. Cannot be combined with `hours`. |

The window separates recent activity from the older backlog; it does not discard older unread messages. The conversation limit is shared and recent chats come first. Total and recent counts include eligible messages beyond the returned page. A recent chat has a `preview` of up to three messages in chronological order; an older-only chat has just its `latest` message. The `latest` and `awaiting_reply` fields are still available on each chat. Media is summarized (for example, `[5 images]`). If the archive knows some files haven't been saved, the preview says `download incomplete`. Use the chat and message IDs printed in the preview to call `get_message` or `get_attachment` for details.

`source.newest_message` and `source.newest_age` come from the whole SQLite archive, independently of `source.live_state` and `source.last_live_sync`. Recent stored messages do not prove a live connection. Use `work_inbox` to find questions that remain open after reading.

To browse beyond 50 conversations, page with `list_chats filter=unread`. Unlike `catch_up`, it includes unread conversations you last replied to.

Example:

```
2 unread chats, 4 messages waiting.

Recent unread (since 2026-10-19T09:00:00+03:00): 2 messages in 1 chat.

- ana  Ana Pop  individual  unread=2  awaiting reply  last=2026-10-20T09:15:00+03:00
  Ana Pop: Am primit factura.  (id m1)
  Ana Pop: Mulțumesc!  (id m2)

Older unread (before 2026-10-19T09:00:00+03:00): 2 messages, including 1 chat with only older messages.
- 200  Transport  group  unread=2  awaiting reply  last=2026-08-20T09:09:00+03:00 — Ana Pop: Ok  (id g2)

Source: local archive. Newest stored message: 2026-10-20T09:15:00+03:00 (15 minutes ago). Live connection status unavailable here.
```

### work_inbox

Returns recent direct conversations that likely need a reply and saved open next steps. Questions and explicit adoption or price requests after your latest outgoing message are candidates, even if you marked the conversation read. Each candidate includes its source message and why it appears. Saved steps can come from any conversation.

`days` is the lookback for reply candidates (default 30, up to 365). `limit` bounds each list (default 20, up to 50). Saved open steps have no lookback. The result includes the same source status as `catch_up`.

### feed

Start without a cursor to get the latest window in chronological order. Save the returned `next_cursor`, even if the window is empty. Subsequent calls return new records in the order the server saved them, so a late message can have an earlier timestamp. The `ts_ms` field remains the message time.

Pass back the same filter and cursor. A timestamp cursor from an older release still works and upgrades to the new format. A message saved after the upgrade is eligible regardless of its timestamp, so a client still using the older cursor can see some messages again. Store the new cursor to continue. The result includes `source.live_state` and the last successful live archive write when known.

| Parameter | Meaning |
| --- | --- |
| `cursor` | `next_cursor` from the previous `feed` result. Omit it to start from the latest messages. |
| `intent` | Only messages with this label. See [Message intent](#message-intent). |
| `limit` | Messages to return, 1-100. Default 50. |

Each message has `chat_id`, `chat_name`, `message_id`, the sender (`sender_id`, `sender_name`, `from_me`), `time`, `ts_ms`, `text`, `kind` and `intent`. `has_more` is true when this page stopped before the newest matching message. Pass `next_cursor` again to continue. The cursor is only valid for `feed`. The intent filter applies to the cursor as well: the next page is the next matching message, not the next message of any kind.

### summarize_chat

A structured extract of one conversation, for the calling agent to summarize. This server has no language model. The extract has the participants and how many messages each sent, the message counts, the unread count, the chat labels, how many messages in the window have each intent, how old the newest message is, the date range, and the most recent messages in the window, oldest first.

When `MEZZENGER_SUMMARIZE_CMD` is unset, the tool stops there. `mode` is `extract` and there is no `summary`. When that variable names a local command, the server writes the extract as JSON to the command's stdin and puts the command's stdout in `summary`. `mode` is then `summary`. The structured fields are still returned. If the command fails, the tool still returns the extract and sets `summary_error`. It does not fail the read.

The command is an executable and arguments split on spaces. It is not a shell. The hook has 20 seconds.

| Parameter | Meaning |
| --- | --- |
| `chat_id` | Required. |
| `days` | Only the last N days, counted from now. Omit for the whole conversation. At most 3650. A larger value is an error. |
| `since` | Only messages at or after this time. When both `days` and `since` are set, the later start wins. |
| `limit` | How many of the newest messages to include, 1-100. Default 20. The counts still cover the whole window. |

### suggest_reply

A draft reply for one conversation, plus the context the draft was built from. The tool does not send. `sent` is false.

The context has the recent messages, oldest first, and the other person's profile when that person is in the archive: name, tags, note, open facts, open next steps, resolved facts, and `last_intent`. `intent` is the label of the newest message from someone else in this chat. `target_message_id` is the message the draft answers. With no `message_id`, that is the newest inbound message, so the two match. A one-to-one chat uses that contact. A group uses the sender of the message being answered, not an arbitrary member. A missing contact is `contact_missing`, and the messages are still returned.

When `MEZZENGER_REPLY_CMD` is unset, `mode` is `no_model`. The draft is a template. It does not copy a stored price, time, or fact into a sentence, because a fact may be an internal note. If the profile already has a number or a detail the intent needs, the template text is blank and `needs_input` is true. If it does not, the template asks or states the gap: a price question with no stored number says `I don't have the price noted.`, a scheduling message with no stored time says `I don't have the time noted.`, an adoption request with no detail says `What are you looking for?`, and other messages say `I've seen your message.`. When a message shown reads as Romanian, the same sentences are in Romanian. Spam gets an empty draft. An empty chat, or a chat with no inbound message, gets an empty draft and `missing` of `conversation` or `inbound`.

When `MEZZENGER_REPLY_CMD` names a local command, the server writes the context JSON to the command's stdin. The command's stdout is either a JSON object `{"drafts":[{"text":"..."}]}` or plain text, which becomes one draft. `mode` is `draft`. The command is an executable and arguments split on spaces. It is not a shell. The hook has 20 seconds. If the command fails, or its JSON has no drafts, the tool still returns the context and the template, and sets `draft_error`. `mode` is then `draft_error`.

A model draft that introduces a number, or a day name, that is not in the message text, the note, or a fact is not returned as text. `ungrounded` is true, `needs_input` is true, `missing` includes `grounding`, and the original wording is in `rejected`. A number matches only the same digit run, so `15` is not grounded by `150`. Message timestamps are not a source for those numbers.

| Parameter | Meaning |
| --- | --- |
| `chat_id` | Required. |
| `message_id` | Draft for this message. Omit to answer the newest inbound message. |
| `limit` | How many recent messages to include, 1-40. Default 20. A longer thread sets `truncated`. An older `message_id` outside that window sets `newer_count` for the messages after it. |

### unread_digest

Every conversation, newest first, in one call. Each row has the unread count, when it was last active, how old that activity is, the chat labels, and a short preview of the latest message. A conversation with nothing unread is included, with `unread` 0. `catch_up` is the shorter list of only the conversations that are waiting.

The totals (`chats`, `messages`, `unread_chats`, `unread_messages`) cover the whole archive. `more` is true when the page stopped before the oldest conversation.

| Parameter | Meaning |
| --- | --- |
| `limit` | Conversations to return, 1-100. Default 50. |
| `contact_tag` | Only conversations involving a person with this contact tag. Lowercased. The totals then cover the matching chats, not the whole archive. |

### list_chats

Browse conversations by the newest activity.

| Parameter | Meaning |
| --- | --- |
| `filter` | `all`, `unread`, `groups` or `individual`. Default `all`. |
| `label` | Only conversations with this local chat tag. Spaces become hyphens. Combined with `filter` and `contact_tag`, every one must match. |
| `contact_tag` | Only conversations involving a person with this contact tag. Lowercased. Combined with `filter` and `label`, every one must match. |
| `limit` | Conversations to return, 1-50. Default 20. |
| `cursor` | From the previous result, for older conversations. |

Each row has the chat id, name, kind, unread count, last activity, the latest message as a snippet, the intent of the newest message, and `labels` when the conversation has any. The text appends the intent in brackets when it is not `other`. `unread_digest` already shows that intent on the preview, and `get_contact` shows `last_intent`.

### list_group_members

Who is in one group. Pass `chat_id` or `name`. A live JID such as `900000000000001@g.us` is accepted as `chat_id`. Matching on `name` ignores case and diacritics. A stored placeholder such as `Group: Sam Rivers` also matches the words after the prefix.

The live session stores a roster when it connects, when the inbox page includes the group's participants, and when someone joins, leaves, or an admin flag changes. That result has `source: roster`. Each person has a display name, a contact id, and `admin` when the roster says they are an admin. A real name is kept. The literal `username` is not used as a name. The numeric id is used when no name is known.

When no roster is stored, the tool lists distinct senders from the archive. `source` is `seen`, and the text says these are seen senders, not the full roster. People who never wrote are missing, and someone who left can still appear.

| Parameter | Meaning |
| --- | --- |
| `chat_id` | Group conversation id, or the live group JID. |
| `name` | Group name, when `chat_id` is not known. |

`count` is the number of people returned. A one-to-one chat is an error. More than one group with that name is an error, and the message asks for `chat_id`.

### set_chat_label

Add a tag to a conversation. The tag lives in this archive only. Nothing is sent to Facebook. Adding the same tag again changes nothing.

The value is lowercased, spaces become hyphens, and only letters, digits, hyphens and underscores are kept. The stored form is at most 32 characters. `Adopters` and `adopters` are the same tag. `hot leads` is stored as `hot-leads`.

| Parameter | Meaning |
| --- | --- |
| `chat_id` | Required. |
| `label` | Required. |

The result lists every tag on the conversation, sorted.

### set_contact_tag

Add a tag to a person. The tag lives in this archive only. Nothing is sent to Facebook. Adding the same tag again changes nothing, including a tag that was accepted from a suggestion: the original source and time stay.

The value is lowercased and the spaces inside it are collapsed. Letters, digits, spaces, hyphens and underscores are kept, including letters with diacritics. Spaces are not turned into hyphens, unlike a chat label. The stored form is at most 32 characters. Suggested tags are `rescue`, `adoptator`, `buyer`, `personal`, `transport` and `furnizor` (Romanian for adopter and supplier are `adoptator` and `furnizor`). Any other tag is allowed. `personal` is not proposed. `buyer` is proposed from `price_question`.

| Parameter | Meaning |
| --- | --- |
| `contact_id` | Required. From `find_contacts`. |
| `tag` | Required. |

The result lists every tag on the person, with `manual` or `suggested_accepted`.

### remove_contact_tag

Remove a person's tag, whatever its source. Removing a tag that is not set changes nothing when the person exists. This does not change a suggestion row. A missing person is an error.

| Parameter | Meaning |
| --- | --- |
| `contact_id` | Required. |
| `tag` | Required. Same folding rules as `set_contact_tag`. |

### set_contact_note

Replace the note on a person. Blank text deletes it. The note is at most 4000 characters. Nothing is sent to Facebook.

| Parameter | Meaning |
| --- | --- |
| `contact_id` | Required. |
| `note` | Required. Blank clears the note. |

### get_contact

One person's profile. The stored name, Facebook id when one is known, aliases, groups, tags, note, facts, open next steps, the 10 most recently closed facts, recent messages, and a few signals: last intent, last contacted, and how many of their messages are unread.

A chat is included when its id is the contact, the contact is a participant or a group member, or they sent a message in it. A group in that list is also returned on its own. An alias is a one-to-one chat title that differs from the stored name. A placeholder such as `username` or the numeric id is not an alias. The Facebook id is the numeric id on a `fbp:` contact, or the thread key of the one-to-one chat whose id is the contact.

Recent messages are the newest ones from their one-to-one chats, plus messages they sent in groups. Up to 8 are returned, oldest first. Up to 100 open facts are returned, next steps first. Tags and the note are the same rows `set_contact_tag` and `set_contact_note` write.

| Parameter | Meaning |
| --- | --- |
| `contact_id` | Required. |

### upsert_contact_fact

Record one fact about a person. The fact stays in this archive. Nothing is sent to Facebook.

`kind` is `asked_about`, `promised`, `next_step` or `detail`. The text is trimmed, internal whitespace is collapsed, and it is stored in one composed Unicode form. The same open contact, kind and text is one row: recording it again returns that row. A resolved fact does not block a new open fact with the same text. Pass `id` to revise an open fact. A resolved fact is not revised.

`source_chat_id` and `source_message_id` are optional and must be set together. The message has to already be in the archive.

| Parameter | Meaning |
| --- | --- |
| `contact_id` | Required. |
| `kind` | Required. |
| `text` | Required. At most 500 characters. |
| `id` | Fact id to revise. Omit to record a fact. |
| `source_chat_id` | Chat of the source message. |
| `source_message_id` | Source message. |

The result has `outcome` of created, unchanged or updated, and the stored fact.

### resolve_next_step

Close one open next step. The row stays on the profile with status `resolved` and drops off `list_open_next_steps`. Closing it again returns `already_resolved` and does not change the time. A fact of another kind is left open. A fact that belongs to someone else is reported as not found.

| Parameter | Meaning |
| --- | --- |
| `contact_id` | Required. |
| `fact_id` | Required. From `get_contact` or `list_open_next_steps`. |

### list_open_next_steps

People who have at least one open next step. The person whose oldest open step was recorded first is first. A detail, a promise or a question does not put someone on this list. Each person includes their open next steps and how many of their messages are unread.

| Parameter | Meaning |
| --- | --- |
| `limit` | People to return, 1-100. Default 50. |

### list_contacts_by_tag

People who have this tag, ordered by name. Each row includes their other tags and the note.

| Parameter | Meaning |
| --- | --- |
| `tag` | Required. |
| `limit` | People to return, 1-100. Default 50. |

### triage_inbox

Scan recent or unread conversations in one pass. Messages that have no intent yet are labeled with the same classifier that runs when a message is stored. Each scanned conversation gets the intent that shows up most often in messages from other people. A tie goes to the earlier label in the classifier order, so spam beats an equal number of price questions. That intent is also rolled up per person, across the scanned conversations they wrote in.

The pass then refreshes proposals with the same rules as `suggest_contact_tags`. `adoption_request` proposes `adoptator`. `price_question` proposes `buyer`. A scheduling thread is reported as `signal=scheduling` and does not propose a tag. Spam messages are not evidence, including a scam that mentions a price or a dog. `personal` is never suggested. A proposal is not a tag. Call `accept_tag_suggestion` or `reject_tag_suggestion` with the returned ids.

Running it again, with no new messages, classifies nothing and does not add a second proposal for the same person and tag. A pending proposal whose evidence changed is updated in place. Accepted and rejected rows stay. The person's own messages are ignored. Nothing is sent to Facebook.

`intents` counts inbound messages in the scan, one row per label that occurred. `scope=unread` with nothing unread returns no proposals.

| Parameter | Meaning |
| --- | --- |
| `scope` | `recent` or `unread`. Default `recent`. `unread` keeps conversations with messages after the last read point. |
| `limit` | Conversations to scan, 1-100. Default 50. |

### suggest_contact_tags

Scan messages sent by other people, and group membership, and store proposals in `contact_tag_suggestions`. A proposal is not a tag. Call `accept_tag_suggestion` or `reject_tag_suggestion` with the returned ids.

The scan reuses the stored message intent. `adoption_request` suggests `adoptator`. `price_question` suggests `buyer`. These folded keywords suggest a tag: `adopt`, `adoptie`, `dog` and `caine` suggest `adoptator`; `rescue` suggests `rescue`; `transport` suggests `transport`; `furnizor` suggests `furnizor`. A group name is checked the same way when the person is a participant or on the roster. `personal` is never suggested. A price question does not suggest `furnizor` unless the text says furnizor. A scheduling message does not suggest a tag. Messages labeled `spam` are not evidence. The person's own messages (`from_me`) and their display name are ignored.

Running it again updates a pending proposal and removes a pending proposal whose evidence is gone. Accepted and rejected rows stay. Nothing is sent to Facebook.

| Parameter | Meaning |
| --- | --- |
| `contact_id` | Scan this person only. Omit to scan every contact. |

### list_tag_suggestions

Pending proposals, highest confidence first. Each row has `id`, the person, the tag, `reason` and `confidence`. Accepted and rejected rows are omitted.

| Parameter | Meaning |
| --- | --- |
| `contact_id` | Optional. |
| `tag` | Optional. |

### accept_tag_suggestion

Mark one proposal, or several, as accepted and make sure the tag exists. Pass `id` or `ids`. An existing tag keeps its source, so a tag set by hand stays `manual`. Accepting an id that is already accepted does nothing further. If any id is missing, none of the batch is applied.

Nothing is sent to Facebook.

| Parameter | Meaning |
| --- | --- |
| `id` | One suggestion id. |
| `ids` | Several suggestion ids. |

### reject_tag_suggestion

Mark one proposal, or several, as rejected. A tag whose source is `suggested_accepted` is removed. A tag set by hand stays. A later `suggest_contact_tags` does not bring a rejected proposal back. A missing id fails the whole batch.

| Parameter | Meaning |
| --- | --- |
| `id` | One suggestion id. |
| `ids` | Several suggestion ids. |

### remove_chat_label

Remove a tag. Removing a tag that is not set changes nothing when the conversation exists. A missing conversation is an error.

| Parameter | Meaning |
| --- | --- |
| `chat_id` | Required. |
| `label` | Required. Same folding rules as `set_chat_label`. |

### read_messages

Read one conversation, oldest message first. Each message shows its id (`(id …)` in the text), which `get_message`, quoted replies and reactions take. The newest page is returned first; the cursor walks backwards. `after` or `oldest_first` read forward instead.

| Parameter | Meaning |
| --- | --- |
| `chat_id` | Required. From `catch_up`, `list_chats` or `find_contacts`. |
| `limit` | Messages to return, 1-100. Default 30. |
| `cursor` | Older messages than the previous page. |
| `since` | Only messages at or after this time. With `unread_only`, the later start wins. |
| `until` / `timezone` | Inclusive end date or exclusive timestamp, optional IANA zone. See [date filters](#date-filters). |
| `unread_only` | Start at the conversation's last read point. |
| `intent` | Only messages with this label. See [Message intent](#message-intent). |
| `after` | Read forward: messages after this `message_id`, or after a `newer_cursor`. Oldest first; `newer_cursor` continues. Not with `cursor`. |
| `oldest_first` | With `since`: the first page after that time instead of the newest. |

Group events ("X added Y", "You pinned a message") have no sender and are shown as `[group event]`, not as someone called unknown. They do not count as unread.

The header carries the resolved name, kind, unread count and last read time. The footer carries the next cursor, or states that no older messages exist. If the window is large, the newest `limit` messages are returned and the cursor pages back through it.

### search

Unified hybrid search: combines IDF-weighted lexical search and recency-weighted semantic embeddings via RRF across message text, photo OCR, document text, and voice transcripts, with nearby conversation context (`±2` messages for the top 5 hits) and later updates on the same subject.

Natural queries can expand terms locally across Romanian, French and English.
Exact phrases, codes and cursors stay lexical. Action and object matches help
distinguish an event from a general discussion about the same place. Repeated
words count once for topic coverage. Strong neural matches keep their relevance
when the answer uses different words or another language. The offline hash
model uses word overlap only. Explicit requests for a voice message can also
search up to 12 transcript-only candidates using the same neural query vector
and filters. A match in both searches contributes a single semantic score.

If both the query and the best direct match contain a question mark, the immediate
reply may follow it as `matched=context`. This requires context to be enabled
and no sender, intent or tag filter. Check the reply before using it as evidence.

Broad searches exclude messages by private authors in groups as well as private
direct chats. Literal pagination applies exclusions before selecting a page.
The legacy search tools use the same visibility rules.

| Parameter | Meaning |
| --- | --- |
| `query` | Required. Question, topic, phrase, quoted literal, or indexed photo message id with `match=image`. |
| `match` | `auto` (default: hybrid for natural queries, exact words for quoted literals/codes/cursors), `hybrid`, `words`, or [`image`](#search_by_image). |
| `include_context` | Include nearby context windows and later updates on the same subject for the top 5 hits. Default `true`. |
| `chat_id` | Single chat id, unambiguous contact/group name, or array of up to 10 chat ids/names. |
| `from` / `sender_id` | Only messages from `'me'`, a `contact_id`, or an unambiguous person name. |
| `tag` | Only conversations involving a person with this contact tag (leading `#` optional). |
| `intent` | Only messages with this intent label. |
| `since` / `until` / `timezone` | Inclusive start, inclusive end date or exclusive timestamp, optional IANA zone. See [date filters](#date-filters). |
| `before` / `cursor` | Pagination cursor from a previous `words` search. |
| `limit` | Matches to return, 1-50. Default 20. |
| `full_text` | Return uncut message, OCR, document, and transcript text instead of compact excerpts. |

Chats tagged `#private` are excluded from broad searches unless explicitly named via `chat_id` or `from`. Chats tagged `#no-catchup` are excluded from broad searches unless named in the query (their names are reported when matches are omitted).

### search_by_image

To find another copy or similar photos from an indexed message, call `search` with the following arguments. This also works when a client exposes only the older `search` schema with string fields `query` and `match`, provided the server has been updated.

```json
{"match":"image","query":"sample-message"}
```

The equivalent `search_by_image` call is `{"message_id":"sample-message"}`. The server uses the saved visual vector and hash without opening attachment files. It excludes the source message from matches. The index stores one orientation hash, so a rotated copy can be easier to find with an external image.

- For an ambiguous id, set `image_chat_id` to the exact source chat id. For an album use `image_ordinal`, the zero-based attachment ordinal. The default is the first photo. Check `get_status` if it is pending or unavailable.
- Use `chat_id`, `from` or `sender_id`, `tag` and [date filters](#date-filters) to narrow results. A source from a `#private` chat or private sender requires `chat_id` limited to that same chat. `image_chat_id` alone never grants access. Broad searches omit private chats, private senders and `#no-catchup` matches. A sender filter alone does not open a private chat.
- Use `mode` on `search_by_image` or `image_mode` on `search`. Options are `auto` (exact first, then similar), `exact` or `similar` (broader). Default limit 10, maximum 30. `include_context` adds nearby messages for up to five results by default. Use `full_text` for uncut text. Image searches have no pagination, intent filter or later updates.
- For an external image, only `search_by_image` accepts `data_base64` (5 MiB decoded) or `file_path` (absolute path, 25 MiB, trusted local clients only). Supply one source per call. For files inside the archive, including `media/`, migrate to a message id. Remote and indexed searches omit local attachment paths. Gateways should remove `file_path` from discovery, reject it on calls and set `_meta["mezzenger/remote_client"]=true` themselves when bridging to stdio.

`MEZZENGER_VISUAL_INDEX=local` enables background indexing with the local [`vision-embed`](../contrib/vision-embed) helper (macOS). `get_status` describes index coverage. Tool discovery is separate. If the tool is missing, compare the server's `tools/list` with the gateway allowlist and the client's cached catalog. Recheck the connector's registered schemas after upgrading.

### search_messages

Search the text of every message (plus locally extracted OCR, document, and transcript text). Every word must appear; case and diacritics are ignored (`factura` matches `Factură`, `brasov` matches `Brașov`). Words shorter than three characters are matched as substrings too. Accepts a single `chat_id` (or contact/group name) or an array of up to 10 chats, plus `from`, `tag`, `before`, and `full_text`.

| Parameter | Meaning |
| --- | --- |
| `query` | Required. One or more words. |
| `chat_id` | Restrict to one conversation. |
| `sender_id` | Only messages from this contact id, from `find_contacts`. |
| `since` | Messages at or after this time. |
| `until` / `timezone` | Inclusive end date or exclusive timestamp, optional IANA zone. See [date filters](#date-filters). |
| `intent` | Only messages with this label. See [Message intent](#message-intent). |
| `cursor` | Cursor from a previous result, for older matches. |
| `limit` | Matches to return, 1-50. Default 20. |

Results are newest first, with the chat name, chat id, sender and a shortened message. When more matches exist, the result carries a cursor for the next page. Messages that share a timestamp are still paged exactly, because the cursor carries the message id as well.

### semantic_search

Find messages that are close in meaning to a query. Each non-empty message gets a vector in `message_embeddings`. The index is built on demand, newest messages first, 256 messages per call. `pending` says how many messages are still waiting. Call again to continue. The scan over stored vectors is linear, which is the right size for one person's archive. A search limited to one chat seeks the `(model, chat_id)` index instead of reading every vector. When the index is already caught up, the call does not count the remaining rows. The text says when the model is the offline hash, which is word overlap and not a language model. There is no cursor. At 50 matches the text says to narrow the query.

When a local command or loopback HTTP embedder is configured, the server can also process the backlog in the background. Automatic HTTP indexing accepts only localhost or a loopback address and refuses redirects. An explicitly requested search can still send text to a configured external endpoint. Use only a trusted embedder.

The default embedder is `local-hash-v1`, an offline hash of folded words, word pairs and character trigrams. It needs no model file and no network. The same text always produces the same vector. It is not a neural embedding. Messages that share distinctive words score higher. Common words are dropped so they do not glue unrelated messages together.

An external embedder is optional:

| Variable | Meaning |
| --- | --- |
| `MEZZENGER_EMBED` | `off` disables vectors. `semantic_search` uses lexical search. |
| `MEZZENGER_EMBED_CMD` | Local program. Stdin is `{"texts":["..."]}`. Stdout is `{"vectors":[[0.1, 0.2]]}`. The value is an executable and arguments split on spaces. |
| `MEZZENGER_EMBED_URL` | OpenAI-compatible embeddings URL, for a model running on this machine. |
| `MEZZENGER_EMBED_MODEL` | Model name sent to that URL. Default `local`. |
| `MEZZENGER_EMBED_API_KEY` | Optional bearer token for that URL. |

When both a command and a URL are set, the command is used. Changing the embedder starts a new index. Old vectors are left in the table and ignored. Editing or unsending a message drops its vector so the next search rebuilds it.

If the embedder is disabled, or a call to it fails, the tool does not fail. `backend` is `fts5` when this binary has the trigram index and `folded` otherwise, and `fallback` says why. A search that succeeds with no hits stays on `backend: embeddings` and does not switch to lexical results.

| Parameter | Meaning |
| --- | --- |
| `query` | Required. A description of the message you want. |
| `chat_id` | Restrict to one conversation. |
| `sender_id` | Only messages from this contact id. |
| `since` | Messages at or after this time. |
| `until` / `timezone` | Inclusive end date or exclusive timestamp, optional IANA zone. See [date filters](#date-filters). |
| `limit` | Matches to return, 1-50. Default 20. |
| `min_score` | Drop matches below this cosine similarity. Default 0.2. A negative value keeps every positive score. |

Each hit has the chat, the message, and `score` when the backend is `embeddings`.

### Message intent

Every stored message has one of six labels: `adoption_request`, `price_question`, `transport`, `scheduling`, `spam`, `other`. The vocabulary, in English and Romanian, comes from pet rescue and pet transport, where Mezzenger was first used; in other archives most messages are `other`. The default classifier is a keyword list. It runs when a message is stored, when it is edited, and once for older rows that have no label yet. It does not call a model and it does not use the network. Romanian and English adoption openers are included, such as "mă interesează un câine", "caut un cățel" and "the dog still available". "când pot veni" is scheduling. A bare word like "câine" is not enough, so an update that only mentions the dog stays `other`. Diacritics are folded before the match. Changing the list does not relabel messages that already have an intent.

The first match wins, in this order: spam, then adoption, then price, then transport, then scheduling, otherwise other. "click here" beats "adopt". "adopt" beats "how much" and "tomorrow". Diacritics are folded, so "Cât costă" and "factura" are price questions, and "La ce oră" and "vineri" are scheduling. Unsends are stored as `other`.

`read_messages`, `search_messages` and `feed` take an `intent` parameter. An unknown value is an error and lists the six labels. An empty value keeps every message. List text appends the label in brackets when it is not `other`. `get_message` prints `intent=` on the header for every label, including `other`.

A different classifier can replace the keyword list behind the `Classifier` interface in `internal/intent`. Labels outside the six names are stored as `other`.

### find_contacts

Find a person or group by name, known alias, saved description or relationship. The full catalog also provides the alias `find_contact`. Names ignore case and diacritics and support Romanian inflections and diminutives.

| Parameter | Meaning |
| --- | --- |
| `name` or `query` | Full or partial name, description or relationship. Required unless a tag is supplied. |
| `kind` | `any`, `person` (also `contact`) or `group`. |
| `tag` | Filter profiles by a saved tag. |
| `limit` | Maximum profiles and maximum mentions, each 1–25. Default 10. |

Each profile in `matches` includes `contact_id`, `kind`, matching `evidence` and an available direct `chat_id`. Use `contact_id` as `sender_id` in `search_messages` for someone who writes only in groups. Multiple people may share a name. Inspect their IDs before choosing one.

For a query such as `soțul lui Camille`, the tool also checks saved notes, open facts and statements by matching speakers in Romanian, French and English. Unverified `mentions` identify the speaker or profile through `anchor_contact_id` and cite their evidence. They may lack a name. A mention supplies no recipient ID. Private and muted sources are excluded.

When `search_chat_ids` is present, read-only search follows the confirmed direct threads of that same numeric identity automatically. Results retain the original chat and message IDs. Reading an individual conversation and selecting a recipient keep the specified chat. Matching names alone never join histories.

### get_message

Return one message in full, including reactions and the latest edit. When a media file was downloaded, the result also has `media`: `path`, `mime`, `kind`, `filename` and `size`. The path is the file on disk. A message with several files keeps `media` as the first one and lists the rest in `attachments` and in the text. A row whose file is gone still returns that path and mime, with `missing: true`, and the text says the file is missing. A media message with no downloaded file does not fail the read: the text ends with a line `no media file is stored: <status>`, where the status is the same one `get_attachment` gives: `download pending`, `download pending, will retry (attempt N failed: <reason>)`, `download failed: <reason>` (an expired link reads `download failed: media link expired: …`), `downloaded, but no file is recorded`, `from the Facebook export, which has no media files`, or that no download was recorded for an older live message. Reasons never contain media URLs. When some files of a message are saved and the download of the others is still pending or failed (part of a photo album), the saved files are returned as usual, `download_status` says `N file(s) saved, others missing: <status>` with the same statuses, and the text ends with `media download incomplete: <that>`.

This server does not OCR images and does not transcribe audio. A caller that can view images or transcribe audio uses the path, the mime type, or the bytes from `get_attachment`.

| Parameter | Meaning |
| --- | --- |
| `chat_id` | Required. |
| `message_id` | Required. From `read_messages` or `search_messages`. |

### get_media and get_attachment

Open stored media for one message or a batch (`message_ids`, up to 8):

- **Images & stickers:** resized JPEG views (`detail="standard"`: up to 1024px / 110 KB; `detail="high"`: up to 2048px / 1.5 MB shared evenly across up to 4 unique messages) with EXIF orientation correction, alpha flattened on white, and scrolling-screenshot strip tiling. Photo albums return every image.
- **Videos:** up to 6 evenly spaced frames tiled into a JPEG contact sheet via `ffmpeg`.
- **Documents (PDF, DOCX, XLSX, PPTX, ODT/ODS/ODP, HTML, CSV, JSON, MD, TXT):** bounded text extraction wrapped in untrusted-data markers (`<<<document_text ... >>>`), supporting `pages` ranges (e.g. `1`, `2-4`, `5-`), plus a rendered JPEG of the requested PDF page via `pdftoppm` / Quick Look.
- **Audio & voice notes:** returns cached or on-demand local Whisper transcript (`MEZZENGER_TRANSCRIBE=local`), or raw inline audio up to 5 MB when no transcript exists.

`chat_id` is optional when `message_id` uniquely identifies a message.

| Parameter | Meaning |
| --- | --- |
| `chat_id` | Optional conversation id or contact/group name when `message_id` is unique. |
| `message_id` | Single message id. |
| `message_ids` | Array of up to 8 `<message_id>` or `<chat_id>/<message_id>` entries (at most 4 unique messages with `detail="high"`). |
| `detail` | `standard` (default) or `high`. |
| `pages` | 1-based page/slide/part range for a single document (e.g. `2-4`). |
| `language` | Optional language hint (e.g. `ro`, `en`) for on-demand local transcription. |

### archive_overview and get_status

Counts, date range, unread totals, database path and size, search/embedding/OCR/document/transcription index coverage, and live session state. No parameters. `get_status` is an alias for `archive_overview`.

### Output format and local media indexing environment

- `MEZZENGER_ANSWER_FORMAT=auto` (default): automatically strips `outputSchema` and duplicate `structuredContent` JSON for known AI assistant clients (Claude, Codex, Cursor, ChatGPT, Gemini CLI, Hermes, OpenClaw, Antigravity, Windsurf, OpenCode, Cline) while preserving full structured JSON for programmatic clients and tests. Set `text` or `full` to override.
- `MEZZENGER_OCR=local`: background OCR on downloaded photos (Apple Vision on macOS, `tesseract` fallback), searchable via `search`, `search_messages`, and `semantic_search`. Off by default.
- `MEZZENGER_INDEX_DOCUMENTS=local`: background text extraction on downloaded PDF/Office/ODF/text documents. Off by default.
- `MEZZENGER_TRANSCRIBE=local`: background and on-demand local transcription for voice notes via `whisper-cli` + `ffmpeg` (`MEZZENGER_WHISPER_MODEL` overrides the model path). Off by default.

`webhook` is `off`, or where new live messages are posted and which events, as this process's environment sets it. `webhook_posted`, `webhook_failed` and `webhook_waiting` count the outbox, `webhook_last_ok` is the last delivery, and `webhook_last_error` is the last failure when it is newer than that. See [webhooks.md](webhooks.md).

`live_connected` and `live_expired` say whether the encrypted session is up or has to be logged in again. `live_stale` is true when that file cannot be trusted: the recorded pid is not running, no process holds the live lock, the heartbeat is older than 45 seconds, or the file cannot be parsed. `live_since` is when the recorded state started. `live_detail` is the reason. `newest_age` is how old the newest stored message is, for example `3 days ago`. `live_status_path` is `live-status.json` next to the database.

With no session file the text says `live: not configured`. Before the socket is up it says `live: connecting`. After a drop it says `live: disconnected` until the backoff loop brings it back. A permanent disconnect, including a logout, a dead crypto auth token, an outdated client or a temporary ban, says `live: expired` and does not reconnect. A stream another instance took says `replaced by another instance` and is not expired. The same file is written when Facebook rejects the saved cookies before the socket starts, so an archive-only process still shows `expired` while the process holds the live lock. A follower reads the file and adds `live owned by pid N` when that pid is running and holds the lock. If the process has exited, the lock is free, or the heartbeat is older than 45 seconds, the text says `live: stale` and `live_connected` is false. An expired session stays `live: expired` in that case, with `live_stale` also true. A running session on this process wins over a stale file. A file that cannot be parsed says `live: unreadable`. The transition into expired also prints one `WARN` line on stderr. Nothing is sent off the machine, unless the webhook posts `live` events ([webhooks.md](webhooks.md)).

When the archive is empty the text says so explicitly, which is the signal to stop looking and tell the user that nothing has been imported.

### mark_read

Advance the local read marker. With a connected live session and a linked chat, this also sends read receipts to Facebook **even without `-allow-send`**. Imported chats need a confirmed link. Offline calls only update the archive.

| Parameter | Meaning |
| --- | --- |
| `chat_id` | Required. |
| `up_to` | Inclusive cutoff. Defaults to the newest message and cannot exceed it. Use RFC3339 or server-local time. A date alone means midnight at the start of that day. |

The server checks the latest 100 incoming messages through the cutoff, excluding system events and unsent messages. Only encrypted Messenger message IDs qualify. Group receipts use one call per author. A missing group address or unidentified author stops the send. Retrying can resend receipts.

- `up_to` and `up_to_ms` give the local read position. It never moves backwards, even if a receipt fails. `unread` counts remaining unread messages.
- `receipt_sent` is true if at least one receipt went out. In that case `receipt_up_to` and `receipt_up_to_ms` give the cutoff used for this call. An earlier offline read through 11:00 cannot extend a receipt requested through 10:00.
- `receipt_error` reports a failure. If a group send stops partway through, both `receipt_sent` and `receipt_error` are set.

### link_chat

Merge a separate live conversation into the imported/archive conversation it really continues. Both ids are required and the kinds must match. The archive side must not already be linked; the live side must carry a Messenger thread key or live group address.

| Parameter | Meaning |
| --- | --- |
| `archive_chat_id` | Required. The imported conversation to keep. |
| `live_chat_id` | Required. The separate live conversation to merge into it. |

This is a local database edit; nothing is sent to Facebook. It is destructive and has no undo: messages, participants, group roster, labels, drafts and pending media downloads move from the live chat into the archive chat, and the live chat row is removed. For a one-to-one chat, the archive person (`p:...`) is merged into the exact live person (`fbp:<numeric id>`) when no other archive person in that chat could be meant; the old id stays as an alias.

The client first shows an approval prompt with both names, both chat ids, the exact live destination (the numeric Facebook thread id and/or live group address), and a warning that display names and participant names are not proof. Approve only after checking that destination in Messenger. Approval is bound to that exact pair and destination. A client without an approval dialog cannot confirm it; use the terminal command printed in the error, for example `mezzenger link-chat -db /path/to/mezzenger.db -archive fb:archive:ana -live fb:live:222`, which asks again before merging.

A confirmed archive conversation can be sent to like a live conversation. An imported conversation with an unconfirmed old link cannot: live messages stay in their own `fb:live:` chat until the owner links them explicitly.

### save_reply_draft and list_reply_drafts

Save a message draft for `chat_id`: `text` (up to 4,000 characters), optionally `reply_to_message_id` (a quoted reply to that message) and `attachment_paths` (absolute paths, at most 10 files of 25 MB each; together at most 100 MB). Nothing is sent. Files are checked when saved: photos (JPEG, PNG, GIF, WebP), videos (MP4, MOV), audio (MP3, M4A, AAC, OGG, WAV) and PDF are accepted by their content, not their name; hidden files, files in hidden folders, symlinks into those, the keychain and mezzenger's own folder (except `media/`, so a received photo can be forwarded) are refused. Each file's size and SHA-256 are stored with the draft.

Only trusted local clients may attach files from this host. A gateway must set `mezzenger/remote_client` in the tool call metadata for remote callers. They cannot use host paths or send drafts with local files. When the gateway requires fresh approval it takes precedence over saved approval and unattended mode. Unattended attempts do not create user approval.

The result is the approval preview, `draft_id` and `revision`, and a small JPEG thumbnail of each attached photo. The preview names the chat, says whether it is a group and how many other people will see it (from the stored group roster, or a lower bound from who has written there), quotes the message being replied to with its sender and time, the exact text, and each file's name, type, size, dimensions and hash. To edit, send the same chat id with the current `draft_id` and `revision`: the whole draft is replaced, the revision goes up and any approval is cleared. A draft expires 24 hours after its revision was saved; save it again to renew it. `list_reply_drafts` reopens unfinished drafts of every kind, or one draft by id with its delivery state and Messenger message ids.

Only messages that came over encrypted Messenger can be quoted, reacted to, edited or unsent. Export history has locally derived ids, and chats that are not end-to-end encrypted (inbox-socket groups) cannot be written to.

### react_to_message, edit_message and unsend_message

Registered with sending. Each one saves a draft and returns the preview; nothing goes to Messenger until `send_message`.

| Tool | Parameters | What it drafts |
| --- | --- | --- |
| `react_to_message` | `chat_id`, `message_id`, `emoji` | One emoji, for example ❤️ or 👍. An empty `emoji` removes your reaction. Letters, digits and spaces are refused. |
| `edit_message` | `chat_id`, `message_id`, `text` | New text for one of your own messages. Messenger accepts edits for about 15 minutes after sending. |
| `unsend_message` | `chat_id`, `message_id` | Unsending one of your own messages for everyone. |

### send_message

Available when the server starts with `-allow-send` or `MEZZENGER_ALLOW_SEND=1`. It sends a saved draft for a message, quoted reply, file, reaction, edit or unsend. Send `draft_id` and `revision`. A client with [form elicitation](https://modelcontextprotocol.io/specification/2025-11-25/client/elicitation) shows the same preview as the draft for approval, including the exact numeric Facebook thread id or live group address when the conversation is linked. If the client does not have that interface, the user can approve the same revision in a terminal using the server's database:

    mezzenger approve-draft -db /path/to/mezzenger.db -id 7 -revision 1

After approval, retry `send_message` with that draft id and revision. Approval applies to one exact revision and live recipient. A successful call returns the Messenger message id (and `message_ids` when text and files went out as several messages). Repeating a successful call returns its receipt and sends nothing. When delivery is uncertain or the server stopped during a send, the draft stays visible and is never sent again on its own; the error says how many parts were accepted. Check the conversation in Messenger before deciding whether to send it again.

How a draft goes out: the text first (carrying the quote), then each file as its own message, which is how the Messenger apps send an album. Every file is read again, compared with the size and hash the user approved, and uploaded before the first message goes out, so a changed file or a failed upload sends nothing. Each message gets its Messenger id before sending, stored with the claim, and the sent messages, reactions, edits and unsends are written to the archive.

The approval is the user's answer to the prompt: accept with `approve` true, or accept with no content (some clients, such as Hermes Agent, send that when the user presses Approve). `approve: false`, decline or cancel keep the draft unsent. A client that cannot ask anyone, such as a scheduled job, gets "not confirmed".

Send limits, checked before the prompt and again just before the send:

- **Groups are allowed** and the preview says so and how many people will see it. A live group chat (`fb:live:group:<jid>`, whose id is its Messenger address) is written to directly. An archive group can be written to only after the owner confirms its exact live address with `link_chat`; an unconfirmed match is refused, because it could be a different group with the same name. `MEZZENGER_SEND_GROUPS=off` refuses every group; `MEZZENGER_SEND_ALLOW_GROUPS` (comma-separated chat ids) allows only those groups. `save_reply_draft` warns when it saves a draft for a refused group.
- **At most 10 Messenger messages in any hour** (messages, reactions, edits and unsends together; a draft with text and four photos counts five), counted from the archive so a restart does not reset it. A draft larger than the limit is refused with that explanation. `MEZZENGER_SEND_MAX_PER_HOUR` changes the number (a whole number of at least 1; anything else stops `serve`).
- **Reactions are approved like messages.** `MEZZENGER_REACT_WITHOUT_APPROVAL=1` skips the prompt for reaction drafts only; they are still drafts, rate limited and journaled (`approved_via: policy`). Client approval only (below) wins over it.
- **Client approval only**: with `-send-client-approval-only` or `MEZZENGER_SEND_CLIENT_APPROVAL_ONLY=1`, approvals stored by `mezzenger approve-draft` are ignored and every send asks the user in the client. Use it when an agent with a terminal could run `approve-draft` itself.
- **Send without approval** (opt-in, off by default): with `-send-without-approval` or `MEZZENGER_SEND_WITHOUT_APPROVAL=1`, `send_message` sends every saved draft (message, files, reaction, edit, unsend) without asking. Meant for one trusted client that cannot answer prompts (for example a remote connector behind a gateway). Drafts and previews, group rules, the hourly limit, the 24-hour expiry, send-at-most-once and the journal (`approved_via: policy`) still apply; the tool descriptions and server instructions tell the agent to send only what the user asked for. Client approval only wins over it.
- **Expiry**: a revision older than 24 hours is refused; save it again.
- **Journal**: every write that reached Messenger, or may have, is appended to `sent-messages.jsonl` beside the database (`0600`): time, outcome (`sent` or `uncertain`), action, draft id and revision, chat id, recipient name, chat kind, how many other people see it, exact text, quoted message, target message, emoji, files (name, path, type, size, SHA-256), message ids, and how it was approved: `client` (the user answered the prompt in this call), `stored` (an approval saved earlier, by `approve-draft` or by a client prompt whose send was not attempted or hit the limit; with client-approval-only every send is `client`) or `policy` (a reaction with the opt-out above, or any write on a server started with `-send-without-approval`). A send that was never attempted is not written. The draft rows in the archive stay the source of truth.

An older mezzenger binary that shares the archive can only send plain text drafts. Every other draft keeps its text out of the column that binary reads, so it refuses them instead of sending part of them.

## Result shape

Read tools return a single text content block for the model plus structured content with the same fields. Some clients pass both to the model, which costs the tokens twice. With `-compact-output` or `MEZZENGER_COMPACT_OUTPUT=1`, tools are listed without output schemas and each result is the text only, which carries the chat ids, message ids and cursors needed to continue (about half to a third of the size). Errors are returned as tool errors (`isError: true`) with a sentence that says what to do next, for example:

```
chat_id "nope" not found; use find_contacts or list_chats to get a valid one
```

## Limits

- `catch_up` and `list_chats` return at most 50 conversations per call. A `label` and a `contact_tag` on `list_chats` are combined with `filter`: every one must match.
- `unread_digest` returns at most 100 conversations per call, newest first, including conversations with no unread messages. Without `contact_tag` the totals cover the whole archive. With `contact_tag` the totals cover the matching chats.
- Chat labels are local tags (`set_chat_label`, `remove_chat_label`). They are not sent to Facebook. A label is at most 32 characters after spaces become hyphens.
- Contact tags and notes (`set_contact_tag`, `remove_contact_tag`, `set_contact_note`) are stored on the person, in this archive only. A suggestion from `suggest_contact_tags` or `triage_inbox` is not a tag until `accept_tag_suggestion`. `triage_inbox` scans at most 100 conversations and does not send.
- Contact facts (`upsert_contact_fact`, `resolve_next_step`) are stored on the person, in this archive only. `get_contact` returns them with the tags and the note. `list_open_next_steps` lists people with an open next step. A fact is not extracted from messages on its own.
- `feed` returns at most 100 messages per call. Keep `next_cursor` between polls. A call with no cursor returns the latest window, not the start of the archive.
- `summarize_chat` includes at most 100 messages. The counts cover the whole window. Without `MEZZENGER_SUMMARIZE_CMD` the result is the extract, not prose.
- `suggest_reply` includes at most 40 messages. It does not send. Without `MEZZENGER_REPLY_CMD` the draft is a template marked `no_model`, and it does not invent a price, a time, or a promise.
- `read_messages` returns at most 100 messages per call, and stops earlier when a page would exceed about 12,000 runes of message text. The cursor still reaches the rest.
- `search_messages` returns at most 50 matches per call; pass the returned cursor for older matches. An `intent` value narrows the page to that label.
- Message intent is one of `adoption_request`, `price_question`, `transport`, `scheduling`, `spam`, `other`. It is filled when the message is stored. See [Message intent](#message-intent).
- `semantic_search` returns at most 50 matches per call. With the offline embedder the whole archive is indexed on the first call; an external embedder (`MEZZENGER_EMBED_CMD` or `_URL`) embeds at most 256 missing messages per call. Vectors are kept in memory between calls and reloaded when the stored vectors change. With `MEZZENGER_EMBED=off`, or when the embedder errors, the result is lexical.
- `find_contacts` returns at most 25 matches per call.
- Per-message text in lists is capped at 1200 runes for conversations, 300 for search results and 160 for snippets. `get_message` is not capped.
- `send_message` sends one draft per call: text and up to 10 files, a reaction, an edit or an unsend. It works for encrypted one-to-one chats and groups linked to live.
- Received reactions, edits and unsends are applied; received media is downloaded and served by `get_attachment`, including every image in a photo album and photos that arrive on a non-encrypted inbox thread. Images and audio or voice clips up to 5 MB are inline.
- Live media that arrived while a build without the download queue was running, and whose one download failed, has no file and no saved keys: it cannot be fetched again. `mezzenger retry-media` lists those messages by chat and day.
- Groups and one-to-one archive chats are never linked to live threads by display-name or participant-name matches. The live thread starts as a separate `fb:live:` chat; `link_chat` merges it only after explicit owner confirmation. An archive chat that was never linked cannot be sent to.
- Archive media has no file; only live media is downloaded, up to 25 MB per file and 20 images per album. `get_attachment` inlines images and audio or voice clips up to 5 MB.
- Live session expiry is recorded in `live-status.json` next to the database and reported by `archive_overview` (`live_connected`, `live_expired`, `live_since`). Nothing is sent off the machine, unless the webhook posts `live` events. See [Session status](live.md#session-status).

## Identity, media and fact proposals

- **Merged identities.** A person known by an archive id (`p:name`) and a live id (`fbp:<id>`) is merged into the live id when the owner explicitly confirms the one-to-one archive/live chat link and no other archive person in that chat could be meant. The old id stays as an alias in `contact_aliases`: `get_contact` accepts either id and lists `merged_ids`. Later writes under the old id land on the merged contact. It is idempotent and moves messages, reactions, participants, group rosters, tags, notes, facts and suggestions without dropping rows. Links made automatically by older versions are not trusted: schema v19 clears their thread key/JID unless the chat id itself is authoritative live state, so the owner confirms the exact live destination before sending.
- **One-to-one threads stored as groups.** Older live builds stored some one-to-one Messenger threads as `fb:live:group:<id>@g.us` group chats with only that person on the roster. Live sync now skips those threads, and the migration folds each one into the person's one-to-one chat (the archive chat with that thread key, or a new `fb:live:<id>` chat). A real group stored twice, once by thread key and once by JID, is merged into one chat. No message is lost.
- **Media.** `read_messages`, `get_message`, `search_messages`, `feed`, `unread_digest`, `summarize_chat` and `get_contact` describe media as type, mime, image dimensions, size, filename and local path instead of `[media]`. `catch_up` gives only the media type and counts. The detailed views say when no file is stored; archive media never has a file. Media keys and CDN URLs are kept only in the download queue until the file is saved, then cleared. `get_media` is an alias of `get_attachment`.
- **Unread.** `get_contact` counts unread messages per conversation the same way `list_chats` and `unread_digest` do.
- **Fact proposals.** Every new live message runs the local rules: tag suggestions for the sender and fact proposals (`asked_about` for an inbound question about a dog, adoption, transport, price or time; `promised` for something I said I would do; `next_step`). Proposals live in `contact_fact_proposals` and never become facts until `accept_fact_proposal`. A rejected proposal is not proposed again. Nothing is sent to Facebook and no model is called.
