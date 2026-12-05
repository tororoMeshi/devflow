import unittest
from unittest.mock import Mock, call
from subprocess import CompletedProcess

import orchestrator as orch


class OrchestratorTests(unittest.TestCase):
    def setUp(self):
        self.args = orch.arguments(["run", "--project", "fixture", "--max-retries", "2"])
        self.backend = Mock()
        self.first = {
            "flow_run_id": "run_" + "a" * 32, "step_id": "requirements",
            "attempt_id": "attempt_00000000000000000001", "work_package_digest": "sha256:" + "1" * 64,
        }
        self.second = dict(self.first, step_id="design", attempt_id="attempt_00000000000000000002",
                           work_package_digest="sha256:" + "2" * 64)
        self.flow = orch.Orchestrator(self.args, self.backend)

    def context(self, bound, blocker=None, approved=False):
        return {"schema_version": 1, **bound, "is_current_attempt": True, "attempt_status": "active",
                "approval": {"status": "approved" if approved else "pending"}, "completion": {
                    "status": "blocked" if blocker else "ready",
                    "blocker": {"code": blocker, "subject_id": None} if blocker else None,
                }}

    def runner(self, bound, *, blocker=None, error=None):
        return {"schema_version": 4, **bound, "status": "recorded", "report_outcome": "completed",
                "report_idempotent": True, "execution_report_digest": "sha256:" + "3" * 64,
                "error": error, "completion_context": None if error else self.context(bound, blocker)}

    def stop(self, status):
        with self.assertRaises(orch.Stop) as caught:
            self.flow.run()
        self.assertEqual(caught.exception.status, status)
        return caught.exception

    def test_two_steps_then_approval(self):
        self.backend.current.side_effect = [dict(self.first, status="running"), dict(self.second, status="running")]
        self.backend.attempt.side_effect = [self.runner(self.first), self.runner(self.second, blocker="missing_approval")]
        self.stop("approval_required")
        self.backend.done.assert_called_once_with(self.first)
        self.assertEqual(self.flow.attempts, 2)

    def test_terminal_does_not_run_worker(self):
        self.backend.current.return_value = {"flow_run_id": self.first["flow_run_id"], "status": "completed"}
        self.stop("completed")
        self.backend.attempt.assert_not_called()

    def test_stale_worker_and_context_cannot_transition(self):
        self.backend.current.return_value = dict(self.second, status="running")
        self.backend.attempt.return_value = self.runner(self.first)
        self.stop("attempt_resume_conflict")
        self.backend.done.assert_not_called()
        value = self.runner(self.second)
        value["completion_context"]["is_current_attempt"] = False
        self.backend.attempt.return_value = value
        self.stop("attempt_resume_conflict")
        self.backend.done.assert_not_called()

    def test_resume_uncertainty_and_conflict_cannot_retry(self):
        self.backend.current.return_value = dict(self.first, status="running")
        for code in ("codex_dispatch_uncertain", "attempt_resume_conflict"):
            with self.subTest(code=code):
                self.backend.attempt.reset_mock()
                self.backend.attempt.return_value = self.runner(self.first, error={"category": "attempt_resume", "code": code})
                self.stop(code)
                self.backend.attempt.assert_called_once()
        self.backend.done.assert_not_called()

    def test_retry_reloads_binding(self):
        self.backend.current.side_effect = [dict(self.first, status="running"), dict(self.second, status="running")]
        self.backend.attempt.side_effect = orch.Stop("environment_error", "worker_abnormal_exit")
        self.stop("attempt_resume_conflict")
        self.backend.attempt.assert_called_once_with(self.first)
        self.backend.done.assert_not_called()

    def test_retry_limit_counts_only_retries(self):
        self.backend.current.return_value = dict(self.first, status="running")
        self.backend.attempt.side_effect = orch.Stop("environment_error", "worker_abnormal_exit")
        self.assertEqual(self.stop("execution_limit").code, "retry_limit")
        self.assertEqual((self.flow.attempts, self.flow.retries), (3, 2))
        self.backend.done.assert_not_called()

    def test_core_projection_classifies_checks_and_evidence(self):
        self.backend.current.return_value = dict(self.first, status="running")
        for blocker, status in (("failed_check", "required_check_failed"),
                                ("missing_artifact_evidence", "required_evidence_missing")):
            with self.subTest(blocker=blocker):
                self.backend.attempt.return_value = self.runner(self.first, blocker=blocker)
                self.stop(status)
        self.backend.done.assert_not_called()

    def test_approved_evidence_can_be_replayed_with_refreshed_context(self):
        self.backend.current.side_effect = [dict(self.second, status="running"),
                                            {"flow_run_id": self.second["flow_run_id"], "status": "completed"}]
        self.backend.attempt.return_value = self.runner(self.second, error={
            "category": "artifact_contract", "code": "error_artifact_record_after_approval"})
        self.backend.completion_context.return_value = self.context(self.second, approved=True)
        self.stop("completed")
        self.backend.completion_context.assert_called_once_with(self.second)
        self.backend.done.assert_called_once_with(self.second)

    def test_unverified_report_cannot_use_approval_fallback(self):
        self.backend.current.return_value = dict(self.second, status="running")
        value = self.runner(self.second, error={"category": "artifact_contract", "code": "error_artifact_record_after_approval"})
        value["report_idempotent"] = False
        self.backend.attempt.return_value = value
        self.stop("internal_error")
        self.backend.completion_context.assert_not_called()
        self.backend.done.assert_not_called()


class DockerLifecycleTests(unittest.TestCase):
    def setUp(self):
        args = orch.arguments(["run", "--project", "fixture"])
        self.backend = orch.DockerProject(args, Mock(owner="a" * 32))
        self.cid = "b" * 64
        self.backend.owned[self.cid] = "codex"
        self.backend.inspect = Mock()
        self.backend.docker = Mock()

    def test_unresolved_dispatch_preserves_container(self):
        self.backend.protected.add(self.cid)
        self.backend.collect(self.cid)
        self.backend.inspect.assert_not_called()
        self.backend.docker.assert_not_called()
        self.assertIn(self.cid, self.backend.retained)

    def test_recovery_only_removes_own_stopped_container(self):
        state = {"Status": "running", "Running": True}
        labels = self.backend.labels("codex")
        self.backend.inspect.return_value = {"Id": self.cid, "Config": {"Labels": labels}, "State": state}
        self.backend.collect(self.cid)
        self.backend.docker.assert_not_called()
        state.update(Status="exited", Running=False)
        labels[orch.LABEL + ".owner"] = "c" * 32
        self.backend.collect(self.cid)
        self.backend.docker.assert_not_called()
        labels[orch.LABEL + ".owner"] = self.backend.audit.owner
        self.backend.collect(self.cid)
        self.backend.docker.assert_called_once_with("rm", self.cid)

    def test_missing_declared_artifact_is_reported_without_releasing_dispatch(self):
        self.backend.docker.return_value = CompletedProcess([], 2, b"", b"codex-adapter: missing declared artifact\n")
        with self.assertRaises(orch.Stop) as caught:
            self.backend.broker_command("worker-id", "broker-receive", b"{}")
        self.assertEqual(caught.exception.status, "required_evidence_missing")
        self.assertEqual(caught.exception.details, {"dispatch_unresolved": True})

    def test_phase4a_authentication_failure_keeps_dispatch_unresolved(self):
        args = orch.arguments(["run", "--suite", orch.PHASE4A, "--real-codex",
                               "--auth-volume", orch.PHASE4A_AUTH_VOLUME,
                               "--project", orch.SOURCE_PROJECT, "--volume", "devflow-phase4a-s6-test"])
        backend = orch.DockerProject(args, self.backend.audit)
        backend.broker_command = Mock()
        backend.inspect = Mock(return_value={"State": {
            "StartedAt": "2026-11-27T00:00:00Z", "Status": "exited", "ExitCode": 0,
        }})
        runtime = {"version": None, "model": None, "reasoning_effort": None,
                   "codex_exit": 1, "failure": "authentication_failed"}
        backend.docker = Mock(return_value=CompletedProcess(
            [], 0, orch.encoded({"ok": False, "runtime": runtime}), b"",
        ))
        worker, bound, raw = "worker-id", {"step_id": "edit"}, b"request"

        with self.assertRaises(orch.Stop) as caught:
            backend.exchange(worker, bound, raw, {"prompt": "fixture"}, self.cid)

        self.assertEqual(caught.exception.status, "codex_dispatch_uncertain")
        self.assertEqual(caught.exception.code, "phase4a_codex_authentication_failed")
        self.assertEqual(backend.broker_command.call_args_list, [
            call(worker, "broker-claim", raw), call(worker, "broker-dispatch", raw),
        ])
        backend.docker.assert_called_once()
        self.assertEqual(backend.responses, 0)
        self.assertIn(self.cid, backend.protected)
        backend.audit.write.assert_any_call("phase4a_codex_runtime", id=self.cid,
                                            binding=bound, runtime=runtime)

    def test_phase4a_real_codex_creation_allows_only_its_parent_worker(self):
        args = orch.arguments(["run", "--suite", orch.PHASE4A, "--real-codex",
                               "--auth-volume", orch.PHASE4A_AUTH_VOLUME,
                               "--project", orch.SOURCE_PROJECT, "--volume", "devflow-phase4a-s6-test"])
        backend = orch.DockerProject(args, self.backend.audit, executor=Mock())
        backend.codex_image = "sha256:" + "c" * 64
        backend.docker = Mock(side_effect=[CompletedProcess([], 0, self.cid.encode(), b""),
                                           CompletedProcess([], 0, self.cid.encode(), b"")])
        backend.isolation = Mock()
        backend.collect = Mock()
        backend.require_exclusive_source_volume = Mock()
        backend.exchange = Mock()
        worker = "d" * 64
        with self.assertRaises(orch.Stop) as caught:
            backend.dispatch(worker, {}, b"request", {})
        self.assertEqual(caught.exception.code, "codex_parent_worker_unverified")
        backend.docker.assert_not_called()

        backend.owned[worker] = "worker"
        backend.dispatch(worker, {}, b"request", {})
        self.assertEqual(backend.require_exclusive_source_volume.call_args_list, [call(worker)] * 3)
        backend.isolation.assert_called_once_with(self.cid, "codex")
        backend.exchange.assert_called_once_with(worker, {}, b"request", {}, self.cid)
        create, volume_check = backend.docker.call_args_list
        self.assertIn("type=volume,source=devflow-phase4a-s6-auth,target=/home/node/.codex,volume-nocopy",
                      create.args)
        self.assertIn(orch.PHASE4A_AUTH_OWNER, create.args)
        self.assertEqual(volume_check, call("ps", "-aq", "--no-trunc", "--filter",
                                            "volume=devflow-phase4a-s6-auth"))

    def test_phase4a_auth_volume_rejects_another_attachment(self):
        args = orch.arguments(["run", "--suite", orch.PHASE4A, "--real-codex",
                               "--auth-volume", orch.PHASE4A_AUTH_VOLUME,
                               "--project", orch.SOURCE_PROJECT, "--volume", "devflow-phase4a-s6-test"])
        backend = orch.DockerProject(args, self.backend.audit)
        backend.docker = Mock(return_value=CompletedProcess([], 0, (self.cid + "\n" + "d" * 64).encode(), b""))
        with self.assertRaises(orch.Stop) as caught:
            backend.require_exclusive_auth_volume(self.cid)
        self.assertEqual(caught.exception.code, "phase4a_auth_volume_in_use")


if __name__ == "__main__":
    unittest.main()
