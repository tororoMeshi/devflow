package main

import (
	"bytes"
	"encoding/json"
	"github.com/tororoMeshi/devflow/internal/executionreport"
	"github.com/tororoMeshi/devflow/internal/task"
	"github.com/tororoMeshi/devflow/internal/workpackage"
	"os"
	"strings"
	"testing"
)

func fixture() workpackage.WorkPackage {
	return workpackage.WorkPackage{Step: workpackage.StepContract{Artifacts: []workpackage.ArtifactContract{{Path: "out/result.md", Required: true}}}}
}
func TestStrictJSON(t *testing.T) {
	for _, s := range []string{`{"artifacts":[],"artifacts":[]}`, `{"artifacts":[]} {}`, `{"unknown":0}`, `{"artifacts":[{"path":"x","path":"y","content":"z"}]}`, strings.Repeat(" ", limit+1)} {
		var a answer
		if decode([]byte(s), &a) == nil {
			t.Fatalf("accepted invalid JSON: %.100s", s)
		}
	}
}
func TestRejectBadPackageWithoutOutput(t *testing.T) {
	var out bytes.Buffer
	if run(strings.NewReader(`{"schema_version":2}`), &out) == nil || out.Len() != 0 {
		t.Fatal("invalid package emitted report")
	}
}
func TestArtifactPolicy(t *testing.T) {
	t.Chdir(t.TempDir())
	if e := os.Mkdir("out", 0755); e != nil {
		t.Fatal(e)
	}
	for _, p := range []string{"../x.md", "out/../x.md", "out/sub/x.md", "out/x.txt", ".devflow/x.md", "out/.hidden.md", "out/x\\y.md"} {
		w := fixture()
		w.Step.Artifacts[0].Path = p
		if validatePaths(w) == nil {
			t.Fatalf("accepted %s", p)
		}
	}
	for _, a := range []answer{{}, {Artifacts: []artifact{{"out/other.md", "x"}}}, {Artifacts: []artifact{{"out/result.md", "x"}, {"out/result.md", "y"}}}} {
		if _, e := writeArtifacts(fixture(), a); e == nil {
			t.Fatal("accepted incomplete/undeclared/duplicate artifact")
		}
	}
	if e := os.WriteFile("protected", []byte("keep"), 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.Symlink("../protected", "out/result.md"); e != nil {
		t.Fatal(e)
	}
	if _, e := writeArtifacts(fixture(), answer{[]artifact{{"out/result.md", "changed"}}}); e == nil {
		t.Fatal("overwrote symlink")
	}
	b, _ := os.ReadFile("protected")
	if string(b) != "keep" {
		t.Fatal("changed target")
	}
	os.Remove("out/result.md")
	refs, e := writeArtifacts(fixture(), answer{[]artifact{{"out/result.md", "# Valid\n"}}})
	if e != nil || len(refs) != 1 {
		t.Fatal(refs, e)
	}
	if _, e = writeArtifacts(fixture(), answer{[]artifact{{"out/result.md", "replacement"}}}); e == nil {
		t.Fatal("overwrote existing artifact")
	}
}
func TestRollback(t *testing.T) {
	t.Chdir(t.TempDir())
	os.Mkdir("out", 0755)
	os.WriteFile("out/existing.md", []byte("keep"), 0600)
	w := fixture()
	w.Step.Artifacts = append(w.Step.Artifacts, workpackage.ArtifactContract{Path: "out/existing.md", Required: true})
	_, e := writeArtifacts(w, answer{[]artifact{{"out/result.md", "new"}, {"out/existing.md", "replace"}}})
	if e == nil {
		t.Fatal("expected failure")
	}
	if _, e = os.Stat("out/result.md"); !os.IsNotExist(e) {
		t.Fatal("partial artifact left behind")
	}
}
func TestOutputDirectorySymlink(t *testing.T) {
	t.Chdir(t.TempDir())
	os.Mkdir("target", 0755)
	os.Symlink("target", "out")
	if _, e := writeArtifacts(fixture(), answer{[]artifact{{"out/result.md", "new"}}}); e == nil {
		t.Fatal("accepted output symlink")
	}
}
func validPackage() workpackage.WorkPackage {
	snap, _ := task.BuildSnapshot("Generate a report", task.TaskSource{})
	w := fixture()
	w.SchemaVersion = 3
	w.FlowRunID = "run_" + strings.Repeat("a", 32)
	w.StepID = "generate"
	w.AttemptID = "attempt_00000000000000000001"
	w.EntrySequence = 1
	w.WorkingRoot = "."
	w.FlowPurpose = "Verify executor contract"
	w.FlowSnapshotDigest = "sha256:" + strings.Repeat("b", 64)
	w.TaskContent = snap.Content
	w.TaskSnapshotDigest = snap.Digest
	w.Step.Title = "Generate"
	w.Step.Outcome = "Markdown exists"
	w.Step.Inputs = []workpackage.ArtifactContract{}
	w.Step.RequiredChecks = []string{}
	w.WorkPackageDigest, _ = workpackage.Digest(w)
	return w
}
func TestDigestMismatchRejected(t *testing.T) {
	w := validPackage()
	w.TaskContent = "tampered"
	b, _ := json.Marshal(w)
	var out bytes.Buffer
	if run(bytes.NewReader(b), &out) == nil || out.Len() != 0 {
		t.Fatal("tampered work package accepted")
	}
}
func TestFailureEmitsOneBoundReport(t *testing.T) {
	w := validPackage()
	w.Step.Artifacts[0].Path = "out/result.txt"
	w.WorkPackageDigest, _ = workpackage.Digest(w)
	if e := workpackage.Validate(w); e != nil {
		t.Fatal(e)
	}
	b, _ := json.Marshal(w)
	var out bytes.Buffer
	if e := run(bytes.NewReader(b), &out); e != nil {
		t.Fatal(e)
	}
	var r executionreport.Report
	if e := decode(out.Bytes(), &r); e != nil {
		t.Fatal(e)
	}
	if r.Outcome != executionreport.OutcomeFailed || r.WorkPackageDigest != w.WorkPackageDigest || len(r.ArtifactRefs) != 0 || len(r.UnresolvedIssues) != 1 {
		t.Fatal(r)
	}
}
func TestHardlinkNotOverwritten(t *testing.T) {
	t.Chdir(t.TempDir())
	os.Mkdir("out", 0755)
	os.WriteFile("protected", []byte("keep"), 0600)
	if e := os.Link("protected", "out/result.md"); e != nil {
		t.Fatal(e)
	}
	if _, e := writeArtifacts(fixture(), answer{[]artifact{{"out/result.md", "change"}}}); e == nil {
		t.Fatal("hardlink overwritten")
	}
	b, _ := os.ReadFile("protected")
	if string(b) != "keep" {
		t.Fatal("target changed")
	}
}
