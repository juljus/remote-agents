package box

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"syscall"

	"remote-agents/internal/boxlayout"
	"remote-agents/internal/jsonfile"
	"remote-agents/internal/reaper"
	"remote-agents/internal/spec"
)

// ResumeGuard keeps two Claudes from running one agent session, which they
// would both write to one transcript. A launch that resumes a session by its
// id waits for its holder to release it (awaitRelease), but Claude also
// resumes from inside, with /resume, --continue and its picker; its
// SessionStart hook is the first the box hears of those. The hook cannot
// refuse the resume, so the guard ends that Claude.
type ResumeGuard struct {
	// Proc is /proc; ClaudeDir is where each running Claude registers as <pid>.json.
	Proc      fs.FS
	ClaudeDir string
	// Self is the hook's own pid, run below its Claude.
	Self int
	// Stop ends the Claude with pid.
	Stop func(pid int) error
}

// heldResume is why a session's Claude was ended.
type heldResume struct {
	AgentSession string `json:"agent_session"`
	Holder       string `json:"holder"`
}

// refuse ends the hook's Claude when payload starts a resume of an agent
// session another running session of the agent reports, and reports whether
// it did.
func (g *ResumeGuard) refuse(l boxlayout.Layout, session string, payload []byte) (bool, error) {
	var p struct {
		Event     string `json:"hook_event_name"`
		Source    string `json:"source"`
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return false, fmt.Errorf("reading hook payload: %w", err)
	}
	if p.Event != "SessionStart" || p.Source != "resume" {
		return false, nil
	}
	agent, err := spec.AgentOf(session)
	if err != nil {
		return false, err
	}
	sessions, err := listSessions(l)
	if err != nil {
		return false, err
	}
	holders, err := reportingSessions(l, sessions, agent, p.SessionID, session)
	if err != nil || len(holders) == 0 {
		return false, err
	}
	claude, err := g.ownClaude()
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(l.HeldResumesDir(), 0o700); err != nil {
		return false, fmt.Errorf("creating held-resumes dir: %w", err)
	}
	if err := jsonfile.Write(l.HeldResume(session), heldResume{AgentSession: p.SessionID, Holder: holders[0]}); err != nil {
		return false, err
	}
	sessionLog(l, session, os.Stderr)("ending its Claude, pid %d: it resumed agent session %s, which %s runs", claude, p.SessionID, holders[0])
	if err := g.Stop(claude); err != nil {
		return false, fmt.Errorf("ending Claude pid %d: %w", claude, err)
	}
	return true, nil
}

// ownClaude is the nearest ancestor of the hook that registered as a running Claude.
func (g *ResumeGuard) ownClaude() (int, error) {
	procs, err := reaper.ReadProcs(g.Proc)
	if err != nil {
		return 0, err
	}
	parent := map[int]int{}
	for _, p := range procs {
		parent[p.PID] = p.PPID
	}
	for pid := parent[g.Self]; pid > 1; pid = parent[pid] {
		_, err := os.Stat(filepath.Join(g.ClaudeDir, strconv.Itoa(pid)+".json"))
		if err == nil {
			return pid, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return 0, fmt.Errorf("checking for Claude pid %d: %w", pid, err)
		}
	}
	return 0, fmt.Errorf("no registered Claude above hook pid %d", g.Self)
}

// reportHeldResume tells w, once, why the session's Claude was ended, if it was.
func reportHeldResume(l boxlayout.Layout, session string, w io.Writer) error {
	var h heldResume
	found, err := jsonfile.Read(l.HeldResume(session), &h)
	if err != nil || !found {
		return err
	}
	fmt.Fprintf(w, "\x1b[2m[remote-agents] ended this Claude: it resumed session %s, which %s already runs\x1b[0m\n", h.AgentSession, h.Holder)
	if err := os.Remove(l.HeldResume(session)); err != nil {
		return fmt.Errorf("forgetting the held resume of %s: %w", session, err)
	}
	return nil
}

// NewClaudeResumeGuard guards the hooks of the Claude the box runs with env.
func NewClaudeResumeGuard(l boxlayout.Layout, env []string) *ResumeGuard {
	return &ResumeGuard{
		Proc: os.DirFS("/proc"), ClaudeDir: claudeSessionsDir(l, env), Self: os.Getpid(),
		Stop: func(pid int) error { return syscall.Kill(pid, syscall.SIGTERM) },
	}
}
