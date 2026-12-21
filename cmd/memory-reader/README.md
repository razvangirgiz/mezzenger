# memory-reader

A small helper for a program of your own that searches several archives on the same machine. It prints the direct messages of a Mezzenger archive as JSON on stdout, so the calling program can read them through a pipe. Most people do not need it: the MCP server covers normal use.

    go build -tags sqlite_fts5 -o memory-reader ./cmd/memory-reader
    ./memory-reader /absolute/path/to/mezzenger.db <since_ms> <until_ms>

The bounds are Unix milliseconds. The upper one is exclusive, and zero means no bound.

- The output is **private message text**. Run it only from a program you trust and keep stdout out of logs.
- It opens the archive read-only, has no network access and is not an MCP tool.
- Groups, `private` and `no-catchup` chats, blocked authors and messages that are not text are left out.
- A run reads at most 50,000 rows and 32 MiB, and at most 64 KiB for one message.
- On an error there is no usable result: discard whatever was printed.
