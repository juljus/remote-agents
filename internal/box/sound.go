package box

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"remote-agents/internal/boxlayout"
	"remote-agents/internal/sound"
	"remote-agents/internal/spec"
)

// pulseServerEnvVar is where PulseAudio's clients, and ALSA's through its
// pulse plugin, find the session's sound server.
const pulseServerEnvVar = "PULSE_SERVER"

// soundServerWait is how long a bridge waits for a session that is starting
// to have its sound server up.
const soundServerWait = 10 * time.Second

// pactlTimeout bounds one question to the sound server.
const pactlTimeout = 5 * time.Second

// Delays asked of the sound server for each direction: enough to ride out
// scheduling, too short to hear.
const (
	micLatency     = 40 * time.Millisecond
	speakerLatency = 20 * time.Millisecond
)

// micBacklog is the most late microphone audio kept after a stall of the link.
const micBacklog = 500 * time.Millisecond

const (
	// micTail is how long after its time sound may still be on its way to the
	// program that records: the server's delay and the program's own.
	micTail = 200 * time.Millisecond
	// micPipe is the pipe's size, 85 ms of audio.
	micPipe = 4096
	// holdSilence ends a hold whose laptop sends nothing; its ssh gives a
	// dead link up sooner.
	holdSilence = 8 * time.Second
)

// Each session has a sound server of its own, whose default devices are the
// session's: some programs, Codex's voice among them, pass on no choice of
// device but only the server. The speaker discards what is played but for its
// monitor, and the microphone hears what is played into micInput.
const (
	speaker  = "speaker"
	mic      = "mic"
	micInput = "mic_in"
)

// soundScript is the server's startup script.
func soundScript(socket string) string {
	format := fmt.Sprintf("rate=%d channels=1", 2*sound.Rate)
	return strings.Join([]string{
		"load-module module-native-protocol-unix auth-anonymous=1 auth-cookie-enabled=0 socket=" + socket,
		"load-module module-null-sink sink_name=" + speaker + " " + format,
		"load-module module-null-sink sink_name=" + micInput + " " + format,
		"load-module module-remap-source source_name=" + mic + " master=" + micInput + ".monitor",
		"set-default-sink " + speaker,
		"set-default-source " + mic,
	}, "\n") + "\n"
}

// startSoundServer runs session's sound server until the returned function
// ends it. It is ready a moment later; what it says goes to its log.
func startSoundServer(l boxlayout.Layout, session string) (func() error, error) {
	path, err := exec.LookPath("pulseaudio")
	if err != nil {
		return nil, err
	}
	dir := l.SoundDir(session)
	// A launcher killed outright leaves its server's files behind.
	if err := os.RemoveAll(dir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	script := filepath.Join(dir, "sound.pa")
	if err := os.WriteFile(script, []byte(soundScript(l.SoundSocket(session))), 0o600); err != nil {
		return nil, err
	}
	log, err := os.Create(filepath.Join(dir, "log"))
	if err != nil {
		return nil, err
	}
	defer log.Close()
	cmd := exec.Command(path, "-n", "-F", script, "--daemonize=no", "--use-pid-file=no", "--exit-idle-time=-1", "--disable-shm=yes", "--log-target=stderr")
	// PulseAudio claims a name on the user's D-Bus and gives up when another
	// server has it; with no bus to reach, every session can have one.
	cmd.Env = append(os.Environ(), "PULSE_RUNTIME_PATH="+dir, "PULSE_STATE_PATH="+dir, "DBUS_SESSION_BUS_ADDRESS=unix:path=/dev/null")
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = helperProcAttr()
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return func() error {
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return fmt.Errorf("ending the sound server: %w", err)
		}
		// Killed, it has no other status to report.
		_ = cmd.Wait()
		return os.RemoveAll(dir)
	}, nil
}

// awaitSoundServer waits until session's server has its devices.
func awaitSoundServer(ctx context.Context, l boxlayout.Layout, session string) error {
	deadline := time.Now().Add(soundServerWait)
	for {
		sources, err := listShort(l, session, "sources")
		if err == nil && slices.ContainsFunc(sources, func(d listed) bool { return d[1] == mic }) {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.Join(errors.New("the session has no sound server"), err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func soundCommand(ctx context.Context, l boxlayout.Layout, session, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), pulseServerEnvVar+"=unix:"+l.SoundSocket(session))
	cmd.WaitDelay = time.Second
	return cmd
}

func pactl(l boxlayout.Layout, session string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), pactlTimeout)
	defer cancel()
	var stderr strings.Builder
	cmd := soundCommand(ctx, l, session, "pactl", args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("pactl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// listed is one line of a short pactl listing.
type listed []string

func listShort(l boxlayout.Layout, session, what string) ([]listed, error) {
	out, err := pactl(l, session, "list", "short", what)
	if err != nil {
		return nil, err
	}
	return parseShort(out), nil
}

func parseShort(out string) []listed {
	var all []listed
	for line := range strings.Lines(out) {
		if fields := strings.Split(strings.TrimRight(line, "\n"), "\t"); len(fields) > 1 {
			all = append(all, fields)
		}
	}
	return all
}

// soundDemand tells whether programs record from the microphone and play to
// the speaker, from short listings of the server.
func soundDemand(sources, sourceOutputs, sinks, sinkInputs []listed) sound.State {
	return sound.State{
		Record: inUse(mic, sources, sourceOutputs),
		Play:   inUse(speaker, sinks, sinkInputs),
	}
}

// inUse reports whether one of streams is on the device called name.
func inUse(name string, devices, streams []listed) bool {
	for _, d := range devices {
		if d[1] != name {
			continue
		}
		for _, s := range streams {
			if s[1] == d[0] {
				return true
			}
		}
	}
	return false
}

func readDemand(l boxlayout.Layout, session string) (sound.State, error) {
	var lists [4][]listed
	var errs [4]error
	var wg sync.WaitGroup
	for i, what := range []string{"sources", "source-outputs", "sinks", "sink-inputs"} {
		wg.Go(func() { lists[i], errs[i] = listShort(l, session, what) })
	}
	wg.Wait()
	if err := errors.Join(errs[:]...); err != nil {
		return sound.State{}, err
	}
	return soundDemand(lists[0], lists[1], lists[2], lists[3]), nil
}

// Sound carries session's microphone and speaker over in and out until in
// ends. It tells the laptop when programs start and stop recording and
// playing, passes on what they play, and plays the laptop's microphone to
// them. While no laptop is there, they record silence.
func Sound(ctx context.Context, l boxlayout.Layout, session string, in io.Reader, out io.Writer, logf func(string, ...any)) error {
	if err := spec.ValidSessionName(session); err != nil {
		return err
	}
	if err := awaitSoundServer(ctx, l, session); err != nil {
		return err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	var wg sync.WaitGroup
	defer func() {
		cancel(nil)
		wg.Wait()
	}()
	w := sound.NewWriter(out)
	heard := sound.NewQueue(micBacklog)
	// talking: the user still holds the key, as far as has arrived.
	var talking atomic.Bool
	wg.Go(func() {
		if err := playMicrophone(ctx, l, session, heard, &talking, w, logf); err != nil {
			cancel(err)
		}
	})
	defer heard.Close()
	changes, err := soundChanges(ctx, l, session, &wg, cancel)
	if err != nil {
		return err
	}
	// The read of in may outlast this function; the process ends then.
	go func() {
		r := bufio.NewReader(in)
		holding := false
		silent := time.AfterFunc(time.Hour, func() { cancel(errors.New("the laptop went silent while holding a key")) })
		defer silent.Stop()
		for {
			f, err := sound.Read(r)
			if errors.Is(err, io.EOF) {
				cancel(errLaptopGone)
				return
			}
			if err == nil {
				switch f.Kind {
				case sound.Audio:
				case sound.Hold:
					holding, err = f.Held()
					talking.Store(holding)
				default:
					err = fmt.Errorf("unexpected sound frame %q from the laptop", f.Kind)
				}
			}
			if err != nil {
				cancel(fmt.Errorf("reading from the laptop: %w", err))
				return
			}
			if holding {
				silent.Reset(holdSilence)
			} else {
				silent.Reset(time.Hour)
			}
			if f.Kind == sound.Audio && !holding {
				heard.PutLive(f.Payload)
			} else {
				heard.Put(f)
			}
		}
	}()

	var playing atomic.Bool
	wg.Go(func() {
		if err := relaySpeaker(ctx, l, session, w, &playing); err != nil {
			cancel(err)
		}
	})
	var told sound.State
	for {
		now, err := readDemand(l, session)
		if err != nil {
			return err
		}
		if now != told {
			if err := w.Write(now.Frame(sound.Demand)); err != nil {
				return err
			}
		}
		told = now
		playing.Store(now.Play)
		select {
		case <-ctx.Done():
			if cause := context.Cause(ctx); !errors.Is(cause, errLaptopGone) && !errors.Is(cause, context.Canceled) {
				return cause
			}
			return nil
		case <-changes:
		}
	}
}

var errLaptopGone = errors.New("the laptop hung up")

// soundChanges signals after streams come or go on the server.
func soundChanges(ctx context.Context, l boxlayout.Layout, session string, wg *sync.WaitGroup, cancel context.CancelCauseFunc) (<-chan struct{}, error) {
	cmd := soundCommand(ctx, l, session, "pactl", "subscribe")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("following the sound server: %w", err)
	}
	changes := make(chan struct{}, 1)
	wg.Go(func() {
		lines := bufio.NewScanner(stdout)
		for lines.Scan() {
			if !streamChanged(lines.Text()) {
				continue
			}
			select {
			case changes <- struct{}{}:
			default:
			}
		}
		err := errors.Join(lines.Err(), cmd.Wait())
		cancel(fmt.Errorf("the sound server went away: %w", err))
	})
	return changes, nil
}

// streamChanged picks, from pactl subscribe's events, a stream that came or went.
func streamChanged(event string) bool {
	return (strings.Contains(event, "'new'") || strings.Contains(event, "'remove'")) &&
		(strings.Contains(event, "source-output") || strings.Contains(event, "sink-input"))
}

func latencyArg(d time.Duration) string { return fmt.Sprintf("--latency-msec=%d", d.Milliseconds()) }

var pcmArgs = []string{"--raw", "--format=s16le", "--channels=1", fmt.Sprintf("--rate=%d", sound.Rate)}

// playMicrophone plays what the laptop's microphone hears to the session's,
// and holds the space bar from where the user pressed it in that sound to where they let go.
func playMicrophone(ctx context.Context, l boxlayout.Layout, session string, heard *sound.Queue, talking *atomic.Bool, laptop *sound.Writer, logf func(string, ...any)) error {
	cmd := soundCommand(ctx, l, session, "pacat", append([]string{"--playback", "--device=" + micInput, latencyArg(micLatency)}, pcmArgs...)...)
	stdinR, stdin, err := os.Pipe()
	if err != nil {
		return err
	}
	if err := setPipeSize(stdin, micPipe); err != nil {
		return errors.Join(fmt.Errorf("sizing the microphone's pipe: %w", err), stdinR.Close(), stdin.Close())
	}
	cmd.Stdin = stdinR
	err = errors.Join(cmd.Start(), stdinR.Close())
	if err != nil {
		return errors.Join(fmt.Errorf("starting the microphone: %w", err), stdin.Close())
	}
	var letGo func() error
	release := func() {
		if letGo == nil {
			return
		}
		if err := letGo(); err != nil {
			logf("letting go of the key: %v", err)
		}
		letGo = nil
	}
	defer release()
	pace := pacer{write: func(p []byte) error { _, err := stdin.Write(p); return err }, waiting: heard.Waiting, now: time.Now,
		sleep: func(d time.Duration) {
			select {
			case <-time.After(d):
			case <-ctx.Done():
			}
		}}
	pace.begin(callCushion)
	dictating := false
	werr := heard.Drain(func(f sound.Frame) error {
		if f.Kind == sound.Audio {
			return pace.play(f.Payload, func() bool { return ctx.Err() != nil || dictating && !talking.Load() })
		}
		held, err := f.Held()
		if err != nil {
			return err
		}
		dictating = held
		if !held {
			if err := pace.finish(); err != nil {
				return err
			}
			pace.sleep(micTail)
			release()
			pace.begin(callCushion)
			return nil
		}
		pace.begin(dictationCushion)
		if letGo, err = holdKey(l, session); err != nil {
			// The laptop goes on sending the key's repeats itself.
			logf("not holding the key for the session: %v", err)
			return nil
		}
		return laptop.Write(sound.HoldFrame(true))
	})
	err = errors.Join(werr, stdin.Close(), cmd.Wait())
	if ctx.Err() != nil || err == nil {
		return nil
	}
	return fmt.Errorf("playing the microphone: %w", err)
}

// relaySpeaker sends the speaker's sound while playing is set, until ctx
// ends. It listens throughout: the server renders as far ahead as its most
// patient client lets it, so a listener that came with the sound would miss
// the start.
func relaySpeaker(ctx context.Context, l boxlayout.Layout, session string, w *sound.Writer, playing *atomic.Bool) error {
	cmd := soundCommand(ctx, l, session, "parec", append([]string{"--device=" + speaker + ".monitor", latencyArg(speakerLatency)}, pcmArgs...)...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting the speaker: %w", err)
	}
	send := func(p []byte) error {
		if !playing.Load() {
			return nil
		}
		return w.Write(sound.Frame{Kind: sound.Audio, Payload: p})
	}
	err = errors.Join(sound.Chunks(stdout, send), cmd.Wait())
	if ctx.Err() != nil {
		return nil
	}
	return fmt.Errorf("the speaker's sound ended: %w", err)
}
