//go:build !linux

package main

import (
	"errors"
	"github.com/tororoMeshi/devflow/internal/workpackage"
)

func loadInputs(w workpackage.WorkPackage) ([]artifact, error) {
	if len(w.Step.Inputs) != 0 {
		return nil, errors.New("input artifacts require Linux worker")
	}
	return []artifact{}, nil
}
