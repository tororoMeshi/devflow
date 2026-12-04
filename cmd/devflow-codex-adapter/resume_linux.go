package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"time"

	"github.com/tororoMeshi/devflow/internal/executionreport"
	"github.com/tororoMeshi/devflow/internal/state"
	"github.com/tororoMeshi/devflow/internal/workpackage"
	"golang.org/x/sys/unix"
)

const receiptLimit = 2 * limit

var sessionToken = regexp.MustCompile("^[A-Z2-7]{26}$")

type binding struct {
	Version           int    `json:"version"`
	RunID             string `json:"run_id"`
	StepID            string `json:"step_id"`
	AttemptID         string `json:"attempt_id"`
	WorkPackageDigest string `json:"work_package_digest"`
	PromptDigest      string `json:"prompt_digest"`
}

type dispatch struct {
	Binding binding `json:"binding"`
	Session string  `json:"session"`
}

type brokerRequest struct {
	Dispatch dispatch `json:"dispatch"`
	Prompt   string   `json:"prompt"`
}

type brokerResult struct {
	Dispatch dispatch `json:"dispatch"`
	Payload  answer   `json:"payload"`
}

type receipt struct {
	brokerResult
	PayloadDigest string `json:"payload_digest"`
	ReportDigest  string `json:"report_digest"`
}

func digestBytes(data []byte) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256(data))
}

func encodeJSON(value any) []byte {
	// Callers marshal only JSON-compatible structs with required UTF-8 checks.
	data, _ := json.Marshal(value)
	return data
}

func loadAttempt(b binding) (workpackage.WorkPackage, state.State, error) {
	w, st, err := loadCurrentAttempt(b)
	if err != nil {
		return w, st, err
	}
	return w, st, validatePaths(w)
}

func loadCurrentAttempt(b binding) (workpackage.WorkPackage, state.State, error) {
	st, err := loadRunState(b.RunID)
	if err != nil {
		return workpackage.WorkPackage{}, st, err
	}
	w, err := workpackage.Generate(st, b.StepID, b.AttemptID)
	if err != nil || w.WorkPackageDigest != b.WorkPackageDigest || b.Version != 1 {
		return w, st, fmt.Errorf("%w: WorkPackage identity", errConflict)
	}
	return w, st, nil
}

func describeRequest(w workpackage.WorkPackage, st state.State) (brokerRequest, error) {
	inputs, err := resolveInputs(w, st)
	if err != nil {
		return brokerRequest{}, err
	}
	prompt, _ := makePrompt(w, inputs)
	b := binding{1, w.FlowRunID, w.StepID, w.AttemptID, w.WorkPackageDigest, digestBytes([]byte(prompt))}
	return brokerRequest{Dispatch: dispatch{Binding: b}, Prompt: prompt}, nil
}

// The directory lock serializes registration and broker claims. The project
// lock is separate and spans the entire Runner, including its Core commands.
func lockJournal(b binding) (int, error) {
	return lockJournalFor(b, false)
}

func lockJournalFor(b binding, private bool) (int, error) {
	run, err := projectDir(".devflow/runs/" + b.RunID)
	if err != nil {
		return -1, err
	}
	defer unix.Close(run)
	resume, err := ensureDirAt(run, "codex-resume")
	if err != nil {
		return -1, err
	}
	defer unix.Close(resume)
	if private {
		if err := checkPrivateDir(resume); err != nil {
			return -1, err
		}
	}
	dir, err := ensureDirAt(resume, b.AttemptID)
	if err != nil {
		return -1, err
	}
	if err := unix.Flock(dir, unix.LOCK_EX); err != nil {
		unix.Close(dir)
		return -1, err
	}
	if private {
		if err := checkPrivateDir(dir); err != nil {
			unix.Close(dir)
			return -1, err
		}
	}
	return dir, nil
}

func readRecord(dir int, name string, value any) (bool, error) {
	data, err := readAt(dir, name, receiptLimit)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil || len(data) > limit && name != "response.json" {
		return false, fmt.Errorf("%w: unreadable %s", errConflict, name)
	}
	if err := decodeCanonicalRecord(data, value, receiptLimit); err != nil {
		return false, fmt.Errorf("%w: invalid %s", errConflict, name)
	}
	return true, nil
}

func decodeCanonicalRecord(data []byte, value any, max int) error {
	if err := decodeBounded(data, value, max); err != nil {
		return err
	}
	if !bytes.Equal(data, encodeJSON(value)) {
		return errors.New("noncanonical journal record")
	}
	return nil
}

func samePreparation(dir int, b binding) (bool, error) {
	var prepared binding
	ok, err := readRecord(dir, "prepared.json", &prepared)
	if err == nil && ok && prepared != b {
		return false, fmt.Errorf("%w: request or input snapshot changed", errConflict)
	}
	return ok, err
}

func requirePreparation(dir int, b binding) error {
	ok, err := samePreparation(dir, b)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: missing prepared request", errConflict)
	}
	return nil
}

func loadDispatch(dir int, b binding) (dispatch, bool, error) {
	var d dispatch
	ok, err := readRecord(dir, "dispatch.json", &d)
	if err == nil && ok && (d.Binding != b || !sessionToken.MatchString(d.Session)) {
		err = fmt.Errorf("%w: dispatch identity", errConflict)
	}
	return d, ok, err
}

func validatedReceipt(w workpackage.WorkPackage, r brokerResult) (receipt, executionreport.Report, error) {
	if err := validateAnswer(w, r.Payload); err != nil {
		return receipt{}, executionreport.Report{}, err
	}
	refs := make([]string, 0, len(r.Payload.Artifacts))
	for _, a := range r.Payload.Artifacts {
		refs = append(refs, a.Path)
	}
	report := completedReport(w, refs)
	if err := executionreport.ValidateBinding(report, w); err != nil {
		return receipt{}, executionreport.Report{}, err
	}
	reportDigest, err := executionreport.Digest(report)
	return receipt{r, digestBytes(encodeJSON(r.Payload)), reportDigest}, report, err
}

func register(w workpackage.WorkPackage, st state.State, req *brokerRequest) (bool, error) {
	b := req.Dispatch.Binding
	dir, err := lockJournal(b)
	if err != nil {
		return false, err
	}
	defer unix.Close(dir)
	prepared, err := samePreparation(dir, b)
	if err != nil {
		return false, err
	}
	d, dispatched, err := loadDispatch(dir, b)
	if err != nil {
		return false, err
	}
	var stored receipt
	received, err := readRecord(dir, "response.json", &stored)
	if err != nil {
		return false, err
	}
	// A dispatch always has a prior immutable preparation and matching session.
	var session dispatch
	if ok, err := readRecord(dir, "session.json", &session); err != nil {
		return false, err
	} else if (ok && (!prepared || session.Binding != b || !sessionToken.MatchString(session.Session))) ||
		(dispatched && (!ok || session != d)) || (received && (!dispatched || stored.Dispatch != d)) {
		return false, fmt.Errorf("%w: checkpoint order or identity", errConflict)
	}
	if received {
		return true, nil
	}
	if err := reconcile(w, st, nil, nil); err != nil {
		return false, err
	}
	if dispatched {
		return false, errUncertain
	}
	if !prepared {
		if err := publishAt(dir, "prepared.json", encodeJSON(b), 0600, false); err != nil {
			return false, err
		}
	}
	req.Dispatch.Session = rand.Text()
	return false, publishAt(dir, "session.json", encodeJSON(req.Dispatch), 0600, true)
}

func claim(req brokerRequest) error {
	b := req.Dispatch.Binding
	w, st, err := loadAttempt(b)
	if err != nil {
		return err
	}
	expected, err := describeRequest(w, st)
	if err != nil {
		return err
	}
	if b != expected.Dispatch.Binding || req.Prompt != expected.Prompt || !sessionToken.MatchString(req.Dispatch.Session) {
		return fmt.Errorf("%w: broker request identity", errConflict)
	}
	dir, err := lockJournal(b)
	if err != nil {
		return err
	}
	defer unix.Close(dir)
	if err := requirePreparation(dir, b); err != nil {
		return err
	}
	var session dispatch
	ok, err := readRecord(dir, "session.json", &session)
	if err != nil || !ok || session != req.Dispatch {
		return fmt.Errorf("%w: stale IPC session", errConflict)
	}
	if _, ok, err := loadDispatch(dir, b); err != nil {
		return err
	} else if ok {
		return errUncertain
	}
	var stored receipt
	if ok, err := readRecord(dir, "response.json", &stored); err != nil || ok {
		return fmt.Errorf("%w: unexpected response", errConflict)
	}
	if err := reconcile(w, st, nil, nil); err != nil {
		return err
	}
	return publishAt(dir, "dispatch.json", encodeJSON(req.Dispatch), 0600, false)
}

func receive(result brokerResult) error {
	b := result.Dispatch.Binding
	w, _, err := loadAttempt(b)
	if err != nil {
		return err
	}
	value, _, err := validatedReceipt(w, result)
	if err != nil {
		return err
	}
	dir, err := lockJournal(b)
	if err != nil {
		return err
	}
	defer unix.Close(dir)
	if err := requirePreparation(dir, b); err != nil {
		return err
	}
	d, ok, err := loadDispatch(dir, b)
	if err != nil || !ok || d != result.Dispatch {
		return fmt.Errorf("%w: response without matching dispatch", errConflict)
	}
	var session dispatch
	ok, err = readRecord(dir, "session.json", &session)
	if err != nil || !ok || session != d {
		return fmt.Errorf("%w: response session", errConflict)
	}
	var existing receipt
	ok, err = readRecord(dir, "response.json", &existing)
	if err != nil {
		return err
	}
	raw := encodeJSON(value)
	if len(raw) > receiptLimit {
		return errors.New("oversized response receipt")
	}
	if ok {
		if !bytes.Equal(raw, encodeJSON(existing)) {
			return fmt.Errorf("%w: different broker response", errConflict)
		}
		return nil
	}
	return publishAt(dir, "response.json", raw, 0600, false)
}

func runResumable(in io.Reader, out io.Writer, ipc string, expected []string) error {
	w, err := readPackage(in)
	if err != nil {
		return fmt.Errorf("%w: invalid or unbound WorkPackage", errConflict)
	}
	if len(expected) == 2 && (w.FlowRunID != expected[0] || w.WorkPackageDigest != expected[1]) {
		return fmt.Errorf("%w: expected Run or WorkPackage digest", errConflict)
	}
	dir, err := openFreshIPC(ipc)
	if err != nil {
		return err
	}
	defer unix.Close(dir)
	identity := binding{Version: 1, RunID: w.FlowRunID, StepID: w.StepID, AttemptID: w.AttemptID, WorkPackageDigest: w.WorkPackageDigest}
	w, st, err := loadAttempt(identity)
	if err != nil {
		return fmt.Errorf("%w: %v", errConflict, err)
	}
	req, err := describeRequest(w, st)
	if err != nil {
		return fmt.Errorf("%w: %v", errConflict, err)
	}
	// Check the IPC limit before updating attempt state.
	if len(encodeJSON(req))+len(rand.Text()) > limit {
		return errors.New("oversized broker request")
	}
	reuse, err := register(w, st, &req)
	if err != nil {
		return err
	}
	if !reuse {
		if err := publishAt(dir, "request.json", encodeJSON(req), 0600, false); err != nil {
			return err
		}
	}
	return awaitReceipt(w, req.Dispatch.Binding, out)
}

func awaitReceipt(w workpackage.WorkPackage, b binding, out io.Writer) error {
	dir, err := lockJournal(b)
	if err != nil {
		return err
	}
	unix.Flock(dir, unix.LOCK_UN)
	defer unix.Close(dir)
	until := time.Now().Add(240 * time.Second)
	for {
		var stored receipt
		ok, err := readRecord(dir, "response.json", &stored)
		if err != nil {
			return err
		}
		if ok {
			// The producer can be stopped after rename but before syncing the
			// directory. Establish durability before publishing any output.
			if err := unix.Fsync(dir); err != nil {
				return err
			}
			return applyReceipt(w, b, dir, stored, out)
		}
		if time.Now().After(until) {
			return errors.New("broker timeout")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func applyReceipt(w workpackage.WorkPackage, b binding, dir int, stored receipt, out io.Writer) error {
	d, ok, err := loadDispatch(dir, b)
	if err != nil || !ok || stored.Dispatch != d {
		return fmt.Errorf("%w: invalid response dispatch", errConflict)
	}
	value, report, err := validatedReceipt(w, stored.brokerResult)
	if err != nil || stored.PayloadDigest != value.PayloadDigest || stored.ReportDigest != value.ReportDigest {
		return fmt.Errorf("%w: response or report digest", errConflict)
	}
	current, st, err := loadAttempt(b)
	if err != nil {
		return err
	}
	req, err := describeRequest(current, st)
	if err != nil {
		return fmt.Errorf("%w: %v", errConflict, err)
	}
	if req.Dispatch.Binding != b {
		return fmt.Errorf("%w: input snapshot changed during generation", errConflict)
	}
	if err := reconcile(w, st, &stored.Payload, &report); err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(report)
}

func runResumeCommand(args []string, in io.Reader, out io.Writer) error {
	switch {
	case len(args) >= 1 && args[0] == sourceEditMode:
		return runSourceCommand(args[1:], in, out, "/ipc")
	case len(args) > 1 && args[0] == "lock-runner":
		dir, err := projectDir(".devflow")
		if err != nil {
			return err
		}
		defer unix.Close(dir)
		if err := unix.Flock(dir, unix.LOCK_EX|unix.LOCK_NB); err != nil {
			return errors.New("project_execution_locked")
		}
		// exec preserves the lock for the Runner's full lifetime as Worker PID 1.
		if _, err := unix.FcntlInt(uintptr(dir), unix.F_SETFD, 0); err != nil {
			return err
		}
		const runner = "/usr/local/bin/devflow-runner"
		return unix.Exec(runner, append([]string{runner}, args[1:]...), os.Environ())
	case (len(args) == 1 || len(args) == 3) && args[0] == "resume":
		return runResumable(in, out, "/ipc", args[1:])
	case len(args) == 1 && args[0] == "broker-claim":
		var req brokerRequest
		if err := readBrokerMessage(in, &req, limit); err != nil {
			return err
		}
		return claim(req)
	case len(args) == 1 && args[0] == "broker-receive":
		var result brokerResult
		if err := readBrokerMessage(in, &result, receiptLimit); err != nil {
			return err
		}
		return receive(result)
	default:
		return errors.New("invalid Phase 3-B adapter mode")
	}
}

func readBrokerMessage(in io.Reader, value any, max int) error {
	data, err := io.ReadAll(io.LimitReader(in, int64(max)+1))
	if err != nil || decodeBounded(data, value, max) != nil {
		return errors.New("invalid broker message")
	}
	return nil
}
