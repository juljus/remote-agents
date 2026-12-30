package voice

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"

	"remote-agents/internal/sound"
)

// helper runs the process that records and plays, so that nothing the audio
// system does to it, such as macOS ending a process that may not have the
// microphone, touches the session. It starts when first needed; one that
// ended starts again only when it is told something new, not over and over.
type helper struct {
	command func() *exec.Cmd
	// heard takes what the microphone hears; problem what goes wrong.
	heard   func(pcm []byte)
	problem func(error)

	mu      sync.Mutex
	running *helperRun
	state   sound.State
}

type helperRun struct {
	w     *sound.Writer
	stdin io.Closer
	done  chan struct{}
}

// getReady starts the helper, which sets up what recording takes without
// opening the microphone.
func (h *helper) getReady() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.running != nil {
		return nil
	}
	run, err := h.start()
	if err != nil {
		return err
	}
	h.running = run
	return run.w.Write(h.state.Frame(sound.Configure))
}

// set has the helper record and play as s says.
func (h *helper) set(s sound.State) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s == h.state {
		return nil
	}
	if h.running == nil && s == (sound.State{}) {
		h.state = s
		return nil
	}
	if h.running == nil {
		run, err := h.start()
		if err != nil {
			return err
		}
		h.running = run
	}
	h.state = s
	return h.running.w.Write(s.Frame(sound.Configure))
}

// play plays pcm if the helper is playing.
func (h *helper) play(pcm []byte) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.running == nil || !h.state.Play {
		return nil
	}
	return h.running.w.Write(sound.Frame{Kind: sound.Audio, Payload: pcm})
}

func (h *helper) start() (*helperRun, error) {
	cmd := h.command()
	var stderr strings.Builder
	cmd.Stderr = &stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting the audio helper: %w", err)
	}
	run := &helperRun{w: sound.NewWriter(stdin), stdin: stdin, done: make(chan struct{})}
	go func() {
		defer close(run.done)
		readErr := h.read(stdout)
		waitErr := cmd.Wait()
		h.mu.Lock()
		ours := h.running == run
		if ours {
			h.running = nil
		}
		h.mu.Unlock()
		if ours {
			h.problem(fmt.Errorf("the audio helper ended: %w: %s", errors.Join(readErr, waitErr), strings.TrimSpace(stderr.String())))
		}
	}()
	return run, nil
}

func (h *helper) read(r io.Reader) error {
	br := bufio.NewReader(r)
	for {
		f, err := sound.Read(br)
		switch {
		case errors.Is(err, io.EOF):
			return nil
		case err != nil:
			return err
		case f.Kind == sound.Audio:
			h.heard(f.Payload)
		case f.Kind == sound.Problem:
			h.problem(errors.New(string(f.Payload)))
		default:
			return fmt.Errorf("unexpected frame %q from the audio helper", f.Kind)
		}
	}
}

// close ends the helper, and with it any recording.
func (h *helper) close() {
	h.mu.Lock()
	run := h.running
	h.running, h.state = nil, sound.State{}
	h.mu.Unlock()
	if run != nil {
		run.stdin.Close()
		<-run.done
	}
}
