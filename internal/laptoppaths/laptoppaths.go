// Package laptoppaths fixes where the laptop side keeps its socket and logs.
package laptoppaths

import (
	"fmt"
	"os"
	"path/filepath"
)

type Paths struct {
	StateDir string
	LogDir   string
}

// Default is the default profile's paths.
func Default() (Paths, error) { return ForProfile("") }

// ForProfile is a profile's paths: the default profile's dirs are named
// remote-agents, another profile's remote-agents-<profile>.
func ForProfile(profile string) (Paths, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Paths{}, fmt.Errorf("resolving home directory: %w", err)
	}
	name := "remote-agents"
	if profile != "" {
		name += "-" + profile
	}
	return Paths{
		StateDir: filepath.Join(home, ".local", "state", name),
		LogDir:   filepath.Join(home, "Library", "Logs", name),
	}, nil
}

// ControlSocket is where session wrappers reach the link daemon.
func (p Paths) ControlSocket() string { return filepath.Join(p.StateDir, "control.sock") }

// PastedRecords is where the wrappers record the files pasted into each
// session, which the link daemon lets the box write back.
func (p Paths) PastedRecords() string { return filepath.Join(p.StateDir, "pasted") }

// SessionLog collects what session wrappers cannot show over the agent's screen.
func (p Paths) SessionLog() string { return filepath.Join(p.LogDir, "sessions.log") }
