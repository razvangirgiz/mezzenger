# Security

## Report a problem

Please report it privately: open the repository's **Security** tab and choose **Report a vulnerability**. Do not open a public issue, and do not attach real messages, cookies or session files. A reproduction with `mezzenger demo` data is ideal.

This is a small project without a guaranteed response time. Fixes go into the latest release only.

## What matters most

- anything that sends, edits or unsends a message without the approval the settings require;
- a message text, tool argument or attachment that makes the server run a command or read a file it should not;
- `private` chats or blocked authors that appear where the documentation says they do not;
- cookies, keys, message text or media URLs in logs, errors or webhook posts;
- files created with permissions wider than `0600`.

## What to expect by design

- The archive, `session.json` and `e2ee.db` are not encrypted on disk. Someone who can read your files can read your messages and use your Facebook session. Use full-disk encryption.
- Any MCP client you configure can read the whole archive.
- Messages can contain instructions aimed at your agent. The server marks them as data, but a model can still be fooled. Approval before sending is the safeguard, and `-send-without-approval` removes it.
- The live connection is an unofficial client. An account restriction by Facebook is a known risk, not a vulnerability.
