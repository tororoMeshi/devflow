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

func readSavedReport(w workpackage.WorkPackage) ([]byte, error) {
	reportPath, err := executionreport.ReportPath(".", w.FlowRunID, w.AttemptID)
	if err != nil {
		return nil, err
	}
	return secureRead(reportPath, executionreport.MaxDocumentBytes+1)
}

func reconcile(w workpackage.WorkPackage, st state.State, a *answer, report *executionreport.Report) error {
	current, _, _ := st.CurrentAttempt()
	data, err := readSavedReport(w)
	hasReport := err == nil
	if !hasReport && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: unsafe saved ExecutionReport", errConflict)
	}
	if hasReport {
		if report == nil {
			return fmt.Errorf("%w: ExecutionReport without a response", errConflict)
		}
		expected, err := executionreport.CanonicalBytes(*report)
		if err != nil || !bytes.Equal(data, append(expected, '\n')) {
			return fmt.Errorf("%w: saved ExecutionReport differs", errConflict)
		}
	}
	if !hasReport && (len(current.ArtifactEvidence) != 0 || len(current.CheckResults) != 0 || current.Approval != nil) {
		return fmt.Errorf("%w: evidence without an ExecutionReport", errConflict)
	}
	if (len(current.CheckResults) > 0 || current.Approval != nil) && len(current.ArtifactEvidence) != len(w.Step.Artifacts) {
		return fmt.Errorf("%w: Check or approval without complete Artifact Evidence", errConflict)
	}

	dir, err := projectDir("out")
	if err != nil {
		return fmt.Errorf("%w: unsafe output directory", errConflict)
	}
	defer unix.Close(dir)
	if a == nil {
		for _, declared := range w.Step.Artifacts {
			var info unix.Stat_t
			if err := unix.Fstatat(dir, path.Base(declared.Path), &info, unix.AT_SYMLINK_NOFOLLOW); !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("%w: existing output without a response", errConflict)
			}
		}
		return nil
	}

	// Validate the entire set before publishing any missing file. Report and
	// evidence can only follow publication, so their presence makes loss a conflict.
	missing := make([]artifact, 0, len(a.Artifacts))
	for _, item := range a.Artifacts {
		actual, err := readAt(dir, path.Base(item.Path), inputLimit)
		evidence, recorded := current.ArtifactEvidence[item.Path]
		if errors.Is(err, os.ErrNotExist) && !hasReport && !recorded {
			missing = append(missing, item)
			continue
		}
		if err != nil || !bytes.Equal(actual, []byte(item.Content)) {
			return fmt.Errorf("%w: output missing, unsafe or changed", errConflict)
		}
		if recorded && (evidence.Size != int64(len(actual)) || evidence.Digest != digestBytes(actual)) {
			return fmt.Errorf("%w: Artifact Evidence differs", errConflict)
		}
	}
	for _, item := range missing {
		if err := publishAt(dir, path.Base(item.Path), []byte(item.Content), 0644, false); err != nil {
			return fmt.Errorf("%w: could not publish output: %v", errConflict, err)
		}
	}
	return unix.Fsync(dir)
}
