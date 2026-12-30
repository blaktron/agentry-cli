package adapter

import (
	"bufio"
	"errors"
	"fmt"
	"io"
)

// MaxLine bounds one line of a harness's output, an autonomous run's and a
// session's alike: a line carries a whole tool result, which can be an
// image or a large file.
const MaxLine = 64 << 20

// ErrLineTooLong ends the reading of a harness that wrote a line past
// MaxLine: nothing after it can be read.
var ErrLineTooLong = fmt.Errorf("the harness wrote a line of output longer than %d MiB, the most the runner reads", MaxLine>>20)

// Lines reads a harness's output line by line.
func Lines(r io.Reader) *bufio.Scanner {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), MaxLine)
	return sc
}

// LinesErr is why Lines stopped before the harness's output did, nil when
// the output ended.
func LinesErr(sc *bufio.Scanner) error {
	if errors.Is(sc.Err(), bufio.ErrTooLong) {
		return ErrLineTooLong
	}
	return nil
}

// endedEarly is the error of a session whose harness went before it
// answered what: why its output could no longer be read, when that is what
// ended it.
func endedEarly(what string, readErr error) error {
	if readErr != nil {
		return fmt.Errorf("%s: %w", what, readErr)
	}
	return fmt.Errorf("%s: harness ended the session before answering", what)
}
