package box

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"remote-agents/internal/boxlayout"
	"remote-agents/internal/sound"
	"remote-agents/internal/spec"
)

// PulseAudio's clients, and ALSA's through its pulse plugin, find the
// session's devices by these.
const (
	pulseServerEnvVar = "PULSE_SERVER"
	pulseSourceEnvVar = "PULSE_SOURCE"
	pulseSinkEnvVar   = "PULSE_SINK"
)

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

// Each session has a speaker, which discards what is played but for its
// monitor, and a microphone, which hears what is played into micInput.
func micInput(session string) string { return session + ".mic-in" }
func mic(session string) string      { return session + ".mic" }
func speaker(session string) string  { return session + ".speaker" }

func soundEnv(l boxlayout.Layout, session string) map[string]string {
	return map[string]string{
		pulseServerEnvVar: "unix:" + l.SoundSocket(),
		pulseSourceEnvVar: mic(session),
		pulseSinkEnvVar:   speaker(session),
	}
}

func soundCommand(ctx context.Context, l boxlayout.Layout, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), pulseServerEnvVar+"=unix:"+l.SoundSocket())
	cmd.WaitDelay = time.Second
	return cmd
}

func pactl(l boxlayout.Layout, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), pactlTimeout)
	defer cancel()
	var stderr strings.Builder
	cmd := soundCommand(ctx, l, "pactl", args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("pactl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// listed is one line of a short pactl listing.
type listed []string

func listShort(l boxlayout.Layout, what string) ([]listed, error) {
	out, err := pactl(l, "list", "short", what)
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

// soundModules are the modules that make a session's devices, in the order they load.
func soundModules(session string) [][]string {
	format := []string{fmt.Sprintf("rate=%d", 2*sound.Rate), "channels=1"}
	return [][]string{
		append([]string{"module-null-sink", "sink_name=" + speaker(session)}, format...),
		append([]string{"module-null-sink", "sink_name=" + micInput(session)}, format...),
		{"module-remap-source", "source_name=" + mic(session), "master=" + micInput(session) + ".monitor"},
	}
}

// deviceNames are the devices soundModules make.
func deviceNames(session string) []string {
	return []string{speaker(session), micInput(session), mic(session)}
}

// loadedFor returns the ids of the modules that made session's devices, by device.
func loadedFor(modules []listed, session string) map[string]string {
	ids := map[string]string{}
	for _, m := range modules {
		if len(m) < 3 {
			continue
		}
		for _, arg := range strings.Fields(m[2]) {
			for _, name := range deviceNames(session) {
				if arg == "sink_name="+name || arg == "source_name="+name {
					ids[name] = m[0]
				}
			}
		}
	}
	return ids
}

// addSoundDevices makes the devices session lacks. The session's launcher and
// a bridge may both be at it; whichever comes second finds the device there.
func addSoundDevices(l boxlayout.Layout, session string) error {
	modules, err := listShort(l, "modules")
	if err != nil {
		return err
	}
	have := loadedFor(modules, session)
	for i, name := range deviceNames(session) {
		if have[name] != "" {
			continue
		}
		if _, err := pactl(l, append([]string{"load-module"}, soundModules(session)[i]...)...); err != nil {
			modules, lerr := listShort(l, "modules")
			if lerr != nil {
				return errors.Join(err, lerr)
			}
			if loadedFor(modules, session)[name] == "" {
				return err
			}
		}
	}
	return nil
}

func removeSoundDevices(l boxlayout.Layout, session string) error {
	modules, err := listShort(l, "modules")
	if err != nil {
		return err
	}
	have := loadedFor(modules, session)
	names := deviceNames(session)
	for i := len(names) - 1; i >= 0; i-- {
		if id := have[names[i]]; id != "" {
			if _, err := pactl(l, "unload-module", id); err != nil {
				return err
			}
		}
	}
	return nil
}

// soundDemand tells whether programs record from session's microphone and
// play to its speaker, from short listings of the server.
func soundDemand(session string, sources, sourceOutputs, sinks, sinkInputs []listed) sound.State {
	return sound.State{
		Record: inUse(mic(session), sources, sourceOutputs),
		Play:   inUse(speaker(session), sinks, sinkInputs),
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
	for i, what := range []string{"sources", "source-outputs", "sinks", "sink-inputs"} {
		var err error
		if lists[i], err = listShort(l, what); err != nil {
			return sound.State{}, err
		}
	}
	return soundDemand(session, lists[0], lists[1], lists[2], lists[3]), nil
}

// Sound carries session's microphone and speaker over in and out until in
// ends. It tells the laptop when programs start and stop recording and
// playing, passes on what they play, and plays the laptop's microphone to
// them. While no laptop is there, they record silence.
func Sound(ctx context.Context, l boxlayout.Layout, session string, in io.Reader, out io.Writer) error {
	if err := spec.ValidSessionName(session); err != nil {
		return err
	}
	if err := addSoundDevices(l, session); err != nil {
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
	wg.Go(func() {
		if err := playMicrophone(ctx, l, session, heard); err != nil {
			cancel(err)
		}
	})
	defer heard.Close()
	changes, err := soundChanges(ctx, l, &wg, cancel)
	if err != nil {
		return err
	}
	// The read of in may outlast this function; the process ends then.
	go func() {
		r := bufio.NewReader(in)
		for {
			f, err := sound.Read(r)
			if errors.Is(err, io.EOF) {
				cancel(errLaptopGone)
				return
			}
			if err == nil && f.Kind != sound.Audio {
				err = fmt.Errorf("unexpected sound frame %q from the laptop", f.Kind)
			}
			if err != nil {
				cancel(fmt.Errorf("reading from the laptop: %w", err))
				return
			}
			heard.Put(f.Payload)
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
func soundChanges(ctx context.Context, l boxlayout.Layout, wg *sync.WaitGroup, cancel context.CancelCauseFunc) (<-chan struct{}, error) {
	cmd := soundCommand(ctx, l, "pactl", "subscribe")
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

// playMicrophone plays what the laptop's microphone hears to the session's.
func playMicrophone(ctx context.Context, l boxlayout.Layout, session string, heard *sound.Queue) error {
	cmd := soundCommand(ctx, l, "pacat", append([]string{"--playback", "--device=" + micInput(session), latencyArg(micLatency)}, pcmArgs...)...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting the microphone: %w", err)
	}
	werr := heard.Drain(func(p []byte) error { _, err := stdin.Write(p); return err })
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
	cmd := soundCommand(ctx, l, "parec", append([]string{"--device=" + speaker(session) + ".monitor", latencyArg(speakerLatency)}, pcmArgs...)...)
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
