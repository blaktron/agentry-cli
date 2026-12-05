package harnesstest

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/internal/scriptedmodel"
	"github.com/blaktron/agentry-cli/runnerimage/harness"
)

// Each request of a turn begins with the bytes of the request before it, up
// to the end of that request's last message, so a provider's cache of the
// earlier request is a prefix of the later one. Only the Messages API's
// markers on the newest messages move from one request to the next; they
// are set aside before the comparison.
func TestConsecutiveRequestsOfATurnShareTheirBeginning(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  string // the body's member that holds the conversation
		edit func(*scriptedmodel.Server) func(map[string]any)
		// moving is a marker that moves with the newest messages.
		moving string
		marked string // a member every body of the case carries
	}{
		{"the Messages API", "messages", func(*scriptedmodel.Server) func(map[string]any) { return nil }, `,"cache_control":{"type":"ephemeral"}`, `"cache_control"`},
		{"Chat Completions", "messages", func(m *scriptedmodel.Server) func(map[string]any) { return chat(m, nil) }, "", `"messages"`},
		{"Chat Completions with cache markers", "messages", func(m *scriptedmodel.Server) func(map[string]any) {
			return chat(m, func(c map[string]any) { c["cacheControl"] = true })
		}, "", `"cache_control":{"type":"ephemeral"}`},
		{"the Responses API", "input", openai, "", `"input"`},
		{"Gemini", "contents", gemini, "", `"contents"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := scriptedmodel.New(t,
				scriptedmodel.ToolCalls(scriptedmodel.Call{ID: "call_1", Name: "fs_read", Arguments: `{"path":"a.txt"}`}),
				scriptedmodel.ToolCalls(scriptedmodel.Call{ID: "call_2", Name: "fs_read", Arguments: `{"path":"b.txt"}`}).WithText("And the next."),
				scriptedmodel.Text("Both read."),
			)
			g := newGateway(t, "fs_read")
			code, events, _ := run(t, model, g, runOpts{configEdit: tc.edit(model)})
			if code != harness.ExitAnswered {
				t.Fatalf("exit %d: %s", code, types(events))
			}
			reqs := model.Requests()
			if len(reqs) != 3 {
				t.Fatalf("%d requests", len(reqs))
			}
			for i := 1; i < len(reqs); i++ {
				before, after := reqs[i-1].Body, reqs[i].Body
				if !bytes.Contains(before, []byte(tc.marked)) {
					t.Fatalf("request %d carries no %s: %s", i, tc.marked, before)
				}
				if tc.moving != "" {
					before = bytes.ReplaceAll(before, []byte(tc.moving), nil)
					after = bytes.ReplaceAll(after, []byte(tc.moving), nil)
				}
				end := endOfLastMessage(t, before, tc.key)
				if n := commonPrefix(before, after); n < end {
					t.Errorf("request %d differs from request %d at byte %d, before the end of its last message at %d:\n%s\n%s",
						i+1, i, n, end, around(before, n), around(after, n))
				}
			}
		})
	}
}

// endOfLastMessage is the offset just past the last element of body's
// top-level array named key.
func endOfLastMessage(t *testing.T, body []byte, key string) int {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(body))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		t.Fatalf("the body is not an object: %s", body)
	}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			t.Fatal(err)
		}
		if tok != key {
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
			t.Fatalf("%s is not a list: %s", key, body)
		}
		end := int(dec.InputOffset())
		for dec.More() {
			var item json.RawMessage
			if err := dec.Decode(&item); err != nil {
				t.Fatal(err)
			}
			end = int(dec.InputOffset())
		}
		return end
	}
	t.Fatalf("the body has no %s: %s", key, body)
	return 0
}

func commonPrefix(a, b []byte) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

// around is the body's text either side of offset n, for a failure's
// message.
func around(b []byte, n int) string {
	lo, hi := max(0, n-80), min(len(b), n+80)
	return strings.ReplaceAll(string(b[lo:hi]), "\n", " ")
}
