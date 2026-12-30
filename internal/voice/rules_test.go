package voice

import (
	"testing"
	"time"

	"remote-agents/internal/sound"
)

// desk is a user and a box acting on rules over time.
type desk struct {
	t   *testing.T
	now time.Time
	h   hold
	r   rules
}

func newDesk(t *testing.T) *desk { return &desk{t: t, now: time.Unix(1000, 0)} }

func (d *desk) wait(dur time.Duration) *desk { d.now = d.now.Add(dur); return d }

func (d *desk) holdSpace(dur time.Duration) *desk {
	for end := d.now.Add(dur); d.now.Before(end); d.wait(90 * time.Millisecond) {
		d.h.saw([]byte(" "), d.now)
		d.r.decide(d.now, &d.h)
	}
	return d
}

func (d *desk) box(record, play bool) *desk {
	d.r.demanded(sound.State{Record: record, Play: play}, d.now)
	return d
}

func (d *desk) expect(what string, record, ask bool) *desk {
	d.t.Helper()
	if v := d.r.decide(d.now, &d.h); v.run.Record != record || v.ask != ask {
		d.t.Fatalf("%s: record=%v ask=%v, want %v %v", what, v.run.Record, v.ask, record, ask)
	}
	return d
}

func TestDictationHearsTheMicrophoneOnlyDuringTheHold(t *testing.T) {
	d := newDesk(t)
	d.holdSpace(500*time.Millisecond).expect("holding, nothing records", false, false)
	d.box(true, false).expect("recording starts", true, false)
	d.holdSpace(3*time.Second).expect("still holding", true, false)
	d.wait(releaseAfter).expect("let go", false, false)
	d.wait(time.Minute).expect("the box records on", false, false)
	d.box(false, false).expect("stopped", false, false)
}

func TestARecordingJustBeforeTheHoldIsDictation(t *testing.T) {
	d := newDesk(t)
	d.box(true, false).expect("before the hold", false, false)
	d.holdSpace(400*time.Millisecond).expect("held in time", true, false)
}

func TestARecordingWithoutAHoldAsksOnce(t *testing.T) {
	d := newDesk(t)
	d.box(true, true).expect("not yet", false, false)
	d.wait(holdWait).expect("asks", false, true)
	d.r.answered(true)
	d.expect("allowed", true, false)
	d.box(false, true).wait(time.Minute).expect("muted", false, false)
	d.box(true, true).expect("unmuted in the same call", true, false)
	d.box(false, false).expect("reopening", false, false).wait(callEnds-1).box(true, true).expect("reopened in time", true, false)
	d.box(false, false).wait(callEnds).expect("over", false, false)
	d.box(true, true).wait(holdWait).expect("the next call asks again", false, true)
}

func TestARefusedRecordingStaysDeaf(t *testing.T) {
	d := newDesk(t)
	d.box(true, false).wait(holdWait).expect("asks", false, true)
	d.r.answered(false)
	d.expect("refused", false, false).wait(time.Hour).expect("still refused", false, false)
	d.holdSpace(time.Second).expect("a hold does not open it either", false, false)
}

func TestAPromptGoesWithItsRecording(t *testing.T) {
	d := newDesk(t)
	d.box(true, false).wait(holdWait).expect("asks", false, true)
	d.box(false, false).expect("no longer asks", false, false)
	d.r.answered(true)
	d.box(true, false).expect("a late yes allows nothing", false, false)
}

func TestThePlayedSoundNeedsNoConsent(t *testing.T) {
	d := newDesk(t).box(false, true)
	if v := d.r.decide(d.now, &d.h); v.run != (sound.State{Play: true}) || v.ask {
		t.Fatalf("got %+v", v)
	}
}

func TestDecideSaysWhenToLookAgain(t *testing.T) {
	d := newDesk(t).box(true, false)
	if v := d.r.decide(d.now, &d.h); !v.next.Equal(d.now.Add(holdWait)) {
		t.Fatalf("before asking: next %v", v.next)
	}
	d = newDesk(t).holdSpace(time.Second).box(true, false)
	end, _ := d.h.until()
	if v := d.r.decide(d.now, &d.h); !v.next.Equal(end) {
		t.Fatalf("while held: next %v, want %v", v.next, end)
	}
}
