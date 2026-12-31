"""A question ends with its agent, and a last-moment answer still arrives."""
import contextlib
import json
import os
from pathlib import Path
import shutil
import signal
import sys
import tempfile
import threading
import time
import unittest
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import responder
import selftest
import server
import tui


def requests_in(spool):
    try:
        return [n for n in os.listdir(os.path.join(spool, "requests"))
                if n.endswith(".json")]
    except OSError:
        return []


def wait_until(check, timeout=10):
    end = time.monotonic() + timeout
    while time.monotonic() < end:
        if check():
            return True
        time.sleep(.02)
    return False


class AgentGone(unittest.TestCase):
    def ask_then_end(self, end):
        stage = selftest._PresenceStage()
        self.addCleanup(shutil.rmtree, stage.spool, True)
        process = stage.server({}).proc
        self.addCleanup(process.stdout.close)
        self.addCleanup(process.kill)
        for number in (2, 3):
            selftest._rpc(process, {
                "jsonrpc": "2.0", "id": number, "method": "tools/call",
                "params": {"name": "interactive_feedback", "arguments": {
                    "summary": f"Question {number}?", "mode": "text", "timeout": 600}}})
        self.assertTrue(wait_until(lambda: len(requests_in(stage.spool)) == 2))
        end(process)
        process.wait(timeout=10)
        self.assertEqual(requests_in(stage.spool), [])
        self.assertEqual(tui.scan_requests(stage.spool), ([], 0))

    def test_closing_the_session_withdraws_its_questions(self):
        self.ask_then_end(lambda process: process.stdin.close())

    def test_termination_withdraws_its_questions(self):
        for signum in (signal.SIGTERM, signal.SIGHUP):
            with self.subTest(signal=signum):
                self.ask_then_end(lambda process: process.send_signal(signum))


class LastMomentAnswer(unittest.TestCase):
    def ask(self, answer_before):
        """Wait on one question with a poll far slower than its deadline."""
        spool = tempfile.mkdtemp(prefix="hc-deadline-")
        self.addCleanup(shutil.rmtree, spool, True)
        for sub in ("requests", "answers"):
            os.makedirs(os.path.join(spool, sub))
        result = {}
        with contextlib.ExitStack() as stack:
            for name, value in {"capability_guard": contextlib.nullcontext(True),
                                "capability_enabled": True, "spool_dir": spool,
                                "unattached_refusal": None}.items():
                stack.enter_context(mock.patch.object(server, name, return_value=value))
            stack.enter_context(mock.patch.object(server, "POLL_S", 1.2))
            call = threading.Thread(target=lambda: result.update(content=server.run_feedback(
                "Which port?", 1, 7, {"mode": "text", "options": []})))
            call.start()
            self.assertTrue(wait_until(lambda: requests_in(spool)))
            path = os.path.join(spool, "requests", requests_in(spool)[0])
            request = json.loads(Path(path).read_text())
            if answer_before:
                time.sleep(max(0, request["deadline"] - time.time() - .4))
                self.assertTrue(tui.write_answer(spool, request["id"], "8080", [])["ok"])
            call.join(timeout=10)
        self.assertFalse(call.is_alive())
        self.assertEqual(requests_in(spool), [])
        content = result["content"]
        return spool, request, getattr(content, "content", content)[0]["text"]

    def test_an_answer_committed_between_the_last_poll_and_the_deadline_arrives(self):
        _spool, _request, text = self.ask(answer_before=True)
        self.assertIn("8080", text)

    def test_no_answer_still_times_out_and_refuses_a_late_one(self):
        spool, request, text = self.ask(answer_before=False)
        self.assertIn("No operator response", text)
        late = responder.Responder(spool).submit_local(
            request["id"], {"text": "late", "cancelled": False, "images": []})
        self.assertFalse(late["ok"])


if __name__ == "__main__":
    unittest.main()
