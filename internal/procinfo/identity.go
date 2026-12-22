package procinfo

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

var (
	bootIDMutex  sync.Mutex
	cachedBootID string
)

// BootID returns the identifier of the current boot, cached for the lifetime of this process because a boot ID never changes while the machine runs.
func BootID() (string, error) {
	bootIDMutex.Lock()
	defer bootIDMutex.Unlock()
	if cachedBootID != "" {
		return cachedBootID, nil
	}
	id, err := readBootID()
	if err != nil {
		return "", err
	}
	cachedBootID = id
	return cachedBootID, nil
}

// Identity names one process run without ambiguity. It is the same type as core.ProcessIdentity, so a lease owner and a supervised command store one JSON shape.
type Identity = core.ProcessIdentity

// Route says which shell conversation an invocation belongs to. Key names the conversation. Owner is the shell that owns it when one was found and no explicit UIO_SHELL_KEY replaced it. Agent is true when an agent's tool may have started the invocation, which storage then verifies. Claimed is true when the tool said so through UIO_PARENT, so a failed verification is a refusal rather than a person.
type Route struct {
	Key     string
	Owner   *Identity
	Agent   bool
	Claimed bool
}

// Self returns the identity of the calling process.
func Self() (Identity, error) {
	bootID, err := BootID()
	if err != nil {
		return Identity{}, err
	}
	process, err := Inspect(os.Getpid())
	return Identity{Boot: bootID, PID: process.PID, Start: process.Start}, err
}

// Alive reports whether the process behind id is still running. It distinguishes a missing owner from an inaccessible owner, because guessing on permission errors could steal a live lease.
func Alive(id Identity) (bool, error) {
	if id.PID <= 0 || id.Start <= 0 || id.Boot == "" {
		return false, errors.New("invalid process identity")
	}
	bootID, err := BootID()
	if err != nil {
		return false, err
	}
	if bootID != id.Boot {
		return false, nil
	}
	process, err := Inspect(id.PID)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ESRCH) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return process.Start == id.Start && !process.Zombie, nil
}

// InGroup reports whether the process behind id is alive and a member of the given process group.
func InGroup(id Identity, group int) bool {
	if alive, err := Alive(id); err != nil || !alive {
		return false
	}
	current, err := unix.Getpgid(id.PID)
	return err == nil && current == group
}

// RoutingEvidence is the outcome of the routing probe together with the facts behind it. Reason names the step that decided the outcome, so doctor can explain a failure.
type RoutingEvidence struct {
	Route Route
	// Shell is the owning shell the walk found, kept for doctor also when UIO_SHELL_KEY replaces it as the route's identity.
	Shell     *Identity
	OwnerName string
	Ancestors int
	Reason    string
}

// ProbeRouting identifies the shell that owns this invocation and whether an agent's tool started it. Every command routes by it and doctor reports it, from one probe per process.
func ProbeRouting() (RoutingEvidence, error) {
	executable, err := os.Executable()
	if err != nil {
		return RoutingEvidence{Reason: "executable_unverifiable"}, err
	}
	return probeRouting(BootID, Inspect, os.Getpid(), filepath.Base(executable), os.Getenv("UIO_SHELL_KEY"), os.Getenv("UIO_PARENT") != "")
}

// probeRouting walks from the invocation up through its ancestors to find the owning shell. The same bounded probe supplies routing and diagnostic evidence, so doctor cannot certify a weaker identity.
//
// The boot reader and the process inspector are parameters so tests can supply a fake process tree. An explicit shellKey overrides the key derived from the owning shell.
func probeRouting(readBootID func() (string, error), inspectProcess func(int) (Process, error), selfPID int, executableName, shellKey string, invokedByAgent bool) (RoutingEvidence, error) {
	evidence := RoutingEvidence{Route: Route{Agent: invokedByAgent, Claimed: invokedByAgent}, Reason: "boot_unverifiable"}
	bootID, err := readBootID()
	if err != nil {
		return evidence, err
	}
	if bootID == "" {
		return evidence, errors.New("empty boot identity")
	}
	evidence.Reason = "invocation_unverifiable"
	self, err := inspectProcess(selfPID)
	if err != nil {
		return evidence, err
	}
	if self.PID <= 0 || self.Start <= 0 || self.Session <= 0 {
		return evidence, errors.New("invalid invocation identity")
	}
	seen := map[int]bool{}
	for pid := self.Parent; pid > 0; {
		if seen[pid] {
			evidence.Reason = "ancestry_cycle"
			return evidence, errors.New("ancestry cycle")
		}
		if evidence.Ancestors >= 256 {
			evidence.Reason = "ancestry_limit"
			return evidence, errors.New("ancestry exceeds 256 processes")
		}
		seen[pid] = true
		evidence.Ancestors++
		evidence.Reason = "ancestor_unverifiable"
		ancestor, err := inspectProcess(pid)
		if Hidden(err) {
			// Under hidepid the processes of other users, such as sshd or login, cannot be inspected. The user's own shell and any uio run are the user's processes, so the walk has already passed them.
			break
		}
		if err != nil {
			return evidence, fmt.Errorf("inspect ancestor %d: %w", pid, err)
		}
		if ancestor.PID != pid || ancestor.Start <= 0 {
			return evidence, errors.New("invalid ancestor identity")
		}
		candidate := strings.TrimPrefix(ancestor.Name, "-")
		// A name is only a hint: storage then looks for an open run or tool supervisor among the ancestors, and a person whose editor or wrapper script carries the name is not refused. Kernel command names may be truncated; renamed binaries still identify their helpers.
		if candidate == "uio" || strings.HasPrefix(candidate, "uio-") || candidate == executableName || candidate == executableName[:min(len(executableName), 15)] {
			evidence.Route.Agent = true
		}
		if ancestor.Session != self.Session {
			break
		}
		switch candidate {
		case "zsh", "bash", "fish", "sh", "ash", "busybox", "dash", "ksh", "mksh", "nu", "csh", "tcsh", "pwsh", "elvish", "xonsh":
			if ancestor.Zombie {
				return evidence, errors.New("owning shell is a zombie")
			}
			owner := Identity{Boot: bootID, PID: ancestor.PID, Start: ancestor.Start}
			evidence.Route.Owner = &owner
			evidence.OwnerName = candidate
			evidence.Route.Key = fmt.Sprintf("%s:%d:%d", bootID, ancestor.PID, ancestor.Start)
		}
		pid = ancestor.Parent
	}
	evidence.Reason = "no_shell"
	if owner := evidence.Route.Owner; owner != nil {
		// Inspecting the owner again catches a shell that exited or was replaced while the ancestors were walked.
		current, err := inspectProcess(owner.PID)
		if err != nil {
			evidence.Reason = "owner_unverifiable"
			return evidence, err
		}
		if current.PID != owner.PID || current.Start != owner.Start || current.Session != self.Session || current.Zombie {
			evidence.Reason = "owner_changed"
			return evidence, errors.New("owning shell identity changed during inspection")
		}
		evidence.Reason = "automatic"
	}
	evidence.Shell = evidence.Route.Owner
	if shellKey != "" {
		// An explicit key is the identity. Integrations start each invocation in its own short-lived process, so the shell the walk found exits soon after, and retention must not end the attachment with it.
		evidence.Route.Key, evidence.Route.Owner = shellKey, nil
	}
	return evidence, nil
}

// Hidden reports whether inspecting a process failed because the process is gone or belongs to another user that /proc hides (hidepid). The ancestry walks treat it as their end instead of a failure.
func Hidden(err error) bool {
	return errors.Is(err, os.ErrPermission) || errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ESRCH) || errors.Is(err, unix.EACCES)
}
