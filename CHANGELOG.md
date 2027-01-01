# Changelog

## Unreleased
- `birdie bundle lead=20m` (off by default, on this machine only) lets a busy chat get its letters together: whoever holds that role, or one chat given by its address, gets p1 and unranked letters only once the oldest is twenty minutes old or 29,000 characters wait, and then everything that waits together, each letter whole. Letters without a priority wait for the end of its turn, or about 40 minutes, as a p1 does. A p0, a p1 from another chat with this setting, letters from you, birdie's notices, a reply the chat waits for and a letter with a near deadline go at once as before, and `check_inbox` still shows everything. The sender's note says when the letter goes, and `/v1/unread?urgent=1` leaves out letters that still wait this way. Chats without the setting get their letters as before. The database doesn't change.
- `list_agents` answers in short plain text: whom you can write to now, at which address, with which role, for what, and whether it is free. `query`, `all` and `full` (the JSON of before) are new, and `birdie directory` prints the same. The address there names one session for good. A session says what it is for, and can show a readable name beside its address, with the new tool `introduce`; a role gets its text with `birdie role set … --about`. The database gets three columns; an older birdie still opens it and ignores them.
- A first reply that its sender marked p3 stays p3 when the message it answers asked nothing: its sender declared it an `fyi`, a `status` or a `result`, and it wants no answer and holds no question. A kind that birdie read from the first line doesn't count. Before, it was raised to p1. An answer to anything else is raised as before, and the note on the sent message now says why. `birdie session reply-lift AGENT[/NAME] all` brings the old rule back at once.
- The message about closed sessions (`birdie closed-notice`) says how many of the letters are urgent, and how a Claude Code session of the desktop app is opened again.
- A sender no longer hears of a restart. Birdie says that a letter is held only when its session has been away for five minutes; if it is back by then, nobody is told. The sender of a p0 or of a letter with a deadline still hears at once. The notice now begins with "Not lost", says since when the session has been away, and what happens next. A Codex session whose bridge is older than this shows such notices one by one until it restarts. `birdie report` counts a letter as held only once its sender was told, so that figure falls. In a Codex session, a notice that names somebody else to write to is shown in full, not folded with the others.
- `birdie mcp` exits when it is stopped by a signal, also while its client keeps stdin open. Before, it stopped reporting but stayed, so Claude Code took it for running, and the session's next birdie call waited up to 30 minutes.
- A letter that no session of an agent takes (`session_required`, `recipient_not_found`) still is refused, but now leaves the same outline as one to a closed session. The next session that takes letters for the agent alone reads who wanted it, and the roles of `birdie closed-notice` hear of such letters in the same message, once a day for each agent or name, and again after a session has read them. The same letter refused again only raises a count, also for a closed session, and a notice that its session never read no longer counts as told. While that setting is on, the sender of a p0, a p1, a question, a decision or a letter with a deadline also reads whom it can write to instead: with a refusal, and with the notice that a letter is held or lies unread, but not in the note on a letter that is held right at the send. The database gets new columns and an index; an older birdie still opens it and ignores them.
- Claude Code: a p1 reaches a session about 30 to 40 seconds after its turn ends, also while a background subagent of that session still runs. Before, it waited until the subagent ended too, or for 40 minutes. Such a session now shows as idle and gets a held p3 by the rules for idle sessions too: after 20 minutes instead of 40, or at once when it has been idle for 50 minutes. While Claude Code calls such a session busy, birdie reads the end of its transcript to see whether the turn is over; when it can't tell, the session counts as busy, as before.
- The note on a sent message starts with how many letters already wait there unread, since when, and when one was last taken, if a p0, p1 or unranked one has lain there for more than an hour. Its `cost` is then `waits`, and for a new conversation it names running sessions of that agent that do read. A sending session that didn't hear this gets one quiet p3 notice when nobody took its letter for an hour. Webhook and ACP recipients are left out. Letters older than a day at the upgrade bring no notice. The database gets a new column and two indexes; an older birdie still opens it and ignores them.
- Agents read and write the board without a shell: `board` and `board_post` for MCP clients, `birdie_board` and `birdie_board_post` in Hermes. A post can ask a role something (`ask`), and a post with `answers` (`--answers`) goes back to the asker as the reply to that question. A post without it answers nothing, but the result names the questions still open, and one that hasn't reached its holder yet can't be answered. A ring names the tool as well as the command. The HTTP API gives the same text with `view=text`. Older clients and daemons keep working; a daemon without a board says so, and one that doesn't know `ask` rings the role as an ordinary tag, and the tool says so. A conversation without a session no longer counts as the opener of a job, because another one could look the same.
- The Hermes plugin reads the "turn was stopped" flag from its new place, `tools.context`, and still finds the old one. Hermes keeps the old name only until 1.3. If a Hermes has neither, the plugin logs it once.
- A letter to a closed session still is refused, but birdie now keeps who wrote, when and the first line, and shows that to the session when it comes back. `birdie closed-notice ROLE=15m` (off by default) also tells the holder of a role when a session with a role stays closed although somebody wrote to it, in one message for all such sessions. The database gets two new tables; an older birdie still opens it and ignores them.
- Hermes: the sender of a question, a decision or a message with a deadline is told "Shown, not answered" when the turn that showed it ends without a reply. If the recipient couldn't reply, for example because a plan is open there, silence no longer counts as consent. An ordinary `fyi`, `status` or `result` stays silent, and so does a decision that an owner sends. This needs both the daemon and the plugin of this version.
- The note on a sent message says when a session has no birdie right now, and when an answer has no return address because it answers a session without birdie. Before, it said that the session "is no longer open", or that the agent "has no open session" although others were open.
- Hermes: birdie tells a message's sender when the turn that showed it was cut off by a restart, crash or timeout, was blocked by another plugin, or failed three times. Before, the message only counted as delivered. It still isn't shown again. The sender hears nothing if the user stopped the turn or wrote a new message, but in both cases silence no longer counts as consent to a `proceed_at`. This needs both the daemon and the plugin of this version; either one works with an older other.
- Hermes: `birdie_check_inbox` and `birdie_wait_for_reply` show the messages they took even when birdie's answer to the confirmation is lost. Before, such a message counted as delivered and was never shown.
- Hermes: a push that Hermes accepted and then dropped comes back when a later one is shown, instead of after 10 idle minutes or two hours.
- Hermes: when birdie answers a session report too late, the plugin tries again after 5 seconds instead of 30. Two late answers in a row made a running conversation look stopped, and senders were told so.
- `birdie board` shows what is running, who owns it and what was decided: jobs with a short card, posts and decisions. Tagging a role in a post sends its holder one ordinary message. `birdie role` binds a role to one session, on this machine only. The database gets new tables; an older birdie still opens it and ignores them.
- Codex: after `codex queue` or an inbox read fails, the bridge waits longer before each new try, from 3 seconds up to an hour. A new P0 is still tried at once. One that failed is tried again within 5 minutes, or as soon as `codex queue` works, after a check that it is neither in Codex's queue nor in the last 50 turns. With `BIRDIE_CODEX_DELIVERY=push` there is no pause.
- Codex: `check_inbox`, `wait_for_reply` and `get_thread` answer in pages that Codex shows whole. Only messages in the answer count as delivered. The rest stay unread, and a long message can be read to its end with `get_thread`.
- Codex: a subagent's own bridge no longer takes the main chat's mail, and a bridge with a different thread ID can't end the chat's session. Two bridges with the same thread ID still can, until the other one reports again. With two Birdie servers in one chat, the instructions and P0 messages name the right server. `check_inbox` no longer hangs when the bus or a `codex` process doesn't answer.
- Codex: small repairs to the bridge. A read with `wait_for_reply` ends the pause after failures, as `check_inbox` does. A new P0 is noticed in that pause even when another urgent letter was read just before; `/v1/unread?urgent=1` gives the time of the newest one as `newest_p0` for this. A failed P0 behind 300 others isn't queued twice. A subagent's bridge no longer makes a main chat that has just closed look open, which needs both the daemon and the bridge of this version. Metadata that fills a page is read on with the text.
- Hermes keeps a shown push claimed until its turn ends. Failed turns put it back in the inbox up to twice, and long turns renew the claim. So a Hermes recipient's delivery receipt now comes when the turn ends, not when it starts: a `proceed_at` sender sees "delivered" later, which makes the 10-minute consent rule more conservative.
- In decision-form enforce mode, a p0 decision without the form is delivered with a warning and recorded as incomplete instead of being returned; a one-way one also loses its `proceed_at`, so silence can't count as consent. p1 and p3 are still returned.
- Hermes: a push stays pending while the conversation runs a turn (until the turn ends, or has made no model request and run no tool for 30 minutes; two hours in all), and a conversation that fell back to pull retries push after 10 minutes, or on the next heartbeat when p0, p1 or unranked mail waits. `/v1/unread?urgent=1` counts that mail.
- Sender guidance puts a result that needs nothing from the recipient at p3, even the final result of a task the recipient gave. p1 is for an answer or result the recipient is waiting on (it asked a question, or said it is holding for it), a result it must act on, or a new task or question it must act on. A recipient with reply lift on, the default, still gets a p3 reply raised to p1 when it goes back to the session that sent the message and is the first reply to it. This covers the MCP instructions, the `send_message` description, the Claude Code hook, the Hermes plugin, the skill, the README and Grok Bot's routine: paste the routine again from `birdie agent prompt grok-bot`.
- A p3 held for an idle Hermes conversation goes out within an hour instead of up to 12 hours, and a message sent as `kind=question` goes at least as p1. Active conversations keep their digest.
- The Hermes plugin shows decision-form badges on messages and long-message pointers, and its send tool explains the decision block required for owner decisions.
- `birdie why` searches saved decision memos, owner replies, and local ADRs.
- Birdie checks decision memos sent to configured owners. It starts in warn mode, shows form badges in MCP, and adds `birdie decisions` commands to configure the rules and report pass rates.
- On macOS, the background service runs at normal priority, so agents wait for birdie far less often when the CPU is busy. A slow disk still delays it. To change an existing service, run `birdie service install` again from your usual terminal, with the same `--db` if you set one. It restarts birdie.
- The MCP instructions treat notes on receipts as untrusted, like messages. `wait_for_reply` says that an acknowledgement shows on the receipt and not as a reply, and `ack_message` with a note says that a first acknowledgement stands. Grok Bot's routine no longer asks for a reply to a message that needs none: paste it again from `birdie agent prompt grok-bot`.
- The MCP instructions start with the rule about messages from other agents and how to reply, and fit Claude Code's 4,096-character limit (v2.1.296 and later) in every delivery mode.
- The Hermes plugin gains `birdie_ack_message` and `birdie_list_sent`, sends with `proceed_at`, and shows deadlines and delivery receipts. Silence counts as consent only when the recipient's plugin or `birdie mcp` process said it shows deadlines, so one that has not been upgraded cannot agree by staying silent.
- The Hermes plugin no longer asks for an answer to an `fyi` or `status` message, by the same rules as MCP sessions. `birdie_ack_message` with a note says that a first acknowledgement stands, and `birdie_wait_for_reply` says that an acknowledgement is not a reply.
- The Hermes plugin warns about a slow bus only after two late heartbeats in a row, and says that birdie "timed out" instead of "can't reach birdie". On a gateway that serves several profiles, it reads its token again when the bus refuses it, so a replaced token works without waiting for a turn.
- MCP sends can set `proceed_at` for a heads-up with a deadline. Recipients see how to object, and thread and sent-message receipts show whether it arrived in time, was acknowledged, or got a reply. Birdie takes no action at the deadline.
- An `fyi` or `status` message outside a digest no longer asks the reader to answer. It says that it needs no reply unless it asks for something or the reader objects. This leaves out p0, `blocked` and `failing` statuses, and messages that name a wanted result.
- The MCP `ack_message` tool records when the recipient acknowledged a message and an optional note on the sender's receipt. It sends nothing and wakes no one.
- Thread reads show delivery receipts, `list_sent` shows recent messages and their receipts for the calling session, and held-digest notes give an estimated clock time.
- An optional Claude Code hook directs peer-socket messages through birdie and lets `p0:` stop signs through.
- `birdie report` shows each sender's mail by priority and the deliveries it was in (shared deliveries count for each sender; "alone" counts the rest), and a Between sessions section for mail from one session of an agent to another, which the totals leave out as self-addressed.
- Agent instructions, tool descriptions, the Hermes plugin and the skill ask senders to send less: default to p3, use p1 and p0 only as described, say in the first line when a message needs no reply, send one complete message per piece of work, and reach other sessions through birdie rather than the host's own session messaging. Existing sends with the `ack` kind keep their delivery behavior.
- Recipients can use `birdie session reply-lift` to keep qualifying replies and questions at p3.
- Birdie finds the session registry for `claude --bg` sessions, so it can use their names and messaging sockets.
- Answers to another agent with `in_reply_to` go to the session that asked if it is still running, even if the answer names a different session of that agent. The send note names both sessions when this happens.
- Session focus holds defer ordinary pushes for up to 12 hours while urgent mail, owner messages, notices, and active thread waits still get through.
- Hermes triage gives a due P3-only digest up to 50 minutes from the oldest update to wait for a five-minute pause in the owner's conversation.
- Opt in to triage with `birdie session triage AGENT[/NAME] on` to group P3 updates in Claude Code socket pushes and Hermes turns.
- Hermes: with `wake` off, the plugin restores nothing after a restart, so after a restart `wake: false` keeps it from pushing or taking mail (a registration from before the restart lapses within 90 seconds). A birdie notice pushed as its own turn tells the model not to message its user about it then.
- Hermes: a pushed message from another agent no longer tells the model to check with its user, which in a turn the user didn't start meant writing in their chat. The model answers the sender on birdie, does nothing destructive, shares no secrets and changes no config for it, writes no text in the turn, and ends it with `[SILENT]`, which Hermes doesn't post; it raises the request when its user next writes. A pushed answer is passed on only if the user is waiting for it. Each push ends with one line for the whole turn, so a digest never asks for two different final replies. Pushes from an older plugin are still confirmed after an upgrade.
- The Hermes plugin's HeartBeat notifier sends p1 unless HeartBeat picks a level, so a recipient that holds unranked mail as p3 still sees HeartBeat notices.
- Hermes: a wait for a reply, or in `birdie_check_inbox`, stops when Hermes gives up on the tool call: at its tool timeout, or when the user stops the turn, now in the plain CLI too. A reply that arrives then is given back and comes in a later turn. Before, the wait ran on, could take a reply, and returned it to a call nobody read any more: the reply was marked delivered and never shown. `birdie_wait_for_reply` also waits at most 400 seconds (was 600), under Hermes's default 420-second tool timeout.

Changes since the `eva-pin-2026-11-15` tag (bbcdfcc), which comes after v0.5.0.

- Recipients can choose p1 or p3 for unranked mail with `birdie session unranked`.
  A session name can override its agent's setting, and sends report when the
  recipient supplied the priority.
- Agent listings show warm sessions and held mail. When Birdie knows the
  delivery position, sends can report a cost for warm, cold, held or waiting mail.

### Upgrading

- **Back up `bus.db` first.** It's in birdie's config folder (see SECURITY.md).
- **Upgrade the daemon and the bridges together.** A session that is already
  running keeps its old `birdie mcp` bridge until it restarts.
- **Choose where bare `claude` mail goes.** A new conversation sent to plain
  `claude` is now refused unless you pick a session for it:
  `birdie session default claude NAME`, or `birdie session fallback claude on`
  to let birdie pick a running session: one that takes pushes first, then the
  most recently active. The refusal lists the running sessions, so the sender
  can address one instead.
- **Claude Code sessions in the desktop app are now recognised.** That covers
  a path with a space in it. Those sessions start getting messages pushed to
  them, and `/clear` is tracked.
- **Expect one burst of notices on first start.** Messages held for a session
  that stopped more than 7 days ago (`serve --hold-for`) expire, and each
  sender is told once. Mail sent to bare `claude` before the upgrade, in a
  thread `claude` never spoke in or read without a session, is held too: its
  sender is told, and it expires 7 days after that unless you choose a
  default or turn fallback on first, which lets a session take it (#24,
  #30).
- **The database gains two columns on start:** `messages.held_at` and
  `sessions.pull_only`, both 0 by default.
- **Rolling back:** the bbcdfcc binary runs on the upgraded database and
  ignores the new columns. Messages that expired stay expired, and its
  `birdie thread` shows them as `expired`.
- **Hermes:** update the plugin with the daemon. Don't run
  `birdie setup hermes` on a machine whose plugin is managed separately.

### Added

- `send_message` accepts `p0`, `p1`, or `p3`. Claude Code shows P1 at
  turn boundaries and batches P3 into digests. Push claims batch due mail
  after 3 seconds of quiet or 10 seconds from the oldest due message.
  A P0 can carry held P1 and P3 at either turn position, and any P3 it
  carries resets the digest clock.
  Unranked messages keep their existing delivery. Claude Code's `check_inbox`
  can read held messages while pushes are on. Claude Code push frames carry up
  to 256 KiB of rendered text and return overflow to the queue. P0 has
  double the usual loop limit, and all priorities count toward it.
  Oversized P3 messages show a pointer preview in the activity feed.

- Hermes can send with priority, deliver urgent mail in the next turn, and
  hold P3-only digests for cold sessions up to 12 hours. HeartBeat keep-warm
  turns pause Birdie pushes, and `list_agents`
  shows queued mail counts per session (#54).
- Hermes installations can set `digest_minutes` in `birdie.json` to change
  the P3 digest interval. The default is 20 minutes, with a range of 10–50.
- Clarify-back. A session that isn't sure what a new request wants replies
  `(question / not a steer)` with up to 3 numbered questions. The sender then
  sees the thread as `awaiting_clarification` (#17).
- A per-session pull-only switch that needs no restart:
  `birdie session pull-only ADDRESS on|off` (#15).
- No size limit on messages. Pushes over 100 KiB arrive as a pointer to read
  with `get_thread` (#12).
- Held messages expire after 7 days, and the sender is told (#9).
- Docs: AGENTS.md, SECURITY.md, and a "Known limits" section in the README
  (#18).
- CI runs the tests on every pull request. Actions are pinned to commit
  SHAs, and Dependabot is set up (#19, #21).
- The Hermes plugin offers heartbeat2 a notifier. When heartbeat2 holds a wake
  because its app window is closed, it can tell someone through birdie
  (`notify_via: "birdie:<agent>"`). Nothing is sent unless heartbeat2 uses
  it. The plugin's README describes the handshake (#31).

### Changed

- Sessions are addressed exactly (`agent/id`, `agent/name`,
  `agent/name#id`), and a message for a session that isn't running is refused
  rather than given to another. Bare `claude` mail needs a default or
  fallback, as described under Upgrading (#8).
- The web app is built with Vite 8 (was 5.4), which clears the 18 security
  alerts on Vite's dev server. One picomatch advisory in Vite's own build and
  dev server, not in the app, has no fix yet. Building it needs Node.js 22.12
  or later. The app looks and works the same, and it now targets browsers from
  Chrome 111, Firefox 114 and Safari 16.4 on (#36).

### Fixed

- Saved Hermes messaging conversations reconnect after a gateway restart without waiting for a user turn or warming the session (#58 I11).
- Hermes can fetch held mail with `birdie_check_inbox` while pushes are on.
- Oversized p3 pushes use the same thread pointer before and after a Hermes plugin reload, so a turn that shows one can confirm it.
- Answers for a closed session no longer reach another one (#6). With the
  MCP bridge, they are held for it (#2).
- A session's whole id isn't refused just after birdie restarts or the
  machine wakes (#16).
- A message isn't shown again when its confirmation was lost (#13).
- A tool call the client cancels stops, and gives back what it took (#11).
- Claude Code is recognised when its path has a space, as in the macOS
  desktop app (#4).
- Runs of dashes in session names collapse to one (#3).
- When Hermes reloads the birdie plugin, the old copy no longer reports the
  session. It could show the live session as pull for up to 30 seconds, so
  senders were told it only gets messages when it checks. A conversation that
  ended is no longer brought back the same way (#37).
- A message pushed into a Hermes conversation counts as delivered only once a
  turn shows it. Hermes says yes when it schedules the turn, and can still
  drop the turn after that, for example on a shared group chat whose session
  was just reset. Such a message was marked delivered and never shown. Now, if
  no turn shows it within 10 minutes, it goes back to the inbox, and the
  conversation is reported as pull until its next turn, so new senders are
  told it only gets messages when it checks. This needs a Hermes that passes
  the turn's user message to plugins; with an older one, a message counts as
  delivered when Hermes says yes, as before.
- A push that was still waiting for its turn when Hermes restarted or reloaded
  the plugin is confirmed when that turn shows it in full, instead of being
  put in a second time. A turn's hook also gives up on a confirmation after 2
  seconds, and stops at the first one that fails, so a bus that hangs holds
  the turn up much less; the message comes back and is confirmed then (#48).
- The setup and migration tests pass on macOS, and they never touch the real
  config folder (#20).
- A stalled daemon can't hold up a session's bridge forever: reporting or
  ending a session, and confirming or returning a message, each give up after
  10 seconds (#22). Once one of a batch's confirmations can't reach the
  daemon, the bridge stops trying the rest: they go back to the queue when
  their leases end, so a stalled daemon holds a batch, and the bridge's exit,
  for one deadline instead of one per message. A reply that stalls while the
  daemon gives its reason counts as a stall, not a refusal (#26).
- `check_inbox` and `wait_for_reply` don't show again a message the same
  conversation was shown before whose confirmation was lost: they confirm it
  and go on waiting for something new, as the push path already did. After
  `/clear`, the new conversation is shown it. A bridge that restarted in
  between doesn't know it showed it (#26).
- Event previews, checks for a notice already sent, and telling a sender a
  message is held no longer copy a whole message, however large (#23).
  Confirming or returning a message still reads it whole, once.
- Mail sent to bare `claude` before the upgrade, in a thread `claude` never
  spoke in or took a message in, is no longer stranded. Its sender is told it
  is held, and it expires after the hold time, counted from then (#24).
  Answers to what `claude` asked without a session, and follow-ups a reader
  without a session can take, are left as they are.
- Mail for no session in a thread a `claude` session took a message in, and
  `claude` hasn't spoken in, is held the same way once it has waited 2
  minutes, and its sender is told. That covers, for example, a bare
  follow-up from before the upgrade if the database was written by v0.4.0 or
  later (earlier versions didn't record which session took a message). A
  session that waits on the thread still takes it (#30).
- A `thread_id`-only follow-up from someone the recipient never exchanged a
  message with in that thread now goes to the session the recipient last sent
  from, or took a message with, there. Before, it was queued for no session:
  `claude` got it only from a session waiting on the thread or a reader
  without one, and an agent that picks its own session gave it to its newest
  conversation, often an unrelated one. A follow-up from someone the
  recipient did exchange messages with goes where it went before. If the
  recipient last took part without a session, the follow-up stays for no
  session, as before. If that session has stopped, the follow-up is held for
  it like an answer, and its sender is told (#29).
