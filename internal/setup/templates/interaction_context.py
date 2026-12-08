#!/usr/bin/env python3
"""Add Telegram developer context on each prompt, including resumed turns."""

import json
import os
from pathlib import Path
import sys


def main():
    event = json.load(sys.stdin)
    if (event.get("hook_event_name") == "UserPromptSubmit"
            and os.environ.get("CAKE_INTERACTION_CHANNEL") == "telegram"):
        context = Path(__file__).with_name("telegram.md").read_text(encoding="utf-8")
        if not context.strip():
            raise ValueError("Telegram instructions must not be empty")
        print(json.dumps({"additional_context": context}))


if __name__ == "__main__":
    main()
