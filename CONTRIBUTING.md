# Contributing

Bug reports, fixes and small improvements are welcome. For a new feature or a change in behavior, open an issue first so we can agree on it before you spend time on code.

## Never share real conversations

Messenger data is other people's private life. In issues, pull requests, tests and logs:

- use invented names, ids and messages. `mezzenger demo` makes an archive you can reproduce a bug with;
- never paste cookies, `session.json`, `e2ee.db`, a database or an export;
- read `MEZZENGER_DEBUG` output before you share it, because it can contain message text.

## Build and test

You need Go 1.27 or later and a C compiler, because SQLite is built with cgo.

    make build      # ./mezzenger, with the full-text index
    make test       # the full suite
    make test-lite  # without FTS5, for the fallback search
    make vet
    make fmt

Tests use invented data and local fakes. None of them connects to Facebook, and yours should not either.

A pull request should do one thing, come with a test for the behavior it changes, and update `docs/` when a tool, a flag or a variable changes. CI runs the same commands on Linux, and `make test` on macOS. After the merge, both suites run on both systems.

## Where things are

| Path | What it holds |
| --- | --- |
| `cmd/mezzenger` | The binary and its commands |
| `cmd/memory-reader` | A helper that hands direct messages to another local program |
| `internal/fbexport` | The Facebook export importer |
| `internal/store` | Schema, migrations and queries |
| `internal/mcpserver` | Tool definitions, handlers and formatting |
| `internal/live` | The session, the encrypted client, live sync and sending |
| `internal/mediaproc` | OCR, document text, transcription and image features |
| `internal/webhook` | Webhook settings, signing and delivery |
| `contrib/vision-embed` | The macOS helper for image search |

## Rules the code keeps

- `send_message` requires a draft and, by default, approval of that exact revision. `mark_read` can send read receipts independently of draft sending.
- Names never prove identity. Conversations are joined only when the owner confirms the exact id.
- Message text, cookies, keys and media URLs are not logged at the default level.
- Schema changes are migrations that keep existing archives readable.

## License

Contributions are accepted under the project's license, [AGPL-3.0](LICENSE).
