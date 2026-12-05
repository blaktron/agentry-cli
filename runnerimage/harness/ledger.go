package harness

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/blaktron/agentry-cli/runnerimage/harness/convo"
	"github.com/blaktron/agentry-cli/runnerimage/harness/llm"
)

// What follows a summary, besides the summary itself, is written by the
// harness from its record and never by the model: the task in the person's
// words, the checklist as its tool last gave it, and a ledger of the calls
// made. A summary the model writes can lose what was already done, and a
// model that cannot see what it did does it again.

// doneCall is one call the record holds, with the result it gave.
type doneCall struct {
	name, args string
	result     string
	failed     bool
}

// recordedCalls are the calls of the record that have a result, in the
// order they were made. A result names its call by its place in the reply
// where it has one, else by its id.
func recordedCalls(entries []convo.Entry) []doneCall {
	var out []doneCall
	var calls []llm.Part
	var answered []bool
	for _, e := range entries {
		switch e.Kind {
		case convo.KindAssistant:
			calls, answered = calls[:0], answered[:0]
			for _, p := range e.Parts {
				if p.Kind == llm.Call {
					calls = append(calls, p)
					answered = append(answered, false)
				}
			}
		case convo.KindResult:
			if e.Result == nil {
				continue
			}
			at := -1
			if e.Place > 0 && e.Place <= len(calls) {
				at = e.Place - 1
			} else {
				for i, c := range calls {
					if !answered[i] && c.CallID == e.CallID {
						at = i
						break
					}
				}
			}
			if at < 0 || answered[at] {
				continue
			}
			answered[at] = true
			c := calls[at]
			out = append(out, doneCall{name: c.Name, args: c.Arguments, result: e.Result.Text, failed: e.Result.Failed})
		}
	}
	return out
}

const (
	// ledgerMost is the most bytes the ledger's lines of calls take.
	ledgerMost = 6000
	// ledgerArgsMost is the most bytes of one call's arguments shown.
	ledgerArgsMost = 160
	// ledgerFilesMost is the most files named as read.
	ledgerFilesMost = 40
)

// ledgerLine is one distinct call: its tool and arguments, how often it was
// made, how many results it gave, and when it was first made.
type ledgerLine struct {
	name, args string
	times      int
	results    map[[sha256.Size]byte]bool
	first      int
}

// ledger is the record's account of the calls made: each distinct call
// once, in the order first made, with how many times it was made and
// whether its result changed, then the files read. Two calls are the same
// when the tool and the arguments are, as the loop watch counts them.
//
// It is bounded: past ledgerMost bytes the calls made fewest times are
// left out first, the calls made once before any other, and of those made
// as often the oldest first; past ledgerFilesMost files the oldest are left
// out. What was left out is counted at the end. It is empty when the
// record holds no call.
//
// scrub says the arguments and paths are scrubbed as results are, before
// anything is cut, so no part of a secret is left that its shape would no
// longer be known by.
func ledger(calls []doneCall, scrub bool) string {
	if len(calls) == 0 {
		return ""
	}
	byCall := map[string]*ledgerLine{}
	var lines []*ledgerLine
	var files []string
	clean := func(s string) string {
		if scrub {
			s = scrubText(s)
		}
		return s
	}
	for i, c := range calls {
		args := canonicalJSON(c.args)
		key := c.name + "\x00" + args
		// Arguments that are not JSON can hold line breaks; a call is one
		// line of the ledger.
		args = strings.NewReplacer("\r", `\r`, "\n", `\n`).Replace(clean(args))
		l := byCall[key]
		if l == nil {
			l = &ledgerLine{name: c.name, args: args, results: map[[sha256.Size]byte]bool{}, first: i}
			byCall[key] = l
			lines = append(lines, l)
		}
		l.times++
		l.results[sha256.Sum256([]byte(withoutNote(c.result)))] = true
		for _, p := range readPaths(c) {
			if p = clean(p); p != "" {
				files = slices.DeleteFunc(files, func(f string) bool { return f == p })
				files = append(files, p)
			}
		}
	}

	text := func(l *ledgerLine) string {
		args := l.args
		if len(args) > ledgerArgsMost {
			cut := ledgerArgsMost
			for cut > 0 && !utfStart(args[cut]) {
				cut--
			}
			args = args[:cut] + "…"
		}
		switch {
		case l.times == 1:
			return fmt.Sprintf("- %s %s: once", l.name, args)
		case len(l.results) == 1:
			return fmt.Sprintf("- %s %s: %d times, the same result each time", l.name, args, l.times)
		}
		return fmt.Sprintf("- %s %s: %d times, %d different results", l.name, args, l.times, len(l.results))
	}
	size := 0
	for _, l := range lines {
		size += len(text(l)) + 1
	}
	// What is left out first: the calls made fewest times, oldest first.
	drop := slices.Clone(lines)
	slices.SortStableFunc(drop, func(a, b *ledgerLine) int {
		if a.times != b.times {
			return a.times - b.times
		}
		return a.first - b.first
	})
	left := map[*ledgerLine]bool{}
	for _, l := range drop {
		if size <= ledgerMost {
			break
		}
		left[l] = true
		size -= len(text(l)) + 1
	}

	var b strings.Builder
	b.WriteString(runtimeNote + "the calls made so far, from the runtime's record rather than from the summary. " +
		"Each distinct call is listed once with how many times it was made; a call that gave the same result each time will give it again.\n")
	for _, l := range lines {
		if !left[l] {
			b.WriteString(text(l) + "\n")
		}
	}
	if n := len(left); n > 0 {
		fmt.Fprintf(&b, "(%d more %s left out, those made fewest times and longest ago first.)\n", n, plural(n, "call", "calls"))
	}
	if len(files) > 0 {
		more := 0
		if len(files) > ledgerFilesMost {
			more = len(files) - ledgerFilesMost
			files = files[more:]
		}
		b.WriteString("Files read: " + strings.Join(files, ", "))
		if more > 0 {
			fmt.Fprintf(&b, " (and %d read earlier)", more)
		}
		b.WriteString(".\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// readPaths are the files a call read, when its tool reads files by their
// paths: a tool named for reading (fs_read, scratch_read, read_input) with a
// path, or a list of paths, among its arguments.
func readPaths(c doneCall) []string {
	if !strings.HasSuffix(c.name, "_read") && !strings.HasPrefix(c.name, "read_") {
		return nil
	}
	var args struct {
		Path  string   `json:"path"`
		Paths []string `json:"paths"`
	}
	if json.Unmarshal([]byte(c.args), &args) != nil {
		return nil
	}
	var out []string
	for _, p := range append([]string{args.Path}, args.Paths...) {
		p = strings.TrimSpace(p)
		if p != "" && !strings.ContainsAny(p, "\r\n") && len(p) <= ledgerArgsMost {
			out = append(out, p)
		}
	}
	return out
}

// utfStart reports whether b begins a character in UTF-8.
func utfStart(b byte) bool { return b&0xC0 != 0x80 }

// plural is one or many as n says.
func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// checklistTool is the name of the tool that keeps the run's checklist.
const checklistTool = "checklist"

// lastChecklist is the checklist as its tool last gave it in the record:
// the answer of the latest call to it that did not fail, or "" when there
// is none.
func lastChecklist(calls []doneCall) string {
	for i := len(calls) - 1; i >= 0; i-- {
		if c := calls[i]; c.name == checklistTool && !c.failed && strings.TrimSpace(c.result) != "" {
			return strings.TrimSpace(c.result)
		}
	}
	return ""
}

// taskMost is the most bytes of the person's task put back after a
// summary; a task longer than that is put back up to it, with a notice.
const taskMost = 32 << 10

// tasks are the person's words a summary is followed by: the first prompt
// of the conversation, and the latest message when that is another. A
// prompt is a user entry with no note, and a message is a prompt or what
// the person sent while a turn was under way. Words from the entry keep
// onward are not given, since the conversation still holds them after the
// summary; keep is 0 when it holds none.
func tasks(entries []convo.Entry, keep int) (first, latest string) {
	at := -1
	for i, e := range entries {
		if e.Kind != convo.KindUser || (e.Note != "" && e.Note != convo.NoteSteer) {
			continue
		}
		// A message the runner sent in its own name is not the person's.
		if e.Note == convo.NoteSteer && strings.HasPrefix(e.Text, runtimeNote) {
			continue
		}
		if first == "" && e.Note == "" {
			first = e.Text
			if keep > 0 && i >= keep {
				first = ""
			}
		}
		latest, at = e.Text, i
	}
	if latest == first || (keep > 0 && at >= keep) {
		latest = ""
	}
	return first, latest
}

// putBack is what follows a summary from the record: the task, the
// person's latest message when it is another, the checklist and the
// ledger, each opened with the runtime's mark. keep is the first entry the
// conversation keeps after the summary, 0 for none. scrub says the
// ledger's arguments are scrubbed as results are; the person's words are
// theirs.
func putBack(entries []convo.Entry, keep int, scrub bool) string {
	calls := recordedCalls(entries)
	var parts []string
	first, latest := tasks(entries, keep)
	word := func(head, text string) {
		if strings.TrimSpace(text) == "" {
			return
		}
		if len(text) > taskMost {
			cut := taskMost
			for cut > 0 && !utfStart(text[cut]) {
				cut--
			}
			text = text[:cut] + "\n[The rest is left out here; it was in the conversation the summary replaced.]"
		}
		parts = append(parts, runtimeNote+head+"\n\n"+text)
	}
	word("the task as the person gave it, word for word:", first)
	word("the person's latest message, word for word:", latest)
	if list := lastChecklist(calls); list != "" {
		parts = append(parts, runtimeNote+"the checklist as its tool last gave it:\n\n"+list)
	}
	if l := ledger(calls, scrub); l != "" {
		parts = append(parts, l)
	}
	return strings.Join(parts, "\n\n")
}

// foldedResult stands, in a summary request, for a result that repeats the
// result of an earlier call with the same tool and arguments.
const foldedResult = "[The same result as an earlier call to %s with the same arguments; left out of this request.]"

// foldRepeats is msgs with each result that repeats an earlier one (the
// same tool, the same arguments and the same result, images included) folded to a line that
// says so, so a summary request is smaller and its writer sees the
// repetition. msgs itself is returned when nothing repeats, so a request
// that folds nothing reads as the conversation the server has cached.
func foldRepeats(msgs []llm.Message) []llm.Message {
	calls := map[string]llm.Part{}
	seen := map[string]bool{}
	var out []llm.Message
	for i, m := range msgs {
		for _, p := range m.Parts {
			if p.Kind == llm.Call {
				calls[p.CallID] = p
			}
		}
		if m.Role != llm.User {
			continue
		}
		for j, p := range m.Parts {
			c, ok := calls[p.CallID]
			if p.Kind != llm.Result || !ok {
				continue
			}
			h := sha256.New()
			h.Write([]byte(withoutNote(p.Text)))
			for _, img := range p.Images {
				_, _ = fmt.Fprintf(h, "\x00%s\x00%d\x00%s", img.MediaType, len(img.Data), img.Data)
			}
			key := c.Name + "\x00" + canonicalJSON(c.Arguments) + "\x00" + string(h.Sum(nil))
			if !seen[key] {
				seen[key] = true
				continue
			}
			if out == nil {
				out = slices.Clone(msgs)
			}
			if &out[i].Parts[0] == &msgs[i].Parts[0] {
				out[i].Parts = slices.Clone(m.Parts)
			}
			out[i].Parts[j].Text = fmt.Sprintf(foldedResult, c.Name)
			out[i].Parts[j].Images = nil
		}
	}
	if out == nil {
		return msgs
	}
	return out
}
