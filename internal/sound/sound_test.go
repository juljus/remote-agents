package sound

import (
	"bytes"
	"errors"
	"io"
	"testing"
	"testing/iotest"
	"time"
)

func TestFramesSurviveTheTrip(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf)
	want := []Frame{{Audio, []byte{1, 2, 3, 4}}, State{Record: true}.Frame(Demand), State{Play: true}.Frame(Configure), {Problem, []byte("no microphone")}, {Audio, []byte{}}}
	for _, f := range want {
		if err := w.Write(f); err != nil {
			t.Fatal(err)
		}
	}
	r := iotest.OneByteReader(&buf)
	for _, f := range want {
		got, err := Read(r)
		if err != nil || got.Kind != f.Kind || !bytes.Equal(got.Payload, f.Payload) {
			t.Fatalf("read %v, %v; want %v", got, err, f)
		}
	}
	if _, err := Read(r); !errors.Is(err, io.EOF) {
		t.Fatalf("at the end: %v", err)
	}
}

func TestACutFrameIsAnError(t *testing.T) {
	if _, err := Read(bytes.NewReader([]byte{'a', 0, 4, 1})); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("err = %v", err)
	}
	if _, err := Read(bytes.NewReader([]byte{'a', 0, 4})); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("err = %v", err)
	}
}

func TestStateRoundTrip(t *testing.T) {
	for _, s := range []State{{}, {Record: true}, {Play: true}, {Record: true, Play: true}} {
		if got, err := s.Frame(Demand).State(); err != nil || got != s {
			t.Fatalf("%v came back as %v, %v", s, got, err)
		}
	}
	for _, p := range [][]byte{nil, {4}, {1, 1}} {
		if _, err := (Frame{Demand, p}).State(); err == nil {
			t.Fatalf("payload %x accepted", p)
		}
	}
}

func TestPumpNeverSplitsASample(t *testing.T) {
	pcm := bytes.Repeat([]byte{1, 2, 3, 4, 5, 6}, 1000)
	var buf bytes.Buffer
	if err := Pump(NewWriter(&buf), iotest.OneByteReader(bytes.NewReader(pcm))); err != nil {
		t.Fatal(err)
	}
	var got []byte
	for {
		f, err := Read(&buf)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil || f.Kind != Audio || len(f.Payload)%2 != 0 {
			t.Fatalf("frame %v, %v", f, err)
		}
		got = append(got, f.Payload...)
	}
	if !bytes.Equal(got, pcm) {
		t.Fatal("audio changed on the way")
	}
}

func TestQueueDropsTheOldestLiveAudioPastItsLimit(t *testing.T) {
	q := NewQueue(20 * time.Millisecond)
	for i := range 5 {
		q.PutLive(bytes.Repeat([]byte{byte(i)}, ChunkBytes/2))
	}
	q.Close()
	var got []byte
	if err := q.Drain(func(f Frame) error { got = append(got, f.Payload[0]); return nil }); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, []byte{3, 4}) {
		t.Fatalf("kept %v", got)
	}
}

func TestQueueKeepsDictationWholeAndInOrder(t *testing.T) {
	q := NewQueue(20 * time.Millisecond)
	q.PutLive(bytes.Repeat([]byte{9}, 2*ChunkBytes))
	q.Put(HoldFrame(true))
	for i := range 100 {
		q.Put(Frame{Kind: Audio, Payload: bytes.Repeat([]byte{byte(i)}, ChunkBytes)})
	}
	q.Put(HoldFrame(false))
	q.PutLive(bytes.Repeat([]byte{8}, ChunkBytes))
	q.Close()
	var got []Frame
	if err := q.Drain(func(f Frame) error { got = append(got, f); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 103 || got[0].Kind != Hold || got[101].Kind != Hold || got[102].Payload[0] != 8 {
		t.Fatalf("%d frames", len(got))
	}
	for i := range 100 {
		if got[i+1].Payload[0] != byte(i) {
			t.Fatalf("frame %d holds %d", i, got[i+1].Payload[0])
		}
	}
}
