# Configuration

Everything here is optional. Flags belong to `mezzenger serve`; variables go in the server's environment, which for a stdio server is the `env` block of the MCP client config. A variable set to `1` turns its option on.

## Sending

Draft sending is off by default. These settings control [drafts](mcp.md#send_message). [Read receipts](mcp.md#mark_read) can still go to Facebook when live is connected.

| Variable | Flag | Meaning |
| --- | --- | --- |
| `MEZZENGER_ALLOW_SEND` | `-allow-send` | Enable sending drafts, including reactions, edits and unsends. |
| `MEZZENGER_SEND_CLIENT_APPROVAL_ONLY` | `-send-client-approval-only` | Accept approval only through the MCP client, not from `mezzenger approve-draft`. |
| `MEZZENGER_SEND_WITHOUT_APPROVAL` | `-send-without-approval` | Send drafts without asking. Only for one trusted client that cannot show a prompt: whatever drives that client can then write to anyone in your archive. |
| `MEZZENGER_REACT_WITHOUT_APPROVAL` | | Send reactions without asking. |
| `MEZZENGER_SEND_MAX_PER_HOUR` | | Messages allowed in any hour. Default 10. |
| `MEZZENGER_SEND_GROUPS` | | `off` refuses every group chat. |
| `MEZZENGER_SEND_ALLOW_GROUPS` | | Comma-separated chat ids: only these groups can be written to. |

## Output

| Variable | Flag | Meaning |
| --- | --- | --- |
| `MEZZENGER_COMPACT_TOOLS` | `-compact-tools` | On by default: `tools/list` shows the [core tools](mcp.md#catalog-and-migration). `MEZZENGER_COMPACT_TOOLS=0` or `-compact-tools=false` lists every tool, including tags, notes, labels and facts. |
| `MEZZENGER_COMPACT_OUTPUT` | `-compact-output` | Return each result once, as text, without the duplicate JSON. |
| `MEZZENGER_ANSWER_FORMAT` | | `auto` (default: text for assistant clients, JSON for the rest), `text` or `full`. |
| `MEZZENGER_NOTIFY` | | `0` turns off the desktop notification shown once when the live session expires. |
| `MEZZENGER_DEBUG` | | Any value turns on debug logs for the live client. They can contain message text. |

## Local media indexing

All of it is off by default and runs on this machine. Set a variable to `local` to turn it on.

| Variable | Needs | Meaning |
| --- | --- | --- |
| `MEZZENGER_OCR` | macOS, or `tesseract` | Text in photos. `MEZZENGER_OCR_LANGS` sets the tesseract languages, for example `eng+ron`. |
| `MEZZENGER_INDEX_DOCUMENTS` | | Text of PDF, Office, OpenDocument and plain text files. |
| `MEZZENGER_TRANSCRIBE` | `whisper-cli`, `ffmpeg`, a ggml model | Voice messages. `MEZZENGER_WHISPER_MODEL` is a path or a file name. Models are looked for in `models/` beside the database, then in `~/.wazap/models`, shared with [wazap](https://github.com/razvangirgiz/wazap). |
| `MEZZENGER_VISUAL_INDEX` | macOS, [`vision-embed`](../contrib/vision-embed) | `search_by_image`. `MEZZENGER_VISION_EMBED_BIN` is the helper's path when it is not on `PATH` or in `~/.local/bin`. |

## Semantic search and drafting

`MEZZENGER_SUMMARIZE_CMD` names a local command. `summarize_chat` writes a JSON extract to its stdin and returns its stdout as prose. Leave it unset and the tool returns the extract: participants, counts, the date range, and the recent messages. The command is an executable plus arguments split on spaces, not a shell line.

`MEZZENGER_REPLY_CMD` names a local command. `suggest_reply` writes one conversation's recent messages and the contact profile as JSON to its stdin. The command writes drafts to stdout, either plain text or `{"drafts":[{"text":"..."}]}`. Leave it unset and the tool still returns that context, with a template marked `no_model`. The template does not invent a price, a time, or a promise. A draft that adds a number or a day the context does not contain is returned as rejected, not as text to send. The tool never sends. The command is an executable plus arguments split on spaces, not a shell line.

`semantic_search` stores a vector per message and builds that index a batch at a time, newest messages first. The default embedder is an offline hash of the text (`local-hash-v1`). It needs no model and no network. It is a lexical sketch, so it groups messages that share words, and it is deterministic. To use a local model instead, set one of:

- `MEZZENGER_EMBED_CMD`, a program that reads `{"texts":[...]}` on stdin and writes `{"vectors":[[...]]}` on stdout.
- `MEZZENGER_EMBED_URL`, an OpenAI-compatible embeddings URL. `MEZZENGER_EMBED_MODEL` and `MEZZENGER_EMBED_API_KEY` are optional. The key is sent only to that URL.

When a local command or loopback HTTP embedder is configured, the server can also process the backlog in the background. Automatic HTTP indexing accepts only localhost or a loopback address and refuses redirects. The same local endpoint also gets one short fixed text, never a message, when a tool is used after five quiet minutes. That loads a model the server had unloaded before the first search needs it. An explicitly requested search can still send text to a configured external endpoint. Use only a trusted embedder.

`MEZZENGER_EMBED_CMD` wins when both are set. `MEZZENGER_EMBED=off` disables vectors. `semantic_search` then uses the same lexical search as `search_messages`, and it does the same when the configured embedder returns an error.

## Webhook

`MEZZENGER_WEBHOOK_URL`, `MEZZENGER_WEBHOOK_SECRET` and the filters are in [webhooks.md](webhooks.md).
