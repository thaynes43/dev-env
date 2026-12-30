"""Offline checks for Claude Duet's opwork options."""
import io
import os
import unittest
from contextlib import redirect_stderr, redirect_stdout
from unittest import mock

from test_opwork_groom import Down, FakeTracker, load

opwork = load("opwork_duet_under_test", "opwork.py")


class DuetOptions(unittest.TestCase):
    def test_duet_show_options_refuse_other_modes_before_reading(self):
        options = ("--comments", "--edit-state", "--start-context", "--output-limit=24000",
                   "--comments-json", "--comment-id=1", "--comment-limit=100")
        for session, origin in (("agent", "agent"), ("meatball", "meatball"), ("claude-duet", "agent")):
            for option in options:
                with self.subTest(session=session, origin=origin, option=option):
                    fake = FakeTracker()
                    tracker = opwork.Tracker(fake.request, Down)
                    out, err = io.StringIO(), io.StringIO()
                    with mock.patch.dict(os.environ, {"OPWORK_SESSION": session, "OPWORK_WRITE_ORIGIN": origin}, clear=True), \
                            redirect_stdout(out), redirect_stderr(err):
                        code = opwork.main(["show", "528", option], tracker, Down)
                    self.assertEqual((code, out.getvalue(), fake.calls), (3, "", []))
                    self.assertIn("only available to Claude Duet", err.getvalue())


if __name__ == "__main__":
    unittest.main()
