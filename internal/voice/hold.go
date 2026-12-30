// Package voice is the laptop's side of a session's voice features: it
// decides when the box may hear the microphone, and carries the sound.
package voice

import (
	"bytes"
	"regexp"
	"time"
)

const (
	// repeatGap is the most a held key's repeats lie apart. macOS repeats
	// every 90 ms by default, and up to 180 ms at the slower settings.
	repeatGap = 220 * time.Millisecond
	// holdRepeats is how many presses in a row at that pace make a hold.
	holdRepeats = 3
	// releaseAfter is how long after its last repeat the key counts as let go.
	releaseAfter = 300 * time.Millisecond
)

// spaceKey is the space bar as the kitty keyboard protocol reports it, with
// its event: 1 or none for a press, 2 for a repeat, 3 for the release.
var spaceKey = regexp.MustCompile(`\x1b\[32(?::\d*)*(?:;\d*(?::(\d))?)?(?:;[\d:]*)?u`)

// hold follows the user's keystrokes to tell whether they hold the space bar
// down. Only what the terminal reads counts, so the box cannot feign it, and
// a paste, however many spaces it has, arrives at once and counts as one.
type hold struct {
	last  time.Time
	count int
}

// saw takes one read of the terminal.
func (h *hold) saw(p []byte, now time.Time) {
	rest := bytes.Trim(p, " ")
	spaces := len(rest) < len(p)
	if keys := spaceKey.FindAllSubmatch(p, -1); len(keys) > 0 {
		if string(keys[len(keys)-1][1]) == "3" {
			h.count = 0
			return
		}
		spaces = true
	} else if len(rest) > 0 {
		// Reports the terminal sends on its own, such as mouse moves, come
		// amid the repeats; another key ends the hold.
		if rest[0] != 0x1b {
			h.count = 0
		}
		return
	}
	if !spaces {
		return
	}
	if now.Sub(h.last) > repeatGap {
		h.count = 0
	}
	h.count++
	h.last = now
}

// until is when the hold ends unless the key repeats again; false when the
// space bar is not held.
func (h *hold) until() (time.Time, bool) {
	return h.last.Add(releaseAfter), h.count >= holdRepeats
}

func (h *hold) held(now time.Time) bool {
	end, holding := h.until()
	return holding && now.Before(end)
}
