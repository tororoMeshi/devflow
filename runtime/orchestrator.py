#!/usr/bin/env python3
"""Single-host broker and sequential Devflow Orchestrator."""

import argparse
from contextlib import contextmanager
from datetime import datetime, timezone
import fcntl
import hashlib
import json
import math
import os
from pathlib import Path, PurePosixPath
import re
import signal
import stat
import subprocess
import sys
import time
import uuid

sys.dont_write_bytecode = True
HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE / "work/phase2"))
from run import restricted  # Phase 2–3-B container restrictions


ADAPTER = "/usr/local/bin/codex-adapter"
LABEL = "devflow.phase3c"
PHASE4A = "phase4a"
SOURCE_CONFIG = ("fixture/target.txt", "source_content")
SOURCE_PROJECT = "source-edit-lab"
SOURCE_VOLUME_PREFIX = "devflow-phase4a-"
SOURCE_VOLUME_LABEL = "devflow.phase4a.disposable"
SOURCE_IMAGE_LABEL = "devflow.phase4a.worker"
SOURCE_CODEX_CONFIG = ("gpt-6.2-sol", "high", "default")
PHASE4A_CODEX_IMAGE = "sha256:344ea6aaba14f92d3848b52085b5b280abd2fc566c6b814961f063429c7e2efc"
PHASE4A_AUTH_VOLUME = "devflow-phase4a-s6-auth"
PHASE4A_AUTH_LABEL = "devflow.phase4a.auth"
PHASE4A_AUTH_OWNER = "devflow-phase4a-s6-auth-owner"
CODEX_HOME = "/home/node/.codex"
# Codex 0.170.0 uses these fixed paths under CODEX_HOME for runtime data.
CODEX_TMPFS = {
    f"{CODEX_HOME}/{name}": "rw,nosuid,nodev,size=16m,uid=1000,gid=1000,mode=0700"
    for name in ("tmp", ".tmp", "shell_snapshots", "skills")
}
TMPFS = "/ipc:rw,nosuid,nodev,noexec,size=4m,uid=1001,gid=1001,mode=0700"
LIMIT = 1024 * 1024
BINDING = ("flow_run_id", "step_id", "attempt_id", "work_package_digest")
PATTERNS = (r"run_[0-9a-f]{32}", r"[a-zA-Z0-9_-]+", r"attempt_[0-9]{20}", r"sha256:[0-9a-f]{64}")

STOPS = {
    "completed": (False, "none"),
    "flow_finished": (False, "inspect_finished_flow"),
    "no_active_flow": (False, "start_flow_with_devflow"),
    "approval_required": (False, "review_evidence_approve_bound_attempt_then_run"),
    "required_check_failed": (False, "review_required_check_and_resolve_in_devflow"),
    "required_evidence_missing": (False, "inspect_required_artifact_or_check_evidence"),
    "codex_dispatch_uncertain": (False, "inspect_dispatch_receipt_and_owned_containers_manually"),
    "attempt_resume_conflict": (False, "inspect_current_binding_and_saved_attempt_manually"),
    "project_execution_locked": (True, "inspect_current_worker_and_wait_for_lock"),
    "environment_error": (True, "restore_environment_then_run"),
    "execution_limit": (True, "inspect_current_state_and_run_with_sufficient_limits"),
    "interrupted": (True, "inspect_current_state_then_run"),
    "internal_error": (False, "inspect_audit_and_core_diagnostics"),
    "approved": (False, "run_orchestrator"),
}
GATE_CODES = {
    "missing_approval": "approval_required",
    "failed_check": "required_check_failed",
    "missing_check": "required_evidence_missing",
    "missing_input": "required_evidence_missing",
    "input_unavailable": "required_evidence_missing",
    "missing_artifact": "required_evidence_missing",
    "missing_artifact_evidence": "required_evidence_missing",
    "artifact_unavailable": "required_evidence_missing",
    "artifact_evidence_mismatch": "attempt_resume_conflict",
}
CORE_CODES = {
    "error_no_active_flow": "no_active_flow",
    "error_stale_attempt": "attempt_resume_conflict",
    "error_invalid_attempt_id": "attempt_resume_conflict",
    "error_step_attempt_mismatch": "attempt_resume_conflict",
    "error_work_package_binding_mismatch": "attempt_resume_conflict",
    "error_execution_report_run_mismatch": "attempt_resume_conflict",
    "error_conflicting_execution_report": "attempt_resume_conflict",
    "error_check_context_mismatch": "attempt_resume_conflict",
    "error_check_run_mismatch": "attempt_resume_conflict",
    "error_artifact_file_missing": "required_evidence_missing",
    "error_artifact_evidence_mismatch": "attempt_resume_conflict",
    "error_entry_missing_required_input": "required_evidence_missing",
    "error_entry_input_unavailable": "required_evidence_missing",
    "error_missing_required_input": "required_evidence_missing",
    "error_input_unavailable": "required_evidence_missing",
    "error_missing_required_artifact": "required_evidence_missing",
    "error_missing_artifact_evidence": "required_evidence_missing",
    "error_missing_required_check": "required_evidence_missing",
    "error_failed_required_check": "required_check_failed",
    "error_artifact_unsafe": "required_evidence_missing",
    "error_missing_required_approval": "approval_required",
}


class Stop(Exception):
    def __init__(self, status, code, **details):
        super().__init__(code)
        self.status, self.code, self.details = status, code, details


def core_stop(code):
    raise Stop(CORE_CODES.get(code, code if code in STOPS else "internal_error"), code)


def source_fixture_response(_bound, _request):
    return {"artifacts": [{"path": "out/proposed-content.txt", "content": "mode=enabled\n"}]}


def decode(raw, maximum=LIMIT):
    try:
        value = json.loads(raw) if len(raw) <= maximum else None
    except (ValueError, UnicodeError):
        value = None
    if not isinstance(value, dict):
        raise Stop("internal_error", "invalid_json_object")
    return value


def encoded(value):
    return json.dumps(value, ensure_ascii=False, separators=(",", ":")).encode()


def identity(value):
    keys = {key: value.get(key) for key in BINDING}
    if any(not isinstance(v, str) or not re.fullmatch(pattern, v)
           for v, pattern in zip(keys.values(), PATTERNS)):
        raise Stop("attempt_resume_conflict", "invalid_attempt_binding")
    return keys


class Audit:
    def __init__(self, directory, project, volume):
        self.owner = uuid.uuid4().hex
        directory.mkdir(parents=True, exist_ok=True, mode=0o700)
        self.path = directory / (self.owner + ".jsonl")
        self.project, self.volume = project, volume
        self.fd = os.open(self.path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        try:
            self.write("invocation_started", project=project, volume=volume)
            dir_fd = os.open(directory, os.O_RDONLY | os.O_DIRECTORY)
            try:
                os.fsync(dir_fd)
            finally:
                os.close(dir_fd)
        except BaseException:
            os.close(self.fd)
            raise

    def write(self, event, **details):
        record = {"time": datetime.now(timezone.utc).isoformat(), "event": event,
                  "owner": self.owner, **details}
        data = encoded(record) + b"\n"
        while data:
            data = data[os.write(self.fd, data):]
        os.fsync(self.fd)

    def close(self):
        os.close(self.fd)


@contextmanager
def project_lock(volume, project):
    directory = Path(f"/tmp/devflow-phase3c-{os.getuid()}")
    directory.mkdir(exist_ok=True, mode=0o700)
    attrs = directory.lstat()
    if not stat.S_ISDIR(attrs.st_mode) or attrs.st_uid != os.getuid() or attrs.st_mode & 0o077:
        raise Stop("environment_error", "unsafe_host_lock_directory")
    key = hashlib.sha256(encoded([volume, project])).hexdigest()
    fd = os.open(directory / (key + ".lock"), os.O_CREAT | os.O_NOFOLLOW | os.O_RDWR, 0o600)
    try:
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise Stop("project_execution_locked", "host_project_execution_locked") from None
        yield
    finally:
        os.close(fd)


class DockerProject:
    def __init__(self, args, audit, *, executor=None):
        self.args, self.audit, self.executor = args, audit, executor
        if args.suite == PHASE4A:
            if args.real_codex:
                self.executor = None
            elif executor is None:
                self.executor = source_fixture_response
        self.source_mountpoint = None
        self.deadline = time.monotonic() + args.max_seconds
        self.owned = {}
        self.retained = set()
        self.protected = set()
        self.start_requests = self.starts = self.responses = self.requests = 0
        self.worker_image = None
        self.codex_image = None

    def remaining(self):
        remaining = self.deadline - time.monotonic()
        if remaining <= 0:
            raise Stop("execution_limit", "time_limit")
        return remaining

    def docker(self, *args, data=None, check=True, timeout=30):
        remaining = self.remaining()
        try:
            result = subprocess.run(["docker", *args], input=data, capture_output=True,
                                    timeout=min(remaining, timeout), check=False)
        except subprocess.TimeoutExpired:
            if remaining <= timeout:
                raise Stop("execution_limit", "time_limit", operation=args[0]) from None
            raise Stop("environment_error", "docker_timeout", operation=args[0]) from None
        except OSError:
            raise Stop("environment_error", "docker_unavailable", operation=args[0]) from None
        if check and result.returncode:
            raise Stop("environment_error", "docker_command_failed", operation=args[0], exit_code=result.returncode)
        return result

    def image(self, ref):
        value = self.docker("image", "inspect", "--format", "{{.Id}}", ref).stdout.decode().strip()
        if not re.fullmatch(PATTERNS[3], value):
            raise Stop("environment_error", "invalid_docker_image_id")
        return value

    def require_local_volume(self, name):
        result = self.docker("volume", "inspect", "--format", "{{json .}}", name)
        volume = decode(result.stdout)
        if volume.get("Name") != name or volume.get("Driver") != "local" or volume.get("Options"):
            raise Stop("environment_error", "unsupported_docker_volume")
        return volume

    def preflight(self):
        reserved = self.args.volume.startswith(SOURCE_VOLUME_PREFIX)
        if self.args.suite != PHASE4A:
            if reserved or self.args.auth_volume.startswith(SOURCE_VOLUME_PREFIX):
                raise Stop("environment_error", "phase4a_volume_requires_phase4a_suite")
            return
        if self.args.project != SOURCE_PROJECT or not reserved:
            raise Stop("environment_error", "phase4a_requires_disposable_volume")
        volume = self.require_local_volume(self.args.volume)
        mountpoint = PurePosixPath(volume["Mountpoint"])
        if (not mountpoint.is_absolute() or mountpoint == PurePosixPath("/")
                or (volume.get("Labels") or {}).get(SOURCE_VOLUME_LABEL) != SOURCE_PROJECT):
            raise Stop("environment_error", "phase4a_requires_disposable_volume")
        self.source_mountpoint = mountpoint
        self.require_exclusive_source_volume()
        self.worker_image = self.image(self.args.worker_image)
        label = self.docker("image", "inspect", "--format",
                            '{{index .Config.Labels "' + SOURCE_IMAGE_LABEL + '"}}',
                            self.worker_image).stdout.decode().strip()
        if label != "source-edit":
            raise Stop("environment_error", "phase4a_worker_image_required")
        if self.args.real_codex:
            auth = self.require_local_volume(self.args.auth_volume)
            if (auth.get("Labels") or {}).get(PHASE4A_AUTH_LABEL) != "s6":
                raise Stop("environment_error", "phase4a_dedicated_auth_volume_required")
            self.require_exclusive_auth_volume()
            self.codex_image = self.image(self.args.codex_image)
            if self.codex_image != PHASE4A_CODEX_IMAGE:
                raise Stop("environment_error", "phase4a_fixed_codex_image_required")
            model, effort, tier = SOURCE_CODEX_CONFIG
            self.audit.write("phase4a_codex_config", image=self.codex_image, model=model,
                             reasoning_effort=effort, service_tier=tier)
        self.audit.write("phase4a_preflight", worker_image=self.worker_image, project=self.args.project)

    def require_exclusive_auth_volume(self, allowed=None):
        result = self.docker("ps", "-aq", "--no-trunc", "--filter", f"volume={self.args.auth_volume}")
        if any(cid != allowed for cid in result.stdout.decode().splitlines()):
            raise Stop("environment_error", "phase4a_auth_volume_in_use")

    def require_exclusive_source_volume(self, allowed=None):
        if self.args.suite != PHASE4A:
            return
        if self.source_mountpoint is None:
            raise Stop("environment_error", "phase4a_volume_unverified")
        listed = self.docker("ps", "-aq", "--no-trunc").stdout.decode().splitlines()
        if listed:
            fmt = '{{.Id}} {{json .Mounts}}'
            scan = self.docker("inspect", "--type", "container", "--format", fmt, *listed)
            for line in scan.stdout.decode().splitlines():
                cid, _, raw = line.partition(" ")
                if cid == allowed:
                    continue
                for mount in json.loads(raw) or []:
                    source = PurePosixPath(mount.get("Source") or ".")
                    if (mount.get("Name") == self.args.volume
                            or (source.is_absolute() and (source.is_relative_to(self.source_mountpoint)
                                                          or self.source_mountpoint.is_relative_to(source)))):
                        self.audit.write("phase4a_volume_access_detected", id=cid, mount_type=mount["Type"])
                        raise Stop("attempt_resume_conflict", "phase4a_volume_in_use", container=cid)
        self.audit.write("phase4a_volume_exclusive", allowed=allowed)

    def inspect(self, cid):
        return decode(self.docker("inspect", "--type", "container", "--format", "{{json .}}", cid).stdout)

    def labels(self, role):
        return {LABEL + ".owner": self.audit.owner, LABEL + ".role": role,
                LABEL + ".project": self.args.project, LABEL + ".volume": self.args.volume}

    def mount_project(self):
        return ["--mount", f"type=volume,source={self.args.volume},target=/project,volume-subpath={self.args.project}"]

    def isolation(self, cid, role):
        info = self.inspect(cid)
        config, host, mounts = info["Config"], info["HostConfig"], info["Mounts"]
        codex = role == "codex"
        source = self.args.auth_volume if codex else self.args.volume
        destination = CODEX_HOME if codex else "/project"
        source_codex = codex and self.args.real_codex
        mount_specs = host.get("Mounts") or []
        mount_options = (mount_specs[0].get("VolumeOptions") or {}) if len(mount_specs) == 1 else {}
        safe_mounts = [(m["Type"], m.get("Name"), m["Destination"]) for m in mounts]
        env = config.get("Env") or []
        tmpfs = host.get("Tmpfs") or {}
        if (info["Id"] != cid or info["Image"] != (self.codex_image if codex else self.worker_image)
                or any(config["Labels"].get(k) != v for k, v in self.labels(role).items())
                or config["User"] != ("node" if codex else "1001:1001")
                or host["NetworkMode"] != ("bridge" if codex else "none")
                or not host["ReadonlyRootfs"] or host["Privileged"] or host.get("CapAdd")
                or host.get("PidMode") == "host" or host.get("IpcMode") == "host"
                or host.get("RestartPolicy", {}).get("Name") not in ("", "no")
                or "ALL" not in [value.upper() for value in host["CapDrop"] or []]
                or not any("no-new-privileges" in value for value in host["SecurityOpt"] or [])
                or safe_mounts != [("volume", source, destination)]
                or (not codex and mount_options.get("Subpath") != self.args.project)
                or (source_codex and (mounts[0].get("RW") is not True or mount_options.get("NoCopy") is not True
                                      or info.get("Name") != "/" + PHASE4A_AUTH_OWNER
                                      or any(tmpfs.get(path) != flags for path, flags in CODEX_TMPFS.items())
                                      or host.get("LogConfig", {}).get("Type") != "none"
                                      or f"CODEX_HOME={CODEX_HOME}" not in env
                                      or any(value.split("=", 1)[0] in ("OPENAI_API_KEY", "CODEX_API_KEY",
                                                                         "CODEX_ACCESS_TOKEN") for value in env)))
                or (self.args.suite == PHASE4A and not codex and mounts[0].get("RW") is not True)
                or (role == "worker" and host.get("Tmpfs", {}).get("/ipc") != TMPFS.split(":", 1)[1])):
            raise Stop("environment_error", "container_isolation_mismatch", role=role)
        self.audit.write("container_isolation_verified", id=cid, role=role, image=info["Image"],
                         user=config["User"], network=host["NetworkMode"], read_only=True,
                         cap_drop=host["CapDrop"], mounts=safe_mounts, mount_rw=mounts[0]["RW"],
                         fresh_ipc=role == "worker")

    @contextmanager
    def container(self, role, options, command, *, parent_worker=None):
        if parent_worker is not None and (role != "codex" or self.owned.get(parent_worker) != "worker"):
            raise Stop("attempt_resume_conflict", "codex_parent_worker_unverified")
        self.require_exclusive_source_volume(parent_worker)
        labels = [part for key, value in self.labels(role).items() for part in ("--label", f"{key}={value}")]
        self.audit.write("container_create_requested", role=role)
        cid = self.docker("create", *labels, *options, *command).stdout.decode().strip()
        if not re.fullmatch(r"[0-9a-f]{64}", cid):
            raise Stop("environment_error", "invalid_container_id", role=role)
        self.owned[cid] = role
        self.audit.write("container_created", id=cid, role=role)
        unresolved_stop = False
        try:
            self.isolation(cid, role)
            self.require_exclusive_source_volume(parent_worker or cid)
            yield cid
        except Stop as error:
            unresolved_stop = (self.args.suite == PHASE4A and role == "worker"
                               and ((error.code.startswith("broker-") and error.details.get("exit_code") in (80, 81))
                                    or (self.args.real_codex and error.status == "codex_dispatch_uncertain")))
            raise
        finally:
            self.collect(cid)
            try:
                self.require_exclusive_source_volume(parent_worker)
            except Stop as error:
                # Keep the dispatch error when the only attachment is its retained Worker.
                if (not unresolved_stop or error.code != "phase4a_volume_in_use"
                        or error.details.get("container") != cid or cid not in self.retained):
                    raise

    def collect(self, cid):
        role = self.owned[cid]
        try:
            reason = self.retention_reason(cid, role)
            if reason is None:
                self.docker("rm", cid)
                self.audit.write("container_removed", id=cid, role=role)
                return
        except (Stop, KeyError):
            reason = "ownership_or_state_unverified"
        self.retained.add(cid)
        self.audit.write("container_retained", id=cid, role=role, reason=reason)

    def retention_reason(self, cid, role):
        if cid in self.protected:
            return "dispatch_unresolved"
        info = self.inspect(cid)
        labels = info["Config"]["Labels"]
        if info["Id"] != cid or any(labels.get(k) != v for k, v in self.labels(role).items()):
            return "ownership_or_state_unverified"
        state = info["State"]
        if state["Running"]:
            return "container_is_running"
        if state["Status"] not in ("created", "exited"):
            return "container_state_unverified"
        return None

    def control(self, *args):
        if self.worker_image is None:
            self.require_local_volume(self.args.volume)
            self.worker_image = self.image(self.args.worker_image)
        options = restricted([], user="1001:1001") + self.mount_project()
        script = (HERE / "project_control.py").read_text()
        with self.container("control", options, [self.worker_image, "python3", "-c", script, *args]) as cid:
            self.audit.write("core_command_requested", id=cid, command=args[0])
            result = self.docker("start", "-a", cid, check=False)
            if result.returncode:
                raise Stop("environment_error", "core_control_container_failed", exit_code=result.returncode)
            value = decode(result.stdout)
            if "error" in value:
                core_stop(value["error"])
            return value

    def current(self):
        return self.control("current")

    def done(self, bound):
        if self.control("done", *bound.values()) != {"transitioned": True}:
            raise Stop("internal_error", "invalid_done_result")

    def completion_context(self, bound):
        value = self.control("completion", *bound.values())
        self.audit.write("completion_context_refreshed", binding=bound, context=value)
        return value

    def approve(self, bound, note):
        command = "approve-phase4a" if self.args.suite == PHASE4A else "approve"
        if self.control(command, *bound.values(), note) != {"approved": True}:
            raise Stop("internal_error", "invalid_approve_result")

    def worker_command(self, bound):
        executor = self.adapter_command("resume", bound["flow_run_id"], bound["work_package_digest"])
        return [self.worker_image, ADAPTER, "lock-runner", "execute", "--project-root", "/project",
                "--step", bound["step_id"], "--attempt", bound["attempt_id"],
                "--timeout", f"{min(270, math.ceil(self.remaining()))}s", "--record-artifacts",
                "--check-adapter", "python3", "--check-adapter-arg", f"/opt/{self.args.suite}/check_adapter.py",
                "--check-timeout", "15s", "--completion-context", "--attempt-resume", "--",
                *executor]

    def adapter_command(self, command, *args):
        if self.args.suite == PHASE4A:
            return [ADAPTER, "source-edit", command, *SOURCE_CONFIG, *args]
        return [ADAPTER, command, *args]

    def checkpoint(self, stage, worker, bound):
        """Test seam for deterministic interruption at a protocol boundary."""

    def request(self, raw, bound):
        value = decode(raw)
        dispatch = value["dispatch"]
        binding = dict(dispatch["binding"])
        binding["flow_run_id"] = binding.pop("run_id")
        prompt = value["prompt"]
        if (identity(binding) != bound or binding["version"] != 1
                or not re.fullmatch(r"[A-Z2-7]{26}", dispatch["session"])
                or "sha256:" + hashlib.sha256(prompt.encode()).hexdigest() != binding["prompt_digest"]):
            raise Stop("attempt_resume_conflict", "invalid_worker_request_binding")
        self.requests += 1
        self.audit.write("worker_request", binding=bound, prompt_digest=binding["prompt_digest"])
        return value

    def broker_command(self, worker, command, data):
        self.require_exclusive_source_volume(worker)
        self.audit.write(command + "_requested", worker=worker)
        result = self.docker("exec", "-i", worker, *self.adapter_command(command), data=data, check=False)
        if result.returncode:
            if self.args.suite == PHASE4A and result.returncode in (80, 81):
                status = "codex_dispatch_uncertain" if result.returncode == 80 else "attempt_resume_conflict"
                raise Stop(status, command + "_unconfirmed", exit_code=result.returncode)
            if re.search(rb"^codex-adapter: attempt_resume_conflict\b", result.stderr, re.M):
                raise Stop("attempt_resume_conflict", command + "_conflict")
            if command == "broker-receive" and result.stderr.splitlines() == [b"codex-adapter: missing declared artifact"]:
                raise Stop("required_evidence_missing", "missing_declared_artifact", dispatch_unresolved=True)
            raise Stop("codex_dispatch_uncertain", command + "_unconfirmed")
        self.audit.write(command + "_acknowledged", worker=worker)

    def dispatch(self, worker, bound, raw, request):
        if self.executor is not None:
            self.exchange(worker, bound, raw, request, None)
            return
        if self.codex_image is None:
            self.require_local_volume(self.args.auth_volume)
            self.codex_image = self.image(self.args.codex_image)
        mount = f"type=volume,source={self.args.auth_volume},target={CODEX_HOME}"
        options = restricted(["-i"], network="bridge", user="node")
        entry = (HERE / "work/phase3/codex-entry.js").read_text()
        command = [self.codex_image, "node", "-e", entry]
        container_args = {}
        if self.args.real_codex:
            mount += ",volume-nocopy"
            options += ["--name", PHASE4A_AUTH_OWNER, "--log-driver", "none",
                        "--env", f"CODEX_HOME={CODEX_HOME}"]
            for path, flags in CODEX_TMPFS.items():
                options += ["--tmpfs", f"{path}:{flags}"]
            command.extend(SOURCE_CODEX_CONFIG)
            container_args["parent_worker"] = worker
        options += ["--mount", mount]
        with self.container("codex", options, command, **container_args) as cid:
            if self.args.real_codex:
                self.require_exclusive_auth_volume(cid)
            self.exchange(worker, bound, raw, request, cid)

    def exchange(self, worker, bound, raw, request, cid):
        self.audit.write("dispatch_bound", binding=bound, worker=worker, codex=cid)
        if cid:
            self.protected.add(cid)
        try:
            self.broker_command(worker, "broker-claim", raw)
            self.checkpoint("after_claim", worker, bound)
            if self.args.suite == PHASE4A:
                self.broker_command(worker, "broker-dispatch", raw)
            if cid:
                payload = self.start_codex(cid, bound, request)
            else:
                if self.args.suite == PHASE4A:
                    self.audit.write("mock_codex_dispatched", binding=bound, worker=worker)
                payload = self.executor(bound, request)
            self.broker_command(worker, "broker-receive", encoded({"dispatch": request["dispatch"], "payload": payload}))
        except Stop as error:
            if error.status in ("attempt_resume_conflict", "codex_dispatch_uncertain", "required_evidence_missing"):
                raise
            raise Stop("codex_dispatch_uncertain", error.code, **error.details) from error
        self.responses += 1
        self.audit.write("response_saved", binding=bound, worker=worker, codex=cid)
        if cid:
            self.protected.remove(cid)
        self.checkpoint("after_response", worker, bound)

    def start_codex(self, cid, bound, request):
        self.audit.write("codex_start_requested", id=cid, binding=bound)
        self.start_requests += 1
        job = {"prompt": request["prompt"]}
        if not self.args.real_codex:
            job["work_package_digest"] = bound["work_package_digest"]
        result = self.docker("start", "-ai", cid, check=False, timeout=210, data=encoded(job))
        state = self.inspect(cid)["State"]
        started = state["StartedAt"] != "0001-01-01T00:00:00Z"
        self.starts += int(started)
        self.audit.write("codex_start_observed", id=cid, started=started, status=state["Status"],
                         docker_exit=result.returncode, container_exit=state["ExitCode"])
        if not started or result.returncode or state["Status"] != "exited" or state["ExitCode"] != 0:
            raise Stop("codex_dispatch_uncertain", "codex_process_failed")
        response = decode(result.stdout)
        if self.args.real_codex:
            runtime = response["runtime"]
            self.audit.write("phase4a_codex_runtime", id=cid, binding=bound, runtime=runtime)
            if response.get("ok") is not True:
                raise Stop("codex_dispatch_uncertain", "phase4a_codex_" + runtime["failure"])
            self.audit.write("phase4a_codex_payload_received", id=cid, binding=bound,
                             digest="sha256:" + hashlib.sha256(encoded(response["payload"])).hexdigest())
        if response.get("ok") is not True or not isinstance(response.get("payload"), dict):
            raise Stop("codex_dispatch_uncertain", "codex_response_unavailable")
        return response["payload"]

    def attempt(self, bound):
        options = restricted([], user="1001:1001") + ["--tmpfs", TMPFS] + self.mount_project()
        with self.container("worker", options, self.worker_command(bound)) as cid:
            self.docker("start", cid)
            self.audit.write("worker_started", id=cid, binding=bound)
            requested = False
            while self.inspect(cid)["State"]["Running"]:
                self.checkpoint("poll", cid, bound)
                if not requested:
                    candidate = self.docker("exec", cid, "cat", "/ipc/request.json", check=False)
                    if candidate.returncode == 0:
                        request = self.request(candidate.stdout, bound)
                        self.checkpoint("before_claim", cid, bound)
                        self.dispatch(cid, bound, candidate.stdout, request)
                        requested = True
                time.sleep(min(0.15, self.remaining()))
            state = self.inspect(cid)["State"]
            logs = self.docker("logs", cid)
            self.audit.write("worker_exited", id=cid, binding=bound, exit_code=state["ExitCode"], request=requested)
            if b"codex-adapter: project_execution_locked" in logs.stderr.splitlines():
                core_stop("project_execution_locked")
            if state["ExitCode"] >= 128 or state["OOMKilled"]:
                raise Stop("environment_error", "worker_abnormal_exit", exit_code=state["ExitCode"])
            value = decode(logs.stdout)
            if state["ExitCode"] and not value.get("error"):
                raise Stop("environment_error", "worker_exit_result_mismatch", exit_code=state["ExitCode"])
            self.audit.write("runner_result", binding=bound, result=value)
            return value

    def inventory(self, owner):
        label = self.labels("worker")
        label[LABEL + ".owner"] = owner
        del label[LABEL + ".role"]
        filters = [part for key, value in label.items() for part in ("--filter", f"label={key}={value}")]
        listed = self.docker("ps", "-aq", "--no-trunc", *filters).stdout.decode().splitlines()
        entries = []
        for cid in listed:
            info = self.inspect(cid)
            labels, state = info["Config"]["Labels"], info["State"]
            if any(labels.get(key) != value for key, value in label.items()):
                continue
            entries.append({"id": cid, "role": labels.get(LABEL + ".role"), "status": state["Status"],
                            "running": state["Running"], "exit_code": state["ExitCode"],
                            "started_at": state["StartedAt"], "next_operation": "manual_review"})
        return entries


def completion(value, bound, refresh_context):
    error = value.get("error")
    if value.get("schema_version") != 4:
        raise Stop("internal_error", "invalid_runner_schema")
    # Runner has no full identity when Core rejects the WorkPackage before the executor.
    if value.get("flow_run_id") or value.get("work_package_digest") or not error:
        if identity(value) != bound:
            raise Stop("attempt_resume_conflict", "stale_runner_result")
    context = value.get("completion_context")
    if (error == {"category": "artifact_contract", "code": "error_artifact_record_after_approval"}
            and value.get("report_idempotent") is True and value.get("execution_report_digest")):
        # The Adapter verified the saved response before Runner replayed the
        # report. Core freezes evidence after approval, including same-content records.
        context = refresh_context(bound)
        if context["approval"]["status"] != "approved":
            raise Stop("attempt_resume_conflict", "approval_changed_during_replay")
    elif error:
        code, category = error["code"], error["category"]
        if code in CORE_CODES or code in STOPS:
            core_stop(code)
        if code == "timeout":
            raise Stop("execution_limit", "runner_timeout", runner_error=error)
        if category.endswith("_process") or category.endswith("_io"):
            raise Stop("environment_error", code, runner_error=error)
        raise Stop("internal_error", code, runner_error=error)
    if value["status"] != "recorded" or value["report_outcome"] != "completed":
        raise Stop("internal_error", "execution_report_not_completed")
    if (context["schema_version"] != 1 or tuple(context.get(key) for key in BINDING[:3]) !=
            tuple(bound[key] for key in BINDING[:3]) or context["is_current_attempt"] is not True
            or context["attempt_status"] != "active"):
        raise Stop("attempt_resume_conflict", "stale_completion_context")
    decision = context["completion"]
    if decision["status"] == "ready" and decision.get("blocker") is None:
        return
    if decision["status"] == "blocked" and decision["blocker"]:
        blocker = decision["blocker"]
        code = blocker["code"]
        raise Stop(GATE_CODES.get(code, "internal_error"), code, completion_blocker=blocker)
    raise Stop("attempt_resume_conflict", "completion_context_not_current")


class Orchestrator:
    def __init__(self, args, backend):
        self.args, self.backend = args, backend
        self.bound = None
        self.run_id = None
        self.transitions = self.retries = self.attempts = 0

    def run(self):
        backend = self.backend
        snapshot = backend.current()
        self.run_id = snapshot["flow_run_id"]
        if not re.fullmatch(PATTERNS[0], self.run_id):
            raise Stop("attempt_resume_conflict", "invalid_flow_run_id")
        while True:
            backend.remaining()
            if snapshot["flow_run_id"] != self.run_id:
                raise Stop("attempt_resume_conflict", "flow_run_changed")
            status = snapshot["status"]
            if status == "completed":
                raise Stop("completed", "core_flow_completed")
            if status == "finished":
                raise Stop("flow_finished", "core_flow_finished")
            if status != "running":
                raise Stop("internal_error", "unknown_core_status")
            self.bound = identity(snapshot)
            if self.transitions >= self.args.max_transitions:
                raise Stop("execution_limit", "transition_limit")
            backend.audit.write("attempt_selected", binding=self.bound)
            self.execute_attempt()
            backend.done(self.bound)
            self.transitions += 1
            backend.audit.write("transition_committed", binding=self.bound)
            snapshot = backend.current()
            if snapshot["status"] == "running" and identity(snapshot) == self.bound:
                raise Stop("attempt_resume_conflict", "transition_did_not_change_attempt")

    def execute_attempt(self):
        backend = self.backend
        while True:
            self.attempts += 1
            try:
                completion(backend.attempt(self.bound), self.bound, backend.completion_context)
                return
            except Stop as error:
                if error.status != "environment_error" or self.args.max_retries == 0:
                    raise
                if self.retries >= self.args.max_retries:
                    raise Stop("execution_limit", "retry_limit", last_code=error.code) from error
                backend.remaining()
                snapshot = backend.current()
                if snapshot["status"] != "running" or identity(snapshot) != self.bound:
                    raise Stop("attempt_resume_conflict", "attempt_changed_before_retry") from error
                self.retries += 1
                backend.audit.write("attempt_retry", binding=self.bound, code=error.code)

    def result(self, stop):
        retryable, next_operation = STOPS[stop.status]
        backend = self.backend
        return {"schema_version": 1, "status": stop.status, "reason": stop.code, "retryable": retryable,
                "next_operation": next_operation, "project": self.args.project, "run_id": self.run_id,
                "last_attempt": self.bound, "transitions": self.transitions, "retries": self.retries,
                "worker_attempts": self.attempts, "worker_requests": backend.requests,
                "codex_start_requests": backend.start_requests, "codex_launches_confirmed": backend.starts,
                "responses_saved": backend.responses, "owner": backend.audit.owner,
                "audit": str(backend.audit.path), "retained_containers": sorted(backend.retained), **stop.details}


def operate(args, backend_factory=DockerProject):
    audit = Audit(args.audit_dir, args.project, args.volume)
    backend = backend_factory(args, audit)
    flow = Orchestrator(args, backend)
    try:
        try:
            if args.command == "containers":
                return {"schema_version": 1, "status": "inventory", "owner": args.owner,
                        "containers": backend.inventory(args.owner)}, 0
            with project_lock(args.volume, args.project):
                backend.preflight()
                if args.command == "approve":
                    flow.bound = identity(vars(args))
                    flow.run_id = flow.bound["flow_run_id"]
                    backend.approve(flow.bound, args.note)
                    raise Stop("approved", "core_approval_recorded")
                flow.run()
        except Stop as stop:
            result = flow.result(stop)
        except KeyboardInterrupt:
            status = "codex_dispatch_uncertain" if backend.protected else "interrupted"
            result = flow.result(Stop(status, "host_interrupted"))
        except (KeyError, TypeError, ValueError, OSError) as error:
            status = "codex_dispatch_uncertain" if backend.protected else "internal_error"
            result = flow.result(Stop(status, "host_error", error_type=type(error).__name__))
        audit.write("invocation_stopped", result=result)
        return result, 0 if result["status"] in ("completed", "approved") else 2
    finally:
        audit.close()


def positive(value):
    parsed = int(value)
    if parsed < 1:
        raise argparse.ArgumentTypeError("value must be positive")
    return parsed


def arguments(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    for name in ("run", "approve", "containers"):
        command = commands.add_parser(name)
        command.add_argument("--project", required=True)
        command.add_argument("--volume", default="devflow-contract-lab")
        command.add_argument("--worker-image")
        command.add_argument("--codex-image")
        command.add_argument("--auth-volume", default="devflow-codex-auth")
        command.add_argument("--suite", choices=("phase2", "phase3", PHASE4A), default="phase3")
        command.add_argument("--max-transitions", type=positive, default=32)
        command.add_argument("--max-retries", type=int, choices=range(0, 11), default=0)
        command.add_argument("--max-seconds", type=positive, default=900)
        command.add_argument("--audit-dir", type=Path,
                             default=Path(os.environ.get("XDG_STATE_HOME", Path.home() / ".local/state")) / "devflow-phase3c")
    parser.set_defaults(real_codex=False)
    commands.choices["run"].add_argument("--real-codex", action="store_true",
                                         help="use the real Codex container for the phase4a suite")
    approve = commands.choices["approve"]
    for key in BINDING:
        approve.add_argument("--" + key.replace("_", "-"), required=True)
    approve.add_argument("--note", required=True)
    commands.choices["containers"].add_argument("--owner", required=True)
    args = parser.parse_args(argv)
    if args.real_codex and args.suite != PHASE4A:
        parser.error("--real-codex requires --suite phase4a")
    if args.real_codex and args.auth_volume != PHASE4A_AUTH_VOLUME:
        parser.error(f"--real-codex requires --auth-volume {PHASE4A_AUTH_VOLUME}")
    if args.codex_image is None:
        args.codex_image = PHASE4A_CODEX_IMAGE if args.real_codex else "devflow-codex-lab-ca:local"
    if args.worker_image is None:
        args.worker_image = ("devflow-phase4a-s4-worker:local" if args.suite == PHASE4A
                             else "devflow-phase3b-worker:local")
    if (not re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}", args.project)
            or not all(re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_.-]{1,127}", value)
                       for value in (args.volume, args.auth_volume))
            or args.volume == args.auth_volume):
        parser.error("invalid project or volumes; project and authentication volumes must be distinct")
    if args.command == "containers" and not re.fullmatch(r"[a-f0-9]{32}", args.owner):
        parser.error("invalid owner identifier")
    if args.command == "approve" and not args.note.strip():
        parser.error("approval note must be nonempty")
    if any(ref.startswith("-") for ref in (args.worker_image, args.codex_image)):
        parser.error("invalid image reference")
    return args


def main():
    args = arguments()

    def interrupt(_signum, _frame):
        raise KeyboardInterrupt

    signal.signal(signal.SIGTERM, interrupt)
    try:
        result, code = operate(args)
    except OSError as error:
        retryable, next_operation = STOPS["environment_error"]
        result, code = ({"schema_version": 1, "status": "environment_error", "reason": "audit_io_failed",
                         "retryable": retryable, "next_operation": next_operation,
                         "error_type": type(error).__name__}, 2)
    print(json.dumps(result, ensure_ascii=False))
    return code


if __name__ == "__main__":
    sys.exit(main())
