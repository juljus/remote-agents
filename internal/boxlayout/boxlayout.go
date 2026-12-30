// Package boxlayout fixes where remote-agents lives on the box, relative to
// the box user's home. box/install.sh creates the same layout.
package boxlayout

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
)

// DefaultName is the production install. Other names, such as the e2e
// suite's, install side by side with their own shpool daemon and sockets.
const DefaultName = "remote-agents"

// ClaudeBinDir is where Claude Code's official installer puts claude.
const ClaudeBinDir = ".local/bin"

const binaryName = "remote-agents-box"

// The name ends up in paths, unit names and a double-quoted remote shell command.
var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

func ValidName(name string) error {
	if !namePattern.MatchString(name) {
		return fmt.Errorf("invalid install name %q: want lowercase letters, digits and dashes", name)
	}
	return nil
}

// BinaryRel is the box binary of install name, relative to the box user's home.
func BinaryRel(name string) string {
	return filepath.Join(".local/share", name, "bin", binaryName)
}

type Layout struct{ Home, Name string }

// FromExecutable finds the install a box binary at exe belongs to. exe has
// its symlinks resolved, as the kernel reports it; home may contain symlinks.
func FromExecutable(home, exe string) (Layout, error) {
	if filepath.Base(exe) != binaryName {
		return Layout{}, fmt.Errorf("%s is not the box binary %s", exe, binaryName)
	}
	l := Layout{Home: home, Name: filepath.Base(filepath.Dir(filepath.Dir(exe)))}
	if err := ValidName(l.Name); err != nil {
		return Layout{}, fmt.Errorf("%s: %w", exe, err)
	}
	resolved, err := filepath.EvalSymlinks(l.Binary())
	if errors.Is(err, fs.ErrNotExist) || (err == nil && resolved != exe) {
		return Layout{}, fmt.Errorf("%s is not installed under %s", exe, filepath.Join(home, ".local/share", l.Name, "bin"))
	}
	if err != nil {
		return Layout{}, err
	}
	return l, nil
}

func (l Layout) share(rel string) string { return filepath.Join(l.Home, ".local/share", l.Name, rel) }
func (l Layout) state(rel string) string { return filepath.Join(l.Home, ".local/state", l.Name, rel) }

func (l Layout) Binary() string                  { return filepath.Join(l.Home, BinaryRel(l.Name)) }
func (l Layout) Shims() string                   { return l.share("shims") }
func (l Layout) HookBin() string                 { return l.share("hookbin") }
func (l Layout) Shpool() string                  { return l.share("bin/shpool") }
func (l Layout) ShpoolConfig() string            { return filepath.Join(l.Home, ".config", l.Name, "shpool.toml") }
func (l Layout) ShpoolSocket() string            { return l.state("shpool.sock") }
func (l Layout) LaptopSocket() string            { return l.state("laptop.sock") }
func (l Layout) EndedDir() string                { return l.state("ended") }
func (l Layout) ClaudeBin() string               { return filepath.Join(l.Home, ClaudeBinDir) }
func (l Layout) EndedMarker(runID string) string { return filepath.Join(l.EndedDir(), runID+".json") }

// The agent session each live run's agent was last seen running.
func (l Layout) RunsDir() string               { return l.state("runs") }
func (l Layout) RunRecord(runID string) string { return filepath.Join(l.RunsDir(), runID+".json") }

// Where a run that resumed a session joined the one already running it, and
// how each session last ended, which such a run looks up.
func (l Layout) JoinedDir() string          { return l.state("joined") }
func (l Layout) Joined(runID string) string { return filepath.Join(l.JoinedDir(), runID+".json") }
func (l Layout) SessionEndsDir() string     { return l.state("session-ends") }
func (l Layout) SessionEnd(session string) string {
	return filepath.Join(l.SessionEndsDir(), session+".json")
}

// When each session was last lost by a launcher stopped from outside.
func (l Layout) LostDir() string            { return l.state("lost") }
func (l Layout) Lost(session string) string { return filepath.Join(l.LostDir(), session+".json") }

// Why a session's Claude was ended for resuming an agent session another
// session runs, until its launcher tells the terminal.
func (l Layout) HeldResumesDir() string { return l.state("held-resumes") }
func (l Layout) HeldResume(session string) string {
	return filepath.Join(l.HeldResumesDir(), session+".json")
}

// The latest connection attempt that claimed each session, and the lock that
// orders the claims.
func (l Layout) AttachmentsDir() string  { return l.state("attachments") }
func (l Layout) AttachmentsLock() string { return l.state("attachments.lock") }
func (l Layout) Attachment(session string) string {
	return filepath.Join(l.AttachmentsDir(), session+".json")
}

// PastedDir holds the laptop image files pasted into sessions, by content
// hash; PastedLock orders the stores into it.
func (l Layout) PastedDir() string  { return l.state("pasted") }
func (l Layout) PastedLock() string { return l.state("pasted.lock") }

// SessionPastesDir holds each session's own copies of the laptop files
// pasted into it, which go back to the laptop when the agent changes them.
func (l Layout) SessionPastesDir() string { return l.state("session-pastes") }

// SessionSavesDir holds a record per laptop file each session saved a box
// file to, whose later changes go to it.
func (l Layout) SessionSavesDir() string { return l.state("session-saves") }

// WriteBackLock is held by the one link holder that sends the copies back.
func (l Layout) WriteBackLock() string { return l.state("write-back.lock") }

// SoundDir holds what session's sound server needs while it runs. Its name is
// a hash, as a socket's path has little over 100 bytes.
func (l Layout) SoundDir(session string) string {
	sum := sha256.Sum256([]byte(session))
	return l.state(filepath.Join("sound", hex.EncodeToString(sum[:8])))
}
func (l Layout) SoundSocket(session string) string { return filepath.Join(l.SoundDir(session), "sock") }

// Keyboard is where the terminal attached to session takes keys held by the
// box; named like SoundDir's.
func (l Layout) Keyboard(session string) string {
	return l.state(filepath.Join("keyboards", filepath.Base(l.SoundDir(session))))
}

// The reaper's files: hook reports and the launcher's status per shpool
// session, records of reaped agent sessions, its log and its config.
func (l Layout) ActivityDir() string { return l.state("activity") }
func (l Layout) HookState(session string) string {
	return filepath.Join(l.ActivityDir(), session+".hooks.json")
}
func (l Layout) Status(session string) string {
	return filepath.Join(l.ActivityDir(), session+".status.json")
}

// Undelivered keeps the session's last hook that the laptop has yet to get.
func (l Layout) Undelivered(session string) string {
	return filepath.Join(l.ActivityDir(), session+".undelivered.json")
}
func (l Layout) ReapedDir() string { return l.state("reaped") }
func (l Layout) Reaped(agentSession string) string {
	return filepath.Join(l.ReapedDir(), agentSession+".json")
}
func (l Layout) ReapedSessionsDir() string { return l.state("reaped-sessions") }
func (l Layout) ReapedSession(session string) string {
	return filepath.Join(l.ReapedSessionsDir(), session+".json")
}
func (l Layout) ReaperLog() string    { return l.state("reaper.log") }
func (l Layout) ReaperConfig() string { return filepath.Join(l.Home, ".config", l.Name, "reaper.toml") }

// AccountsDir is the vault of the named logins of one agent kind, such as claude.
func (l Layout) AccountsDir(kind string) string {
	return filepath.Join(l.Home, ".config", l.Name, "accounts", kind)
}

// AccountsConfig is where account commands find Claude Code's login.
func (l Layout) AccountsConfig() string {
	return filepath.Join(l.Home, ".config", l.Name, "accounts.toml")
}

// SessionConfig is how the box runs each session.
func (l Layout) SessionConfig() string {
	return filepath.Join(l.Home, ".config", l.Name, "session.toml")
}

// ShpoolService is the systemd user unit box/install.sh installs for the shpool daemon.
func (l Layout) ShpoolService() string { return l.Name + "-shpool.service" }

// SessionScope is the systemd scope that one start of session runs in;
// instance tells it from the scopes of the session's earlier starts.
func (l Layout) SessionScope(session, instance string) string {
	return l.Name + "-" + session + "-" + instance + ".scope"
}
