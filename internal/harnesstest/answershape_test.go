package harnesstest

import (
	"bytes"
	"net/http"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/internal/scriptedmodel"
	"github.com/blaktron/agentry-cli/runnerimage/harness"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// shapeSchema is a QuickAgent's output schema every API's structured
// output takes.
const shapeSchema = `{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"]}`

// shapeMembers are where each API carries a structured output.
var shapeMembers = map[string]string{
	"anthropic":        `"output_config":{"format"`,
	"chat completions": `"response_format":`,
	"responses":        `"text":{"format"`,
	"gemini":           `"responseJsonSchema":`,
}

// withAnswer adds the answer's schema, and strict tools where the API has
// them, to a configuration edit.
func withAnswer(api string, edit func(map[string]any), schema string) func(map[string]any) {
	return func(c map[string]any) {
		edit(c)
		c["answerSchema"] = rawJSON(schema)
		if api == "anthropic" || api == "responses" {
			c["model"].(map[string]any)["strictTools"] = true
		}
	}
}

type rawJSON string

func (r rawJSON) MarshalJSON() ([]byte, error) { return []byte(r), nil }

// answerAskedFor runs a turn whose first answer the runner sends back, as
// a run sends back an answer that misses its schema, asking for it in words
// only; it returns the requests and the events.
func answerAskedFor(t *testing.T, model *scriptedmodel.Server, edit func(map[string]any)) ([]scriptedmodel.Request, []proto.Event) {
	t.Helper()
	s := oneShot(t, model, newGateway(t, "fs_read"), t.TempDir(), "run-1", edit)
	s.send(proto.Command{Type: proto.CmdPrompt, Text: "Read a and answer."})
	s.until(proto.TypeTurnEnding)
	s.send(proto.Command{Type: proto.CmdContinue, Text: "Note from the agent runtime, not the user: the answer is not JSON. Write it again.", NoCalls: true})
	if end, _ := s.until(proto.TypeTurnEnd); end.Reason != proto.EndAnswered {
		t.Fatalf("the turn ended %+v", end)
	}
	if code := s.end(); code != harness.ExitAnswered {
		t.Fatalf("exit %d", code)
	}
	return model.Requests(), s.all
}

// On every API, the request that asks for the answer in words only asks
// for it in the shape of the answer's schema, by the API's structured
// output; no other request does.
func TestTheAnswerIsAskedForInItsSchemasShape(t *testing.T) {
	for _, api := range wireAPIs {
		t.Run(api.name, func(t *testing.T) {
			model := scriptedmodel.New(t,
				asks("c1", "fs_read", `{"path":"a"}`),
				scriptedmodel.Text("The answer is alpha."),
				scriptedmodel.Text(`{"answer":"alpha"}`),
			)
			reqs, events := answerAskedFor(t, model, withAnswer(api.name, api.on(model), shapeSchema))
			if len(reqs) != 3 {
				t.Fatalf("%d requests", len(reqs))
			}
			member := []byte(shapeMembers[api.name])
			for i, r := range reqs {
				if got, want := bytes.Contains(r.Body, member), i == 2; got != want {
					t.Errorf("request %d carries the answer's shape: %v, want %v: %s", i+1, got, want, r.Body)
				}
			}
			if w := warnings(events, proto.WarnAnswerFormat); len(w) != 0 {
				t.Errorf("warned %+v", w)
			}
		})
	}
}

// A server that refuses the request for the answer in its shape is sent it
// again without the shape or strict tools, and every request after it goes
// the same way; the run is told once.
func TestARefusedShapeIsSentAgainPlain(t *testing.T) {
	model := scriptedmodel.New(t,
		asks("c1", "fs_read", `{"path":"a"}`),
		scriptedmodel.Text("The answer is alpha."),
		scriptedmodel.Status(http.StatusBadRequest, "Schema is too complex for compilation."),
		scriptedmodel.Text(`{"answer":"alpha"}`),
	)
	reqs, events := answerAskedFor(t, model, withAnswer("anthropic", func(map[string]any) {}, shapeSchema))
	if len(reqs) != 4 {
		t.Fatalf("%d requests", len(reqs))
	}
	if !bytes.Contains(reqs[2].Body, []byte(`"format"`)) || !bytes.Contains(reqs[2].Body, []byte(`"strict":true`)) {
		t.Errorf("the refused request carried no shape or strict tool: %s", reqs[2].Body)
	}
	if bytes.Contains(reqs[3].Body, []byte(`"format"`)) || bytes.Contains(reqs[3].Body, []byte(`"strict":true`)) {
		t.Errorf("the request sent again carries the shape or a strict tool: %s", reqs[3].Body)
	}
	w := warnings(events, proto.WarnAnswerFormat)
	if len(w) != 1 || w[0].Reason != proto.AnswerRefused || !strings.Contains(w[0].Text, "too complex") {
		t.Errorf("warnings %+v", w)
	}
}

// A refusal of a request with strict tools and no shape is sent again
// plain too, as is every request after it: the server may not take a
// strict tool.
func TestARefusedStrictToolIsSentAgainPlain(t *testing.T) {
	model := scriptedmodel.New(t,
		scriptedmodel.Status(http.StatusBadRequest, "tools.0.strict: not supported"),
		asks("c1", "fs_read", `{"path":"a"}`),
		scriptedmodel.Text("Done."),
	)
	s := oneShot(t, model, newGateway(t, "fs_read"), t.TempDir(), "run-1", withAnswer("anthropic", func(map[string]any) {}, shapeSchema))
	s.send(proto.Command{Type: proto.CmdPrompt, Text: "Answer."})
	s.until(proto.TypeTurnEnding)
	s.send(proto.Command{Type: proto.CmdAccept})
	s.until(proto.TypeTurnEnd)
	s.end()
	reqs := model.Requests()
	if len(reqs) != 3 || !bytes.Contains(reqs[0].Body, []byte(`"strict":true`)) {
		t.Fatalf("%d requests, the first strict: %v", len(reqs), len(reqs) > 0 && bytes.Contains(reqs[0].Body, []byte(`"strict":true`)))
	}
	for i, r := range reqs[1:] {
		if bytes.Contains(r.Body, []byte(`"strict":true`)) {
			t.Errorf("request %d after the refusal has a strict tool: %s", i+2, r.Body)
		}
	}
	if w := warnings(s.all, proto.WarnAnswerFormat); len(w) != 1 || w[0].Reason != proto.AnswerRefused {
		t.Errorf("warnings %+v", w)
	}
}

// A schema the API's structured output cannot take is not sent: the run
// is told when the conversation opens, and the answer is asked for as
// before. A refusal of anything else is not sent again.
func TestASchemaTheAPICannotTakeIsNotSent(t *testing.T) {
	model := scriptedmodel.New(t,
		asks("c1", "fs_read", `{"path":"a"}`),
		scriptedmodel.Text("The answer is alpha."),
		scriptedmodel.Text(`{"answer":"alpha"}`),
	)
	bounded := `{"type":"object","properties":{"answer":{"type":"string","maxLength":40}},"required":["answer"]}`
	reqs, events := answerAskedFor(t, model, withAnswer("anthropic", func(map[string]any) {}, bounded))
	for i, r := range reqs {
		if bytes.Contains(r.Body, []byte(`"format"`)) {
			t.Errorf("request %d carries the shape: %s", i+1, r.Body)
		}
	}
	w := warnings(events, proto.WarnAnswerFormat)
	if len(w) != 1 || w[0].Reason != proto.AnswerUnsupported || !strings.Contains(w[0].Text, "maxLength") {
		t.Errorf("warnings %+v", w)
	}
}
