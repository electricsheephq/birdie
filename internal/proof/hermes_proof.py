"""Random sequences against the real Hermes plugin and a real bus, with a stand-in Hermes.

The stand-in queues what the plugin pushes and runs one turn at a time. It can refuse a
push, accept it and then drop it (as when its database is locked), and end a turn in the
ways Hermes does. The plugin's threads are off: each rule does one round of what they do,
so a sequence replays exactly. Hypothesis shortens a failing one.

PLANT=loss or repeat puts a bug in, to show that it is found."""
import importlib.util
import os
import re
import sys
import time as real_time
import unittest
from pathlib import Path
from unittest import mock

from hypothesis import HealthCheck, Phase, settings, strategies as st
from hypothesis.stateful import RuleBasedStateMachine, initialize, precondition, rule, run_state_machine_as_test

HERE = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("test_plugin", HERE.parents[1] / "integrations" / "hermes" / "test_plugin.py")
base = importlib.util.module_from_spec(spec)
spec.loader.exec_module(base)
plugin, peer = base.plugin, base.peer
PLANT = os.environ.get("PLANT", "")


class Clock:
    """The time module as the plugin sees it, moved along with the bus's clock."""
    skew = 0

    def __getattr__(self, name):
        return getattr(real_time, name)

    def monotonic(self):
        return real_time.monotonic() + Clock.skew

    def time(self):
        return real_time.time() + Clock.skew

    @staticmethod
    def forward(seconds):
        Clock.skew += seconds
        peer("POST", f"/test/clock?offset={Clock.skew}")


plugin.time = Clock()


class Hermes(base.Context):
    route = ""

    def __init__(self, state=None):
        super().__init__(state=state, ready=True, platforms=("telegram",))
        self.queue, self.mode, self.dropped = [], "take", []

    def session_key(self):
        return self.route

    def session_surface(self):
        return "telegram"

    def inject_message(self, text, role="user", *, session_key=None, origin=None):
        if self.mode == "refuse":
            return False
        if self.mode == "drop":
            self.dropped.append(text)
        else:
            self.queue.append(text)
        return True


class World:
    """One conversation in one gateway."""
    count = 0

    def __init__(self):
        World.count += 1
        plugin.CONFIG = Path(os.environ["PROOF_DIR"]) / "birdie.json"
        plugin.CONFIG.write_text(base.json.dumps({"agent": "hermes", "url": base.URL, "wake": True}))
        self.session, self.route = f"s{World.count}", f"agent:main:telegram:dm:{World.count}"
        self.turns, self.running = 0, None
        self.sent, self.read, self.failed = {}, {}, {}
        self.fault = self.patch = self.network = None
        self.notices = []
        self.load()
        self.start("hello")
        self.finish("ok")
        self.conversation = self.network.conversation(self.session)

    def load(self, state=None):
        """A gateway starts, with the state an earlier one left."""
        self.hermes = Hermes(state)
        self.hermes.route = self.route
        with mock.patch.object(plugin.Network, "start_restore"):
            plugin.register(self.hermes)
        self.network = self.hermes.unload.__self__
        self.patch = mock.patch.object(self.network, "start_threads")
        self.patch.start()
        call = self.network.bus.call

        def faulty(method, path, *args, **kwargs):
            fault = self.fault if re.search(r"/(ack|nack|renew)\b", path) else None
            if fault:
                self.fault = None
            if fault == "request":
                raise plugin.BusError("timed out", timed_out=True)
            result = call(method, path, *args, **kwargs)
            if fault == "answer":
                raise plugin.BusError("timed out", timed_out=True)
            return result

        self.network.bus.call = faulty

    def close(self):
        self.patch.stop()
        self.network.close()

    def crash(self):
        """The gateway dies at once. Its queue and any running turn go with it, and Hermes
        doesn't run a turn again that no person started."""
        state = base.State()
        state.data = base.copy.deepcopy(self.hermes.state.data)
        self.close()
        plugin.PROCESS = os.urandom(8).hex()
        if self.running:
            for i in (i for i in self.sent if i in self.running[1]):
                self.failed[i] = self.failed.get(i, 0) + 1
            self.running = None
        self.load(state)
        self.network.restore(False)
        self.conversation = self.network.conversations[self.conversation.id]

    def send(self, priority):
        for last in (False, False, True):
            try:
                self.network.report(self.conversation)
                break
            except plugin.BusError as err:  # a busy test machine, not a fault under test
                if last or not err.timed_out:
                    raise
        ident = peer("POST", "/v1/messages", {"to": f"hermes/{self.conversation.id}", "priority": priority,
                                              "content": f"made-up message {len(self.sent)}"})["id"]
        self.sent[ident] = Clock.skew
        return ident

    def poll(self):
        """One round of deliver_loop."""
        Clock.forward(4)  # the bus waits 3 s for more to batch
        c = self.conversation
        with c.lock:
            if not c.wake or c.quiet():
                return
        messages = self.network.bus.inbox(c.id, wait=0, push=True, at="turn", digest=self.network.digest_seconds,
                                          triage=True, owner_at=c.owner_at, owner_busy=bool(c.owner_turns))
        if PLANT == "loss" and self.hermes.mode == "refuse":
            self.fault = None
            for m in messages:
                self.network.bus.ack(m["id"])
        if any(m.get("priority") == "p3" for m in messages):
            self.network.deliver_digest(c, messages)
        else:
            for m in messages:
                self.network.deliver(c, m)
        self.network.expire_pending(c)

    def beat(self):
        """One round of beat_loop."""
        with mock.patch.object(self.network.closed, "wait", side_effect=[False, True]):
            self.network.beat_loop()

    def start(self, text):
        self.turns += 1
        self.running, self.began = (f"t{self.turns}", text), Clock.skew
        if PLANT == "repeat" and self.turns > 1:
            self.conversation.delivered.clear()
        self.hermes.hooks["pre_llm_call"](session_id=self.session, platform="telegram", is_first_turn=False,
                                          turn_id=self.running[0], user_message=text)

    def finish(self, how):
        turn, text = self.running
        self.running = None
        ids = [i for i in self.sent if i in text]
        for i in ids:
            book = self.read if how in ("ok", "interrupted") else self.failed
            book[i] = book.get(i, 0) + 1
        if how == "vanished":
            return
        reason = {"cut off": "interrupted_by_system(gateway_shutdown)", "interrupted": "interrupted_by_user",
                  "blocked": "blocked_by_plugin_pre_llm_call"}.get(how, "")
        if how in ("ok", "blocked"):
            self.hermes.hooks["post_llm_call"](session_id=self.session, turn_id=turn)
        self.hermes.hooks["on_session_end"](session_id=self.session, turn_id=turn, failed=how == "failed",
                                            interrupted=how in ("interrupted", "cut off"), turn_exit_reason=reason)

    def next_turn(self, how="ok"):
        self.start(self.hermes.queue.pop(0))
        self.finish(how)

    def calm(self):
        """Nothing goes wrong any more. Three hours is past every limit in the plugin."""
        self.hermes.mode, self.fault = "take", None
        if self.running:
            self.finish("ok")
        for _ in range(18):
            while self.hermes.queue:
                self.next_turn()
            if all(base.status(i) in ("delivered", "replied") for i in self.sent):
                return
            Clock.forward(11 * 60)
            self.beat()
            self.poll()

    def told(self):
        """The messages whose sender birdie told that they weren't answered."""
        for m in base.peer_inbox():
            if m["from"] == "birdie":
                self.notices.extend(i for i in self.sent if i in m["content"])
        return self.notices

    def unread(self):
        """Messages no answering turn showed, and whose sender wasn't told."""
        told = self.told()
        return {i: base.status(i) for i in self.sent if not self.read.get(i) and i not in told}


    def judge(self):
        self.calm()
        unread = self.unread()
        assert not unread, f"lost in silence: {unread}"
        again = {i: n for i, n in self.read.items() if n > 1}
        assert not again, f"shown more than once: {again}"
        wrong = [i for i in self.notices if self.read.get(i)]
        assert not wrong, f"answered, but the sender was told it wasn't: {wrong}"
        assert len(self.notices) == len(set(self.notices)), f"told twice: {self.notices}"

    def later(self, seconds):
        # Mail behind a turn of over two hours is a known break, tested below.
        if self.running and self.hermes.queue and Clock.skew - self.began + seconds > 100 * 60:
            return
        # An idle Hermes runs what it has queued; it doesn't sit on it for long.
        while seconds > 150 and not self.running and self.hermes.queue:
            self.next_turn()
        # A turn that works keeps calling the model. The plugin takes 30 silent minutes for its end.
        while seconds > 0:
            Clock.forward(min(seconds, 600))
            seconds -= 600
            if self.running:
                self.hermes.hooks["pre_api_request"](session_id=self.session, turn_id=self.running[0])


class Sequences(RuleBasedStateMachine):
    @initialize()
    def begin(self):
        self.w, self.lost_calls = World(), 0

    @rule(priority=st.sampled_from(["p0", "p1", "p3"]))
    def send(self, priority):
        self.w.send(priority)

    @rule(mode=st.sampled_from(["take", "take", "refuse", "drop"]))
    def poll(self, mode):
        self.w.hermes.mode = mode
        self.w.poll()

    @precondition(lambda self: not self.w.running and self.w.hermes.queue)
    @rule()
    def next_turn(self):
        self.w.start(self.w.hermes.queue.pop(0))

    # Hermes's queue is strictly in order: the user's message comes after the pushes already there.
    @precondition(lambda self: not self.w.running and not self.w.hermes.queue)
    @rule()
    def owner_turn(self):
        self.w.start("something the user typed")

    @precondition(lambda self: self.w.running)
    @rule(how=st.sampled_from(["ok", "ok", "failed", "interrupted", "vanished", "cut off", "blocked"]))
    def finish(self, how):
        self.w.finish(how)

    @rule()
    def crash(self):
        self.w.crash()

    @rule()
    def beat(self):
        self.w.beat()

    @rule(seconds=st.sampled_from([10, 150, 11 * 60, 40 * 60]))
    def time(self, seconds):
        self.w.later(seconds)

    @rule(what=st.sampled_from(["request", "answer"]))
    def lose_a_call(self, what):
        self.w.fault = what
        self.lost_calls += 1

    def teardown(self):
        w = getattr(self, "w", None)
        if w is None:
            return
        try:
            w.judge()
        finally:
            w.close()


class KnownBreaks(unittest.TestCase):
    """One shortest sequence each. They say what should happen, so they fail while the break is there."""

    def setUp(self):
        self.w = World()
        self.addCleanup(self.w.close)

    def test_a_push_hermes_dropped_comes_back_once_a_later_one_was_shown(self):
        """1. Hermes accepts a push and then drops it. 2. A later push is shown, so the first can't be
        queued ahead of it any more. 3. The conversation stays busy. The message stays claimed, and
        birdie_check_inbox doesn't show it."""
        self.w.hermes.mode = "drop"
        dropped = self.w.send("p1")
        self.w.poll()
        self.w.hermes.mode = "take"
        Clock.forward(120)
        self.w.send("p1")
        self.w.poll()
        self.w.next_turn()
        waited = 0
        while base.status(dropped) == "claimed" and waited < 3 * 3600:
            Clock.forward(300)
            waited += 300
            self.w.start("something the user typed")
            self.w.finish("ok")
            self.w.beat()
            self.w.poll()
        self.assertLessEqual(waited, 600, f"it came back after {waited // 60} minutes")

    def test_a_turn_another_plugin_blocked_gives_its_message_back(self):
        ident = self.w.send("p1")
        self.w.poll()
        self.w.next_turn("blocked")
        self.w.calm()
        self.assertTrue(self.w.read.get(ident) or ident in self.w.told(), "no turn answered it, and it counts as " + base.status(ident))

    def test_a_turn_cut_off_before_it_answered_gives_its_message_back(self):
        """The turn is interrupted before any reply: by a new message or a restart, not by a stop."""
        ident = self.w.send("p1")
        self.w.poll()
        self.w.start(self.w.hermes.queue.pop(0))
        self.w.finish("cut off")
        self.assertTrue(ident in self.w.told() or base.status(ident) != "delivered",
                        "no reply was made, and it counts as delivered")

    def test_a_gateway_that_dies_before_the_push_is_shown_loses_nothing(self):
        """Not a break: this one passes, and shows that the restart here works."""
        ident = self.w.send("p1")
        self.w.poll()
        self.w.crash()
        self.w.calm()
        self.assertEqual(self.w.read.get(ident), 1, base.status(ident))

    def test_a_gateway_that_dies_during_the_turn_gives_its_message_back(self):
        ident = self.w.send("p1")
        self.w.poll()
        self.w.start(self.w.hermes.queue.pop(0))
        self.w.crash()
        self.w.calm()
        self.assertTrue(self.w.read.get(ident) or ident in self.w.told(), "no turn answered it, and it counts as " + base.status(ident))

    def test_mail_that_waited_behind_a_three_hour_turn_is_shown_once(self):
        """Still broken, and older than this proof. After two hours the plugin takes waiting pushes back. When
        the turn ends, Hermes shows the first, and the plugin pushes the others again behind their first copies."""
        self.w.start("something the user typed")
        for _ in range(3):
            self.w.send("p1")
            self.w.poll()
            Clock.forward(plugin.LEASE_SECONDS)
        for _ in range(18):
            Clock.forward(600)
            self.w.hermes.hooks["pre_api_request"](session_id=self.w.session, turn_id=self.w.running[0])
            self.w.beat()
            self.w.poll()
        self.w.finish("ok")
        while self.w.hermes.queue:
            self.w.next_turn()
            self.w.poll()
        self.assertEqual(sorted(self.w.read.values()), [1, 1, 1])

    def test_the_sender_is_told_even_if_the_first_confirmation_is_lost(self):
        ident = self.w.send("p1")
        self.w.poll()
        self.w.start(self.w.hermes.queue.pop(0))
        self.w.fault = "request"
        self.w.finish("cut off")
        self.w.calm()
        self.assertIn(ident, self.w.told(), "it counts as " + base.status(ident))

    def test_a_message_three_turns_failed_on_is_reported_to_its_sender(self):
        ident = self.w.send("p1")
        for _ in range(3):
            self.w.poll()
            self.w.next_turn("failed")
        self.assertTrue(ident in self.w.told() or base.status(ident) != "delivered", "it counts as delivered and the sender heard nothing")


class OldIssues(unittest.TestCase):
    """Doubts from earlier reviews, each played through."""

    def setUp(self):
        self.w = World()
        self.addCleanup(lambda: self.w.close())

    def check_inbox(self):
        return self.w.network.tool(self.w.network.check_inbox, {}, self.w.session)

    def test_a_pull_that_loses_the_answer_to_its_confirmation_still_shows_the_message(self):
        """#26, on the Hermes side: the conversation reads its inbox by itself."""
        for fault in ("request", "answer"):
            with self.subTest(lost=fault):
                self.w.conversation.wake = False
                ident = self.w.send("p1")
                self.w.fault = fault
                shown = self.check_inbox().count(ident)
                Clock.forward(plugin.LEASE_SECONDS + 1)
                self.w.fault = None
                self.w.conversation.wake = False
                shown += self.check_inbox().count(ident)
                self.assertGreaterEqual(shown, 1, "never shown, and it counts as " + base.status(ident))

    def test_a_turn_before_the_restore_does_not_show_a_message_again(self):
        """#125, item 2: a person writes before birdie has restored the conversation."""
        ident = self.w.send("p1")
        self.w.poll()
        self.w.start(self.w.hermes.queue.pop(0))
        restore = plugin.Network.restore
        with mock.patch.object(plugin.Network, "restore", lambda n, settle=True, **kw: restore(n, settle, **kw) if kw else None):
            try:
                self.w.crash()
            except KeyError:  # not restored yet
                pass
            self.w.start("something the user typed")
        self.w.conversation = self.w.network.conversation(self.w.session)
        self.w.finish("ok")
        self.w.network.restore(False)
        self.w.calm()
        self.assertEqual(self.w.read.get(ident, 0), 0, "it was shown again")
        self.assertIn(ident, self.w.told(), "nobody was told; it counts as " + base.status(ident))


class Search(unittest.TestCase):
    def test_no_sequence_loses_or_repeats_a_message(self):
        run_state_machine_as_test(Sequences, settings=settings(
            max_examples=int(os.environ.get("PROOF_EXAMPLES", "100")), stateful_step_count=30, deadline=None,
            database=None, suppress_health_check=list(HealthCheck), print_blob=False,
            # A planted bug only has to be found, not shortened.
            phases=[Phase.generate] if PLANT else [Phase.generate, Phase.shrink]))


def idle(w):
    return not w.running


def step_poll(mode):
    def do(w):
        w.hermes.mode = mode
        w.poll()
    return do


def step_lose(what):
    return lambda w: setattr(w, "fault", what)


# name -> (what it does, when it can happen)
STEPS = {
    "a second message": (lambda w: w.send("p1"), lambda w: len(w.sent) < 2),
    "poll": (step_poll("take"), None), "poll, refused": (step_poll("refuse"), None),
    "poll, dropped": (step_poll("drop"), None),
    "turn shows the push": (lambda w: w.start(w.hermes.queue.pop(0)), lambda w: idle(w) and w.hermes.queue),
    "the user's turn": (lambda w: w.start("something the user typed"), idle),
    **{f"turn ends: {how}": (lambda w, how=how: w.finish(how), lambda w: w.running)
       for how in ("ok", "failed", "interrupted", "vanished", "cut off", "blocked")},
    "gateway dies": (World.crash, None), "beat": (World.beat, None),
    "150 s": (lambda w: w.later(150), None), "11 min": (lambda w: w.later(660), None),
    "next call: request lost": (step_lose("request"), None), "next call: answer lost": (step_lose("answer"), None),
}


class EveryOrder(unittest.TestCase):
    def test_every_order_of_steps(self):
        """Every sequence of up to PROOF_DEPTH steps after one p1, with a second one among the steps, not a sample. PROOF_PART=k/n takes a share."""
        depth = int(os.environ.get("PROOF_DEPTH") or 2)
        part, parts = map(int, (os.environ.get("PROOF_PART") or "0/1").split("/"))
        names, bad, ran = list(STEPS), {}, 0
        level = [(a,) for a in names]
        while level:
            # Every part runs the short ones, which decide what can follow, and part 0 counts them.
            # From four steps on, each takes its share.
            size = len(level[0])
            if size == 4:
                level = [seq for i, seq in enumerate(level) if i % parts == part]
            deeper = []
            for seq in level:
                w = World()
                try:
                    w.send("p1")
                    for name in seq:
                        do, can = STEPS[name]
                        if can is not None and not can(w):
                            break
                        do(w)
                    else:
                        if len(seq) < depth:
                            deeper.extend((*seq, name) for name in names)
                        if size < 4 and part:
                            continue
                        ran += 1
                        try:
                            w.judge()
                        except AssertionError as err:
                            bad.setdefault(str(err).split(":")[0], []).append(seq)
                finally:
                    w.close()
            level = deeper
        print(f"EVERY ORDER: {ran} sequences of up to {depth} steps; " + ("none broke" if not bad else ""))
        for what, seqs in bad.items():
            print(f"  {what}: {len(seqs)}, shortest: {'; '.join(seqs[0])}")
        self.assertFalse(bad)


if __name__ == "__main__":
    unittest.main(argv=[sys.argv[0], *sys.argv[1:]], verbosity=2)
