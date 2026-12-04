#!/usr/bin/env python3
"""Test-only barrier. The host kills the Worker after observing the barrier."""
import os
from pathlib import Path
import signal
import subprocess
import sys


def main():
    args = sys.argv[1:]
    adapter = os.environ.get("PHASE3B_FAULT_ROLE") == "adapter"
    executable = "/usr/local/bin/codex-adapter" if adapter else "/usr/local/bin/devflow"
    command = tuple(args[:2])
    phase = os.environ["PHASE3B_FAULT"]
    before = (
        phase == "before-check-record" and command == ("check", "record")
        or phase == "before-context" and args[0] == "completion-context"
    )
    after = (
        phase == "after-files" and adapter
        or phase == "after-report" and command == ("execution-report", "record")
        or phase == "after-first-evidence" and command == ("artifact", "record")
        or phase == "after-check-record" and command == ("check", "record")
        or phase == "after-context" and args[0] == "completion-context"
    )
    if before:
        pause(phase)
    result = subprocess.run([executable, *args], stdout=subprocess.PIPE)
    if after and result.returncode == 0:
        pause(phase)
    sys.stdout.buffer.write(result.stdout)
    return result.returncode


def pause(phase):
    Path("/ipc/fault").write_text(phase)
    while True:
        signal.pause()


if __name__ == "__main__":
    sys.exit(main())
