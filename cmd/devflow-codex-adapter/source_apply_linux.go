package main

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path"

	"github.com/tororoMeshi/devflow/internal/executionreport"
	"golang.org/x/sys/unix"
)

const sourceIntentName = "apply-intent.json"

type sourceIntent struct {
	Mode           string  `json:"mode"`
	Binding        binding `json:"binding"`
	Target         string  `json:"target_path"`
	OriginalSHA256 string  `json:"original_sha256"`
	NewSHA256      string  `json:"new_sha256"`
	ProposalDigest string  `json:"proposal_digest"`
}

// applySource applies or reconciles a saved response for the current Attempt.
func applySource(b binding, c sourceConfig, checkpoint func(string)) (executionreport.Report, error) {
	var report executionreport.Report
	if _, _, err := loadSourceAttempt(b, c); err != nil {
		return report, err
	}
	dir, err := lockJournalFor(b, true)
	if err != nil {
		return report, err
	}
	defer unix.Close(dir)
	w, st, err := loadSourceAttempt(b, c)
	if err != nil {
		return report, err
	}
	downstream, err := readSourceDownstream(w, st)
	if err != nil {
		return report, err
	}
	hasDownstream := downstream.present()
	snapshot, cp, _, err := loadSourcePreparation(dir, w, c)
	if err != nil {
		return report, err
	}
	savedIntent, err := readPrivateSourceAt(dir, sourceIntentName, limit)
	hasIntent := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return report, fmt.Errorf("read apply-intent.json: %w", err)
	}
	if hasDownstream && !hasIntent {
		return report, errors.New("missing apply-intent.json with downstream records")
	}
	out, err := projectDir("out")
	if err != nil {
		return report, err
	}
	defer unix.Close(out)
	stored, completed, err := readSourceResponse(dir, w, snapshot, cp)
	if err != nil {
		if errors.Is(err, errUncertain) {
			if hasIntent {
				return report, errors.New("missing response.json with apply-intent.json")
			}
			if conflict := requireSourceAbsent(out, sourceProposalName); conflict != nil {
				return report, conflict
			}
		}
		return report, err
	}
	data := []byte(stored.Payload.Artifacts[0].Content)
	proposalDigest := digestBytes(data)
	intent := sourceIntent{
		Mode: sourceEditMode, Binding: snapshot.Binding, Target: snapshot.Source.Path,
		OriginalSHA256: snapshot.Source.Digest, NewSHA256: proposalDigest, ProposalDigest: proposalDigest,
	}
	raw := encodeJSON(intent)
	if hasIntent {
		if !bytes.Equal(savedIntent, raw) {
			return report, errors.New("apply-intent.json differs from source-input and response")
		}
		if err := verifySavedSourceProposal(out, data); err != nil {
			return report, err
		}
		if err := downstream.verify(intent, len(data), completed); err != nil {
			return report, err
		}
		replace, err := reconcileSourceTarget(snapshot, intent, len(data), hasDownstream)
		if err != nil {
			return report, err
		}
		if !replace {
			return completed, nil
		}
	} else {
		if err := verifyOriginal(snapshot); err != nil {
			return report, err
		}
		if err := publishSourceProposal(out, data); err != nil {
			return report, err
		}
		sourceApplyCheckpoint(checkpoint, "after-proposal")
		if len(raw) > limit {
			return report, errors.New("oversized apply-intent.json")
		}
		if err := publishAt(dir, sourceIntentName, raw, 0600, false); err != nil {
			return report, err
		}
		sourceApplyCheckpoint(checkpoint, "after-intent")
	}
	if err := replaceSourceTarget(snapshot, data, intent.NewSHA256, checkpoint); err != nil {
		return report, err
	}
	return completed, nil
}

func sourceApplyCheckpoint(checkpoint func(string), name string) {
	if checkpoint != nil {
		checkpoint(name)
	}
}

func replaceSourceTarget(snapshot sourceInput, data []byte, digest string, checkpoint func(string)) error {
	target := snapshot.Source.Path
	parentPath, leaf := path.Split(target)
	parent, err := projectDir(path.Clean(parentPath))
	if err != nil {
		return err
	}
	defer unix.Close(parent)
	original, opened, err := openPrivateSourceAt(parent, leaf)
	if err != nil {
		return err
	}
	defer original.Close()
	verifyOriginalAt := func() error {
		text, identity, err := readSourceTargetAt(parent, target, original, opened)
		if err != nil {
			return err
		}
		if text != snapshot.Source || identity != snapshot.Identity || identity.Device != identity.ParentDev {
			return errors.New("source content, file identity or filesystem changed")
		}
		return nil
	}
	if err := verifyOriginalAt(); err != nil {
		return err
	}

	tmp := ".phase4a-source-" + rand.Text() + ".tmp"
	fd, err := unix.Openat(parent, tmp, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	staged := os.NewFile(uintptr(fd), tmp)
	defer staged.Close()
	renamed := false
	defer func() {
		if !renamed {
			unix.Unlinkat(parent, tmp, 0)
		}
	}()
	if _, err := staged.Write(data); err != nil {
		return err
	}
	sourceApplyCheckpoint(checkpoint, "before-file-sync")
	if err := staged.Sync(); err != nil {
		return err
	}
	sourceApplyCheckpoint(checkpoint, "after-file-sync")
	stagedInfo, err := privateStat(fd, unix.S_IFREG|0600)
	if err != nil {
		return err
	}
	actual, err := readPrivateSourceFile(parent, staged, stagedInfo, inputLimit)
	if err != nil {
		return err
	}
	if stagedInfo.Dev != opened.Dev || len(actual) != len(data) || digestBytes(actual) != digest {
		return errors.New("staged source replacement does not match proposal or filesystem")
	}
	sourceApplyCheckpoint(checkpoint, "before-rename")
	if err := verifyOriginalAt(); err != nil {
		return err
	}
	if err := verifySourceName(parent, tmp, stagedInfo); err != nil {
		return err
	}
	// The project lock and the target's single-writer contract cover the
	// interval between these descriptor-relative checks and rename.
	if err := unix.Renameat(parent, tmp, parent, leaf); err != nil {
		return err
	}
	renamed = true
	sourceApplyCheckpoint(checkpoint, "after-rename")
	if err := unix.Fsync(parent); err != nil {
		return err
	}
	sourceApplyCheckpoint(checkpoint, "after-directory-sync")
	text, identity, err := readSourceTarget(target)
	if err != nil {
		return err
	}
	if identity.Device != uint64(stagedInfo.Dev) || identity.Inode != uint64(stagedInfo.Ino) ||
		identity.ParentDev != snapshot.Identity.ParentDev || identity.ParentIno != snapshot.Identity.ParentIno ||
		text.Size != len(data) || text.Digest != digest {
		return errors.New("applied source identity, digest or size differs from proposal")
	}
	return nil
}
