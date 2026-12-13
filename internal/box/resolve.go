package box

import (
	"fmt"
	"strings"

	"remote-agents/internal/boxlayout"
	"remote-agents/internal/reaper"
	"remote-agents/internal/spec"
)

// Resolve names the running session that a resume of session continues.
// Session is <agent>-<agent session>, but a box session keeps the name it
// started with while its agent moves to new agent sessions, as Claude does
// at /clear. So when no session runs under that name, the one whose hooks
// last reported the agent session is the one to attach; with none, the name
// stands and a launch resumes the agent session.
func Resolve(l boxlayout.Layout, session string) (string, error) {
	agent, err := spec.AgentOf(session)
	if err != nil {
		return "", err
	}
	agentSession := strings.TrimPrefix(session, agent+"-")
	sessions, err := listSessions(l)
	if err != nil {
		return "", err
	}
	var holders []string
	for _, s := range sessions {
		if s.Name == session {
			return session, nil
		}
		if a, err := spec.AgentOf(s.Name); err != nil || a != agent {
			continue
		}
		hooks, err := reaper.ReadHookState(l.HookState(s.Name))
		if err != nil {
			return "", err
		}
		if hooks.AgentSession == agentSession {
			holders = append(holders, s.Name)
		}
	}
	switch len(holders) {
	case 0:
		return session, nil
	case 1:
		return holders[0], nil
	}
	return "", fmt.Errorf("sessions %s all report agent session %s", strings.Join(holders, ", "), agentSession)
}
