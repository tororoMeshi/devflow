//go:build !linux

package main

import (
	"errors"
	"io"
)

func runResumeCommand(args []string, in io.Reader, out io.Writer) error {
	return errors.New("Phase 3-B resume requires Linux")
}
