// Package sound is the protocol that carries a session's microphone and
// speaker: between the laptop's session wrapper and the box over an ssh of
// its own, and between the wrapper and the helper that plays and records.
package sound

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"
)

// Audio is mono signed 16-bit little-endian PCM at Rate.
const (
	Rate        = 24000
	BytesPerSec = Rate * 2
)

// ChunkBytes is the most audio one frame carries.
const ChunkBytes = BytesPerSec / 50

// maxPayload fits a frame's length field.
const maxPayload = 1<<16 - 1

// Kind says what a frame is.
type Kind byte

const (
	// Audio is PCM: from the microphone towards the box, for the speaker from it.
	Audio Kind = 'a'
	// Demand is from the box: whether a program there records, and whether one plays.
	Demand Kind = 'd'
	// Configure tells the helper what to run.
	Configure Kind = 'c'
	// Hold is whether the user holds the space bar to dictate: from the
	// laptop, in order with the audio, and back once the box keeps the key
	// pressed for the session by itself.
	Hold Kind = 'h'
	// Problem is text from the helper: why it cannot do what it was told.
	Problem Kind = 'e'
)

// Frame is a kind and its payload.
type Frame struct {
	Kind    Kind
	Payload []byte
}

// State is the payload of Demand and Configure.
type State struct {
	Record, Play bool
}

// HoldFrame says whether the key is held.
func HoldFrame(held bool) Frame {
	if held {
		return Frame{Kind: Hold, Payload: []byte{1}}
	}
	return Frame{Kind: Hold, Payload: []byte{0}}
}

// Held reads the payload of a Hold frame.
func (f Frame) Held() (bool, error) {
	if len(f.Payload) != 1 || f.Payload[0] > 1 {
		return false, fmt.Errorf("invalid hold %x", f.Payload)
	}
	return f.Payload[0] == 1, nil
}

const (
	recordBit = 1 << iota
	playBit
)

// Frame is s as a frame of kind.
func (s State) Frame(kind Kind) Frame {
	var b byte
	if s.Record {
		b |= recordBit
	}
	if s.Play {
		b |= playBit
	}
	return Frame{Kind: kind, Payload: []byte{b}}
}

// State reads the payload of a Demand or Configure frame.
func (f Frame) State() (State, error) {
	if len(f.Payload) != 1 || f.Payload[0]&^(recordBit|playBit) != 0 {
		return State{}, fmt.Errorf("invalid sound state %x", f.Payload)
	}
	return State{Record: f.Payload[0]&recordBit != 0, Play: f.Payload[0]&playBit != 0}, nil
}

// Writer writes frames whole, from any goroutine.
type Writer struct {
	mu sync.Mutex
	w  io.Writer
}

func NewWriter(w io.Writer) *Writer { return &Writer{w: w} }

func (w *Writer) Write(f Frame) error {
	if len(f.Payload) > maxPayload {
		return fmt.Errorf("sound frame of %d bytes is over the limit", len(f.Payload))
	}
	buf := make([]byte, 3, 3+len(f.Payload))
	buf[0] = byte(f.Kind)
	binary.BigEndian.PutUint16(buf[1:], uint16(len(f.Payload)))
	w.mu.Lock()
	defer w.mu.Unlock()
	_, err := w.w.Write(append(buf, f.Payload...))
	return err
}

// Read reads one frame; io.EOF means the stream ended between frames.
func Read(r io.Reader) (Frame, error) {
	var head [3]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return Frame{}, err
	}
	f := Frame{Kind: Kind(head[0]), Payload: make([]byte, binary.BigEndian.Uint16(head[1:]))}
	if _, err := io.ReadFull(r, f.Payload); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return Frame{}, err
	}
	return f, nil
}

// Pump sends the PCM read from r as Audio frames until r ends.
func Pump(w *Writer, r io.Reader) error {
	return Chunks(r, func(p []byte) error { return w.Write(Frame{Kind: Audio, Payload: p}) })
}

// Chunks passes the PCM read from r to send, whole samples and at most
// ChunkBytes at a time, until r ends. send may not keep the chunk.
func Chunks(r io.Reader, send func([]byte) error) error {
	buf := make([]byte, ChunkBytes)
	have := 0
	for {
		n, err := r.Read(buf[have:])
		have += n
		// A sample split between reads waits for its other half.
		if whole := have &^ 1; whole > 0 {
			if werr := send(buf[:whole]); werr != nil {
				return werr
			}
			have = copy(buf, buf[whole:have])
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// Queue hands frames to a slower writer without holding up their source.
// Live audio past limit is dropped, the oldest first, so a stall costs a call
// sound rather than adding delay; everything else is kept.
type Queue struct {
	mu     sync.Mutex
	frames []queued
	// live and audio are the bytes of live and of all audio queued.
	live   int
	audio  int
	limit  int
	closed bool
	ready  chan struct{}
}

type queued struct {
	Frame
	live bool
}

// NewQueue holds at most limit of live audio.
func NewQueue(limit time.Duration) *Queue {
	return &Queue{limit: int(limit * BytesPerSec / time.Second), ready: make(chan struct{}, 1)}
}

// PutLive adds audio that is worth nothing late.
func (q *Queue) PutLive(p []byte) { q.put(queued{Frame{Kind: Audio, Payload: p}, true}) }

// Put adds a frame that is never dropped. The queue keeps its payload.
func (q *Queue) Put(f Frame) { q.put(queued{f, false}) }

func (q *Queue) put(f queued) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	q.frames = append(q.frames, f)
	if f.Kind == Audio {
		q.audio += len(f.Payload)
	}
	if f.live {
		q.live += len(f.Payload)
	}
	for q.live > q.limit {
		i := slices.IndexFunc(q.frames, func(f queued) bool { return f.live })
		if i == len(q.frames)-1 {
			break
		}
		q.live -= len(q.frames[i].Payload)
		q.audio -= len(q.frames[i].Payload)
		q.frames = slices.Delete(q.frames, i, i+1)
	}
	q.wake()
}

func (q *Queue) wake() {
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

// Waiting is how much audio is queued.
func (q *Queue) Waiting() time.Duration {
	q.mu.Lock()
	defer q.mu.Unlock()
	return time.Duration(q.audio) * time.Second / BytesPerSec
}

// Close ends Drain once it has written what is queued.
func (q *Queue) Close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	q.wake()
}

func (q *Queue) next() (f Frame, ok, closed bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.frames) == 0 {
		return Frame{}, false, q.closed
	}
	first := q.frames[0]
	q.frames = q.frames[1:]
	if first.Kind == Audio {
		q.audio -= len(first.Payload)
	}
	if first.live {
		q.live -= len(first.Payload)
	}
	return first.Frame, true, false
}

// Drain passes the queued frames to write, one goroutine at a time, until Close or an error.
func (q *Queue) Drain(write func(Frame) error) error {
	for {
		f, ok, closed := q.next()
		switch {
		case closed:
			return nil
		case !ok:
			<-q.ready
		default:
			if err := write(f); err != nil {
				return err
			}
		}
	}
}
