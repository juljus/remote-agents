package box

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"remote-agents/internal/boxlayout"
	"remote-agents/internal/linkproto"
)

// hookLaptop is a laptop that notes the hooks it gets while it is up.
type hookLaptop struct {
	fakeLaptop
	got  []string
	fail error
}

func newHookLaptop() *hookLaptop {
	h := &hookLaptop{}
	h.hook = func(req linkproto.HookRequest) (linkproto.HookResult, error) {
		if h.fail != nil {
			return linkproto.HookResult{}, h.fail
		}
		h.got = append(h.got, req.Argv[len(req.Argv)-1]+" "+string(req.Stdin))
		return linkproto.HookResult{}, nil
	}
	return h
}

func hookOf(t *testing.T, l boxlayout.Layout, laptop Laptop, event, payload string) {
	t.Helper()
	args := []string{"hooks", "enqueue", "claude", event}
	if r := runShimIn(t, l, "cmux", args, payload, laptop, map[string]string{SessionEnvVar: "claude-abc"}); r.code != 0 {
		t.Fatalf("%s = %+v", event, r)
	}
}

func deliverKept(t *testing.T, l boxlayout.Layout, laptop Laptop) {
	t.Helper()
	if err := os.MkdirAll(l.ActivityDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := deliverKeptHook(context.Background(), l.Undelivered("claude-abc"), laptop); err != nil && !errors.Is(err, linkproto.ErrNotTaken) {
		t.Fatal(err)
	}
}

func TestHooksMissedWhileDownArriveOnceTheLaptopIsBack(t *testing.T) {
	noTerminal := fmt.Errorf("%w: claude-abc", linkproto.ErrNoTerminal)
	linkDown := fmt.Errorf("%w: gone", linkproto.ErrLinkDown)
	notTaken := linkproto.Failure(fmt.Errorf("%w: exit 1: queue_full", linkproto.ErrNotTaken)).Err()
	cases := map[string]struct {
		missed []string
		want   []string
	}{
		"finished":                        {[]string{"stop"}, []string{"stop 0"}},
		"only the last finish":            {[]string{"stop", "prompt-submit", "stop"}, []string{"stop 2"}},
		"asks":                            {[]string{"notification"}, []string{"notification 0"}},
		"a reminder adds nothing":         {[]string{"stop", "notification"}, []string{"stop 0"}},
		"finished after asking":           {[]string{"notification", "stop"}, []string{"stop 1"}},
		"running again":                   {[]string{"stop", "prompt-submit"}, nil},
		"ended":                           {[]string{"stop", "session-end"}, nil},
		"tools and subagents say nothing": {[]string{"pre-tool-use", "feed"}, nil},
		"finished, then a subagent did":   {[]string{"stop", "feed"}, []string{"stop 0"}},
	}
	for name, tc := range cases {
		for _, fail := range []error{noTerminal, linkDown, notTaken} {
			t.Run(name+"/"+strings.Fields(fail.Error())[0], func(t *testing.T) {
				l, laptop := testLayout(t), newHookLaptop()
				laptop.fail = fail
				for i, event := range tc.missed {
					hookOf(t, l, laptop, event, fmt.Sprint(i))
				}
				deliverKept(t, l, laptop)
				laptop.fail = nil
				deliverKept(t, l, laptop)
				deliverKept(t, l, laptop)
				if !slices.Equal(laptop.got, tc.want) {
					t.Fatalf("got %q, want %q", laptop.got, tc.want)
				}
			})
		}
	}
}

func TestADeliveredHookIsNotKept(t *testing.T) {
	l, laptop := testLayout(t), newHookLaptop()
	laptop.fail = linkproto.ErrLinkDown
	hookOf(t, l, laptop, "stop", "missed")
	laptop.fail = nil
	hookOf(t, l, laptop, "stop", "live")
	deliverKept(t, l, laptop)
	if want := []string{"stop live"}; !slices.Equal(laptop.got, want) {
		t.Fatalf("got %q, want %q", laptop.got, want)
	}
}

// An agent kills a hook that takes too long, as on a link that is going down.
func TestAHookKilledWhileSendingIsKept(t *testing.T) {
	l, laptop := testLayout(t), newHookLaptop()
	send := laptop.hook
	kept := false
	laptop.hook = func(req linkproto.HookRequest) (linkproto.HookResult, error) {
		_, err := os.Stat(l.Undelivered("claude-abc"))
		kept = err == nil
		// The holder leaves a hook alone while the session itself sends it.
		if err := deliverKeptHook(context.Background(), l.Undelivered("claude-abc"), &fakeLaptop{}); err != nil {
			t.Error(err)
		}
		return send(req)
	}
	hookOf(t, l, laptop, "stop", "x")
	if !kept || len(laptop.got) != 1 {
		t.Fatalf("kept %v, got %q", kept, laptop.got)
	}
}

func TestAHookCmuxDoesNotTakeNeverFailsTheAgent(t *testing.T) {
	laptop := newHookLaptop()
	laptop.fail = linkproto.ErrNotTaken
	for _, event := range []string{"stop", "pre-tool-use"} {
		r := runShim(t, "cmux", []string{"hooks", "enqueue", "claude", event}, "{}", laptop, map[string]string{SessionEnvVar: "claude-abc"})
		if r.code != 0 || r.stdout != "{}\n" || r.stderr != "" {
			t.Errorf("%s = %+v", event, r)
		}
	}
}

func TestOffersOfARefusedHookSpreadOut(t *testing.T) {
	b, now := backoff{}, time.Unix(1000, 0)
	var waits []time.Duration
	for range 7 {
		b.offered("a", false, now)
		wait := time.Duration(0)
		for !b.due("a", now.Add(wait)) {
			wait += time.Second
		}
		waits = append(waits, wait)
		now = now.Add(wait)
	}
	want := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second, time.Minute, time.Minute}
	if !slices.Equal(waits, want) {
		t.Fatalf("waits %v, want %v", waits, want)
	}
	if b.offered("a", true, now); !b.due("a", now) || !b.due("b", now) {
		t.Fatal("a hook cmux took still holds up the next")
	}
}
