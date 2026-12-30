package voice

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"remote-agents/internal/laptopfiles"
	"remote-agents/internal/reconnect"
	"remote-agents/internal/sound"
)

const (
	// retryDown and retryRefused pace new connections to the box: after the
	// link failed, and after the box had no sound for the session.
	retryDown    = 2 * time.Second
	retryRefused = 30 * time.Second
	// uplinkBacklog is the most microphone audio kept for a stalled link.
	uplinkBacklog = time.Second
)

// Voice gives one session the laptop's microphone and speaker.
type Voice struct {
	// Connect runs the box's side over stdin and stdout until ctx ends or it fails.
	Connect func(ctx context.Context, stdin io.Reader, stdout io.Writer) reconnect.Result
	// Helper is the command that records and plays.
	Helper func() *exec.Cmd
	// Approver asks the user before a call hears the microphone; Reason is what it asks.
	Approver laptopfiles.Approver
	Reason   string
	// Recording hears when the microphone starts and stops being heard.
	Recording func(bool)
	// Notify tells the user something, and Logf the log.
	Notify func(string)
	Logf   func(format string, args ...any)

	mu   sync.Mutex
	hold hold
	// boxHolds: the box keeps the space bar pressed for the session, so the
	// repeats, which a stalled link would hold up, need not go to it.
	boxHolds bool
	wake     chan struct{}
	once     sync.Once
}

func (v *Voice) init() { v.once.Do(func() { v.wake = make(chan struct{}, 1) }) }

// Saw takes each read of the user's keystrokes, as the terminal gave it, and
// reports whether it is only the held key's repeats, which the box has no use for.
func (v *Voice) Saw(p []byte) bool {
	v.init()
	now := time.Now()
	v.mu.Lock()
	before := v.hold.held(now)
	v.hold.saw(p, now)
	held := v.hold.held(now)
	changed := before != held
	spare := held && v.boxHolds && len(bytes.Trim(p, " ")) == 0
	v.mu.Unlock()
	if changed {
		v.stir()
	}
	return spare
}

// stir has serve look at things again.
func (v *Voice) stir() {
	select {
	case v.wake <- struct{}{}:
	default:
	}
}

func (v *Voice) setBoxHolds(holds bool) { v.mu.Lock(); defer v.mu.Unlock(); v.boxHolds = holds }

// Run serves the session until ctx ends, connecting again whenever the link drops.
func (v *Voice) Run(ctx context.Context) {
	v.init()
	last := ""
	// declined is when the user last declined a call: like every prompt of
	// the box's, the next waits out the cool-down.
	var declined time.Time
	for ctx.Err() == nil {
		began := time.Now()
		res, err := v.serve(ctx, &declined)
		if ctx.Err() != nil {
			return
		}
		wait, why := retryDown, res.Detail
		switch {
		case err != nil:
			why = err.Error()
		case res.Err != nil:
			wait, why = retryRefused, res.Err.Error()
		case !res.Transport:
			wait, why = retryRefused, fmt.Sprintf("the box has no sound for the session: %s (exit %d)", res.Detail, res.ExitCode)
		}
		if time.Since(began) > retryRefused {
			last = ""
		}
		if why != last {
			v.Logf("voice: %s", why)
			last = why
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}

// serve runs one connection to the box.
func (v *Voice) serve(ctx context.Context, declined *time.Time) (reconnect.Result, error) {
	ctx, cancel := context.WithCancel(ctx)
	// ssh reads its stdin straight from the pipe, so its exit is not held up by a copy.
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		cancel()
		return reconnect.Result{}, err
	}
	stdoutR, stdoutW := io.Pipe()
	ended := make(chan reconnect.Result, 1)
	go func() {
		res := v.Connect(ctx, stdinR, stdoutW)
		stdoutW.Close()
		stdinR.Close()
		ended <- res
	}()
	uplink := sound.NewQueue(uplinkBacklog)
	box := sound.NewWriter(stdinW)
	var sending sync.WaitGroup
	sending.Go(func() {
		// A failed write means the connection is over, which ended reports.
		_ = uplink.Drain(box.Write)
	})
	problems := make(chan error, 8)
	report := func(err error) {
		select {
		case problems <- err:
		default:
			v.Logf("voice: %v", err)
		}
	}
	// open guards the way from the microphone to the box.
	var open gate
	// hearing: the microphone hears since it was told to open.
	var hearing atomic.Bool
	var wakes waking
	h := &helper{command: v.Helper, problem: report, heard: func(p []byte) {
		way := open.now()
		if way == shut {
			wakes = waking{}
		} else if !hearing.Load() && wakes.hears(p) {
			hearing.Store(true)
			v.stir()
		}
		switch way {
		case toCall:
			uplink.PutLive(p)
		case toDictation:
			// Late words are still words: the box plays them all before it lets go of the key.
			uplink.Put(sound.Frame{Kind: sound.Audio, Payload: p})
		}
	}}
	demands := make(chan sound.State)
	holds := make(chan struct{})
	readErr := make(chan error, 1)
	go func() { readErr <- readBox(ctx, stdoutR, demands, holds, h) }()
	defer func() {
		open.set(shut)
		v.setBoxHolds(false)
		h.close()
		v.Recording(false)
		cancel()
		stdoutR.Close()
		uplink.Close()
		stdinW.Close()
		sending.Wait()
	}()

	var r rules
	var stopAsking context.CancelFunc
	answers := make(chan error, 1)
	defer func() {
		if stopAsking != nil {
			stopAsking()
		}
	}()
	was, marked := shut, false
	readied := false
	// unanswered counts the holds the box has yet to say it took over.
	unanswered := 0
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		now := time.Now()
		v.mu.Lock()
		d := r.decide(now, &v.hold)
		held := v.hold.held(now)
		v.mu.Unlock()
		// The agent is about to ask for the microphone, if it dictates.
		if held && !readied {
			if err := h.getReady(); err != nil {
				report(err)
			}
		}
		readied = held
		switch {
		case d.ask && stopAsking == nil:
			if left := laptopfiles.DeclineCoolDown - now.Sub(*declined); !declined.IsZero() && left > 0 {
				r.answered(false)
				v.Notify(fmt.Sprintf("microphone not opened: you declined it; it can ask again in %s", left.Round(time.Second)))
				continue
			}
			stopAsking = v.ask(ctx, answers)
		case !d.ask && stopAsking != nil:
			stopAsking()
			stopAsking = nil
			// The dismissed prompt's answer counts for nothing.
			<-answers
		}
		// The way closes before the helper stops, and opens before it starts.
		way := r.way(d)
		if way == toDictation && was != way {
			uplink.Put(sound.HoldFrame(true))
			unanswered++
		}
		if was == shut {
			hearing.Store(false)
		}
		open.set(way)
		if was == toDictation && was != way {
			v.setBoxHolds(false)
			uplink.Put(sound.HoldFrame(false))
		}
		// The mark tells the user they can speak.
		if on := way != shut && hearing.Load(); on != marked {
			marked = on
			v.Recording(on)
		}
		was = way
		if err := h.set(d.run); err != nil {
			report(err)
		}
		if !d.next.IsZero() {
			timer.Reset(time.Until(d.next))
		} else {
			timer.Reset(time.Hour)
		}
		select {
		case <-ctx.Done():
			return reconnect.Result{}, ctx.Err()
		case res := <-ended:
			return res, nil
		case err := <-readErr:
			if err != nil {
				return reconnect.Result{}, fmt.Errorf("reading the box's sound: %w", err)
			}
			readErr = nil
		case s := <-demands:
			r.demanded(s, time.Now())
		case <-holds:
			unanswered--
			v.setBoxHolds(was == toDictation && unanswered == 0)
		case err := <-answers:
			stopAsking()
			stopAsking = nil
			r.answered(err == nil)
			if errors.Is(err, laptopfiles.ErrDeclined) {
				*declined = time.Now()
			}
			if err != nil {
				v.Logf("voice: call not allowed: %v", err)
				v.Notify("microphone not opened: " + err.Error())
			}
		case err := <-problems:
			v.Logf("voice: %v", err)
			v.Notify("voice: " + err.Error())
		case <-v.wake:
		case <-timer.C:
		}
	}
}

// ask asks the user to allow a call, until the returned function dismisses the prompt.
func (v *Voice) ask(ctx context.Context, answers chan<- error) context.CancelFunc {
	ctx, cancel := context.WithCancel(ctx)
	go func() { answers <- v.Approver.Approve(ctx, v.Reason) }()
	return cancel
}

func readBox(ctx context.Context, r io.Reader, demands chan<- sound.State, holds chan<- struct{}, h *helper) error {
	br := bufio.NewReader(r)
	for {
		f, err := sound.Read(br)
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) {
			return nil
		}
		if err != nil {
			return err
		}
		switch f.Kind {
		case sound.Audio:
			if err := h.play(f.Payload); err != nil {
				h.problem(err)
			}
		case sound.Demand:
			s, err := f.State()
			if err != nil {
				return err
			}
			select {
			case demands <- s:
			case <-ctx.Done():
				return nil
			}
		case sound.Hold:
			if held, err := f.Held(); err != nil || !held {
				return errors.Join(errors.New("the box let go of a key"), err)
			}
			select {
			case holds <- struct{}{}:
			case <-ctx.Done():
				return nil
			}
		default:
			return fmt.Errorf("unexpected frame %q", f.Kind)
		}
	}
}

// mutedAfter is how much pure silence means a muted microphone, not one that
// still wakes up.
const mutedAfter = sound.BytesPerSec / 2

// waking follows a microphone that just opened, which may give pure silence
// for a moment before it hears.
type waking struct{ silent int }

func (w *waking) hears(pcm []byte) bool {
	if len(bytes.Trim(pcm, "\x00")) > 0 {
		return true
	}
	w.silent += len(pcm)
	return w.silent >= mutedAfter
}

// way is where the microphone's sound goes.
type way int

const (
	shut way = iota
	toDictation
	toCall
)

// gate is the way as the helper's goroutine reads it.
type gate struct {
	mu  sync.Mutex
	way way
}

func (g *gate) set(w way) { g.mu.Lock(); defer g.mu.Unlock(); g.way = w }

func (g *gate) now() way { g.mu.Lock(); defer g.mu.Unlock(); return g.way }
