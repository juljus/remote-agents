package box

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"remote-agents/internal/boxlayout"
)

const resumedID = "aaaaaaaa-1111-4222-8333-444444444444"

// cmux065Settings is the shape of cmux 0.65's Claude hooks, trimmed.
const cmux065Settings = `{"hooks":{` +
	`"SessionStart":[{"matcher":"","hooks":[{"command":"\"${CMUX_CLAUDE_HOOK_CMUX_BIN:-cmux}\" hooks enqueue claude session-start","timeout":5,"type":"command"}]},` +
	`{"matcher":"","hooks":[{"async":true,"asyncRewake":true,"command":"\"${CMUX_CLAUDE_HOOK_CMUX_BIN:-cmux}\" hooks claude inbox-wait","timeout":86400,"type":"command"}]}],` +
	`"Stop":[{"matcher":"","hooks":[{"command":"\"${CMUX_CLAUDE_HOOK_CMUX_BIN:-cmux}\" hooks enqueue claude stop","timeout":5,"type":"command"}]},` +
	`{"matcher":"","hooks":[{"command":"\"${CMUX_CLAUDE_HOOK_CMUX_BIN:-cmux}\" hooks enqueue claude feed","timeout":5,"type":"command"}]},` +
	`{"matcher":"","hooks":[{"async":true,"command":"\"${CMUX_CLAUDE_HOOK_CMUX_BIN:-cmux}\" hooks claude auto-name","timeout":120,"type":"command"}]}]}}`

type parsedHook struct {
	Command string
	Timeout int
	Async   bool
}

func settingsHooks(t *testing.T, settings string) map[string][]parsedHook {
	t.Helper()
	var s struct {
		Hooks map[string][]struct{ Hooks []parsedHook }
	}
	if err := json.Unmarshal([]byte(settings), &s); err != nil {
		t.Fatal(err)
	}
	out := map[string][]parsedHook{}
	for event, matchers := range s.Hooks {
		for _, m := range matchers {
			out[event] = append(out[event], m.Hooks...)
		}
	}
	return out
}

func TestResumeWrapsCmuxSessionStartWithItsStop(t *testing.T) {
	l := boxlayout.Layout{Home: "/home/agent", Name: "remote-agents-e2e"}
	argv, err := withActivityHooks(l, []string{"claude", "--settings", cmux065Settings, "--resume", resumedID}, "/home/agent/work", resumedID)
	if err != nil {
		t.Fatal(err)
	}
	hooks := settingsHooks(t, argv[2])
	start := hooks["SessionStart"][0]
	want := "'/home/agent/.local/share/remote-agents-e2e/bin/remote-agents-box' resumed-start '" + resumedID + "' " +
		`'"${CMUX_CLAUDE_HOOK_CMUX_BIN:-cmux}" hooks enqueue claude session-start' ` +
		`'"${CMUX_CLAUDE_HOOK_CMUX_BIN:-cmux}" hooks enqueue claude stop'`
	if start.Command != want {
		t.Fatalf("SessionStart command = %s\nwant %s", start.Command, want)
	}
	if start.Timeout != 10 {
		t.Fatalf("SessionStart timeout = %d, want its own 5 and the Stop hook's 5", start.Timeout)
	}
	// The async inbox wait, the box's activity hook and every Stop hook stay.
	if got := hooks["SessionStart"][1].Command; !strings.HasSuffix(got, "hooks claude inbox-wait") {
		t.Fatalf("second SessionStart hook = %s", got)
	}
	if got := hooks["SessionStart"][2].Command; got != activityCommand {
		t.Fatalf("third SessionStart hook = %s", got)
	}
	if got := hooks["Stop"][0].Command; got != `"${CMUX_CLAUDE_HOOK_CMUX_BIN:-cmux}" hooks enqueue claude stop` {
		t.Fatalf("Stop hook = %s", got)
	}
}

func TestNoResumeOrNoCmuxLeavesSessionStart(t *testing.T) {
	l := boxlayout.Layout{Home: "/home/agent", Name: "remote-agents-e2e"}
	for name, tc := range map[string]struct{ settings, resumed string }{
		"not resumed by the box": {cmux065Settings, ""},
		"no cmux Stop hook":      {`{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"cmux hooks claude session-start"}]}]}}`, resumedID},
	} {
		t.Run(name, func(t *testing.T) {
			argv, err := withActivityHooks(l, []string{"claude", "--settings", tc.settings}, "/home/agent/work", tc.resumed)
			if err != nil {
				t.Fatal(err)
			}
			if got := settingsHooks(t, argv[2])["SessionStart"][0].Command; strings.Contains(got, "resumed-start") {
				t.Fatalf("SessionStart command = %s", got)
			}
		})
	}
}

// writeHook writes a hook script that appends its name and stdin to log.
func writeHook(t *testing.T, dir, name, log string, code int) string {
	t.Helper()
	path := filepath.Join(dir, name)
	script := "#!/bin/sh\n{ printf '%s ' " + name + "; cat; echo; } >> '" + log + "'\necho '{\"from\":\"" + name + "\"}'\nexit " + string(rune('0'+code)) + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeTranscript(t *testing.T, dir string, lines ...string) string {
	t.Helper()
	path := filepath.Join(dir, resumedID+".jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func sessionStartPayload(source, id, transcript string) string {
	return `{"hook_event_name":"SessionStart","source":"` + source + `","session_id":"` + id + `","transcript_path":"` + transcript + `","cwd":"/home/agent/work"}`
}

func TestResumedStartSendsStopAfterSessionStart(t *testing.T) {
	dir := t.TempDir()
	l := boxlayout.Layout{Home: dir, Name: "ra"}
	log := filepath.Join(dir, "calls.log")
	start := writeHook(t, dir, "start", log, 3)
	stop := writeHook(t, dir, "stop", log, 0)
	transcript := writeTranscript(t, dir,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"older"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"Done: tests pass."},{"type":"tool_use","name":"x"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"y"}]}}`,
		`{"type":"system","subtype":"turn_duration"}`,
	)
	var stdout, stderr bytes.Buffer
	code := ResumedStart(l, resumedID, start, []string{stop}, strings.NewReader(sessionStartPayload("resume", resumedID, transcript)), &stdout, &stderr)
	if code != 3 {
		t.Fatalf("exit = %d, want the SessionStart hook's 3", code)
	}
	if got := strings.TrimSpace(stdout.String()); got != `{"from":"start"}` {
		t.Fatalf("stdout = %q, want only the SessionStart hook's", got)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	calls := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(calls) != 2 || !strings.HasPrefix(calls[0], "start ") || !strings.HasPrefix(calls[1], "stop ") {
		t.Fatalf("calls = %q, want start then stop", calls)
	}
	var p map[string]any
	if err := json.Unmarshal([]byte(strings.TrimPrefix(calls[1], "stop ")), &p); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"hook_event_name": "Stop", "session_id": resumedID, "transcript_path": transcript,
		"cwd": "/home/agent/work", "stop_hook_active": false, "last_assistant_message": "Done: tests pass."}
	for k, v := range want {
		if p[k] != v {
			t.Fatalf("Stop payload %s = %v, want %v (payload %v)", k, p[k], v, p)
		}
	}
}

func TestResumedStartSendsNoStopOtherwise(t *testing.T) {
	for name, payload := range map[string]string{
		"clear":            sessionStartPayload("clear", resumedID, ""),
		"compact":          sessionStartPayload("compact", resumedID, ""),
		"another session":  sessionStartPayload("resume", "bbbbbbbb-1111-4222-8333-444444444444", ""),
		"not SessionStart": `{"hook_event_name":"Stop","session_id":"` + resumedID + `"}`,
		"not JSON":         `nope`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			l := boxlayout.Layout{Home: dir, Name: "ra"}
			log := filepath.Join(dir, "calls.log")
			start := writeHook(t, dir, "start", log, 0)
			stop := writeHook(t, dir, "stop", log, 0)
			var stdout, stderr bytes.Buffer
			if code := ResumedStart(l, resumedID, start, []string{stop}, strings.NewReader(payload), &stdout, &stderr); code != 0 {
				t.Fatalf("exit = %d", code)
			}
			data, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			if calls := strings.Split(strings.TrimSpace(string(data)), "\n"); len(calls) != 1 || !strings.HasPrefix(calls[0], "start ") {
				t.Fatalf("calls = %q, want only start", calls)
			}
		})
	}
}

func TestResumedStartLogsAFailedStop(t *testing.T) {
	dir := t.TempDir()
	l := boxlayout.Layout{Home: dir, Name: "ra"}
	log := filepath.Join(dir, "calls.log")
	start := writeHook(t, dir, "start", log, 0)
	stop := writeHook(t, dir, "stop", log, 4)
	var stdout, stderr bytes.Buffer
	if code := ResumedStart(l, resumedID, start, []string{stop}, strings.NewReader(sessionStartPayload("resume", resumedID, "")), &stdout, &stderr); code != 0 {
		t.Fatalf("exit = %d, want the SessionStart hook's 0", code)
	}
	data, err := os.ReadFile(l.ReaperLog())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "resumed-start "+resumedID) || !strings.Contains(string(data), "exited 4") {
		t.Fatalf("reaper log = %s", data)
	}
}

func TestLastAssistantTextReadsOnlyTheTail(t *testing.T) {
	dir := t.TempDir()
	big := `{"type":"assistant","message":{"content":"` + strings.Repeat("x", messageTail) + `"}}`
	path := writeTranscript(t, dir, big, `{"type":"assistant","message":{"content":"  last  "}}`)
	got, err := lastAssistantText(path)
	if err != nil || got != "last" {
		t.Fatalf("lastAssistantText = %q, %v", got, err)
	}
	path = writeTranscript(t, dir, `{"type":"user","message":{"content":"hi"}}`)
	if got, err := lastAssistantText(path); err != nil || got != "" {
		t.Fatalf("lastAssistantText without one = %q, %v", got, err)
	}
}
