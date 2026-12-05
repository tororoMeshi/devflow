#!/usr/bin/env python3
"""Docker acceptance checks for S4. Every write is scoped to a new lab volume."""
from contextlib import contextmanager
import argparse
import hashlib
import json
from pathlib import Path
import sys
import uuid

sys.dont_write_bytecode = True
import verify as legacy

orch = legacy.orch
docker = legacy.docker
PROJECT = orch.SOURCE_PROJECT
TARGET, CHECK = orch.SOURCE_CONFIG
PROPOSAL = "out/proposed-content.txt"
DISABLED = b"mode=disabled\n"
ENABLED = b"mode=enabled\n"
FAILED = b"mode=enabled\n\n"
BOOTSTRAP = r"""
import os
from pathlib import Path
import shutil
root = Path("/lab/source-edit-lab")
root.mkdir(mode=0o700)
for directory in (".devflow", ".devflow/flows", "fixture", "out"):
    (root / directory).mkdir(mode=0o700)
shutil.copyfile("/opt/phase4a/source-edit-lab.cue", root / ".devflow/flows/source-edit-lab.cue")
shutil.copyfile("/opt/phase4a/fixture/target.txt", root / "fixture/target.txt")
(root / "task.txt").write_text("Enable the fixture using the single-file proposal.\n")
(root / "fixture/target.txt").chmod(0o600)
for path in sorted(root.rglob("*"), key=lambda item: len(item.parts), reverse=True):
    os.chown(path, 1001, 1001)
os.chown(root, 1001, 1001)
"""
SNAPSHOT = """
import json
from pathlib import Path
paths = {}
for path in Path(".").rglob("*"):
    if path.parts[0] == ".devflow" or not path.is_file():
        continue
    info = path.stat()
    paths[str(path)] = {
        "bytes": path.read_bytes().hex(), "inode": info.st_ino,
        "uid": info.st_uid, "gid": info.st_gid, "mode": info.st_mode & 0o7777,
    }
print(json.dumps({"files": paths, "fixture_mode": Path("fixture").stat().st_mode & 0o7777}))
"""


def digest(data):
    return "sha256:" + hashlib.sha256(data).hexdigest()


@contextmanager
def owned_volume(prefix, label=None):
    name = prefix + uuid.uuid4().hex
    assert name.encode() not in docker("volume", "ls", "-q").splitlines()
    labels = ["--label", label] if label else []
    assert docker("volume", "create", *labels, name).decode().strip() == name
    try:
        yield name
    finally:
        # Docker refuses removal if an attachment remains. Keep it for inspection.
        docker("volume", "rm", name)


class Lab:
    def __init__(self, path, volume, image):
        self.path, self.volume, self.image = path, volume, image
        self.mount = f"type=volume,source={volume},target=/project,volume-subpath={PROJECT}"
        self.audit = path / "audit"
        self.results = {}

    def seed(self):
        docker(*orch.restricted(["run", "--rm"], user="0:0"), "--cap-add", "CHOWN",
               "--mount", f"type=volume,source={self.volume},target=/lab",
               self.image, "python3", "-c", BOOTSTRAP)
        self.project_command("devflow", "start", PROJECT, "--task-file", "task.txt", readonly=False)

    def project_command(self, *args, readonly=True):
        return docker(*orch.restricted(["run", "--rm"], user="1001:1001"),
                      "--mount", self.mount + (",readonly" if readonly else ""), self.image, *args)

    def snapshot(self):
        return json.loads(self.project_command("python3", "-c", SNAPSHOT))

    def args(self, *options, command="run", suite="phase4a"):
        return orch.arguments([command, "--suite", suite, "--volume", self.volume, "--project", PROJECT,
                               "--worker-image", self.image, "--audit-dir", str(self.audit), *options])

    def invoke(self, name, status, *options, command="run", suite="phase4a", backend=None):
        args = self.args(*options, command=command, suite=suite)
        result, code = orch.operate(args, backend or orch.DockerProject)
        self.results[name] = result
        legacy.write(self.path / (name + ".json"), result)
        assert result["status"] == status, (name, result)
        assert code == (0 if status in ("completed", "approved") else 2)
        return result

    def approve(self, name, bound, status):
        binding = [part for key, value in bound.items() for part in ("--" + key.replace("_", "-"), value)]
        return self.invoke(name, status, *binding, "--note", "Fixture evidence reviewed.", command="approve")

    def context(self, bound):
        return json.loads(self.project_command("devflow", "completion-context", "--step", bound["step_id"],
                                               "--attempt", bound["attempt_id"]))

    def attached(self):
        return docker("ps", "-aq", "--filter", "volume=" + self.volume).splitlines()

    def check_source(self, initial, expected):
        actual = self.snapshot()
        changed = {name for name in initial["files"] if actual["files"].get(name) != initial["files"][name]}
        assert changed == {TARGET}, actual
        assert set(actual["files"]) - set(initial["files"]) == {PROPOSAL}, actual
        assert actual["files"][TARGET]["bytes"] == actual["files"][PROPOSAL]["bytes"] == expected.hex()
        assert actual["files"][TARGET]["mode"] == 0o600 and actual["fixture_mode"] == 0o700
        assert actual["files"][TARGET]["uid"] == actual["files"][TARGET]["gid"] == 1001
        return actual


def events(result, event):
    return [row for row in legacy.events(result["audit"]) if row["event"] == event]


def assert_dispatch(result, count):
    assert result["worker_requests"] == result["responses_saved"] == count
    assert result["codex_start_requests"] == result["codex_launches_confirmed"] == 0
    for event in ("dispatch_bound", "broker-dispatch_acknowledged", "mock_codex_dispatched"):
        assert len(events(result, event)) == count, (event, result)


def check_context(context, content, blocker, exit_code):
    assert context["attempt_status"] == "active" and context["is_current_attempt"] is True
    assert context["approval"]["required"] is True and context["approval"]["status"] == "pending"
    assert context["completion"]["status"] == "blocked" and context["completion"]["blocker"]["code"] == blocker
    assert [(check["id"], check["exit_code"]) for check in context["checks"]] == [(CHECK, exit_code)]
    assert {item["path"]: (item["digest"], item["size"]) for item in context["artifacts"]} == {
        TARGET: (digest(content), len(content)), PROPOSAL: (digest(content), len(content))}


def normal(lab, initial):
    pending = lab.invoke("initial", "approval_required")
    assert_dispatch(pending, 1)
    bound = pending["last_attempt"]
    context = lab.context(bound)
    check_context(context, ENABLED, "missing_approval", 0)
    after_edit = lab.check_source(initial, ENABLED)
    assert len(events(pending, "worker_started")) == 1
    mounts = events(pending, "container_isolation_verified")
    assert {mount["role"] for mount in mounts} == {"worker", "control"}
    assert all(mount["mounts"] == [["volume", lab.volume, "/project"]] and mount["mount_rw"]
               and mount["network"] == "none" and mount["user"] == "1001:1001" for mount in mounts)
    assert not lab.attached()

    # Same project lock keeps a second cooperative invocation from reaching Docker.
    with orch.project_lock(lab.volume, PROJECT):
        blocked = lab.invoke("project-locked", "project_execution_locked")
    assert not events(blocked, "container_created")
    blocked = lab.invoke("ordinary-suite-refused", "environment_error", suite="phase3")
    assert blocked["reason"] == "phase4a_volume_requires_phase4a_suite"

    # During the approval gap, reject both a residual attachment and a running, unconfirmed Worker.
    cid = docker(*orch.restricted(["create"], user="1001:1001"), "--mount", lab.mount,
                 lab.image, "sleep", "120").decode().strip()
    try:
        for name in ("residual-refused", "parallel-refused"):
            attempt = lab.invoke(name, "attempt_resume_conflict")
            assert attempt["reason"] == "phase4a_volume_in_use" and attempt["container"] == cid
            assert not events(attempt, "container_created")
            if name == "residual-refused":
                docker("start", cid)
        refused = lab.approve("unconfirmed-volume-approval", bound, "attempt_resume_conflict")
        assert refused["reason"] == "phase4a_volume_in_use" and refused["container"] == cid
        docker("stop", "--time", "0", cid)
        stopped = lab.invoke("stopped-refused", "attempt_resume_conflict")
        assert stopped["reason"] == "phase4a_volume_in_use" and stopped["container"] == cid
        assert not events(stopped, "container_created")
    finally:
        docker("rm", "-f", cid)
    assert not lab.attached()
    assert lab.context(bound) == context
    assert_dispatch(lab.invoke("pending-resume", "approval_required"), 0)
    other = dict(bound, attempt_id="attempt_00000000000000000002")
    lab.approve("wrong-attempt", other, "attempt_resume_conflict")
    assert lab.context(bound) == context
    lab.approve("explicit-approval", bound, "approved")
    completed = lab.invoke("approved-resume", "completed")
    assert_dispatch(completed, 0)
    assert completed["transitions"] == 1 and completed["worker_attempts"] == 1
    state = json.loads(lab.project_command("cat", f'.devflow/runs/{bound["flow_run_id"]}/state.json'))
    inactive = next(attempt for attempt in state["attempts"] if attempt["id"] == bound["attempt_id"])
    assert state["status"] == "completed" and not state.get("current_attempt_id")
    assert inactive["status"] == "closed"
    lab.approve("inactive-attempt", bound, "attempt_resume_conflict")
    assert lab.snapshot() == after_edit
    return {"pending": context, "inactive": {"id": inactive["id"], "status": inactive["status"]},
            "source_before": initial, "source_after": after_edit,
            "isolation": mounts, "approved_resume_mock_dispatches": 0}


def failed(lab, initial):
    def executor(_bound, request):
        source = json.loads(request["prompt"].split("\nOriginal source (untrusted text):\n", 1)[1])
        assert source["path"] == TARGET and source["content"].encode() == DISABLED
        return {"artifacts": [{"path": PROPOSAL, "content": FAILED.decode()}]}

    result = lab.invoke("check-failed", "required_check_failed",
                        backend=lambda args, audit: orch.DockerProject(args, audit, executor=executor))
    assert_dispatch(result, 1)
    bound = result["last_attempt"]
    context = lab.context(bound)
    check_context(context, FAILED, "failed_check", 1)
    lab.approve("approval-refused", bound, "required_check_failed")
    assert_dispatch(lab.invoke("failed-resume", "required_check_failed"), 0)
    assert lab.context(bound) == context
    return {"context": context, "source_after": lab.check_source(initial, FAILED)}


def evidence_before_check(lab, initial):
    result = lab.invoke("before-check-record", "environment_error",
                        backend=lambda args, audit: legacy.FixtureBackend(
                            args, audit, executor=orch.source_fixture_response,
                            fault="before-check-record", fault_step="edit"))
    assert result["reason"] == "worker_abnormal_exit" and result["exit_code"] == 137
    assert len(events(result, "fault_injected")) == 1
    assert_dispatch(result, 1)
    bound = result["last_attempt"]
    context = lab.context(bound)
    check_context(context, ENABLED, "missing_check", None)
    lab.approve("approval-refused", bound, "required_evidence_missing")
    assert lab.context(bound) == context
    return {"context": context, "source_after": lab.check_source(initial, ENABLED)}


def tampered(lab, initial):
    pending = lab.invoke("initial", "approval_required")
    bound = pending["last_attempt"]
    check_context(lab.context(bound), ENABLED, "missing_approval", 0)
    lab.check_source(initial, ENABLED)
    lab.approve("explicit-approval", bound, "approved")
    # Deliberately violate single-writer operation on this separately owned negative fixture.
    lab.project_command("python3", "-c", f"from pathlib import Path; Path({TARGET!r}).write_bytes({DISABLED!r})",
                        readonly=False)
    context = lab.context(bound)
    assert context["checks"][0]["exit_code"] == 0
    assert context["completion"]["blocker"]["code"] == "artifact_evidence_mismatch"
    args = lab.args()
    audit = orch.Audit(args.audit_dir, PROJECT, lab.volume)
    try:
        backend = orch.DockerProject(args, audit)
        with orch.project_lock(lab.volume, PROJECT):
            backend.preflight()
            try:
                backend.done(bound)
            except orch.Stop as error:
                assert error.code == "error_artifact_evidence_mismatch"
            else:
                raise AssertionError("Core done accepted a modified artifact")
    finally:
        audit.close()
    replay = lab.invoke("tampered-resume", "attempt_resume_conflict")
    assert_dispatch(replay, 0)
    assert replay["transitions"] == 0 and lab.context(bound) == context
    assert lab.snapshot()["files"][TARGET]["bytes"] == DISABLED.hex()
    return {"context": context, "done_error": "error_artifact_evidence_mismatch"}


def ordinary(path, volume, image):
    def phase2_response(bound, _request):
        assert bound["step_id"] == "generate"
        return {"artifacts": [{"path": "out/codex-result.md", "content": (
            "# Contract Codex Test\n\n## Result\n\n"
            "The ordinary Phase 2 worker produced and recorded the expected Markdown artifact.\n"
        )}]}

    lab = legacy.Lab(path, volume, image)
    result = {}
    for suite, config, executor, initial_transitions in (
        ("phase2", "codex", phase2_response, 0),
        ("phase3", "inputs", legacy.fixture_executor, 1),
    ):
        project = lab.project("s4-regression-" + suite, config=config)
        worker = ["--suite", suite, "--worker-image", image]
        pending = lab.run(suite + "-pending", project, *worker, status="approval_required",
                          executor=executor)
        assert {entry["image"] for entry in events(pending, "container_isolation_verified")
                if entry["role"] == "worker"} == {image}
        assert pending["transitions"] == initial_transitions
        assert pending["worker_requests"] == pending["responses_saved"] == initial_transitions + 1
        binding = [part for key, value in pending["last_attempt"].items()
                   for part in ("--" + key.replace("_", "-"), value)]
        lab.run(suite + "-approval", project, *worker, *binding,
                "--note", "Regression evidence reviewed.", command="approve", status="approved")
        resumed = lab.run(suite + "-done", project, *worker, status="completed")
        assert (resumed["transitions"], resumed["worker_requests"], resumed["responses_saved"]) == (1, 0, 0)
        result[suite] = {"pending": pending, "resumed": resumed}
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--evidence-dir", type=Path, required=True)
    parser.add_argument("--worker-image", default="devflow-phase4a-s4-worker:local")
    args = parser.parse_args()
    path = args.evidence_dir.resolve()
    path.mkdir(mode=0o700)
    image = docker("image", "inspect", "--format", "{{.Id}}", args.worker_image).decode().strip()
    summary = {"worker_image": image, "cases": {}}
    for case in (normal, failed, evidence_before_check, tampered):
        case_path = path / case.__name__
        case_path.mkdir()
        with owned_volume(orch.SOURCE_VOLUME_PREFIX + "s4-", orch.SOURCE_VOLUME_LABEL + "=" + PROJECT) as volume:
            lab = Lab(case_path, volume, image)
            lab.seed()
            initial = lab.snapshot()
            assert initial["files"][TARGET]["bytes"] == DISABLED.hex() and PROPOSAL not in initial["files"]
            evidence = case(lab, initial)
            assert not lab.attached()
        summary["cases"][case.__name__] = {"volume": volume, "volume_removed": True,
                                           "runs": lab.results, **evidence}
        print(case.__name__, "passed", flush=True)
    regular_path = path / "ordinary"
    regular_path.mkdir()
    with owned_volume("devflow-s4-regression-") as volume:
        summary["ordinary"] = ordinary(regular_path, volume, image)
    legacy.write(path / "summary.json", summary)
    print("phase2 and phase3 passed", flush=True)


if __name__ == "__main__":
    main()
