package entrypoint

import "testing"

func TestName(t *testing.T) {
	if got := Name("claude"); got != "rclaude" {
		t.Fatalf("Name(claude) = %q", got)
	}
}

func TestAgent(t *testing.T) {
	for argv0, want := range map[string]string{
		"rclaude":                           "claude",
		"/Users/x/.local/bin/rclaude":       "claude",
		"/tmp/ra-e2e-1/bin/rfakeclaude":     "fakeclaude",
		"remote-agents":                     "",
		"/Users/x/.local/bin/remote-agents": "",
		"r":                                 "",
		"claude":                            "",
	} {
		got, ok := Agent(argv0)
		if got != want || ok != (want != "") {
			t.Fatalf("Agent(%q) = %q, %v; want %q", argv0, got, ok, want)
		}
	}
}

func TestParse(t *testing.T) {
	for _, tc := range []struct {
		argv0, agent, profile string
		bad                   bool
	}{
		{argv0: "rclaude", agent: "claude"},
		{argv0: "/Users/x/.local/bin/rclaude@home", agent: "claude", profile: "home"},
		{argv0: "rcodex@work-2", agent: "codex", profile: "work-2"},
		{argv0: "remote-agents"},
		{argv0: "/Users/x/.local/bin/remote-agents@home", profile: "home"},
		{argv0: "rclaude@", bad: true},
		{argv0: "rclaude@Home", bad: true},
		{argv0: "rclaude@-x", bad: true},
	} {
		agent, profile, err := Parse(tc.argv0)
		if (err != nil) != tc.bad || agent != tc.agent || profile != tc.profile {
			t.Errorf("Parse(%q) = %q, %q, %v; want %q, %q, bad=%v", tc.argv0, agent, profile, err, tc.agent, tc.profile, tc.bad)
		}
	}
}

func TestNames(t *testing.T) {
	if got := NameIn("claude", ""); got != "rclaude" {
		t.Errorf("NameIn(claude, \"\") = %q", got)
	}
	if got := NameIn("claude", "home"); got != "rclaude@home" {
		t.Errorf("NameIn(claude, home) = %q", got)
	}
	if got := BinaryIn("home"); got != "remote-agents@home" {
		t.Errorf("BinaryIn(home) = %q", got)
	}
}
