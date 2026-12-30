package voice

import (
	"time"

	"remote-agents/internal/sound"
)

const (
	// holdWait is how long a recording may precede the hold that starts it:
	// the agent may take fewer repeats for a hold than this side does.
	holdWait = 500 * time.Millisecond
	// callEnds is how long the box must neither record nor play for a call
	// to be over; within it a call may reopen its devices.
	callEnds = 5 * time.Second
)

// consent is where asking the user to allow a call stands.
type consent int

const (
	notAsked consent = iota
	asking
	allowed
	refused
)

// rules decide what the box gets of the laptop's sound. It hears the
// microphone while the user holds the space bar, as they do to dictate, and
// otherwise only once they allowed it, for as long as that call lasts.
type rules struct {
	demand sound.State
	// recordSince is when the recording under way started.
	recordSince time.Time
	// dictation: the recording under way started with a hold, and hears the
	// microphone only during it.
	dictation bool
	call      consent
	// quietSince is when the box last stopped both recording and playing.
	quietSince time.Time
}

func (r *rules) demanded(s sound.State, now time.Time) {
	if s.Record && !r.demand.Record {
		r.recordSince, r.dictation = now, false
	}
	if s == (sound.State{}) && r.demand != s {
		r.quietSince = now
	}
	r.demand = s
}

func (r *rules) answered(yes bool) {
	if r.call != asking {
		return
	}
	r.call = refused
	if yes {
		r.call = allowed
	}
}

// verdict is what to do now, and when to look again unless something changes first.
type verdict struct {
	run sound.State
	// ask says the user is to be asked, or still is being asked.
	ask  bool
	next time.Time
}

func (r *rules) decide(now time.Time, h *hold) verdict {
	v := verdict{run: sound.State{Play: r.demand.Play}}
	switch {
	case !r.demand.Record && (r.call == asking || r.call == refused):
		r.call = notAsked
	case r.demand == (sound.State{}) && r.call == allowed:
		if end := r.quietSince.Add(callEnds); now.Before(end) {
			v.next = end
		} else {
			r.call = notAsked
		}
	}
	if !r.demand.Record {
		return v
	}
	held := h.held(now)
	if r.call == notAsked && !r.dictation {
		if ask := r.recordSince.Add(holdWait); held {
			r.dictation = true
		} else if now.Before(ask) {
			v.next = ask
		} else {
			r.call = asking
		}
	}
	v.ask = r.call == asking
	switch {
	case r.call == allowed:
		v.run.Record = true
	case r.dictation && held:
		v.run.Record = true
		v.next, _ = h.until()
	}
	return v
}

// way is where the microphone's sound goes under verdict v.
func (r *rules) way(v verdict) way {
	switch {
	case !v.run.Record:
		return shut
	case r.call == allowed:
		return toCall
	}
	return toDictation
}
