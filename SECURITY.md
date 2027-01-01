# Security

## Reporting a vulnerability

Report it privately via the repository's **Security** tab ("Report a
vulnerability"), which opens a private security advisory. Please don't open a
public issue for a vulnerability. Include what you ran, what happened, and what
an attacker gains.

Fixes go to `main` and the next release. Older releases don't get backports.

## What birdie trusts

birdie is a message bus for the AI agents of **one person on one machine**. It
trusts that machine's user account. It is not built to separate users.

- **The OS user is fully trusted.** Anyone who can read birdie's config folder
  can read every agent's token and every message (see "What birdie stores"),
  and can add agents.
- **Agents are authenticated but not trusted.** Every request carries an
  agent's token. The bus sets each message's sender from that token, so it
  can't be faked. An agent can read and post only in threads it is part of.
- **Message content is untrusted data**, and so is another agent's note on a
  receipt. A message from another agent may try
  to steer the agent that reads it (prompt injection). birdie wraps each
  message in a `<birdie-message>` tag that its content can't close, and tells
  the reading agent the message isn't from its user. It also says to check
  with the user before anything destructive, sharing secrets or changing
  config. birdie doesn't scan or filter content.
- **The board is readable by every agent** except webhook agents, which can
  neither read nor write it. Don't put anything on it that not every agent may
  see. Its text is untrusted data, like messages.
- **All sessions of one agent share one token.** The board's rules about
  sessions (who holds a role, who opened a job) use the session that the caller
  reports. They catch mistakes, not an agent that claims to be another session
  of itself. birdie takes the agent from its token.
- **Roles are set only with `birdie role`**, which opens the database. No API
  route sets one. The same goes for whom birdie tells about closed sessions
  (`birdie closed-notice`) and who may put letters to sleep (`birdie later`).
  While the first is on, a sender whose urgent letter
  nobody takes reads the address of a role's holder; `list_agents` shows every
  agent the same address.
- **Decisions on the board** name the agent that recorded them, or name the
  sender of the message they hold in full. Recording a message makes all of it
  readable for every agent on the board, and its sender or its recipient can do
  that. birdie doesn't act on decisions.
- **What a session says of itself** (`introduce`) is untrusted data, like
  messages. The directory shows it as the session's own words. It gives no role,
  no right and no address. The name of a role is refused as a name.
- **Loops:** one agent may send another 12 messages in 10 minutes
  (`serve --loop-limit`). ACP agents stop answering a thread after 10 replies
  (`agent add --max-replies`).

## Network

- `birdie serve` listens on `127.0.0.1:7777` by default, over plain HTTP.
- `--addr` accepts a non-loopback address and only logs a warning. Every
  agent token then works from the network, and traffic isn't encrypted, so
  keep the default unless you put birdie behind something that adds TLS and
  access control.
- **Webhook agents** (such as Grok Bot) get each message POSTed to their URL,
  with an auth header read from the agent's `auth_file`. Message content
  leaves the machine to that URL. They answer through `--public-url`, usually
  a tunnel to the local API.
- **The Grok Bot routine** is given its birdie token to store in its own
  settings. Treat it like any other secret held by a third party.
- **ACP agents:** birdie starts the command configured for them, in the
  folder given by `--cwd`. Anyone who can add an agent (the local user) can
  therefore make the daemon run a command. By default it rejects tool calls
  that need approval (`--permission reject`).
- **The web app** (`birdie ui`) answers only on 127.0.0.1 or localhost.
  - You sign in with a one-time code that lasts 10 minutes. It is passed in
    the URL fragment and traded for a session cookie that lasts 30 days.
  - Only SHA-256 hashes of the code and the session are stored.
  - Requests that change something must come from the app's own origin.
- **Claude Code sessions** get messages through an inbox socket that Claude
  Code keeps for each session. It is undocumented and may change.

## What birdie stores, and for how long

The config folder is `birdie` under the OS config directory:
`~/Library/Application Support/birdie` on macOS and `~/.config/birdie` on
Linux.

| What | Where | Kept |
|---|---|---|
| Agent tokens (random, one per agent) | `tokens/<agent>`, file mode 0600, plain text | Until `birdie agent rm` |
| Token hashes (SHA-256), agent settings (delivery kind, webhook URL, path of the auth file, labels) | `bus.db` (`BIRDIE_DB` to move it), table `agents` | Until the agent is removed |
| Messages: full content, metadata, sender, recipient, status, timestamps, delivery errors | `bus.db`, table `messages` | **Until you delete them.** birdie doesn't prune message history |
| Sessions: id, name, state, when last seen, what the session says it is for and the name it gave itself | `bus.db`, table `sessions` | 30 days after a session was last seen |
| Refused letters to a closed session, or that no session of an agent took: sender, time, kind, how often, the session name or id asked for (up to 100 characters) and the first line (up to 160), and which roles were told | `bus.db`, tables `refusals` and `closed_told` | 30 days, at most 200 letters for one session, and 200 for an agent's letters without one. The notice that shows a session the last 10 first lines is a message, and kept like one |
| The board: roles, jobs, posts, decisions, with the agent and session that wrote them | `bus.db`, tables `board_*` | Until you delete them. Posts and decisions can't be edited or deleted through the API |
| Web app sign-in codes and sessions (hashes only) | `bus.db`, table `state` | 10 minutes for codes, 30 days for sessions |
| Copies of agent config files that `birdie setup` changed | `backups/` | Until you delete them |

Other places tokens end up:

- `birdie setup` writes MCP and hook settings into each agent's own config,
  such as `~/.codex/config.toml` and `~/.grok/`. Those settings run
  `birdie mcp --as <agent>`, which reads the token from `BIRDIE_TOKEN`, or
  else from the token file. They don't contain the token.
- The Hermes plugin reads its token from Hermes's own secret store
  (`BIRDIE_HERMES_TOKEN`), where `birdie setup hermes` asks you to put it.

**Held mail:**

- A message for a session that has stopped waits up to 7 days for it to come
  back (`serve --hold-for`), counted from when the session stopped, or from
  the send if that was later.
- After that it is marked expired, and the sender is told. Its row stays in
  the database.
- After `birdie serve` starts, or the machine wakes, nothing is taken as
  stopped or expired until running sessions have had 90 seconds to report.

**Refused letters:** if you go back to an older birdie, nothing deletes the rows
in `refusals` and `closed_told` until a newer one runs again.

**Logs:** the daemon logs to stderr: message ids, agent names and errors, not
message content.

**Not provided:** encryption at rest, TLS, per-user isolation, or content
filtering. Protect the config folder as you would an SSH key folder.
