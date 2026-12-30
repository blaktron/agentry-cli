package secretmask

import (
	"bytes"
	"encoding/json"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Stream masks the values that arrive in pieces: a harness writes a reply
// as many small events, so a value the model repeats is in none of them
// whole. An entry whose text ends in what could be the start of a value is
// held until the entries after it say whether it was, and is then passed on
// with its piece of the value masked. Every other entry passes at once, and
// entries leave in the order they came. Only the text a reply streams in
// holds one (pieceKeys): a name or a version beside it that happens to end
// like the start of a value does not.
//
// Limit is for a reader who watches a reply grow: an entry is held for so
// long at most (Release), and a start that is let go is still followed, so
// the rest of its value is masked. What is written down has no Limit, and an
// entry waits until what follows decides.
//
// Pieces are followed per place: a piece goes on from the last entry with a
// piece in it, at the same key of the same shape of line. An entry without
// one (a count, a notice) can stand between two pieces of a value. A value
// that is whole in one entry is left to the caller, which masks each entry
// as it leaves.
//
// A Stream is not safe for concurrent use: the caller's lock covers every
// call, the one Watch makes later included.
type Stream struct {
	// Values are the spellings to look for, as Spellings gives them; read
	// at each entry, since a value can join them during a run.
	Values func() []string
	// Mask is what a value is replaced by.
	Mask string
	// Limit is how long an entry can be held; zero is until what follows
	// decides, or the message ends (Flush).
	Limit time.Duration

	held  []*entry
	tails map[string]*tail
	timer *time.Timer
	now   func() time.Time // time.Now when nil
}

// pieceKeys are the keys under which harnesses stream a reply, the model's
// reasoning and a call's arguments, a piece an event.
var pieceKeys = map[string]bool{"text": true, "content": true, "delta": true, "deltaContent": true, "arguments": true}

// knownStart is how much of a value a text must end in to be taken for it
// when nothing more has come in time: a shorter end is as likely a word's.
const knownStart = 4

// entry is one event on its way through the stream.
type entry struct {
	texts []*text
	line  *[]byte
	out   func()
	at    time.Time
}

// text is one string of an entry: the entry's own text, or a string value
// of its JSON line, which lies at line[from:to], its quotes included.
type text struct {
	place    string
	s        string
	own      *string
	from, to int
	holds    bool // an entry waits for what this text could be the start of
	sent     bool // passed on, so nothing can be cut from it any more
	cuts     []cut
}

// cut replaces s[from:to] of a text by with.
type cut struct {
	from, to int
	with     string
}

// tail is the end of what has come at one place, when it could be the start
// of a value, and the pieces it is made of.
type tail struct {
	s      string
	pieces []piece
}

type piece struct {
	of       *text
	from, to int
	masked   bool // passed on with this piece masked
}

// Add passes on one entry: own, the entry's text, and line, the JSON line
// behind it; either may be nil. out is called when nothing that follows can
// change them any more, at once for an entry that is not held.
func (s *Stream) Add(own *string, line *[]byte, out func()) {
	e := &entry{line: line, out: out, at: s.clock()}
	if own != nil && *own != "" {
		e.texts = append(e.texts, &text{s: *own, own: own, holds: true})
	}
	if line != nil {
		e.texts = append(e.texts, stringsOf(*line)...)
	}
	values := s.Values()
	tails := map[string]*tail{}
	for _, t := range e.texts {
		if next := s.follow(t, values); next != nil {
			tails[t.place] = next
		}
	}
	if !slices.ContainsFunc(e.texts, func(t *text) bool { return t.holds }) {
		// No piece of a reply: those before it still wait for the next one.
		for place, t := range s.tails {
			if t.pieces[0].of.holds {
				tails[place] = t
			}
		}
	}
	s.tails = tails
	s.held = append(s.held, e)
	s.release(false)
}

// Flush passes on every entry still held: the message is over, and what
// follows, if anything does, goes on from none of them.
func (s *Stream) Flush() {
	s.tails = nil
	s.release(true)
}

// Watch calls do, on a goroutine of its own, when the entries held now have
// waited for Limit; do takes the caller's lock and calls LetGo. It is called
// after each Add, Flush, Release and LetGo, and each call replaces the one
// before. A Stream without a Limit has nothing to watch.
func (s *Stream) Watch(do func()) {
	switch {
	case s.Limit == 0:
	case len(s.held) == 0:
		if s.timer != nil {
			s.timer.Stop()
		}
	case s.timer == nil:
		s.timer = time.AfterFunc(s.left(), do)
	default:
		s.timer.Reset(s.left())
	}
}

// LetGo releases the entries held, once the first of them has waited for
// Limit.
func (s *Stream) LetGo() {
	if len(s.held) > 0 && s.left() <= 0 {
		s.Release()
	}
}

// Release passes on every entry still held in the middle of a message. A
// start of a value that is long enough to be known for one goes masked, and
// a shorter one as it is; either is still followed.
func (s *Stream) Release() {
	for _, t := range s.tails {
		if len(t.s) < knownStart || !t.pieces[0].of.holds {
			continue
		}
		t.cut(0, len(t.s), s.Mask)
		for i := range t.pieces {
			t.pieces[i].masked = true
		}
	}
	s.release(true)
}

// left is what the first entry held has left of Limit.
func (s *Stream) left() time.Duration {
	return max(0, s.held[0].at.Add(s.Limit).Sub(s.clock()))
}

func (s *Stream) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// release passes on the entries at the front that wait for no tail.
func (s *Stream) release(all bool) {
	waiting := map[*text]bool{}
	for _, t := range s.tails {
		for _, p := range t.pieces {
			waiting[p.of] = p.of.holds
		}
	}
	for len(s.held) > 0 {
		e := s.held[0]
		if !all && slices.ContainsFunc(e.texts, func(t *text) bool { return waiting[t] }) {
			return
		}
		s.held = s.held[1:]
		for _, t := range e.texts {
			t.sent = true
		}
		e.apply()
		e.out()
	}
}

// follow reads t as going on from the tail at its place: a value they hold
// between them is cut from both. It returns the tail t leaves, nil when t's
// end starts no value.
func (s *Stream) follow(t *text, values []string) *tail {
	whole := piece{of: t, to: len(t.s)}
	joined := &tail{s: t.s, pieces: []piece{whole}}
	if before := s.tails[t.place]; before != nil {
		at := len(before.s)
		joined = &tail{s: before.s + t.s, pieces: append(slices.Clone(before.pieces), whole)}
		if from, to := across(joined.s, at, values); to > 0 {
			joined.cut(from, to, s.Mask)
			joined = &tail{s: joined.s[to:], pieces: []piece{{of: t, from: to - at, to: len(t.s)}}}
		}
	}
	for {
		n := startOfValue(joined.s, values)
		if n == 0 {
			return nil
		}
		// The end of a value that is whole in t starts no other one.
		_, to := across(joined.s, len(joined.s)-n, values)
		if to == 0 {
			return joined.last(n)
		}
		joined = joined.last(len(joined.s) - to)
	}
}

// across is the range of s that the values lying over the boundary at
// cover together; 0, 0 for none.
func across(s string, at int, values []string) (from, to int) {
	for _, v := range values {
		start := max(0, at-len(v)+1)
		end := min(len(s), at+len(v)-1)
		if end-start < len(v) {
			continue
		}
		i := strings.Index(s[start:end], v)
		if i < 0 {
			continue
		}
		if i += start; to == 0 || i < from {
			from = i
		}
		to = max(to, i+len(v))
	}
	return from, to
}

// startOfValue is the length of the longest end of s that begins a value
// and is not the whole of it.
func startOfValue(s string, values []string) int {
	longest := 0
	for _, v := range values {
		for n := min(len(v)-1, len(s)); n > longest; n-- {
			if s[len(s)-n] == v[0] && s[len(s)-n:] == v[:n] {
				longest = n
				break
			}
		}
	}
	return longest
}

// cut masks t.s[from:to] in the pieces it is made of that are still here:
// the first of them takes the mask, unless it stands in one passed on
// before, and the others lose their part.
func (t *tail) cut(from, to int, mask string) {
	at := 0
	for _, p := range t.pieces {
		start, end := max(from, at), min(to, at+p.to-p.from)
		switch {
		case start >= end:
		case p.masked:
			mask = ""
		case !p.of.sent:
			p.of.cuts = append(p.of.cuts, cut{from: p.from + start - at, to: p.from + end - at, with: mask})
			mask = ""
		}
		at += p.to - p.from
	}
}

// last is t's last n bytes.
func (t *tail) last(n int) *tail {
	skip := len(t.s) - n
	out := &tail{s: t.s[skip:]}
	for _, p := range t.pieces {
		drop := min(skip, p.to-p.from)
		skip -= drop
		if p.from += drop; p.from < p.to {
			out.pieces = append(out.pieces, p)
		}
	}
	return out
}

// apply writes the entry's cuts into its text and its line.
func (e *entry) apply() {
	var line bytes.Buffer
	at := 0
	for _, t := range e.texts {
		if len(t.cuts) == 0 {
			continue
		}
		var b strings.Builder
		from := 0
		for _, c := range t.cuts {
			b.WriteString(t.s[from:c.from])
			b.WriteString(c.with)
			from = c.to
		}
		b.WriteString(t.s[from:])
		if t.own != nil {
			*t.own = b.String()
			continue
		}
		line.Write((*e.line)[at:t.from])
		line.WriteString(`"` + inJSON(b.String(), false) + `"`)
		at = t.to
	}
	if at > 0 {
		line.Write((*e.line)[at:])
		*e.line = line.Bytes()
	}
}

// stringsOf are the string values of a JSON line, in their order, each
// placed by the keys that lead to it; none for a line that is no JSON.
func stringsOf(line []byte) []*text {
	type level struct {
		array bool
		key   string
		n     int
	}
	var out []*text
	var in []*level
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.UseNumber()
	for {
		before := dec.InputOffset()
		tok, err := dec.Token()
		if err == io.EOF {
			return out
		}
		if err != nil {
			return nil
		}
		var top *level
		if len(in) > 0 {
			top = in[len(in)-1]
		}
		switch d, _ := tok.(json.Delim); d {
		case '}', ']':
			in = in[:len(in)-1]
			continue
		}
		// In an object the tokens are a key and its value by turns.
		if top != nil {
			top.n++
			if !top.array && top.n%2 == 1 {
				top.key, _ = tok.(string)
				continue
			}
		}
		switch v := tok.(type) {
		case json.Delim:
			in = append(in, &level{array: v == '['})
		case string:
			if v == "" {
				continue
			}
			var place strings.Builder
			key := ""
			for _, l := range in {
				if !l.array {
					key = l.key
				}
				place.WriteByte('/')
				if l.array {
					place.WriteString(strconv.Itoa(l.n))
				} else {
					place.WriteString(l.key)
				}
			}
			quote := bytes.IndexByte(line[before:], '"')
			out = append(out, &text{place: place.String(), s: v, holds: pieceKeys[key], from: int(before) + quote, to: int(dec.InputOffset())})
		}
	}
}
