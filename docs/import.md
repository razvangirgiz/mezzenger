# Importing a Facebook export

Mezzenger reads the JSON archive produced by Facebook's "Download your information" tool. There is no login and no scraping.

## Get the archive

1. Open Facebook settings, then "Your Facebook information", then "Download your information".
2. Select Messages, choose JSON, and download the archive.
3. Unzip it and pass Mezzenger the folder that contains `messages`, its `messages` folder, or `your_activity_across_facebook/messages`.

```sh
./mezzenger init -dir ~/Downloads/facebook-yourname/your_activity_across_facebook
```

`init` imports, prints what it found, and prints a ready-to-paste MCP client configuration. `import` does the same without the configuration. Running either command again on a newer export updates the archive in place.

## Which participant are you

The export records `sender_name` for every message but does not say which participant owns the archive. Mezzenger counts how many threads each participant appears in and uses a unique maximum, which is normally you. If several names tie, or detection picks the wrong person, pass your name exactly as it appears in Messenger:

```sh
./mezzenger import -dir ~/Downloads/facebook-yourname -me "Sam Rivers"
```

If the name is not a participant in any thread, the import stops before writing anything.

## What is imported

- Threads from `inbox`, `archived_threads`, `message_requests` and `filtered_threads`, including `message_1.json`, `message_2.json`, ... and the older single `message.json` layout.
- Every message with a timestamp: text, and a kind for photos, videos, audio, GIFs, stickers, files, links, calls, unsent messages and system messages.
- Participants, so a contact can be resolved to a one-to-one chat.
- Names, titles and message text, including repair of the double-encoded text found in export files (`Bun\u00c4\u0083` becomes `Bună`).

Message order comes from the timestamps, not from the chunk files.

## Per-conversation JSON archive

The importer also reads a folder of one JSON file per conversation, the shape written by some Messenger export tools:

```json
{
  "participants": ["Sam Rivers", "Ana Pop"],
  "threadName": "Ana Pop_1",
  "messages": [
    {
      "senderName": "Ana Pop",
      "text": "Bună",
      "timestamp": 1690000000000,
      "type": "text",
      "isUnsent": false,
      "media": [],
      "reactions": []
    }
  ]
}
```

- `timestamp` is in milliseconds. `type` is one of `text`, `link`, `media` or `placeholder`; a placeholder or `isUnsent` message becomes kind `unsent`.
- Chat id: `fb:archive:<number>` from the `_<number>` suffix of the filename, or a slug of the filename when there is no suffix.
- Chat name: the other participant for a two-person thread, `threadName` for a group.
- A thread with a group type or more than two participants becomes a group chat; its title and participants are kept.
- Reactions are stored for both formats. A media message keeps the kind `media`, so the agent knows something was attached, but the export has no file or usable URI to store.
- Empty threads are skipped. The owner is detected from participant frequency, the same way as for the official export.

## Identity rules

The export has no thread ids and no message ids, so Mezzenger derives them.

- Chat id: `fb:<thread_path>`, for example `fb:inbox/ana_123`. `thread_path` is read from the export and falls back to the folder path.
- Message id: `<timestamp_ms>-<sender slug>`, with `-2`, `-3` appended when one sender wrote several messages in the same millisecond. If that suffix is another sender's id, the extra message is stored with a `#` marker (`1000-ana-2#2`) so it is not overwritten. `Ana Pop` becomes `ana-pop`, `Ștefan` becomes `stefan`, and non-Latin names keep their letters.
- Contact id: `p:<sender slug>`.

These ids are stable for unchanged messages, which is what makes re-import update instead of duplicate. An edited message keeps its id and gets new text. A deleted message stays in the local archive because the export does not say that it was deleted. Two people with the same display name share a contact id; the export has no better identifier.

## Read state

The export contains no read receipts. Imported history is marked read up to the newest message, so the first `catch_up` shows new activity rather than years of old messages. `mark_read` and future syncs move the marker forward.

## Re-importing

`import` is idempotent. Run it after a new export and:

- existing messages keep their ids and update their text and kind;
- an explicit unsend clears the saved text, and re-importing older history does not restore it;
- a plain snapshot does not override a revision (edit or unsend) already received live;
- new messages are added;
- conversations and contacts are updated;
- a message that disappeared from the export is not removed locally.

A wrong `-me` can be corrected by running the import again: the same message ids are updated with the right `from_me` flag.

## Privacy

The archive is private messages in plain text. Mezzenger creates the database with mode `0600`. The importer makes no network requests; a live session is separate and does use the network. Delete the downloaded export after importing if you do not need it, and keep backups of the database private. Any MCP client configured with the server can read the whole archive.

## Limits

- Imported attachment files are not copied or exposed; the export has no usable file. Only the message kind is stored.
- Reactions are imported. Edit and deletion history is not in the export; live edits replace the text and live unsends mark the message `unsent`.
- Live behavior is documented in [live.md](live.md).
- Thread ids derived from folder paths change if Facebook renames a thread folder between exports; a chat can then appear twice. This is a property of the export, not of the importer.
