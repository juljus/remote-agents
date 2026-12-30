package box

import (
	"strings"
	"testing"

	"remote-agents/internal/boxlayout"
	"remote-agents/internal/sound"
)

func TestAgentEnvPointsAtTheSessionsOwnSoundServer(t *testing.T) {
	l := boxlayout.Layout{Home: "/home/agent", Name: boxlayout.DefaultName}
	s := sessionSpec("/w", "claude")
	env, err := AgentEnv([]string{"PULSE_SERVER=elsewhere"}, l, s)
	if err != nil {
		t.Fatal(err)
	}
	if got := envMap(env)["PULSE_SERVER"]; got != "unix:"+l.SoundSocket(s.Session) {
		t.Fatalf("PULSE_SERVER = %q", got)
	}
	if l.SoundSocket(s.Session) == l.SoundSocket("claude-another") {
		t.Fatal("two sessions share a sound server")
	}
}

func TestSoundScriptMakesTheSessionsDevicesTheDefaults(t *testing.T) {
	script := soundScript("/s/sock")
	for _, line := range []string{"socket=/s/sock\n", "\nset-default-sink speaker\n", "\nset-default-source mic\n"} {
		if !strings.Contains(script, line) {
			t.Errorf("no %q in:\n%s", line, script)
		}
	}
}

// The listings are pactl's, while a call may run.
func TestSoundDemandCountsOnlyTheAgentsStreams(t *testing.T) {
	sources := parseShort("0\tother.mic\tmodule-remap-source.c\ts16le 1ch 48000Hz\tIDLE\n" +
		"3\tspeaker.monitor\tmodule-null-sink.c\ts16le 1ch 48000Hz\tRUNNING\n" +
		"5\tmic\tmodule-remap-source.c\ts16le 1ch 48000Hz\tRUNNING\n")
	sinks := parseShort("1\tspeaker\tmodule-null-sink.c\ts16le 1ch 48000Hz\tIDLE\n" +
		"2\tmic_in\tmodule-null-sink.c\ts16le 1ch 48000Hz\tRUNNING\n")
	cases := map[string]struct {
		outputs, inputs string
		want            sound.State
	}{
		"idle, the bridge's own streams": {"0\t3\t-\tmodule-remap-source.c\ts16le 1ch\n1\t3\t9\tprotocol-native.c\ts16le 1ch\n", "7\t2\t8\tprotocol-native.c\ts16le 1ch\n", sound.State{}},
		"another session records":        {"4\t0\t9\tprotocol-native.c\tfloat32le 1ch\n", "", sound.State{}},
		"records":                        {"4\t5\t9\tprotocol-native.c\tfloat32le 1ch\n", "", sound.State{Record: true}},
		"a call":                         {"4\t5\t9\tprotocol-native.c\tfloat32le 2ch\n", "6\t1\t9\tprotocol-native.c\tfloat32le 2ch\n", sound.State{Record: true, Play: true}},
	}
	for name, c := range cases {
		if got := soundDemand(sources, parseShort(c.outputs), sinks, parseShort(c.inputs)); got != c.want {
			t.Errorf("%s: %+v, want %+v", name, got, c.want)
		}
	}
}

func TestStreamChanged(t *testing.T) {
	for event, want := range map[string]bool{
		"Event 'new' on source-output #4":    true,
		"Event 'remove' on sink-input #2":    true,
		"Event 'change' on source-output #4": false,
		"Event 'new' on client #12":          false,
		"Event 'remove' on source #3":        false,
	} {
		if streamChanged(event) != want {
			t.Errorf("%s: want %v", event, want)
		}
	}
}
