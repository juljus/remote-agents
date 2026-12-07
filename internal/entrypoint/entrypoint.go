// Package entrypoint names the laptop commands that run an agent on the box:
// r<agent>, a symlink to the remote-agents binary, so rclaude runs claude there.
//
// A command name may end in @<profile> to use another box: rclaude@home and
// remote-agents@home use the profile "home", with its own config, link daemon
// and state. Without a suffix the command uses the default profile.
package entrypoint

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// Binary is the remote-agents binary's own name, which runs subcommands instead.
const Binary = "remote-agents"

// profileSep separates a command's name from its profile.
const profileSep = "@"

var profilePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// ValidProfile reports an error for a profile name that is not [a-z0-9][a-z0-9-]*.
// The empty name is the default profile and is valid.
func ValidProfile(profile string) error {
	if profile == "" || profilePattern.MatchString(profile) {
		return nil
	}
	return fmt.Errorf("invalid profile %q: use lower-case letters, digits and -", profile)
}

// Name is the laptop command that runs the agent in the default profile.
func Name(agent string) string { return "r" + agent }

// NameIn is the laptop command that runs the agent in the profile.
func NameIn(agent, profile string) string { return withProfile(Name(agent), profile) }

// BinaryIn is the remote-agents command of the profile.
func BinaryIn(profile string) string { return withProfile(Binary, profile) }

func withProfile(name, profile string) string {
	if profile == "" {
		return name
	}
	return name + profileSep + profile
}

// Parse reads the agent and the profile an invocation names through its
// argv[0]. The agent is empty for the remote-agents binary itself.
func Parse(argv0 string) (agent, profile string, err error) {
	base := filepath.Base(argv0)
	if i := strings.LastIndex(base, profileSep); i >= 0 {
		base, profile = base[:i], base[i+len(profileSep):]
		if profile == "" {
			return "", "", fmt.Errorf("%s: empty profile after %s", argv0, profileSep)
		}
		if err := ValidProfile(profile); err != nil {
			return "", "", err
		}
	}
	if base == Binary {
		return "", profile, nil
	}
	agent, ok := strings.CutPrefix(base, "r")
	if !ok || agent == "" {
		return "", profile, nil
	}
	return agent, profile, nil
}

// Agent reads the agent an invocation names through its argv[0], ignoring
// any profile.
func Agent(argv0 string) (string, bool) {
	agent, _, err := Parse(argv0)
	return agent, err == nil && agent != ""
}
