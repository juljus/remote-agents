package box

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"remote-agents/internal/boxlayout"
	"remote-agents/internal/reaper"
	"remote-agents/internal/spec"
)

func shpoolBase(l boxlayout.Layout) []string {
	return []string{l.Shpool(), "--socket", l.ShpoolSocket(), "--config-file", l.ShpoolConfig(), "--no-daemonize"}
}

// shpoolAttachArgv force-attaches so a stale attachment from a dead link is
// replaced. The launcher command only runs when the session does not exist
// yet, then in the systemd scope unit.
func shpoolAttachArgv(l boxlayout.Layout, session, token, unit string, memoryMax uint64) []string {
	launch := append(scopeArgv(l, session, unit, memoryMax), l.Binary(), "launch", token)
	return append(shpoolBase(l), "attach", "--force", "--cmd", strings.Join(launch, " "), session)
}

const systemdRun = "/usr/bin/systemd-run"

// scopeStopTimeout is how long a session's agent gets to exit once its scope stops.
const scopeStopTimeout = 10 * time.Second

// scopeArgv starts a command in a transient scope of its own; systemd-run
// execs it there, so the launcher keeps its pid. The OOM killer then ends only
// the process that took the session past memoryMax, swap included, and
// OOMPolicy=continue keeps the rest of the session running. The session ends
// with the shpool daemon that holds its terminal, before a new one starts:
// BindsTo covers a crash, StopPropagatedFrom a stop or restart. Its agent gets
// SIGTERM and TimeoutStopSec to exit; the launcher, stopped with it, records
// no end, so the next connection resumes the session.
func scopeArgv(l boxlayout.Layout, session, unit string, memoryMax uint64) []string {
	shpool := l.ShpoolService()
	return []string{
		systemdRun, "--user", "--scope", "--quiet", "--collect", "--unit=" + unit, "--description=" + session,
		"--property=MemoryMax=" + strconv.FormatUint(memoryMax, 10), "--property=MemorySwapMax=0", "--property=OOMPolicy=continue",
		"--property=BindsTo=" + shpool, "--property=StopPropagatedFrom=" + shpool, "--property=After=" + shpool,
		"--property=TimeoutStopSec=" + scopeStopTimeout.String(),
	}
}

// Attach runs shpool attached to the spec's session and returns its exit
// code. shpool also exits 0 when another terminal takes the session over, so
// a session still running after a clean exit is reported as taken over, and
// one still running after an exit that failed without shpool connecting a
// client as unattachable. A
// stale attempt of a run, one a newer attempt replaced, attaches nothing; if
// one took the session between its claim and its attach, Attach takes the
// session back.
func Attach(l boxlayout.Layout, s spec.Spec, stdio IO) (int, error) {
	if s.Mode != spec.ModeSession && s.Mode != spec.ModeReattach {
		return 1, fmt.Errorf("attach needs a session or reattach spec, got mode %q", s.Mode)
	}
	if _, agent := followed(s); agent != nil && agent.Resumes != "" {
		sessions, err := listSessions(l)
		if err != nil {
			return 1, err
		}
		if s, err = attachTarget(l, s, sessions); err != nil {
			return 1, err
		}
	}
	token, err := s.Encode()
	if err != nil {
		return 1, err
	}
	cfg, err := LoadSessionConfig(l.SessionConfig())
	if err != nil {
		return 1, err
	}
	claimed, err := claimAttachment(l, s)
	if err != nil {
		return 1, err
	}
	if !claimed {
		fmt.Fprintf(stdio.Stderr, "\r\nremote-agents: a newer connection attempt holds %s\r\n", s.Session)
		return spec.ExitStaleAttempt, nil
	}
	for {
		// Every start of the session gets a scope of its own: the scope of an
		// earlier one stays while a daemon it left behind runs.
		argv := shpoolAttachArgv(l, s.Session, token, l.SessionScope(s.Session, scopeInstance()), cfg.MemoryMax)
		began := time.Now()
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = stdio.Stdin, stdio.Stdout, stdio.Stderr
		err = cmd.Run()
		var exitErr *exec.ExitError
		if err != nil && !errors.As(err, &exitErr) {
			return 1, fmt.Errorf("running shpool: %w", err)
		}
		code := cmd.ProcessState.ExitCode()
		if code != 0 {
			// The successor of a daemon that died starts once its sessions
			// are stopped, so the listing waits for their launchers.
			if _, err := listSessions(l); err != nil {
				return 1, err
			}
			if resumes, err := endResumes(l, s.Session, code, began); err != nil {
				return 1, err
			} else if resumes {
				return spec.ExitSessionLost, nil
			}
		}
		if code > 0 {
			// An agent that exits takes its session with it, and a session
			// another client still holds is only busy. One left disconnected
			// that shpool connected no client to since this attach began is
			// one shpool itself failed to attach; a client it did connect
			// lost its connection, and the next attach gets the session.
			sess, running, err := listedAfter(l, s.Session, takeoverGrace)
			if err != nil {
				return 1, err
			}
			if running && sess.Status == "Disconnected" && !sess.connectedSince(began) {
				fmt.Fprintf(stdio.Stderr, "\r\nremote-agents: shpool cannot attach %s, but its agent still runs on the box; attaching again will not help.\r\nremote-agents: to get the agent back, stop it with: systemctl --user stop '%s', then resume it.\r\n", s.Session, l.SessionScope(s.Session, "*"))
				return spec.ExitUnattachable, nil
			}
		}
		if code == 255 || code == spec.ExitTakenOver || code == spec.ExitStaleAttempt || code == spec.ExitSessionLost || code == spec.ExitUnattachable {
			fmt.Fprintf(stdio.Stderr, "\r\nremote-agents: the agent exited with status %d, reported as %d\r\n", code, spec.ExitAgentReserved)
			return spec.ExitAgentReserved, nil
		}
		if code != 0 {
			return code, nil
		}
		running, err := outlives(l, s.Session, takeoverGrace)
		if err != nil {
			return 1, err
		}
		if !running {
			if resumes, err := endResumes(l, s.Session, code, began); err != nil {
				return 1, err
			} else if resumes {
				return spec.ExitSessionLost, nil
			}
			return 0, nil
		}
		// Every Attach claims the session first, except a stale attempt of this run.
		// Anything that attaches without Attach, such as shpool attach by hand,
		// loses the session to this attachment again.
		owns, err := ownsAttachment(l, s)
		if err != nil {
			return 1, err
		}
		if !owns {
			fmt.Fprintf(stdio.Stderr, "\r\nremote-agents: another terminal took over %s; it keeps running\r\n", s.Session)
			return spec.ExitTakenOver, nil
		}
	}
}

// endResumes reports whether session, whose attach since began exited with
// code, ended without its user, so that the next connection resumes it: it was
// lost, or the reaper was ending it as this client connected.
func endResumes(l boxlayout.Layout, session string, code int, began time.Time) (bool, error) {
	if lost, err := sessionLostSince(l, session, began); err != nil || lost {
		return lost, err
	}
	return reapedSince(l, session, code, began)
}

// attachTarget is where a run that resumes an agent session attaches: the
// shpool session of the same agent that already runs it, if one does under
// another name, as a session the agent named itself once it started does.
// The run then joins that session, whose end it looks up after a reconnect.
func attachTarget(l boxlayout.Layout, s spec.Spec, sessions []shpoolSession) (spec.Spec, error) {
	agent, err := spec.AgentOf(s.Session)
	if err != nil {
		return spec.Spec{}, err
	}
	if slices.ContainsFunc(sessions, func(r shpoolSession) bool { return r.Name == s.Session }) {
		return s, nil
	}
	for _, r := range sessions {
		if owner, err := spec.AgentOf(r.Name); err != nil || owner != agent {
			continue
		}
		hooks, err := reaper.ReadHookState(l.HookState(r.Name))
		if err != nil {
			return spec.Spec{}, err
		}
		if _, followed := followed(s); hooks.AgentSession == followed.Resumes {
			s.Session = r.Name
			return s, recordJoined(l, s.RunID, r.Name, time.Now())
		}
	}
	return s, nil
}

func scopeInstance() string { return strings.ToLower(rand.Text()[:8]) }

// takeoverGrace covers shpool still tearing down a session whose agent just exited.
const takeoverGrace = 2 * time.Second

// outlives reports whether session is still running after grace.
func outlives(l boxlayout.Layout, session string, grace time.Duration) (bool, error) {
	_, running, err := listedAfter(l, session, grace)
	return running, err
}

// listedAfter returns session as shpool lists it after grace, and false if it
// ended by then.
func listedAfter(l boxlayout.Layout, session string, grace time.Duration) (shpoolSession, bool, error) {
	deadline := time.Now().Add(grace)
	for {
		sessions, err := listSessions(l)
		if err != nil {
			return shpoolSession{}, false, err
		}
		i := slices.IndexFunc(sessions, func(s shpoolSession) bool { return s.Name == session })
		if i < 0 {
			return shpoolSession{}, false, nil
		}
		if time.Now().After(deadline) {
			return sessions[i], true, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Exec replaces the process with the agent, without shpool.
func Exec(l boxlayout.Layout, s spec.Spec) error {
	if s.Mode != spec.ModeExec {
		return fmt.Errorf("exec needs an exec spec, got mode %q", s.Mode)
	}
	path, env, err := prepareAgent(l, s, os.Environ())
	if err != nil {
		return err
	}
	if err := os.Chdir(s.Workdir); err != nil {
		return fmt.Errorf("entering workdir: %w", err)
	}
	if err := syscall.Exec(path, s.Argv, env); err != nil {
		return fmt.Errorf("exec %s: %w", path, err)
	}
	return nil
}

type shpoolSession struct {
	Name            string `json:"name"`
	StartedAtUnixMS int64  `json:"started_at_unix_ms"`
	// LastConnectedAtUnixMS is when shpool last connected a client.
	LastConnectedAtUnixMS *int64 `json:"last_connected_at_unix_ms"`
	// LastDisconnectedAtUnixMS is null until a client first detaches.
	LastDisconnectedAtUnixMS *int64 `json:"last_disconnected_at_unix_ms"`
	Status                   string `json:"status"`
	ShellPID                 int    `json:"shell_pid"`
}

// connectedSince reports whether shpool connected a client to the session at
// or after t. shpool keeps its times in milliseconds.
func (s shpoolSession) connectedSince(t time.Time) bool {
	return s.LastConnectedAtUnixMS != nil && *s.LastConnectedAtUnixMS >= t.UnixMilli()
}

// detachedSince is when the session lost its last client.
func (s shpoolSession) detachedSince() time.Time {
	if s.LastDisconnectedAtUnixMS == nil {
		return time.UnixMilli(s.StartedAtUnixMS)
	}
	return time.UnixMilli(*s.LastDisconnectedAtUnixMS)
}

func parseSessions(raw []byte) ([]shpoolSession, error) {
	var reply struct {
		Sessions []shpoolSession `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return nil, fmt.Errorf("parsing shpool list: %w", err)
	}
	for _, s := range reply.Sessions {
		if s.Status != "Attached" && s.Status != "Disconnected" {
			return nil, fmt.Errorf("session %s has unknown status %q", s.Name, s.Status)
		}
	}
	sort.Slice(reply.Sessions, func(i, j int) bool { return reply.Sessions[i].StartedAtUnixMS < reply.Sessions[j].StartedAtUnixMS })
	return reply.Sessions, nil
}

func formatSessions(w io.Writer, sessions []shpoolSession, statuses map[string]reaper.Status, now time.Time, loc *time.Location) error {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "SESSION\tSTATUS\tACTIVITY\tDETACHED\tSTARTED")
	for _, s := range sessions {
		status, detached := "detached", shortDuration(now.Sub(s.detachedSince()))
		if s.Status == "Attached" {
			status, detached = "attached", "-"
		}
		activity := "-"
		if st, ok := statuses[s.Name]; ok {
			switch {
			case len(st.Working) > 0:
				activity = "working: " + strings.Join(st.Working, ", ")
			case st.IdleSince != 0:
				activity = "idle " + shortDuration(now.Sub(time.UnixMilli(st.IdleSince)))
			default:
				activity = "idle"
			}
		}
		started := time.UnixMilli(s.StartedAtUnixMS).In(loc).Format("2006-01-02 15:04")
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", s.Name, status, activity, detached, started)
	}
	return tw.Flush()
}

func shortDuration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
}

// listTimeout bounds a shpool list. A daemon that died has a successor only
// once its sessions' scopes are stopped.
const listTimeout = 2 * scopeStopTimeout

func listSessions(l boxlayout.Layout) ([]shpoolSession, error) {
	return listSessionsWithin(l, listTimeout)
}

func listSessionsWithin(l boxlayout.Layout, timeout time.Duration) ([]shpoolSession, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, l.Shpool(), append(shpoolBase(l)[1:], "list", "--json")...)
	cmd.Stderr = os.Stderr
	// A child that outlives a killed shpool would hold its output open.
	cmd.WaitDelay = time.Second
	raw, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("shpool list: no answer within %s", timeout)
		}
		return nil, fmt.Errorf("shpool list: %w", err)
	}
	return parseSessions(raw)
}

// List prints the running sessions with what their reaper last saw.
func List(l boxlayout.Layout, w io.Writer) error {
	sessions, err := listSessions(l)
	if err != nil {
		return err
	}
	statuses := map[string]reaper.Status{}
	for _, s := range sessions {
		st, found, err := reaper.ReadStatus(l.Status(s.Name))
		if err != nil {
			return err
		}
		if found {
			statuses[s.Name] = st
		}
	}
	now := time.Now()
	if err := formatSessions(w, sessions, statuses, now, time.Local); err != nil {
		return err
	}
	reaped, err := reapedSessions(l)
	if err != nil {
		return err
	}
	return formatReaped(w, reaped, now, time.Local)
}

// formatReaped lists the sessions reaped in the last markerTTL, with the command that resumes each.
func formatReaped(w io.Writer, reaped []reapedSessionRecord, now time.Time, loc *time.Location) error {
	var recent []reapedSessionRecord
	for _, r := range reaped {
		if now.Sub(time.UnixMilli(r.At)) < markerTTL {
			recent = append(recent, r)
		}
	}
	if len(recent) == 0 {
		return nil
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "\nREAPED\tENDED\tWHY\tRESUME WITH")
	for _, r := range recent {
		cmd, err := resumeCommand(r)
		if err != nil {
			return err
		}
		why := "idle"
		if r.Reason == reaper.ReapedCap {
			why = "detached too long"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", r.Spec.Session, time.UnixMilli(r.At).In(loc).Format("2006-01-02 15:04"), why, cmd)
	}
	return tw.Flush()
}
