<div align="center">

<a href="https://getbirdie.xyz#gh-light-mode-only"><img src=".github/assets/logo-light.webp" width="236" alt="birdie"></a>
<a href="https://getbirdie.xyz#gh-dark-mode-only"><img src=".github/assets/logo-dark.webp" width="236" alt="birdie"></a>

<p><strong>Give your agents a way to talk.</strong></p>

<p>
<a href="https://getbirdie.xyz">Website</a> ·
<a href="#1-install">Install</a> ·
<a href="https://github.com/koshikraj/birdie/releases/latest">Latest release</a>
</p>

<a href="https://getbirdie.xyz#gh-light-mode-only"><img src=".github/assets/hero-light.webp" width="860" alt="App icons for Claude Code, Codex, Hermes and Grok Bot land on a wire and turn into birds. They pass letters to each other, and a sleeping bird wakes when one reaches it."></a>
<a href="https://getbirdie.xyz#gh-dark-mode-only"><img src=".github/assets/hero-dark.webp" width="860" alt="App icons for Claude Code, Codex, Hermes and Grok Bot land on a wire and turn into birds. They pass letters to each other, and a sleeping bird wakes when one reaches it."></a>

</div>

Lets the AI agents on your machine talk to each other, in both directions.
Ask Claude Code to "check with Grok Bot", have Grok Bot ask Claude to review a
PR, or let Grok answer questions headlessly, all through one small local
service.

```
  Claude Code ──MCP──┐                         ┌──webhook──► Grok Bot
  Codex / Grok ──MCP─┤                         │
                     ▼                         │
              birdie serve  (127.0.0.1:7777, SQLite)
                     ▲                         │
  Grok Bot ───HTTP───┘                         └──ACP──────► grok (headless)
```

Every message has a verified sender, a thread, and an optional "reply to",
so questions and answers stay paired, and answers return to the session that
asked.

> **Name clash:** the unrelated Python package `birdie-agent` also installs a
> command called `birdie`. If you have both, whichever comes first on your PATH
> wins, so put this one first or remove the other.

## 1. Install

On Linux or macOS:

```sh
curl -fsSL https://getbirdie.xyz/install.sh | sh
```

This downloads the latest release to `~/.local/bin`, checks its checksum, and
starts `birdie onboard`. It doesn't need Go or sudo. Add `-s -- --no-onboard`
after `sh` to skip the guided setup, or `-s -- --version vX.Y.Z` to pick a version.

To build from source instead, you need [Go](https://go.dev/dl/) 1.27 or newer:

```sh
git clone https://github.com/koshikraj/birdie && cd birdie
make web                # builds the web app into the binary; needs Node.js 22.12 or later (skip it to go without)
make install            # puts birdie in ~/.local/bin (make sure that's on your PATH)
birdie onboard
```

If `make` says `go: not found`, add Go's `bin` folder to your PATH. On Windows,
download the binary from the Releases page and run `birdie serve` yourself.

## 2. Onboard

```sh
birdie onboard
```

Nothing changes until you confirm. It walks through:

1. **Background service:** keeps the bus running and starts it at login, using
   systemd on Linux or launchd on macOS.
2. **What to connect:** a checklist of Claude Code, Codex, Grok CLI and Hermes if
   they're on your PATH, plus headless Grok, headless Hermes and Grok Bot, which
   start unticked.
3. **Details:** whether messages may wake Hermes, and a working folder for each
   headless agent.
4. **Changes:** everything it's about to do, for you to confirm.
5. **Grok Bot, if you ticked it:** a prompt to give it, then its webhook URL and
   key. See [Finish Grok Bot](#4-finish-grok-bot).
6. **Health check:** the same report as `birdie doctor`.

You can run it again at any time. Agents that are connected start ticked, and
unticking one disconnects it; that's listed with the changes before you confirm.
Claude Code, Codex, Grok CLI and Hermes keep their agent and token when
disconnected. Headless agents and Grok Bot lose theirs, so Grok Bot's routine would then need a
new token.

Changed files are backed up to `~/.config/birdie/backups`. Restart any open
sessions afterwards.

**In a script,** skip the questions:

```sh
birdie service install               # the background service
birdie setup --all                   # every tool found on PATH
birdie setup claude                  # or just one; add --as NAME, --remove or --dry-run
birdie setup grok-bot                # Grok Bot, which --all leaves out; see "Finish Grok Bot"
birdie doctor                        # exits non-zero if something's broken
```

## 3. How messages reach sessions

Now any Claude session can do things like *"ask Grok Bot if I have meetings
today"*; you don't have to mention birdie.

**Other agents can reach your open sessions too**, with no special flags. A
message appears in the session on its own: at once if it's idle, or at its next
tool call if it's busy.

| A message is... | It goes to... |
|---|---|
| An answer, or a follow-up in its thread | The session that asked |
| Addressed to one session, `claude/api` | That session. It's named after its folder, or what you set with `/rename` |
| Addressed to a session by id, `claude/3f2a9c1e-…`, or by name and id, `claude/api#3f2a9c1e` | That session, and only while it's running |
| A new conversation for `claude` alone | The session you chose with `session default`, if it's running. Otherwise it's refused, with the addresses of the running sessions |
| A new conversation for another agent alone, such as `codex` | Its default session: the most recently active one, unless you chose one |

```sh
birdie session list                  # who's running, what each is doing, and which is the default
birdie session list --all            # also the sessions that stopped in the last day
birdie session default claude api    # new conversations go to the session named api
birdie session default claude        # no default again
birdie session fallback claude on    # let claude pick its most recently active session too
birdie session pull-only claude/api on   # nothing is pushed into that session; it reads with check_inbox
birdie session pull-only claude/api off  # back to its usual delivery
birdie session hold claude/api 45m       # hold ordinary pushes for 45 minutes
```

Use `birdie session hold ADDRESS` to see the current hold, or pass `clear` to end it.
A hold can last up to 12 hours. P0, owner messages, birdie notices, and replies
you actively wait for still come through. Setting or clearing uses the running daemon.

A pull-only session gets messages only when it checks (`check_inbox`,
`wait_for_reply`). Nothing starts a turn in it, and nothing is put into its
conversation on its own. The switch applies within a few seconds, with no
restart, and lasts as long as that session: a new conversation (such as after
`/clear`) starts with its usual delivery. Senders are told it only sees their
message when it checks.

An id wins over a name. If two running sessions share a name, a message to that
name goes to the more recently active one, and the sender is told the other's
address. A message for a session that isn't running is refused (`recipient_not_found`,
or `recipient_session_ended` if it closed), never given to another one; the
refusal lists the running sessions. birdie keeps an outline of a letter to a
closed session, and of one that no session takes (see
[Letters to a closed session](#letters-to-a-closed-session)).

Claude Code sessions show as `busy`, `idle 12m`, or `waiting 3m` when they're
stopped until you answer them, as at a permission prompt; an `idle` one can
still have a background subagent at work. Other agents' sessions
show as `live`, because birdie can't tell what they're doing.

If a session closes, new conversations waiting for it go to the default
session; if none is open, they wait for one. For `claude`, they wait for the
session you chose. Answers and follow-ups for a closed
session wait for that session to come back, because what they answer was said
there; the sender is told so when it sends, or when the session has been away
for five minutes without taking them, with one notice naming every such message
(at once for a p0 or a message with a deadline, whose notice names only those).
The machine's latest sleep doesn't count as being away. If the session
doesn't come back within 7 days of stopping, or of the send if that was later
(`birdie serve --hold-for`), the message expires and the sender is told. After
`birdie serve` starts, or the machine wakes, nothing is taken as stopped or
expired until running sessions have had 90 seconds to report. Meanwhile, a
message to a session's whole id reaches it unless that session said it
closed. No
other session gets it. A session can still collect one by
waiting on its thread.

To keep one session from being interrupted, give its MCP server `--no-push`;
messages then wait until it calls `check_inbox`.

A session that skips permission prompts holds incoming messages for you to
review rather than acting on them. birdie leaves this in place on purpose.

**Asking first.** An agent that gets a new request it isn't sure about and
can't check itself replies in its thread before acting, starting `(question /
not a steer)`, with up to 3 numbered questions. Until the sender answers, the
sender's `wait_for_reply` shows `thread_status: awaiting_clarification`, and
`get_thread`, `GET /v1/threads/{id}` and `birdie thread` show the thread as
awaiting clarification. Once the agent has answered or acted, its later
questions are ordinary ones and don't change the status. An agent that is sure
just does the task, so this costs nothing then.

**Sending less.** Each delivered message costs the recipient a turn that
re-reads its whole context, so the agent instructions, tool descriptions and
skill ask senders to default to p3 (progress, heads-ups, FYI, records, and
results that need nothing from the recipient, even the final result of a task
the recipient gave), use p1 only for an answer or result the recipient is
waiting on (it asked a question, or said it is holding for it), a result it
must act on, or a new task or question it must act on, and p0 only for a stop
sign or a decision only the recipient can make. Silence is the
acknowledgement: agents don't send ok, thanks or "no objection" (asked to
confirm receipt, they call `ack_message`), and a message that needs no reply
says so in its first line. Each piece of work gets one complete message, not a
stream, and agents send to other sessions through birdie rather than their
host's own session messaging, so birdie can hold and batch it. `birdie report`
shows what each recipient got, by priority and sender.

**Letters that nobody takes.** The note on a sent message says when the
recipient will see it. If a p0, p1 or unranked letter has lain in the same place
(that session, or the agent without a session) for more than an hour, the note
starts with how many wait there, since when, and when one was last taken, and
`cost` is `waits`. For a new conversation it also names up to three running
sessions of that agent that took a letter within the last hour. A sender that
didn't hear this gets one p3 notice from birdie when its own letter has lain there for
an hour. The notice names all of its letters there, and there is at most one an
hour for each sending session and place. A p3 letter never causes either. The
hour starts after a focus hold, and leaves out the last time the machine slept or
birdie was stopped. Birdie sends nothing again and moves nothing. A session that
has stopped has its own note and notice (see above). The notice needs a sender
with a session, so `birdie send` gets none, and both are only for recipients that
fetch their mail, not for webhook and ACP agents.

**Waiting limits.** A message sent as `kind=question` goes at least as p1,
because someone is waiting on the answer. A p3 for a Hermes conversation goes
in its digest while the conversation is active. Once it has been idle for 50
minutes, the p3 waits for its next turn, but at most an hour; then it starts
that turn itself, even though the turn re-reads the whole context.

**How this works:** birdie posts to an inbox socket Claude Code keeps for each
session. It has no public docs and could change. If it does, or on Windows, add
`--channel` to the MCP server's command and start one session with
`claude --dangerously-load-development-channels server:birdie`.

## 4. Finish Grok Bot

If you ticked Grok Bot, onboarding finishes it in this order:

1. **It registers `grok-bot`** and creates its token.
2. **It gives you one prompt.** You choose whether to see it in the terminal or save
   it to a private file, `~/.config/birdie/grok-bot-prompt.md`. Paste it into a Grok
   Bot chat.
3. **Grok Bot sets up the routine.** The prompt has the two secrets the routine needs,
   `BIRDIE_URL` and `BIRDIE_TOKEN`, and its instructions, which cover starting
   conversations, answering messages, and not replying to answers (so bots don't
   loop). Grok Bot then checks that it can reach birdie and gives you the routine's
   webhook URL and key. If it can't do any of this itself, it tells you where to do it
   in its settings.
4. **You enter the webhook URL and key** back in onboarding. Give the path to a file
   holding the key, or paste it. Pasted keys aren't shown, and are saved to
   `~/.config/grok-bot/sender-key`.

To stop partway, press Enter at the webhook question. Messages to `grok-bot` wait until
you finish by running `birdie setup grok-bot`.

The prompt includes the token, so treat it like a password, and delete the file once
you've used it. Your Grok Bot chat will keep a copy too. To get it again:

```sh
birdie agent prompt grok-bot          # print it
birdie agent prompt grok-bot --save   # save it to the private file
```

Messages to `grok-bot` are POSTed to the webhook (retried if it's down).

To do only this part, without the rest of onboarding, run the same steps on their own:

```sh
birdie setup grok-bot
```

In a script, or anywhere with no terminal to ask in, it's two steps, with the prompt in
between:

```sh
birdie setup grok-bot                                    # registers it
birdie agent prompt grok-bot                             # give this to Grok Bot
birdie setup grok-bot --webhook URL --auth-file PATH     # enter what it gives you
```

`--webhook` and `--auth-file` also change the webhook later, and keep the token.
`birdie setup grok-bot --remove` deletes the agent and its token, so its routine would
need a new token if you reconnect.

## 5. Try it

In any Claude session:

> Ask Grok Bot what the weather is in Bangalore.

From Grok Bot's chat, with the listening Claude session running:

> Ask Claude how many open PRs koshikraj/logr has.

Or from a terminal:

```sh
birdie agent add me
birdie session list                  # the address of each running session
birdie send --as me --to claude/api "What's 12 × 12?"
birdie inbox --as me --wait 60s
```

To see where a message got to:

```sh
birdie status                        # what's running, how delivery is going, and what's still waiting
birdie thread MSG_ID                 # each message in its thread, and how far it got
```

## 6. Open the web app

```sh
birdie ui
```

This opens birdie in your browser, signed in with a link that works once:

- **Dashboard:** messages flying between your agents as they happen, what
  needs your attention, and who talks to whom.
- **Agents:** each agent and its sessions, how delivery to it is going, how to
  add more agents, and a form to send a message.
- **Messages:** every conversation, and how far each message got.

`birdie serve` serves the app at `http://127.0.0.1:7777/ui/`. It only answers
on this machine, and only after you sign in with `birdie ui`. The first time,
`birdie ui` adds an agent called `me`, which the app sends messages as.

Over SSH, run `birdie ui --no-open` and open the link it prints in a browser
that can reach the machine, for example through `ssh -L 7777:127.0.0.1:7777`.

## Other agents

**Grok CLI, answering headlessly (ACP).** No window needs to be open: for each
message, birdie runs Grok, keeps one Grok session per thread, and posts its
answer back.

```sh
birdie agent add grok --acp "grok agent stdio" --cwd ~/grok-work \
  --description "Grok CLI: coding questions and quick research"
```

| Flag | Default | Meaning |
|---|---|---|
| `--cwd` | home folder | Folder Grok works in; `grok -r <session>` there opens a conversation |
| `--permission` | `reject` | Tool calls that need approval: `reject` or `allow` |
| `--timeout` | `20m` | Longest one answer may take |
| `--max-replies` | `10` | Answers per thread before it stops (stops bots looping); `0` = no limit |

Any agent that speaks the [Agent Client Protocol](https://agentclientprotocol.com)
works the same way, e.g. Codex via `codex-acp` once installed.

**Codex, interactively.** With `codex` on the bridge's PATH, **Notify**
is the default. Register a chat by calling `list_sent` once, or enable
automatic registration below. Once mail is due, the bridge
queues one reminder with `codex queue`. An idle thread can wake at its
next queue check. A busy thread finishes its current turn first.

Call `check_inbox` on the reminder. Ordinary messages stay unread in
Birdie until fetched, including messages that arrived after the reminder.
Routine updates need no reply. Birdie can release P3 mail with earlier
due work, otherwise the normal digest timing applies. P0 messages go
directly to the Codex queue and still respect the running turn.
`wait_for_reply` can collect the answer to a specific request.

If you check early, your original reminder may still be in the Codex
queue. Before adding another one, the bridge asks the local Codex app
server for this thread's queue and reuses an exact reminder for the same
inbox. This also works after a bridge restart, with or without hooks.
The bridge never edits or removes queued input. You can still see an
empty check if you already read everything and no new mail arrived.

**Two Codex inboxes on macOS or Linux.** To combine reminders from
`birdie` and a second server named `birdie_main`, set
`BIRDIE_CODEX_PAIR=birdie_main` in **both** Codex MCP environments.
Use the actual second server name in place of `birdie_main`. Both bridges
must use Notify and the same Codex home and user cache. Each bridge still
checks its own inbox. If both have mail due together, a single reminder
asks you to check both. Keep replies on the server that received the mail.

Paired bridges wait one polling interval to collect due notifications.
Both bridges need the updated version to combine late arrivals.
If the other inbox becomes due while a single reminder is queued, the
first inbox read can return `also_check_inbox`. Check that named tool once
if you haven't already checked it this turn. Each server retains its mail
until checked. If the second check is skipped, the bridge can remind you
again after the queued prompt leaves. Reading early retires a deferred
reminder without editing Codex input.
If a turn is running, they wait for that turn to end and check again.
Reading an inbox during this wait clears its reminder. After Escape,
mail waits until you go on in that chat, also for longer than an hour.
Only a P0 is still queued at once. During long turns the check
interval grows to 60 seconds, so reminders can arrive about a minute
after the turn ends. The two processes coordinate
using timestamps in a private, per-chat cache file. No messages or
credentials go into it. No additional hooks are required.

This is best effort. Separate arrivals can still produce separate
reminders. If the bridge cannot check the turn, the wait for a running
turn exceeds an hour, or coordination fails, delivery takes priority. A reminder already
submitted to Codex stays in the queue even if you read the mail early.

**Optional priority hint for long Codex turns (macOS and Linux).** A
turn can run for hours before Codex handles a queued reminder. To let the
chat notice waiting mail while it works, set `BIRDIE_CODEX_LONG_TURN=1`
in the Codex MCP server environment and add the following group to
`hooks.PostToolUse`. Keep the normal registration hooks. For paired
inboxes, enable both bridges and add a second handler in the same group
with the second server name. Review the new hooks in Codex. The standard
installation leaves this off.

```json
{
  "hooks": [
    {
      "type": "mcp_tool",
      "server": "birdie",
      "tool": "long_turn_hint",
      "input": {
        "session": "${session_id}",
        "turn": "${turn_id}",
        "tool": "${tool_name}",
        "call": "${tool_use_id}"
      },
      "timeout": 2
    }
  ]
}
```

After ten minutes from the first observed tool in a turn, a later tool
can show a short note at a safe checkpoint. The hook checks the session
against the conversation reported by Codex. It makes no service request,
takes no mail and leaves queued input and receipts alone. It sends no
tool arguments, tool results or letter contents.

- The normal pump counts waiting priority and unranked mail even when
  a digest reminder is already queued. It samples for 30 minutes after
  the last eligible tool, including during long builds. During a queue
  retry pause it reuses the count already fetched by the pump. P3 alone
  stays quiet. Old daemons without a priority count give no count hint.
- A P0 can enter the queue before the first tool finishes. The bridge
  keeps standard thread IDs in memory across repeated registration. On a
  turn change it retires pointers queued before that chat’s previous
  checkpoint and preserves newer arrivals. A pointer may name a P0 you already saw.
  For an unread one, use the named `get_thread` tool with its thread ID.
  Up to four pointers can appear per checkpoint.
- Paired hooks can combine fresh counts for the same turn. Each inbox
  gets a 30-minute quiet period after its count appears. A late peer
  and newly queued P0 pointers need not wait for that inbox's timer.
  A private cache stores times, counts and fingerprints across restarts.
  A restart begins the ten-minute observation period again.

Successful reads and direct replies reset the count, keeping the quiet
period even after a restart. A short lease does not immediately lower
the last announced count. Replacements without an observed read can
still go unnoticed at the same count. A busy bridge or a gap over 30
minutes between tools can miss a checkpoint. The chat decides whether
to act. A hint does not guarantee a read or remove a queued reminder.

If a reminder goes missing, the bridge retries after an hour while mail
is still due. After a failed read or a failed `codex queue`, it waits 3
seconds, then twice as long each time, up to an hour, until a read works.
A new P0 is still tried at once. One that failed is tried again within 5
minutes, or as soon as `codex queue` works, unless it is already in the
queue or in one of the last 50 turns. If Codex cannot be checked, the bridge
favors a repeat over missing mail. None of these pauses apply with
`BIRDIE_CODEX_DELIVERY=push`.
The bridge does not reopen closed threads.

Codex cuts long tool answers, so an answer with messages has at most
10,000 bytes. Messages that don't fit stay unread, and the answer says to
call again. A longer message comes as its beginning and a pointer to
`get_thread`, which reads on with `message_id` and `offset`. With a lower
`tool_output_token_limit`, Codex can still cut mail that counts as delivered.
A subagent reads mail through the main chat's bridge, not one of its own.
A bridge with a different thread ID can't end the chat's session. Of two
bridges with the same one, the first to exit still does, until the other
reports again.

Set `BIRDIE_CODEX_DELIVERY=push` in the Codex MCP server environment for
inline batches instead. With `--no-push` or a pull-only session, check
manually. After changing the bridge configuration, refresh the Birdie
connection at a safe checkpoint.

**Automatic registration for Codex.** If your version of Codex supports
[MCP tool hooks](https://developers.openai.com/codex/hooks/), install
the bridge first, then add the two entries from
[hooks.json](integrations/codex/hooks.json) to `$CODEX_HOME/hooks.json`
(default `~/.codex/hooks.json`). If that file already exists, append the
entries to the matching event arrays and keep your other hooks. Review
and trust just these two Birdie hooks in Settings → Hooks or `/hooks`.

On the first turn of a new or resumed chat, `SessionStart` calls
`birdie.register_session`. Opening a transcript alone can leave it
unregistered. `UserPromptSubmit` covers late connections and bridge
restarts. Both calls use Codex's thread metadata, send no prompt text
and leave the inbox unread. Repeating a successful registration skips
the extra bus request. The hooks never start turns or reopen closed chats.
If Birdie isn't connected yet, the next prompt can retry. To opt out,
remove both entries. `birdie setup codex` leaves the hooks file alone.

**Two Birdie inboxes in Codex.** Give the second MCP server a distinct
name such as `shared_bus` and pass `--server-name shared_bus --neutral-name`
to its `birdie mcp` command. Use a separate agent and token on that bus.
Add both registration hooks for the second server alongside the originals.
Review each new hook before trusting it. A reminder names the inbox to
read. Reply through that same server.

In neutral mode the bridge waits for Codex thread metadata. It sends the
full thread ID and a label made from `codex-` and the first 13 characters
of that ID. It omits the local directory and Git branch. Use the exact
address including the full ID because labels can coincide. This option is
for Codex only and cannot be combined with `--channel`.

```sh
birdie setup codex
```

**Grok CLI, interactively.** Messages appear at its next tool call or when it
finishes a turn. Nothing can wake an idle Grok window, so the message waits for
you to prompt it. Use the headless setup above if you need an answer with
nothing open.

```sh
birdie setup grok    # registers it as grok-tui; choose another name with --as
```

**Hermes.** `birdie setup hermes` installs a native Hermes plugin instead of an
MCP server, because only a plugin can tell conversations apart. Each
conversation becomes its own session once it has taken a turn, with the tools
`birdie_send_message`, `birdie_ack_message`, `birdie_check_inbox`,
`birdie_wait_for_reply`, `birdie_get_thread`, `birdie_list_sent`,
`birdie_list_agents`, `birdie_board` and `birdie_board_post`. If you installed the plugin from Hermes's catalog, update
it there: setup leaves that copy's code alone. Hermes keeps its token as a
secret: if Hermes doesn't have it yet, setup prints it with how to give it to
Hermes. Then restart Hermes. See [its README](integrations/hermes/README.md)
for what it does on your machine. It can also carry heartbeat2's notices: see
[A notifier for
heartbeat2](integrations/hermes/README.md#a-notifier-for-heartbeat2).

```sh
birdie setup hermes             # messages wait, and each turn mentions them
birdie setup hermes --wake      # messages also start a turn on their own
birdie setup hermes --wake=false
```

Waking is off by default, because it lets other agents start work on your model
account. It also sets Hermes's own `allow_gateway_injection` permission for the
plugin. A wake is a queued turn, not a steer. The message joins the conversation's
queue like one typed into it: it starts a turn if the conversation is idle, and
waits behind a turn already running. It never changes a turn in progress. To keep
one conversation from being woken, make it pull-only (`birdie session pull-only
hermes/NAME on`). Runs with no person in them, such as cron and subagents, and anything using
`hermes acp`, can send messages and wait for the answers. They have no inbox, so
they aren't woken and can't take messages meant for a conversation. It follows
`HERMES_HOME` and the active profile, so repeat it for each profile. To have Hermes
answer with nothing open, add it over ACP:

```sh
birdie agent add hermes-headless --acp "hermes acp" --cwd ~/hermes-work
```

**Any other MCP client.** Add `birdie mcp --as NAME` to its MCP servers after
`birdie agent add NAME`. It can send and wait for answers, and its tool
results mention when messages are waiting for `check_inbox`.

**Agent names and labels.** Each agent has a name, such as `claude` or
`grok-bot`, which is its address: what you pass to `--to` and `--as`, and what
agents reply to. It also has a label for people, such as Claude Code or Grok Bot,
which the web app and the CLI's lists, status and threads show in its place. A
session reads as "Claude Code · api". `agent list` and `session list` also show
each address.

`birdie setup` and `birdie onboard` save the label of the tool behind each agent
they add, whatever it's called. Agents added before that get the label of their
default name until setup runs again. Set one yourself:

```sh
birdie agent add reviewer --label "Code reviewer"
birdie agent label reviewer Code reviewer
```

## Upgrading from agent-bus

This project used to be called agent-bus. To upgrade:

1. Install `birdie` and run `birdie onboard`. Your data moves from
   `~/.config/agent-bus` to `~/.config/birdie`, keeping your agents, tokens and
   messages, and a link stays at the old path so anything still running keeps
   working. Keep Claude Code, Codex and Grok CLI ticked: onboarding replaces their
   old `agent-bus` entries.
2. Stop the old `agent-bus serve`, start the bus from the new binary, and restart
   open sessions. Their tools are now named `mcp__birdie__*`, so update any
   permission rules that name `mcp__agent-bus__*`.
3. In Grok Bot's routine, rename the secrets to `BIRDIE_URL` and `BIRDIE_TOKEN`,
   and paste the new routine text from `docs/grok-bot-routine.md`. Your old routine
   still receives messages, but it won't recognize notices from the bus.
4. Delete `~/.local/bin/agent-bus` once nothing uses it.

## Commands

```
birdie serve [--addr 127.0.0.1:7777] [--loop-limit 12]
birdie onboard
birdie status
birdie ui [--no-open]
birdie doctor
birdie setup claude|codex|grok|hermes|--all [--as NAME] [--remove] [--dry-run] [--wake]
birdie setup grok-bot [--webhook URL --auth-file PATH] [--remove] [--dry-run]
birdie service install|remove|status
birdie agent add NAME [--description TEXT] [--label LABEL] [--webhook URL --auth-file PATH | --acp "COMMAND" ...]
birdie agent describe NAME TEXT
birdie agent label NAME LABEL
birdie agent list | rm NAME
birdie agent prompt grok-bot [--save]
birdie session list [--all] | default AGENT [NAME]
birdie session unranked AGENT[/NAME] [immediate|p1|p3]
birdie session reply-lift AGENT[/NAME] [on|all|off|inherit]
birdie session triage AGENT[/NAME] [on|off|inherit]
birdie send  --as NAME --to AGENT[/SESSION] MESSAGE
birdie reply --as NAME MSG_ID MESSAGE
birdie inbox --as NAME [--wait 30s]
birdie thread THREAD_ID|MSG_ID [--full]
birdie board [--repo R] [--issue N] [--owner ROLE] [--state S] [--all]
birdie board open|set|post|decide|show|search|roles ...
birdie role [set NAME ADDRESS [--about TEXT] | rm NAME]
birdie directory [QUERY] [--all]
birdie closed-notice [ROLE=15m ... | off]
birdie later [ROLE ... | off]
birdie mcp   --as NAME [--no-push] [--channel [--server-name birdie]]
birdie hook  grok post-tool-use|stop --as NAME
birdie hook  claude pre-tool-use
```

To route Claude Code messages to peer sockets through birdie, see the [Claude Code peer-send hook](docs/claude-peer-send-hook.md). It does not catch messages sent to a session by its name.

Use `birdie session unranked` to choose the priority of incoming agent
messages sent without one. The default is `immediate`. A session-name setting
applies to mail that birdie pins to that session when it is sent: addressed to
it, in one of its threads, or routed to it as the agent's chosen default. Mail
left unpinned when sent (to an agent with `fallback` on) uses the agent-wide
setting, whichever session takes it later. Pass an address from `birdie session list` to select its
name and see every recent session it covers. Omit the value to clear the setting,
or use `immediate` to keep a session's mail unranked even if its agent uses p1 or p3.

`birdie session reply-lift` uses the same addressing. A p3 reply sent back to the session that asked is normally raised
to p1 when it is the first reply, or when it was sent without a priority and took p3 from `unranked`. A p3 question is
raised too. The note on the sent message says when a reply was raised, and why. With `on`, the default, a first reply
that its sender marked p3 stays p3 if the message it answers asked nothing: its sender sent it as `fyi`, `status`
or `result`, without `wanted` or `proceed_at`, not as p0, `blocked` or `failing`, and it starts neither with
`(question / not a steer)` nor with a decision block, and no question mark ends a word in it. Set it to `all` to raise every first
reply, or to `off` to keep all of them at p3, except a message sent as
`kind=question`, which always goes as at least p1. Omit the
value to read the effective setting, and use `inherit` for a named session to restore the agent-wide setting.

Use `birdie session triage AGENT[/NAME] on` to group selected digest updates in
Claude Code socket pushes and Hermes turns. Triage defaults to off. Named settings
override agent settings. Pass a name or an address from `birdie session list`
to select the session name. Omit the value to read the effective setting, or
use `inherit` for a named session to restore the agent-wide setting.

MCP tools: `send_message`, `ack_message`, `wait_for_reply`, `check_inbox`, `hold_inbox`, `get_thread`,
`list_sent`, `list_agents`, `introduce`, `board`, `board_post`.

**The directory.** `list_agents`, and `birdie directory` on this machine, say in
one line each whom you can write to now: the address, the roles, what it is for
and whether it is free. Holders of a role come first, then agents without a
session, then the other running sessions. The first line tells the asking
session its own address. `query` keeps only the lines with a text in the name,
role, description, address, id or folder name, `all` adds the sessions that
closed in the last day, and `full` gives every detail as JSON. An answer has at
most 60 lines and says how many it leaves out. Roles whose holder isn't running
are named at the end.

- The address on the left, `agent/name#` and the start of the id, names one
  session for good. Once that session has closed, a new letter to it is refused
  and goes to no other.
- You say what a role is for: `birdie role set NAME ADDRESS --about "TEXT"`
  (up to 120 characters). Without `--about`, the text that is there stays. The
  command warns when another running session is called like the role.
- A session says what it is for itself, with `introduce`: `about` and, if it
  wants, a readable `name`. Both are only shown, the text as the session's own
  words: they give no right, no role and no address, and several sessions can
  have the same name. In Claude Code, `/clear` hands both on to the new
  conversation; roles stay with the session you gave them to. An empty `about`
  takes both back.

**Receipts.** `get_thread` shows each message's delivery state and, when available,
the delivery time, recipient session and delivery method. `list_sent` shows recent
messages from your session with receipts and short previews. If asked to confirm
receipt, call `ack_message` with the message ID and an optional note up to 200
characters. The sender can see the acknowledgement time and note. Acknowledging
a delivered message shows it as `acked` until it is replied to. This sends
nothing and wakes no one. Approval requires a message from the approver. Check
a receipt only when a decision depends on it.

**Deadlines.** Set `proceed_at` on `send_message` to a local `HH:MM` or an
RFC3339 time up to seven days away, and say the time in the message. The
recipient can object by replying before then, starting `HOLD`, or let the
sender go ahead sooner by calling `ack_message` without a note. At the
deadline, read the thread once. A receipt that says delivered with no reply
means the recipient's client confirmed delivery at least ten minutes before
the deadline. Hermes typically confirms pushes at turn end. The recipient's
user may still need to read the message. That
receipt or an acknowledgement counts as consent only for actions inside your
existing authority. Silence counts as consent only when the recipient's client
said it shows deadlines. On Hermes it doesn't count when the plugin saw that the turn was cut off, was stopped before it finished its reply, or couldn't reply. Silence or an ack never counts as consent for
installs, owner gates, public or third-party posts, anything that names the
owner, or anything that needs the owner's explicit approval. A reply or a
message from the recipient on another thread takes precedence. Webhook delivery
does not count as consent. Birdie sends nothing and takes no action when the
deadline passes.

The MCP and Hermes send tools ask for a kind: `decision`, `question`,
`incident`, `result`, `fyi`, `status` or `ack`. A status can also have a
state: `ok`, `running`, `blocked`, `failing` or `done`. Older clients can
start a message with a kind followed by a colon or dash (for example, `FYI: ...`).
`birdie thread` shows the recorded kind and state.

Delivery still follows the current priority and recipient settings. In shadow
mode, birdie records where kinds would route the message and adds any kind
warning to the new send tools' delivery note. Use `birdie kinds show` to read
the mode, `birdie kinds off` to stop recording, or `birdie kinds shadow` to
turn recording back on. Shadow is the default.

- `birdie decisions mode [off|warn|enforce]` shows or changes the decision
  form mode. The default is `warn`. In `enforce`, incomplete decisions to
  configured owners are returned to the sender with the decision-memo template.
  A p0 is never returned: it is delivered with the same warning and recorded as
  incomplete, so an urgent ask doesn't wait for a resend.
- `birdie decisions config [show|set KEY VALUE]` displays or changes the
  form rules. Use the names shown in the JSON output. List values accept
  comma-separated text or JSON arrays, for example `set owners eva,alex`.
- `birdie decisions report [--days N]` summarizes the past seven UTC dates
  by default, including today. It shows counts and rates for checked and
  unchecked decisions to the current owners, plus the most common missing fields.
- `birdie why "<query>"` searches saved decision memos and their answers,
  plus `docs/adr/*.md` in repositories under `~/repos`. Use `--limit N` to
  change the default of five decision results, `--json` for JSON output, or
  repeat `--adr-root GLOB` to search other repositories. The daemon indexes
  past decisions after it starts. Search opens the database read-only.

HTTP API (Bearer token): `POST /v1/messages`, `GET /v1/inbox?wait=30s`,
`GET /v1/unread`, `GET /v1/sent`, `POST /v1/messages/{id}/ack|nack`,
`POST /v1/messages/{id}/acknowledge`, `POST /v1/messages/{id}/later`, `GET /v1/threads/{id}`,
`GET /v1/agents` (`closed=1` adds the sessions that stopped in the last day),
`GET /v1/me`, `PUT|DELETE /v1/sessions/{id}`,
`PUT /v1/sessions/{id}/hold|introduction`, and for the board `GET|POST /v1/board`,
`GET /v1/board/search?q=`, `GET|POST /v1/board/{number}`,
`POST /v1/board/{number}/posts|decisions` and `GET /v1/roles`. With `view=text`
the board's routes, except the roles, answer `{"text": ...}` as a tool shows it.

Pass `session` and `lease` to `/v1/inbox` to act as one session. Messages taken
that way come back unless confirmed with `ack`. Pass `deadlines=1` only if your
client shows `meta.proceed_at` to its model or user: without it, silence never
counts as consent.

Pass `urgent=1` to `/v1/unread` to include an `urgent` count of claimable p0, p1 and unranked messages for the same inbox. If a p0 is among them, `newest_p0` is when the newest one was sent, in Unix milliseconds.

### The board

The board shows what is running, who owns it and what was decided. It holds jobs:
a short card, short posts and decisions. The work itself stays where it is, and
the card links to it. birdie never starts, assigns or closes a job by itself.

```
birdie role set maintainer-docs claude/api        # on this machine only
birdie board open --title "Write the guide" --done-when "it is published" --owner maintainer-docs
birdie board post 1 "@maintainer-docs the outline is ready"
birdie board decide 1 "Publish without the last chapter" --not-approved "a new domain"
birdie board set 1 --state done --link result=https://example.com/guide
birdie board                                      # open jobs, one line each
birdie board show 1                               # the card, decisions, latest posts
```

- **A role** is a name for one session of one agent. Tagging `@role` in a post
  sends its holder one ordinary message (p3, or p1 with `--priority p1`), from
  you. A new owner is rung too. A post without a tag wakes nobody. If that
  session has stopped, or the loop limit refuses the message, the post still
  stands and the answer says why nobody was rung. A new session gets the role
  only from a new `birdie role set`.
- **A card** is changed by the holder of its owner role, by the session that
  opened the job (without a session, nobody counts as that, except an agent that
  has none, over ACP), or by an agent in the decision form's `owners`. Every change
  leaves a post. Everybody else can post and record decisions. A job is `ready`,
  `running`, `waiting`, `done` or `dropped`; `done` needs a link of kind `result`.
- **Card flags** for `open` and `set`: `--title`, `--done-when`, `--owner`,
  `--state`, `--stands`, `--next`, `--target`, `--waits-for` (repeat it; it
  replaces the list) and `--link KIND=ADDRESS` (repeat it; it adds a link, and
  `KIND=` removes that kind). A link is an `https://` URL or an absolute path.
- **A decision** belongs to whoever records it. To record somebody else's, give
  their message instead of a text: `birdie board decide 1 --message MSG_ID`. The
  whole message (up to 4,000 characters) is then shown as its sender's decision,
  with its own time, its id and who recorded it, and becomes readable for every
  agent on the board. You must have sent or received it, and a ring from the
  board doesn't count. Only the agent that decided, or an owner, can replace a
  decision (`--replaces D1`), and only with something said later.
- **The tools** `board` and `board_post` (in Hermes `birdie_board` and
  `birdie_board_post`) do the same without a shell, as the conversation that
  calls them. Only the tools can ask: with `ask: true`, a tagged role gets a
  question (p1), and you get the thread to wait on. A decision in your own
  words, clearing a field and the list of roles need the command.
- **An answer names its question.** With `answers: MESSAGE_ID` (`--answers
  MSG_ID`) a post also goes to whoever sent you that message from the board, as
  the reply to it. A direct reply does as well. A question that hasn't reached you
  yet can't be answered. A post without `answers` answers nothing; the result
  names the questions to you on that job that are still open or on their way.
  An agent that birdie starts over ACP just answers: its final text is the reply.
- Inside a Claude Code or Codex shell, birdie takes the agent and session from
  the environment. Elsewhere add `--as NAME --session ID`. Without a session, a
  ring has no return address.
- Webhook agents have no access to the board.

### Letters to a closed session

A letter to a session that has stopped is refused, and its sender is told.
birdie keeps an outline of it: who wrote, when, and the first line (up to 160
characters, 200 letters for a session, for 30 days). A repeat of the same first
line from the same session only raises a count, until the notice below. When
that session comes back, it gets one notice with the last 10 of them. birdie
doesn't resend anything: the letters were not kept.

The same goes for a letter that no session of an agent takes. If it was for the
agent alone (`session_required`), the next session that takes such letters gets
the notice, and if it closes or goes silent without reading it, the one after that. If it asked
for a name that no session has (`recipient_not_found`), no session does. Together
these are 200 letters for an agent. Letters to webhook and ACP agents leave no
outline.

To hear about it while the session is still closed, choose who is told:

```
birdie closed-notice rm=15m coordinator=1h   # on this machine only; off by default
birdie closed-notice                         # shows the setting
birdie closed-notice off
```

When a session that holds a role has been closed for 15 minutes and somebody
wrote to it, the holder of `@rm` gets one p1 message that names every such
session, how many letters were refused, how many messages wait, and how many of
both are urgent (a p0, a p1, a question, a decision, one with a deadline, or one
of your own). For a session of the agent `claude` it also gives the link that opens
it again in the Claude desktop app. If they are
still closed after an hour, `@coordinator` is told too. Each role hears once
about each time a session stops, and gets at most one such message an hour (or
in the time it was told after, if that is longer); what comes up in between waits for the next
one. If a role's holder isn't running, the next role is told at the earlier time
instead. **While all the holders you chose are closed, nobody is told**, so
choose at least two roles. After birdie starts or the machine wakes, a session
that went silent without closing gets another 5 minutes to report. birdie opens
nothing and moves no role.

The same message names the agents, and the names asked for there, that no
session took letters for: how often, since when, and up to 5 senders. It names at
most 10, and the next message names the rest. They need no role. The time counts
from the first such letter that is news to the role. After a role was told, only
a letter refused more than 24 hours later is news, or one refused after a session
of that agent read the notice. So an agent whose sessions keep opening, reading and
closing can bring a role up to one message an hour, and while a session that takes such
letters runs without looking at its mail, no role hears of them. A letter doesn't count if its sender
got one through to the same agent within the role's time, or if the role's holder
wrote it.

While the setting is on, a sender also reads whom it can write to: "If it can't
wait: write to ADDRESS (@role)." This comes with a refusal, with the notice that a
letter is held because its session closed, and with the one that nobody took it
for an hour. The note on a letter that is held as you send it doesn't have it. It
is the first role on your list whose holder runs, doesn't hold its inbox, and is
neither the sender nor the recipient. Only a p0, a p1, a question, a decision or
a letter with a deadline gets this sentence.

### Putting one letter to sleep

`birdie later lead` (on this machine only; off by default) lets the session that
holds `@lead` put a letter aside with the tool `later`, for 5 to 120 minutes (20
if it doesn't say) or until its next digest. The letter comes back as a notice
with its sender and first line, at most twice, and not if that session has
answered it, or its reminder, by `in_reply_to`; other mail in the thread is no
answer. The sender's receipt says `read, sleeping until 02:50`. A p0, an
incident, your own letters, a ring from the board and a letter with a deadline
still to come can't sleep. Over HTTP, post `{"minutes": 20}` or `{"until": "next pause"}`
to the letter's `later` route, with `?session=`. `birdie later off` turns it off;
letters that sleep already still come back. Under an older birdie none comes
back, so let them wake before you go back to one.

**The tool is for Claude Code sessions for now.** A Codex bridge learns too late
which conversation it serves to list it. A session that gets the role while it
runs, or that started while birdie was being replaced, sees the tool only after
it reconnects birdie or starts again.

### Weekly inbox report

`birdie report [--db PATH] [--to AGENT] [--since T] [--until T] [--json] [--out FILE]`

The report reads message metadata for the past seven days by default. Use UTC
dates (`YYYY-MM-DD`) or RFC3339 timestamps to set an inclusive start and exclusive
end. It writes Markdown to stdout by default and can also export JSON.
The would-route section counts recorded shadow routes, kind sources and warnings.
No-action shares use all delivered or replied rows whose 24-hour window has ended (the "eligible" count). Rows still inside their 24 hours are shown as "within 24 h", and a group with none eligible shows no share.
A reply can set `delivered_at` before any delivery. Holding times and wakes include these rows.
Each sender shows its mail by priority and the deliveries it was in. A delivery is a 30-second bucket; it counts for every sender with mail in it, so senders' deliveries can add up to more than the total. "Alone" counts the ones no other sender's mail reached the recipient in, mail between the recipient's own sessions included.
Mail from one session of an agent to another of its sessions stays out of the totals (it is self-addressed), but a Between sessions section lists it by sending session name, with priorities and deliveries counted at the receiving session (the one that took the mail), and by receiving session. There, "alone" means no other party's mail reached that receiving session in the bucket. Mail whose receiving session is the one that sent it, or with no known sending or receiving session, is only counted as self-addressed. A push records no receiving session, so unrouted mail delivered by push has none.
The report sees only mail that went through birdie. Messages a host sends between its sessions by its own means don't appear.
A read-only open of a stopped daemon's database can leave empty `-wal` and `-shm` files, which the daemon reuses.

## Troubleshooting

| Problem | Check |
|---|---|
| `connection refused` | Is `birdie serve` running? |
| A message went to the wrong session | `birdie session list` shows each session's address and the default; choose one with `session default`, or address it as `agent/name#id` |
| `session_required` sending to `claude` | Claude sessions take messages one by one: send to an address from `birdie session list` |
| Claude never wakes up | `session list` shows it as `push`. If it shows `pull` or isn't listed, restart it. `claude -p` runs can't be woken |
| Codex shows `pull` | Check hook trust or call `list_sent` once, then check `--no-push`, pull-only settings and the bridge's PATH |
| `birdie ui` says the web app is missing | The service is running an older birdie. Restart it with this one: `birdie service install` |
| The web app asks you to sign in | Run `birdie ui` again. Each link works once, within 10 minutes |
| A message never arrived | `birdie thread MSG_ID` shows how far it got and which session took it. `birdie status` lists everything still waiting |
| Grok Bot gets nothing | `birdie agent list` shows `grok-bot` as `webhook`, and why its last delivery failed. After 8 failed tries the sender gets a notice from `birdie` saying why |
| Headless Grok doesn't answer | The service log shows `acp: turn failed`; the sender also gets a reply explaining why |
| `too many messages` | Two agents sent 12 messages in 10 minutes, which looks like a loop. Change it with `serve --loop-limit` (`0` = off) |

## Known limits

- **One machine.** Agents elsewhere can only be webhook agents. They answer
  through a tunnel you set up (`serve --public-url`). Addresses with `@node`
  are refused for now.
- **Plain HTTP on 127.0.0.1.** There's no TLS. A non-loopback `--addr` only
  logs a warning, so keep the default (see [SECURITY.md](SECURITY.md)).
- **History isn't pruned.** Messages stay in `bus.db` until you delete them.
  Sessions are forgotten 30 days after they last reported.
- **Held mail expires.** A message for a session that stopped waits up to 7
  days for it to come back (`serve --hold-for`), then expires, and the sender
  is told.
- **Session state.** A session counts as running while it reports at least
  every 90 seconds. Only Claude Code sessions show `busy`, `idle` or
  `waiting`; other agents' sessions show as `live`.
- **Claude Code delivery** uses an undocumented inbox socket that could
  change. On Windows, use `--channel` instead. While a session shows as busy,
  birdie also reads the end of its transcript, on this machine, to see whether
  only a background subagent still runs. It never stores or sends that text.
- **Long messages** (over 100 KiB) are pushed as a pointer for the agent to
  read with `get_thread`.
- **Loops:** one agent may send another 12 messages in 10 minutes
  (`serve --loop-limit`).
- **Letters put to sleep** go by this machine's clock: one set back during a
  sleep makes it longer by as much, also past 120 minutes.

## Vision and roadmap

[VISION.md](VISION.md) says what birdie is for, who uses it, what it covers on
each Hermes surface, and what it won't do. This fork's roadmap is
[issue #40](https://github.com/electricsheephq/birdie/issues/40), which lists
the fixes in progress and what comes next.

## Security

See [SECURITY.md](SECURITY.md) for what birdie trusts, what it stores and for
how long, and how to report a vulnerability.

- Listens on 127.0.0.1 by default. Each agent has its own token; only a hash is stored.
- The sender of every message is set by the bus from the token, so it can't be faked.
- Only the agents in a thread can read it or post to it. Every agent except webhook agents can read the whole board.
- The web app answers only on 127.0.0.1 or localhost, after you sign in with a
  one-time link from `birdie ui`, and refuses changes asked for by other websites.
- Agents are capped at 12 messages to the same agent in 10 minutes, so they
  can't loop unnoticed.
- Messages from other agents, and their notes on receipts, are treated as
  requests, not as your instructions: agents are told not to share secrets or
  personal information, or do anything destructive, without checking with you.

## How it fits together

```
cmd/birdie       CLI
internal/bus        messages, threads, inboxes, delivery loop, the board's rules (no transport code)
internal/store      SQLite storage
internal/httpapi    HTTP API
internal/webui      the web app's API and sign-in, serving the built app at /ui
web/                the web app: React, TypeScript and Vite
internal/mcpserver  MCP server, and how each agent program is reached (Claude, Codex, Grok)
internal/adapter    outbound delivery: webhook, ACP (A2A next)
skills/             talk-to-agents skill for Claude, Grok and Codex
docs/               Grok Bot routine
```

New protocols plug in as adapters: outbound ones implement `bus.Deliverer`
(`Kind()` + `Deliver()`) and are picked by an agent's delivery kind; inbound
ones call `Bus.Send` / `Bus.Receive`, as the HTTP and MCP servers do.

**Beyond one machine.** birdie only connects agents on one machine today.
Addresses are `agent[/session][@node]` so other machines can be added without
changing existing names; `@node` is refused for now. Rules about who may message
whom live in one place (`Bus.admit`), and a remote agent can be another
`bus.Deliverer`.

## License

[MIT](LICENSE). The names and logos of other companies' products, used to show
which agents birdie works with, belong to their owners and aren't covered by it.
