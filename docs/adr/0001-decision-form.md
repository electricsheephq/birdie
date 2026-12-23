# 1. A form for decisions sent to owners

Date: 2026-12-15. Status: accepted. Ref: birdie:msg_c9aaf249f9cd54cc8d17e41e (the design), birdie:msg_6939e145f7913815ef912055 (the merge of the check)

Decisions that agents sent to an owner rarely said how to reply or how to undo the change. Of the 125 sent to Eva from 1 to 15 Dec, 7% said how to reply and 14% how to undo, and none had all the fields of the decision block. So birdie now checks a `kind=decision` message addressed to an owner (the `owners` setting, default `eva`) for that block when it is sent. It doesn't check messages from an owner, any other kind, delivery or priority.

The check starts in warn mode: the message is delivered, the sender is told what is missing, and the owner sees a badge. Enforce mode refuses an incomplete message without waking the owner. Only the owner switches to it, once 80% of decisions pass for 2 days in `birdie decisions report`.

Amended 2026-12-16 (Ref: birdie:msg_c62b79ac9103b5b1b23fd20a): enforce mode never returns a p0, so an urgent ask doesn't wait for a resend. A p0 without the form is delivered with the warning and recorded as incomplete. A one-way p0 loses its `proceed_at`, so it still never goes ahead on silence.

A one-way door must say `WAIT: holding`, so it never goes ahead on silence. The reminder to use the block is in the `send_message` tool's description of `kind=decision`, not in the server instructions, which are near Claude Code's 4,096-character limit.

Amended 2026-12-23 (Ref: birdie:msg_99a5ea0c405e88c60978376d): a one-way door also needs a `PLAN` line in the block. It links the plan file by its full path, or says `none, because` and why. Of 25 one-way decisions sent to Eva in the week before, 2 had one. The setting `one_way_needs_plan` turns it off.

Rejected:
- Checking every `kind=decision`: it would refuse the owners' own answers.
- Enforcing from day one: no past decision would have passed.
- A hard length limit: a full memo may be long, and only the block over 1,500 characters is flagged.
