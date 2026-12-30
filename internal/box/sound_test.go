package box

import (
	"testing"

	"remote-agents/internal/boxlayout"
	"remote-agents/internal/sound"
)

const soundSession = "claude-aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"

func TestAgentEnvPointsAtTheSessionsSoundDevices(t *testing.T) {
	l := boxlayout.Layout{Home: "/home/agent", Name: boxlayout.DefaultName}
	env, err := AgentEnv([]string{"PULSE_SERVER=elsewhere"}, l, sessionSpec("/w", "claude"))
	if err != nil {
		t.Fatal(err)
	}
	m := envMap(env)
	if m["PULSE_SERVER"] != "unix:/home/agent/.local/state/remote-agents/sound.sock" || m["PULSE_SOURCE"] != soundSession+".mic" || m["PULSE_SINK"] != soundSession+".speaker" {
		t.Fatalf("env = %v", m)
	}
}

// The listings are pactl's, from a server with two sessions.
func TestSoundDemandCountsOnlyTheSessionsOwnStreams(t *testing.T) {
	sources := parseShort("0\tother.mic\tmodule-remap-source.c\ts16le 1ch 48000Hz\tIDLE\n" +
		"3\t" + soundSession + ".speaker.monitor\tmodule-null-sink.c\ts16le 1ch 48000Hz\tRUNNING\n" +
		"5\t" + soundSession + ".mic\tmodule-remap-source.c\ts16le 1ch 48000Hz\tRUNNING\n")
	sinks := parseShort("1\t" + soundSession + ".speaker\tmodule-null-sink.c\ts16le 1ch 48000Hz\tIDLE\n" +
		"2\t" + soundSession + ".mic-in\tmodule-null-sink.c\ts16le 1ch 48000Hz\tRUNNING\n")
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
		if got := soundDemand(soundSession, sources, parseShort(c.outputs), sinks, parseShort(c.inputs)); got != c.want {
			t.Errorf("%s: %+v, want %+v", name, got, c.want)
		}
	}
}

func TestLoadedForFindsASessionsModules(t *testing.T) {
	modules := parseShort("0\tmodule-native-protocol-unix\tsocket=/x\t\n" +
		"4\tmodule-null-sink\tsink_name=" + soundSession + ".speaker rate=48000 channels=1\t\n" +
		"5\tmodule-null-sink\tsink_name=other.mic-in rate=48000\t\n" +
		"6\tmodule-remap-source\tsource_name=" + soundSession + ".mic master=" + soundSession + ".mic-in.monitor\t\n")
	got := loadedFor(modules, soundSession)
	if len(got) != 2 || got[soundSession+".speaker"] != "4" || got[soundSession+".mic"] != "6" {
		t.Fatalf("loadedFor = %v", got)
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
