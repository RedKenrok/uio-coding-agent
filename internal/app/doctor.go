package app

import (
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/doctor"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// handleDoctor prints the doctor report and fails when any check failed.
func handleDoctor(invocation *invocation) error {
	dataDirectory := invocation.dataDirectory
	if invocation.dataDirectoryError != nil {
		dataDirectory = ""
	}
	result := doctor.Collect(invocation.routing, invocation.routeError, dataDirectory, withCatalog)
	err := invocation.reporter().Write(result, func() error {
		return invocation.presentation.Print(textutil.Clean(doctor.Text(result)))
	})
	if err != nil {
		return err
	}
	if result.Status == "failed" {
		return exitcode.With(core.ExitFailure, nil)
	}
	return nil
}
