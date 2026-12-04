package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tororoMeshi/devflow/internal/flow"
	"github.com/tororoMeshi/devflow/internal/state"
	"github.com/tororoMeshi/devflow/internal/task"
	"github.com/tororoMeshi/devflow/internal/workpackage"
)

func inputFixture(t *testing.T) (state.State, workpackage.WorkPackage) {
	t.Helper()
	t.Chdir(t.TempDir())
	os.Mkdir("out", 0755)
	content := []byte("# Requirements\n\nREQ-7: Preserve evidence.\n")
	os.WriteFile("out/requirements.md", content, 0600)
	fs, e := flow.BuildSnapshot(flow.Flow{ID: "two", Title: "Two", Purpose: "Test input transfer", Steps: []flow.Step{
		{ID: "requirements", Title: "Requirements", Outcome: "Requirements exist", Artifacts: []flow.Artifact{{Path: "out/requirements.md", Required: true}}},
		{ID: "design", Title: "Design", Outcome: "Design exists", Inputs: []flow.Artifact{{Path: "out/requirements.md", Required: true}}, Artifacts: []flow.Artifact{{Path: "out/design.md", Required: true}}},
	}}, flow.FlowSource{})
	if e != nil {
		t.Fatal(e)
	}
	ts, _ := task.BuildSnapshot("Design from requirements", task.TaskSource{})
	a, _ := state.NewStepAttempt("requirements", 1)
	a.Status = state.StepAttemptClosed
	a.ExitReason = state.StepAttemptExitDone
	a.ArtifactEvidence["out/requirements.md"] = state.ArtifactEvidence{Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(content)), Size: int64(len(content))}
	b, _ := state.NewStepAttempt("design", 2)
	st := state.State{SchemaVersion: 9, FlowSnapshot: fs, TaskSnapshot: ts, Status: state.StatusRunning, CurrentStepID: "design", CompletedSteps: []string{"requirements"}, SkippedSteps: map[string]state.SkippedStep{}, BackHistory: []state.BackHistory{}, FlowRunID: "run_" + strings.Repeat("a", 32), Attempts: []state.StepAttempt{a, b}, CurrentAttemptID: b.ID}
	store := state.Store{Root: ".devflow"}
	if e := store.CreateRun(st); e != nil {
		t.Fatal(e)
	}
	w, e := workpackage.Generate(st, "design", b.ID)
	if e != nil {
		t.Fatal(e)
	}
	return st, w
}
func writeTestState(t *testing.T, st state.State) {
	t.Helper()
	b, _ := json.Marshal(st)
	if e := os.WriteFile(".devflow/runs/"+st.FlowRunID+"/state.json", b, 0600); e != nil {
		t.Fatal(e)
	}
}
func TestInputEvidenceAndSnapshot(t *testing.T) {
	_, w := inputFixture(t)
	a, e := loadInputs(w)
	if e != nil || len(a) != 1 || !strings.Contains(a[0].Content, "REQ-7") || a[0].ProducerAttempt != "attempt_00000000000000000001" {
		t.Fatal(a, e)
	}
	os.WriteFile("out/requirements.md", []byte("tampered"), 0600)
	if _, e = loadInputs(w); e == nil {
		t.Fatal("tampering accepted")
	}
}
func TestInputRejections(t *testing.T) {
	for _, name := range []string{"missing", "symlink", "directory-link", "hardlink", "fifo", "oversize", "evidence-missing", "not-completed", "stale-attempt", "pointer", "state-link", "invalid-utf8", "nul"} {
		t.Run(name, func(t *testing.T) {
			st, w := inputFixture(t)
			switch name {
			case "missing":
				os.Remove("out/requirements.md")
			case "symlink":
				os.Rename("out/requirements.md", "secret")
				os.Symlink("../secret", "out/requirements.md")
			case "directory-link":
				os.Rename("out", "real")
				os.Symlink("real", "out")
			case "hardlink":
				os.Link("out/requirements.md", "linked")
			case "fifo":
				os.Remove("out/requirements.md")
				syscall.Mkfifo("out/requirements.md", 0600)
			case "oversize":
				os.WriteFile("out/requirements.md", []byte(strings.Repeat("x", inputLimit+1)), 0600)
			case "evidence-missing":
				delete(st.Attempts[0].ArtifactEvidence, "out/requirements.md")
				writeTestState(t, st)
			case "not-completed":
				st.CompletedSteps = []string{}
				writeTestState(t, st)
			case "stale-attempt":
				w.AttemptID = "attempt_00000000000000000003"
				w.WorkPackageDigest, _ = workpackage.Digest(w)
			case "pointer":
				os.WriteFile(".devflow/current.json", []byte(`{"schema_version":1,"flow_run_id":"run_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}`), 0600)
			case "state-link":
				p := ".devflow/runs/" + st.FlowRunID + "/state.json"
				os.Rename(p, p+".real")
				os.Symlink("state.json.real", p)
			case "invalid-utf8", "nul":
				data := []byte{0xff}
				if name == "nul" {
					data = []byte{'a', 0, 'b'}
				}
				os.WriteFile("out/requirements.md", data, 0600)
				st.Attempts[0].ArtifactEvidence["out/requirements.md"] = state.ArtifactEvidence{Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(data)), Size: int64(len(data))}
				writeTestState(t, st)
			}
			if _, e := loadInputs(w); e == nil {
				t.Fatal("unsafe input accepted")
			}
		})
	}
}
func TestInputPathPolicy(t *testing.T) {
	for _, p := range []string{"../x.md", "out/../x.md", "out//requirements.md", "out/sub/x.md", "/out/x.md", "out/x\\y.md", "out/.secret.md"} {
		t.Run(p, func(t *testing.T) {
			_, w := inputFixture(t)
			w.Step.Inputs[0].Path = p
			w.WorkPackageDigest, _ = workpackage.Digest(w)
			if _, e := loadInputs(w); e == nil {
				t.Fatal("path accepted")
			}
		})
	}
}
func TestSecureReadBounds(t *testing.T) {
	t.Chdir(t.TempDir())
	os.WriteFile("large", []byte(strings.Repeat("x", inputLimit+1)), 0600)
	if _, e := secureRead("large", inputLimit); e == nil {
		t.Fatal("oversize accepted")
	}
	for _, p := range []string{"../large", "./large", "/large", "x/../../large"} {
		if _, e := secureRead(p, inputLimit); e == nil {
			t.Fatal("traversal accepted")
		}
	}
}
func TestInputRetryRefusesOutput(t *testing.T) {
	_, w := inputFixture(t)
	os.WriteFile("out/design.md", []byte("keep"), 0600)
	if _, e := generate(w); e == nil || !strings.Contains(e.Error(), "output already") {
		t.Fatal(e)
	}
	b, _ := os.ReadFile("out/design.md")
	if string(b) != "keep" {
		t.Fatal("output changed")
	}
}

func TestBrokerInputSnapshotAndRetry(t *testing.T) {
	for _, mode := range []string{"success", "tamper-during-generation", "stale-request", "stale-response"} {
		t.Run(mode, func(t *testing.T) {
			_, w := inputFixture(t)
			ipc := t.TempDir()
			if mode == "stale-request" || mode == "stale-response" {
				leaf := "request.json"
				if mode == "stale-response" {
					leaf = "response.json"
				}
				os.WriteFile(filepath.Join(ipc, leaf), []byte(`{}`), 0600)
				if _, e := generateAt(w, ipc); e == nil {
					t.Fatal("accepted stale IPC")
				}
				return
			}
			done := make(chan error, 1)
			go func() {
				until := time.Now().Add(5 * time.Second)
				for time.Now().Before(until) {
					if _, e := os.Stat(filepath.Join(ipc, "request.json")); e == nil {
						if mode == "tamper-during-generation" {
							if e := os.WriteFile("out/requirements.md", []byte("modified"), 0600); e != nil {
								done <- e
								return
							}
						}
						b, _ := json.Marshal(response{OK: true, Payload: answer{Artifacts: []artifact{{Path: "out/design.md", Content: "# Design\nREQ-7"}}}})
						tmp := filepath.Join(ipc, "reply.tmp")
						if e := os.WriteFile(tmp, b, 0600); e != nil {
							done <- e
							return
						}
						done <- os.Rename(tmp, filepath.Join(ipc, "response.json"))
						return
					}
					time.Sleep(time.Millisecond)
				}
				done <- fmt.Errorf("request not created")
			}()
			refs, e := generateAt(w, ipc)
			if be := <-done; be != nil {
				t.Fatal(be)
			}
			if mode == "success" {
				if e != nil || len(refs) != 1 {
					t.Fatal(refs, e)
				}
			} else {
				if e == nil {
					t.Fatal("changed input accepted")
				}
				if _, e := os.Stat("out/design.md"); !os.IsNotExist(e) {
					t.Fatal("output created on failure")
				}
			}
		})
	}
}

func TestCanonicalArtifactPaths(t *testing.T) {
	for _, p := range []string{"out//x.md", "out/./x.md", "out/../out/x.md"} {
		if allowed(p) {
			t.Fatal("accepted noncanonical path", p)
		}
	}
}

func TestInputAggregateLimit(t *testing.T) {
	st, w := inputFixture(t)
	data := []byte(strings.Repeat("x", inputLimit))
	for i := 0; i < 5; i++ {
		p := fmt.Sprintf("out/input%d.md", i)
		os.WriteFile(p, data, 0600)
		st.FlowSnapshot.Flow.Steps[0].Artifacts = append(st.FlowSnapshot.Flow.Steps[0].Artifacts, flow.Artifact{Path: p, Required: true})
		st.FlowSnapshot.Flow.Steps[1].Inputs = append(st.FlowSnapshot.Flow.Steps[1].Inputs, flow.Artifact{Path: p, Required: true})
		st.Attempts[0].ArtifactEvidence[p] = state.ArtifactEvidence{Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(data)), Size: int64(len(data))}
	}
	st.FlowSnapshot, _ = flow.BuildSnapshot(st.FlowSnapshot.Flow, flow.FlowSource{})
	writeTestState(t, st)
	w, e := workpackage.Generate(st, "design", w.AttemptID)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = loadInputs(w); e == nil || !strings.Contains(e.Error(), "size limit") {
		t.Fatal("aggregate limit not enforced", e)
	}
}

func TestInputRejectsLatestInvalidatedProducer(t *testing.T) {
	st, w := inputFixture(t)
	// A formerly done attempt was invalidated by back; even intact bytes cannot
	// revive it as the dependency of a new design attempt.
	st.Attempts[0].ExitReason = state.StepAttemptExitBack
	writeTestState(t, st)
	if _, e := loadInputs(w); e == nil {
		t.Fatal("invalidated producer accepted")
	}
}
