#!/usr/bin/env python3
"""Exercise source-edit stops on new Docker volumes, using a mock broker."""

import argparse
import hashlib
import json
import os
from pathlib import Path
import signal
import subprocess
from tempfile import TemporaryDirectory

import verify_phase4a as fixture

orch = fixture.orch
docker = fixture.docker
write = fixture.legacy.write
ROOT = Path(__file__).resolve().parents[1]
ORIGINAL = fixture.digest(fixture.DISABLED)
REPLACEMENT = fixture.digest(fixture.ENABLED)
RENAME_LOG = ".devflow/s5-renames"

# The Go overlay uses the existing test boundaries. The worker is stopped by
# Docker, so the executor, Runner and lock holder die together.
GO_PROBE = '''
func s5Probe(name string) {
	if name == "after-rename" {
		f, err := os.OpenFile(".devflow/s5-renames", os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
		if err != nil {
			panic(err)
		}
		if _, err := fmt.Fprintln(f, name); err != nil {
			panic(err)
		}
		if err := f.Close(); err != nil {
			panic(err)
		}
	}
	if os.Getenv("S5_ADAPTER_STOP") == name {
		if err := os.WriteFile("/ipc/fault", []byte(name), 0600); err != nil {
			panic(err)
		}
		for {
			unix.Pause()
		}
	}
}
'''


def build_probe_image(stock, directory):
    source = ROOT.parent
    original = source / "cmd/devflow-codex-adapter/source_apply_linux.go"
    code = original.read_text()
    head = "checkpoint func(string)) (executionreport.Report, error) {"
    assert code.count(head) == 1
    hook = "func sourceApplyCheckpoint(checkpoint func(string), name string) {"
    assert code.count(hook) == 1
    code = code.replace(head, head + '\n\tif checkpoint == nil { s5Probe("before-apply") }')
    code = code.replace(hook, hook + "\n\tif checkpoint == nil { s5Probe(name) }") + GO_PROBE
    with TemporaryDirectory(prefix="devflow-s5-overlay-") as tmp:
        temp = Path(tmp)
        context = temp / "image"
        context.mkdir()
        overlay = temp / "source_apply_linux.go"
        overlay.write_text(code)
        (temp / "overlay.json").write_text(json.dumps({"Replace": {str(original): str(overlay)}}))
        binary = context / "codex-adapter"
        arch = docker("image", "inspect", "--format", "{{.Architecture}}", stock).decode().strip()
        subprocess.run(
            ["go", "build", "-overlay", str(temp / "overlay.json"), "-o", str(binary),
             "./cmd/devflow-codex-adapter"],
            cwd=source, check=True,
            env=dict(os.environ, GOOS="linux", GOARCH=arch, CGO_ENABLED="0",
                     GOPROXY="off", GOTELEMETRY="off", GOTOOLCHAIN="local"),
        )
        # Dockerfile FROM requires a local reference. Pin the resolved ID with
        # a unique local tag and release it once the build completes.
        base = "devflow-s5-base:" + hashlib.sha256(str(directory).encode()).hexdigest()[:16]
        assert fixture.legacy.base.call(["image", "inspect", base], check=False).returncode != 0
        docker("tag", stock, base)
        try:
            dockerfile = context / "Dockerfile"
            dockerfile.write_text(f"FROM {base}\nCOPY codex-adapter /usr/local/bin/codex-adapter\n")
            iid = temp / "image-id"
            build = subprocess.run(
                ["docker", "build", "--pull=false", "--network", "none", "--iidfile", str(iid),
                 str(context)], capture_output=True, check=False, timeout=120,
            )
            (directory / "image-build.txt").write_bytes(build.stdout + build.stderr)
            build.check_returncode()
            image = iid.read_text().strip()
            write(directory / "image.json", {
                "stock": stock, "probe": image, "adapter": fixture.digest(binary.read_bytes()),
                "overlay": fixture.digest(code.encode()), "arch": arch,
            })
            return image
        finally:
            docker("image", "rm", base)


PROBE = r"""
import hashlib
import json
from pathlib import Path
import sys

def describe(path):
    if not path.exists():
        return None
    info = path.stat()
    data = path.read_bytes()
    return {"digest": "sha256:" + hashlib.sha256(data).hexdigest(),
            "size": len(data), "device": info.st_dev, "inode": info.st_ino,
            "links": info.st_nlink, "mode": info.st_mode & 0o777,
            "uid": info.st_uid, "gid": info.st_gid, "mtime_ns": info.st_mtime_ns}

root = Path(".devflow")
run, attempt_id = sys.argv[1:]
directory = root / "runs" / run
journal = directory / "codex-resume" / attempt_id
report = directory / "execution-reports" / (attempt_id + ".json")
state_path = directory / "state.json"
state = json.loads(state_path.read_text())
attempt = next(item for item in state["attempts"] if item["id"] == attempt_id)
dispatch = journal / "dispatch.json"
receipt = journal / "response.json"
intent = journal / "apply-intent.json"
log = root / "s5-renames"
print(json.dumps({
    "target": describe(Path("fixture/target.txt")),
    "proposal": describe(Path("out/proposed-content.txt")),
    "report": describe(report),
    "report_canonical_digest": ("sha256:" + hashlib.sha256(
        report.read_bytes().removesuffix(b"\n")).hexdigest()) if report.exists() else None,
    "receipt_report_digest": json.loads(receipt.read_text())["report_digest"] if receipt.exists() else None,
    "intent": json.loads(intent.read_text()) if intent.exists() else None,
    "report_temps": {p.name: describe(p) for p in report.parent.glob(".execution-report-*.tmp")},
    "journal": {p.name: describe(p) for p in sorted(journal.glob("*.json"))},
    "authorized": json.loads(dispatch.read_text()).get("authorized") if dispatch.exists() else None,
    "temps": {p.name: describe(p) for p in Path("fixture").glob(".phase4a-source-*.tmp")},
    "state": describe(state_path), "run_status": state["status"],
    "current_attempt": state.get("current_attempt_id"), "attempt_status": attempt["status"],
    "evidence": attempt["artifact_evidence"], "checks": attempt["check_results"],
    "approval": attempt.get("approval"), "renames": log.read_text().count("after-rename\n") if log.exists() else 0,
}))
"""

MUTATE = r"""
import json
from pathlib import Path
import sys

name, run, attempt_id = sys.argv[1:]
directory = Path(".devflow/runs") / run
journal = directory / "codex-resume" / attempt_id
report = directory / "execution-reports" / (attempt_id + ".json")

def edit(path, change):
    value = json.loads(path.read_text())
    change(value)
    path.write_text(json.dumps(value, separators=(",", ":")) + "\n")

if name.startswith("target-"):
    text = {"target-old": "mode=disabled\n", "target-third": "mode=unknown\n"}[name]
    Path("fixture/target.txt").write_text(text)
elif name in ("evidence-sha", "evidence-size"):
    def change(state):
        attempt = next(a for a in state["attempts"] if a["id"] == attempt_id)
        if name == "evidence-sha":
            attempt["artifact_evidence"]["fixture/target.txt"]["digest"] = "sha256:" + "0" * 64
        else:
            attempt["artifact_evidence"]["out/proposed-content.txt"]["size"] += 1
    edit(directory / "state.json", change)
elif name == "report-link":
    (report.parent / ".execution-report-s5.tmp").hardlink_to(report)
elif name == "missing-dispatch":
    (journal / "dispatch.json").unlink()
elif name == "missing-proposal":
    Path("out/proposed-content.txt").unlink()
elif name == "missing-receipt":
    (journal / "response.json").unlink()
elif name == "intent-mode":
    edit(journal / "apply-intent.json", lambda intent: intent.update(mode="unknown"))
elif name in ("receipt-attempt", "receipt-wp"):
    def change(receipt):
        if name == "receipt-attempt":
            receipt["dispatch"]["binding"]["attempt_id"] = "attempt_00000000000000000002"
        else:
            receipt["dispatch"]["binding"]["work_package_digest"] = "sha256:" + "0" * 64
    edit(journal / "response.json", change)
else:
    raise AssertionError(name)
"""

CORE_STAGES = {
    "before-report": "after-files",
    "after-report": "after-report",
    "partial-evidence": "after-first-evidence",
    "before-check": "before-check-record",
    "after-check": "after-check-record",
}


class StopWorker(orch.DockerProject):
    def __init__(self, args, audit, stage):
        super().__init__(args, audit)
        self.stage = stage

    def worker_command(self, bound):
        args = super().worker_command(bound)
        if self.stage == "before-report":
            args[args.index("--") + 1] = "/opt/phase3b/fault.py"
        elif self.stage in CORE_STAGES:
            args[args.index("--step"):args.index("--step")] = ["--devflow", "/opt/phase3b/fault.py"]
        return args

    def container(self, role, options, command):
        if role == "worker" and self.stage in CORE_STAGES:
            options += ["--env", "PHASE3B_FAULT=" + CORE_STAGES[self.stage]]
            if self.stage == "before-report":
                options += ["--env", "PHASE3B_FAULT_ROLE=adapter"]
        elif role == "worker" and self.stage != "after-claim" and self.stage != "after-dispatch":
            options += ["--env", "S5_ADAPTER_STOP=" + self.stage]
        return super().container(role, options, command)

    def kill(self, worker):
        fixture.legacy.FixtureBackend.kill(worker)
        self.audit.write("s5_worker_killed", stage=self.stage, worker=worker, exit_code=137)

    def checkpoint(self, stage, worker, bound):
        if self.stage == "after-claim" and stage == "after_claim":
            self.kill(worker)
            raise orch.Stop("codex_dispatch_uncertain", "s5_worker_killed", exit_code=137)
        if stage == "poll" and self.stage not in ("after-claim", "after-dispatch"):
            marker = self.docker("exec", worker, "cat", "/ipc/fault", check=False)
            if marker.returncode == 0 and marker.stdout:
                assert marker.stdout.decode() == CORE_STAGES.get(self.stage, self.stage)
                self.kill(worker)

    def broker_command(self, worker, command, data):
        super().broker_command(worker, command, data)
        if self.stage == "after-dispatch" and command == "broker-dispatch":
            self.kill(worker)
            raise orch.Stop("codex_dispatch_uncertain", "s5_worker_killed", exit_code=137)


class StopBeforeDone(orch.DockerProject):
    def done(self, bound):
        self.audit.write("s5_host_killed", binding=bound)
        os.kill(os.getpid(), signal.SIGKILL)


class BrokerFault(orch.DockerProject):
    def __init__(self, args, audit, action):
        super().__init__(args, audit)
        self.action = action

    def checkpoint(self, stage, worker, bound):
        if stage == self.action:
            self.change_target(worker, bound)

    def change_target(self, worker, bound):
        ids = [bound["flow_run_id"], bound["attempt_id"]]
        before = self.docker("exec", worker, "python3", "-c", PROBE, *ids)
        self.docker("exec", worker, "python3", "-c", MUTATE, "target-third", *ids)
        after = self.docker("exec", worker, "python3", "-c", PROBE, *ids)
        self.audit.write("s5_target_change", before=json.loads(before.stdout),
                         after=json.loads(after.stdout))

    def broker_command(self, worker, command, data):
        if command == "broker-receive" and self.action == "before_receive":
            dispatch = json.loads(data)["dispatch"]["binding"]
            self.change_target(worker, dict(dispatch, flow_run_id=dispatch["run_id"]))
        try:
            super().broker_command(worker, command, data)
            if command == "broker-dispatch" and self.action == "repeat_dispatch":
                super().broker_command(worker, command, data)
        except orch.Stop as error:
            self.audit.write("s5_broker_error", command=command, status=error.status,
                             reason=error.code, **error.details)
            raise


def probe(lab, bound):
    return json.loads(lab.project_command("python3", "-c", PROBE,
                                          bound["flow_run_id"], bound["attempt_id"]))


def mutate(lab, bound, action):
    lab.project_command("python3", "-c", MUTATE, action, bound["flow_run_id"],
                        bound["attempt_id"], readonly=False)


# Expected durable state immediately after SIGKILL: receipt, proposal, intent,
# rename count, Core Report, Evidence count and Check count.
STAGES = {
    "after-claim": (0, 0, 0, 0, 0, 0, 0),
    "after-dispatch": (0, 0, 0, 0, 0, 0, 0),
    "before-apply": (1, 0, 0, 0, 0, 0, 0),
    "after-proposal": (1, 1, 0, 0, 0, 0, 0),
    "after-intent": (1, 1, 1, 0, 0, 0, 0),
    "before-file-sync": (1, 1, 1, 0, 0, 0, 0),
    "after-file-sync": (1, 1, 1, 0, 0, 0, 0),
    "before-rename": (1, 1, 1, 0, 0, 0, 0),
    "after-rename": (1, 1, 1, 1, 0, 0, 0),
    "after-directory-sync": (1, 1, 1, 1, 0, 0, 0),
    "before-report": (1, 1, 1, 1, 0, 0, 0),
    "after-report": (1, 1, 1, 1, 1, 0, 0),
    "partial-evidence": (1, 1, 1, 1, 1, 1, 0),
    "before-check": (1, 1, 1, 1, 1, 2, 0),
    "after-check": (1, 1, 1, 1, 1, 2, 1),
}

CONFLICTS = {
    "target-third": "before-rename",
    "target-old": "after-report",
    "evidence-sha": "after-check",
    "evidence-size": "before-check",
    "report-link": "after-report",
    "missing-dispatch": "before-apply",
    "missing-proposal": "after-intent",
    "missing-receipt": "after-intent",
    "intent-mode": "after-intent",
    "receipt-attempt": "before-apply",
    "receipt-wp": "before-apply",
}


def assert_stopped(state, stage, initial):
    journal = state["journal"]
    assert {"prepared.json", "session.json", "source-input.json", "dispatch.json"} <= journal.keys()
    assert bool(state["authorized"]) == (stage != "after-claim")
    assert ("response.json" in journal, bool(state["proposal"]), "apply-intent.json" in journal,
            state["renames"], bool(state["report"]), len(state["evidence"]),
            len(state["checks"])) == STAGES[stage], state
    assert state["target"]["digest"] == (REPLACEMENT if state["renames"] else ORIGINAL)
    assert (state["target"]["inode"] != initial["inode"]) == bool(state["renames"])
    if state["intent"]:
        assert state["intent"]["original_sha256"] == ORIGINAL
        assert state["intent"]["new_sha256"] == state["intent"]["proposal_digest"] == REPLACEMENT
    if state["report"]:
        assert state["receipt_report_digest"] == state["report_canonical_digest"]
    assert state["run_status"] == "running" and state["attempt_status"] == "active"


def assert_resume_error(result, status, exit_code):
    assert result["reason"] == status and result["transitions"] == 0
    runner = fixture.events(result, "runner_result")
    assert len(runner) == 1
    assert runner[0]["result"]["executor_exit_code"] == exit_code
    assert runner[0]["result"]["error"] == {"category": "attempt_resume", "code": status}


def stop_and_resume(lab, stage, action=None):
    initial = lab.snapshot()["files"][fixture.TARGET]
    status = "codex_dispatch_uncertain" if stage in ("after-claim", "after-dispatch") else "environment_error"
    stopped_run = lab.invoke("stop", status, backend=lambda a, b: StopWorker(a, b, stage))
    assert stopped_run["exit_code"] == 137 and stopped_run["transitions"] == 0
    assert len(fixture.events(stopped_run, "s5_worker_killed")) == 1
    assert not lab.attached()
    bound = stopped_run["last_attempt"]
    stopped = probe(lab, bound)
    write(lab.path / "stopped-state.json", stopped)
    assert_stopped(stopped, stage, initial)
    assert len(fixture.events(stopped_run, "mock_codex_dispatched")) == int(STAGES[stage][0])
    assert stopped_run["codex_start_requests"] == stopped_run["codex_launches_confirmed"] == 0
    before = stopped
    if action:
        mutate(lab, bound, action)
        before = probe(lab, bound)
        write(lab.path / "injected-state.json", before)
        assert before != stopped
        if action == "report-link":
            assert before["report"]["links"] == 2
            assert before["report_temps"][".execution-report-s5.tmp"]["inode"] == before["report"]["inode"]
    expected = ("attempt_resume_conflict" if action else
                "codex_dispatch_uncertain" if stage in ("after-claim", "after-dispatch") else
                "approval_required")
    replay = lab.invoke("resume", expected)
    fixture.assert_dispatch(replay, 0)
    resumed = probe(lab, bound)
    write(lab.path / "resumed-state.json", resumed)
    if expected != "approval_required":
        assert_resume_error(replay, expected, 81 if action else 80)
        assert resumed == before, (before, resumed)
    else:
        assert replay["reason"] == "missing_approval" and replay["transitions"] == 0
        fixture.check_context(lab.context(bound), fixture.ENABLED, "missing_approval", 0)
        assert resumed["receipt_report_digest"] == resumed["report_canonical_digest"]
        assert resumed["renames"] == 1 and resumed["target"]["digest"] == REPLACEMENT
        assert (resumed["target"] == before["target"]) == bool(before["renames"])
        for name in ("response.json", "apply-intent.json"):
            if name in before["journal"]:
                assert resumed["journal"][name] == before["journal"][name]
        if before["proposal"]:
            assert resumed["proposal"] == before["proposal"]
        if before["report"]:
            assert resumed["report"] == before["report"]
    return {"stage": stage, "injection": action, "status": expected, "binding": bound,
            "dispatch": [len(fixture.events(run, "mock_codex_dispatched"))
                         for run in (stopped_run, replay)],
            "renames": [stopped["renames"], resumed["renames"]]}


def after_approval(lab):
    pending = lab.invoke("pending", "approval_required")
    fixture.assert_dispatch(pending, 1)
    bound = pending["last_attempt"]
    lab.approve("approved", bound, "approved")
    before = probe(lab, bound)
    write(lab.path / "approved-state.json", before)
    assert before["approval"]["evidence_set_digest"] and before["renames"] == 1
    assert lab.context(bound)["approval"]["status"] == "approved"
    old_audit = set(lab.audit.glob("*.jsonl"))
    child = os.fork()
    if child == 0:
        orch.operate(lab.args(), StopBeforeDone)
        os._exit(1)
    _, status = os.waitpid(child, 0)
    assert os.WIFSIGNALED(status) and os.WTERMSIG(status) == signal.SIGKILL
    (audit,) = set(lab.audit.glob("*.jsonl")) - old_audit
    events = fixture.legacy.events(audit)
    assert events[-1]["event"] == "s5_host_killed"
    assert not {item["event"] for item in events} & {"mock_codex_dispatched", "transition_committed"}
    assert not lab.attached() and probe(lab, bound) == before
    done = lab.invoke("done", "completed")
    fixture.assert_dispatch(done, 0)
    after = probe(lab, bound)
    write(lab.path / "done-state.json", after)
    assert done["transitions"] == 1 and after["run_status"] == "completed"
    assert after["attempt_status"] == "closed" and after["current_attempt"] is None
    for key in ("target", "proposal", "report", "journal", "evidence", "checks", "renames"):
        assert after[key] == before[key], key
    return {"status": "completed", "binding": bound, "audit": str(audit),
            "dispatch": [1, 0, 0], "renames": [1, 1, 1]}


BROKER_CASES = {
    "broker-before-claim": ("before_claim", "broker-claim", "attempt_resume_conflict", 81),
    "broker-before-dispatch": ("after_claim", "broker-dispatch", "attempt_resume_conflict", 81),
    "broker-before-receive": ("before_receive", "broker-receive", "attempt_resume_conflict", 81),
    "broker-repeat-dispatch": ("repeat_dispatch", "broker-dispatch", "codex_dispatch_uncertain", 80),
}


def broker_fault(lab, name):
    action, command, status, exit_code = BROKER_CASES[name]
    result, code = orch.operate(lab.args(), lambda a, b: BrokerFault(a, b, action))
    write(lab.path / "broker-result.json", result)
    assert code == 2 and result["transitions"] == 0 and result["responses_saved"] == 0
    errors = fixture.events(result, "s5_broker_error")
    assert len(errors) == 1
    error = errors[0]
    assert (error["command"], error["status"], error["exit_code"]) == (command, status, exit_code)
    bound = result["last_attempt"]
    attached = lab.attached()
    assert len(attached) == 1
    for worker in attached:
        worker = worker.decode()
        info = fixture.legacy.base.inspect(worker)
        labels = info["Config"]["Labels"]
        assert labels[orch.LABEL + ".owner"] == result["owner"]
        assert labels[orch.LABEL + ".volume"] == lab.volume
        assert labels[orch.LABEL + ".role"] == "worker"
        assert info["Id"] in result["retained_containers"]
        for suite in ("phase2", "phase3"):
            rejected = lab.invoke(suite + "-reserved", "environment_error", suite=suite)
            assert rejected["reason"] == "phase4a_volume_requires_phase4a_suite"
        blocked = lab.invoke("retained-worker", "attempt_resume_conflict")
        assert blocked["reason"] == "phase4a_volume_in_use" and blocked["container"] == info["Id"]
        assert not fixture.events(blocked, "container_created")
        if info["State"]["Running"]:
            fixture.legacy.FixtureBackend.kill(info["Id"])
        docker("rm", info["Id"])
    observed = probe(lab, bound)
    write(lab.path / "stopped-state.json", observed)
    assert observed["target"]["digest"] == (ORIGINAL if action == "repeat_dispatch" else
                                            fixture.digest(b"mode=unknown\n"))
    assert observed["run_status"] == "running" and observed["attempt_status"] == "active"
    assert not observed["proposal"] and not observed["report"] and not observed["evidence"]
    assert "response.json" not in observed["journal"]
    dispatched = len(fixture.events(result, "mock_codex_dispatched"))
    assert dispatched == int(action == "before_receive")
    assert result["codex_start_requests"] == result["codex_launches_confirmed"] == 0
    assert observed["renames"] == 0
    replay_status = "attempt_resume_conflict" if action == "before_claim" else "codex_dispatch_uncertain"
    replay = lab.invoke("resume", replay_status)
    fixture.assert_dispatch(replay, 0)
    assert_resume_error(replay, replay_status, 81 if action == "before_claim" else 80)
    resumed = probe(lab, bound)
    write(lab.path / "resumed-state.json", resumed)
    assert resumed == observed
    correct = (result["status"], result["reason"], result.get("exit_code")) == (
        status, command + "_unconfirmed", exit_code)
    return {"status": "passed" if correct else "failed", "dispatch": [dispatched, 0],
            "renames": [observed["renames"], resumed["renames"]], "expected": error,
            "observed": {key: result.get(key) for key in ("status", "reason", "exit_code")}}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--evidence-dir", type=Path, required=True)
    parser.add_argument("--worker-image", default="devflow-phase4a-s4-worker:local")
    parser.add_argument("--case", action="append")
    args = parser.parse_args()
    names = [*BROKER_CASES, *STAGES, *CONFLICTS, "approved-before-done"]
    if args.case and (unknown := set(args.case) - set(names)):
        parser.error(f"unknown cases: {sorted(unknown)}")
    path = args.evidence_dir.resolve()
    path.mkdir(mode=0o700)
    stock = docker("image", "inspect", "--format", "{{.Id}}", args.worker_image).decode().strip()
    cases = args.case or names
    image = build_probe_image(stock, path) if set(cases) - BROKER_CASES.keys() else None
    results = {}
    try:
        for name in cases:
            case_path = path / name
            case_path.mkdir()
            with fixture.owned_volume(orch.SOURCE_VOLUME_PREFIX + "s5-",
                                      orch.SOURCE_VOLUME_LABEL + "=" + fixture.PROJECT) as volume:
                lab = fixture.Lab(case_path, volume, stock if name in BROKER_CASES else image)
                lab.seed()
                if name in BROKER_CASES:
                    result = broker_fault(lab, name)
                elif name == "approved-before-done":
                    result = after_approval(lab)
                elif name in CONFLICTS:
                    result = stop_and_resume(lab, CONFLICTS[name], name)
                else:
                    result = stop_and_resume(lab, name)
                assert not lab.attached()
            results[name] = dict(result, volume=volume, volume_removed=True)
            write(path / "summary.json", results)
            print(name, result["status"], result["renames"], flush=True)
    finally:
        if image:
            docker("image", "rm", image)
    if any(case["status"] == "failed" for case in results.values()):
        raise SystemExit(1)


if __name__ == "__main__":
    main()
