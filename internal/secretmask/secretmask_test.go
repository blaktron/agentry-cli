package secretmask

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func mask(s string, spellings []string) string {
	for _, v := range spellings {
		s = strings.ReplaceAll(s, v, "[redacted]")
	}
	return s
}

// Whatever escapes a value takes inside JSON, held in JSON to the third
// level, one of its spellings is what stands there.
func TestSpellingsCoverAValueInsideJSON(t *testing.T) {
	encoders := map[string]func(string) string{
		"plain": func(s string) string { return `"` + inJSON(s, false) + `"` },
		"html":  func(s string) string { return `"` + inJSON(s, true) + `"` },
		"ascii": func(s string) string { return `"` + ascii(inJSON(s, false)) + `"` },
	}
	for name, v := range map[string]string{
		"address with options": "postgres://app:pa55word@db.example/x?sslmode=require&application_name=a",
		"quote":                `pa"ss-word-123456`,
		"backslash":            `CORP\svc-Pa55word!!`,
		"trailing backslash":   `pa55word-123\`,
		"angle brackets":       "abc<def>ghijklmno",
		"line breaks":          "-----BEGIN KEY-----\nabc+/def=\r\n-----END KEY-----\n",
		"control character":    "abc\x01def\tghi",
		"outside ASCII":        "pässwörd-\U0001f511-1234",
		"plain":                "ghp_abcdefghijklmnop",
	} {
		spellings := Spellings(v)
		for outer, a := range encoders {
			for middle, b := range encoders {
				for inner, c := range encoders {
					text := "x " + v + " y"
					for depth, enc := range []func(string) string{c, b, a} {
						text = enc(text)
						if got := mask(text, spellings); got == text || !json.Valid([]byte(got)) || strings.Count(got, "[redacted]") != 1 {
							t.Fatalf("%s, %s in %s in %s, depth %d: %s left as %s", name, inner, middle, outer, depth+1, text, got)
						}
					}
				}
			}
		}
	}
	if got := Spellings("ghp_abcdefghijklmnop", ""); len(got) != 1 {
		t.Errorf("a value JSON does not escape has spellings %q", got)
	}
	if got := Spellings("abcdefgh", "xx-abcdefgh-xx"); !slices.Equal(got, []string{"xx-abcdefgh-xx", "abcdefgh"}) {
		t.Errorf("order %q, want the longest first", got)
	}
}

func stream(values ...string) (*Stream, func(string), *[]string) {
	spellings := Spellings(values...)
	s := &Stream{Values: func() []string { return spellings }, Mask: "[redacted]"}
	out := &[]string{}
	return s, func(line string) {
		b := []byte(line)
		s.Add(nil, &b, func() { *out = append(*out, mask(string(b), spellings)) })
	}, out
}

func piecesOf(s string, n int) []string {
	var out []string
	for ; len(s) > n; s = s[n:] {
		out = append(out, s[:n])
	}
	return append(out, s)
}

// A value that arrives in pieces is masked across them, however it is cut
// and wherever in the line the pieces stand; the rest of the text, and
// every line, arrives as it was sent.
func TestStreamMasksAValueInPieces(t *testing.T) {
	shapes := map[string]struct {
		line func(string) string
		text func(string) string
	}{
		"flat": {
			line: func(s string) string {
				b, _ := json.Marshal(map[string]string{"type": "text", "text": s})
				return string(b)
			},
			text: func(line string) string {
				var v struct{ Text string }
				_ = json.Unmarshal([]byte(line), &v)
				return v.Text
			},
		},
		"nested": {
			line: func(s string) string {
				b, _ := json.Marshal(s)
				return fmt.Sprintf(`{"method":"session/update","params":{"n":[1,{"a":"a"}],"update":{"content":[{"type":"text","text":%s}],"who":"root"}}}`, b)
			},
			text: func(line string) string {
				var v struct {
					Params struct {
						Update struct{ Content []struct{ Text string } }
					}
				}
				if err := json.Unmarshal([]byte(line), &v); err != nil || len(v.Params.Update.Content) != 1 {
					return "unreadable: " + line
				}
				return v.Params.Update.Content[0].Text
			},
		},
	}
	for name, shape := range shapes {
		for _, v := range []string{"ghp_abcdefghijklmnop", `pa"ss\word&1<2`, "abcabcabcabd", "tok-12-tok-"} {
			for size := 1; size <= len(v)+2; size++ {
				_, add, out := stream(v, "another-value")
				sent := piecesOf("it is "+v+", then "+v+v+" and abcabcab, "+v+v[4:]+".", size)
				for _, p := range sent {
					add(shape.line(p))
				}
				add(`{"type":"end"}`)
				if len(*out) != len(sent)+1 {
					t.Fatalf("%s, %q by %d: %d lines sent, %d arrived", name, v, size, len(sent)+1, len(*out))
				}
				got := ""
				for _, line := range (*out)[:len(sent)] {
					got += shape.text(line)
				}
				if want := "it is [redacted], then [redacted][redacted] and abcabcab, [redacted]" + v[4:] + "."; got != want {
					t.Fatalf("%s, %q by %d: %q, want %q", name, v, size, got, want)
				}
			}
		}
	}
}

// A call's arguments arrive as pieces of JSON, where the value is escaped.
func TestStreamMasksAnEscapedValueInPieces(t *testing.T) {
	const v = `pa"ss\word&1<2`
	args, _ := json.Marshal(map[string]string{"password": v})
	for size := 1; size < len(args); size++ {
		_, add, out := stream(v)
		for _, p := range piecesOf(string(args), size) {
			b, _ := json.Marshal(map[string]any{"type": "partial_tool_call", "tool_call": map[string]string{"arguments": p}})
			add(string(b))
		}
		add(`{"type":"end"}`)
		got := ""
		for _, line := range *out {
			var ev struct {
				Call struct{ Arguments string } `json:"tool_call"`
			}
			_ = json.Unmarshal([]byte(line), &ev)
			got += ev.Call.Arguments
		}
		if got != `{"password":"[redacted]"}` {
			t.Fatalf("by %d: %s", size, got)
		}
	}
}

// Only a line that could hold the start of a value waits, and only until
// the next line says it did not.
func TestStreamHoldsOnlyWhatCouldStartAValue(t *testing.T) {
	s, add, out := stream("ghp_abcdefghijklmnop")
	add(`{"type":"text","text":"hello"}`)
	if len(*out) != 1 {
		t.Fatalf("a line that starts no value waited: %q", *out)
	}
	add(`{"type":"text","text":"a long"}`)
	add(`not JSON, g`)
	if len(*out) != 2+1 {
		t.Fatalf("out %q", *out)
	}
	add(`{"type":"text","text":"a log"}`)
	if len(*out) != 3 {
		t.Fatalf("a line that ends in the start of a value did not wait: %q", *out)
	}
	add(`{"type":"tool_call","tool":"grep"}`)
	if want := []string{`{"type":"text","text":"a log"}`, `{"type":"tool_call","tool":"grep"}`}; !slices.Equal((*out)[3:], want) {
		t.Fatalf("after the next line %q, want %q", (*out)[3:], want)
	}
	add(`{"type":"text","text":"ghp_"}`)
	s.Flush()
	if got := (*out)[len(*out)-1]; got != `{"type":"text","text":"ghp_"}` {
		t.Fatalf("the last line held arrived as %q", got)
	}
}

// An entry's own text and the line behind it are masked alike.
func TestStreamMasksTheTextAndItsLine(t *testing.T) {
	const v = "ghp_abcdefghijklmnop"
	s := &Stream{Values: func() []string { return Spellings(v) }, Mask: "[redacted]"}
	var got []string
	for _, p := range []string{"key ghp_abc", "defghijklm", "nop."} {
		own, line := p, []byte(`{"text":"`+p+`"}`)
		s.Add(&own, &line, func() { got = append(got, own+" "+string(line)) })
	}
	s.Flush()
	if want := []string{`key [redacted] {"text":"key [redacted]"}`, ` {"text":""}`, `. {"text":"."}`}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}
