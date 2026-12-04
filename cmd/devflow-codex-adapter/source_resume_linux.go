package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path"

	"github.com/tororoMeshi/devflow/internal/executionreport"
	"github.com/tororoMeshi/devflow/internal/state"
	"github.com/tororoMeshi/devflow/internal/workpackage"
	"golang.org/x/sys/unix"
)

type sourceDownstream struct {
	report  []byte
	attempt state.StepAttempt
}

func readSourceDownstream(w workpackage.WorkPackage, st state.State) (sourceDownstream, error) {
	// WorkPackage generation has already validated the active Run/Step/Attempt,
	// Check IDs and results, and the approval's binding to the Evidence set.
	attempt, _, _ := st.CurrentAttempt()
	data, err := readSavedReport(w)
	if errors.Is(err, os.ErrNotExist) {
		return sourceDownstream{attempt: attempt}, nil
	}
	if err != nil {
		return sourceDownstream{}, fmt.Errorf("unsafe saved ExecutionReport; inspect the Report store manually: %w", err)
	}
	if len(data) == 0 {
		return sourceDownstream{}, errors.New("empty saved ExecutionReport")
	}
	return sourceDownstream{report: data, attempt: attempt}, nil
}

func (d sourceDownstream) present() bool {
	return d.report != nil || len(d.attempt.ArtifactEvidence) != 0 ||
		len(d.attempt.CheckResults) != 0 || d.attempt.Approval != nil
}

func (d sourceDownstream) verify(intent sourceIntent, size int, report executionreport.Report) error {
	if d.report != nil {
		expected, err := executionreport.CanonicalBytes(report)
		if err != nil || !bytes.Equal(d.report, append(expected, '\n')) {
			return errors.New("saved ExecutionReport differs from response")
		}
	}
	for _, artifact := range []struct{ name, digest string }{
		{intent.Target, intent.NewSHA256}, {sourceProposal, intent.ProposalDigest},
	} {
		expected := state.ArtifactEvidence{Digest: artifact.digest, Size: int64(size)}
		if recorded, ok := d.attempt.ArtifactEvidence[artifact.name]; ok && recorded != expected {
			return fmt.Errorf("saved Artifact Evidence differs for %s", artifact.name)
		}
	}
	return nil
}

// reconcileSourceTarget returns true only when the saved original is still
// present and no downstream record exists.
func reconcileSourceTarget(snapshot sourceInput, intent sourceIntent, size int, hasDownstream bool) (bool, error) {
	parentPath, leaf := path.Split(intent.Target)
	parent, err := projectDir(path.Clean(parentPath))
	if err != nil {
		return false, err
	}
	defer unix.Close(parent)
	file, opened, err := openPrivateSourceAt(parent, leaf)
	if err != nil {
		return false, err
	}
	defer file.Close()
	actual, identity, err := readSourceTargetAt(parent, intent.Target, file, opened)
	if err != nil {
		return false, err
	}
	if actual.Digest == intent.OriginalSHA256 {
		if hasDownstream {
			return false, errors.New("target has original SHA-256 despite downstream records")
		}
		if actual != snapshot.Source || identity != snapshot.Identity {
			return false, errors.New("original source content or file identity changed")
		}
		return true, nil
	}
	if actual.Digest != intent.NewSHA256 || actual.Size != size {
		return false, errors.New("target digest or size differs from apply-intent and saved proposal")
	}
	if identity.ParentDev != snapshot.Identity.ParentDev || identity.ParentIno != snapshot.Identity.ParentIno ||
		identity.Device != identity.ParentDev {
		return false, errors.New("applied target directory identity or filesystem changed")
	}
	if hasDownstream {
		return false, nil
	}
	// The previous process may have stopped after rename and before directory
	// sync. Keep the file and directory open across sync and validation.
	if err := file.Sync(); err != nil {
		return false, err
	}
	if err := unix.Fsync(parent); err != nil {
		return false, err
	}
	synced, syncedIdentity, err := readSourceTargetAt(parent, intent.Target, file, opened)
	if err != nil {
		return false, err
	}
	if synced != actual || syncedIdentity != identity {
		return false, errors.New("applied target changed during sync")
	}
	return false, nil
}
