package sound

import "math"

// Lengths, in samples, of the pieces Stretch puts together: each piece ends
// in an overlap that fades into the next, whose start is sought where the
// waves match best.
const (
	pieceLen   = Rate * 40 / 1000
	overlapLen = Rate * 8 / 1000
	seekLen    = Rate * 15 / 1000
	pieceStep  = pieceLen - overlapLen
)

// Stretch plays speech faster without raising its pitch, by leaving out
// pieces shorter than a syllable. At speed 1 the sound passes unchanged.
type Stretch struct {
	in []int16
	// fade is the end of the last piece, still to fade into the next.
	fade []int16
}

// Add takes samples to play at speed, 1 or more, and returns those ready.
func (s *Stretch) Add(samples []int16, speed float64) []int16 {
	s.in = append(s.in, samples...)
	var out []int16
	if speed <= 1 {
		if s.fade != nil && len(s.in) < seekLen+overlapLen {
			return nil
		}
		return s.Flush()
	}
	skip := int(float64(pieceStep) * speed)
	for len(s.in) >= max(seekLen+pieceLen, skip) {
		at := s.join(&out)
		if at == 0 {
			out = append(out, s.in[:pieceStep]...)
		} else {
			out = append(out, s.in[at:at+pieceStep-overlapLen]...)
			at -= overlapLen
		}
		s.fade = append([]int16(nil), s.in[at+pieceStep:at+pieceLen]...)
		s.in = s.in[skip:]
	}
	return out
}

// Flush returns all that is left.
func (s *Stretch) Flush() []int16 {
	var out []int16
	if s.fade != nil && len(s.in) < overlapLen {
		out = append(out, s.fade...)
	} else {
		out = append(out, s.in[s.join(&out):]...)
	}
	s.in, s.fade = nil, nil
	return out
}

// join fades the last piece into the input where they match best, adding
// that to out, and returns where the input goes on; 0 with nothing to join.
func (s *Stretch) join(out *[]int16) int {
	if s.fade == nil {
		return 0
	}
	at := bestMatch(s.fade, s.in[:min(len(s.in), seekLen+overlapLen)])
	for i, old := range s.fade {
		next := int(s.in[at+i])
		*out = append(*out, int16((int(old)*(overlapLen-i)+next*i)/overlapLen))
	}
	s.fade = nil
	return at + overlapLen
}

// bestMatch is the offset into in at which it is most like want.
func bestMatch(want, in []int16) int {
	best, bestScore := 0, math.Inf(-1)
	for at := 0; at+len(want) <= len(in); at++ {
		var dot, energy float64
		for i, w := range want {
			v := float64(in[at+i])
			dot += float64(w) * v
			energy += v * v
		}
		if score := dot / math.Sqrt(energy+1); score > bestScore {
			best, bestScore = at, score
		}
	}
	return best
}
