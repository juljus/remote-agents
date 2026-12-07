package box

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"remote-agents/internal/boxlayout"
)

// cmux's Claude SessionStart hook clears its tab's notification and sets the
// tab Idle. When the box resumes a session itself, after a reap or a lost
// launcher, Claude comes back idle at its prompt and sends no Stop, so the tab
// would no longer show that the session waits for its user. The box then runs
// cmux's SessionStart hook through resumed-start, which sends cmux's Stop hook
// after it, in that order.

// Suffixes of the cmux hook commands resumed-start runs, in every form cmux
// injects them: `cmux hooks claude stop` and `cmux hooks enqueue claude stop`.
const (
	cmuxSessionStartSuffix = " claude session-start"
	cmuxStopSuffix         = " claude stop"
)

// messageTail bounds how much of a transcript's end is read for its last
// assistant message.
const messageTail = 4 << 20

type settingsHook struct {
	Type    string          `json:"type"`
	Command string          `json:"command"`
	Async   bool            `json:"async"`
	Timeout json.RawMessage `json:"timeout"`
}

// wrapResumedStart makes the cmux SessionStart hooks in hooks run through
// resumed-start for agent session resumed, with cmux's synchronous Stop hooks
// after them. Without cmux's hooks, hooks stay as they are.
func wrapResumedStart(l boxlayout.Layout, hooks map[string][]json.RawMessage, resumed string) error {
	var stops []string
	stopTimeout := 0
	for _, raw := range hooks["Stop"] {
		entries, err := matcherHooks(raw)
		if err != nil {
			return fmt.Errorf("parsing Stop hooks: %w", err)
		}
		for _, h := range entries {
			var hook settingsHook
			if err := json.Unmarshal(h, &hook); err != nil {
				return fmt.Errorf("parsing a Stop hook: %w", err)
			}
			if hook.Type == "command" && !hook.Async && strings.HasSuffix(strings.TrimSpace(hook.Command), cmuxStopSuffix) {
				stops = append(stops, hook.Command)
				stopTimeout += timeoutSeconds(hook.Timeout)
			}
		}
	}
	if len(stops) == 0 {
		return nil
	}
	starts := hooks["SessionStart"]
	for i, raw := range starts {
		wrapped, err := wrapMatcher(raw, func(hook settingsHook) (settingsHook, bool) {
			if hook.Type != "command" || hook.Async || !strings.HasSuffix(strings.TrimSpace(hook.Command), cmuxSessionStartSuffix) {
				return hook, false
			}
			words := []string{shellQuote(l.Binary()), "resumed-start", shellQuote(resumed), shellQuote(hook.Command)}
			for _, stop := range stops {
				words = append(words, shellQuote(stop))
			}
			hook.Command = strings.Join(words, " ")
			if hook.Timeout != nil {
				hook.Timeout = json.RawMessage(strconv.Itoa(timeoutSeconds(hook.Timeout) + stopTimeout))
			}
			return hook, true
		})
		if err != nil {
			return fmt.Errorf("parsing SessionStart hooks: %w", err)
		}
		starts[i] = wrapped
	}
	return nil
}

// wrapMatcher applies change to each hook of one matcher entry, keeping the
// fields of the entry and of its hooks that change does not know.
func wrapMatcher(raw json.RawMessage, change func(settingsHook) (settingsHook, bool)) (json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	entries, err := matcherHooks(raw)
	if err != nil {
		return nil, err
	}
	changed := false
	for j, h := range entries {
		var fields settingsHook
		var all map[string]json.RawMessage
		if err := json.Unmarshal(h, &fields); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(h, &all); err != nil {
			return nil, err
		}
		fields, ok := change(fields)
		if !ok {
			continue
		}
		if all["command"], err = json.Marshal(fields.Command); err != nil {
			return nil, err
		}
		if fields.Timeout != nil {
			all["timeout"] = fields.Timeout
		}
		if entries[j], err = json.Marshal(all); err != nil {
			return nil, err
		}
		changed = true
	}
	if !changed {
		return raw, nil
	}
	if m["hooks"], err = json.Marshal(entries); err != nil {
		return nil, err
	}
	return json.Marshal(m)
}

// matcherHooks is the hook list of one matcher entry of Claude's settings.
func matcherHooks(raw json.RawMessage) ([]json.RawMessage, error) {
	var m struct {
		Hooks []json.RawMessage `json:"hooks"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return m.Hooks, nil
}

// timeoutSeconds is a hook's timeout; Claude's default of 60 when it has none.
func timeoutSeconds(raw json.RawMessage) int {
	if n, err := strconv.Atoi(string(raw)); err == nil && n > 0 {
		return n
	}
	return 60
}

// ResumedStart runs as the SessionStart hook of a session the box resumed: it
// runs cmux's SessionStart hook start with the hook's payload, then, when the
// payload is the resume of session id, cmux's Stop hooks stops with a Stop
// payload for it, so the tab shows the session waits for its user again. It
// returns start's exit code, with start's output as the hook's; the Stop
// hooks' output goes nowhere, and their failures to the reaper log.
func ResumedStart(l boxlayout.Layout, id, start string, stops []string, stdin io.Reader, stdout, stderr io.Writer) int {
	payload, err := io.ReadAll(stdin)
	if err != nil {
		fmt.Fprintf(stderr, "remote-agents: reading hook payload: %v\n", err)
		return 1
	}
	code := runHookCommand(start, payload, stdout, stderr)
	stop, ok, err := resumedStopPayload(payload, id)
	if err == nil && ok {
		for _, cmd := range stops {
			var out bytes.Buffer
			if c := runHookCommand(cmd, stop, io.Discard, &out); c != 0 {
				err = errors.Join(err, fmt.Errorf("%s exited %d: %s", cmd, c, strings.TrimSpace(out.String())))
			}
		}
	}
	if err != nil {
		if logErr := reaperLog(l, time.Now(), "resumed-start %s: %v", id, err); logErr != nil {
			fmt.Fprintf(stderr, "remote-agents: %v\n", errors.Join(err, logErr))
		}
	}
	return code
}

// runHookCommand runs a hook's command line as Claude does, with payload on
// stdin, and returns its exit code; one that cannot start exits 1.
func runHookCommand(command string, payload []byte, stdout, stderr io.Writer) int {
	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(payload), stdout, stderr
	err := cmd.Run()
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exitErr) && exitErr.ExitCode() > 0:
		return exitErr.ExitCode()
	}
	fmt.Fprintf(stderr, "remote-agents: running hook: %v\n", err)
	return 1
}

// resumedStopPayload is the Stop payload to send after the SessionStart
// payload start, and whether start is the resume of session id; /clear,
// compaction and a resume of another session send none.
func resumedStopPayload(start []byte, id string) ([]byte, bool, error) {
	var p struct {
		Event      string `json:"hook_event_name"`
		Source     string `json:"source"`
		SessionID  string `json:"session_id"`
		Transcript string `json:"transcript_path"`
		Cwd        string `json:"cwd"`
	}
	if err := json.Unmarshal(start, &p); err != nil {
		return nil, false, fmt.Errorf("parsing SessionStart payload: %w", err)
	}
	if p.Event != "SessionStart" || p.Source != "resume" || p.SessionID != id {
		return nil, false, nil
	}
	stop := map[string]any{
		"hook_event_name":  "Stop",
		"session_id":       p.SessionID,
		"transcript_path":  p.Transcript,
		"cwd":              p.Cwd,
		"stop_hook_active": false,
	}
	var err error
	if p.Transcript != "" {
		var last string
		if last, err = lastAssistantText(p.Transcript); last != "" {
			stop["last_assistant_message"] = last
		}
	}
	data, mErr := json.Marshal(stop)
	return data, true, errors.Join(err, mErr)
}

// lastAssistantText is the text of the last assistant message in a Claude
// transcript, read from its last messageTail bytes; "" when there is none.
func lastAssistantText(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("opening transcript: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("reading transcript: %w", err)
	}
	offset := max(info.Size()-messageTail, 0)
	data, err := io.ReadAll(io.NewSectionReader(f, offset, info.Size()-offset))
	if err != nil {
		return "", fmt.Errorf("reading transcript: %w", err)
	}
	lines := bytes.Split(data, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		var rec struct {
			Type    string `json:"type"`
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		// The first line read may be cut, and others are not records; neither is a message.
		if json.Unmarshal(lines[i], &rec) != nil || rec.Type != "assistant" {
			continue
		}
		if text := contentText(rec.Message.Content); text != "" {
			return text, nil
		}
	}
	return "", nil
}

// contentText is the text of a message's content, a string or a list of blocks.
func contentText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
			parts = append(parts, strings.TrimSpace(b.Text))
		}
	}
	return strings.Join(parts, "\n")
}
