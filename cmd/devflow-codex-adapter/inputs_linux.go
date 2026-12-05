package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/tororoMeshi/devflow/internal/state"
	"github.com/tororoMeshi/devflow/internal/workpackage"
	"golang.org/x/sys/unix"
)

const inputLimit = 128 * 1024
const totalInputLimit = 512 * 1024

type inputArtifact struct {
	Path            string `json:"path"`
	ProducerAttempt string `json:"producer_attempt"`
	Digest          string `json:"digest"`
	Size            int64  `json:"size"`
	Content         string `json:"content"`
}

// Walk with directory descriptors and O_NOFOLLOW at EVERY component. A linked
// path is never opened, including links to locations inside the project. NONBLOCK
// avoids hanging on a FIFO; fstat rejects every non-regular leaf before reading.
func secureRead(p string, max int) ([]byte, error) {
	parts := strings.Split(p, "/")
	for _, s := range parts {
		if s == "" || s == "." || s == ".." || strings.ContainsAny(s, "\\:\x00") {
			return nil, errors.New("unsafe read path")
		}
	}
	fd, e := syscall.Open(".", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if e != nil {
		return nil, e
	}
	for i, part := range parts {
		flags := syscall.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC | syscall.O_NONBLOCK
		if i < len(parts)-1 {
			flags |= syscall.O_DIRECTORY
		}
		next, err := syscall.Openat(fd, part, flags, 0)
		syscall.Close(fd)
		if err != nil {
			return nil, err
		}
		fd = next
	}
	return readRegularFD(fd, p, max)
}

func readRegularFD(fd int, p string, max int) ([]byte, error) {
	f := os.NewFile(uintptr(fd), p)
	defer f.Close()
	data, _, err := readRegularFile(f, max)
	return data, err
}

func readRegularFile(f *os.File, max int) ([]byte, unix.Stat_t, error) {
	var before, after unix.Stat_t
	fd := int(f.Fd())
	if e := unix.Fstat(fd, &before); e != nil {
		return nil, after, e
	}
	if before.Mode&unix.S_IFMT != unix.S_IFREG || before.Nlink != 1 || before.Size < 0 || before.Size > int64(max) {
		return nil, after, errors.New("unsafe file type, link count, or size")
	}
	b, e := io.ReadAll(io.LimitReader(f, int64(max)+1))
	if e != nil {
		return nil, after, e
	}
	if e = unix.Fstat(fd, &after); e != nil {
		return nil, after, e
	}
	if !sameFileStat(before, after) || len(b) > max || int64(len(b)) != after.Size {
		return nil, after, errors.New("file changed while reading")
	}
	return b, after, nil
}

func sameFileStat(a, b unix.Stat_t) bool {
	a.Atim = b.Atim // Reading may update atime; ctime/mtime must stay fixed.
	return a == b
}

// WorkPackage v3 has path/required only. Bind it to the CURRENT trusted state,
// then resolve each dependency exclusively from the latest completed producer.
// State/evidence is trusted local control data, not a signature against a hostile
// process that can rewrite the entire project. No Core schemas are modified.
func loadInputs(w workpackage.WorkPackage) ([]inputArtifact, error) {
	result := []inputArtifact{}
	if len(w.Step.Inputs) == 0 {
		return result, nil
	} // Phase 2 compatibility
	st, e := loadRunState(w.FlowRunID)
	if e != nil {
		return nil, e
	}
	current, e := workpackage.Generate(st, w.StepID, w.AttemptID)
	if e != nil || current.WorkPackageDigest != w.WorkPackageDigest {
		return nil, errors.New("stale or inconsistent input WorkPackage")
	}
	return resolveInputs(w, st)
}

func resolveInputs(w workpackage.WorkPackage, st state.State) ([]inputArtifact, error) {
	result := []inputArtifact{}
	if len(w.Step.Inputs) > 16 {
		return nil, errors.New("too many inputs")
	}
	seen := map[string]bool{}
	total := 0
	for _, in := range w.Step.Inputs {
		if !allowed(in.Path) || seen[in.Path] {
			return nil, errors.New("unsafe or duplicate input path")
		}
		seen[in.Path] = true
		for _, out := range w.Step.Artifacts {
			if out.Path == in.Path {
				return nil, errors.New("input/output collision")
			}
		}
		producer := ""
		// Closest earlier declarer wins. Never fall back to a stale prior attempt.
		for _, step := range st.FlowSnapshot.Flow.Steps {
			if step.ID == w.StepID {
				break
			}
			for _, a := range step.Artifacts {
				if a.Path == in.Path {
					producer = step.ID
				}
			}
		}
		if producer == "" {
			return nil, errors.New("input has no earlier producer")
		}
		var attempt *state.StepAttempt
		for i := range st.Attempts {
			if st.Attempts[i].StepID == producer {
				attempt = &st.Attempts[i]
			}
		}
		completed := false
		for _, id := range st.CompletedSteps {
			if id == producer {
				completed = true
			}
		}
		if attempt == nil || !completed || attempt.Status != state.StepAttemptClosed || attempt.ExitReason != state.StepAttemptExitDone || attempt.EntrySequence >= w.EntrySequence {
			return nil, errors.New("input producer not completed")
		}
		ev, ok := attempt.ArtifactEvidence[in.Path]
		if !ok || state.ValidateArtifactEvidence(ev) != nil {
			return nil, errors.New("input evidence missing or invalid")
		}
		if ev.Size <= 0 || ev.Size > inputLimit || total+int(ev.Size) > totalInputLimit {
			return nil, errors.New("input size limit exceeded")
		}
		b, e := secureRead(in.Path, inputLimit)
		if e != nil {
			return nil, errors.New("input file missing or unsafe")
		}
		digest := fmt.Sprintf("sha256:%x", sha256.Sum256(b))
		if int64(len(b)) != ev.Size || digest != ev.Digest {
			return nil, errors.New("input evidence mismatch")
		}
		if !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0 {
			return nil, errors.New("invalid input text")
		}
		total += len(b)
		result = append(result, inputArtifact{in.Path, attempt.ID, digest, ev.Size, string(b)})
	}
	return result, nil
}

func loadRunState(runID string) (state.State, error) {
	var st state.State
	if !state.IsValidFlowRunID(runID) {
		return st, errors.New("invalid run identity")
	}
	pointerBytes, e := secureRead(".devflow/current.json", limit)
	if e != nil {
		return st, errors.New("input state pointer unavailable")
	}
	var pointer state.CurrentPointer
	if decode(pointerBytes, &pointer) != nil || pointer.SchemaVersion != 1 || pointer.FlowRunID != runID {
		return st, errors.New("input state pointer mismatch")
	}
	raw, e := secureRead(".devflow/runs/"+runID+"/state.json", limit)
	if e != nil {
		return st, errors.New("input producer state unavailable")
	}
	if decode(raw, &st) != nil || st.FlowRunID != runID {
		return st, errors.New("invalid input producer state")
	}
	return st, nil
}
