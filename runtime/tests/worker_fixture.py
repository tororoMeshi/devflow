"""Worker fixtures for the offline Orchestrator and resume tests."""

import hashlib
import time

import run as base

ADAPTER = "/usr/local/bin/codex-adapter"


def sha(data):
    return "sha256:" + hashlib.sha256(data).hexdigest()


def mount(volume, project):
    return ["--mount", f"type=volume,source={volume},target=/project,volume-subpath={project}"]


def command(worker, volume, project, args, **kwargs):
    return base.call(
        base.restricted(["run", "--rm", "-i"], user="1001:1001") + mount(volume, project) + [worker, *args],
        **kwargs,
    )


def setup(worker, volume, project, config="inputs", multiple=False):
    script = """
import os,pathlib,shutil
p=pathlib.Path('/lab')/os.environ['PROJECT']
p.mkdir(exist_ok=False)
for d in ('.devflow/flows','docs','out'):(p/d).mkdir(parents=True,exist_ok=True)
suite=os.environ['SUITE']
flow=os.environ['FLOW']
source=pathlib.Path('/opt')/suite
cue=(source/(flow+'.cue')).read_text()
if os.environ['MULTIPLE']=='1':
 old='artifacts: [{path: "out/requirements.md", required: true}]'
 new='artifacts: [{path: "out/requirements.md", required: true}, {path: "out/notes.md", required: true}]'
 assert cue.count(old)==1
 cue=cue.replace(old,new)
(p/'.devflow/flows'/(flow+'.cue')).write_text(cue)
shutil.copyfile(source/'task-request.md',p/'docs/task-request.md')
for root,dirs,files in os.walk(p):
 os.chown(root,1001,1001)
 for f in files:os.chown(os.path.join(root,f),1001,1001)
"""
    suite = "phase3" if config == "inputs" else "phase2"
    flow = "contract-" + config
    base.call(base.restricted(["run", "--rm"], user="0:0") + [
        "--cap-add", "CHOWN", "--env", "PROJECT=" + project, "--env", "SUITE=" + suite,
        "--env", "FLOW=" + flow, "--env", "MULTIPLE=" + str(int(multiple)),
        "--mount", f"type=volume,source={volume},target=/lab", worker, "python3", "-c", script,
    ])
    command(worker, volume, project, ["devflow", "start", flow, "--task-file", "docs/task-request.md"])


def worker_args(worker, volume, project, step, attempt, suite):
    flags = ["--tmpfs", "/ipc:rw,nosuid,nodev,noexec,size=4m,uid=1001,gid=1001,mode=0700"]
    runner = [ADAPTER, "lock-runner", "execute", "--project-root", "/project", "--devflow", "/usr/local/bin/devflow",
              "--step", step, "--attempt", attempt, "--timeout", "270s", "--record-artifacts",
              "--check-adapter", "python3", "--check-adapter-arg", f"/opt/{suite}/check_adapter.py",
              "--completion-context", "--attempt-resume", "--", ADAPTER, "resume"]
    return base.restricted(["create"], user="1001:1001") + flags + mount(volume, project) + [worker, *runner]


def await_file(cid, name, timeout=45):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        result = base.call(["exec", cid, "cat", "/ipc/" + name], check=False)
        if result.returncode == 0:
            return result.stdout
        if not base.inspect(cid)["State"]["Running"]:
            return None
        time.sleep(0.2)
    raise RuntimeError(f"worker did not publish {name}")
