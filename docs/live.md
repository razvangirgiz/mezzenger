# Live Messenger

Mezzenger can use the Messenger web session from your browser to talk to the live service. This is an unofficial client, not the Facebook API, and it is built on [go.mau.fi/mautrix-meta](https://pkg.go.dev/go.mau.fi/mautrix-meta). The project and that library are AGPL-3.0.

## Risks

- Unofficial access can break Meta's terms and can lead to a security checkpoint, a forced logout or a restricted account.
- The cookies grant full access to the account. The session file is as sensitive as a password. It is stored with mode `0600`, but it is not encrypted.
- The session can expire at any time. Run `login` again.
- Encryption support depends on the client library. Facebook can change its service at any time and break it.

Use it on an account you are willing to expose to that risk. If that is not acceptable, keep the archive-only mode.

## Log in

```sh
./mezzenger login
```

This opens Chrome, Chromium, Edge or Brave in a separate window. Log in to Facebook there, with a code if it asks for one, and leave the window open. After about ten seconds Mezzenger checks the login, saves it and closes the window:

```
Logged in as Your Name (100000000000000).
Initial page: 113 threads, 42 messages.
Session saved to /Users/you/Library/Application Support/mezzenger/session.json with mode 0600.
```

- The window has its own temporary profile, which is deleted when it closes. Your everyday browser and its logins are not read or changed.
- Mezzenger reads only the cookies `xs`, `c_user` and `datr` of that window, over a private pipe. It never sees your password.
- The window waits 15 minutes. If the archive is already connected to one account, a login to another one is refused.
- A server that was already using a session connects with the new one within a few seconds. After the first login, restart your MCP client.

To revoke access, end the session from Facebook's security and login settings and delete `session.json`.

### Without a browser window

On a computer without a screen or without one of those browsers, copy the cookies yourself:

1. Open a private browser window on any computer, go to <https://www.facebook.com> and log in.
2. Open developer tools, then Application (Storage in Firefox), then Cookies for `https://www.facebook.com`.
3. Put the values of `xs`, `c_user` and `datr` in a JSON file, then `chmod 600` it:

   ```json
   {
     "xs": "the xs value",
     "c_user": "your numeric user id",
     "datr": "the datr value"
   }
   ```

   A cookie header (`xs=...; c_user=...; datr=...`), a Netscape `cookies.txt` export, or a cURL command copied from developer tools are also accepted.

4. Close the private window without logging out: logging out ends the session.
5. Run `./mezzenger login -cookies cookies.json`, then delete the file.

The cookies must come from the site that matches the platform. `facebook` is the default. Cookies from messenger.com need `-platform messenger`.

## What works now

- `login` validates the login and saves `session.json` with mode `0600`.
- `serve` starts the live client when `session.json` exists. The MCP handshake does not wait for it. On the first run it registers an encrypted device in `e2ee.db` (also `0600`), connects the encrypted socket, and appends new text messages from one-to-one chats and groups. Until that socket is up, `archive_overview` says `live: connecting`. When live cannot be used, `send_message` and `mark_read` say why and what to do, quoting the failure recorded in `live-status.json`: an expired session asks for `mezzenger login` (it is not retried until you log in again), a session held by another `serve` process names its pid (send from that server), an unreadable status file says so, and a connect or a retried start says to try again in a few seconds.
- On connect it fetches the joined groups, creates live group chats for them, and stores their participants. It never claims an archive group because the name or participant display names match. The inbox page supplies group titles and participant rows, including admin flags, and replaces a placeholder title such as `Group: Sam Rivers` when Messenger has a real name. A join, leave, promotion, demotion, or a newly joined group updates that roster. `list_group_members` reads it. A group info change also triggers a resync.
- Names: `Unknown`, `username`, `-`, a blank, and (for people and one-to-one chats) a bare number are placeholders. A placeholder never replaces a real name, and renames are checked inside the write, so a real name stored meanwhile wins. A generated group name (`Group: ` plus up to three people) never lists our own account, matched by id (by name only for a participant without one, so someone who shares our name is still listed). It is rebuilt only while every name after `Group: ` belongs to someone stored in that chat; a real title such as `Group trip Bali` or `Group: Weekend` is kept. `repair-names` counts a group as renamed only when its row changed. A person whose profile lookup returns no name is asked again after an hour, doubling up to a day; a failed lookup waits 2 minutes, doubling up to an hour. `mezzenger repair-names` loads the inbox page once over HTTPS (no socket, nothing sent or marked read), stores the names it lists, and rebuilds generated group names.
- Incoming one-to-one messages use an existing thread-key link (for example one the owner confirmed with `link_chat`). Otherwise a new `fb:live:<user id>` chat is created; the sender's display name never claims an archive chat. Group messages use the group JID or thread key.
- Most Messenger groups are not end-to-end encrypted (Lightspeed thread type `GROUP_THREAD`). Their messages never reach the encrypted socket; they arrive on the inbox page and the inbox socket. Those messages (text, admin lines such as "X added Y" as kind `system`, links, and media without a downloadable file) are stored in the group's chat, found by thread key, which is the user part of the `<key>@g.us` JID; the link sets `fb_thread_key`. The Messenger `mid.$...` id is the message id, so the same message is not stored twice and photos keep going through the inbox media path. Encrypted groups (`ENCRYPTED_OVER_WA_GROUP`) and one-to-one threads are left to the encrypted socket. Thread rows move the group's last activity forward (never back), set its snippet, and move last-read forward to Messenger's read watermark, so a group with no stored message yet still sorts by its real activity and only messages after the watermark count as unread. Admin lines ("X added Y") are stored without a sender, never count as unread, and are not mined for proposals. When the thread type is not known yet in this process, a group that is marked encrypted or already holds messages from the encrypted socket is treated as encrypted and gets nothing from Lightspeed, whether it is found by its `<key>@g.us` JID or by a thread key the media path stored. An unnamed group created this way is titled `Group <key>`; that title counts as generated, so a later real or generated name replaces it. A group thread that is not stored yet is created. A joined group that is in neither the inbox page nor a message starts at its creation time when the encrypted client reports one.
- `repair-names` applies the same inbox page, so it also stores the plain group messages and activity the page lists.
- `send_message` sends one approved draft (text, a quoted reply, photos and files, a reaction, an edit or an unsend) to a linked, encrypted one-to-one chat or group. The tool is not registered unless `serve` was started with `-allow-send` or `MEZZENGER_ALLOW_SEND=1`. Save the draft and approve its exact revision through the MCP client or `mezzenger approve-draft`. The approval preview includes the exact numeric thread id or live group address. The sent message is stored locally and returned with its message id.
- If the encrypted socket drops, `serve` redials with backoff (1s, then doubling, capped at 30s). A logged-out, banned, outdated, or expired session stops that loop. A stream another instance took is not cookie expiry. The client tries three reconnects, then reports `replaced by another instance`. A keepalive that has failed for three minutes, or a socket that is still down after the library's own stream restart, is dropped and that same loop dials. The library's automatic reconnect stays off, so only one loop dials. `archive_overview` reports `live_connected`, `live_expired`, `live_stale` and `live_since`.
- Received reactions, edits and unsends update the archive. Reactions are shown by `read_messages` and `get_message`; an edit replaces the text and marks the message edited; an unsend clears it and marks it `unsent`.
- Read receipts from the user's other devices move the local last-read marker. `mark_read` sends a read receipt to Facebook when this server's live session is connected and the conversation is linked to live Messenger (an imported conversation needs a confirmed link), for up to 100 of the latest incoming messages up to the read point. It does not require `-allow-send`. Without a connected live session, it changes only the local archive.
- Live media is downloaded to `media/` next to the session, capped at 25 MB per file. That includes an encrypted photo, a photo album, a view-once image, and a photo or file that arrives on the Messenger inbox socket for a chat that is not encrypted. `get_attachment` returns every file on the message. Images and audio or voice clips come back inline up to 5 MB. Other files come back as a local path and mime type. OCR and transcription are separate, local and off by default ([configuration.md](configuration.md#local-media-indexing)). Archive media has no file because the export only carried a placeholder.
- A live message is acknowledged only after its chat and its row are written (and, for media, its download row). The same holds for reactions, edits and unsends, which arrive as encrypted messages. A write that fails (for example a busy database, or one cut short at shutdown) is never acknowledged; only a message that can never be stored (a reaction or edit without a target, a message without a sender) is acknowledged and logged. Read receipts and group notifications (joined a group, membership changes) are different: the encrypted client acknowledges them before mezzenger handles them, so a failed write there is logged (ids and error only) and that change is lost; it is not resent and does not trigger a redial. A message write is retried three times within about two seconds. If it still fails, no receipt is sent, and the encrypted socket is redialed about 5 seconds later, because the server resends unacknowledged messages only on a new connection; failures before that redial share it, and while writes keep failing the next forced redial waits at least a minute (doubling up to 30 minutes, reset only after an hour without a failed write, so one message that keeps failing does not redial every few seconds while others are stored). A failed name update (sender, contact or chat title) is only logged; the message is still stored and the name is fixed by a later message. To read a resend, whose encryption keys were already used, the encrypted client keeps each decrypted message in `e2ee.db` (table `whatsmeow_event_buffer`) until it is stored. That plaintext sits at rest in `e2ee.db` with the same `0600` permissions as the keys, and is cleared as soon as the message is stored; the remaining row holds only a hash, used to drop duplicates. Rows older than 14 days, including the plaintext of a message that was never stored, are deleted by the library (it checks at most every 12 hours, after a message is handled).
- Every live media download is first written to `media_downloads` (the encrypted message with its media keys, or the inbox file URLs) before the event is acknowledged, so a restart does not lose it. If that write (or the message row) fails, the event is not acknowledged and is resent after the redial described above. The first attempt starts at once; two run at a time. A failure is retried after 30s, 2m, 8m, 32m and 1h, then marked `failed` with the reason after 6 attempts. A 403, 404 or 410 from the media host is marked `expired` right away. A file that cannot be downloaded at all (too large, no media, or decrypted bytes that do not match the message: a bad HMAC or plaintext hash) is `failed` without retries. A ciphertext hash mismatch is retried, since the library treats it as a bad copy on one media host. In a photo album each missing file is judged on its own: the download is only marked `expired` or `failed` early when every missing file failed for good; if one of them only hit a network error, the album stays pending and is retried. An encrypted download is not started while the encrypted socket is down: it does not take one of the two slots and is not counted as an attempt; it is tried again 30 seconds later. The library's own media download warnings are logged with URLs replaced by `<url>`. On start, pending downloads that are due are resumed; one still in backoff waits for its time, and one that was running when the previous process stopped waits up to 3 minutes for its lease to end. A message seen again (a redelivery, or the inbox that is replayed on every start) does not restart its download: a finished one is left alone and files already saved are skipped. Fresher inbox URLs for known files replace the stored ones and start a new attempt for a pending or expired download (an attempt still using the old URLs can then no longer mark it expired); a failed one only keeps the newer URLs and its state. The files of one inbox message can arrive in separate batches; they are merged by position into the stored download, and a file not seen before starts a new attempt for the files still missing, even when the earlier ones were already saved. An attempt that began before such a file arrived does not mark the download finished. A retry, of an inbox or an encrypted message, fetches only the files still missing, so a large album is not refetched from its first file on every attempt. The stored keys and URLs are cleared once the files are saved, and are never logged. `mezzenger retry-media [-expired]` queues failed (and optionally expired) downloads again; the running server picks them up within 30 seconds. A failed or expired download keeps its keys and URLs for 7 days after its last attempt, then they are cleared, and an inbox replay does not store them again; after that `retry-media` (with or without `-expired`) can no longer fetch it, so run it within that window. On shutdown the server first closes the encrypted socket (so nothing more is received), lets event handlers that are still writing finish (up to 5 seconds), then stops running downloads and waits up to 10 seconds for them before releasing the live lock.
- The archive tools keep working when no session exists.

## Linking archive and live conversations

Display names, group titles and participant names are controlled by the other people in the conversation. Mezzenger therefore treats them as hints only. A live sender or group that is not already linked becomes its own `fb:live:` conversation, even when its folded name exactly matches an imported archive conversation.

To combine the histories, use the MCP tool `link_chat` or the terminal command:

```sh
mezzenger link-chat -db /path/to/mezzenger.db -archive <archive-chat-id> -live <live-chat-id>
```

Both flows show the archive and live ids, the names, and the exact destination: the numeric Facebook thread id and/or live group address. Confirm only after checking that destination in Messenger. The terminal flow requires typing `LINK`. The merge moves the live messages, participants, roster, labels, drafts and pending media downloads into the archive conversation, removes the separate live row, and cannot be undone. In a one-to-one chat it also merges the archive person into the exact `fbp:<numeric id>` contact when no other archive person in that chat could be meant.

A chat whose id starts `fb:live:` is authoritative because that id is derived from the live thread key or address. An imported/archive chat with a live association must carry an owner-confirmed link before `send_message` or a Messenger read receipt can use it. Schema v19 clears old automatic associations made by name; new live activity creates a separate live chat, which can then be linked explicitly.

## Session status

`serve` writes `live-status.json` next to the database, mode `0600`. The states are `off`, `connecting`, `connected`, `disconnected` and `expired`. The file includes the pid of the process that owns the live client, and a `heartbeat` time that the owner refreshes about every 15 seconds.

A reader treats `connected` or `connecting` as stale when that pid is not running, when no process holds the live lock, or when `heartbeat` is set and older than 45 seconds. Where the lock holder cannot be read (macOS has no `/proc/locks`), the reader probes the lock with a non-blocking flock and drops it at once: a free lock is stale even with a fresh heartbeat, and a held lock still gets the heartbeat check. A missing heartbeat with a pid that is still running and holds the lock stays `connected`, so an older writer keeps working. `expired` stays `expired` even if the pid is gone. Reading the file does not change it. A clean shutdown writes `disconnected` with detail `shutting down`, and leaves `expired` as it is.

Several `serve` processes can share one data directory. Startup takes an exclusive flock on `live.lock` in that directory. Only the holder opens the Messenger socket. The others serve the archive and retry the lock about every 30 seconds, so one of them takes over if the holder exits. The kernel drops the lock if the holder crashes. A temporary failure while opening the session keeps the lock and retries. A session Facebook rejects is not retried. `archive_overview` on a follower reads `live-status.json` and says `live owned by pid N` when that pid is running and holds the lock. A dead pid, a free lock, or an old heartbeat is `live: stale`.

The file becomes `expired` on a permanent disconnect. That includes a logout, a dead crypto auth token, an outdated client and a temporary ban. The socket does not reconnect after that. Facebook rejecting the saved cookies before the socket starts writes the same state. A stream replaced by another client stays `disconnected` with detail `replaced by another instance`, and the holder tries a few reconnects instead of sticking on `expired`. A plain disconnect does not clear `expired`, and it does not set it. The next successful connection does.

The transition into `expired` is also a `WARN` line on stderr: `WARN live session expired: ...`. It is logged once per transition, through the standard logger, so it shows up even when the live logger is quiet. The same transition shows one desktop notification, through `osascript` on macOS or `notify-send` on Linux; `MEZZENGER_NOTIFY=0` turns it off. Nothing leaves the machine unless the [webhook](webhooks.md) is set to post `live` events.

`archive_overview` returns `live_connected`, `live_expired`, `live_stale`, `live_detail`, `live_since`, `live_status_path`, `newest_age` and, on a follower, `live_owner_pid`. Poll that tool, or read the file. If live startup failed and the server is archive-only, the tool still reads the file. A running session on this process wins over a stale file. A status file whose pid is not running, or whose process is not holding `live.lock`, is not reported as connected. The text says `live: stale`. Expired stays expired, and `live_stale` is also true when that process is gone. `newest_age` is how old the newest stored message is. `last_live_sync`, when present, is the time Mezzenger last recorded data received from a live stream. `work_inbox`, `catch_up` and `feed` report that time with the live state.

### Times with missing messages

The status file also keeps `last_connected` and the last 20 times when live was off and messages can be missing (`gaps`):

- **A new login registers a new encrypted device.** Encrypted messages sent between the old connection and the new one were addressed to the old device, so they are not in the archive. They are still in Messenger. This is recorded from one minute on.
- **The server was stopped, or the computer slept, for an hour or more.** Encrypted messages wait for the device and arrive on the next connection. Older messages of plain groups can be missing, because the inbox page only brings the newest ones.

`get_status` lists the latest of these times. `catch_up`, `work_inbox` and `feed` name the encrypted ones for a week, and say so while live is off, so an agent does not take a missing message for silence. Times before this was recorded are not listed.

## Limits

- Chats that are not end-to-end encrypted on Messenger are read-only. A received file over 25 MB is skipped. An album keeps the first 20 images. Edit history is not kept; only the latest text is stored.
- Plain group history is only what the inbox page and the inbox socket deliver while `serve` runs: usually the newest messages of recently active threads. Older history is not backfilled. Edits and unsends of plain group messages are not applied. A plain group message that is also in an imported Facebook export is stored twice: the export and the inbox use different message ids, and nothing matches them.
- `list_chats` never hides a chat for having no messages or zero activity, but it sorts by activity, so a group still at 0 lands after every dated chat and can fall past the page limit.
- An encrypted message this device cannot decrypt (for example a group message whose sender key never arrived) is not stored; it is logged as `WARN live: encrypted message could not be decrypted` with a running total.
- Group names and membership come from the encrypted client. A group that is not in the joined list, or whose info cannot be fetched, falls back to a name like `Group <id>`. An untitled group uses its topic or participant names once known.
- Groups are never linked to archive groups by folded name or participant overlap. The live group is a separate `fb:live:group:<jid>` chat until the owner confirms the exact live address with `link_chat` or `mezzenger link-chat`.
- Imported media has no file; only live media is downloaded.
- A one-to-one archive chat can be sent to only after the owner links it to a live thread. Live activity first creates a separate `fb:live:<user id>` chat. Groups are separate until linked in the same explicit way.
- The E2EE device is a linked Messenger client. Revoke it from Facebook security settings if you stop using live.
- The session can expire or hit a checkpoint. Run `login` again.

## Test it

1. `mezzenger login`
2. `mezzenger serve` (it starts live when `session.json` exists; pass `-session` to keep the file elsewhere). Add `-allow-send`, or set `MEZZENGER_ALLOW_SEND=1`, before asking it to reply.
3. From another device, send a message to the account. Run `catch_up`; the conversation should appear.
4. Run `list_chats` with `filter=groups`. The joined groups should be there after the connect sync, even before a message arrives.
5. Ask the agent to reply to a chat or group. Sending has to be enabled first. Save the reply and call `send_message` with its id and revision. Approve the recipient and text in the client or terminal.
6. If nothing appears, check stderr for a line starting with `mezzenger: live:` or `live: group sync failed`. Mezzenger's own live warnings are on by default; the messagix and whatsmeow libraries log errors only, because they warn about every Lightspeed field they cannot parse. `MEZZENGER_DEBUG=1` turns on debug logs for both.

## Removing the device

The E2EE registration adds a device to the account, the same way a new Messenger client would. Revoke it from Facebook's security and login settings if you stop using the live client. Deleting `session.json`, `cookies.json` and `e2ee.db` removes the local credentials.
