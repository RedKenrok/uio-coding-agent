package app

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/openaiauth"
)

// handleAuthentication signs in to or out of the ChatGPT sign-in, the only sign-in that uses stored credentials. Every provider whose auth setting is chatgpt uses it.
func handleAuthentication(invocation *invocation) error {
	ctx, options, presentation := invocation.ctx, invocation.options, invocation.presentation
	// The word names the sign-in method, the value of a provider's auth setting, not a provider.
	if options.Provider != config.AuthChatGPT {
		return exitcode.With(core.ExitUsage, errors.New("login and logout require chatgpt"))
	}
	manager := openaiauth.Manager{Dir: invocation.dataDirectory, Store: invocation.store, Port: options.Port}
	remoteMode := options.NoBrowser || os.Getenv("SSH_CONNECTION") != ""
	if remoteMode && options.Command == "login" {
		manager.Paste = readCallbackFromTerminal
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	var err error
	if options.Command == "logout" {
		err = manager.Logout(ctx)
	} else {
		err = manager.Login(ctx, func(profiles []openaiauth.Profile) (string, error) {
			if len(profiles) == 0 {
				return "", nil
			}
			sort.Slice(profiles, func(i, j int) bool { return profiles[i].ClientID < profiles[j].ClientID })
			terminal, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
			if err != nil {
				return "", errors.New("choose a ChatGPT account from a terminal")
			}
			// The operation's result is already determined; closing this handle is cleanup only.
			defer func() { _ = terminal.Close() }()
			output.Line(terminal, "0: Sign in with another account")
			for index, profile := range profiles {
				output.Line(terminal, fmt.Sprintf("%d: %s (%s)", index+1, profile.Email, profile.Subject))
			}
			if err := output.Write(terminal, "Account number: "); err != nil {
				return "", err
			}
			line, err := bufio.NewReader(terminal).ReadString('\n')
			if err != nil {
				return "", err
			}
			choice, err := strconv.Atoi(strings.TrimSpace(line))
			if err != nil || choice < 0 || choice > len(profiles) {
				return "", errors.New("invalid account choice")
			}
			if choice == 0 {
				return "", nil
			}
			return profiles[choice-1].ClientID, nil
		}, func(url string) error {
			message := "Sign in with ChatGPT and allow ChatGPT plan usage, so models of the chatgpt provider run on your plan. uio cannot see your ChatGPT conversations.\nOpen in your browser: " + url
			if remoteMode {
				message += "\nAfter signing in, either forward the localhost callback port with ssh -L or paste the final callback URL below and press Enter:"
			}
			if err := presentation.Instruct(message); err != nil {
				return err
			}
			if remoteMode {
				return nil
			}
			openerCommand := exec.CommandContext(ctx, "open", url)
			openerCommand.Stdout = nil
			openerCommand.Stderr = nil
			// The URL is printed above, so users can open it manually if the desktop opener fails.
			_ = openerCommand.Run()
			return nil
		})
	}
	if err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	result := struct {
		Provider string  `json:"provider"`
		SignedIn bool    `json:"signed_in"`
		Account  *string `json:"account"`
	}{Provider: options.Provider, SignedIn: options.Command != "logout"}
	done := "uio: Signed out of " + options.Provider + "."
	if result.SignedIn {
		done = "uio: Signed in to " + options.Provider + " with ChatGPT"
		// The account is named so a user with several ChatGPT accounts sees which plan pays; reading it back cannot fail in a way that undoes the sign-in.
		if profile, err := manager.Active(); err == nil && profile.Email != "" {
			done += " as " + profile.Email
			result.Account = &profile.Email
		}
		done += ". Requests with chatgpt/ models count toward your ChatGPT plan's usage: " + openaiauth.UsageURL
	}
	// The sentence goes to stderr in both forms, because it carries the plan usage link a person needs even when a script reads stdout.
	if err := presentation.Line(output.Metadata, done); err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	return invocation.reporter().Write(result, func() error { return nil })
}

// readCallbackFromTerminal reads one line containing a pasted OAuth callback URL from /dev/tty (or stdin when no controlling terminal is open), stopping if ctx ends.
func readCallbackFromTerminal(ctx context.Context) (string, error) {
	source := os.Stdin
	terminal, err := os.OpenFile("/dev/tty", os.O_RDONLY, 0)
	if err == nil {
		source = terminal
		defer func() { _ = terminal.Close() }()
	}
	type readResult struct {
		line string
		err  error
	}
	done := make(chan readResult, 1)
	go func() {
		line, readErr := bufio.NewReader(source).ReadString('\n')
		done <- readResult{line: line, err: readErr}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case result := <-done:
		return result.line, result.err
	}
}
