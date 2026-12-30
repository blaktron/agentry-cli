package persistent

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/blaktron/agentry-cli/pkg/runner/session"
)

// The last entries, read from the transcript's end, are the ones a reading
// of the whole of it ends with, whatever the lines' lengths, with lines
// that do not parse among them and with a last one cut short.
func TestTheTranscriptsLastEntries(t *testing.T) {
	home := shortHome(t)
	path := filepath.Join(Dir(home, "assistant"), transcriptFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if got, err := Transcript(home, "assistant", 5); err != nil || got != nil {
		t.Fatalf("no transcript: %v, %v", got, err)
	}
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	add := func(raw string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // the test's own file
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(raw); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	same := func(what string) {
		t.Helper()
		all, err := Transcript(home, "assistant", 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range []int{1, 2, 7, 60, len(all), len(all) + 5} {
			want := all[max(0, len(all)-n):]
			got, err := Transcript(home, "assistant", n)
			if err != nil || len(got) != len(want) || (len(want) > 0 && !reflect.DeepEqual(got, want)) {
				t.Errorf("%s: the last %d of %d are %d entries (%v), not the ones the whole ends with", what, n, len(all), len(got), err)
			}
		}
	}
	for i := range 120 {
		// From a few bytes to several times what is read at once.
		text := strings.Repeat("x", (i*i*37)%(300<<10)) + fmt.Sprint(i)
		writeTranscript(t, home, turnAt(i, session.KindUserTurn, at, text))
		if i%11 == 0 {
			add("not an entry\n\n")
		}
	}
	same("a transcript")
	add(`{"segment":120,"run":"r","kind":"user_turn","text":"no line end"}`)
	same("no line end")
	add("\n" + `{"segment":121,"run":"r","kind":"us`)
	same("a last line cut short")
}

// What came long before the last entries is not read: not even a line past
// what a reading of the whole takes.
func TestTheTranscriptsStartIsNotRead(t *testing.T) {
	home := shortHome(t)
	path := filepath.Join(Dir(home, "assistant"), transcriptFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 17<<20)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Transcript(home, "assistant", 0); err == nil {
		t.Fatal("the whole was read past a line of 17 MiB: the test proves nothing")
	}
	for i := range 3 {
		writeTranscript(t, home, turnAt(i, session.KindUserTurn, time.Unix(0, 0).UTC(), fmt.Sprint(i)))
	}
	got, err := Transcript(home, "assistant", 2)
	if err != nil || len(got) != 2 || got[0].Text != "1" || got[1].Text != "2" {
		t.Fatalf("the last 2 are %+v, %v", got, err)
	}
}
