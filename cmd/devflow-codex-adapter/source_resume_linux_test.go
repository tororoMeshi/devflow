package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tororoMeshi/devflow/internal/automationruntime"
	"github.com/tororoMeshi/devflow/internal/command"
	"github.com/tororoMeshi/devflow/internal/executionreport"
	"github.com/tororoMeshi/devflow/internal/state"
	"github.com/tororoMeshi/devflow/internal/workpackage"
)

type sourceTestFile struct {
	data []byte
	info os.FileInfo
}

func readSourceTestFile(t *testing.T, name string) sourceTestFile {
	t.Helper()
	data, err := os.ReadFile(name)
	sourceMust(t, err)
	info, err := os.Stat(name)
	sourceMust(t, err)
	return sourceTestFile{data, info}
}

func (before sourceTestFile) requireUnchanged(t *testing.T, name string) {
	t.Helper()
	after := readSourceTestFile(t, name)
	if !bytes.Equal(before.data, after.data) || !os.SameFile(before.info, after.info) ||
		before.info.Mode() != after.info.Mode() || !before.info.ModTime().Equal(after.info.ModTime()) ||
		before.info.Sys().(*syscall.Stat_t).Ctim != after.info.Sys().(*syscall.Stat_t).Ctim {
		t.Fatalf("%s was rewritten or replaced", name)
	}
}

func replaySourceReport(t *testing.T, w workpackage.WorkPackage) []byte {
	t.Helper()
	var output bytes.Buffer
	sourceMust(t, sourceApplyCommand(w, &output))
	report, err := executionreport.Decode(output.Bytes())
	sourceMust(t, err)
	sourceMust(t, executionreport.ValidateBinding(report, w))
	digest, err := executionreport.Digest(report)
	sourceMust(t, err)
	var stored receipt
	sourceMust(t, decodeBounded(readSourceTestFile(t, sourceJournalPath(w, "response.json")).data, &stored, receiptLimit))
	if report.Outcome != executionreport.OutcomeCompleted || digest != stored.ReportDigest {
		t.Fatal("replayed Report differs from the receipt")
	}
	return output.Bytes()
}

func requireNoSourceRedispatch(t *testing.T, w workpackage.WorkPackage, d dispatch, want error) {
	t.Helper()
	ipc := sourceIPC(t)
	if err := sourcePrepare(w, ipc); !errors.Is(err, want) {
		t.Fatalf("prepare after dispatch: got %v, want %v", err, want)
	}
	assertSourceMissing(t, filepath.Join(ipc, "request.json"))
	req := sourceRequest(w, sourceText{testSourcePath, digestBytes([]byte(testSourceBody)), len(testSourceBody), testSourceBody})
	req.Dispatch = d
	for _, op := range []string{"broker-claim", "broker-dispatch"} {
		if err := sourceBrokerCommand(op, req); !errors.Is(err, want) {
			t.Fatalf("%s after dispatch: got %v, want %v", op, err, want)
		}
	}
}

func requireSourceApplyStop(t *testing.T, w workpackage.WorkPackage, want error) error {
	t.Helper()
	target := readSourceTestFile(t, testSourcePath)
	var output bytes.Buffer
	err := sourceApplyCommand(w, &output)
	if !errors.Is(err, want) || output.Len() != 0 {
		t.Fatalf("apply: got %v and %d Report bytes, want %v and no Report", err, output.Len(), want)
	}
	target.requireUnchanged(t, testSourcePath)
	return err
}

func requireSourceCoreResult(t *testing.T, result command.CommandResult) {
	t.Helper()
	if result.ExitCode != 0 {
		t.Fatalf("Core command failed: %+v", result.Diagnostics)
	}
}

func recordSourceCoreReport(t *testing.T, w workpackage.WorkPackage, data []byte) string {
	t.Helper()
	input := filepath.Join(t.TempDir(), "report.json")
	sourceMust(t, os.WriteFile(input, data, 0600))
	requireSourceCoreResult(t, command.ExecutionReportRecord(command.Context{ProjectRoot: "."}, input))
	name, err := executionreport.ReportPath(".", w.FlowRunID, w.AttemptID)
	sourceMust(t, err)
	return name
}

func recordSourceCoreCheck(t *testing.T, w workpackage.WorkPackage, exitCode int) {
	t.Helper()
	input := filepath.Join(t.TempDir(), "check.json")
	record := map[string]any{
		"schema_version": 2, "flow_run_id": w.FlowRunID, "step_id": w.StepID,
		"attempt_id": w.AttemptID, "check_id": "source_content", "result": state.CheckResult{ExitCode: exitCode},
	}
	sourceMust(t, os.WriteFile(input, encodeJSON(record), 0600))
	requireSourceCoreResult(t, command.CheckRecord(command.Context{ProjectRoot: "."}, input))
}

// T07: kill the receiver with the receipt saved and both publications absent.
func TestSourceEditResumesAfterSavedResponse(t *testing.T) {
	_, w, result := sourceDispatched(t)
	before := readSourceTestFile(t, testSourcePath)
	stopSourceApply(t, result, "after-response")
	before.requireUnchanged(t, testSourcePath)
	assertSourceMissing(t, sourceProposal)
	assertSourceMissing(t, sourceJournalPath(w, sourceIntentName))
	receiptPath := sourceJournalPath(w, "response.json")
	saved := readSourceTestFile(t, receiptPath)
	dispatchPath := sourceJournalPath(w, "dispatch.json")
	dispatched := readSourceTestFile(t, dispatchPath)
	requireNoSourceRedispatch(t, w, result.Dispatch, errConflict)
	replaySourceReport(t, w)
	saved.requireUnchanged(t, receiptPath)
	dispatched.requireUnchanged(t, dispatchPath)
	requireSourceIntent(t, w, result)
	after := readSourceTestFile(t, testSourcePath)
	requireSourceBody(t, testSourcePath, testSourceReplacement)
	if os.SameFile(before.info, after.info) {
		t.Fatal("resume did not replace the target")
	}
	t.Logf("checkpoint=after-response receipt_sha=%s original_inode=%d final_inode=%d redispatch=0",
		digestBytes(saved.data), before.info.Sys().(*syscall.Stat_t).Ino, after.info.Sys().(*syscall.Stat_t).Ino)
}

// T09: an orphan with the intended content cannot stand in for the target.
func TestSourceEditRejectsThirdSHAWithOrphan(t *testing.T) {
	_, w, result := sourceDispatched(t)
	sourceMust(t, sourceBrokerCommand("broker-receive", result))
	stopSourceApply(t, w, "before-rename")
	staged, err := filepath.Glob("fixture/.phase4a-source-*.tmp")
	sourceMust(t, err)
	if len(staged) != 1 {
		t.Fatalf("expected one orphan, got %v", staged)
	}
	orphan := readSourceTestFile(t, staged[0])
	requireSourceBody(t, staged[0], testSourceReplacement)
	sourceMust(t, os.WriteFile(testSourcePath, []byte("mode=third!!\n"), 0600))
	requireSourceApplyStop(t, w, errConflict)
	orphan.requireUnchanged(t, staged[0])
	requireNoSourceRedispatch(t, w, result.Dispatch, errConflict)
}

// T10 and T14: preserve the saved Report and any interrupted publication link.
func TestSourceEditStopsForRestoredTargetOrUnsafeReport(t *testing.T) {
	for _, hardlink := range []bool{false, true} {
		name := "original SHA restored after Report"
		if hardlink {
			name = "Report nlink=2"
		}
		t.Run(name, func(t *testing.T) {
			_, w, result := sourceDispatched(t)
			sourceMust(t, sourceBrokerCommand("broker-receive", result))
			reportPath := recordSourceCoreReport(t, w, replaySourceReport(t, w))
			if hardlink {
				sourceMust(t, os.Link(reportPath, filepath.Join(filepath.Dir(reportPath), ".execution-report-fixture.tmp")))
			} else {
				sourceMust(t, os.WriteFile(testSourcePath, []byte(testSourceBody), 0600))
			}
			report := readSourceTestFile(t, reportPath)
			err := requireSourceApplyStop(t, w, errConflict)
			if hardlink {
				if !strings.Contains(err.Error(), "inspect the Report store manually") ||
					report.info.Sys().(*syscall.Stat_t).Nlink != 2 {
					t.Fatalf("interrupted Report publication was not identified: %v", err)
				}
				report.requireUnchanged(t, filepath.Join(filepath.Dir(reportPath), ".execution-report-fixture.tmp"))
			} else if !strings.Contains(err.Error(), "original SHA-256 despite downstream records") {
				t.Fatalf("restored target was not identified: %v", err)
			}
			report.requireUnchanged(t, reportPath)
			requireNoSourceRedispatch(t, w, result.Dispatch, errConflict)
		})
	}
}

// T11: even a lone Evidence or Check record prohibits replacement.
func TestSourceEditPrioritizesAnyDownstreamRecord(t *testing.T) {
	for _, record := range []string{"Evidence", "Check"} {
		for _, replaced := range []bool{false, true} {
			targetState := "original"
			if replaced {
				targetState = "applied"
			}
			t.Run(record+"/"+targetState, func(t *testing.T) {
				_, w, result := sourceDispatched(t)
				sourceMust(t, sourceBrokerCommand("broker-receive", result))
				if replaced {
					stopSourceApply(t, w, "after-rename")
				} else {
					stopSourceApply(t, w, "after-intent")
				}
				ctx := command.Context{ProjectRoot: "."}
				if record == "Evidence" {
					requireSourceCoreResult(t, command.RecordArtifact(ctx, w.StepID, w.AttemptID, sourceProposal))
				} else {
					recordSourceCoreCheck(t, w, 1)
				}
				statePath := filepath.Join(".devflow", "runs", w.FlowRunID, "state.json")
				savedState := readSourceTestFile(t, statePath)
				if replaced {
					target := readSourceTestFile(t, testSourcePath)
					replaySourceReport(t, w)
					target.requireUnchanged(t, testSourcePath)
				} else {
					requireSourceApplyStop(t, w, errConflict)
				}
				savedState.requireUnchanged(t, statePath)
				requireNoSourceRedispatch(t, w, result.Dispatch, errConflict)
			})
		}
	}
}

func TestSourceEditRejectsDownstreamMismatch(t *testing.T) {
	for _, name := range []string{
		"target digest", "target size", "proposal digest", "proposal size", "Report content", "Report Attempt",
		"Report Run", "Report Step", "Report WorkPackage", "Check ID", "approval digest", "missing intent", "missing proposal", "missing response",
	} {
		t.Run(name, func(t *testing.T) {
			st, w, result := sourceDispatched(t)
			sourceMust(t, sourceBrokerCommand("broker-receive", result))
			reportPath := recordSourceCoreReport(t, w, replaySourceReport(t, w))
			switch name {
			case "target digest", "target size", "proposal digest", "proposal size":
				artifactPath := testSourcePath
				if strings.HasPrefix(name, "proposal") {
					artifactPath = sourceProposal
				}
				value := state.ArtifactEvidence{Digest: digestBytes([]byte(testSourceReplacement)), Size: int64(len(testSourceReplacement))}
				if strings.HasSuffix(name, "size") {
					value.Size++
				} else {
					value.Digest = digestBytes([]byte("bad evidence"))
				}
				st.Attempts[0].ArtifactEvidence[artifactPath] = value
				writeTestState(t, st)
			case "Report content", "Report Attempt", "Report Run", "Report Step", "Report WorkPackage":
				report, err := executionreport.Decode(readSourceTestFile(t, reportPath).data)
				sourceMust(t, err)
				switch name {
				case "Report content":
					report.Summary = "Different summary"
				case "Report Attempt":
					report.AttemptID = "attempt_00000000000000000002"
				case "Report Run":
					report.FlowRunID = "run_" + strings.Repeat("b", 32)
				case "Report Step":
					report.StepID = "other"
				case "Report WorkPackage":
					report.WorkPackageDigest = digestBytes([]byte("wrong WorkPackage"))
				}
				data, err := executionreport.CanonicalBytes(report)
				sourceMust(t, err)
				sourceMust(t, os.WriteFile(reportPath, append(data, '\n'), 0600))
			case "Check ID":
				st.Attempts[0].CheckResults["other"] = state.CheckResult{}
				writeTestState(t, st)
			case "approval digest":
				ctx := command.Context{ProjectRoot: "."}
				for _, name := range []string{sourceProposal, testSourcePath} {
					requireSourceCoreResult(t, command.RecordArtifact(ctx, w.StepID, w.AttemptID, name))
				}
				recordSourceCoreCheck(t, w, 0)
				requireSourceCoreResult(t, command.Approve(ctx, w.StepID, w.AttemptID, "fixture approval"))
				loaded, err := loadRunState(w.FlowRunID)
				sourceMust(t, err)
				loaded.Attempts[0].Approval.EvidenceSetDigest = digestBytes([]byte("different evidence set"))
				writeTestState(t, loaded)
			case "missing intent":
				sourceMust(t, os.Remove(sourceJournalPath(w, sourceIntentName)))
			case "missing proposal":
				sourceMust(t, os.Remove(sourceProposal))
			case "missing response":
				sourceMust(t, os.Remove(sourceJournalPath(w, "response.json")))
			}
			report := readSourceTestFile(t, reportPath)
			requireSourceApplyStop(t, w, errConflict)
			report.requireUnchanged(t, reportPath)
			requireNoSourceRedispatch(t, w, result.Dispatch, errConflict)
		})
	}
}

// T15: a missing receipt after claim is uncertain. Malformed or inconsistent
// records are conflicts, including a missing receipt after intent.
func TestSourceEditClassifiesResumeJournal(t *testing.T) {
	for _, name := range []string{"missing dispatch", "missing response and proposal after intent",
		"foreign receipt", "wrong WorkPackage", "wrong mode", "loose dispatch permissions", "tampered intent"} {
		t.Run(name, func(t *testing.T) {
			_, w, result := sourceDispatched(t)
			switch name {
			case "missing dispatch":
				sourceMust(t, os.Remove(sourceJournalPath(w, "dispatch.json")))
			case "foreign receipt":
				sourceMust(t, sourceBrokerCommand("broker-receive", result))
				name := sourceJournalPath(w, "response.json")
				var value receipt
				sourceMust(t, decodeBounded(readSourceTestFile(t, name).data, &value, receiptLimit))
				value.Dispatch.Binding.AttemptID = "attempt_00000000000000000002"
				sourceMust(t, os.WriteFile(name, encodeJSON(value), 0600))
			case "wrong WorkPackage", "wrong mode":
				file := sourceJournalPath(w, sourceInputName)
				var snapshot sourceInput
				sourceMust(t, decode(readSourceTestFile(t, file).data, &snapshot))
				if name == "wrong mode" {
					snapshot.Mode = "resume"
				} else {
					snapshot.Binding.WorkPackageDigest = digestBytes([]byte("wrong WorkPackage"))
				}
				sourceMust(t, os.WriteFile(file, encodeJSON(snapshot), 0600))
			case "loose dispatch permissions":
				sourceMust(t, os.Chmod(sourceJournalPath(w, "dispatch.json"), 0644))
			case "tampered intent", "missing response and proposal after intent":
				sourceMust(t, sourceBrokerCommand("broker-receive", result))
				stopSourceApply(t, w, "after-intent")
				if name == "tampered intent" {
					file := sourceJournalPath(w, sourceIntentName)
					var intent sourceIntent
					sourceMust(t, decode(readSourceTestFile(t, file).data, &intent))
					intent.NewSHA256 = intent.OriginalSHA256
					sourceMust(t, os.WriteFile(file, encodeJSON(intent), 0600))
				} else {
					sourceMust(t, os.Remove(sourceJournalPath(w, "response.json")))
					sourceMust(t, os.Remove(sourceProposal))
				}
			}
			requireSourceApplyStop(t, w, errConflict)
			requireNoSourceRedispatch(t, w, result.Dispatch, errConflict)
			t.Log("attempt_resume_conflict; redispatch=0")
		})
	}
}

func TestSourceEditNeverRedispatchesAfterUncertainClaim(t *testing.T) {
	for _, checkpoint := range []string{"after-claim", "after-dispatch"} {
		t.Run(checkpoint, func(t *testing.T) {
			_, w := sourceFixture(t, testSourceBody, "Enable fixture.")
			ipc := sourceIPC(t)
			sourceMust(t, sourcePrepare(w, ipc))
			req := sourceReadRequest(t, ipc)
			if checkpoint == "after-dispatch" {
				sourceMust(t, sourceBrokerCommand("broker-claim", req))
			}
			stopSourceApply(t, req, checkpoint)
			dispatchPath := sourceJournalPath(w, "dispatch.json")
			saved := readSourceTestFile(t, dispatchPath)
			assertSourceMissing(t, sourceJournalPath(w, "response.json"))
			assertSourceMissing(t, sourceJournalPath(w, sourceIntentName))
			requireSourceApplyStop(t, w, errUncertain)
			if checkpoint == "after-claim" {
				// The original broker holds the unconsumed permit. A restart
				// cannot prepare or reclaim a session for this Attempt.
				retry := sourceIPC(t)
				if err := sourcePrepare(w, retry); !errors.Is(err, errUncertain) {
					t.Fatalf("prepare after claim: %v", err)
				}
				assertSourceMissing(t, filepath.Join(retry, "request.json"))
				if err := sourceBrokerCommand("broker-claim", req); !errors.Is(err, errUncertain) {
					t.Fatalf("reclaim after stop: %v", err)
				}
			} else {
				requireNoSourceRedispatch(t, w, req.Dispatch, errUncertain)
			}
			saved.requireUnchanged(t, dispatchPath)
			t.Logf("checkpoint=%s codex_dispatch_uncertain; redispatch=0", checkpoint)
		})
	}
}

func TestSourceEditReplaysWithExistingRunner(t *testing.T) {
	bin := t.TempDir()
	build := exec.Command("go", "build", "-o", bin+string(os.PathSeparator), "./cmd/devflow", "./cmd/devflow-codex-adapter")
	build.Dir = "../.."
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build local Core and Adapter: %v\n%s", err, output)
	}
	_, w, result := sourceDispatched(t)
	sourceMust(t, sourceBrokerCommand("broker-receive", result))
	reportPath := recordSourceCoreReport(t, w, replaySourceReport(t, w))
	ctx := command.Context{ProjectRoot: "."}
	requireSourceCoreResult(t, command.RecordArtifact(ctx, w.StepID, w.AttemptID, sourceProposal))
	statePath := filepath.Join(".devflow", "runs", w.FlowRunID, "state.json")
	recorded, err := loadRunState(w.FlowRunID)
	sourceMust(t, err)
	partial, _, _ := recorded.CurrentAttempt()
	if len(partial.ArtifactEvidence) != 1 {
		t.Fatal("expected exactly one recorded Evidence")
	}
	target := readSourceTestFile(t, testSourcePath)
	report := readSourceTestFile(t, reportPath)
	checkPath := filepath.Join(bin, "mock-check")
	check := map[string]any{
		"schema_version": 2, "flow_run_id": w.FlowRunID, "step_id": w.StepID,
		"attempt_id": w.AttemptID, "check_id": "source_content", "result": state.CheckResult{},
	}
	sourceMust(t, os.WriteFile(checkPath, []byte("#!/bin/sh\ncat >/dev/null\nprintf '%s\\n' '"+string(encodeJSON(check))+"'\n"), 0700))
	cfg := automationruntime.Config{
		ProjectRoot: ".", Devflow: filepath.Join(bin, "devflow"), StepID: w.StepID, AttemptID: w.AttemptID,
		Executor:        filepath.Join(bin, "devflow-codex-adapter"),
		ExecutorArgs:    []string{sourceEditMode, "apply", testSourcePath, "source_content", w.FlowRunID, w.WorkPackageDigest},
		RecordArtifacts: true, CheckAdapter: checkPath, CompletionContext: true, AttemptResume: true,
		Timeout: 10 * time.Second, CheckTimeout: time.Second,
	}
	replayed := automationruntime.Run(t.Context(), cfg)
	if replayed.ExitCode != 0 || !replayed.Result.ReportIdempotent || replayed.ResultV3 == nil ||
		len(replayed.ResultV3.Checks) != 1 || replayed.ResultV3.Checks[0].Status != "recorded" {
		t.Fatalf("Runner missed same-Attempt replay: %+v, error=%+v", replayed, replayed.Result.Error)
	}
	recorded, err = loadRunState(w.FlowRunID)
	sourceMust(t, err)
	after, _, _ := recorded.CurrentAttempt()
	expected := state.ArtifactEvidence{Digest: digestBytes(target.data), Size: target.info.Size()}
	if len(after.ArtifactEvidence) != 2 || after.ArtifactEvidence[testSourcePath] != expected ||
		after.ArtifactEvidence[sourceProposal] != partial.ArtifactEvidence[sourceProposal] {
		t.Fatalf("Runner did not complete only the missing evidence: %+v", after.ArtifactEvidence)
	}
	sourceMust(t, os.Remove(checkPath))
	replayed = automationruntime.Run(t.Context(), cfg)
	if replayed.ExitCode != 0 || !replayed.Result.ReportIdempotent || replayed.ResultV3 == nil ||
		len(replayed.ResultV3.Checks) != 1 || replayed.ResultV3.Checks[0].Status != "already_recorded" {
		t.Fatalf("Runner did not skip recorded Check: %+v, error=%+v", replayed, replayed.Result.Error)
	}
	requireSourceCoreResult(t, command.Approve(ctx, w.StepID, w.AttemptID, "fixture approval"))
	approved := readSourceTestFile(t, statePath)
	replayed = automationruntime.Run(t.Context(), cfg)
	if !replayed.Result.ReportIdempotent || replayed.Result.Error == nil ||
		replayed.Result.Error.Code != "error_artifact_record_after_approval" {
		t.Fatalf("Runner missed the existing approved replay condition: %+v, error=%+v", replayed, replayed.Result.Error)
	}
	approval := command.CompletionContext(ctx, w.StepID, w.AttemptID)
	requireSourceCoreResult(t, approval)
	if approval.CompletionContext.Approval.Status != "approved" || approval.CompletionContext.Completion.Status != "ready" {
		t.Fatalf("Core does not allow approved replay: %+v", approval.CompletionContext)
	}
	approved.requireUnchanged(t, statePath)
	report.requireUnchanged(t, reportPath)
	target.requireUnchanged(t, testSourcePath)
	requireNoSourceRedispatch(t, w, result.Dispatch, errConflict)
	t.Logf("Report replay idempotent; Evidence 1→2; Check=already_recorded; approved completion=ready; redispatch=0")
}
