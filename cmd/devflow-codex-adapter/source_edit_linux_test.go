package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tororoMeshi/devflow/internal/flow"
	"github.com/tororoMeshi/devflow/internal/state"
	"github.com/tororoMeshi/devflow/internal/task"
	"github.com/tororoMeshi/devflow/internal/workpackage"
	"golang.org/x/sys/unix"
)

const (
	testSourcePath = "fixture/target.txt"
	testSourceBody = "mode=disabled\n"
)

func sourceFixture(t *testing.T, body, taskContent string) (state.State, workpackage.WorkPackage) {
	t.Helper()
	t.Chdir(t.TempDir())
	sourceMust(t, os.Mkdir("out", 0755))
	sourceMust(t, os.Mkdir("fixture", 0700))
	sourceMust(t, os.WriteFile(testSourcePath, []byte(body), 0600))
	f, err := flow.BuildSnapshot(flow.Flow{
		ID: "source-edit-lab", Title: "Source edit", Purpose: "Verify one bounded source edit.",
		Steps: []flow.Step{{
			ID: "edit", Title: "Edit one file", Outcome: "The fixed check passes.",
			Inputs:         []flow.Artifact{{Path: testSourcePath, Required: true}},
			Artifacts:      []flow.Artifact{{Path: sourceProposal, Required: true}, {Path: testSourcePath, Required: true}},
			RequiredChecks: []string{"source_content"},
			Approval:       &flow.Approval{Required: true},
		}},
	}, flow.FlowSource{})
	sourceMust(t, err)
	ts, err := task.BuildSnapshot(taskContent, task.TaskSource{})
	sourceMust(t, err)
	a, err := state.NewStepAttempt("edit", 1)
	sourceMust(t, err)
	st := state.State{
		SchemaVersion: 9, FlowSnapshot: f, TaskSnapshot: ts, Status: state.StatusRunning,
		CurrentStepID: "edit", FlowRunID: "run_" + strings.Repeat("a", 32), Attempts: []state.StepAttempt{a},
		CurrentAttemptID: a.ID, CompletedSteps: []string{}, SkippedSteps: map[string]state.SkippedStep{}, BackHistory: []state.BackHistory{},
	}
	sourceMust(t, (state.Store{Root: ".devflow"}).CreateRun(st))
	w, err := workpackage.Generate(st, "edit", a.ID)
	sourceMust(t, err)
	return st, w
}

func sourceMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func sourcePrepare(w workpackage.WorkPackage, ipc string) error {
	args := []string{"prepare", testSourcePath, "source_content", w.FlowRunID, w.WorkPackageDigest}
	return runSourceCommand(args, bytes.NewReader(encodeJSON(w)), io.Discard, ipc)
}

func sourceIPC(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "ipc")
	sourceMust(t, os.Mkdir(dir, 0700))
	return dir
}

func sourceReadRequest(t *testing.T, ipc string) brokerRequest {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(ipc, "request.json"))
	sourceMust(t, err)
	var req brokerRequest
	sourceMust(t, decode(raw, &req))
	return req
}

func sourceJournalPath(w workpackage.WorkPackage, name string) string {
	return filepath.Join(".devflow", "runs", w.FlowRunID, "codex-resume", w.AttemptID, name)
}

func sourceBrokerCommand(op string, data any) error {
	return runResumeCommand([]string{sourceEditMode, op, testSourcePath, "source_content"}, bytes.NewReader(encodeJSON(data)), io.Discard)
}

func assertSourceMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s to be absent, got %v", path, err)
	}
}

func TestSourceEditSnapshotAndResume(t *testing.T) {
	_, w := sourceFixture(t, testSourceBody, "Enable the fixture.")
	ipc := sourceIPC(t)
	sourceMust(t, sourcePrepare(w, ipc))
	first := sourceReadRequest(t, ipc)
	file := sourceJournalPath(w, sourceInputName)
	before, err := os.Stat(file)
	sourceMust(t, err)
	raw, err := os.ReadFile(file)
	sourceMust(t, err)
	var snapshot sourceInput
	sourceMust(t, decode(raw, &snapshot))
	const fixtureSHA = "sha256:e72ecc5df027b9aea134754baa7d73e0cddc4bad0875b65ac7d686fdf5fffb14"
	if snapshot.Mode != sourceEditMode || snapshot.Binding != first.Dispatch.Binding ||
		snapshot.Binding.AttemptID != w.AttemptID || snapshot.Binding.WorkPackageDigest != w.WorkPackageDigest ||
		snapshot.Binding.PromptDigest != digestBytes([]byte(first.Prompt)) || before.Mode().Perm() != 0600 ||
		snapshot.Source != (sourceText{testSourcePath, fixtureSHA, len(testSourceBody), testSourceBody}) ||
		!strings.Contains(first.Prompt, string(encodeJSON(snapshot.Source))) {
		t.Fatalf("snapshot or prompt binding mismatch: %+v", snapshot)
	}
	var owner unix.Stat_t
	sourceMust(t, unix.Stat(file, &owner))
	if owner.Uid != uint32(os.Geteuid()) || owner.Gid != uint32(os.Getegid()) {
		t.Fatalf("unexpected snapshot owner %d:%d", owner.Uid, owner.Gid)
	}
	// Reproduce a crash immediately after the snapshot became durable.
	sourceMust(t, os.Remove(sourceJournalPath(w, "session.json")))
	sourceMust(t, os.Remove(sourceJournalPath(w, "prepared.json")))
	retry := sourceIPC(t)
	sourceMust(t, sourcePrepare(w, retry))
	next := sourceReadRequest(t, retry)
	after, err := os.Stat(file)
	sourceMust(t, err)
	saved, err := os.ReadFile(file)
	sourceMust(t, err)
	if !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) || !bytes.Equal(raw, saved) ||
		first.Prompt != next.Prompt || first.Dispatch.Binding != next.Dispatch.Binding || first.Dispatch.Session == next.Dispatch.Session {
		t.Fatal("resume rewrote the snapshot or failed to restore the same prompt with a fresh session")
	}
	if err := sourceBrokerCommand("broker-claim", first); !errors.Is(err, errConflict) {
		t.Fatalf("stale session accepted: %v", err)
	}
	assertSourceMissing(t, sourceJournalPath(w, "dispatch.json"))
	assertSourceMissing(t, sourceProposal)
	original, err := os.ReadFile(testSourcePath)
	sourceMust(t, err)
	if string(original) != testSourceBody {
		t.Fatal("source target changed")
	}
	t.Logf("attempt=%s bytes=%d original=%s prompt=%s snapshot_json_bytes=%d owner=%d:%d snapshot_inode_unchanged=true same_prompt=true",
		w.AttemptID, snapshot.Source.Size, snapshot.Source.Digest, snapshot.Binding.PromptDigest, len(raw), owner.Uid, owner.Gid)
}

func TestSourceEditContract(t *testing.T) {
	_, w := sourceFixture(t, testSourceBody, "Enable the fixture.")
	c := sourceConfig{testSourcePath, "source_content"}
	sourceMust(t, c.validate(w))
	mutations := map[string]func(*workpackage.WorkPackage){
		"optional input":     func(w *workpackage.WorkPackage) { w.Step.Inputs[0].Required = false },
		"extra input":        func(w *workpackage.WorkPackage) { w.Step.Inputs = append(w.Step.Inputs, w.Step.Inputs[0]) },
		"duplicate artifact": func(w *workpackage.WorkPackage) { w.Step.Artifacts[1] = w.Step.Artifacts[0] },
		"optional artifact":  func(w *workpackage.WorkPackage) { w.Step.Artifacts[1].Required = false },
		"extra check":        func(w *workpackage.WorkPackage) { w.Step.RequiredChecks = append(w.Step.RequiredChecks, "other") },
		"approval off":       func(w *workpackage.WorkPackage) { w.Step.ApprovalRequired = false },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			var changed workpackage.WorkPackage
			sourceMust(t, decode(encodeJSON(w), &changed))
			mutate(&changed)
			if err := c.validate(changed); err == nil {
				t.Fatal("accepted altered contract")
			}
		})
	}
	for _, target := range []string{"fixture/other.txt", "fixture/../target.txt", "/fixture/target.txt", ".devflow/target.txt",
		".git/target.txt", "out/target.txt", "fixture\\target.txt", "fixture//target.txt", "fixture/./target.txt"} {
		t.Run(target, func(t *testing.T) {
			ipc := sourceIPC(t)
			err := runSourceCommand([]string{"prepare", target, c.check, w.FlowRunID, w.WorkPackageDigest}, bytes.NewReader(encodeJSON(w)), io.Discard, ipc)
			if !errors.Is(err, errConflict) {
				t.Fatalf("invalid target accepted: %v", err)
			}
			assertSourceMissing(t, filepath.Join(ipc, "request.json"))
		})
	}
	for _, args := range [][]string{
		{"prepare", c.target, "wrong_check", w.FlowRunID, w.WorkPackageDigest},
		{"prepare", c.target, c.check, "wrong_run", w.WorkPackageDigest},
		{"prepare", c.target, c.check, w.FlowRunID, "wrong_digest"},
		{"prepare", c.target, c.check},
	} {
		ipc := sourceIPC(t)
		if err := runSourceCommand(args, bytes.NewReader(encodeJSON(w)), io.Discard, ipc); !errors.Is(err, errConflict) {
			t.Fatalf("untrusted config accepted: %v", err)
		}
		assertSourceMissing(t, filepath.Join(ipc, "request.json"))
	}
	if err := runResumable(bytes.NewReader(encodeJSON(w)), &bytes.Buffer{}, t.TempDir(), nil); !errors.Is(err, errConflict) {
		t.Fatalf("ordinary mode accepted source-edit contract: %v", err)
	}
	ipc := sourceIPC(t)
	sourceMust(t, os.Chmod(ipc, 0755))
	if err := sourcePrepare(w, ipc); !errors.Is(err, errConflict) {
		t.Fatalf("source-edit accepted unexpected IPC permissions: %v", err)
	}
	assertSourceMissing(t, filepath.Join(ipc, "request.json"))
	assertSourceMissing(t, sourceJournalPath(w, sourceInputName))
}

func TestSourceEditRejectsUnsafeInput(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*testing.T)
	}{
		{"leaf symlink", func(t *testing.T) {
			sourceMust(t, os.Rename(testSourcePath, "fixture/original.txt"))
			sourceMust(t, os.Symlink("original.txt", testSourcePath))
		}},
		{"parent symlink", func(t *testing.T) {
			sourceMust(t, os.Rename("fixture", "original"))
			sourceMust(t, os.Symlink("original", "fixture"))
		}},
		{"hardlink", func(t *testing.T) { sourceMust(t, os.Link(testSourcePath, "fixture/other.txt")) }},
		{"FIFO", func(t *testing.T) {
			sourceMust(t, os.Remove(testSourcePath))
			sourceMust(t, unix.Mkfifo(testSourcePath, 0600))
		}},
		{"directory leaf", func(t *testing.T) {
			sourceMust(t, os.Remove(testSourcePath))
			sourceMust(t, os.Mkdir(testSourcePath, 0700))
		}},
		{"file mode", func(t *testing.T) { sourceMust(t, os.Chmod(testSourcePath, 0644)) }},
		{"parent mode", func(t *testing.T) { sourceMust(t, os.Chmod("fixture", 0755)) }},
		{"parent default ACL", func(t *testing.T) {
			// Linux POSIX ACL v2 with owner rwx, group and other without permissions.
			acl := []byte{
				2, 0, 0, 0,
				1, 0, 7, 0, 255, 255, 255, 255,
				4, 0, 0, 0, 255, 255, 255, 255,
				32, 0, 0, 0, 255, 255, 255, 255,
			}
			err := unix.Setxattr("fixture", "system.posix_acl_default", acl, 0)
			if errors.Is(err, unix.ENOTSUP) {
				t.Skip("default POSIX ACL unsupported")
			}
			sourceMust(t, err)
		}},
		{"wrong group", func(t *testing.T) {
			groups, err := os.Getgroups()
			sourceMust(t, err)
			for _, gid := range groups {
				if gid != os.Getegid() && os.Chown(testSourcePath, -1, gid) == nil {
					return
				}
			}
			t.Skip("no alternate group for chown")
		}},
		{"empty", func(t *testing.T) { sourceMust(t, os.Truncate(testSourcePath, 0)) }},
		{"size limit", func(t *testing.T) { sourceMust(t, os.Truncate(testSourcePath, inputLimit+1)) }},
		{"invalid UTF-8", func(t *testing.T) { sourceMust(t, os.WriteFile(testSourcePath, []byte{0xff}, 0600)) }},
		{"NUL", func(t *testing.T) { sourceMust(t, os.WriteFile(testSourcePath, []byte("a\x00b"), 0600)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, w := sourceFixture(t, testSourceBody, "Enable the fixture.")
			tc.change(t)
			ipc := sourceIPC(t)
			if err := sourcePrepare(w, ipc); !errors.Is(err, errConflict) {
				t.Fatalf("unsafe file accepted: %v", err)
			}
			assertSourceMissing(t, sourceJournalPath(w, sourceInputName))
			assertSourceMissing(t, filepath.Join(ipc, "request.json"))
			assertSourceMissing(t, sourceProposal)
		})
	}
}

func TestSourceEditRechecksBeforeClaimAndDispatch(t *testing.T) {
	for _, phase := range []string{"broker-claim", "broker-dispatch"} {
		for _, change := range []string{"new content", "same bytes replaced", "same inode and bytes in new parent"} {
			t.Run(phase+"/"+change, func(t *testing.T) {
				_, w := sourceFixture(t, testSourceBody, "Enable the fixture.")
				ipc := sourceIPC(t)
				sourceMust(t, sourcePrepare(w, ipc))
				req := sourceReadRequest(t, ipc)
				if phase == "broker-dispatch" {
					sourceMust(t, sourceBrokerCommand("broker-claim", req))
				}
				switch change {
				case "new content":
					sourceMust(t, os.WriteFile(testSourcePath, []byte("mode=changed\n"), 0600))
				case "same bytes replaced":
					sourceMust(t, os.WriteFile("fixture/replacement", []byte(testSourceBody), 0600))
					sourceMust(t, os.Rename("fixture/replacement", testSourcePath))
				case "same inode and bytes in new parent":
					sourceMust(t, os.Rename("fixture", "old-fixture"))
					sourceMust(t, os.Mkdir("fixture", 0700))
					sourceMust(t, os.Rename("old-fixture/target.txt", testSourcePath))
				}
				if err := sourceBrokerCommand(phase, req); !errors.Is(err, errConflict) {
					t.Fatalf("changed source accepted: %v", err)
				}
				retry := sourceIPC(t)
				want := errConflict
				if phase == "broker-dispatch" {
					want = errUncertain
					raw, err := os.ReadFile(sourceJournalPath(w, "dispatch.json"))
					sourceMust(t, err)
					if !bytes.Equal(raw, encodeJSON(req.Dispatch)) {
						t.Fatal("refused dispatch became authorized")
					}
				} else {
					assertSourceMissing(t, sourceJournalPath(w, "dispatch.json"))
				}
				if err := sourcePrepare(w, retry); !errors.Is(err, want) {
					t.Fatalf("changed source reopened: %v, want %v", err, want)
				}
				assertSourceMissing(t, filepath.Join(retry, "request.json"))
			})
		}
	}
}

func TestSourceEditOnlyOneDispatchAuthorization(t *testing.T) {
	_, w := sourceFixture(t, testSourceBody, "Enable the fixture.")
	ipc := sourceIPC(t)
	sourceMust(t, sourcePrepare(w, ipc))
	req := sourceReadRequest(t, ipc)
	if err := sourceBrokerCommand("broker-dispatch", req); !errors.Is(err, errConflict) {
		t.Fatalf("dispatch without claim: %v", err)
	}
	sourceMust(t, sourceBrokerCommand("broker-claim", req))
	if err := sourceBrokerCommand("broker-claim", req); !errors.Is(err, errUncertain) {
		t.Fatalf("duplicate claim: %v", err)
	}
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- sourceBrokerCommand("broker-dispatch", req) }()
	}
	accepted := 0
	for range 2 {
		if err := <-results; err == nil {
			accepted++
		} else if !errors.Is(err, errUncertain) {
			t.Fatalf("dispatch replay result: %v", err)
		}
	}
	if accepted != 1 {
		t.Fatalf("dispatch authorized %d times", accepted)
	}
	result := brokerResult{Dispatch: req.Dispatch, Payload: answer{[]artifact{{sourceProposal, "mode=enabled\n"}}}}
	if err := runSourceCommand([]string{"broker-receive", testSourcePath, "wrong_check"}, bytes.NewReader(encodeJSON(result)), io.Discard, ""); !errors.Is(err, errConflict) {
		t.Fatalf("receive with wrong trusted config: %v", err)
	}
	sourceMust(t, os.WriteFile(testSourcePath, []byte("mode=changed\n"), 0600))
	if err := sourceBrokerCommand("broker-receive", result); !errors.Is(err, errConflict) {
		t.Fatalf("changed source accepted on receive: %v", err)
	}
	retry := sourceIPC(t)
	if err := sourcePrepare(w, retry); !errors.Is(err, errUncertain) {
		t.Fatalf("claimed Attempt reopened: %v", err)
	}
	assertSourceMissing(t, filepath.Join(retry, "request.json"))
	assertSourceMissing(t, sourceJournalPath(w, "response.json"))
	assertSourceMissing(t, sourceProposal)
	t.Logf("claim=1 dispatch_authorizations=%d redispatch=0", accepted)
}

func TestSourceEditConflictingJournalAndDownstream(t *testing.T) {
	for _, name := range []string{"missing source-input", "missing preparation", "missing session", "missing dispatch", "wrong mode",
		"loose snapshot permissions", "duplicate JSON key", "wrong WorkPackage", "foreign receipt", "partial Evidence", "proposal exists"} {
		t.Run(name, func(t *testing.T) {
			st, w := sourceFixture(t, testSourceBody, "Enable the fixture.")
			ipc := sourceIPC(t)
			sourceMust(t, sourcePrepare(w, ipc))
			req := sourceReadRequest(t, ipc)
			sourceMust(t, sourceBrokerCommand("broker-claim", req))
			snapshotPath := sourceJournalPath(w, sourceInputName)
			switch name {
			case "missing source-input":
				sourceMust(t, os.Remove(snapshotPath))
			case "missing preparation":
				sourceMust(t, os.Remove(sourceJournalPath(w, "prepared.json")))
			case "missing session":
				sourceMust(t, os.Remove(sourceJournalPath(w, "session.json")))
			case "missing dispatch":
				sourceMust(t, os.Remove(sourceJournalPath(w, "dispatch.json")))
			case "loose snapshot permissions":
				sourceMust(t, os.Chmod(snapshotPath, 0644))
			case "duplicate JSON key":
				raw, err := os.ReadFile(snapshotPath)
				sourceMust(t, err)
				raw = append([]byte(`{"mode":"source-edit",`), raw[1:]...)
				sourceMust(t, os.WriteFile(snapshotPath, raw, 0600))
			case "wrong mode", "wrong WorkPackage":
				raw, err := os.ReadFile(snapshotPath)
				sourceMust(t, err)
				var snapshot sourceInput
				sourceMust(t, decode(raw, &snapshot))
				if name == "wrong mode" {
					snapshot.Mode = "resume"
				} else {
					snapshot.Binding.WorkPackageDigest = digestBytes([]byte("other package"))
				}
				sourceMust(t, os.WriteFile(snapshotPath, encodeJSON(snapshot), 0600))
			case "foreign receipt":
				foreign := req.Dispatch
				foreign.Binding.AttemptID = "attempt_00000000000000000002"
				r := receipt{brokerResult: brokerResult{Dispatch: foreign}}
				sourceMust(t, os.WriteFile(sourceJournalPath(w, "response.json"), encodeJSON(r), 0600))
			case "partial Evidence":
				st.Attempts[0].ArtifactEvidence[testSourcePath] = state.ArtifactEvidence{
					Digest: digestBytes([]byte(testSourceBody)), Size: int64(len(testSourceBody)),
				}
				writeTestState(t, st)
			case "proposal exists":
				sourceMust(t, os.WriteFile(sourceProposal, []byte("mode=enabled\n"), 0600))
			}
			retry := sourceIPC(t)
			if err := sourcePrepare(w, retry); !errors.Is(err, errConflict) {
				t.Fatalf("invalid journal permitted replay: %v", err)
			}
			if err := sourceBrokerCommand("broker-dispatch", req); !errors.Is(err, errConflict) {
				t.Fatalf("invalid journal authorized dispatch: %v", err)
			}
			assertSourceMissing(t, filepath.Join(retry, "request.json"))
		})
	}
}

func TestSourceEditEscapedRequestLimits(t *testing.T) {
	for _, tc := range []struct {
		name, body, task string
		oversized        bool
	}{
		{"max input", strings.Repeat("a", inputLimit), "Enable the fixture.", false},
		{"escaped broker request", strings.Repeat("\x01", inputLimit), strings.Repeat("<", 21_000), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, w := sourceFixture(t, tc.body, tc.task)
			req := sourceRequest(w, sourceText{testSourcePath, digestBytes([]byte(tc.body)), len(tc.body), tc.body})
			req.Dispatch.Session = strings.Repeat("A", 26)
			escaped := len(encodeJSON(req))
			ipc := sourceIPC(t)
			err := sourcePrepare(w, ipc)
			if tc.oversized {
				if len(req.Prompt) >= limit || escaped <= limit || !errors.Is(err, errConflict) ||
					!strings.Contains(err.Error(), "oversized source-edit broker request") {
					t.Fatalf("escaped request size %d (unwrapped %d) accepted: %v", escaped, len(req.Prompt), err)
				}
				assertSourceMissing(t, filepath.Join(ipc, "request.json"))
				assertSourceMissing(t, sourceJournalPath(w, sourceInputName))
				assertSourceMissing(t, sourceJournalPath(w, "dispatch.json"))
			} else {
				sourceMust(t, err)
				if actual := len(encodeJSON(sourceReadRequest(t, ipc))); escaped != actual {
					t.Fatalf("measured size %d differs from published size %d", escaped, actual)
				}
			}
			t.Logf("body=%d bytes prompt=%d bytes escaped_broker_request=%d bytes limit=%d bytes", len(tc.body), len(req.Prompt), escaped, limit)
		})
	}
}
