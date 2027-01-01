package box

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"remote-agents/internal/boxlayout"
	"remote-agents/internal/reaper"
	"remote-agents/internal/spec"
)

const otherRunID = "99999999-2222-4333-8444-555555555555"

func attempt(run string, n int) spec.Spec {
	s := sessionSpec("/w", "claude")
	s.RunID, s.Attempt = run, n
	return s
}

func mustClaim(t *testing.T, l boxlayout.Layout, s spec.Spec, want bool) {
	t.Helper()
	got, err := claimAttachment(l, s)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("claimAttachment(run %s attempt %d) = %v, want %v", s.RunID, s.Attempt, got, want)
	}
}

func mustOwn(t *testing.T, l boxlayout.Layout, s spec.Spec, want bool) {
	t.Helper()
	got, err := ownsAttachment(l, s)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("ownsAttachment(run %s attempt %d) = %v, want %v", s.RunID, s.Attempt, got, want)
	}
}

func TestStaleAttemptCannotClaimTheSessionFromANewerOne(t *testing.T) {
	l := testLayout(t)
	mustClaim(t, l, attempt(runID, 2), true)
	mustClaim(t, l, attempt(runID, 1), false)
	mustOwn(t, l, attempt(runID, 2), true)
	mustOwn(t, l, attempt(runID, 1), false)
	mustClaim(t, l, attempt(runID, 3), true)
	mustOwn(t, l, attempt(runID, 2), false)
}

func TestAnotherRunTakesTheSessionOver(t *testing.T) {
	l := testLayout(t)
	mustClaim(t, l, attempt(runID, 5), true)
	mustClaim(t, l, attempt(otherRunID, 1), true)
	mustOwn(t, l, attempt(runID, 5), false)
	// The first run's next attempt is a takeover of its own.
	mustClaim(t, l, attempt(runID, 6), true)
	mustOwn(t, l, attempt(otherRunID, 1), false)
}

func TestUnnumberedAttemptsTakeOverAndOwnNothing(t *testing.T) {
	l := testLayout(t)
	mustClaim(t, l, attempt(runID, 2), true)
	reattach := spec.Spec{Mode: spec.ModeReattach, Session: attempt(runID, 2).Session}
	mustClaim(t, l, reattach, true)
	mustOwn(t, l, attempt(runID, 2), false)
	mustOwn(t, l, reattach, false)
	mustClaim(t, l, attempt(runID, 1), true)
}

// fakeShpool installs a shpool that logs each attach, runs onAttach then
// exits 0 from it, and lists the session as attached while fewer than
// listedUntil attaches have run.
func fakeShpool(t *testing.T, l boxlayout.Layout, listedUntil int, onAttach string) string {
	t.Helper()
	return fakeShpoolListing(t, l, listedUntil, `"status":"Attached"`, onAttach)
}

// fakeShpoolListing is fakeShpool listing the session with fields, the JSON
// members after its name and start; the shell expands them at each listing.
func fakeShpoolListing(t *testing.T, l boxlayout.Layout, listedUntil int, fields, onAttach string) string {
	t.Helper()
	log := filepath.Join(l.Home, "attaches")
	name := attempt(runID, 1).Session
	script := `#!/bin/sh
for a in "$@"; do
  case "$a" in
    attach) echo attach >> '` + log + `'; ` + onAttach + `; exit 0 ;;
    list)
      n=$(wc -l < '` + log + `' 2>/dev/null || echo 0)
      if [ "$n" -lt ` + strconv.Itoa(listedUntil) + ` ]; then
        echo "{\"sessions\":[{\"name\":\"` + name + `\",\"started_at_unix_ms\":1,` + strings.ReplaceAll(fields, `"`, `\"`) + `}]}"
      else
        echo '{"sessions":[]}'
      fi
      exit 0 ;;
  esac
done
exit 9
`
	if err := os.MkdirAll(filepath.Dir(l.Shpool()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.Shpool(), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return log
}

// loseSession, in onAttach, records the session's loss as a launcher stopped from outside does.
func loseSession(l boxlayout.Layout, atUnixMS string) string {
	return fmt.Sprintf(`mkdir -p '%s' && printf '{"at":%%s}' "%s" > '%s'`, l.LostDir(), atUnixMS, l.Lost(attempt(runID, 1).Session))
}

func attaches(t *testing.T, log string) int {
	t.Helper()
	data, err := os.ReadFile(log)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "attach\n")
}

func TestAttachRefusesAStaleAttemptWithoutTouchingTheSession(t *testing.T) {
	l := testLayout(t)
	log := fakeShpool(t, l, 9, ":")
	mustClaim(t, l, attempt(runID, 4), true)
	var stderr bytes.Buffer
	code, err := Attach(l, attempt(runID, 3), IO{Stdin: strings.NewReader(""), Stdout: &bytes.Buffer{}, Stderr: &stderr})
	if err != nil || code != spec.ExitStaleAttempt {
		t.Fatalf("Attach = %d, %v; stderr %q", code, err, stderr.String())
	}
	if n := attaches(t, log); n != 0 {
		t.Fatalf("a stale attempt ran shpool attach %d times", n)
	}
	mustOwn(t, l, attempt(runID, 4), true)
}

func TestAttachTakesTheSessionBackFromAStaleAttemptOfItsRun(t *testing.T) {
	l := testLayout(t)
	// The first attach ends with the session still running: something took it
	// over without claiming it, which only a stale attempt of this run does.
	log := fakeShpool(t, l, 2, ":")
	var stderr bytes.Buffer
	code, err := Attach(l, attempt(runID, 2), IO{Stdin: strings.NewReader(""), Stdout: &bytes.Buffer{}, Stderr: &stderr})
	if err != nil || code != 0 {
		t.Fatalf("Attach = %d, %v; stderr %q", code, err, stderr.String())
	}
	if n := attaches(t, log); n != 2 {
		t.Fatalf("shpool attach ran %d times, want 2", n)
	}
	if strings.Contains(stderr.String(), "took over") {
		t.Fatalf("reported a takeover: %q", stderr.String())
	}
}

func TestAttachReportsATakeoverByAnotherRun(t *testing.T) {
	l := testLayout(t)
	// While this attempt is attached, another run claims the session.
	claim := `printf '{"run_id":"` + otherRunID + `","attempt":1}' > '` + l.Attachment(attempt(runID, 1).Session) + `'`
	log := fakeShpool(t, l, 9, claim)
	var stderr bytes.Buffer
	code, err := Attach(l, attempt(runID, 1), IO{Stdin: strings.NewReader(""), Stdout: &bytes.Buffer{}, Stderr: &stderr})
	if err != nil || code != spec.ExitTakenOver {
		t.Fatalf("Attach = %d, %v; stderr %q", code, err, stderr.String())
	}
	if n := attaches(t, log); n != 1 || !strings.Contains(stderr.String(), "another terminal took over") {
		t.Fatalf("attaches %d, stderr %q", n, stderr.String())
	}
}

func TestAttachReportsAgentExitsTheBoxReservesAs254(t *testing.T) {
	for _, code := range []int{spec.ExitTakenOver, spec.ExitStaleAttempt, spec.ExitSessionLost, spec.ExitUnattachable, 255} {
		l := testLayout(t)
		fakeShpool(t, l, 0, "exit "+strconv.Itoa(code))
		var stderr bytes.Buffer
		got, err := Attach(l, attempt(runID, 1), IO{Stdin: strings.NewReader(""), Stdout: &bytes.Buffer{}, Stderr: &stderr})
		if err != nil || got != spec.ExitAgentReserved || !strings.Contains(stderr.String(), "status "+strconv.Itoa(code)+",") {
			t.Fatalf("agent exit %d: Attach = %d, %v; stderr %q", code, got, err, stderr.String())
		}
	}
}

func TestAttachSaysWhenShpoolCannotAttachASessionThatStillRuns(t *testing.T) {
	l := testLayout(t)
	// shpool attach fails without connecting a client, and the session stays
	// listed with none: its agent runs on.
	log := fakeShpoolListing(t, l, 9, `"last_connected_at_unix_ms":1,"status":"Disconnected"`, "exit 1")
	var stderr bytes.Buffer
	code, err := Attach(l, attempt(runID, 1), IO{Stdin: strings.NewReader(""), Stdout: &bytes.Buffer{}, Stderr: &stderr})
	if err != nil || code != spec.ExitUnattachable {
		t.Fatalf("Attach = %d, %v; stderr %q", code, err, stderr.String())
	}
	if n := attaches(t, log); n != 1 {
		t.Fatalf("shpool attach ran %d times, want 1", n)
	}
	stop := "systemctl --user stop '" + l.SessionScope(attempt(runID, 1).Session, "*") + "'"
	if !strings.Contains(stderr.String(), "still runs on the box") || !strings.Contains(stderr.String(), stop) {
		t.Fatalf("stderr %q does not say the agent runs and how to stop it (%s)", stderr.String(), stop)
	}
}

func TestAttachReportsAnAttachedClientThatDroppedAsBefore(t *testing.T) {
	l := testLayout(t)
	// shpool connected this attach's client, which then lost its connection:
	// shpool attach fails and the session stays listed with no client, but
	// the next attach gets it.
	connected := `"last_connected_at_unix_ms":$(($(date +%s) * 1000 + 999)),"status":"Disconnected"`
	fakeShpoolListing(t, l, 9, connected, "exit 1")
	var stderr bytes.Buffer
	code, err := Attach(l, attempt(runID, 1), IO{Stdin: strings.NewReader(""), Stdout: &bytes.Buffer{}, Stderr: &stderr})
	if err != nil || code != 1 || strings.Contains(stderr.String(), "cannot attach") {
		t.Fatalf("Attach = %d, %v; stderr %q", code, err, stderr.String())
	}
}

func TestAttachReportsAFailedAttachToABusySessionAsBefore(t *testing.T) {
	l := testLayout(t)
	// Another client still holds the session, as a stalled old link does
	// until it dies, so a later attach can get it.
	fakeShpool(t, l, 9, "exit 1")
	var stderr bytes.Buffer
	code, err := Attach(l, attempt(runID, 1), IO{Stdin: strings.NewReader(""), Stdout: &bytes.Buffer{}, Stderr: &stderr})
	if err != nil || code != 1 || strings.Contains(stderr.String(), "cannot attach") {
		t.Fatalf("Attach = %d, %v; stderr %q", code, err, stderr.String())
	}
}

func TestAttachReportsASessionLostDuringItAsLost(t *testing.T) {
	now := `$(($(date +%s) * 1000 + 999))`
	for name, onAttach := range map[string]string{
		"stopped from outside":     "exit 143",
		"agent exited 0 on a stop": ":",
	} {
		t.Run(name, func(t *testing.T) {
			l := testLayout(t)
			fakeShpool(t, l, 0, loseSession(l, now)+"; "+onAttach)
			code, err := Attach(l, attempt(runID, 1), IO{Stdin: strings.NewReader(""), Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}})
			if err != nil || code != spec.ExitSessionLost {
				t.Fatalf("Attach = %d, %v", code, err)
			}
			if _, err := os.Stat(l.Lost(attempt(runID, 1).Session)); !os.IsNotExist(err) {
				t.Fatalf("loss left recorded: %v", err)
			}
		})
	}
}

func TestAttachReportsAnExitAfterAnEarlierLossAsTheExit(t *testing.T) {
	l := testLayout(t)
	fakeShpool(t, l, 0, loseSession(l, "1")+"; exit 3")
	if code, err := Attach(l, attempt(runID, 1), IO{Stdin: strings.NewReader(""), Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}); err != nil || code != 3 {
		t.Fatalf("Attach = %d, %v", code, err)
	}
}

// endSession, in onAttach, records the session's end as its launcher does.
func endSession(l boxlayout.Layout, reason reaper.Reason, code int, atUnixMS string) string {
	return fmt.Sprintf(`mkdir -p '%s' && printf '{"marker":{"exit_code":%d,"reason":"%s"},"at_ms":%%s}' "%s" > '%s'`,
		l.SessionEndsDir(), code, reason, atUnixMS, l.SessionEnd(attempt(runID, 1).Session))
}

// A client that connects while the reaper is ending the session sees the
// agent exit, which is not its user's doing: the next connection resumes it.
func TestAttachReportsASessionReapedDuringItAsLost(t *testing.T) {
	now := `$(($(date +%s) * 1000 + 999))`
	for name, c := range map[string]struct {
		code int
		at   string
	}{
		"agent exited 0":                        {0, now},
		"agent had to be killed":                {137, now},
		"recorded just before the attach began": {0, "1"},
	} {
		t.Run(name, func(t *testing.T) {
			l := testLayout(t)
			fakeShpool(t, l, 0, endSession(l, reaper.ReapedIdle, c.code, c.at)+"; exit "+strconv.Itoa(c.code))
			code, err := Attach(l, attempt(runID, 1), IO{Stdin: strings.NewReader(""), Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}})
			if err != nil || code != spec.ExitSessionLost {
				t.Fatalf("Attach = %d, %v", code, err)
			}
		})
	}
}

func TestAttachReportsTheUsersExitAsTheExit(t *testing.T) {
	now := `$(($(date +%s) * 1000 + 999))`
	for _, want := range []int{0, 3} {
		l := testLayout(t)
		fakeShpool(t, l, 0, endSession(l, "", want, now)+"; exit "+strconv.Itoa(want))
		if code, err := Attach(l, attempt(runID, 1), IO{Stdin: strings.NewReader(""), Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}); err != nil || code != want {
			t.Fatalf("Attach = %d, %v, want %d", code, err, want)
		}
	}
}

// A launch that fails records no end, so an earlier reap's is still the
// session's last; reconnecting would only fail again.
func TestAttachReportsAFailedLaunchAfterAnEarlierReapAsTheFailure(t *testing.T) {
	l := testLayout(t)
	fakeShpool(t, l, 0, endSession(l, reaper.ReapedIdle, 0, "1")+"; exit 1")
	if code, err := Attach(l, attempt(runID, 1), IO{Stdin: strings.NewReader(""), Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}); err != nil || code != 1 {
		t.Fatalf("Attach = %d, %v", code, err)
	}
}
