# Claude Code peer-send hook

The optional `PreToolUse` hook directs Claude Code peer messages through
birdie so they can be held and batched. It only covers `SendMessage` calls to
peer sockets with a `uds:` address.

- The hook denies a `SendMessage` to a `uds:` socket and tells Claude Code to
  use birdie's `send_message` tool.
- A message starting with `p0:` passes through. The hook ignores leading
  whitespace and letter case for this prefix. Use it only for stop signs.
- The hook allows input it can't read, including a peer send with no readable
  message text.

In your user-level Claude Code settings file, merge this into any existing
`hooks` object. Append the matcher to `PreToolUse` if that list already exists.

```json
{ "hooks": { "PreToolUse": [ { "matcher": "SendMessage", "hooks": [ { "type": "command", "command": "birdie hook claude pre-tool-use" } ] } ] } }
```

To disable the hook, remove the `birdie hook claude pre-tool-use` command entry.
Remove its `SendMessage` matcher entry too if it has no commands left.
