//go:build e2e

package e2e

import (
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"remote-agents/internal/corner"
)

var heardMS = regexp.MustCompile(`heard ms=(\d+)`)

func (tm *term) heardAfter(mark int) int {
	tm.t.Helper()
	tm.expectAfter(mark, `heard ms=\d+`, 15*time.Second)
	ms, err := strconv.Atoi(heardMS.FindStringSubmatch(tm.text()[mark:])[1])
	if err != nil {
		tm.t.Fatal(err)
	}
	return ms
}

// inCorner is what the screen shows where the remote mark goes.
func (tm *term) inCorner() string {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	c := tm.screen.CellAt(termCols-2, termRows-1)
	if c == nil {
		return ""
	}
	return c.Content
}

func prompts(t *testing.T) int {
	t.Helper()
	data, err := os.ReadFile(approvalLog)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "microphone")
}

func TestVoiceHearsTheLaptopWhileSpaceIsHeld(t *testing.T) {
	tm := start(t, "rfakeclaude")
	tm.drawnAfter(0)
	asked, mark := prompts(t), len(tm.text())
	tm.send("listen 6\r")
	recorded := false
	// Holding begins before the recording can ask for approval, and ends halfway through it.
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(60 * time.Millisecond) {
		tm.send(" ")
		recorded = recorded || tm.inCorner() == corner.RecordingMark
	}
	ms := tm.heardAfter(mark)
	if ms < 1800 || ms > 3500 {
		t.Errorf("the box heard %d ms of a 3 s hold", ms)
	}
	t.Logf("the box heard %d ms of a 3 s hold", ms)
	if !recorded {
		t.Error("no microphone in the corner while recording")
	}
	if n := prompts(t) - asked; n != 0 {
		t.Errorf("dictation asked %d times", n)
	}
	tm.send("\rexit 0\r")
	tm.wait(10 * time.Second)
}

func TestVoiceCallAsksBeforeItHears(t *testing.T) {
	tm := start(t, "rfakeclaude")
	tm.drawnAfter(0)
	asked, mark := prompts(t), len(tm.text())
	tm.send("listen 4\r")
	if ms := tm.heardAfter(mark); ms < 2000 {
		t.Errorf("the box heard %d ms of an allowed 4 s call", ms)
	}
	if n := prompts(t) - asked; n != 1 {
		t.Errorf("asked %d times, want once", n)
	}
	time.Sleep(6 * time.Second)
	if err := os.WriteFile(declineFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(declineFile)
	mark = len(tm.text())
	tm.send("listen 3\r")
	if ms := tm.heardAfter(mark); ms != 0 {
		t.Errorf("the box heard %d ms of a declined call", ms)
	}
	tm.send("\rexit 0\r")
	tm.wait(10 * time.Second)
}

func TestVoicePlaysOnTheLaptop(t *testing.T) {
	tm := start(t, "rfakeclaude")
	tm.drawnAfter(0)
	mark := len(tm.text())
	tm.send("speak 2\r")
	tm.expectAfter(mark, `spoke exit=0`, 15*time.Second)
	time.Sleep(time.Second)
	data, err := os.ReadFile(playedFile)
	if err != nil {
		t.Fatal(err)
	}
	loud := 0
	for i := 0; i+1 < len(data); i += 2 {
		if int16(uint16(data[i])|uint16(data[i+1])<<8) > 4000 {
			loud++
		}
	}
	if ms := loud / 24; ms < 1500 || ms > 2100 {
		t.Errorf("the laptop played %d ms of 2 s", ms)
	}
	tm.send("\rexit 0\r")
	tm.wait(10 * time.Second)
}

// speech says text into a PCM file, in a voice of macOS's.
func speech(t *testing.T, text string) string {
	t.Helper()
	aiff, wav := filepath.Join(t.TempDir(), "speech.aiff"), filepath.Join(t.TempDir(), "speech.wav")
	for _, argv := range [][]string{{"say", "-o", aiff, text}, {"afconvert", "-f", "WAVE", "-d", "LEI16@24000", "-c", "1", aiff, wav}} {
		if out, err := exec.Command(argv[0], argv[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %v: %s", argv, err, out)
		}
	}
	return wav
}

// realVoice skips unless RA_E2E_VOICE=1: these tests use the box's real
// logins, and put its test workdir in Claude's voice mode.
func realVoice(t *testing.T) {
	t.Helper()
	if os.Getenv("RA_E2E_VOICE") != "1" {
		t.Skip("set RA_E2E_VOICE=1 to talk to the real agents")
	}
	dir := boxTestDir + "/work/.claude"
	if _, err := onBox(fmt.Sprintf(`mkdir -p %[1]s && printf '{"voiceEnabled":true,"voice":{"enabled":true,"mode":"hold","autoSubmit":false}}' > %[1]s/settings.local.json`, dir)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := onBox("rm -f " + dir + "/settings.local.json"); err != nil {
			t.Error(err)
		}
	})
}

// startRealClaude starts the box's Claude, whose microphone hears the speech
// in file, at its prompt. The first time it asks to trust the tests' workdir.
func startRealClaude(t *testing.T, file string) *term {
	t.Helper()
	tm := startEnv(t, []string{"RA_E2E_SPEECH=" + file}, "rrealclaude")
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		seen := strings.Join(strings.Fields(tm.text()), "")
		switch {
		case strings.Contains(seen, "/effort"):
			// Its start-up is not over once the prompt shows.
			time.Sleep(2 * time.Second)
			return tm
		case strings.Contains(seen, "❯No,exit"):
			mark := len(tm.text())
			tm.send("\x1b[B")
			tm.expectCompact(mark, "❯", 5*time.Second)
			time.Sleep(300 * time.Millisecond)
			tm.send("\r")
			tm.expectCompact(mark, "/effort", 30*time.Second)
			time.Sleep(2 * time.Second)
			return tm
		}
	}
	t.Fatalf("Claude never got to its prompt:\n%s", tm.text())
	return nil
}

func (tm *term) quit() {
	for range 3 {
		tm.send("\x03")
		time.Sleep(300 * time.Millisecond)
	}
	tm.wait(15 * time.Second)
}

func TestRealClaudeTakesDictation(t *testing.T) {
	realVoice(t)
	said := speech(t, "Please rename the function and run the tests.")
	tm := startRealClaude(t, said)
	asked, mark := prompts(t), len(tm.text())
	for end := time.Now().Add(7 * time.Second); time.Now().Before(end); time.Sleep(60 * time.Millisecond) {
		tm.send(" ")
	}
	tm.expectCompact(mark, "renamethefunction", 10*time.Second)
	if n := prompts(t) - asked; n != 0 {
		t.Errorf("dictation asked %d times", n)
	}
	tm.quit()
}

func TestRealClaudeAnswersACall(t *testing.T) {
	realVoice(t)
	played := played(t)
	tm := startRealClaude(t, speech(t, "Hello! Please say hello back to me."))
	asked, mark := prompts(t), len(tm.text())
	tm.send("/voice call")
	time.Sleep(time.Second)
	tm.send("\r")
	tm.expectCompact(mark, "listening", 20*time.Second)
	heardBack(t, played)
	if n := prompts(t) - asked; n != 1 {
		t.Errorf("the call asked %d times", n)
	}
	tm.quit()
}

func TestRealCodexAnswersACall(t *testing.T) {
	realVoice(t)
	played := played(t)
	tm := startEnv(t, []string{"RA_E2E_SPEECH=" + speech(t, "Hello! Please say hello back to me.")}, "rrealcodex")
	tm.expectCompact(0, "AskCodex", 30*time.Second)
	asked, mark := prompts(t), len(tm.text())
	tm.send("/voice")
	time.Sleep(time.Second)
	tm.send("\r")
	tm.expectCompact(mark, "conversationstarted", 20*time.Second)
	heardBack(t, played)
	if n := prompts(t) - asked; n != 1 {
		t.Errorf("the call asked %d times", n)
	}
	tm.quit()
}

// played counts the loud samples the laptop has played.
func played(t *testing.T) int {
	t.Helper()
	data, err := os.ReadFile(playedFile)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	loud := 0
	for i := 0; i+1 < len(data); i += 2 {
		if v := int16(uint16(data[i]) | uint16(data[i+1])<<8); v > 1000 || v < -1000 {
			loud++
		}
	}
	return loud
}

// heardBack waits until the laptop played a tenth of a second of loud sound more than before.
func heardBack(t *testing.T, before int) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if played(t)-before > 2400 {
			return
		}
	}
	t.Error("the agent's voice never reached the laptop")
}

// stall freezes the session's connections to the box, as a network that
// hiccups does: what either side sent meanwhile arrives late, not never.
func (tm *term) stall(d time.Duration) {
	tm.t.Helper()
	out, err := exec.Command("pgrep", "-P", strconv.Itoa(tm.cmd.Process.Pid), "-f", "remote-agents-box\" (attach|sound) ").Output()
	if err != nil {
		tm.t.Fatalf("no ssh to freeze: %v", err)
	}
	var pids []int
	for _, f := range strings.Fields(string(out)) {
		pid, err := strconv.Atoi(f)
		if err != nil {
			tm.t.Fatal(err)
		}
		pids = append(pids, pid)
	}
	if len(pids) != 2 {
		tm.t.Fatalf("%d connections to freeze, want 2", len(pids))
	}
	for _, sig := range []syscall.Signal{syscall.SIGSTOP, syscall.SIGCONT} {
		for _, pid := range pids {
			if err := syscall.Kill(pid, sig); err != nil {
				tm.t.Fatal(err)
			}
		}
		if sig == syscall.SIGSTOP {
			time.Sleep(d)
		}
	}
}

func TestRealClaudeDictationSurvivesAStalledLink(t *testing.T) {
	realVoice(t)
	said := speech(t, "The red fox jumps over a wooden fence, then the brown bear sleeps under a tall tree, and the white horse drinks from the river.")
	words := []string{"redfox", "woodenfence", "brownbear", "talltree", "whitehorse", "river"}
	type stall struct{ after, lasts time.Duration }
	cases := map[string]struct {
		stalls []stall
		hold   time.Duration
		words  []string
	}{
		"1s": {[]stall{{4 * time.Second, time.Second}}, 11 * time.Second, words},
		"2s": {[]stall{{4 * time.Second, 2 * time.Second}}, 11 * time.Second, words},
		"hiccups": {[]stall{{2 * time.Second, 400 * time.Millisecond}, {time.Second, 500 * time.Millisecond}, {time.Second, 300 * time.Millisecond},
			{time.Second, 600 * time.Millisecond}, {time.Second, 400 * time.Millisecond}}, 11 * time.Second, words},
		// What was said before the key was let go still arrives, though the link was down then.
		"let go meanwhile": {[]stall{{5500 * time.Millisecond, 2 * time.Second}}, 7 * time.Second, words[:3]},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tm := startRealClaude(t, said)
			mark := len(tm.text())
			stalled := make(chan struct{})
			go func() {
				defer close(stalled)
				for _, s := range tc.stalls {
					time.Sleep(s.after)
					tm.stall(s.lasts)
				}
			}()
			for end := time.Now().Add(tc.hold); time.Now().Before(end); time.Sleep(60 * time.Millisecond) {
				tm.send(" ")
			}
			<-stalled
			time.Sleep(6 * time.Second)
			screen := tm.text()[mark:]
			got := strings.ToLower(strings.Join(strings.Fields(screen), ""))
			for _, w := range tc.words {
				if !strings.Contains(got, w) {
					t.Errorf("no %q in what Claude took down", w)
				}
			}
			if n := strings.Count(got, "keepholding"); n > 1 {
				t.Errorf("Claude started over %d times", n-1)
			}
			t.Logf("screen:\n%s", screen)
			tm.quit()
		})
	}
}

// steps is a sound that counts: 60 ms on each of 40 levels, over and over.
func steps(t *testing.T) string {
	t.Helper()
	var pcm []byte
	for i := range 400 {
		for range 24 * 60 {
			pcm = binary.LittleEndian.AppendUint16(pcm, uint16(3000+500*(i%40)))
		}
	}
	path := filepath.Join(t.TempDir(), "steps.pcm")
	if err := os.WriteFile(path, pcm, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDictationOverABadLinkLosesNothing(t *testing.T) {
	// Each stall and the time to the next; they alternate irregularly.
	cases := map[string]struct {
		stall, spell []int
		breaks       int
	}{
		"jitter": {[]int{40, 120, 70, 150, 90}, []int{60, 110, 80, 140}, 0},
		"lag":    {[]int{300, 700, 450, 900}, []int{700, 500, 900}, 4},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tm := startEnv(t, []string{"RA_E2E_SPEECH=" + steps(t)}, "rfakeclaude")
			tm.expect(`fake-claude session=`, 20*time.Second)
			tm.send("listen 10\r")
			done, stalled := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(stalled)
				for i := 0; ; i++ {
					select {
					case <-done:
						return
					case <-time.After(time.Duration(tc.spell[i%len(tc.spell)]) * time.Millisecond):
						tm.stall(time.Duration(tc.stall[i%len(tc.stall)]) * time.Millisecond)
					}
				}
			}()
			for end := time.Now().Add(7 * time.Second); time.Now().Before(end); time.Sleep(60 * time.Millisecond) {
				tm.send(" ")
			}
			close(done)
			<-stalled
			m := tm.expect(`heard ms=(\d+) breaks=(\d+) steps=(\d+) missed=(\d+)`, 15*time.Second)
			t.Log(m[0])
			breaks, err := strconv.Atoi(m[2])
			if err != nil {
				t.Fatal(err)
			}
			if m[4] != "0" || breaks > tc.breaks {
				t.Errorf("sound was lost or torn: %s", m[0])
			}
			tm.send("\rexit 0\r")
			tm.wait(10 * time.Second)
		})
	}
}

// opened lists when the laptop opened its microphone.
func opened(t *testing.T) []time.Time {
	t.Helper()
	data, err := os.ReadFile(playedFile + ".opened")
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var all []time.Time
	for _, f := range strings.Fields(string(data)) {
		s, err := strconv.ParseFloat(f, 64)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, time.UnixMilli(int64(s*1000)))
	}
	return all
}

func TestRealClaudeOpensTheMicrophoneSoon(t *testing.T) {
	realVoice(t)
	tm := startRealClaude(t, speech(t, "One two three."))
	for _, which := range []string{"first", "second", "third"} {
		before, mark, pressed := len(opened(t)), len(tm.text()), time.Now()
		tm.send(" ")
		// macOS waits before it repeats a key.
		time.Sleep(400 * time.Millisecond)
		var warm, listening time.Duration
		for time.Since(pressed) < 2500*time.Millisecond {
			tm.send(" ")
			time.Sleep(30 * time.Millisecond)
			seen := strings.Join(strings.Fields(tm.text()[mark:]), "")
			if warm == 0 && strings.Contains(seen, "keepholding") {
				warm = time.Since(pressed)
			}
			if listening == 0 && strings.Contains(seen, "listening") {
				listening = time.Since(pressed)
			}
		}
		all := opened(t)
		if len(all) != before+1 {
			t.Fatalf("the microphone opened %d times", len(all)-before)
		}
		// The first time, Claude itself takes a moment longer.
		if took := all[before].Sub(pressed); took > 1500*time.Millisecond || which != "first" && took > 900*time.Millisecond {
			t.Errorf("the %s time the microphone took %v", which, took)
		}
		t.Logf("%s: keep holding %v, listening %v, microphone told to open %v after the key went down", which, warm.Round(time.Millisecond), listening.Round(time.Millisecond), all[before].Sub(pressed).Round(time.Millisecond))
		time.Sleep(4 * time.Second)
	}
	tm.quit()
}
