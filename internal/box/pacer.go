package box

import (
	"encoding/binary"
	"time"

	"remote-agents/internal/sound"
)

// speedSteps is how fast sound plays by how far behind it is, past the
// cushion, with a ramp between: the least that keeps lag from adding up.
var speedSteps = []struct {
	behind time.Duration
	speed  float64
}{{50 * time.Millisecond, 1}, {time.Second, 1.5}, {2500 * time.Millisecond, 2}}

// ease is the most the speed goes up from one chunk of sound to the next.
const ease = 0.02

func speedFor(behind time.Duration) float64 {
	last := speedSteps[0]
	for _, s := range speedSteps {
		if behind < s.behind {
			return last.speed + (s.speed-last.speed)*max(0, float64(behind-last.behind))/float64(max(1, s.behind-last.behind))
		}
		last = s
	}
	return last.speed
}

// cushion is how much sound is held back so that the link's jitter does not
// tear holes into words. Each time it runs out it doubles, up to most.
type cushion struct{ start, most time.Duration }

var (
	// A call's delay is heard, a dictation's is not.
	callCushion      = cushion{80 * time.Millisecond, 320 * time.Millisecond}
	dictationCushion = cushion{250 * time.Millisecond, time.Second}
)

// newSpeech is the pause after which sound is a new recording's, not late.
const newSpeech = 3 * time.Second

// cushionPoll is how often a cushion that fills is looked at.
const cushionPoll = 10 * time.Millisecond

// pacer plays sound that arrives unevenly evenly: it starts once the cushion
// is there, and plays faster when more than that waits.
type pacer struct {
	write func([]byte) error
	// waiting is how much more sound has arrived.
	waiting func() time.Duration
	now     func() time.Time
	sleep   func(time.Duration)

	cushion cushion
	level   time.Duration
	// ends is when what was written has been played.
	ends    time.Time
	speed   float64
	stretch sound.Stretch
}

// begin starts a recording with cushion c.
func (p *pacer) begin(c cushion) { p.cushion, p.level = c, max(c.start, min(p.level, c.most)) }

// play plays pcm; last tells whether no more than what waits is to come, so
// that nothing need be held back.
func (p *pacer) play(pcm []byte, last func() bool) error {
	if now := p.now(); now.After(p.ends) {
		if !p.ends.IsZero() && now.Sub(p.ends) < newSpeech && !last() {
			p.level = min(2*p.level, p.cushion.most)
		}
		// A link that stalls meanwhile takes longer to fill the cushion; one
		// whose sound just stopped never does.
		for until := now.Add(2 * p.cushion.most); p.waiting() < p.level && !last() && p.now().Before(until); {
			p.sleep(cushionPoll)
		}
		p.ends = p.now()
	}
	level := p.level
	if last() {
		level = 0
	}
	// The cushion counts what is written but not played yet, too.
	behind := p.waiting() + p.ends.Sub(p.now()) - level
	p.speed = min(speedFor(behind), max(1, p.speed)+ease)
	samples := make([]int16, len(pcm)/2)
	for i := range samples {
		samples[i] = int16(binary.LittleEndian.Uint16(pcm[2*i:]))
	}
	return p.put(p.stretch.Add(samples, p.speed))
}

// finish plays what is left and waits until it was heard.
func (p *pacer) finish() error {
	if err := p.put(p.stretch.Flush()); err != nil {
		return err
	}
	if left := p.ends.Sub(p.now()); left > 0 {
		p.sleep(left)
	}
	p.ends = time.Time{}
	return nil
}

func (p *pacer) put(samples []int16) error {
	if len(samples) == 0 {
		return nil
	}
	pcm := make([]byte, 2*len(samples))
	for i, v := range samples {
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(v))
	}
	p.ends = p.ends.Add(time.Duration(len(samples)) * time.Second / sound.Rate)
	return p.write(pcm)
}
