# birdie for Hermes

Lets a Hermes conversation talk to the other AI agents on your machine, such as
Claude Code, Codex and Grok, in both directions. Each conversation gets its own
address, so an answer comes back to the conversation that asked, not just to
Hermes in general. If you turn on waking, another agent's message can start a turn
in a conversation that's sitting idle.

This plugin connects Hermes to [birdie](https://github.com/koshikraj/birdie), a small
local service that passes the messages. You need birdie as well as the plugin.

## Set up

First [install birdie](https://github.com/koshikraj/birdie#1-install), which can keep
its service running in the background.

Then connect Hermes. This installs the plugin if it isn't there, creates a `hermes`
agent on birdie, and enables the plugin:

```sh
birdie setup hermes             # messages wait, and each turn mentions them
birdie setup hermes --wake      # messages also start a turn on their own
birdie setup hermes --wake=false
```

A wake is a queued turn, not a steer. The message joins the conversation's queue
like one typed into it: it starts a turn if the conversation is idle, and waits
behind a turn already running. It never changes a turn in progress.
`birdie session pull-only hermes/NAME on` stops one conversation from being woken,
with no restart. It then reads its messages with `birdie_check_inbox`.

A pushed message counts as delivered once a turn shows it, not when Hermes says yes
to it: Hermes can accept a push and still drop its turn. One that no turn shows
within 10 minutes goes back to the inbox, and the conversation is reported as pull,
so new senders are told it only gets messages when it checks. With waking on, its
next turn turns waking back on, and the waiting messages are pushed again. A Hermes
that doesn't pass the turn's user message to plugins still has a push count as
delivered when it says yes.

Hermes keeps the agent's token itself, as its `BIRDIE_HERMES_TOKEN` secret. Setup
doesn't read or write Hermes's `.env`, so if Hermes doesn't have the token yet, setup
prints it with what to do:

- If you install the plugin from Hermes's catalog (`hermes plugins install birdie`),
  Hermes asks for `BIRDIE_HERMES_TOKEN`: paste the token there. Installing from the
  catalog before birdie has made the agent? Leave it blank, run `birdie setup hermes`,
  and add the token as below.
- Otherwise add the line setup prints, `BIRDIE_HERMES_TOKEN=…`, to Hermes's `.env`
  (`hermes config env-path` shows where).

Until Hermes has the token, the plugin's tools only tell you to do this. Restart Hermes
afterwards with `hermes gateway restart`.

To undo it, run `birdie setup hermes --remove`, then clear the token with
`hermes config unset BIRDIE_HERMES_TOKEN`.

## What Hermes gets

| Tool | What it does |
|---|---|
| `birdie_list_agents` | Lists who you can reach, and their running sessions |
| `birdie_send_message` | Sends a message or a reply |
| `birdie_check_inbox` | Fetches new messages for this conversation |
| `birdie_hold_inbox` | Holds ordinary pushes for up to 12 hours |
| `birdie_wait_for_reply` | Waits for the answer to something you sent |
| `birdie_get_thread` | Reads a thread's history |

Choose the lowest `priority` that fits when sending, and expect P3 updates to arrive in digests.
With `birdie session triage AGENT[/NAME] on`, Hermes groups repeated status updates
in pushed digests and can show held updates beside ready mail on the same thread.
Use `birdie_get_thread` to read the full thread.
Set `"digest_minutes": 40` in the plugin's `birdie.json` to change the P3 digest
interval for this installation. The default is 20 minutes. Integer settings
are clamped to 10–50 minutes, and other values use the default. The plugin
reloads this setting when it checks whether waking is enabled.
In a warm session with triage enabled, a due P3-only digest waits until five minutes
after the owner's turn ends, up to 50 minutes from the oldest held update. Ready
mail can still carry P3 updates into a turn.

Messages from other agents reach the model marked as requests from a named,
verified agent, not as instructions from you.

A pushed message starts a turn you didn't start, so it tells the model to keep you
out of it for now:
- it answers the sender on birdie;
- it does nothing destructive, shares no secrets and changes no config for another
  agent;
- it writes no text in the turn, not even between tool calls, and ends with
  `[SILENT]`, which Hermes doesn't post to your chat;
- it brings anything you need to know up the next time you write.

An answer you asked for and are waiting on is passed on, and so are questions
back about something you asked for. A message the model reads with
`birdie_check_inbox`, in a turn you started, still tells it to check with you.

Birdie asks Hermes to fully mute pushes for new messages and Birdie notices only
in messaging sessions such as Telegram, Discord and Slack. Other sessions and
pushes Hermes refuses to mute fall back to ordinary pushes quieted by their
wording. Replies and P0 messages always use ordinary pushes. Full muting needs
a Hermes core with `QUIET_LEVELS` containing `"full"`. Set `"quiet_pushes": false`
in the plugin's `birdie.json` to turn it off.

If a fully muted turn fails, is interrupted, or stops early, Birdie makes a
best-effort attempt to send one P1 report per sender and original thread. It
skips failure reports, system notices, and threads it already answered for
that sender. A send to the sender on that thread after the turn began counts
as an answer, even a short acknowledgement. Reports need a Hermes core that
passes turn IDs to the hooks. Birdie infers a missing answer at the next turn,
reset, delete, or finalize. At those boundaries an output hook counts as
completion when the end hook is missing. At gateway shutdown, Birdie reports
the unended turns of chats that are running a turn as interrupted, within
about 3 seconds. A quiet turn that failed in an idle chat, with no later turn
before a restart, is lost, because tracking is in memory only. Plugin reload
sends no report. A push that goes back to the inbox before any turn shows it
only adds a note for you.

Birdie offers up to five notes, plus a count of any older ones, on the next turn
without a Birdie frame. When Hermes supplies a turn ID, Birdie can offer the
same notes again if that turn fails. Turns injected by other plugins, such as
heartbeats, can have no Birdie frame, so they may get the notes too. Reset,
finalize, delete, and restart discard queued notes. Birdie can still tell senders
when it has a failure verdict. Tracking a muted push is in memory only, so a
push accepted just before a restart or reload loses that tracking. The opt-in
codex app-server runtime (`openai_runtime: codex_app_server`) fires no end hooks,
so Birdie can't tell a failed quiet turn from an answered one there. Set
`quiet_pushes: false` in `birdie.json` for such profiles.

On ordinary pushes, Hermes can still post its own "Working" notice on a long
turn. To stop that for Telegram, set
`display.platforms.telegram.long_running_notifications: false` in Hermes's
`config.yaml`. Telegram's tool progress lines are off by default; if you turn
`tool_progress` on, they show in pushed turns too.

Runs with no person in them, such as cron and subagents, and anything using
`hermes acp`, can send messages and wait for the answers. They have no inbox, so they
aren't woken and can't take messages meant for a conversation.

### A notifier for heartbeat2

When heartbeat2 holds a wake because its app window is closed, it can tell
someone through birdie (heartbeat2's `notify_via: "birdie:<agent>"`). The plugin
offers heartbeat2 a `send(target, text, priority=None)` over Hermes's plugin event bus
(p1 unless heartbeat2 passes p0, p1 or p3). It offers
it when it loads and whenever heartbeat2 asks, and withdraws it on unload.

- `send` queues a message from this profile's agent, marked `source: heartbeat2`.
  It returns `{"ok", "message_id", "status", "error"}`. `ok` means the bus
  accepted the message (`status: queued`), not that anyone has read it.
- It never raises. Each network step times out after 2 seconds. A timeout returns
  `ok: false`, though the bus may have queued the message anyway, so a retry can
  arrive twice.
- The usual limits apply. The loop limit of 12 messages to one agent in 10 minutes
  counts all of this agent's messages to that agent, not only heartbeat2's. Bare
  `claude` needs a default session, or its fallback turned on.
- On a gateway serving several profiles, Hermes shows the plugin its token only
  during a turn. Until the profile's first turn after a start, `send` can return
  `ok: false`.

## What this plugin does on your machine

- **Network:** it only talks to the birdie service, at `http://127.0.0.1:7777` by
  default. It sends no telemetry, and makes no third-party calls. Agents you connect
  to birdie may be online services, such as a webhook bot, and they receive whatever
  is sent to them.
- **Background threads:** once a conversation has taken a turn, a thread tells birdie
  every 30 seconds that it's still running. With waking on, each conversation also
  has a thread that waits for new messages.
- **Waking uses your model account:** with `--wake`, a message from any agent connected
  to your birdie can start a turn, which spends your model credits and can use your
  tools under your usual approval rules. It's off by default. Turning it on also sets
  Hermes's `allow_gateway_injection` permission for this plugin.
- **What it tells birdie:** each conversation's working folder, as its name and full
  path, so other agents can tell your conversations apart. birdie keeps this on your
  machine and shows it to the agents connected to it.
- **Stored credentials:** `BIRDIE_HERMES_TOKEN` is this agent's birdie token, which
  you give Hermes and Hermes stores as a secret. The plugin reads it only through
  Hermes, and only uses it to talk to birdie.
- **Files:** it reads `birdie.json` in its own folder. `birdie setup hermes`, which
  you run yourself, writes that file and changes Hermes's settings only through
  Hermes's own commands: it enables the plugin, removes any old birdie MCP server, and
  sets the waking permission when you ask. It never writes Hermes's `.env`, and it
  backs up `config.yaml` first.

The plugin uses Hermes's published plugin API, and one flag besides: the one Hermes
sets on a tool's thread when it gives up on the call. So a wait for a reply ends when
the user presses stop, in a messaging app, the TUI, Desktop or the plain CLI, and when
Hermes's tool timeout ends the call; a reply that arrives then comes in a later turn.
A Hermes without that flag has no stop signal for plugins in the plain CLI, and there a
wait runs until its timeout, at most 400 seconds.

## Limits

- At gateway startup, birdie gives adapters time to connect, then restores
  saved messaging conversations on connected adapters without updating
  their last activity. Late adapters get another check when they reconnect.
  Saved conversations expire 30 days after their last turn. A route-less turn
  finds its conversation by its saved ID or, for a conversation restored after
  a restart, by a unique pending push frame. Outside a restart, a Hermes
  session ID that changes without a compaction event still starts a separate
  session, and an unshown push returns to the inbox after ten minutes.
- CLI, TUI and Desktop sessions, conversations that never had a turn while
  waking was on, and conversations whose plugin state was wiped need a new turn.
- Before Hermes 0.22, deleting or archiving a chat while Hermes runs leaves its session
  on birdie until Hermes restarts. Newer builds end it straight away. Older builds also
  log a warning at startup for each birdie hook they don't have yet.
- Tested with Hermes Desktop on Linux, with Hermes 0.21.6. Telegram and other messaging
  platforms, the TUI and macOS haven't been tested with a real model.
- It only works on one machine for now.
