"""Read-only Check Adapter for the disposable source-edit fixture."""
import json
import os
import stat
import sys

EXPECTED = b"mode=enabled\n"


def passed():
    try:
        parent = os.open("fixture", os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
        try:
            fd = os.open("target.txt", os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=parent)
        finally:
            os.close(parent)
        with os.fdopen(fd, "rb") as target:
            attrs = os.fstat(target.fileno())
            return (stat.S_ISREG(attrs.st_mode) and attrs.st_nlink == 1
                    and target.read(len(EXPECTED) + 1) == EXPECTED)
    except OSError:
        return False


def main():
    request = json.load(sys.stdin)
    if request.get("schema_version") != 2 or request.get("check_id") != "source_content":
        return 2
    binding = {key: request[key] for key in ("flow_run_id", "step_id", "attempt_id", "check_id")}
    print(json.dumps(dict(schema_version=2, **binding, result={"exit_code": 0 if passed() else 1})))
    return 0


if __name__ == "__main__":
    sys.exit(main())
