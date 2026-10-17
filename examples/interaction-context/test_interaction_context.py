"""Exercise the copyable hook without Cake, Telegram, or model calls."""

import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest


class InteractionContextTests(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.root = Path(self.directory.name)
        source = Path(__file__).resolve().parent
        for name in ("interaction_context.py", "telegram.md"):
            shutil.copyfile(source / name, self.root / name)

    def run_hook(self, channel="telegram", event=None, raw=None):
        env = os.environ.copy()
        env.pop("CAKE_INTERACTION_CHANNEL", None)
        if channel is not None:
            env["CAKE_INTERACTION_CHANNEL"] = channel
        if event is None:
            event = {"hook_event_name": "UserPromptSubmit", "session_id": "test"}
        return subprocess.run(
            [sys.executable, str(self.root / "interaction_context.py")],
            input=json.dumps(event) if raw is None else raw,
            text=True, capture_output=True, env=env, cwd=self.root, timeout=5,
        )

    def test_new_and_resumed_turns_read_current_instructions(self):
        for session, context in (("new", "First instructions"), ("resumed", "Updated instructions")):
            with self.subTest(session=session):
                (self.root / "telegram.md").write_text(context, encoding="utf-8")
                result = self.run_hook(event={"hook_event_name": "UserPromptSubmit", "session_id": session})
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(json.loads(result.stdout), {"additional_context": context})
                self.assertEqual(result.stderr, "")

    def test_other_channels_emit_nothing(self):
        for channel in (None, "", "terminal", "unknown"):
            with self.subTest(channel=channel):
                result = self.run_hook(channel=channel)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout, "")

    def test_other_events_emit_nothing(self):
        for event in ({}, {"hook_event_name": "SessionStart"}):
            with self.subTest(event=event):
                result = self.run_hook(event=event)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout, "")

    def test_invalid_input_fails_without_context(self):
        for raw in ("broken", "", "null", "[]"):
            with self.subTest(raw=raw):
                result = self.run_hook(raw=raw)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(result.stdout, "")

    def test_missing_or_empty_instructions_fail_without_context(self):
        instructions = self.root / "telegram.md"
        for content in ("", " \n\t", None):
            with self.subTest(content=content):
                if content is None:
                    instructions.unlink()
                else:
                    instructions.write_text(content, encoding="utf-8")
                result = self.run_hook()
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(result.stdout, "")


if __name__ == "__main__":
    unittest.main()
