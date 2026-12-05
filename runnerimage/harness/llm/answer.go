package llm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// Dialect is the rules one API sets for the schemas its structured output
// and its strict tools take.
type Dialect string

// The dialects.
const (
	// DialectAnthropic is the Messages API's: output_config.format and
	// strict tools.
	DialectAnthropic Dialect = "anthropic"
	// DialectOpenAI is OpenAI's Responses API's: text.format and strict
	// functions.
	DialectOpenAI Dialect = "openai"
	// DialectGemini is generateContent's: a response JSON schema.
	DialectGemini Dialect = "gemini"
	// DialectChat is a Chat Completions server's response_format, as a
	// server of the person's own constrains its output to a schema.
	DialectChat Dialect = "chat"
)

// Answer is the schema a run's answer must meet, made ready for one API's
// structured output. It is sent on a request that asks for the answer in
// words only (Request.Answer). The answer is still checked against the
// schema itself by whoever reads it: the API's promise is not taken.
type Answer struct {
	// Schema is what the API is sent.
	Schema json.RawMessage
	cost   schemaCost
}

// schemaCost is what a schema takes of the limits Anthropic sets across
// every schema of one request: its optional properties, and its properties
// of more than one type.
type schemaCost struct{ optional, unions int }

func (c schemaCost) plus(o schemaCost) schemaCost {
	return schemaCost{optional: c.optional + o.optional, unions: c.unions + o.unions}
}

// answerName names the answer's schema where an API asks for a name.
const answerName = "answer"

// Anthropic's limits on the strict schemas of one request: strict tools,
// and optional and union-typed properties across them and the answer's
// schema. A request past one is refused as too complex.
const (
	anthropicStrictTools = 20
	anthropicOptional    = 24
	anthropicUnions      = 16
)

// PrepareAnswer makes schema ready for d's structured output, or says why
// it cannot be: a keyword the API does not take, a shape it refuses, or a
// schema that refers to itself where the API takes none. A schema it can
// take is sent with each object closed to the properties it names, which
// only narrows the answers the schema allows; keywords that only annotate
// ($schema, $id, $comment, examples, default) are left out.
func PrepareAnswer(d Dialect, schema json.RawMessage) (*Answer, error) {
	r, ok := dialectRules[d]
	if !ok {
		return nil, fmt.Errorf("no structured output for %q", d)
	}
	out, cost, err := r.prepare(schema, r.answerRoot)
	if err != nil {
		return nil, err
	}
	if d == DialectAnthropic {
		switch {
		case cost.optional > anthropicOptional:
			return nil, fmt.Errorf("the schema has %d optional properties, more than the %d the API takes", cost.optional, anthropicOptional)
		case cost.unions > anthropicUnions:
			return nil, fmt.Errorf("the schema has %d properties of more than one type, more than the %d the API takes", cost.unions, anthropicUnions)
		}
	}
	return &Answer{Schema: out, cost: cost}, nil
}

// strictSchema is a tool's argument schema as d's strict tools take it,
// with what it costs; ok is false when it does not qualify.
func strictSchema(d Dialect, schema json.RawMessage) (json.RawMessage, schemaCost, bool) {
	r, found := dialectRules[d]
	if !found || !r.strict {
		return nil, schemaCost{}, false
	}
	out, cost, err := r.prepare(schema, true)
	if err != nil {
		return nil, schemaCost{}, false
	}
	return out, cost, true
}

// StrictQualifies reports whether a tool's argument schema is sent strict
// on d's API, before any limit on how many are; why says what keeps it
// back when it is not.
func StrictQualifies(d Dialect, schema json.RawMessage) (ok bool, why string) {
	r, found := dialectRules[d]
	if !found || !r.strict {
		return false, "the API has no strict tools"
	}
	if _, _, err := r.prepare(schema, true); err != nil {
		return false, err.Error()
	}
	return true, ""
}

// rules are one dialect's.
type rules struct {
	// keywords are the constraints taken beside the structural ones.
	keywords []string
	// formats are the string formats taken; nil takes any.
	formats []string
	// allOf is taken.
	allOf bool
	// allRequired: every property an object names must be required.
	allRequired bool
	// recursion: a schema may refer to itself.
	recursion bool
	// answerRoot: the answer's schema must be an object.
	answerRoot bool
	// strict: the API has strict tools.
	strict bool
	// minItems is the largest minItems taken, -1 for any.
	minItems int64
}

var dialectRules = map[Dialect]rules{
	DialectAnthropic: {
		keywords: []string{"minItems"},
		formats:  []string{"date-time", "time", "date", "duration", "email", "hostname", "uri", "ipv4", "ipv6", "uuid"},
		allOf:    true, strict: true, minItems: 1,
	},
	DialectOpenAI: {
		keywords:    []string{"pattern", "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf", "minItems", "maxItems"},
		formats:     []string{"date-time", "time", "date", "duration", "email", "hostname", "ipv4", "ipv6", "uuid"},
		allRequired: true, recursion: true, answerRoot: true, strict: true, minItems: -1,
	},
	DialectGemini: {
		keywords: []string{"minimum", "maximum", "minItems", "maxItems"},
		formats:  []string{"date-time", "date", "time"},
		minItems: -1,
	},
	DialectChat: {
		keywords: []string{"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "minItems", "maxItems", "minLength", "maxLength", "pattern"},
		allOf:    true, minItems: -1,
	},
}

// annotations only describe a schema; they are left out of what is sent.
var annotations = []string{"$schema", "$id", "$comment", "examples", "default", "readOnly", "writeOnly", "deprecated"}

// prepare checks schema against the rules and returns it as it is sent.
func (r rules) prepare(schema json.RawMessage, rootObject bool) (json.RawMessage, schemaCost, error) {
	dec := json.NewDecoder(bytes.NewReader(schema))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		return nil, schemaCost{}, fmt.Errorf("the schema is not JSON: %w", err)
	}
	m, ok := root.(map[string]any)
	if !ok {
		return nil, schemaCost{}, fmt.Errorf("the schema is not an object")
	}
	if rootObject && !objectSchema(m) {
		return nil, schemaCost{}, fmt.Errorf("the schema's top level is not an object")
	}
	w := walker{rules: r, refs: map[string][]string{}}
	if err := w.node(m, "", ""); err != nil {
		return nil, schemaCost{}, err
	}
	if !r.recursion {
		if path := w.cycle(); path != "" {
			return nil, schemaCost{}, fmt.Errorf("the schema refers to itself (%s)", path)
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return nil, schemaCost{}, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), w.cost, nil
}

// walker goes through a schema once, checking and closing it, counting its
// cost and the references each definition makes.
type walker struct {
	rules rules
	cost  schemaCost
	// refs are, for each definition ("" for the top level), the
	// definitions it refers to.
	refs map[string][]string
}

func objectSchema(m map[string]any) bool {
	switch t := m["type"].(type) {
	case string:
		return t == "object"
	case []any:
		return slices.Contains(t, any("object"))
	}
	_, props := m["properties"]
	return props
}

// node checks one schema; at is where it is, def the definition it is in.
func (w *walker) node(m map[string]any, at, def string) error {
	where := func(k string) string {
		if at == "" {
			return k
		}
		return at + "." + k
	}
	for _, k := range annotations {
		delete(m, k)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := m[k]
		switch k {
		case "title", "description":
		case "type":
			if list, ok := v.([]any); ok && len(list) > 1 {
				w.cost.unions++
			}
		case "enum", "const":
		case "format":
			if f, _ := v.(string); w.rules.formats != nil && !slices.Contains(w.rules.formats, f) {
				return fmt.Errorf("%s: the format %q is not taken", where(k), f)
			}
		case "properties":
			props, ok := v.(map[string]any)
			if !ok {
				return fmt.Errorf("%s is not an object", where(k))
			}
			names := make([]string, 0, len(props))
			for name := range props {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				p, ok := props[name].(map[string]any)
				if !ok {
					return fmt.Errorf("%s.%s is not a schema object", where(k), name)
				}
				if err := w.node(p, where(k)+"."+name, def); err != nil {
					return err
				}
			}
		case "required":
		case "additionalProperties":
			if b, ok := v.(bool); !ok || b {
				return fmt.Errorf("%s: an object that takes properties it does not name", where(k))
			}
		case "items":
			p, ok := v.(map[string]any)
			if !ok {
				return fmt.Errorf("%s is not a schema object", where(k))
			}
			if err := w.node(p, where(k), def); err != nil {
				return err
			}
		case "anyOf", "allOf":
			if k == "allOf" && !w.rules.allOf {
				return fmt.Errorf("%s is not taken", where(k))
			}
			list, ok := v.([]any)
			if !ok {
				return fmt.Errorf("%s is not a list", where(k))
			}
			if k == "anyOf" {
				w.cost.unions++
			}
			for i, s := range list {
				p, ok := s.(map[string]any)
				if !ok {
					return fmt.Errorf("%s[%d] is not a schema object", where(k), i)
				}
				if err := w.node(p, fmt.Sprintf("%s[%d]", where(k), i), def); err != nil {
					return err
				}
			}
		case "$defs", "definitions":
			if at != "" {
				return fmt.Errorf("%s: definitions below the top level are not taken", where(k))
			}
			defs, ok := v.(map[string]any)
			if !ok {
				return fmt.Errorf("%s is not an object", where(k))
			}
			names := make([]string, 0, len(defs))
			for name := range defs {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				p, ok := defs[name].(map[string]any)
				if !ok {
					return fmt.Errorf("%s.%s is not a schema object", where(k), name)
				}
				if err := w.node(p, where(k)+"."+name, "#/"+k+"/"+name); err != nil {
					return err
				}
			}
		case "$ref":
			ref, _ := v.(string)
			if ref != "#" && !strings.HasPrefix(ref, "#/$defs/") && !strings.HasPrefix(ref, "#/definitions/") {
				return fmt.Errorf("%s: %q is not a definition of the schema's own", where(k), ref)
			}
			if ref == "#" {
				ref = ""
			}
			w.refs[def] = append(w.refs[def], ref)
		case "minItems":
			if !slices.Contains(w.rules.keywords, k) {
				return fmt.Errorf("%s is not taken", where(k))
			}
			num, _ := v.(json.Number)
			if n, err := num.Int64(); w.rules.minItems >= 0 && (err != nil || n > w.rules.minItems) {
				return fmt.Errorf("%s: a least number of items above %d is not taken", where(k), w.rules.minItems)
			}
		default:
			if !slices.Contains(w.rules.keywords, k) {
				return fmt.Errorf("%s is not taken", where(k))
			}
		}
	}
	if objectSchema(m) {
		if _, set := m["additionalProperties"]; !set {
			m["additionalProperties"] = false
		}
		props, _ := m["properties"].(map[string]any)
		required := map[string]bool{}
		if list, ok := m["required"].([]any); ok {
			for _, n := range list {
				if s, ok := n.(string); ok {
					required[s] = true
				}
			}
		}
		var optional []string
		for name := range props {
			if !required[name] {
				optional = append(optional, name)
			}
		}
		sort.Strings(optional)
		if len(optional) > 0 && w.rules.allRequired {
			return fmt.Errorf("%s: the optional property %q; every property must be required", where("properties"), optional[0])
		}
		w.cost.optional += len(optional)
	}
	return nil
}

// cycle is a path of references that comes back to where it started, or
// "" when there is none.
func (w *walker) cycle() string {
	state := map[string]int{} // 1 on the path, 2 done
	var path []string
	var visit func(d string) bool
	visit = func(d string) bool {
		switch state[d] {
		case 1:
			path = append(path, d)
			return true
		case 2:
			return false
		}
		state[d] = 1
		path = append(path, d)
		for _, next := range w.refs[d] {
			if visit(next) {
				return true
			}
		}
		path = path[:len(path)-1]
		state[d] = 2
		return false
	}
	starts := make([]string, 0, len(w.refs))
	for d := range w.refs {
		starts = append(starts, d)
	}
	sort.Strings(starts)
	for _, d := range starts {
		if visit(d) {
			for i, p := range path {
				if p == "" {
					path[i] = "#"
				}
			}
			return strings.Join(path, " → ")
		}
	}
	return ""
}
