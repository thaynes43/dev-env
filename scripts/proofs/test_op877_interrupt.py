import contextlib
import importlib.util
import io
import json
import signal
import tempfile
import unittest
from pathlib import Path
from unittest.mock import call, patch


SPEC = importlib.util.spec_from_file_location("op877_interrupt", Path(__file__).with_name("op877-interrupt.py"))
helper = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(helper)

SESSION = "11111111-1111-1111-1111-111111111111"
POD = "22222222-2222-2222-2222-222222222222"
OPERATION = "33333333-3333-3333-3333-333333333333"


class ProofIdentityTests(unittest.TestCase):
    def test_constructor_refuses_out_of_scope_fixtures(self):
        doc = {"sessionUID": SESSION, "codexStopRecovery": True, "agent": "codex", "mode": "remote"}
        runtime = Path(f"/dev/shm/run-{helper.os.geteuid()}")
        env = {
            "HOME": "/home/dev", "XDG_RUNTIME_DIR": str(runtime), "AGENTD_SESSION": json.dumps(doc),
            "AGENTD_CODEX_REMOTE_STOP_SESSION_UID": SESSION, "DEV_ENV_POD_UID": POD,
        }
        wrong_directory = "unexpected proof HOME or runtime directory"
        wrong_fixture = "not an ordinary named recovery fixture"
        cases = [
            ("HOME", "/tmp/fixture", wrong_directory),
            ("XDG_RUNTIME_DIR", "/tmp/fixture", wrong_directory),
            ("DEV_ENV_POD_UID", POD + "x", wrong_fixture),
            ("AGENTD_SESSION_FILE", "/tmp/session.json", wrong_fixture),
            ("AGENTD_CODEX_COORDINATOR_HOST", "fixture-coordinator", wrong_fixture),
            ("AGENTD_CODEX_COORDINATOR_SESSION_UID", SESSION, wrong_fixture),
            ("DEV_ENV_WORKBENCH", "1", wrong_fixture),
        ]
        for key, value in [
            ("sessionUID", POD), ("codexStopRecovery", False), ("agent", "claude"),
            ("mode", "task"), ("workspace", "fixture"), ("privateHistoryRetained", True),
        ]:
            cases.append(("AGENTD_SESSION", json.dumps({**doc, key: value}), wrong_fixture))
        with patch.object(helper, "private_directory") as verify:
            proof = helper.Proof(env)
            self.assertEqual((proof.session, proof.pod, proof.marker),
                             (SESSION, POD, runtime / "op877-interrupt" / "grace.json"))
            verify.assert_called_once_with(runtime)
            for key, value, message in cases:
                with self.subTest(key=key, value=value), self.assertRaisesRegex(helper.Refused, message):
                    helper.Proof({**env, key: value})
            with self.assertRaisesRegex(helper.Refused, wrong_fixture):
                helper.Proof({**env, "AGENTD_CODEX_REMOTE_STOP_SESSION_UID": "malformed",
                              "AGENTD_SESSION": json.dumps({**doc, "sessionUID": "malformed"})})

    def test_main_interrupt_arms_twenty_second_wall_timer(self):
        stderr = io.StringIO()
        with (patch.object(helper.sys, "argv", ["op877-interrupt.py", "--interrupt", "--operation", OPERATION]),
              patch.object(helper, "Proof") as proof,
              patch.object(helper.signal, "signal") as register,
              patch.object(helper.signal, "setitimer") as timer,
              contextlib.redirect_stderr(stderr)):
            def run_interrupt(operation, _started):
                self.assertEqual(operation, OPERATION)
                register.assert_called_once_with(signal.SIGALRM, helper.expired)
                timer.assert_called_once_with(signal.ITIMER_REAL, 20)
                register.call_args.args[1](signal.SIGALRM, None)

            proof.return_value.interrupt.side_effect = run_interrupt
            self.assertEqual(helper.main(), 2)
            self.assertEqual(timer.call_args_list, [call(signal.ITIMER_REAL, 20), call(signal.ITIMER_REAL, 0)])
        self.assertEqual(stderr.getvalue(), "proof helper deadline exceeded\n")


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

    def test_writer_records_first_term_privately_and_stays_until_deadline(self):
        self.proof.directory = self.root / "writer"
        self.proof.marker = self.proof.directory / "grace.json"
        started = self.now
        received = started + helper.SECOND
        stdout = io.StringIO()
        with (patch.object(helper.os, "getpid", return_value=33),
              patch.object(helper.signal, "signal") as register,
              patch.object(self.proof, "require_namespace", wraps=self.proof.require_namespace) as namespace,
              contextlib.redirect_stdout(stdout)):
            def pause(seconds):
                self.assertEqual(seconds, 120.0)
                namespace.assert_called_once_with()
                self.assertEqual(stdout.getvalue(), "writer-ready\n")
                self.assertFalse(self.proof.marker.exists())
                self.assertEqual(register.call_count, 1)
                sig, term = register.call_args.args
                self.assertEqual(sig, signal.SIGTERM)
                self.now = received
                term(signal.SIGTERM, None)
                self.now += helper.SECOND
                term(signal.SIGTERM, None)
                self.now = started + round(seconds * helper.SECOND)

            self.proof.pause = pause
            self.proof.writer()
        self.assertEqual(self.now, started + 120 * helper.SECOND)
        self.assertEqual(stdout.getvalue(), "writer-ready\nwriter-grace\n")
        self.assertEqual(self.proof.directory.stat().st_mode & 0o777, 0o700)
        self.assertEqual(self.proof.marker.stat().st_mode & 0o777, 0o600)
        self.assertEqual(list(self.proof.directory.iterdir()), [self.proof.marker])
        self.assertEqual(json.loads(self.proof.marker.read_text()), {
            "pid": 33, "start": "330", "sessionUID": SESSION, "podUID": POD, "termNS": received,
        })

    def test_exiting_unrelated_process_does_not_hide_rescue(self):
        self.process(45, 1, "S", ("unrelated",))
        argv = self.proof.argv

        def read_argv(pid):
            if pid == 45:
                raise ProcessLookupError
            return argv(pid)

        with patch.object(self.proof, "argv", side_effect=read_argv):
            self.assertEqual(self.proof.rescue_candidate(self.rescue, {1, 22, 33}), (44, "440"))

    def test_main_reports_malformed_process_stat_without_traceback(self):
        raw = self.process_stat(33, 1, "S").split(") ", 1)[1]
        (self.proc / "33" / "stat").write_text(") " + raw)
        stdout, stderr = io.StringIO(), io.StringIO()
        with (patch.object(helper.sys, "argv", ["op877-interrupt.py", "--interrupt", "--operation", OPERATION]),
              patch.object(helper, "Proof", return_value=self.proof),
              patch.object(helper.signal, "signal"),
              patch.object(helper.signal, "setitimer"),
              contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr)):
            self.assertEqual(helper.main(), 2)
        self.assertEqual(stdout.getvalue(), "")
        self.assertEqual(stderr.getvalue(), "proof could not verify local identity or state\n")
        self.assertEqual(self.opened, [])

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
