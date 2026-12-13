import importlib.util
import json
import signal
import tempfile
import unittest
from pathlib import Path


SPEC = importlib.util.spec_from_file_location("op877_interrupt", Path(__file__).with_name("op877-interrupt.py"))
helper = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(helper)

SESSION = "11111111-1111-1111-1111-111111111111"
POD = "22222222-2222-2222-2222-222222222222"
OPERATION = "33333333-3333-3333-3333-333333333333"


class InterruptTests(unittest.TestCase):
    def setUp(self):
        work = tempfile.TemporaryDirectory()
        self.addCleanup(work.cleanup)
        self.root = Path(work.name)
        self.proc = self.root / "proc"
        self.proc.mkdir()
        self.now = 10 * helper.SECOND
        self.opened = []
        self.closed = []
        self.signals = []
        self.sleeps = []
        self.proof = object.__new__(helper.Proof)
        self.proof.proc = self.proc
        self.proof.clock = lambda: self.now
        self.proof.pause = self.pause
        self.proof.pidfd_open = self.open_pidfd
        self.proof.send = lambda fd, sig: self.signals.append((fd, sig))
        self.proof.close = self.closed.append
        self.proof.home = self.root / "home"
        state = self.proof.home / ".agentd"
        state.mkdir(parents=True, mode=0o700)
        self.proof.directory = self.root / "runtime"
        self.proof.directory.mkdir(mode=0o700)
        self.proof.marker = self.proof.directory / "grace.json"
        self.proof.session, self.proof.pod = SESSION, POD
        self.proof.same_executable = lambda pid, exe: (self.proc / str(pid) / "exe").read_text() == exe
        self.write_json(state / "boot.json", {"daemon": {
            "pid": 22, "start": "220", "sessionUID": SESSION, "podUID": POD,
        }})
        self.write_json(state / "codex-remote-stop.json", {"version": 1, "sessionUID": SESSION, "podUID": POD})
        self.marker = {"pid": 33, "start": "330", "termNS": self.now - helper.SECOND,
                       "sessionUID": SESSION, "podUID": POD}
        self.write_json(self.proof.marker, self.marker)
        self.process(1, 0, "S", (helper.TINI, "--", helper.AGENTD, "run"))
        self.process(22, 1, "T", (helper.AGENTD, "run"))
        self.process(33, 1, "S", helper.WRITER_ARGV)
        self.rescue = (helper.AGENTD, "ctl", "rescue", "--stop-agent", "--codex-stop-operation", OPERATION,
                       "--expected-session-uid", SESSION, "--expected-pod-uid", POD)
        self.process(44, 1, "S", self.rescue)

    def pause(self, seconds):
        self.sleeps.append(seconds)
        self.now += round(seconds * helper.SECOND)

    def open_pidfd(self, pid):
        self.opened.append(pid)
        return 93

    @staticmethod
    def write_json(path, obj):
        path.write_text(json.dumps(obj))
        path.chmod(0o600)

    @staticmethod
    def process_stat(pid, parent, state):
        return f"{pid} (fixture has spaces) {state} {parent} " + "0 " * 17 + str(pid * 10)

    def process(self, pid, parent, state, argv):
        path = self.proc / str(pid)
        task = path / "task" / str(pid)
        task.mkdir(parents=True, exist_ok=True)
        for dest in (path, task):
            (dest / "stat").write_text(self.process_stat(pid, parent, state))
        (path / "cmdline").write_bytes(b"\0".join(a.encode() for a in argv) + b"\0")
        (path / "exe").write_text(argv[0])

    def test_only_bound_rescue_receives_signal(self):
        self.process(45, 1, "S", self.rescue[:-1] + (SESSION,))
        got = self.proof.interrupt(OPERATION, self.now)
        self.assertEqual(self.opened, [44])
        self.assertEqual(self.signals, [(93, signal.SIGKILL)])
        self.assertEqual(self.closed, [93])
        self.assertEqual(got, {"result": "interrupted", "operationID": OPERATION, "podUID": POD,
                               "graceElapsedNS": helper.SECOND, "interruptElapsedNS": 0})

    def test_expired_grace_refused_before_pidfd(self):
        self.now = self.marker["termNS"] + helper.GRACE_SECONDS * helper.SECOND
        with self.assertRaisesRegex(helper.Refused, "grace expired"):
            self.proof.interrupt(OPERATION, self.now)
        self.assertEqual(self.opened, [])
        self.assertEqual(self.signals, [])

    def test_grace_expiring_after_pidfd_refuses_signal(self):
        def open_at_expiry(pid):
            self.now += 2 * helper.SECOND
            return self.open_pidfd(pid)

        self.now = self.marker["termNS"] + 29 * helper.SECOND
        self.proof.pidfd_open = open_at_expiry
        with self.assertRaisesRegex(helper.Refused, "grace expired"):
            self.proof.interrupt(OPERATION, self.now)
        self.assertEqual(self.opened, [44])
        self.assertEqual(self.closed, [93])
        self.assertEqual(self.signals, [])

    def test_total_budget_rechecked_at_signal(self):
        def open_at_deadline(pid):
            self.now += 20 * helper.SECOND
            return self.open_pidfd(pid)

        self.proof.pidfd_open = open_at_deadline
        with self.assertRaisesRegex(helper.Refused, "interrupt deadline"):
            self.proof.interrupt(OPERATION, self.now)
        self.assertEqual(self.closed, [93])
        self.assertEqual(self.signals, [])

    def test_no_rescue_polls_with_sleep_only_to_deadline(self):
        start = self.now
        (self.proc / "44" / "cmdline").write_bytes(b"")
        with self.assertRaisesRegex(helper.Refused, "interrupt deadline"):
            self.proof.interrupt(OPERATION, start)
        self.assertEqual(self.now - start, 20 * helper.SECOND)
        self.assertTrue(all(0 < sleep <= 0.1 for sleep in self.sleeps))
        self.assertEqual(self.signals, [])

    def test_two_qualified_processes_refuse(self):
        self.process(45, 1, "S", self.rescue)
        with self.assertRaisesRegex(helper.Refused, "ambiguous rescue"):
            self.proof.interrupt(OPERATION, self.now)
        self.assertEqual(self.opened, [])

    def test_pid_reuse_after_pidfd_refuses(self):
        def reused(pid):
            path = self.proc / str(pid) / "stat"
            path.write_text(path.read_text().removesuffix("440") + "441")
            return self.open_pidfd(pid)

        self.proof.pidfd_open = reused
        with self.assertRaisesRegex(helper.Refused, "identity changed"):
            self.proof.interrupt(OPERATION, self.now)
        self.assertEqual(self.signals, [])

    def test_unfrozen_supervisor_thread_refuses(self):
        live_thread = self.proc / "22" / "task" / "23"
        live_thread.mkdir()
        (live_thread / "stat").write_text(self.process_stat(23, 1, "S"))
        with self.assertRaisesRegex(helper.Refused, "unfrozen thread"):
            self.proof.interrupt(OPERATION, self.now)
        self.assertEqual(self.signals, [])

    def test_absent_marker_refuses(self):
        self.proof.marker.unlink()
        with self.assertRaises(FileNotFoundError):
            self.proof.interrupt(OPERATION, self.now)
        self.assertEqual(self.opened, [])
