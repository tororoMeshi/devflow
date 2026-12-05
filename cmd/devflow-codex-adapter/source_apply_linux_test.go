package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/tororoMeshi/devflow/internal/executionreport"
	"github.com/tororoMeshi/devflow/internal/state"
	"github.com/tororoMeshi/devflow/internal/workpackage"
	"golang.org/x/sys/unix"
)

const testSourceReplacement = "mode=enabled\n"

func sourceDispatched(t *testing.T) (state.State, workpackage.WorkPackage, brokerResult) {
	t.Helper()
	st, w := sourceFixture(t, testSourceBody, "Enable fixture.")
	ipc := sourceIPC(t)
	sourceMust(t, sourcePrepare(w, ipc))
	req := sourceReadRequest(t, ipc)
	sourceMust(t, sourceBrokerCommand("broker-claim", req))
	sourceMust(t, sourceBrokerCommand("broker-dispatch", req))
	return st, w, brokerResult{req.Dispatch, answer{[]artifact{{sourceProposal, testSourceReplacement}}}}
}

func sourceApplyCommand(w workpackage.WorkPackage, out *bytes.Buffer) error {
	args := []string{sourceEditMode, "apply", testSourcePath, "source_content", w.FlowRunID, w.WorkPackageDigest}
	return runResumeCommand(args, bytes.NewReader(encodeJSON(w)), out)
}

func sourceApplyWithCheckpoint(w workpackage.WorkPackage, checkpoint func(string)) (executionreport.Report, error) {
	b := binding{Version: 1, RunID: w.FlowRunID, StepID: w.StepID, AttemptID: w.AttemptID, WorkPackageDigest: w.WorkPackageDigest}
	return applySource(b, sourceConfig{testSourcePath, "source_content"}, checkpoint)
}

func requireSourceBody(t *testing.T, name, want string) {
	t.Helper()
	raw, err := os.ReadFile(name)
	sourceMust(t, err)
	if !bytes.Equal(raw, []byte(want)) {
		t.Fatalf("%s: got sha=%s size=%d, want sha=%s size=%d", name, digestBytes(raw), len(raw), digestBytes([]byte(want)), len(want))
	}
}

func requireSourceIntent(t *testing.T, w workpackage.WorkPackage, result brokerResult) {
	t.Helper()
	raw, err := os.ReadFile(sourceJournalPath(w, sourceIntentName))
	sourceMust(t, err)
	newDigest := digestBytes([]byte(testSourceReplacement))
	want := sourceIntent{sourceEditMode, result.Dispatch.Binding, testSourcePath, digestBytes([]byte(testSourceBody)), newDigest, newDigest}
	if !bytes.Equal(raw, encodeJSON(want)) {
		t.Fatal("apply intent does not contain exactly the expected Attempt binding and digests")
	}
	info, err := os.Stat(sourceJournalPath(w, sourceIntentName))
	sourceMust(t, err)
	if info.Mode() != 0600 {
		t.Fatalf("apply intent mode: %v", info.Mode())
	}
}

// T01: use the same command dispatch paths as the Adapter binary.
func TestSourceEditAppliesOneFileAndReturnsBoundReport(t *testing.T) {
	_, w, result := sourceDispatched(t)
	for _, name := range []string{"fixture/other.txt", "out/other.md"} {
		sourceMust(t, os.WriteFile(name, []byte("unchanged\n"), 0600))
	}
	old, err := os.Open(testSourcePath)
	sourceMust(t, err)
	defer old.Close()
	before, err := old.Stat()
	sourceMust(t, err)
	sourceMust(t, sourceBrokerCommand("broker-receive", result))
	sourceMust(t, sourceBrokerCommand("broker-receive", result))
	requireSourceBody(t, testSourcePath, testSourceBody)
	assertSourceMissing(t, sourceProposal)
	assertSourceMissing(t, sourceJournalPath(w, sourceIntentName))
	rawReceipt, err := os.ReadFile(sourceJournalPath(w, "response.json"))
	sourceMust(t, err)

	var output bytes.Buffer
	sourceMust(t, sourceApplyCommand(w, &output))
	var report executionreport.Report
	sourceMust(t, decode(output.Bytes(), &report))
	sourceMust(t, executionreport.ValidateBinding(report, w))
	if report.SchemaVersion != 1 || report.Outcome != executionreport.OutcomeCompleted ||
		!slices.Equal(report.ArtifactRefs, []string{sourceProposal, testSourcePath}) {
		t.Fatalf("unexpected report: %+v", report)
	}
	var stored receipt
	sourceMust(t, decodeBounded(rawReceipt, &stored, receiptLimit))
	reportDigest, err := executionreport.Digest(report)
	sourceMust(t, err)
	if stored.ReportDigest != reportDigest || stored.PayloadDigest != digestBytes(encodeJSON(result.Payload)) {
		t.Fatal("receipt digests do not match the report and payload")
	}
	requireSourceBody(t, sourceJournalPath(w, "response.json"), string(rawReceipt))
	requireSourceIntent(t, w, result)
	requireSourceBody(t, sourceProposal, testSourceReplacement)
	requireSourceBody(t, testSourcePath, testSourceReplacement)
	held := make([]byte, len(testSourceBody)+1)
	n, err := old.Read(held)
	sourceMust(t, err)
	if string(held[:n]) != testSourceBody {
		t.Fatal("old inode was written directly")
	}
	after, err := os.Stat(testSourcePath)
	sourceMust(t, err)
	if os.SameFile(before, after) || after.Mode() != 0600 || after.Size() != int64(len(testSourceReplacement)) {
		t.Fatal("replacement inode, mode or size is incorrect")
	}
	newStat := after.Sys().(*syscall.Stat_t)
	oldStat := before.Sys().(*syscall.Stat_t)
	if newStat.Uid != oldStat.Uid || newStat.Gid != oldStat.Gid || newStat.Dev != oldStat.Dev || newStat.Nlink != 1 {
		t.Fatal("replacement owner, filesystem or link count is incorrect")
	}
	files, err := os.ReadDir("fixture")
	sourceMust(t, err)
	if len(files) != 2 {
		t.Fatalf("extra entry in fixture: %v", files)
	}
	for _, name := range []string{"fixture/other.txt", "out/other.md"} {
		requireSourceBody(t, name, "unchanged\n")
	}
	wantReport := output.String()
	output.Reset()
	sourceMust(t, sourceApplyCommand(w, &output))
	if output.String() != wantReport {
		t.Fatal("replayed report differs")
	}
	again, err := os.Stat(testSourcePath)
	sourceMust(t, err)
	if !os.SameFile(after, again) {
		t.Fatal("the target was replaced twice")
	}
	t.Logf("old=%s new=%s proposal_bytes=%d receipt_bytes=%d report=%s", digestBytes([]byte(testSourceBody)), digestBytes([]byte(testSourceReplacement)), len(testSourceReplacement), len(rawReceipt), reportDigest)
}

// T06: exercise wire validation before the response can become a receipt.
func TestSourceEditRejectsInvalidProposal(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func([]byte) []byte
	}{
		{"wrong path", func(b []byte) []byte { return bytes.ReplaceAll(b, []byte(sourceProposal), []byte(testSourcePath)) }},
		{"path traversal", func(b []byte) []byte {
			return bytes.ReplaceAll(b, []byte(sourceProposal), []byte("out/../"+sourceProposal))
		}},
		{"missing", func(b []byte) []byte {
			return bytes.ReplaceAll(b, encodeJSON([]artifact{{sourceProposal, testSourceReplacement}}), []byte("[]"))
		}},
		{"duplicate", func(b []byte) []byte {
			item := artifact{sourceProposal, testSourceReplacement}
			return bytes.ReplaceAll(b, encodeJSON([]artifact{item}), encodeJSON([]artifact{item, item}))
		}},
		{"model SHA", func(b []byte) []byte {
			return bytes.ReplaceAll(b, []byte("\"content\":"), []byte("\"sha256\":\"wrong\",\"content\":"))
		}},
		{"aliased field", func(b []byte) []byte {
			return bytes.ReplaceAll(b, []byte("\"content\":"), []byte("\"CONTENT\":\"other\",\"content\":"))
		}},
		{"non-string", func(b []byte) []byte { return bytes.ReplaceAll(b, encodeJSON(testSourceReplacement), []byte("[]")) }},
		{"invalid UTF-8", func(b []byte) []byte { return bytes.ReplaceAll(b, []byte("enabled"), []byte{0xff}) }},
		{"unpaired high surrogate", func(b []byte) []byte { return bytes.ReplaceAll(b, []byte("enabled"), []byte("\\ud800")) }},
		{"unpaired low surrogate", func(b []byte) []byte { return bytes.ReplaceAll(b, []byte("enabled"), []byte("\\udc00")) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, w, result := sourceDispatched(t)
			args := []string{sourceEditMode, "broker-receive", testSourcePath, "source_content"}
			if err := runResumeCommand(args, bytes.NewReader(tc.edit(encodeJSON(result))), &bytes.Buffer{}); !errors.Is(err, errConflict) {
				t.Fatalf("accepted invalid response: %v", err)
			}
			assertSourceMissing(t, sourceJournalPath(w, "response.json"))
			requireSourceBody(t, testSourcePath, testSourceBody)
		})
	}
	for _, tc := range []struct{ name, text string }{
		{"empty", ""}, {"no change", testSourceBody}, {"oversize", strings.Repeat("a", inputLimit+1)},
		{"NUL", "some\x00text"}, {"fence", "\x60\x60\x60text\nmode=enabled\n\x60\x60\x60\n"},
		{"unified diff", "--- old\n+++ new\n@@ -1 +1 @@\n-mode=disabled\n+mode=enabled\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, w, result := sourceDispatched(t)
			result.Payload.Artifacts[0].Content = tc.text
			if err := sourceBrokerCommand("broker-receive", result); !errors.Is(err, errConflict) {
				t.Fatalf("accepted invalid proposal: %v", err)
			}
			assertSourceMissing(t, sourceJournalPath(w, "response.json"))
			assertSourceMissing(t, sourceProposal)
			assertSourceMissing(t, sourceJournalPath(w, sourceIntentName))
			requireSourceBody(t, testSourcePath, testSourceBody)
		})
	}
}

func TestSourceEditAcceptsBoundedReplacementText(t *testing.T) {
	_, w, result := sourceDispatched(t)
	suffix := "日本語💡\uFFFD\\ud800\r\n"
	content := strings.Repeat("\x01", inputLimit-len(suffix)) + suffix
	result.Payload.Artifacts[0].Content = content
	raw := bytes.ReplaceAll(encodeJSON(result), []byte("💡"), []byte("\\ud83d\\udca1"))
	args := []string{sourceEditMode, "broker-receive", testSourcePath, "source_content"}
	sourceMust(t, runResumeCommand(args, bytes.NewReader(raw), &bytes.Buffer{}))
	sourceMust(t, sourceApplyCommand(w, &bytes.Buffer{}))
	requireSourceBody(t, testSourcePath, content)
	requireSourceBody(t, sourceProposal, content)
	t.Logf("proposal_bytes=%d broker_bytes=%d", len(content), len(raw))
}

// T06: validate a response and any already published proposal before applying.
func TestSourceEditRejectsMissingOrTamperedSavedResponseAndProposal(t *testing.T) {
	for _, name := range []string{"no response", "different duplicate response", "modified payload", "modified payload digest",
		"modified report digest", "foreign session", "oversize response", "response hardlink", "missing response with proposal",
		"modified proposal", "proposal symlink", "proposal missing after intent", "downstream evidence"} {
		t.Run(name, func(t *testing.T) {
			st, w, result := sourceDispatched(t)
			receiptPath := sourceJournalPath(w, "response.json")
			if name != "no response" {
				sourceMust(t, sourceBrokerCommand("broker-receive", result))
			}
			if name == "different duplicate response" {
				result.Payload.Artifacts[0].Content = "mode=other\n"
				if err := sourceBrokerCommand("broker-receive", result); !errors.Is(err, errConflict) {
					t.Fatalf("receipt overwrite accepted: %v", err)
				}
				sourceMust(t, sourceApplyCommand(w, &bytes.Buffer{}))
				requireSourceBody(t, testSourcePath, testSourceReplacement)
				return
			}
			wantErr := errConflict
			switch name {
			case "no response":
				wantErr = errUncertain
			case "oversize response":
				sourceMust(t, os.WriteFile(receiptPath, bytes.Repeat([]byte{'x'}, receiptLimit+1), 0600))
			case "response hardlink":
				sourceMust(t, os.Link(receiptPath, "other-receipt"))
			case "modified payload", "modified payload digest", "modified report digest", "foreign session":
				raw, err := os.ReadFile(receiptPath)
				sourceMust(t, err)
				var stored receipt
				sourceMust(t, decodeBounded(raw, &stored, receiptLimit))
				switch name {
				case "modified payload":
					stored.Payload.Artifacts[0].Content = "mode=tampered\n"
				case "modified payload digest":
					stored.PayloadDigest = digestBytes([]byte("tampered"))
				case "modified report digest":
					stored.ReportDigest = digestBytes([]byte("tampered"))
				case "foreign session":
					stored.Dispatch.Session = strings.Repeat("A", 26)
				}
				sourceMust(t, os.WriteFile(receiptPath, encodeJSON(stored), 0600))
			case "missing response with proposal":
				sourceMust(t, os.Remove(receiptPath))
				sourceMust(t, os.WriteFile(sourceProposal, []byte(testSourceReplacement), 0600))
			case "modified proposal":
				sourceMust(t, os.WriteFile(sourceProposal, []byte("mode=tampered\n"), 0600))
			case "proposal symlink":
				sourceMust(t, os.Symlink("../"+testSourcePath, sourceProposal))
			case "proposal missing after intent":
				stopSourceApply(t, w, "after-intent")
				sourceMust(t, os.Remove(sourceProposal))
			case "downstream evidence":
				st.Attempts[0].ArtifactEvidence[testSourcePath] = state.ArtifactEvidence{
					Digest: digestBytes([]byte(testSourceBody)), Size: int64(len(testSourceBody)),
				}
				writeTestState(t, st)
			}
			var output bytes.Buffer
			if err := sourceApplyCommand(w, &output); !errors.Is(err, wantErr) || output.Len() != 0 {
				t.Fatalf("invalid state accepted or misclassified: %v, report bytes=%d", err, output.Len())
			}
			requireSourceBody(t, testSourcePath, testSourceBody)
			if name != "proposal missing after intent" {
				assertSourceMissing(t, sourceJournalPath(w, sourceIntentName))
			}
			retry := sourceIPC(t)
			if err := sourcePrepare(w, retry); !errors.Is(err, wantErr) {
				t.Fatalf("prepare after receipt or claim: %v", err)
			}
			assertSourceMissing(t, filepath.Join(retry, "request.json"))
		})
	}
}

// T04 and T05: force a change at the last pre-rename boundary.
func TestSourceEditRechecksTargetImmediatelyBeforeRename(t *testing.T) {
	for _, name := range []string{"different bytes", "same bytes new inode", "same bytes rewritten", "leaf symlink",
		"parent symlink", "hardlink", "fifo", "mode", "parent mode", "group", "oversize", "invalid UTF-8", "NUL"} {
		t.Run(name, func(t *testing.T) {
			_, w, result := sourceDispatched(t)
			sourceMust(t, sourceBrokerCommand("broker-receive", result))
			group := -1
			if name == "group" {
				groups, err := os.Getgroups()
				sourceMust(t, err)
				for _, gid := range groups {
					if gid != os.Getegid() {
						group = gid
						break
					}
				}
				if group < 0 {
					t.Skip("no alternate group for chown")
				}
			}
			expected := testSourceBody
			hit := false
			var afterChange unix.Stat_t
			_, err := sourceApplyWithCheckpoint(w, func(at string) {
				if at != "before-rename" {
					return
				}
				hit = true
				switch name {
				case "different bytes":
					expected = "mode=third\n"
				case "same bytes new inode":
					sourceMust(t, os.Rename(testSourcePath, "fixture/original.txt"))
				case "leaf symlink":
					sourceMust(t, os.Rename(testSourcePath, "fixture/original.txt"))
					sourceMust(t, os.Symlink("original.txt", testSourcePath))
				case "parent symlink":
					sourceMust(t, os.Rename("fixture", "moved"))
					sourceMust(t, os.Symlink("moved", "fixture"))
				case "hardlink":
					sourceMust(t, os.Link(testSourcePath, "fixture/alias.txt"))
				case "fifo":
					sourceMust(t, os.Rename(testSourcePath, "fixture/original.txt"))
					sourceMust(t, unix.Mkfifo(testSourcePath, 0600))
				case "mode":
					sourceMust(t, os.Chmod(testSourcePath, 0644))
				case "parent mode":
					sourceMust(t, os.Chmod("fixture", 0755))
				case "group":
					err := os.Chown(testSourcePath, -1, group)
					if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EPERM) {
						t.Skip("no mapped alternate group for chown")
					}
					sourceMust(t, err)
				case "oversize":
					expected = strings.Repeat("z", inputLimit+1)
				case "invalid UTF-8":
					expected = "\xff"
				case "NUL":
					expected = "text\x00"
				}
				switch name {
				case "different bytes", "same bytes new inode", "same bytes rewritten", "oversize", "invalid UTF-8", "NUL":
					sourceMust(t, os.WriteFile(testSourcePath, []byte(expected), 0600))
				}
				sourceMust(t, unix.Lstat(testSourcePath, &afterChange))
			})
			if !hit || err == nil {
				t.Fatalf("target replacement accepted: reached checkpoint=%v, err=%v", hit, err)
			}
			var actual unix.Stat_t
			sourceMust(t, unix.Lstat(testSourcePath, &actual))
			if !sameFileStat(actual, afterChange) {
				t.Fatal("changed target was overwritten")
			}
			if name == "fifo" {
				requireSourceBody(t, "fixture/original.txt", testSourceBody)
			} else {
				requireSourceBody(t, testSourcePath, expected)
			}
			tmp, err := filepath.Glob("fixture/.phase4a-source-*.tmp")
			sourceMust(t, err)
			if len(tmp) != 0 {
				t.Fatal("staged file remained after the apply returned an error")
			}
			requireSourceIntent(t, w, result)
		})
	}
}

func TestSourceEditVerifiesNewBytesAfterRename(t *testing.T) {
	_, w, result := sourceDispatched(t)
	sourceMust(t, sourceBrokerCommand("broker-receive", result))
	const changed = "mode=third!!\n" // Match the proposal size.
	hit := false
	report, err := sourceApplyWithCheckpoint(w, func(at string) {
		if at == "after-rename" {
			hit = true
			sourceMust(t, os.WriteFile(testSourcePath, []byte(changed), 0600))
		}
	})
	if !hit || err == nil || report.Outcome != "" {
		t.Fatalf("completed Report emitted for changed bytes: hit=%t, err=%v, outcome=%s", hit, err, report.Outcome)
	}
	requireSourceBody(t, testSourcePath, changed)
	requireSourceBody(t, sourceProposal, testSourceReplacement)
	requireSourceIntent(t, w, result)
}

func TestSourceEditSerializesApplication(t *testing.T) {
	_, w, result := sourceDispatched(t)
	sourceMust(t, sourceBrokerCommand("broker-receive", result))
	type application struct {
		report executionreport.Report
		err    error
	}
	results := make(chan application, 2)
	var renames atomic.Int32
	for range 2 {
		go func() {
			report, err := sourceApplyWithCheckpoint(w, func(at string) {
				if at == "after-rename" {
					renames.Add(1)
				}
			})
			results <- application{report, err}
		}()
	}
	first, second := <-results, <-results
	sourceMust(t, first.err)
	sourceMust(t, second.err)
	if renames.Load() != 1 || !bytes.Equal(encodeJSON(first.report), encodeJSON(second.report)) {
		t.Fatalf("parallel applications performed %d renames or gave different reports", renames.Load())
	}
	requireSourceBody(t, testSourcePath, testSourceReplacement)
}

// T08 and T09: SIGKILL leaves the actual on-disk boundary, with no deferred cleanup.
const sourceStopEnv = "DEVFLOW_TEST_SOURCE_STOP"

func TestSourceEditStopChild(t *testing.T) {
	checkpoint := os.Getenv(sourceStopEnv)
	if checkpoint == "" {
		return
	}
	kill := func() {
		sourceMust(t, unix.Kill(os.Getpid(), unix.SIGKILL))
	}
	switch checkpoint {
	case "after-response":
		result, err := readSourceBrokerResult(os.Stdin)
		sourceMust(t, err)
		sourceMust(t, sourceBrokerCommand("broker-receive", result))
		kill()
	case "after-claim", "after-dispatch":
		var req brokerRequest
		sourceMust(t, readBrokerMessage(os.Stdin, &req, limit))
		op := "broker-claim"
		if checkpoint == "after-dispatch" {
			op = "broker-dispatch"
		}
		sourceMust(t, sourceBrokerCommand(op, req))
		kill()
	default:
		w, err := readPackage(os.Stdin)
		sourceMust(t, err)
		_, err = sourceApplyWithCheckpoint(w, func(at string) {
			if at == checkpoint {
				kill()
			}
		})
		sourceMust(t, err)
	}
	t.Fatalf("process escaped stop at %s", checkpoint)
}

func stopSourceApply(t *testing.T, input any, checkpoint string) {
	t.Helper()
	testBin, err := os.Executable()
	sourceMust(t, err)
	cmd := exec.Command(testBin, "-test.run=^TestSourceEditStopChild$")
	cmd.Env = append(os.Environ(), sourceStopEnv+"="+checkpoint)
	cmd.Stdin = bytes.NewReader(encodeJSON(input))
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("stop at %s: %v %s", checkpoint, err, output)
	}
	if len(output) != 0 {
		t.Fatalf("unexpected output from stopped apply: %s", output)
	}
}

func TestSourceEditPersistsApplyBoundaries(t *testing.T) {
	for _, tc := range []struct {
		checkpoint string
		intent     bool
		staged     bool
		replaced   bool
	}{
		{"after-proposal", false, false, false},
		{"after-intent", true, false, false},
		{"before-file-sync", true, true, false},
		{"after-file-sync", true, true, false},
		{"before-rename", true, true, false},
		{"after-rename", true, false, true},
		{"after-directory-sync", true, false, true},
	} {
		t.Run(tc.checkpoint, func(t *testing.T) {
			_, w, result := sourceDispatched(t)
			sourceMust(t, sourceBrokerCommand("broker-receive", result))
			receiptPath := sourceJournalPath(w, "response.json")
			savedReceipt := readSourceTestFile(t, receiptPath)
			old, err := os.Stat(testSourcePath)
			sourceMust(t, err)
			stopSourceApply(t, w, tc.checkpoint)
			target, err := os.Stat(testSourcePath)
			sourceMust(t, err)
			want := testSourceBody
			if tc.replaced {
				want = testSourceReplacement
			}
			requireSourceBody(t, testSourcePath, want)
			requireSourceBody(t, sourceProposal, testSourceReplacement)
			if os.SameFile(old, target) == tc.replaced {
				t.Fatal("target inode does not agree with rename boundary")
			}
			staged, err := filepath.Glob("fixture/.phase4a-source-*.tmp")
			sourceMust(t, err)
			if tc.staged {
				if len(staged) != 1 {
					t.Fatalf("staged entries: %v", staged)
				}
				requireSourceBody(t, staged[0], testSourceReplacement)
			} else if len(staged) != 0 {
				t.Fatalf("unexpected staged entries: %v", staged)
			}
			proposal := readSourceTestFile(t, sourceProposal)
			var savedIntent sourceTestFile
			intentPath := sourceJournalPath(w, sourceIntentName)
			if tc.intent {
				requireSourceIntent(t, w, result)
				savedIntent = readSourceTestFile(t, intentPath)
			} else {
				assertSourceMissing(t, intentPath)
			}
			requireNoSourceRedispatch(t, w, result.Dispatch, errConflict)
			replaySourceReport(t, w)
			applied := readSourceTestFile(t, testSourcePath)
			if string(applied.data) != testSourceReplacement || os.SameFile(target, applied.info) != tc.replaced {
				t.Fatal("resume did not apply exactly once across the rename boundary")
			}
			savedReceipt.requireUnchanged(t, receiptPath)
			proposal.requireUnchanged(t, sourceProposal)
			if tc.intent {
				savedIntent.requireUnchanged(t, intentPath)
			}
			requireSourceIntent(t, w, result)
			replaySourceReport(t, w)
			applied.requireUnchanged(t, testSourcePath)
			for _, name := range staged {
				requireSourceBody(t, name, testSourceReplacement)
			}
			t.Logf("checkpoint=%s intent_at_stop=%t stop_sha=%s stop_inode=%d resume_sha=%s resume_inode=%d staged=%d redispatch=0",
				tc.checkpoint, tc.intent, digestBytes([]byte(want)), target.Sys().(*syscall.Stat_t).Ino,
				digestBytes(applied.data), applied.info.Sys().(*syscall.Stat_t).Ino, len(staged))
		})
	}
}
