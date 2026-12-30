package box

import (
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"remote-agents/internal/boxlayout"
)

// typed is what a session's terminal got.
type typed struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *typed) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *typed) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func openTestKeyboard(t *testing.T) (boxlayout.Layout, *keyboard, *typed) {
	t.Helper()
	// Socket paths must stay short.
	home, err := os.MkdirTemp("/tmp", "ra-kb-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	l := boxlayout.Layout{Home: home, Name: boxlayout.DefaultName}
	got := &typed{}
	k := newKeyboard(got)
	ln, unlisten, err := listenKeyboard(l.Keyboard("claude-abc"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unlisten(); err != nil {
			t.Error(err)
		}
	})
	go k.serve(ln)
	return l, k, got
}

func TestAHeldKeyRepeatsWhateverTheLinkDoes(t *testing.T) {
	l, k, got := openTestKeyboard(t)
	letGo, err := holdKey(l, "claude-abc")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * keyRepeat)
	if n := got.String(); strings.Trim(n, " ") != "" || len(n) < 7 || len(n) > 13 {
		t.Fatalf("typed %q in ten repeats", n)
	}
	// Repeats a stalled link delivers in a burst are spare; what is typed next waits.
	if _, err := k.Write([]byte(strings.Repeat(" ", 100))); err != nil {
		t.Fatal(err)
	}
	wrote := make(chan error, 1)
	go func() { _, err := k.Write([]byte("next")); wrote <- err }()
	time.Sleep(3 * keyRepeat)
	if s := got.String(); len(s) > 30 || strings.Contains(s, "next") {
		t.Fatalf("typed %q during the hold", s)
	}
	if err := letGo(); err != nil {
		t.Fatal(err)
	}
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * keyRepeat)
	if s := got.String(); !strings.HasSuffix(s, " next") {
		t.Fatalf("typed %q after the hold", s)
	}
}

func TestALaterTerminalTakesTheKeysOver(t *testing.T) {
	l, _, first := openTestKeyboard(t)
	second := &typed{}
	ln, unlisten, err := listenKeyboard(l.Keyboard("claude-abc"))
	if err != nil {
		t.Fatal(err)
	}
	go newKeyboard(second).serve(ln)
	letGo, err := holdKey(l, "claude-abc")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * keyRepeat)
	if err := letGo(); err != nil {
		t.Fatal(err)
	}
	if first.String() != "" || second.String() == "" {
		t.Fatalf("first %q, second %q", first, second)
	}
	if err := unlisten(); err != nil {
		t.Fatal(err)
	}
	if _, err := holdKey(l, "claude-abc"); err == nil {
		t.Fatal("held a key with no terminal attached")
	}
}
