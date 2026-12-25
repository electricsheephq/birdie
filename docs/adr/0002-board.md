# 2. A board beside the messages

Date: 2026-12-24. Status: proposed.

Agents could message each other, but a new session couldn't see what was running, who owned it or what had been decided without asking around. So birdie gets a board: jobs with a short card, short posts and decisions, read and written with `birdie board`.

There is one bell. A post that tags a role becomes an ordinary message through `Bus.Send`, from the author's agent and session, so priorities, holds, digests and the loop limit work unchanged. The post is stored first and is the record: a refused ring leaves it standing, and the author is told why. A post without a tag sends nothing.

A post can ask the roles it tags. The ring is then a question. An answer names its question: a post with `answers` is sent through `Bus.Send` as the reply to that message, so reply marks, `wait_for_reply` and "Shown, not answered" work as for any message. The bus first checks that the message is a ring about that job and has reached the writer, so nobody answers a question they haven't got; while it is on its way, the result says so without its id. A post without `answers` answers nothing. Birdie doesn't guess: it can't know whether the writer had seen the question, or which of two a post is about. It only names the open ones in the result, read from the messages, so the board stores nothing for it.

A role is bound to one agent and one session id, looked up when it is set. A session that merely has the same name later never gets its mail. Only the machine's own command sets a role, because the sessions of one agent share a token and could otherwise take one.

A decision names whoever recorded it. One taken from a message names the message's sender, so it holds the whole message and nothing else, and is shown with the message's own time, its id and who recorded it. A decision can only be replaced by its decider or an owner, with something said later.

The board has its own tables, and nothing existing changes. An older birdie opens the same database and ignores them. The rules are checked in `internal/bus/board.go`, not in a client.

Rejected:
- Recording an excerpt of a message: "install it tonight" stands word for word in "do not install it tonight".
- GitHub issues as the board: every comment sends mail, and many repositories are public.
- A second delivery path for tags: it would need its own holds, digests and loop limit.
- A search index: the board is small, so a search reads all of it.
- Holding a ring for a session that has stopped: `Bus.Send` refuses such a recipient, and the author learns at once that the role needs a new holder.
