package procinfo

// System answers process questions about the running host. Packages that record process identities take it as a value, so tests can replace the operating system with a fake.
type System struct{}

// Self returns the identity of the calling process.
func (System) Self() (Identity, error) { return Self() }

// Alive reports whether the process behind an identity is still running.
func (System) Alive(id Identity) (bool, error) { return Alive(id) }

// BootID returns the identifier of the current operating system boot.
func (System) BootID() (string, error) { return BootID() }

// Inspect reads the kernel's record of one process.
func (System) Inspect(pid int) (Process, error) { return Inspect(pid) }
