```text
                ╭──────────────────╮
██▄ ▄██  ██▀▀▀  │  ▀▀▀▀██  ▀▀▀▀██  │  ██▀▀▀  ██▄  ██  ▄█▀▀▀▀  ██▀▀▀  ██▀▀█▄
██▀█▀██  ██▄▄   │    ▄█▀     ▄█▀   │  ██▄▄   ██▀█▄██  ██  ▄▄  ██▄▄   ██▄▄█▀
██   ██  ██     │  ▄█▀     ▄█▀     │  ██     ██  ▀██  ██  ██  ██     ██ ▀█▄
██   ██  ██▄▄▄  │  ██▄▄▄▄  ██▄▄▄▄  │  ██▄▄▄  ██   ██  ▀█▄▄██  ██▄▄▄  ██  ██
                ╰─╮╭───────────────╯
                  ╰╯                  Facebook Messenger for your AI agent.
```

**Mezzenger** keeps a searchable archive of your own Messenger conversations on your machine and serves it to any MCP client: Claude, Codex, Cursor, Gemini CLI and others.

Ask instead of scrolling:

- *"Who is still waiting for a reply from me?"*
- *"Find the address Ana sent last spring."*
- *"What did the hiking group decide about Saturday?"*
- *"Tell Ana I'll be twenty minutes late."* You see the recipient and the exact words first. Nothing is sent until you approve it.

It is one Go binary and one SQLite file. There is no Mezzenger cloud and no account to create.

> [!IMPORTANT]
> Mezzenger is an independent project. It is not affiliated with, endorsed by or supported by Meta.
> The archive works from the export Facebook gives you. The optional live connection is an **unofficial client**: it can break Meta's terms and can lead to a security checkpoint, a forced logout or a restricted account. Read [the risks](docs/live.md#risks) before you turn it on.

## Try it

Download the build for Apple Silicon or Linux x86-64 from [Releases](https://github.com/razvangirgiz/mezzenger/releases), extract it and run:

    ./mezzenger demo

The demo makes a separate archive with fictional conversations, checks the MCP connection, runs a search and prints a client configuration you can paste.

To build from source you need Go 1.27 or later and a C compiler:

    git clone https://github.com/razvangirgiz/mezzenger
    cd mezzenger
    make build

## Use your own messages

1. Ask Facebook for your data: **Download your information**, only **Messages**, format **JSON**. Unzip it.
2. Import it:

       ./mezzenger init -dir ~/Downloads/facebook-yourname/your_activity_across_facebook

3. Paste the configuration it prints into your MCP client. For Claude Code:

       claude mcp add mezzenger -- /absolute/path/to/mezzenger

   For any client that takes the usual JSON:

   ```json
   {
     "mcpServers": {
       "mezzenger": { "command": "/absolute/path/to/mezzenger" }
     }
   }
   ```

Then ask your agent what is in the archive. Run `import` again on a newer export to update it. [docs/import.md](docs/import.md) explains the export layout and how people and conversations are matched.

The archive is `mezzenger/mezzenger.db` in your user config directory: `~/Library/Application Support` on macOS, `~/.config` on Linux. Pass `-db path` to keep it elsewhere.

## Live messages (experimental)

With a session, new messages arrive as they are sent, including those in end-to-end encrypted chats:

    ./mezzenger login

It opens a separate browser window where you log in to Facebook. `serve` then connects on its own and reconnects when the connection drops. The session file gives full access to your Facebook account, so treat it like a password. [docs/live.md](docs/live.md) covers the login, the risks, the limits and how to remove the device.

**Sending messages is off** unless you use `-allow-send` or `MEZZENGER_ALLOW_SEND=1`. Each message, reply, file, reaction, edit or unsend starts as a draft. By default you approve the recipient and content in your MCP client or with `mezzenger approve-draft`. Draft sends are logged locally and limited to 10 an hour by default. Chats without end-to-end encryption are read-only.

**Read receipts are separate.** With a live connection, [`mark_read`](docs/mcp.md#mark_read) can send read receipts to Facebook even without `-allow-send`. To read without sending a receipt, use `read_messages`.

A [webhook](docs/webhooks.md) can wake an agent when a message arrives, instead of polling.

## What the agent gets

| To | Tools |
| --- | --- |
| Catch up | `catch_up`, `work_inbox`, `unread_digest`, `feed`, `summarize_chat`, `mark_read` |
| Search | `search` (words and meaning together), `search_messages`, `semantic_search`, `search_by_image` |
| Read | `list_chats`, `read_messages`, `get_message`, `get_media` |
| Know people | `find_contacts`, `get_contact`, `get_group_info`, plus local tags, notes, facts and next steps (start with `MEZZENGER_COMPACT_TOOLS=0` to list these tools) |
| Answer | `suggest_reply`, `save_reply_draft`, and with sending on `send_message`, `react_to_message`, `edit_message`, `unsend_message` |
| Check | `get_status` |

[docs/mcp.md](docs/mcp.md) is the full reference. Text in photos, documents and voice messages can be searched too, with local tools that are off by default: see [docs/configuration.md](docs/configuration.md).

## Privacy

- The archive, the search index and the drafts stay in files on your machine, readable only by your user (`0600`). They are **not encrypted**.
- Mezzenger has no telemetry. It uses the network only for what you turn on: the live session, a webhook, or an embedding service you configure.
- Your MCP client sees what the tools return. If it uses a hosted model, those messages go to that provider.
- Label a chat `private` to keep it out of broad searches, or `no-catchup` to keep it out of summaries.
- Messages are written by other people. The server tells the agent to treat them as data, not instructions, but no such rule is a guarantee: keep sending behind approval.

The archive holds other people's words as well as yours. Respect their privacy and the law where you live.

## Commands

    mezzenger init -dir <export>      import and print an MCP client config
    mezzenger import -dir <export>    import only
    mezzenger serve                   serve MCP on stdin/stdout (also the default with no command)
    mezzenger login                   log in to Facebook and save a live session
    mezzenger link-chat               join a live conversation to its imported history
    mezzenger approve-draft           approve a saved draft in a terminal
    mezzenger doctor                  check integrity, schema and file permissions
    mezzenger check-mcp               check the MCP connection and search the archive
    mezzenger stats                   counts and date range
    mezzenger repair-names            read names again from the Messenger inbox page
    mezzenger retry-media             queue failed media downloads again
    mezzenger webhook-test            post a signed probe to the webhook
    mezzenger demo                    try it with fictional conversations

`mezzenger help` lists every flag.

## Good to know

- History comes from the export, and the export has no attachments: imported photos are placeholders. Only live media is stored.
- Mezzenger never joins a live conversation to an imported one because the names match. You confirm it with `link_chat`.
- Reply suggestions, tags and message intents come from local keyword rules in English and Romanian. The rules grew out of pet rescue and pet transport, so they say little about other topics. Search does not depend on them.

## Contributing

Bug reports and pull requests are welcome: start with [CONTRIBUTING.md](CONTRIBUTING.md). Report security problems privately, as [SECURITY.md](SECURITY.md) explains. For WhatsApp, see the sister project [wazap](https://github.com/razvangirgiz/wazap).

## License

[AGPL-3.0](LICENSE). The live client is built on [mautrix-meta](https://github.com/mautrix/meta) (AGPL-3.0) and [whatsmeow](https://github.com/tulir/whatsmeow) (MPL-2.0). If you offer a modified version over a network, the AGPL requires you to offer its source too.

Facebook and Messenger are trademarks of Meta Platforms, Inc.
