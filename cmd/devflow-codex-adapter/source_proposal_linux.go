package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/tororoMeshi/devflow/internal/executionreport"
	"github.com/tororoMeshi/devflow/internal/workpackage"
	"golang.org/x/sys/unix"
)

func readSourceBrokerResult(in io.Reader) (brokerResult, error) {
	var result brokerResult
	raw, err := io.ReadAll(io.LimitReader(in, receiptLimit+1))
	if err != nil || decodeJSON(raw, &result, receiptLimit, true) != nil {
		return result, errors.New("invalid source-edit broker response")
	}
	// encoding/json replaces unpaired surrogates with U+FFFD. Reject those
	// escapes so the proposal never differs from the submitted text.
	highEnd := -1
	for end := 0; ; {
		offset := bytes.IndexByte(raw[end:], '\\')
		if offset < 0 {
			break
		}
		start := end + offset
		end = start + 2
		var code uint64
		if raw[start+1] == 'u' {
			end = start + 6
			code, _ = strconv.ParseUint(string(raw[start+2:end]), 16, 16)
		}
		switch {
		case 0xdc00 <= code && code <= 0xdfff && start == highEnd:
			highEnd = -1
		case highEnd >= 0 || 0xdc00 <= code && code <= 0xdfff:
			return result, errors.New("unpaired UTF-16 surrogate in source-edit response")
		case 0xd800 <= code && code <= 0xdbff:
			highEnd = end
		}
	}
	if highEnd >= 0 {
		return result, errors.New("unpaired UTF-16 surrogate in source-edit response")
	}
	return result, nil
}

func sourceResponse(w workpackage.WorkPackage, snapshot sourceInput, result brokerResult) (receipt, executionreport.Report, error) {
	var report executionreport.Report
	if len(result.Payload.Artifacts) != 1 || result.Payload.Artifacts[0].Path != sourceProposal {
		return receipt{}, report, errors.New("source-edit requires exactly one proposal at the declared path")
	}
	content := result.Payload.Artifacts[0].Content
	data := []byte(content)
	if !validSourceText(data) {
		return receipt{}, report, errors.New("proposal must contain bounded nonempty UTF-8 without NUL")
	}
	first, rest, _ := strings.Cut(strings.TrimSpace(content), "\n")
	if strings.HasPrefix(first, "```") || strings.HasPrefix(first, "~~~") ||
		strings.HasPrefix(first, "diff --git ") || first == "*** Begin Patch" ||
		strings.HasPrefix(first, "@@ -") && strings.HasSuffix(first, " @@") ||
		strings.HasPrefix(first, "--- ") && strings.HasPrefix(rest, "+++ ") {
		return receipt{}, report, errors.New("proposal must be replacement text without a fence or patch wrapper")
	}
	if digestBytes(data) == snapshot.Source.Digest {
		return receipt{}, report, errors.New("source-edit proposal leaves content unchanged")
	}
	report = completedReport(w, []string{sourceProposal, snapshot.Source.Path})
	report.Summary = "Codex proposal validated and source replacement applied"
	if err := executionreport.ValidateBinding(report, w); err != nil {
		return receipt{}, report, err
	}
	reportDigest, err := executionreport.Digest(report)
	return receipt{result, digestBytes(encodeJSON(result.Payload)), reportDigest}, report, err
}

func saveSourceResponse(dir int, w workpackage.WorkPackage, snapshot sourceInput, result brokerResult) error {
	value, _, err := sourceResponse(w, snapshot, result)
	if err != nil {
		return err
	}
	raw := encodeJSON(value)
	if len(raw) > receiptLimit {
		return errors.New("oversized source-edit response receipt")
	}
	existing, err := readPrivateSourceAt(dir, "response.json", receiptLimit)
	if errors.Is(err, os.ErrNotExist) {
		return publishAt(dir, "response.json", raw, 0600, false)
	}
	if err != nil {
		return err
	}
	if !bytes.Equal(existing, raw) {
		return errors.New("different saved source-edit response")
	}
	return unix.Fsync(dir)
}

func readSourceResponse(dir int, w workpackage.WorkPackage, snapshot sourceInput, cp sourceCheckpoints) (receipt, executionreport.Report, error) {
	var stored receipt
	var report executionreport.Report
	raw, err := readPrivateSourceAt(dir, "response.json", receiptLimit)
	if errors.Is(err, os.ErrNotExist) && cp.claimed {
		return stored, report, errUncertain
	}
	if err != nil {
		return stored, report, err
	}
	if !cp.claimed || !cp.dispatch.Authorized || decodeBounded(raw, &stored, receiptLimit) != nil ||
		stored.Dispatch != cp.dispatch.dispatch {
		return stored, report, errors.New("invalid source-edit response dispatch or encoding")
	}
	expected, report, err := sourceResponse(w, snapshot, stored.brokerResult)
	if err != nil {
		return stored, report, err
	}
	if !bytes.Equal(raw, encodeJSON(expected)) {
		return stored, report, errors.New("source-edit response payload or report digest mismatch")
	}
	// A broker can stop between the receipt rename and directory sync.
	return stored, report, unix.Fsync(dir)
}

func publishSourceProposal(dir int, data []byte) error {
	err := verifySavedSourceProposal(dir, data)
	if errors.Is(err, os.ErrNotExist) {
		if err := publishAt(dir, sourceProposalName, data, 0600, false); err != nil {
			return err
		}
		err = verifySavedSourceProposal(dir, data)
	}
	if err != nil {
		return err
	}
	return unix.Fsync(dir)
}

func verifySavedSourceProposal(dir int, data []byte) error {
	actual, err := readPrivateSourceAt(dir, sourceProposalName, inputLimit)
	if err != nil {
		return fmt.Errorf("read saved source proposal: %w", err)
	}
	if !bytes.Equal(actual, data) {
		return errors.New("saved source proposal differs from response")
	}
	return nil
}
