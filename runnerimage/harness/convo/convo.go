// Package convo is a conversation's record: an append-only file of one JSON
// entry a line, and the messages a model request is built from, which are a
// pure function of that file.
//
// Nothing is ever rewritten. A tool call is recorded before it runs and its
// result after, so a process that died in between leaves a call with no
// result; such a call is shown to the model as failed and is never run
// again.
//
// An entry also says when things happened and what answered: the times of a
// model request, the model's name, how long a tool took. None of that is
// part of the messages, which are the same with or without it.
//
// What the model is sent can still change: a cut-off reply gives way to a
// stub, old tool results to placeholders, and the whole conversation to a
// summary of it. Each such change is an entry of its own, an edit, that says
// what the messages show from then on. The entries it covers stay in the
// file, and the same file always gives the same messages.
//
// A model's reasoning is sent back only while the conversation before it is
// the one it was written in: a server may bind a reasoning block to what
// came before it, the system prompt and the tools included, and refuse the
// block once that has changed. So the replies recorded before a clear, a
// compaction or a change of frame go back without their reasoning.
package convo

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"github.com/blaktron/agentry-cli/runnerimage/harness/llm"
)

// Version is the format of the file, written in its first entry.
const Version = 1

// Kinds of entry.
const (
	// KindHeader opens the file.
	KindHeader = "header"
	// KindUser is a message from the runner: a prompt.
	KindUser = "user"
	// KindAssistant is a whole reply of the model.
	KindAssistant = "assistant"
	// KindCall says a call is about to run.
	KindCall = "call"
	// KindResult is a call's result.
	KindResult = "result"
	// KindUsage is a model request's token count.
	KindUsage = "usage"
	// KindStub replaces the assistant message before it with its text: a
	// reply the output limit cut off, taken out of what the model is sent.
	KindStub = "stub"
	// KindClear replaces the results of the calls it lists with short
	// placeholders.
	KindClear = "clear"
	// KindCompaction replaces everything before it with its text, a summary
	// of the conversation, but for the entries from KeepFrom on.
	KindCompaction = "compaction"
	// KindFrame says what the conversation is sent with from here on: Frame
	// is a digest of the model, the system prompt and the tools. A process
	// that opens the conversation with another writes a new one.
	KindFrame = "frame"
	// KindOverseer is a reply of the overseer, the second model that reads
	// the whole record: Text is what it said and Reason what it was asked
	// for. The run's model is never sent it as a reply of its own.
	KindOverseer = "overseer"
	// KindOverseerCompaction replaces, in the overseer's view only, every
	// entry before it with its text, but for the entries from KeepFrom on.
	// The run's model's view is not changed by it.
	KindOverseerCompaction = "overseer_compaction"
	// KindLedger is the overseer's progress ledger of the run: Text is the
	// ledger as it wrote it and Stall the run's stall count after it. The
	// newest one before a summary of the run's own follows that summary.
	KindLedger = "ledger"
)

// LedgerHead opens the overseer's ledger where the run's model reads it.
const LedgerHead = "Note from the agent runtime, not the user: the overseer's progress ledger of the run, from its view of the whole conversation:\n"

// ByOverseer is the By of an entry the overseer's request made or the
// overseer wrote.
const ByOverseer = "overseer"

// Who wrote a user entry that is not the runner's prompt.
const (
	// NoteNudge is the runtime's message after a repeated call.
	NoteNudge = "nudge"
	// NoteCut is the runtime's message after a cut-off reply.
	NoteCut = "cut"
	// NoteContinue is the runner's answer to a turn that was about to end.
	NoteContinue = "continue"
	// NoteSteer is a message the person sent while a turn was under way.
	// A file may also hold the runner's own under it, its text opening with
	// the runtime's mark; it is sent as the person's.
	NoteSteer = "steer"
	// NoteStopped is the runtime's message after a turn the runner stopped.
	NoteStopped = "stopped"
	// NoteEmpty is the runtime's message after a reply that held no text
	// and no call.
	NoteEmpty = "empty"
	// NoteFinal is the runner's last ask of a run, answered with no call.
	NoteFinal = "final"
	// NoteNotice is a message the runner sent in its own name while a turn
	// was under way. NoteSteer is the person's.
	NoteNotice = "notice"
	// NoteOverseer is the overseer's guidance, in the runtime's voice.
	NoteOverseer = "overseer"
)

// Runtime reports whether a user entry with note is the agent runtime's
// own message to the model rather than the person's words. Every such
// entry's text opens with the runtime's mark.
func Runtime(note string) bool {
	switch note {
	case NoteNudge, NoteCut, NoteContinue, NoteStopped, NoteEmpty, NoteFinal, NoteNotice, NoteOverseer:
		return true
	}
	return false
}

// Entry is one line of the file. Kind says which fields are set.
type Entry struct {
	Kind string `json:"kind"`
	// At is when the entry was written.
	At string `json:"at,omitempty"`

	// Version and Conversation are set on the header.
	Version      int    `json:"version,omitempty"`
	Conversation string `json:"conversation,omitempty"`

	// Text is a user message's text, a stub's, or a compaction's summary as
	// the model is sent it.
	Text string `json:"text,omitempty"`
	// Note says a user entry is not the runner's prompt and who wrote it,
	// one of the Note constants. A prompt has none.
	Note string `json:"note,omitempty"`
	// Parts is an assistant message.
	Parts []llm.Part `json:"parts,omitempty"`
	// Finish is why the assistant's reply ended.
	Finish string `json:"finish,omitempty"`

	// CallID names the call of a call or result entry, and Result is the
	// result of a result entry.
	CallID string    `json:"callId,omitempty"`
	Result *llm.Part `json:"result,omitempty"`
	// Place, on a call or result entry, is the call's place among the calls
	// of its reply, from 1. Calls sent together are recorded in the order
	// they return, and a reply may use one id for more than one call, so the
	// place says which call an entry is about. An entry written without one
	// is matched by its call id, in the order the entries were recorded.
	Place int `json:"place,omitempty"`

	// Usage is set on a usage entry.
	Usage *llm.Usage `json:"usage,omitempty"`
	// Model, on a usage entry, is the model that answered the request, as
	// its server named it. Started, FirstByte and Ended are when the request
	// was sent, when the first byte of its reply was read and when the reply
	// was whole, each written like At. One that is not known is left out,
	// and a file written before they were recorded has none.
	Model     string `json:"model,omitempty"`
	Started   string `json:"started,omitempty"`
	FirstByte string `json:"firstByte,omitempty"`
	Ended     string `json:"ended,omitempty"`
	// DurationMS, on a result entry, is how long the tool took to answer,
	// in milliseconds. It is left out of a result the harness wrote for a
	// call it did not send, or whose answer it did not wait for.
	DurationMS *int64 `json:"durationMs,omitempty"`

	// Cleared is set on a clear entry: each result it replaces.
	Cleared []Cleared `json:"cleared,omitempty"`

	// KeepFrom, on a compaction entry, is the index in the file of the first
	// entry the summary does not replace. Zero keeps none.
	KeepFrom int `json:"keepFrom,omitempty"`
	// Reason says why a compaction or a clear was made, what a stub stands
	// for, and, on a usage entry, what a request was that was not one of
	// the conversation's own.
	Reason string `json:"reason,omitempty"`
	// Window, on a compaction entry, is the model's window in tokens as the
	// harness had learned it from the server by then, zero when it had not.
	Window int `json:"window,omitempty"`
	// Frame is set on a frame entry.
	Frame string `json:"frame,omitempty"`
	// Stall, on a ledger entry, is the stall count after it.
	Stall int `json:"stall,omitempty"`
	// By, on a usage entry, says the request was the overseer's, and on a
	// compaction entry that the overseer wrote its summary. Absent, the
	// run's model did.
	By string `json:"by,omitempty"`
}

// Cleared is one result a clear entry replaces: the call, and the text the
// model is sent in the result's place.
type Cleared struct {
	CallID string `json:"callId"`
	Text   string `json:"text"`
	// Entry is the index in the file of the result entry that is replaced.
	// A call id can be used more than once in a conversation, and the entry
	// says which of its results is meant. A clear written without one
	// replaces every result of the call id that was recorded before it.
	Entry int `json:"entry,omitempty"`
}

// Texts the model is shown for a call that has no recorded result.
const (
	// Interrupted is the result of a call that was started and whose
	// result was never recorded.
	Interrupted = "This call was interrupted before its result was recorded. It may have run in part. It was not run again."
	// NotRun is the result of a call that was never started.
	NotRun = "This call was not run."
)

var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// Log is an open conversation.
type Log struct {
	mu      sync.Mutex
	f       *os.File
	entries []Entry
	now     func() time.Time
}

// Open opens the conversation id in dir, creating it when there is none.
// It reports whether the conversation already held a message.
func Open(dir, id string) (*Log, bool, error) {
	if !idPattern.MatchString(id) {
		return nil, false, fmt.Errorf("conversation id %q: use letters, digits, '.', '_' and '-', at most 128", id)
	}
	path := filepath.Join(dir, id+".jsonl")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, false, fmt.Errorf("conversation %s: %w", id, err)
	}
	l := &Log{f: f, now: time.Now}
	if err := l.load(id); err != nil {
		_ = f.Close()
		return nil, false, fmt.Errorf("conversation %s: %w", id, err)
	}
	existed := false
	for _, e := range l.entries {
		if e.Kind == KindUser || e.Kind == KindAssistant {
			existed = true
			break
		}
	}
	return l, existed, nil
}

// load reads the file's entries, drops a last line a dying process left
// half written, and writes the header of a new file.
func (l *Log) load(id string) error {
	raw, err := os.ReadFile(l.f.Name())
	if err != nil {
		return err
	}
	good := 0
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64<<10), 256<<20)
	for sc.Scan() {
		line := sc.Bytes()
		end := good + len(line) + 1
		if end > len(raw) {
			// The last line has no newline: it was not finished.
			break
		}
		var e Entry
		if err := json.Unmarshal(line, &e); err != nil {
			return fmt.Errorf("line %d is not an entry: %w", len(l.entries)+1, err)
		}
		l.entries = append(l.entries, e)
		good = end
	}
	if err := sc.Err(); err != nil {
		return err
	}
	if good != len(raw) {
		if err := l.f.Truncate(int64(good)); err != nil {
			return err
		}
	}
	if _, err := l.f.Seek(int64(good), 0); err != nil {
		return err
	}
	if len(l.entries) == 0 {
		return l.append(Entry{Kind: KindHeader, Version: Version, Conversation: id})
	}
	h := l.entries[0]
	switch {
	case h.Kind != KindHeader:
		return errors.New("the file does not start with a header")
	case h.Version != Version:
		return fmt.Errorf("the file is format %d, this harness reads format %d", h.Version, Version)
	case h.Conversation != id:
		return fmt.Errorf("the file holds conversation %q", h.Conversation)
	}
	return nil
}

// Append writes one entry and makes it durable before it returns.
func (l *Log) Append(e Entry) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.append(e)
}

func (l *Log) append(e Entry) error {
	e.At = l.now().UTC().Format(time.RFC3339Nano)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(e); err != nil {
		return err
	}
	if _, err := l.f.Write(buf.Bytes()); err != nil {
		return err
	}
	if err := l.f.Sync(); err != nil {
		return err
	}
	l.entries = append(l.entries, e)
	return nil
}

// Close closes the file.
func (l *Log) Close() error { return l.f.Close() }

// Entries returns a copy of the entries.
func (l *Log) Entries() []Entry {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Entry(nil), l.entries...)
}

// Messages is the conversation as a model request carries it. Each
// assistant message's calls are answered in the message that follows it, in
// the order the model made them; a call with no recorded result is answered
// as failed.
func (l *Log) Messages() []llm.Message {
	l.mu.Lock()
	defer l.mu.Unlock()
	return Project(l.entries)
}

// Frame is the digest of the newest frame entry, "" when there is none.
func (l *Log) Frame() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := len(l.entries) - 1; i >= 0; i-- {
		if l.entries[i].Kind == KindFrame {
			return l.entries[i].Frame
		}
	}
	return ""
}

// Len is how many entries the file holds.
func (l *Log) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.entries)
}

// Live is the index of the first entry the messages are built from: the one
// after the last compaction, or the first that compaction kept.
func Live(entries []Entry) int {
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Kind != KindCompaction {
			continue
		}
		if k := entries[i].KeepFrom; k > 0 && k < i {
			return k
		}
		return i + 1
	}
	return 0
}

// Placeholders is the text each cleared result is replaced by, under the
// index of its result entry.
func Placeholders(entries []Entry) map[int]string {
	out := map[int]string{}
	// results is the result entries of each call id so far, oldest first.
	results := map[string][]int{}
	for i, e := range entries {
		switch e.Kind {
		case KindResult:
			if e.Result != nil {
				results[e.CallID] = append(results[e.CallID], i)
			}
		case KindClear:
			for _, c := range e.Cleared {
				switch {
				case c.Entry == 0:
					// The first entry of a file is its header, so no
					// result is at index zero: the clear names none.
					for _, r := range results[c.CallID] {
						out[r] = c.Text
					}
				case c.Entry > 0 && c.Entry < i && entries[c.Entry].Kind == KindResult && entries[c.Entry].Result != nil:
					out[c.Entry] = c.Text
					// Any other index names no result written before the
					// clear, and replaces nothing.
				}
			}
		}
	}
	return out
}

// answers is what the record holds for one reply's calls. Entries that say
// a call's place are kept by it: the result entry of each place, and the
// places started. The others are kept by call id: the result entries of each
// id in the order they were recorded, and how many calls of each id were
// started.
type answers struct {
	placed  map[int]int
	begun   map[int]bool
	results map[string][]int
	started map[string]int
}

func newAnswers() *answers {
	return &answers{placed: map[int]int{}, begun: map[int]bool{}, results: map[string][]int{}, started: map[string]int{}}
}

// Project is Messages for a list of entries.
//
// A result answers a call of the reply it was recorded after, never one of
// another reply, so a call id that a server uses again names a new call. A
// result that says its call's place answers the call at that place; one
// that does not, where its reply uses an id more than once, answers that
// id's calls in the order the results were recorded.
func Project(entries []Entry) []llm.Message {
	replies := map[int]*answers{}
	cleared := Placeholders(entries)
	stubs := map[int]string{}
	lastAssistant := -1
	summary := -1
	// edited is the index of the last entry that changed what earlier
	// messages show. The replies before it are sent without reasoning.
	edited := -1
	for i, e := range entries {
		switch e.Kind {
		case KindCall:
			switch a := replies[lastAssistant]; {
			case a == nil:
			case e.Place > 0:
				a.begun[e.Place] = true
			default:
				a.started[e.CallID]++
			}
		case KindResult:
			a := replies[lastAssistant]
			if a == nil || e.Result == nil {
				break
			}
			if e.Place > 0 {
				if _, dup := a.placed[e.Place]; !dup {
					a.placed[e.Place] = i
				}
				break
			}
			a.results[e.CallID] = append(a.results[e.CallID], i)
		case KindAssistant:
			lastAssistant = i
			replies[i] = newAnswers()
		case KindStub:
			if lastAssistant >= 0 {
				stubs[lastAssistant] = e.Text
			}
		case KindClear:
			edited = i
		case KindCompaction:
			edited = i
			summary = i
		case KindFrame:
			// A frame is written only when it differs from the one before
			// it, or when the record names none. Either way a reply made
			// before it was made under another, or under one nobody
			// recorded.
			if lastAssistant >= 0 {
				edited = i
			}
		}
	}
	// answer is the results of the calls of the reply at index reply.
	answer := func(reply int, calls []llm.Part) []llm.Part {
		var out []llm.Part
		a := replies[reply]
		// recorded is the result entry at index at, as the model is sent it.
		recorded := func(at int) llm.Part {
			if text, gone := cleared[at]; gone {
				return llm.Part{Text: text}
			}
			return *entries[at].Result
		}
		seen := map[string]int{}
		for k, c := range calls {
			var r llm.Part
			if at, ok := a.placed[k+1]; ok {
				r = recorded(at)
			} else if a.begun[k+1] {
				r = llm.Part{Failed: true, Text: Interrupted}
			} else {
				n := seen[c.CallID]
				seen[c.CallID]++
				switch byID := a.results[c.CallID]; {
				case n < len(byID):
					r = recorded(byID[n])
				case n < a.started[c.CallID]:
					r = llm.Part{Failed: true, Text: Interrupted}
				default:
					r = llm.Part{Failed: true, Text: NotRun}
				}
			}
			r.Kind, r.CallID, r.Name = llm.Result, c.CallID, c.Name
			out = append(out, r)
		}
		return out
	}

	var msgs []llm.Message
	// user adds parts to the conversation as the user's. Entries that
	// follow one another without a reply between them are one message.
	user := func(parts ...llm.Part) {
		if n := len(msgs); n > 0 && msgs[n-1].Role == llm.User {
			msgs[n-1].Parts = append(msgs[n-1].Parts, parts...)
			return
		}
		msgs = append(msgs, llm.Message{Role: llm.User, Parts: parts})
	}
	if summary >= 0 {
		text := entries[summary].Text
		// The overseer's newest ledger of the run, written before the
		// summary, follows it, so the goal survives the summary in words the
		// run's model did not write.
		for i := summary - 1; i >= 0; i-- {
			if entries[i].Kind == KindLedger {
				text += "\n\n" + LedgerHead + entries[i].Text
				break
			}
		}
		user(llm.Part{Kind: llm.Text, Text: text})
	}
	// open is the calls of the reply at index asked that are not answered
	// yet.
	var open []llm.Part
	asked := -1
	for i := Live(entries); i < len(entries); i++ {
		e := entries[i]
		switch e.Kind {
		case KindUser:
			parts := answer(asked, open)
			open = nil
			user(append(parts, llm.Part{Kind: llm.Text, Text: e.Text, Runtime: Runtime(e.Note)})...)
		case KindAssistant:
			if len(open) > 0 {
				user(answer(asked, open)...)
				open = nil
			}
			if stub, ok := stubs[i]; ok {
				msgs = append(msgs, llm.Message{Role: llm.Assistant, Parts: []llm.Part{{Kind: llm.Text, Text: stub}}})
				continue
			}
			asked = i
			var parts []llm.Part
			for _, p := range e.Parts {
				if p.Kind == llm.Reasoning && i < edited {
					continue
				}
				parts = append(parts, p)
				if p.Kind == llm.Call {
					open = append(open, p)
				}
			}
			// A reply that was reasoning alone leaves no message.
			if len(parts) > 0 {
				msgs = append(msgs, llm.Message{Role: llm.Assistant, Parts: parts})
			}
		}
	}
	if len(open) > 0 {
		user(answer(asked, open)...)
	}
	return msgs
}
