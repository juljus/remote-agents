package box

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"golang.org/x/term"

	"remote-agents/internal/boxlayout"
	"remote-agents/internal/innerterm"
)

// Agents tell that the user lets go of the space bar by a gap in its repeats,
// as a terminal reports no release. A gap is also what a link that stalls for
// a moment leaves. So while the user dictates, the box repeats the key itself,
// until the laptop says it was let go and the session has heard every word.

// keyRepeat is how often a held key repeats.
const keyRepeat = 50 * time.Millisecond

// keyboardWait bounds how long an attached terminal takes to answer a hold.
const keyboardWait = 2 * time.Second

// keyboard passes the user's keystrokes on to a terminal of its own.
type keyboard struct {
	out io.Writer

	mu       sync.Mutex
	released *sync.Cond
	held     int
}

func newKeyboard(out io.Writer) *keyboard {
	k := &keyboard{out: out}
	k.released = sync.NewCond(&k.mu)
	return k
}

// Write passes on what the user typed. While the space bar is held, the
// repeats that still come are spare, and anything else waits its turn.
func (k *keyboard) Write(p []byte) (int, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.held > 0 && len(bytes.Trim(p, " ")) == 0 {
		return len(p), nil
	}
	for k.held > 0 {
		k.released.Wait()
	}
	return k.out.Write(p)
}

// hold repeats the space bar until done is closed.
func (k *keyboard) hold(done <-chan struct{}) error {
	k.mu.Lock()
	k.held++
	k.mu.Unlock()
	defer func() {
		k.mu.Lock()
		defer k.mu.Unlock()
		k.held--
		k.released.Broadcast()
	}()
	tick := time.NewTicker(keyRepeat)
	defer tick.Stop()
	for {
		if _, err := k.out.Write([]byte(" ")); err != nil {
			return err
		}
		select {
		case <-done:
			return nil
		case <-tick.C:
		}
	}
}

// serve holds the key for each connection for as long as it is open.
func (k *keyboard) serve(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer conn.Close()
			done := make(chan struct{})
			go func() {
				defer close(done)
				// Nothing is sent; the read ends with the connection.
				_, _ = io.Copy(io.Discard, conn)
			}()
			if _, err := conn.Write([]byte{1}); err != nil {
				return
			}
			// A terminal that takes no more keys is closing.
			_ = k.hold(done)
		}()
	}
}

// listenKeyboard listens at path in place of an earlier terminal of the
// session. The returned function ends it and leaves a later one's socket alone.
func listenKeyboard(path string) (net.Listener, func() error, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, nil, err
	}
	tmp := fmt.Sprintf("%s.%d", path, os.Getpid())
	if err := removeIfThere(tmp); err != nil {
		return nil, nil, err
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: tmp, Net: "unix"})
	if err != nil {
		return nil, nil, err
	}
	ln.SetUnlinkOnClose(false)
	owned, err := os.Stat(tmp)
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		return nil, nil, errors.Join(err, ln.Close(), removeIfThere(tmp))
	}
	return ln, func() error {
		err := ln.Close()
		if now, serr := os.Stat(path); serr == nil && os.SameFile(now, owned) {
			err = errors.Join(err, removeIfThere(path))
		}
		return err
	}, nil
}

// OpenKeyboard puts a terminal between stdin, the user's, and what attaches
// to session, which reads the returned file. The returned function gives
// stdin back as it was.
func OpenKeyboard(l boxlayout.Layout, session string, stdin *os.File, stdout io.Writer, logf func(string, ...any)) (*os.File, func() error, error) {
	inner, err := innerterm.Open(stdin, stdout, logf)
	if err != nil {
		return nil, nil, err
	}
	original, err := term.MakeRaw(int(stdin.Fd()))
	if err != nil {
		return nil, nil, errors.Join(fmt.Errorf("making the terminal raw: %w", err), inner.Close())
	}
	ln, unlisten, err := listenKeyboard(l.Keyboard(session))
	if err != nil {
		return nil, nil, errors.Join(fmt.Errorf("listening for held keys: %w", err), term.Restore(int(stdin.Fd()), original), inner.Close())
	}
	k := newKeyboard(inner)
	go k.serve(ln)
	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	go func() {
		for range winch {
			if err := resizeInner(stdin, inner); err != nil {
				logf("resizing the session's terminal: %v", err)
			}
		}
	}()
	// The read outlasts the session; the process ends then.
	go func() {
		// However the read ends, the laptop is gone, and so the terminal is
		// for what reads it.
		_, _ = io.Copy(k, stdin)
		inner.Hangup()
	}()
	return inner.Slave, func() error {
		signal.Stop(winch)
		return errors.Join(unlisten(), term.Restore(int(stdin.Fd()), original), inner.Close())
	}, nil
}

// resizeInner gives inner the outer terminal's size. The kernel told this
// process group of the outer's change, perhaps before inner had it, so it is
// told once more; the size is then the same, and that ends it.
func resizeInner(outer *os.File, inner *innerterm.Terminal) error {
	cols, rows, err := term.GetSize(int(outer.Fd()))
	if err != nil {
		return err
	}
	if c, r, err := term.GetSize(int(inner.Slave.Fd())); err != nil || c == cols && r == rows {
		return err
	}
	if err := inner.Resize(outer); err != nil {
		return err
	}
	return syscall.Kill(0, syscall.SIGWINCH)
}

// holdKey keeps the space bar pressed in the terminal attached to session
// until the returned function lets go of it.
func holdKey(l boxlayout.Layout, session string) (func() error, error) {
	conn, err := net.DialTimeout("unix", l.Keyboard(session), keyboardWait)
	if err != nil {
		return nil, err
	}
	if err := conn.SetReadDeadline(time.Now().Add(keyboardWait)); err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	if _, err := io.ReadFull(conn, make([]byte, 1)); err != nil {
		return nil, errors.Join(fmt.Errorf("the terminal did not take the key: %w", err), conn.Close())
	}
	return conn.Close, nil
}
