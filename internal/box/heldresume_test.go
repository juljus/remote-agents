package box

import (
	"bytes"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"remote-agents/internal/boxlayout"
	"remote-agents/internal/reaper"
)

// hookProcs: the hook (30) runs under a shell (20) under Claude (10), under the launcher (5).
var hookProcs = fstest.MapFS{
	"5/stat":     &fstest.MapFile{Data: []byte("5 (remote-agents-) S 1 0 1 " + strings.Repeat("0 ", 11) + "20 0 1 0 100")},
	"5/cmdline":  &fstest.MapFile{},
	"10/stat":    &fstest.MapFile{Data: []byte("10 (claude) S 5 0 1 " + strings.Repeat("0 ", 11) + "20 0 1 0 100")},
	"10/cmdline": &fstest.MapFile{},
	"20/stat":    &fstest.MapFile{Data: []byte("20 (sh) S 10 0 1 " + strings.Repeat("0 ", 11) + "20 0 1 0 100")},
	"20/cmdline": &fstest.MapFile{},
	"30/stat":    &fstest.MapFile{Data: []byte("30 (remote-agents-) S 20 0 1 " + strings.Repeat("0 ", 11) + "20 0 1 0 100")},
	"30/cmdline": &fstest.MapFile{},
}

type stops struct{ pids []int }

func (s *stops) guard(t *testing.T) *ResumeGuard {
	t.Helper()
	dir := t.TempDir()
	register(t, dir, 10, clearedID, "100")
	return &ResumeGuard{Proc: hookProcs, ClaudeDir: dir, Self: 30, Stop: func(pid int) error { s.pids = append(s.pids, pid); return nil }}
}

func startPayload(source, id string) string {
	return `{"hook_event_name":"SessionStart","source":"` + source + `","session_id":"` + id + `","transcript_path":"/t.jsonl"}`
}

func runActivity(t *testing.T, l boxlayout.Layout, session, payload string, g *ResumeGuard) {
	t.Helper()
	env := map[string]string{SessionEnvVar: session}
	if err := RecordActivity(l, func(k string) string { return env[k] }, strings.NewReader(payload), time.UnixMilli(5), g); err != nil {
		t.Fatal(err)
	}
}

func TestAResumeOfAnAgentSessionAnotherSessionRunsEndsItsClaude(t *testing.T) {
	l := testLayout(t)
	newcomer := "claude-" + otherID
	listedSessions(t, l, "claude-"+firstID, newcomer)
	reported(t, l, "claude-"+firstID, clearedID)
	reported(t, l, newcomer, otherID)
	var s stops
	runActivity(t, l, newcomer, startPayload("resume", clearedID), s.guard(t))
	if len(s.pids) != 1 || s.pids[0] != 10 {
		t.Fatalf("stopped %v, want Claude, pid 10", s.pids)
	}
	// The session keeps reporting what it ran before, so a resume of the id still finds one holder.
	if h, err := reaper.ReadHookState(l.HookState(newcomer)); err != nil || h.AgentSession != otherID {
		t.Fatalf("newcomer's hook state %+v, %v; want it left at %s", h, err, otherID)
	}
	var out bytes.Buffer
	if err := reportHeldResume(l, newcomer, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), clearedID) || !strings.Contains(out.String(), "claude-"+firstID) {
		t.Fatalf("report %q, want the agent session and the session running it", out.String())
	}
	out.Reset()
	if err := reportHeldResume(l, newcomer, &out); err != nil || out.Len() != 0 {
		t.Fatalf("second report %q, %v; want it told once", out.String(), err)
	}
}

func TestAResumeOfAnAgentSessionNobodyRunsGoesOn(t *testing.T) {
	l := testLayout(t)
	session := "claude-" + otherID
	listedSessions(t, l, "claude-"+firstID, session)
	reported(t, l, "claude-"+firstID, firstID)
	var s stops
	runActivity(t, l, session, startPayload("resume", clearedID), s.guard(t))
	if len(s.pids) != 0 {
		t.Fatalf("stopped %v, want none", s.pids)
	}
	if h, err := reaper.ReadHookState(l.HookState(session)); err != nil || h.AgentSession != clearedID {
		t.Fatalf("hook state %+v, %v; want %s", h, err, clearedID)
	}
}

func TestOnlyAResumeIsCheckedForAnotherHolder(t *testing.T) {
	l := testLayout(t)
	session := "claude-" + otherID
	listedSessions(t, l, "claude-"+firstID, session)
	reported(t, l, "claude-"+firstID, clearedID)
	var s stops
	for _, source := range []string{"startup", "clear", "compact"} {
		runActivity(t, l, session, startPayload(source, clearedID), s.guard(t))
	}
	if len(s.pids) != 0 {
		t.Fatalf("stopped %v, want none", s.pids)
	}
}

func TestAResumeOfItsOwnAgentSessionGoesOn(t *testing.T) {
	l := testLayout(t)
	session := "claude-" + firstID
	listedSessions(t, l, session)
	reported(t, l, session, firstID)
	var s stops
	runActivity(t, l, session, startPayload("resume", firstID), s.guard(t))
	if len(s.pids) != 0 {
		t.Fatalf("stopped %v, want none", s.pids)
	}
}

func TestWithoutAGuardTheHookOnlyRecords(t *testing.T) {
	l := testLayout(t)
	session := "codex-" + otherID
	listedSessions(t, l, "codex-"+firstID, session)
	reported(t, l, "codex-"+firstID, clearedID)
	runActivity(t, l, session, startPayload("resume", clearedID), nil)
	if h, err := reaper.ReadHookState(l.HookState(session)); err != nil || h.AgentSession != clearedID {
		t.Fatalf("hook state %+v, %v; want %s", h, err, clearedID)
	}
}

func TestLaunchSaysWhyTheGuardEndedItsAgent(t *testing.T) {
	l := testLayout(t)
	s := sessionSpec(t.TempDir(), "/bin/sh", "-c", "exit 0")
	note := `mkdir -p '` + l.HeldResumesDir() + `' && printf '{"agent_session":"` + clearedID + `","holder":"claude-` + firstID + `"}' > '` + l.HeldResume(s.Session) + `'; kill -TERM $$`
	s.Argv = []string{"/bin/sh", "-c", note}
	_, out := launch(t, l, s)
	if !strings.Contains(out, "ended this Claude") || !strings.Contains(out, "claude-"+firstID) {
		t.Fatalf("launch output %q, want why its agent was ended", out)
	}
}
