// Package cmuxtranscript gives cmux the transcript file it looks for before it
// restores an agent session. cmux saves a tab's agent as running, and resumes
// it after a restart, only when the session's transcript exists on the
// laptop: for Claude under the laptop's Claude directory, for Codex under its
// Codex home. A box session's transcript is on the box, so the laptop gets a
// stand-in for it.
package cmuxtranscript

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"remote-agents/internal/agentcli"
)

// standIn is one line that holds no record of the agent's, so the file is no
// session to it. cmux needs only a file that is not empty.
const standIn = `{"type":"remote-agents-stand-in","note":"This session runs on the box; its transcript is there. cmux restores the tab only when this file exists."}` + "\n"

// StandIns writes the stand-ins of one wrapper's sessions.
type StandIns struct {
	// place is where the stand-in of the session id goes on the laptop,
	// given the transcript path the box reported for it.
	place func(id, transcript string) (string, error)

	mu sync.Mutex
	// tried holds the sessions already attempted: every hook names its
	// session, and one failure is not worth a log line per hook.
	tried map[string]bool
}

// ForClaude writes Claude stand-ins under claudeDir, the laptop's Claude
// directory, in the project directory the box keeps the transcript in: with
// the same home on both sides that is the path cmux records, and with another
// cmux finds the file by the session's id.
func ForClaude(claudeDir string) *StandIns {
	return &StandIns{place: func(id, transcript string) (string, error) {
		file := id + ".jsonl"
		project := path.Base(path.Dir(transcript))
		if path.Base(transcript) != file || !safeName(project) {
			return "", fmt.Errorf("hook payload transcript_path %q is not session %s's transcript in a project directory", transcript, id)
		}
		return filepath.Join(claudeDir, "projects", project, file), nil
	}}
}

// datePart is a directory of the year/month/day tree Codex files rollouts in.
var datePart = regexp.MustCompile(`^[0-9]{2,4}$`)

// ForCodex writes Codex stand-ins under codexHome, the laptop's Codex home,
// at the rollout's own place below sessions/, as cmux looks there.
func ForCodex(codexHome string) *StandIns {
	return &StandIns{place: func(id, transcript string) (string, error) {
		file := path.Base(transcript)
		day := path.Dir(transcript)
		month := path.Dir(day)
		year := path.Dir(month)
		parts := []string{path.Base(year), path.Base(month), path.Base(day)}
		if !strings.HasPrefix(file, "rollout-") || !strings.HasSuffix(file, "-"+id+".jsonl") || !safeName(file) ||
			path.Base(path.Dir(year)) != "sessions" ||
			!datePart.MatchString(parts[0]) || !datePart.MatchString(parts[1]) || !datePart.MatchString(parts[2]) {
			return "", fmt.Errorf("hook payload transcript_path %q is not session %s's rollout under sessions/<year>/<month>/<day>", transcript, id)
		}
		return filepath.Join(append(append([]string{codexHome, "sessions"}, parts...), file)...), nil
	}}
}

// safeName is a single path element the laptop may write.
func safeName(name string) bool {
	return name != "." && name != ".." && name != "/" && !strings.ContainsAny(name, "\\\x00")
}

// Observe takes a relayed hook payload and, the first time it names a
// session, writes that session's stand-in unless a file is already there.
func (s *StandIns) Observe(payload []byte) error {
	var p struct {
		SessionID  string `json:"session_id"`
		Transcript string `json:"transcript_path"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return fmt.Errorf("reading hook payload: %w", err)
	}
	if p.SessionID == "" || p.Transcript == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tried[p.SessionID] {
		return nil
	}
	if s.tried == nil {
		s.tried = map[string]bool{}
	}
	s.tried[p.SessionID] = true

	// The box names the path; only a session's own transcript is written.
	if !agentcli.IsUUID(p.SessionID) {
		return fmt.Errorf("hook payload session_id %q is not a session id", p.SessionID)
	}
	if !path.IsAbs(p.Transcript) || path.Clean(p.Transcript) != p.Transcript {
		return fmt.Errorf("hook payload transcript_path %q is not a clean absolute path", p.Transcript)
	}
	target, err := s.place(p.SessionID, p.Transcript)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return fmt.Errorf("creating the transcript stand-in's directory: %w", err)
	}
	f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("creating the transcript stand-in: %w", err)
	}
	if _, err := f.WriteString(standIn); err != nil {
		f.Close()
		return fmt.Errorf("writing the transcript stand-in: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("writing the transcript stand-in: %w", err)
	}
	return nil
}
