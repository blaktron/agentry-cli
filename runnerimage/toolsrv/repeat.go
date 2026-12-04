package toolsrv

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
)

// The repeat notice: across a whole run, the server counts each tool call by
// the tool and its arguments, and each failing call by the tool and its error
// text. The third identical call, and the third failure with the same error,
// have a notice appended to the tool's result, and every sixth repeats it,
// for as long as the repeating goes on. The notice never blocks a tool: the
// tool has run and its result comes first, unchanged. A harness's loop check
// sees only consecutive identical batches; this sees a repeat whatever came
// between.
//
// A second notice is for a file searched piece by piece: each search of it
// is a new call, so none is a repeat, yet a file small enough to read is
// read once for less than a handful of searches cost. The server counts the
// searches of each single file since that file was last read, and every
// fileSearchNotice-th one says how large the file is and which call reads
// it.

// Notice counts at which a repeat is pointed out: the first, then every
// repeatNoticeEvery-th.
const (
	repeatFirstNotice = 3
	repeatNoticeEvery = 6
)

const (
	// fileSearchNotice is how many searches of one file, with no read of
	// it between, come before each notice.
	fileSearchNotice = 5
	// fileSearchReads is the most read calls a file may take for its
	// searches to be pointed out: a larger file is searched for good
	// reason.
	fileSearchReads = 4
)

// repeatAdvice ends every notice.
const repeatAdvice = "Take a different step toward the goal, read the checklist, or finish."

// callCount is one distinct call's tally: how many times in a row it has
// answered with the same bytes, and a hash of those bytes. An answer that
// changed starts the tally again, so a read of text that moved is not a repeat.
type callCount struct {
	n    int
	hash [sha256.Size]byte
}

// repeatLog is a run's tallies.
type repeatLog struct {
	calls    map[string]*callCount
	failures map[string]int
	// searches counts each file's searches since it was last read.
	searches map[string]int
}

// searchedFile is one file a search read alone: the folder it is in and
// its path there, as its read tool takes it, and how the search showed it.
type searchedFile struct {
	read, rel, shown string
	bytes            int64
}

// noteFileSearch tallies a search of f alone and sets the call's notice
// when it is due: f is small enough to read in fileSearchReads calls, and
// this is another fileSearchNotice-th search of it since it was last read.
// A run without f's read tool is told nothing.
func (s *server) noteFileSearch(f searchedFile) {
	if _, ok := s.tools[f.read]; !ok || f.bytes <= 0 {
		return
	}
	page := s.spec.Limits.readCap()
	reads := (f.bytes + page - 1) / page
	if reads > fileSearchReads {
		return
	}
	s.book.Lock()
	defer s.book.Unlock()
	if s.repeats.searches == nil {
		s.repeats.searches = map[string]int{}
	}
	key := f.read + "\x00" + f.rel
	s.repeats.searches[key]++
	n := s.repeats.searches[key]
	if n%fileSearchNotice != 0 {
		return
	}
	how := "returns all of it in one call"
	if reads > 1 {
		how = fmt.Sprintf("reads it in %d calls", reads)
	}
	s.callNote = fmt.Sprintf("\n\nNote: this is search %d of %s since it was last read. It is %d bytes: %s with path %q %s, and then every question about it is answered without another search.",
		n, f.shown, f.bytes, f.read, f.rel, how)
}

// noteFileRead starts the tally of a file's searches again: the model has
// the file's text.
func (s *server) noteFileRead(tool, rel string) {
	s.book.Lock()
	defer s.book.Unlock()
	delete(s.repeats.searches, tool+"\x00"+rel)
}

// callKey identifies a call: the tool and its arguments as canonical JSON
// (object keys sorted, insignificant whitespace gone). Arguments that are
// not JSON are keyed by their trimmed bytes.
func callKey(tool string, args json.RawMessage) string {
	trimmed := bytes.TrimSpace(args)
	if len(trimmed) == 0 {
		return tool + " {}"
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return tool + " " + string(trimmed)
	}
	canon, err := json.Marshal(v) // map keys marshal sorted
	if err != nil {
		return tool + " " + string(trimmed)
	}
	if string(canon) == "null" {
		return tool + " {}"
	}
	return tool + " " + string(canon)
}

// noteRepeat tallies one finished call and returns the notice that belongs
// after its result, or "" when none does. text is the tool's own answer, and
// failed says it is an error. A repeated call's notice wins over the repeated
// failure's, so a call never carries two.
func (s *server) noteRepeat(tool string, args json.RawMessage, text string, failed bool) string {
	// Reading the checklist again is how a run re-orients, and the notice
	// itself points at it, so the checklist is never counted.
	if tool == ToolChecklist {
		return ""
	}
	if s.repeats.calls == nil {
		s.repeats.calls, s.repeats.failures = map[string]*callCount{}, map[string]int{}
	}
	sum := sha256.Sum256([]byte(text))
	key := callKey(tool, args)
	c := s.repeats.calls[key]
	if c == nil || c.hash != sum {
		c = &callCount{hash: sum}
		s.repeats.calls[key] = c
	}
	c.n++
	failures := 0
	if failed {
		fk := tool + "\x00" + text
		s.repeats.failures[fk]++
		failures = s.repeats.failures[fk]
	}
	switch {
	case isNoticeCount(c.n):
		return fmt.Sprintf("\n\nNote: this is call %d with these arguments, and the result has not changed. %s", c.n, repeatAdvice)
	case isNoticeCount(failures):
		return fmt.Sprintf("\n\nNote: %s has now failed %d times with this same error. %s", tool, failures, repeatAdvice)
	}
	return ""
}

func isNoticeCount(n int) bool {
	return n == repeatFirstNotice || (n > 0 && n%repeatNoticeEvery == 0)
}
