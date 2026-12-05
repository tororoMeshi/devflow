"""Trusted in-container Core entry points used by the host Orchestrator."""

import fcntl
import json
import os
import re
import subprocess
import sys


class Rejected(Exception):
    def __init__(self, code):
        self.code = code


def core(fd, *args):
    # The child retains the lock if the wrapper dies while Core is writing.
    result = subprocess.run(["devflow", *args], capture_output=True, pass_fds=(fd,), check=False)
    if result.returncode:
        match = re.search(rb"^error: (error_[a-z0-9_]+)\b", result.stderr, re.M)
        raise Rejected(match[1].decode() if match else "core_command_failed")
    return result.stdout


def current(fd):
    context = json.loads(core(fd, "context"))
    if context["schema_version"] != 6:
        raise Rejected("invalid_core_context")
    result = {"status": context["state"]["status"], "flow_run_id": context["flow_run_id"]}
    if result["status"] != "running":
        return result
    step_id, attempt_id = context["step"]["id"], context["attempt"]["id"]
    package = json.loads(core(fd, "work-package", "--step", step_id, "--attempt", attempt_id))
    if (package["schema_version"], package["flow_run_id"], package["step_id"], package["attempt_id"],
            package["entry_sequence"]) != (3, result["flow_run_id"], step_id, attempt_id,
                                           context["attempt"]["entry_sequence"]):
        raise Rejected("attempt_resume_conflict")
    return dict(result, step_id=step_id, attempt_id=attempt_id,
                work_package_digest=package["work_package_digest"])


def completion_context(fd, snapshot):
    return json.loads(core(fd, "completion-context", "--step", snapshot["step_id"],
                           "--attempt", snapshot["attempt_id"]))


def require_phase4a_approval(fd, snapshot):
    context = completion_context(fd, snapshot)
    keys = ("flow_run_id", "step_id", "attempt_id")
    if (not isinstance(context, dict) or context.get("schema_version") != 1
            or any(context.get(key) != snapshot[key] for key in keys)
            or context.get("attempt_status") != "active" or context.get("is_current_attempt") is not True):
        raise Rejected("attempt_resume_conflict")
    approval, decision = context.get("approval"), context.get("completion")
    if (not isinstance(approval, dict) or approval.get("required") is not True
            or not isinstance(decision, dict) or decision.get("status") != "blocked"
            or not isinstance(decision.get("blocker"), dict)):
        raise Rejected("attempt_resume_conflict")
    blocker = decision["blocker"].get("code")
    if blocker != "missing_approval":
        reasons = {
            "missing_check": "error_missing_required_check",
            "failed_check": "error_failed_required_check",
            "missing_artifact": "error_missing_required_artifact",
            "missing_artifact_evidence": "error_missing_artifact_evidence",
            "artifact_evidence_mismatch": "error_artifact_evidence_mismatch",
        }
        raise Rejected(reasons.get(blocker, "attempt_resume_conflict")
                       if isinstance(blocker, str) else "attempt_resume_conflict")


def invoke(fd, args):
    if args == ["current"]:
        return current(fd)
    if not ((len(args) == 5 and args[0] in ("done", "completion"))
            or (len(args) == 6 and args[0] in ("approve", "approve-phase4a"))):
        raise Rejected("invalid_control_command")
    snapshot = current(fd)
    keys = ("flow_run_id", "step_id", "attempt_id", "work_package_digest")
    if snapshot["status"] != "running" or [snapshot[k] for k in keys] != args[1:5]:
        raise Rejected("attempt_resume_conflict")
    if args[0] == "done":
        core(fd, "done")
        return {"transitioned": True}
    if args[0] == "completion":
        return completion_context(fd, snapshot)
    if args[0] == "approve-phase4a":
        require_phase4a_approval(fd, snapshot)
    core(fd, "approve", "--step", snapshot["step_id"], "--attempt", snapshot["attempt_id"], "--note", args[5])
    return {"approved": True}


def main():
    try:
        try:
            fd = os.open(".devflow", os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
        except FileNotFoundError:
            raise Rejected("error_no_active_flow") from None
        try:
            try:
                fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                raise Rejected("project_execution_locked") from None
            print(json.dumps(invoke(fd, sys.argv[1:])))
        finally:
            os.close(fd)
    except Rejected as error:
        print(json.dumps({"error": error.code}))


if __name__ == "__main__":
    main()
