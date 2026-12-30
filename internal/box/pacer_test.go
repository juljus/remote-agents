package box

import (
	"testing"
	"time"

	"remote-agents/internal/sound"
)

// line simulates a link that delivers 20 ms chunks at given times to a
// session that hears them as they are played.
type line struct {
	clock   time.Time
	arrive  []time.Time
	next    int
	written time.Duration
	// holes counts the pauses in what was heard, but for the first wait.
	holes int
	ends  time.Time
}

const chunkTime = 20 * time.Millisecond

func (l *line) waiting() time.Duration {
	n := 0
	for i := l.next; i < len(l.arrive) && !l.arrive[i].After(l.clock); i++ {
		n++
	}
	return time.Duration(n) * chunkTime
}

func (l *line) write(p []byte) error {
	d := time.Duration(len(p)/2) * time.Second / sound.Rate
	if l.clock.After(l.ends) {
		if !l.ends.IsZero() {
			l.holes++
		}
		l.ends = l.clock
	}
	l.ends = l.ends.Add(d)
	l.written += d
	// The pipe takes 85 ms ahead.
	if ahead := l.ends.Sub(l.clock) - 85*time.Millisecond; ahead > 0 {
		l.clock = l.clock.Add(ahead)
	}
	return nil
}

// run plays seconds of talk through a link that delays each chunk by late,
// in order, and returns how long after the talk ended its last word was heard.
func (l *line) run(t *testing.T, c cushion, seconds int, late func(at time.Duration) time.Duration) time.Duration {
	t.Helper()
	start := time.Unix(1000, 0)
	l.clock = start
	total := time.Duration(seconds) * time.Second
	for at := time.Duration(0); at < total; at += chunkTime {
		when := start.Add(at + late(at))
		if n := len(l.arrive); n > 0 && when.Before(l.arrive[n-1]) {
			when = l.arrive[n-1]
		}
		l.arrive = append(l.arrive, when)
	}
	p := &pacer{write: l.write, waiting: l.waiting, now: func() time.Time { return l.clock },
		sleep: func(d time.Duration) { l.clock = l.clock.Add(d) }}
	p.begin(c)
	for l.next < len(l.arrive) {
		if at := l.arrive[l.next]; at.After(l.clock) {
			l.clock = at
		}
		l.next++
		if err := p.play(make([]byte, sound.ChunkBytes), func() bool { return !l.clock.Before(start.Add(total)) }); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.finish(); err != nil {
		t.Fatal(err)
	}
	return l.ends.Sub(start.Add(total))
}

func TestSpeedGrowsWithTheLag(t *testing.T) {
	for behind, want := range map[time.Duration]float64{
		-time.Second: 1, 0: 1, 50 * time.Millisecond: 1, 525 * time.Millisecond: 1.25, time.Second: 1.5,
		1750 * time.Millisecond: 1.75, 2500 * time.Millisecond: 2, time.Minute: 2,
	} {
		if got := speedFor(behind); got < want-0.001 || got > want+0.001 {
			t.Errorf("%v behind plays at %.3f, want %.3f", behind, got, want)
		}
	}
}

func stalls(every, lasts time.Duration) func(time.Duration) time.Duration {
	return func(at time.Duration) time.Duration {
		if in := at % every; at >= every && in < lasts {
			return lasts - in
		}
		return 0
	}
}

func TestJitterTearsNoHolesIntoDictation(t *testing.T) {
	var l line
	behind := l.run(t, dictationCushion, 20, stalls(300*time.Millisecond, 150*time.Millisecond))
	if l.holes != 0 || behind > 400*time.Millisecond {
		t.Fatalf("%d holes, %v behind at the end", l.holes, behind)
	}
	if l.written < 19*time.Second {
		t.Fatalf("a steady talk of 20 s was cut to %v", l.written)
	}
}

func TestLagDoesNotAddUpOverManyStalls(t *testing.T) {
	var l line
	behind := l.run(t, dictationCushion, 60, stalls(6*time.Second, time.Second))
	if behind > 1200*time.Millisecond {
		t.Fatalf("%v behind after nine stalls of 1 s", behind)
	}
	// Each stall is one hole at most, not one per late chunk.
	if l.holes > 9 {
		t.Fatalf("%d holes in nine stalls", l.holes)
	}
}

func TestATwoSecondStallIsCaughtUpWith(t *testing.T) {
	var l line
	behind := l.run(t, dictationCushion, 12, func(at time.Duration) time.Duration {
		if at >= 4*time.Second && at < 6*time.Second {
			return 6*time.Second - at
		}
		return 0
	})
	// The stall doubled the cushion to 500 ms, which stays.
	if behind > 700*time.Millisecond || l.holes > 1 {
		t.Fatalf("%v behind at the end, %d holes", behind, l.holes)
	}
}

func TestACallsDelayStaysShort(t *testing.T) {
	var l line
	if behind := l.run(t, callCushion, 20, stalls(250*time.Millisecond, 60*time.Millisecond)); behind > 250*time.Millisecond || l.holes > 1 {
		t.Fatalf("%v behind, %d holes", behind, l.holes)
	}
}
