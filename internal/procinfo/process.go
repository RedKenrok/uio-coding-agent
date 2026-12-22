package procinfo

// Process is the kernel's record of one process. Start is the start time in microseconds, which together with the PID tells a process apart from a later one that reuses the PID.
type Process struct {
	PID     int    `json:"pid"`
	Parent  int    `json:"parent"`
	Session int    `json:"session"`
	Start   int64  `json:"start"`
	Name    string `json:"name"`
	Zombie  bool   `json:"zombie,omitempty"`
}
