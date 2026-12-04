package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tororoMeshi/devflow/internal/executionreport"
	"github.com/tororoMeshi/devflow/internal/flow"
	"github.com/tororoMeshi/devflow/internal/state"
	"github.com/tororoMeshi/devflow/internal/workpackage"
	"golang.org/x/sys/unix"
)

func prepareFixture(t *testing.T) (state.State, workpackage.WorkPackage, brokerRequest, brokerResult) {
	t.Helper()
	st, w := inputFixture(t)
	req, err := describeRequest(w, st)
	if err != nil {
		t.Fatal(err)
	}
	if reuse, err := register(w, st, &req); err != nil || reuse {
		t.Fatalf("initial preparation: reuse=%v err=%v", reuse, err)
	}
	result := brokerResult{req.Dispatch, answer{[]artifact{{"out/design.md", "# Design\nUses REQ-7.\n"}}}}
	return st, w, req, result
}

func completeResponse(t *testing.T, req brokerRequest, result brokerResult) {
	t.Helper()
	if err := claim(req); err != nil {
		t.Fatal(err)
	}
	if err := receive(result); err != nil {
		t.Fatal(err)
	}
}

func replay(t *testing.T, w workpackage.WorkPackage, pin ...string) (executionreport.Report, error) {
	t.Helper()
	var out bytes.Buffer
	err := runResumable(bytes.NewReader(encodeJSON(w)), &out, t.TempDir(), pin)
	if err != nil {
		if out.Len() != 0 {
			t.Fatal("resume failure emitted a report")
		}
		return executionreport.Report{}, err
	}
	return executionreport.Decode(out.Bytes())
}

func writeResumeTestFile(t *testing.T, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(name, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestResumeReceiptAndCoreReport(t *testing.T) {
	st, w, req, result := prepareFixture(t)
	completeResponse(t, req, result)
	if err := receive(result); err != nil {
		t.Fatalf("duplicate receipt: %v", err)
	}
	first, err := replay(t, w, w.FlowRunID, w.WorkPackageDigest)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat("out/design.md")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := executionreport.Record(".", first); err != nil {
		t.Fatal(err)
	}
	content := []byte(result.Payload.Artifacts[0].Content)
	st.Attempts[1].ArtifactEvidence["out/design.md"] = state.ArtifactEvidence{Digest: digestBytes(content), Size: int64(len(content))}
	writeTestState(t, st)
	again, err := replay(t, w)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := executionreport.Record(".", again)
	if err != nil || !rec.Idempotent {
		t.Fatalf("duplicate report: %+v %v", rec, err)
	}
	after, err := os.Stat("out/design.md")
	if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("verified artifact was rewritten", err)
	}
	result.Payload.Artifacts[0].Content = "different answer"
	if err := receive(result); !errors.Is(err, errConflict) {
		t.Fatalf("different response: %v", err)
	}
}

func TestResumeBeforeDispatchAndStaleIPC(t *testing.T) {
	st, w, previous, _ := prepareFixture(t)
	next, err := describeRequest(w, st)
	if err != nil {
		t.Fatal(err)
	}
	if reuse, err := register(w, st, &next); err != nil || reuse || next.Dispatch.Session == previous.Dispatch.Session {
		t.Fatalf("second preparation: reuse=%v err=%v", reuse, err)
	}
	if err := claim(previous); !errors.Is(err, errConflict) {
		t.Fatalf("stale broker allowed: %v", err)
	}
	if err := claim(next); err != nil {
		t.Fatal(err)
	}
	if err := claim(next); !errors.Is(err, errUncertain) {
		t.Fatalf("duplicate dispatch not blocked: %v", err)
	}
	if _, err := replay(t, w); !errors.Is(err, errUncertain) {
		t.Fatalf("uncertain dispatch not blocked: %v", err)
	}
	ipc := t.TempDir()
	writeResumeTestFile(t, filepath.Join(ipc, "response.json"), []byte("{}"))
	if err := runResumable(bytes.NewReader(encodeJSON(w)), &bytes.Buffer{}, ipc, nil); !errors.Is(err, errConflict) {
		t.Fatalf("stale response accepted: %v", err)
	}
}

func TestResumeRejectsConflictingState(t *testing.T) {
	for _, change := range []string{
		"output edit", "output deleted after report", "symlink", "hardlink", "report", "evidence",
		"input edit", "input and evidence edit", "new producer", "receipt",
		"package digest", "attempt id", "pinned run", "pinned digest",
	} {
		t.Run(change, func(t *testing.T) {
			st, w, req, result := prepareFixture(t)
			completeResponse(t, req, result)
			report, err := replay(t, w)
			if err != nil {
				t.Fatal(err)
			}
			reportPath, err := executionreport.ReportPath(".", w.FlowRunID, w.AttemptID)
			if err != nil {
				t.Fatal(err)
			}
			var pin []string
			switch change {
			case "output edit":
				writeResumeTestFile(t, "out/design.md", []byte("modified"))
			case "output deleted after report":
				if _, err := executionreport.Record(".", report); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove("out/design.md"); err != nil {
					t.Fatal(err)
				}
			case "symlink", "hardlink":
				if err := os.Rename("out/design.md", "out/prior.md"); err != nil {
					t.Fatal(err)
				}
				link := os.Symlink
				from := "prior.md"
				if change == "hardlink" {
					link, from = os.Link, "out/prior.md"
				}
				if err := link(from, "out/design.md"); err != nil {
					t.Fatal(err)
				}
			case "report":
				report.Summary = "different valid report"
				if _, err := executionreport.Record(".", report); err != nil {
					t.Fatal(err)
				}
			case "evidence":
				if _, err := executionreport.Record(".", report); err != nil {
					t.Fatal(err)
				}
				st.Attempts[1].ArtifactEvidence["out/design.md"] = state.ArtifactEvidence{Digest: digestBytes([]byte("different")), Size: 9}
				writeTestState(t, st)
			case "input edit", "input and evidence edit":
				updated := []byte("different producer data")
				writeResumeTestFile(t, "out/requirements.md", updated)
				if change == "input and evidence edit" {
					st.Attempts[0].ArtifactEvidence["out/requirements.md"] = state.ArtifactEvidence{Digest: digestBytes(updated), Size: int64(len(updated))}
					writeTestState(t, st)
				}
			case "new producer":
				newer, err := state.NewStepAttempt("requirements", 2)
				if err != nil {
					t.Fatal(err)
				}
				newer.Status, newer.ExitReason = state.StepAttemptClosed, state.StepAttemptExitBack
				newer.Reason = "redo"
				current, err := state.NewStepAttempt("design", 3)
				if err != nil {
					t.Fatal(err)
				}
				st.Attempts = []state.StepAttempt{st.Attempts[0], newer, current}
				st.CurrentAttemptID = current.ID
				writeTestState(t, st)
				w, err = workpackage.Generate(st, "design", current.ID)
				if err != nil {
					t.Fatal(err)
				}
			case "receipt":
				d := filepath.Dir(reportPath)
				name := filepath.Join(d, "..", "codex-resume", w.AttemptID, "response.json")
				raw, err := os.ReadFile(name)
				if err != nil {
					t.Fatal(err)
				}
				var saved receipt
				if err := json.Unmarshal(raw, &saved); err != nil {
					t.Fatal(err)
				}
				saved.Payload.Artifacts[0].Content = "tampered"
				writeResumeTestFile(t, name, encodeJSON(saved))
			case "package digest":
				w.WorkPackageDigest = digestBytes([]byte("different"))
			case "attempt id":
				w.AttemptID = "attempt_00000000000000000009"
				w.EntrySequence = 9
				w.WorkPackageDigest, _ = workpackage.Digest(w)
			case "pinned run":
				pin = []string{"run_" + strings.Repeat("b", 32), w.WorkPackageDigest}
			case "pinned digest":
				pin = []string{w.FlowRunID, digestBytes([]byte("different"))}
			}
			if _, err := replay(t, w, pin...); !errors.Is(err, errConflict) {
				t.Fatalf("resume failed to detect %s: %v", change, err)
			}
			if change == "output deleted after report" {
				if _, err := os.Lstat("out/design.md"); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("a deleted recorded output was recreated")
				}
			}
		})
	}
}

func TestPublishNeverReplacesExistingEntry(t *testing.T) {
	t.Chdir(t.TempDir())
	dir, err := projectDir(".")
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(dir)
	if err := publishAt(dir, "file", []byte("first"), 0600, false); err != nil {
		t.Fatal(err)
	}
	if err := publishAt(dir, "file", []byte("second"), 0600, false); !errors.Is(err, os.ErrExist) {
		t.Fatalf("expected exclusive publication, got %v", err)
	}
	data, err := readAt(dir, "file", 16)
	if err != nil || string(data) != "first" {
		t.Fatalf("file replaced: %s %v", data, err)
	}
}

func TestResumePartialFilePublication(t *testing.T) {
	st, w := inputFixture(t)
	f := st.FlowSnapshot.Flow
	f.Steps[1].Artifacts = append(f.Steps[1].Artifacts, flow.Artifact{Path: "out/notes.md", Required: true})
	var err error
	st.FlowSnapshot, err = flow.BuildSnapshot(f, st.FlowSnapshot.Source)
	if err != nil {
		t.Fatal(err)
	}
	writeTestState(t, st)
	w, err = workpackage.Generate(st, w.StepID, w.AttemptID)
	if err != nil {
		t.Fatal(err)
	}
	first := artifact{"out/design.md", "# Design\nUses REQ-7.\n"}
	second := artifact{"out/notes.md", "# Notes\n"}
	writeResumeTestFile(t, first.Path, []byte(first.Content))
	if _, err := replay(t, w); !errors.Is(err, errConflict) {
		t.Fatalf("accepted an unproven output: %v", err)
	}
	if err := os.Remove(first.Path); err != nil {
		t.Fatal(err)
	}
	req, err := describeRequest(w, st)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := register(w, st, &req); err != nil {
		t.Fatal(err)
	}
	completeResponse(t, req, brokerResult{req.Dispatch, answer{[]artifact{first, second}}})
	writeResumeTestFile(t, first.Path, []byte(first.Content))
	original, err := os.Stat(first.Path)
	if err != nil {
		t.Fatal(err)
	}
	report, err := replay(t, w)
	if err != nil || len(report.ArtifactRefs) != 2 {
		t.Fatalf("partial publication did not recover: %+v %v", report, err)
	}
	after, err := os.Stat(first.Path)
	if err != nil || !os.SameFile(original, after) {
		t.Fatal("first published output was rewritten", err)
	}
	if body, err := secureRead(second.Path, inputLimit); err != nil || string(body) != second.Content {
		t.Fatalf("missing remaining output: %v", err)
	}
}
