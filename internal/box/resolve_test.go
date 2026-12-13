package box

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"remote-agents/internal/boxlayout"
	"remote-agents/internal/jsonfile"
	"remote-agents/internal/reaper"
)

const (
	firstID   = "2a18169e-3057-407f-9caf-294623e7c2c4"
	clearedID = "8c6fa374-2dc6-45f0-9bcb-a6f525a9d3ca"
	otherID   = "919d86f5-be95-4317-8e64-e475188b6dba"
)

// listedSessions installs a shpool whose list names the sessions.
func listedSessions(t *testing.T, l boxlayout.Layout, names ...string) {
	t.Helper()
	var entries []string
	for i, n := range names {
		entries = append(entries, `{"name":"`+n+`","started_at_unix_ms":`+strconv.Itoa(i+1)+`,"status":"Attached"}`)
	}
	listing := `{"sessions":[` + strings.Join(entries, ",") + `]}`
	script := "#!/bin/sh\nfor a in \"$@\"; do\n  [ \"$a\" = list ] && { cat <<'EOF'\n" + listing + "\nEOF\nexit 0; }\ndone\nexit 9\n"
	if err := os.MkdirAll(filepath.Dir(l.Shpool()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.Shpool(), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// reported records that session's agent last reported agentSession, as its hooks do.
func reported(t *testing.T, l boxlayout.Layout, session, agentSession string) {
	t.Helper()
	if err := os.MkdirAll(l.ActivityDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := jsonfile.Write(l.HookState(session), reaper.HookState{AgentSession: agentSession}); err != nil {
		t.Fatal(err)
	}
}

func mustResolve(t *testing.T, l boxlayout.Layout, session, want string) {
	t.Helper()
	got, err := Resolve(l, session)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("Resolve(%s) = %s, want %s", session, got, want)
	}
}

func TestResolveFindsTheSessionWhoseAgentMovedToTheResumedID(t *testing.T) {
	l := testLayout(t)
	listedSessions(t, l, "claude-"+otherID, "claude-"+firstID)
	reported(t, l, "claude-"+otherID, otherID)
	reported(t, l, "claude-"+firstID, clearedID)
	mustResolve(t, l, "claude-"+clearedID, "claude-"+firstID)
}

func TestResolveKeepsASessionThatRunsUnderItsOwnName(t *testing.T) {
	l := testLayout(t)
	listedSessions(t, l, "claude-"+firstID)
	reported(t, l, "claude-"+firstID, clearedID)
	mustResolve(t, l, "claude-"+firstID, "claude-"+firstID)
}

func TestResolveKeepsTheNameWhenNoRunningSessionHoldsTheID(t *testing.T) {
	l := testLayout(t)
	listedSessions(t, l, "claude-"+firstID)
	reported(t, l, "claude-"+firstID, firstID)
	mustResolve(t, l, "claude-"+clearedID, "claude-"+clearedID)
}

func TestResolveLooksOnlyAtSessionsOfTheSameAgent(t *testing.T) {
	l := testLayout(t)
	listedSessions(t, l, "codex-"+firstID)
	reported(t, l, "codex-"+firstID, clearedID)
	mustResolve(t, l, "claude-"+clearedID, "claude-"+clearedID)
}

func TestResolveRefusesTwoRunningSessionsReportingTheID(t *testing.T) {
	l := testLayout(t)
	listedSessions(t, l, "claude-"+firstID, "claude-"+otherID)
	reported(t, l, "claude-"+firstID, clearedID)
	reported(t, l, "claude-"+otherID, clearedID)
	if got, err := Resolve(l, "claude-"+clearedID); err == nil {
		t.Fatalf("Resolve = %s, want an error naming both sessions", got)
	}
}
