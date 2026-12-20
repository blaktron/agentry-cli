package convo

import (
	"fmt"
	"strings"

	"github.com/blaktron/agentry-cli/runnerimage/harness/llm"
)

// OverseerLive is the index of the first entry the overseer's view is built
// from: the one after the overseer's last summary of its own view, or the
// first that summary kept. The run's model's summaries do not move it.
func OverseerLive(entries []Entry) int {
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Kind != KindOverseerCompaction {
			continue
		}
		if k := entries[i].KeepFrom; k > 0 && k < i {
			return k
		}
		return i + 1
	}
	return 0
}

// ProjectOverseer is what the overseer is sent of the record: the whole
// conversation from its first prompt, as text and in the order it was
// recorded, with the run's model's summaries, clears and reasoning left
// out, and the overseer's own earlier replies where they were made. The
// results are the record's, so they are as scrubbed as the run's model read
// them.
//
// It is a single user message of text parts, one part for each entry that
// shows, so the view grows only at its end, and it holds no tool call or
// tool result of the API's own kind: the overseer is sent no tool, and a
// request that holds one of those without defining its tools is refused by
// some servers. Like Project it is a pure function of the entries.
func ProjectOverseer(entries []Entry) []llm.Message {
	var parts []llm.Part
	// Each part ends its own line, so a server that reads the parts as
	// one text still reads them apart.
	text := func(s string) { parts = append(parts, llm.Part{Kind: llm.Text, Text: s + "\n\n"}) }
	start := OverseerLive(entries)
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Kind == KindOverseerCompaction {
			text(entries[i].Text)
			break
		}
	}
	// The name a call went by, for the result that answers it.
	names := map[string]string{}
	for _, e := range entries[:start] {
		noteCalls(names, e)
	}
	for _, e := range entries[start:] {
		noteCalls(names, e)
		switch e.Kind {
		case KindUser:
			// Its own guidance is in the view as its own reply.
			if e.Note == NoteOverseer {
				continue
			}
			if Runtime(e.Note) {
				text("Runtime: " + e.Text)
			} else {
				text("Person: " + e.Text)
			}
		case KindAssistant:
			text(renderReply(e))
		case KindStub:
			text("Runtime: " + e.Text)
		case KindResult:
			if e.Result != nil {
				text(renderResult(names, e))
			}
		case KindOverseer:
			text("You, earlier (" + e.Reason + "): " + e.Text)
		case KindLedger:
			text("You, earlier (ledger): " + e.Text)
		}
	}
	if len(parts) == 0 {
		return nil
	}
	return []llm.Message{{Role: llm.User, Parts: parts}}
}

// noteCalls remembers the names of the calls a reply made.
func noteCalls(names map[string]string, e Entry) {
	if e.Kind != KindAssistant {
		return
	}
	for _, p := range e.Parts {
		if p.Kind == llm.Call {
			names[p.CallID] = p.Name
		}
	}
}

// renderReply is the run's model's reply as text: what it wrote and the
// calls it made, with the arguments as it wrote them. Its reasoning is left
// out.
func renderReply(e Entry) string {
	var b strings.Builder
	b.WriteString("Agent:")
	for _, p := range e.Parts {
		switch p.Kind {
		case llm.Text:
			if t := strings.TrimSpace(p.Text); t != "" {
				b.WriteString("\n" + t)
			}
		case llm.Call:
			fmt.Fprintf(&b, "\n[call %s %s]", p.Name, string(p.Arguments))
		}
	}
	return b.String()
}

// renderResult is a tool's result as text.
func renderResult(names map[string]string, e Entry) string {
	r := e.Result
	name := r.Name
	if name == "" {
		name = names[e.CallID]
	}
	head := "Result of " + name
	if r.Failed {
		head += " (failed)"
	}
	out := head + ":\n" + r.Text
	if n := len(r.Images); n > 0 {
		out += fmt.Sprintf("\n[%d image(s) not shown]", n)
	}
	return out
}
