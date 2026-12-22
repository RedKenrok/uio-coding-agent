package app

import (
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
)

// handleTrust lists the trusted directories, or stops trusting the one "trust remove" names.
func handleTrust(invocation *invocation) error {
	ctx, conversationStore, options := invocation.ctx, invocation.store, invocation.options
	if options.TrustRemove != "" {
		if err := conversationStore.Untrust(ctx, options.TrustRemove); err != nil {
			return exitcode.With(core.ExitFailure, err)
		}
		return invocation.reporter().Write(struct {
			Directory string `json:"directory"`
			Trusted   bool   `json:"trusted"`
		}{options.TrustRemove, false}, func() error {
			invocation.presentation.Println("Stopped trusting " + options.TrustRemove + ".")
			return nil
		})
	}
	directories, err := conversationStore.TrustedDirs(ctx)
	if err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	if directories == nil {
		directories = []string{}
	}
	return invocation.reporter().Write(struct {
		Directories []string `json:"directories"`
	}{directories}, func() error {
		if len(directories) == 0 {
			invocation.presentation.Println("No trusted directories. The first prompt with tools in a directory asks to trust it.")
			return nil
		}
		invocation.presentation.Println("Trusted directories (and everything below them):")
		for _, directory := range directories {
			invocation.presentation.Println("  " + directory)
		}
		return nil
	})
}
