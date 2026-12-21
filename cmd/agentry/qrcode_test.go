package main

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestRenderQRIsASquareOfBlackOnWhite(t *testing.T) {
	out, err := renderQR("sgnl://linkdevice?uuid=abc&pub_key=def")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) < 10 {
		t.Fatalf("a code of %d lines", len(lines))
	}
	width := -1
	for _, l := range lines {
		l = strings.TrimSuffix(strings.TrimPrefix(l, "\x1b[30;47m"), "\x1b[0m")
		if n := utf8.RuneCountInString(l); width < 0 {
			width = n
		} else if n != width {
			t.Fatalf("a line of %d modules among lines of %d", n, width)
		}
	}
	// Two rows of modules to a line, so the lines are about half the width.
	if want := width / 2; len(lines) < want-1 || len(lines) > want+2 {
		t.Errorf("%d lines for a code %d modules wide", len(lines), width)
	}
	if !strings.Contains(out, "█") || !strings.Contains(out, "▀") {
		t.Errorf("no dark modules drawn: %q", out)
	}
	// The border is blank: the first line carries no dark module.
	if strings.ContainsAny(lines[0], "█▀▄") {
		t.Errorf("the first line is not quiet: %q", lines[0])
	}
}
