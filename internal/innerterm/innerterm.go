// Package innerterm puts a terminal of our own between the user's and a
// program, so that keystrokes pass through us first.
package innerterm

import (
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// inner is the terminal one attempt's ssh reads instead of the user's, so
// this process sees every keystroke first. ssh puts it in raw mode, as it
// would the user's, and takes its size from it.
type Terminal struct {
	// master is non-blocking, so closing it ends a write or read in flight.
	master *os.File
	Slave  *os.File
	// drained is closed once nothing reads master any more.
	drained chan struct{}
}

// Open makes an inner terminal of outer's size. Nothing but ssh's own
// use of /dev/tty writes to it; that output goes to out.
func Open(outer *os.File, out io.Writer, logf func(format string, args ...any)) (*Terminal, error) {
	m, slave, err := pty.Open()
	if err != nil {
		return nil, fmt.Errorf("opening a terminal for ssh: %w", err)
	}
	// os.File reads a descriptor that is non-blocking when wrapped through the poller.
	fd, err := unix.Dup(int(m.Fd()))
	if err = errors.Join(err, m.Close()); err != nil {
		return nil, errors.Join(fmt.Errorf("duplicating terminal: %w", err), slave.Close())
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		return nil, errors.Join(fmt.Errorf("making terminal non-blocking: %w", err), unix.Close(fd), slave.Close())
	}
	t := &Terminal{master: os.NewFile(uintptr(fd), "ptmx"), Slave: slave, drained: make(chan struct{})}
	go func() {
		defer close(t.drained)
		// Closing either end ends the copy with one of these.
		if _, err := io.Copy(out, t.master); err != nil && !errors.Is(err, os.ErrClosed) && !errors.Is(err, syscall.EIO) {
			logf("relaying ssh's terminal output: %v", err)
		}
	}()
	// Raw before ssh starts, so input that arrives first is neither echoed nor edited.
	if _, err := term.MakeRaw(int(slave.Fd())); err != nil {
		return nil, errors.Join(fmt.Errorf("making ssh's terminal raw: %w", err), t.Close())
	}
	if err := pty.InheritSize(outer, slave); err != nil {
		return nil, errors.Join(fmt.Errorf("sizing ssh's terminal: %w", err), t.Close())
	}
	return t, nil
}

func (t *Terminal) Write(p []byte) (int, error) { return t.master.Write(p) }

// Resize gives the terminal outer's size.
func (t *Terminal) Resize(outer *os.File) error { return pty.InheritSize(outer, t.Slave) }

// Hangup ends the terminal for the program that still uses it.
func (t *Terminal) Hangup() {
	// Only a terminal closed already fails.
	_ = t.master.Close()
}

// Close ends the terminal once ssh has exited.
func (t *Terminal) Close() error {
	err := errors.Join(t.Slave.Close(), t.master.Close())
	<-t.drained
	return err
}
