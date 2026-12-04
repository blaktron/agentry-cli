package toolsrv

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/blaktron/agentry-cli/runnerimage/toolargs"
)

// List calls: the tools that read, search and fetch take a list beside
// their single argument, so a model that makes one call a reply can still
// ask for several things in it. Each item is a call of its own to the same
// tool, with every other argument as given: it passes the same access and
// network rules, is counted for the repeat notice and the re-read stub, and
// gets the same help when it names nothing. Its answer goes under its own
// heading, an item that fails is that part's error, and the answer as a
// whole fails only when every item does.

// listArg is a tool's single argument and the list beside it.
type listArg struct{ single, list string }

// listTools are the tools that take a list.
var listTools = map[string]listArg{
	ToolFSRead:      {"path", "paths"},
	ToolScratchRead: {"path", "paths"},
	ToolReadInput:   {"path", "paths"},
	ToolGrep:        {"pattern", "patterns"},
	ToolFetch:       {"url", "urls"},
}

const (
	// listMost is the most items one call takes.
	listMost = 10
	// listShareBytes and listShareLines are the least of the result an item
	// is given: past what the result has room for at that, the rest of the
	// list is left out, and the answer says which items to ask for again.
	listShareBytes = 4 << 10
	listShareLines = 100
	// listNoteRoom is what the answer keeps free for its last line, and
	// listItemNoteRoom what it keeps free beside each item for the notices
	// that follow a call's answer (the repeat notice, a search's note).
	listNoteRoom     = 1 << 10
	listItemNoteRoom = 512
)

// listProp is the list argument's schema.
func listProp(l listArg, what string) map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"},
		"description": fmt.Sprintf("several %s at once in place of %s, at most %d; each %s, under its own heading", l.list, l.single, listMost, what)}
}

// withList adds a tool's list argument to its schema; one of the two is
// then needed, not the single one.
func withList(schema map[string]any, l listArg, what string) map[string]any {
	schema["properties"].(map[string]any)[l.list] = listProp(l, what)
	if req, ok := schema["required"].([]string); ok {
		var rest []string
		for _, r := range req {
			if r != l.single {
				rest = append(rest, r)
			}
		}
		schema["required"] = rest
		if len(rest) == 0 {
			delete(schema, "required")
		}
	}
	return schema
}

// callList answers a call that gives the tool's list. listed is false when
// the call gives none, for the tool to answer as a single call.
//
// Arguments are read as the tools read them: the whole object may arrive
// as one JSON string, and a member's name matches without regard to case.
func (s *server) callList(d toolDef, l listArg, raw json.RawMessage) (text string, isErr, listed bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) > 0 && raw[0] == '"' {
		var inner string
		if json.Unmarshal(raw, &inner) != nil {
			return "", false, false
		}
		raw = []byte(inner)
	}
	var a map[string]json.RawMessage
	if json.Unmarshal(raw, &a) != nil {
		return "", false, false
	}
	// given is the members named name, whatever their case, that are not
	// null.
	given := func(name string) (keys []string) {
		for k, v := range a {
			if strings.EqualFold(k, name) && string(bytes.TrimSpace(v)) != "null" {
				keys = append(keys, k)
			}
		}
		return keys
	}
	lists := given(l.list)
	if len(lists) == 0 {
		return "", false, false
	}
	refuse := func(format string, args ...any) (string, bool, bool) {
		return d.name + ": " + fmt.Sprintf(format, args...), true, true
	}
	if len(lists) > 1 {
		return refuse("give %s once", l.list)
	}
	if len(given(l.single)) > 0 {
		return refuse("give %s or %s, not both: %s for one, %s for several", l.single, l.list, l.single, l.list)
	}
	var items struct {
		List []string `json:"list"`
	}
	if toolargs.Decode(json.RawMessage(`{"list":`+string(a[lists[0]])+`}`), &items, false) != nil {
		return refuse("%s must be a list of strings", l.list)
	}
	switch {
	case len(items.List) == 0:
		return refuse("%s is empty: give at least one, or %s for one", l.list, l.single)
	case len(items.List) > listMost:
		return refuse("%s holds %d items, and a call takes at most %d: ask for the rest in another call", l.list, len(items.List), listMost)
	}
	if d.name == ToolFetch {
		// A list is for reading: a write made to many addresses at once,
		// or many responses saved at one path, is not what it is for.
		if len(given("saveTo")) > 0 {
			return refuse("saveTo saves one response: give url with it, not urls")
		}
		for _, k := range given("method") {
			var m string
			if json.Unmarshal(a[k], &m) != nil || (m != "" && !strings.EqualFold(m, http.MethodGet) && !strings.EqualFold(m, http.MethodHead)) {
				return refuse("urls are fetched with GET or HEAD only: give url for another method")
			}
		}
	}
	delete(a, lists[0])
	return s.runList(d, l, a, items.List)
}

// runList runs each item of a list call as a call of its own, with the
// other arguments a.
func (s *server) runList(d toolDef, l listArg, a map[string]json.RawMessage, items []string) (text string, isErr, listed bool) {
	refuse := func(format string, args ...any) (string, bool, bool) {
		return d.name + ": " + fmt.Sprintf(format, args...), true, true
	}

	b := s.spec.Limits.budget()
	heads := make([]string, len(items))
	room := budget{bytes: b.bytes - listNoteRoom, lines: b.lines - 2}
	for i, item := range items {
		heads[i] = listHead(l.single, item)
		room = room.less(heads[i] + "\n\n")
		room = budget{bytes: room.bytes - listItemNoteRoom, lines: room.lines - 3}
	}
	run := len(items)
	for run > 1 && (room.bytes/int64(run) < listShareBytes || room.lines/run < listShareLines) {
		run--
	}
	share := budget{bytes: max(room.bytes/int64(run), 1), lines: max(room.lines/run, 1)}

	var out strings.Builder
	failed, done := 0, 0
	personsInput := true
	for i, item := range items[:run] {
		if s.stoppedReason() != "" {
			break
		}
		v, err := json.Marshal(item)
		if err != nil {
			return refuse("%s holds an item that is not text", l.list)
		}
		a[l.single] = v
		one, err := json.Marshal(a)
		if err != nil {
			return refuse("%v", err)
		}
		s.callPersonsInput = false
		part, partErr := s.callOne(d, one, share)
		personsInput = personsInput && s.callPersonsInput
		head := heads[i]
		if partErr {
			failed++
			head += " (failed)"
		}
		done++
		if out.Len() > 0 {
			out.WriteString("\n\n")
		}
		out.WriteString(head + "\n" + part)
	}
	if left := items[done:]; len(left) > 0 {
		why := "to keep the result within its size"
		if done < run {
			why = "because the call was stopped"
		}
		fmt.Fprintf(&out, "\n\n[Not read %s: %s. Ask for %s in another call.]", why, quoteList(left), plural(len(left), "it", "them"))
	}
	// The answer is the person's input, travelling past the gateway's scan
	// as one, only when every part of it is: an error's words are scanned
	// as a single call's are.
	s.callStubbed, s.callPersonsInput = false, personsInput && done > 0
	s.callNotInput = failed > 0
	return b.fitResult(d.name, out.String()), failed == done, true
}

// listHead is an item's heading in a list call's answer.
func listHead(single, item string) string {
	if cut, ok := cutText(item, 200); ok {
		item = cut + "…"
	}
	return fmt.Sprintf("## %s %q", single, item)
}

// quoteList is items quoted and joined, as an answer names them.
func quoteList(items []string) string {
	q := make([]string, len(items))
	for i, it := range items {
		if cut, ok := cutText(it, 200); ok {
			it = cut + "…"
		}
		q[i] = fmt.Sprintf("%q", it)
	}
	return strings.Join(q, ", ")
}
