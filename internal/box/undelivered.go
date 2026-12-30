package box

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"remote-agents/internal/boxlayout"
	"remote-agents/internal/jsonfile"
	"remote-agents/internal/linkproto"
)

// A hook that says a session waits for its user is kept until the laptop has
// it: one sent while the link is down, or killed by the agent's timeout on a
// link that is going down, goes out once the link and the terminal are back,
// and one cmux did not take, as when its queue is full, is offered again.
// The user going on in the session makes it moot.

// UndeliveredPoll is how often the link holder looks for kept hooks.
const UndeliveredPoll = 2 * time.Second

// undeliveredBackoff is the longest wait between offers of a hook cmux does not take.
const undeliveredBackoff = time.Minute

// undeliveredTimeout bounds one try to deliver a kept hook, whose session's
// own hooks wait for it.
const undeliveredTimeout = 3 * time.Second

type hookEffect int

const (
	hookOther    hookEffect = iota
	hookFinished            // the agent's turn ended
	hookAsks                // the agent notifies its user
	hookGoesOn              // the session starts, ends or takes a prompt
)

// effectOf tells what cmux's hook call argv, `hooks [enqueue] <agent> <event>`, says of the session.
func effectOf(argv []string) hookEffect {
	if len(argv) < 3 || argv[0] != "hooks" {
		return hookOther
	}
	switch argv[len(argv)-1] {
	case "stop":
		return hookFinished
	case "notification":
		return hookAsks
	case "session-start", "session-end", "prompt-submit":
		return hookGoesOn
	}
	return hookOther
}

// undelivered reports whether err means cmux never got the hook, but may yet.
func undelivered(err error) bool {
	return errors.Is(err, linkproto.ErrLinkDown) || errors.Is(err, linkproto.ErrNoTerminal) || errors.Is(err, linkproto.ErrNotTaken)
}

// backoff paces the offers of each kept hook that cmux does not take.
type backoff map[string]struct {
	next time.Time
	wait time.Duration
}

func (b backoff) due(path string, now time.Time) bool { return !now.Before(b[path].next) }

func (b backoff) offered(path string, taken bool, now time.Time) {
	if taken {
		delete(b, path)
		return
	}
	e := b[path]
	e.wait = min(max(2*e.wait, UndeliveredPoll), undeliveredBackoff)
	e.next = now.Add(e.wait)
	b[path] = e
}

// sendHook sends a session's hook to the laptop, keeping it meanwhile if it
// says the session waits, and dropping the one kept before if req outdates it.
func sendHook(ctx context.Context, l boxlayout.Layout, laptop Laptop, req linkproto.HookRequest) (linkproto.HookResult, error) {
	effect := effectOf(req.Argv)
	if effect == hookOther {
		return laptop.Hook(ctx, req)
	}
	if err := os.MkdirAll(l.ActivityDir(), 0o700); err != nil {
		return linkproto.HookResult{}, fmt.Errorf("creating activity dir: %w", err)
	}
	var res linkproto.HookResult
	var sendErr error
	path := l.Undelivered(req.Session)
	// Under the lock, a kept hook never reaches cmux after one that outdates it.
	err := withLock(path, func() error {
		var kept linkproto.HookRequest
		found, err := jsonfile.Read(path, &kept)
		if err != nil {
			return err
		}
		if effect == hookAsks && found && effectOf(kept.Argv) == hookFinished {
			// The reminder that a finished turn waits; the finish says it all.
			res, sendErr = laptop.Hook(ctx, req)
			return nil
		}
		if effect == hookGoesOn {
			if err := removeIfThere(path); err != nil {
				return err
			}
			res, sendErr = laptop.Hook(ctx, req)
			return nil
		}
		if err := jsonfile.Write(path, req); err != nil {
			return err
		}
		if res, sendErr = laptop.Hook(ctx, req); undelivered(sendErr) {
			return nil
		}
		return removeIfThere(path)
	})
	return res, errors.Join(sendErr, err)
}

// deliverKeptHooks sends the sessions' kept hooks until ctx ends.
func deliverKeptHooks(ctx context.Context, l boxlayout.Layout, laptop Laptop, poll time.Duration, logf func(string, ...any)) {
	tick := time.NewTicker(poll)
	defer tick.Stop()
	offers := backoff{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		paths, err := filepath.Glob(l.Undelivered("*"))
		if err != nil {
			logf("kept hooks: %v", err)
			return
		}
		for _, path := range paths {
			if !offers.due(path, time.Now()) {
				continue
			}
			err := deliverKeptHook(ctx, path, laptop)
			// The laptop logs why.
			refused := errors.Is(err, linkproto.ErrNotTaken)
			offers.offered(path, !refused, time.Now())
			if err != nil && !refused {
				logf("kept hook %s: %v", strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)), err)
			}
		}
	}
}

// deliverKeptHook sends the hook kept at path, unless the session is sending
// one itself. It stays for the next try only if cmux never got it, which is
// an error only when cmux did not take it.
func deliverKeptHook(ctx context.Context, path string, laptop Laptop) error {
	lock, err := os.OpenFile(lockPath(path), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil
		}
		return fmt.Errorf("locking: %w", err)
	}
	var req linkproto.HookRequest
	found, err := jsonfile.Read(path, &req)
	if err != nil {
		// It will never read; the session's next one takes its place.
		return errors.Join(err, removeIfThere(path))
	}
	if !found {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, undeliveredTimeout)
	defer cancel()
	res, err := laptop.Hook(ctx, req)
	if errors.Is(err, linkproto.ErrNotTaken) {
		return err
	}
	if undelivered(err) {
		return nil
	}
	if err == nil && res.ExitCode != 0 {
		err = fmt.Errorf("cmux exited %d: %s", res.ExitCode, strings.TrimSpace(string(res.Stderr)))
	}
	return errors.Join(err, removeIfThere(path))
}
