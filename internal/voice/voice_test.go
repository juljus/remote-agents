package voice

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"remote-agents/internal/laptopfiles"
	"remote-agents/internal/reconnect"
	"remote-agents/internal/sound"
)

// fakeHelperEnv has the test binary act as the audio helper: it hears a
// steady tone while told to record, and sends back what it plays, marked.
const fakeHelperEnv = "RA_FAKE_AUDIO_HELPER"

func TestMain(m *testing.M) {
	switch os.Getenv(fakeHelperEnv) {
	case "works":
		fakeHelper()
		os.Exit(0)
	case "dies":
		if _, err := sound.Read(os.Stdin); err != nil {
			os.Exit(3)
		}
		fmt.Fprintln(os.Stderr, "killed by macOS")
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func fakeHelper() {
	w := sound.NewWriter(os.Stdout)
	states := make(chan sound.State)
	go func() {
		for {
			f, err := sound.Read(os.Stdin)
			if err != nil {
				os.Exit(0)
			}
			if s, err := f.State(); f.Kind == sound.Configure && err == nil {
				states <- s
			} else if f.Kind == sound.Audio {
				// The only way out of the helper that the test can see is a problem.
				w.Write(sound.Frame{Kind: sound.Problem, Payload: append([]byte("played "), f.Payload...)})
			}
		}
	}()
	var s sound.State
	for {
		select {
		case s = <-states:
		case <-time.After(5 * time.Millisecond):
			if s.Record {
				w.Write(sound.Frame{Kind: sound.Audio, Payload: []byte("tone")})
			}
		}
	}
}

// rig is a Voice whose box and user are the test.
type rig struct {
	t         *testing.T
	v         *Voice
	box       *sound.Writer
	heard     chan []byte
	holds     chan bool
	recording chan bool
	notices   chan string
	asked     chan struct{}
	answer    chan error
	drop      chan struct{}
	connected chan struct{}
}

func newRig(t *testing.T, helper string) *rig {
	r := &rig{t: t, heard: make(chan []byte, 10000), holds: make(chan bool, 100), recording: make(chan bool, 100), notices: make(chan string, 100),
		asked: make(chan struct{}, 100), answer: make(chan error), drop: make(chan struct{}), connected: make(chan struct{}, 10)}
	r.v = &Voice{
		Connect: func(ctx context.Context, stdin io.Reader, stdout io.Writer) reconnect.Result {
			r.box = sound.NewWriter(stdout)
			r.connected <- struct{}{}
			go func() {
				for {
					f, err := sound.Read(stdin)
					if err != nil {
						return
					}
					if f.Kind == sound.Hold {
						held, err := f.Held()
						if err != nil {
							t.Error(err)
						}
						r.holds <- held
						continue
					}
					r.heard <- f.Payload
				}
			}()
			select {
			case <-ctx.Done():
			case <-r.drop:
			}
			return reconnect.Result{Transport: true, Detail: "connection closed"}
		},
		Helper: func() *exec.Cmd {
			cmd := exec.Command(os.Args[0])
			cmd.Env = append(os.Environ(), fakeHelperEnv+"="+helper)
			return cmd
		},
		Approver: laptopfiles.ApproverFunc(func(ctx context.Context, reason string) error {
			r.asked <- struct{}{}
			select {
			case err := <-r.answer:
				return err
			case <-ctx.Done():
				return ctx.Err()
			}
		}),
		Recording: func(on bool) { r.recording <- on },
		Notify:    func(s string) { r.notices <- s },
		Logf:      t.Logf,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.v.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("Run did not end")
		}
	})
	await(t, "a connection", r.connected)
	return r
}

func await[T any](t *testing.T, what string, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("waited in vain for %s", what)
		panic("unreachable")
	}
}

func (r *rig) demand(s sound.State) {
	r.t.Helper()
	if err := r.box.Write(s.Frame(sound.Demand)); err != nil {
		r.t.Fatal(err)
	}
}

// silent fails if the box hears anything for a while.
func (r *rig) silent(why string) {
	r.t.Helper()
	// What was under way when the microphone closed still lands.
	time.Sleep(50 * time.Millisecond)
	for len(r.heard) > 0 {
		<-r.heard
	}
	time.Sleep(200 * time.Millisecond)
	if n := len(r.heard); n > 0 {
		r.t.Fatalf("%s, but the box heard %d chunks", why, n)
	}
}

func (r *rig) holdSpace(until <-chan struct{}) {
	for {
		select {
		case <-until:
			return
		case <-time.After(30 * time.Millisecond):
			r.v.Saw([]byte(" "))
		}
	}
}

func TestVoiceDictation(t *testing.T) {
	r := newRig(t, "works")
	release := make(chan struct{})
	go r.holdSpace(release)
	r.demand(sound.State{Record: true})
	if got := await(t, "the microphone", r.heard); string(got) != "tone" {
		t.Fatalf("heard %q", got)
	}
	if !await(t, "the recording mark", r.recording) {
		t.Fatal("the mark said not recording")
	}
	close(release)
	if await(t, "the mark to go", r.recording) {
		t.Fatal("the mark came twice")
	}
	r.silent("space was let go")
	if len(r.asked) > 0 {
		t.Fatal("dictation asked for approval")
	}
}

func TestVoiceTellsTheBoxOfTheHoldAndThenKeepsItsRepeats(t *testing.T) {
	r := newRig(t, "works")
	press := func() bool { time.Sleep(30 * time.Millisecond); return r.v.Saw([]byte(" ")) }
	for range 5 {
		if press() {
			t.Fatal("kept a space before anything recorded")
		}
	}
	r.demand(sound.State{Record: true})
	for len(r.holds) == 0 {
		if press() {
			t.Fatal("kept a space before the box held the key")
		}
	}
	if !<-r.holds {
		t.Fatal("the hold began with a release")
	}
	if err := r.box.Write(sound.HoldFrame(true)); err != nil {
		t.Fatal(err)
	}
	kept := false
	for end := time.Now().Add(3 * time.Second); !kept && time.Now().Before(end); {
		kept = press()
	}
	if !kept {
		t.Fatal("the repeats still go to the box")
	}
	if r.v.Saw([]byte("x")) {
		t.Fatal("kept another key")
	}
	if await(t, "the release", r.holds) {
		t.Fatal("held twice")
	}
	if r.v.Saw([]byte(" ")) {
		t.Fatal("kept a space typed after the hold")
	}
}

func TestVoiceCallAsksThenHearsAndPlays(t *testing.T) {
	r := newRig(t, "works")
	r.demand(sound.State{Record: true, Play: true})
	await(t, "the prompt", r.asked)
	r.silent("nobody allowed the call yet")
	r.answer <- nil
	await(t, "the microphone", r.heard)
	if err := r.box.Write(sound.Frame{Kind: sound.Audio, Payload: []byte("hello!")}); err != nil {
		t.Fatal(err)
	}
	if got := await(t, "the sound played", r.notices); got != "voice: played hello!" {
		t.Fatalf("notice %q", got)
	}
	r.demand(sound.State{})
	r.silent("the call ended")
}

func TestVoiceDeclinedCallPausesPrompts(t *testing.T) {
	r := newRig(t, "works")
	r.demand(sound.State{Record: true})
	await(t, "the prompt", r.asked)
	r.answer <- fmt.Errorf("%w: cancelled", laptopfiles.ErrDeclined)
	await(t, "a notice", r.notices)
	r.silent("the user declined")
	r.demand(sound.State{})
	r.demand(sound.State{Record: true})
	if got := await(t, "a notice of the pause", r.notices); !strings.Contains(got, "you declined it") {
		t.Fatalf("notice %q", got)
	}
	if len(r.asked) > 0 {
		t.Fatal("asked again right after a no")
	}
	r.silent("prompts are paused")
}

func TestVoiceSurvivesADyingHelperWithoutRestartingItInALoop(t *testing.T) {
	r := newRig(t, "dies")
	r.demand(sound.State{Play: true})
	if got := await(t, "a notice", r.notices); !strings.Contains(got, "killed by macOS") {
		t.Fatalf("notice %q", got)
	}
	time.Sleep(300 * time.Millisecond)
	if len(r.notices) > 0 {
		t.Fatalf("it started again: %q", <-r.notices)
	}
}

func TestVoiceADroppedLinkClosesTheMicrophoneAndConnectsAgain(t *testing.T) {
	r := newRig(t, "works")
	r.demand(sound.State{Record: true})
	await(t, "the prompt", r.asked)
	r.answer <- nil
	await(t, "the microphone", r.heard)
	await(t, "the mark", r.recording)
	r.drop <- struct{}{}
	if await(t, "the mark to go", r.recording) {
		t.Fatal("still recording without a link")
	}
	await(t, "another connection", r.connected)
	r.demand(sound.State{Record: true})
	await(t, "a prompt of the new connection", r.asked)
}

func TestReadBoxRefusesWhatTheBoxMayNotSend(t *testing.T) {
	var buf bytes.Buffer
	if err := sound.NewWriter(&buf).Write(sound.State{Record: true}.Frame(sound.Configure)); err != nil {
		t.Fatal(err)
	}
	if err := readBox(context.Background(), &buf, nil, nil, &helper{}); err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("err = %v", err)
	}
}

func TestAMicrophoneThatWakesUpIsNotHearingYet(t *testing.T) {
	silence := make([]byte, sound.ChunkBytes)
	var w waking
	for range 10 {
		if w.hears(silence) {
			t.Fatal("silence counts as hearing")
		}
	}
	if !w.hears([]byte{0, 0, 1, 0}) {
		t.Fatal("sound does not count as hearing")
	}
	w = waking{}
	n := 0
	for !w.hears(silence) {
		n++
	}
	if n != 24 {
		t.Fatalf("a muted microphone is marked after %d chunks", n+1)
	}
}

func TestVoiceMarksTheRecordingOnlyOnceItHears(t *testing.T) {
	r := newRig(t, "works")
	release := make(chan struct{})
	go r.holdSpace(release)
	time.Sleep(200 * time.Millisecond)
	if len(r.recording) > 0 || len(r.heard) > 0 {
		t.Fatal("holding space alone opened the microphone")
	}
	r.demand(sound.State{Record: true})
	await(t, "the microphone", r.heard)
	if !await(t, "the recording mark", r.recording) {
		t.Fatal("the mark said not recording")
	}
	close(release)
	if await(t, "the mark to go", r.recording) {
		t.Fatal("the mark came twice")
	}
}
