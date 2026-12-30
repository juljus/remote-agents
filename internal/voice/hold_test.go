package voice

import (
	"strings"
	"testing"
	"time"
)

type press struct {
	after time.Duration
	keys  string
}

func heldAfter(presses ...press) bool {
	var h hold
	now := time.Unix(1000, 0)
	for _, p := range presses {
		now = now.Add(p.after)
		h.saw([]byte(p.keys), now)
	}
	return h.held(now.Add(50 * time.Millisecond))
}

func repeats(n int, gap time.Duration, keys string) []press {
	out := []press{{0, keys}, {500 * time.Millisecond, keys}}
	for range n - 1 {
		out = append(out, press{gap, keys})
	}
	return out
}

func TestHoldingSpace(t *testing.T) {
	const ms = time.Millisecond
	cases := map[string]struct {
		presses []press
		want    bool
	}{
		"default repeat":           {repeats(5, 90*ms, " "), true},
		"fastest repeat":           {repeats(5, 15*ms, " "), true},
		"slow repeat":              {repeats(5, 180*ms, " "), true},
		"kitty repeats":            {repeats(5, 90*ms, "\x1b[32;1:2u"), true},
		"mouse moves amid repeats": {append(repeats(5, 90*ms, " "), press{10 * ms, "\x1b[<35;10;5M"}), true},
		"one space":                {[]press{{0, " "}}, false},
		"first repeat only":        {repeats(1, 90*ms, " "), false},
		"a pasted block":           {[]press{{0, strings.Repeat(" ", 400)}}, false},
		"a bracketed paste":        {[]press{{0, "\x1b[200~" + strings.Repeat(" ", 40) + "\x1b[201~"}}, false},
		"typing words":             {[]press{{0, "a"}, {90 * ms, " "}, {90 * ms, "b"}, {90 * ms, " "}, {90 * ms, "c"}, {90 * ms, " "}}, false},
		"spaces apart":             {[]press{{0, " "}, {400 * ms, " "}, {400 * ms, " "}, {400 * ms, " "}}, false},
		"another key ends it":      {append(repeats(5, 90*ms, " "), press{90 * ms, "x"}), false},
		"kitty release ends it":    {append(repeats(5, 90*ms, "\x1b[32;1:2u"), press{20 * ms, "\x1b[32;1:3u"}), false},
	}
	for name, c := range cases {
		if got := heldAfter(c.presses...); got != c.want {
			t.Errorf("%s: held = %v, want %v", name, got, c.want)
		}
	}
}

func TestAHoldEndsSoonAfterTheLastRepeat(t *testing.T) {
	var h hold
	now := time.Unix(1000, 0)
	for range 5 {
		now = now.Add(90 * time.Millisecond)
		h.saw([]byte(" "), now)
	}
	if !h.held(now.Add(releaseAfter-time.Millisecond)) || h.held(now.Add(releaseAfter)) {
		t.Fatal("the hold must end releaseAfter after the last repeat")
	}
}
