package llm

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite the request goldens")

// answerSchema is a QuickAgent's output schema of the kind each API takes:
// nested objects that do not say whether they take more properties, an
// annotation, a list and a choice of values.
const answerSchema = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "description": "The findings.",
  "properties": {
    "summary": {"type": "string", "default": "none"},
    "findings": {"type": "array", "items": {
      "type": "object",
      "properties": {"title": {"type": "string"}, "severity": {"enum": ["low", "high"]}},
      "required": ["title", "severity"]
    }}
  },
  "required": ["summary", "findings"]
}`

// The schema is sent with each object closed to the properties it names,
// which narrows the answers it allows and widens none, and without the
// keywords that only annotate it.
func TestAnAnswerSchemaIsSentClosedAndWithoutAnnotations(t *testing.T) {
	want := `{"description":"The findings.","properties":{"findings":{"items":{"additionalProperties":false,"properties":{"severity":{"enum":["low","high"]},"title":{"type":"string"}},"required":["title","severity"],"type":"object"},"type":"array"},"summary":{"type":"string"}},"required":["summary","findings"],"type":"object","additionalProperties":false}`
	for _, d := range []Dialect{DialectAnthropic, DialectOpenAI, DialectGemini, DialectChat} {
		a, err := PrepareAnswer(d, json.RawMessage(answerSchema))
		if err != nil {
			t.Fatalf("%s: %v", d, err)
		}
		if !sameJSON(t, a.Schema, want) {
			t.Errorf("%s sends %s", d, a.Schema)
		}
	}
}

// A schema an API's structured output cannot take is not sent to it: the
// keywords and shapes each one refuses or would pass over.
func TestASchemaAnAPICannotTakeIsNotSent(t *testing.T) {
	cases := []struct {
		dialect Dialect
		name    string
		schema  string
		why     string
	}{
		{DialectAnthropic, "a bound on a number", `{"type":"object","properties":{"n":{"type":"integer","minimum":1}},"required":["n"]}`, "minimum is not taken"},
		{DialectAnthropic, "a string's length", `{"type":"object","properties":{"s":{"type":"string","maxLength":9}}}`, "maxLength is not taken"},
		{DialectAnthropic, "a least number of items above one", `{"type":"array","items":{"type":"string"},"minItems":2}`, "minItems: a least number"},
		{DialectAnthropic, "oneOf", `{"oneOf":[{"type":"string"},{"type":"integer"}]}`, "oneOf is not taken"},
		{DialectAnthropic, "a schema that refers to itself", `{"type":"object","properties":{"child":{"$ref":"#"}}}`, "refers to itself"},
		{DialectAnthropic, "a definition that refers to itself", `{"$defs":{"node":{"type":"object","properties":{"next":{"$ref":"#/$defs/node"}}}},"$ref":"#/$defs/node"}`, "refers to itself"},
		{DialectAnthropic, "a format it does not know", `{"type":"string","format":"iri"}`, `format "iri"`},
		{DialectAnthropic, "more optional properties than it takes", manyOptional(25), "25 optional properties"},
		{DialectAnthropic, "more properties of several types than it takes", manyUnions(9, 8), "17 properties of more than one type"},
		{DialectAnthropic, "a definition below the top level", `{"type":"object","properties":{"a":{"$defs":{"x":{"type":"string"}},"$ref":"#/$defs/x"}}}`, "definitions below the top level"},
		{DialectOpenAI, "an optional property", `{"type":"object","properties":{"a":{"type":"string"},"b":{"type":"string"}},"required":["a"]}`, `optional property "b"`},
		{DialectOpenAI, "a top level that is not an object", `{"type":"array","items":{"type":"string"}}`, "top level is not an object"},
		{DialectOpenAI, "allOf", `{"type":"object","allOf":[{"type":"object"}]}`, "allOf is not taken"},
		{DialectOpenAI, "an object that takes other properties", `{"type":"object","properties":{},"additionalProperties":{"type":"string"}}`, "takes properties it does not name"},
		{DialectGemini, "a string's length, which it would pass over", `{"type":"object","properties":{"s":{"type":"string","minLength":1}}}`, "minLength is not taken"},
		{DialectGemini, "a schema that refers to itself", `{"type":"object","properties":{"child":{"$ref":"#"}}}`, "refers to itself"},
		{DialectChat, "a schema that refers to itself", `{"$defs":{"n":{"type":"object","properties":{"m":{"$ref":"#/$defs/m"}}},"m":{"type":"object","properties":{"n":{"$ref":"#/$defs/n"}}}},"$ref":"#/$defs/n"}`, "refers to itself"},
		{DialectChat, "a reference to another document", `{"$ref":"https://example.com/schema.json"}`, "not a definition of the schema's own"},
		{DialectChat, "a schema of true", `true`, "not an object"},
	}
	for _, c := range cases {
		t.Run(string(c.dialect)+": "+c.name, func(t *testing.T) {
			if _, err := PrepareAnswer(c.dialect, json.RawMessage(c.schema)); err == nil || !strings.Contains(err.Error(), c.why) {
				t.Errorf("got %v, want an error saying %q", err, c.why)
			}
		})
	}
	// What one API refuses another may take.
	for _, ok := range []struct {
		dialect Dialect
		schema  string
	}{
		{DialectOpenAI, `{"type":"object","properties":{"n":{"type":"integer","minimum":1}},"required":["n"]}`},
		{DialectOpenAI, `{"type":"object","properties":{"child":{"$ref":"#"}},"required":["child"]}`},
		{DialectChat, `{"type":"object","properties":{"s":{"type":"string","maxLength":9}}}`},
		{DialectAnthropic, `{"type":"object","properties":{"a":{"type":"string"}}}`},
		{DialectAnthropic, manyUnions(8, 8)},
	} {
		if _, err := PrepareAnswer(ok.dialect, json.RawMessage(ok.schema)); err != nil {
			t.Errorf("%s refuses %s: %v", ok.dialect, ok.schema, err)
		}
	}
}

// answerClients are a client of each API with the answer's schema, as a
// run with an output schema has them.
func answerClients(t *testing.T, strict bool) map[string]interface{ body(Request) ([]byte, error) } {
	t.Helper()
	prepared := func(d Dialect) *Answer {
		a, err := PrepareAnswer(d, json.RawMessage(answerSchema))
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	return map[string]interface{ body(Request) ([]byte, error) }{
		"anthropic": &Anthropic{Model: "claude-x", Answer: prepared(DialectAnthropic), StrictTools: strict},
		"responses": &Responses{Model: "gpt-x", Answer: prepared(DialectOpenAI), StrictTools: strict},
		"gemini":    &Gemini{Model: "gemini-x", Answer: prepared(DialectGemini)},
		"chat":      &Chat{Model: "local", Answer: prepared(DialectChat)},
	}
}

// answerRequest asks for the answer in words only after a call, with the
// tools still declared.
func answerRequest() Request {
	return Request{
		System: "Be brief.",
		Messages: []Message{
			{Role: User, Parts: []Part{{Kind: Text, Text: "Read a."}}},
			{Role: Assistant, Parts: []Part{{Kind: Call, CallID: "c1", Name: "fs_read", Arguments: `{"path":"a"}`}}},
			{Role: User, Parts: []Part{{Kind: Result, CallID: "c1", Name: "fs_read", Text: "alpha"}, {Kind: Text, Text: "Write the answer.", Runtime: true}}},
		},
		Tools: []Tool{
			{Name: "fs_read", Description: "Read a file.", Schema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`)},
			{Name: "fs_list", Description: "List a folder.", Schema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"},"offset":{"type":"integer"}}}`)},
		},
		MaxTokens: 1024,
		NoCalls:   true,
		Answer:    true,
	}
}

// The request that asks for the answer carries each API's structured
// output with the schema, and tools sent strict where they qualify; the
// goldens hold the whole request.
func TestTheRequestForTheAnswerCarriesTheAPIsStructuredOutput(t *testing.T) {
	for name, c := range answerClients(t, true) {
		got, err := c.body(answerRequest())
		if err != nil {
			t.Fatal(err)
		}
		var pretty bytes.Buffer
		if err := json.Indent(&pretty, got, "", "  "); err != nil {
			t.Fatal(err)
		}
		pretty.WriteByte('\n')
		path := filepath.Join("testdata", "answer", name+".json")
		if *update {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, pretty.Bytes(), 0o600); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%v (run with -update)", err)
		}
		if !bytes.Equal(pretty.Bytes(), want) {
			t.Errorf("%s: the request differs from %s (run with -update and read the diff):\n%s", name, path, pretty.Bytes())
		}
	}
}

// formatMembers are where each API carries a structured output.
var formatMembers = map[string]string{
	"anthropic": `"format":`,
	"responses": `"text":{"format"`,
	"gemini":    `"responseJsonSchema":`,
	"chat":      `"response_format":`,
}

// Only the request that asks for the answer carries its shape; a run with
// no schema sends the same request whether or not one is asked for; and a
// request sent plain carries neither the shape nor a strict tool.
func TestOnlyTheRequestForTheAnswerCarriesItsShape(t *testing.T) {
	for name, c := range answerClients(t, true) {
		ordinary := answerRequest()
		ordinary.NoCalls, ordinary.Answer = false, false
		body, err := c.body(ordinary)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(body, []byte(formatMembers[name])) {
			t.Errorf("%s: a request that does not ask for the answer carries its shape: %s", name, body)
		}
		plain := answerRequest()
		plain.Plain = true
		if body, _ = c.body(plain); bytes.Contains(body, []byte(formatMembers[name])) || bytes.Contains(body, []byte(`"strict":true`)) {
			t.Errorf("%s: a plain request carries the shape or a strict tool: %s", name, body)
		}
	}
	none := map[string]interface{ body(Request) ([]byte, error) }{
		"anthropic": &Anthropic{Model: "claude-x"},
		"responses": &Responses{Model: "gpt-x"},
		"gemini":    &Gemini{Model: "gemini-x"},
		"chat":      &Chat{Model: "local"},
	}
	for name, c := range none {
		asked := answerRequest()
		notAsked := answerRequest()
		notAsked.Answer = false
		a, _ := c.body(asked)
		b, _ := c.body(notAsked)
		if !bytes.Equal(a, b) {
			t.Errorf("%s: a run with no schema sends\n%s\nfor the answer, not\n%s", name, a, b)
		}
		if bytes.Contains(a, []byte(`"strict":true`)) {
			t.Errorf("%s: a tool is strict without strict tools asked for: %s", name, a)
		}
	}
}

// A chat server's extra body that names its own response_format keeps it.
func TestAnExtraBodysResponseFormatIsKept(t *testing.T) {
	a, err := PrepareAnswer(DialectChat, json.RawMessage(answerSchema))
	if err != nil {
		t.Fatal(err)
	}
	c := &Chat{Model: "local", Answer: a, ExtraBody: json.RawMessage(`{"response_format":{"type":"json_object"}}`)}
	body, err := c.body(answerRequest())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(body, []byte(`"response_format":{"type":"json_object"}`)) {
		t.Errorf("the extra body's response_format was replaced: %s", body)
	}
}

// Anthropic takes at most twenty strict tools in a request, and at most
// twenty-four optional and sixteen union-typed properties across them and
// the answer's schema. Tools past a limit are sent as they are, the same
// ones on every request, whether or not it asks for the answer.
func TestStrictToolsStayWithinAnthropicsLimits(t *testing.T) {
	strictNames := func(c *Anthropic, req Request) []string {
		body, err := c.body(req)
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			Tools []struct {
				Name   string `json:"name"`
				Strict bool   `json:"strict"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, tl := range out.Tools {
			if tl.Strict {
				names = append(names, tl.Name)
			}
		}
		return names
	}
	tools := func(n int, schema string) []Tool {
		var out []Tool
		for i := range n {
			out = append(out, Tool{Name: fmt.Sprintf("t%02d", i), Schema: json.RawMessage(schema)})
		}
		return out
	}
	c := &Anthropic{Model: "claude-x", StrictTools: true}
	if got := strictNames(c, Request{Tools: tools(25, `{"type":"object","properties":{"a":{"type":"string"}},"required":["a"]}`)}); len(got) != 20 || got[19] != "t19" {
		t.Errorf("of 25 tools with no optional property, %d strict: %v", len(got), got)
	}
	// Five optional properties a tool: four tools take twenty, the fifth
	// would pass twenty-four.
	five := `{"type":"object","properties":{"a":{"type":"string"},"b":{"type":"string"},"c":{"type":"string"},"d":{"type":"string"},"e":{"type":"string"}}}`
	if got := strictNames(c, Request{Tools: tools(6, five)}); len(got) != 4 {
		t.Errorf("of six tools of five optional properties, %d strict: %v", len(got), got)
	}
	// The answer's schema counts first, on every request: five optional
	// properties of its own leave room for three tools of five.
	a, err := PrepareAnswer(DialectAnthropic, json.RawMessage(five))
	if err != nil {
		t.Fatal(err)
	}
	c.Answer = a
	ordinary := strictNames(c, Request{Tools: tools(6, five)})
	asked := strictNames(c, Request{Tools: tools(6, five), NoCalls: true, Answer: true})
	if len(ordinary) != 3 || strings.Join(ordinary, ",") != strings.Join(asked, ",") {
		t.Errorf("with the answer's five optional properties, strict %v and on the answer's request %v", ordinary, asked)
	}
	// A schema that does not qualify is sent as it is, and the next one
	// still may be strict.
	mixed := []Tool{
		{Name: "a", Schema: json.RawMessage(`{"type":"object","properties":{"h":{"type":"object","additionalProperties":{"type":"string"}}}}`)},
		{Name: "b", Schema: json.RawMessage(`{"type":"object","properties":{"p":{"type":"string"}},"required":["p"]}`)},
	}
	if got := strictNames(&Anthropic{Model: "claude-x", StrictTools: true}, Request{Tools: mixed}); strings.Join(got, ",") != "b" {
		t.Errorf("strict %v, want b alone", got)
	}
	if got := strictNames(&Anthropic{Model: "claude-x"}, Request{Tools: mixed}); len(got) != 0 {
		t.Errorf("strict %v without strict tools asked for", got)
	}
	// Five properties of several types a tool, required so none is
	// optional: three tools take fifteen, the fourth would pass sixteen.
	if got := strictNames(&Anthropic{Model: "claude-x", StrictTools: true}, Request{Tools: tools(5, manyUnions(3, 2))}); len(got) != 3 {
		t.Errorf("of five tools of five properties of several types, %d strict: %v", len(got), got)
	}
}

// manyUnions is an object schema of types properties whose type is a list
// and anyOf properties that are a choice of schemas, every one required.
func manyUnions(types, anyOf int) string {
	var props, names []string
	for i := range types {
		props = append(props, fmt.Sprintf(`"t%d":{"type":["string","null"]}`, i))
		names = append(names, fmt.Sprintf(`"t%d"`, i))
	}
	for i := range anyOf {
		props = append(props, fmt.Sprintf(`"a%d":{"anyOf":[{"type":"string"},{"type":"integer"}]}`, i))
		names = append(names, fmt.Sprintf(`"a%d"`, i))
	}
	return `{"type":"object","properties":{` + strings.Join(props, ",") + `},"required":[` + strings.Join(names, ",") + `]}`
}

// manyOptional is an object schema of n optional properties.
func manyOptional(n int) string {
	props := make([]string, 0, n)
	for i := range n {
		props = append(props, fmt.Sprintf(`"p%d":{"type":"string"}`, i))
	}
	return `{"type":"object","properties":{` + strings.Join(props, ",") + `}}`
}

func sameJSON(t *testing.T, got json.RawMessage, want string) bool {
	t.Helper()
	var a, b any
	if err := json.Unmarshal(got, &a); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &b); err != nil {
		t.Fatal(err)
	}
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}
