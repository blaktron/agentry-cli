// Package secretmask finds a run's secret values in what the run writes: in
// plain text, inside JSON, and in text a harness streams in pieces.
package secretmask

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// nesting is how deep a value is followed into JSON held in JSON text: a
// tool's result that is itself JSON is one string of the harness's event,
// and a file of JSON a model writes is a string of the call's arguments,
// which are a string of the event.
const nesting = 3

// Spellings are values and every way a JSON encoder writes them, longest
// first, so a value that holds another is masked whole. JSON escapes
// quotes, backslashes and control characters; some encoders also escape
// `&`, `<` and `>`, others every character outside ASCII. A value with none
// of these is its own only spelling. Empty values are left out.
func Spellings(values ...string) []string {
	var out []string
	seen := map[string]bool{"": true}
	add := func(v string) {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	for _, v := range values {
		add(v)
	}
	for from, depth := 0, 0; depth < nesting; depth++ {
		written := out[from:]
		from = len(out)
		for _, v := range written {
			plain := inJSON(v, false)
			add(plain)
			add(inJSON(v, true))
			add(ascii(plain))
		}
	}
	slices.SortStableFunc(out, func(a, b string) int { return len(b) - len(a) })
	return out
}

// inJSON is v as it stands between the quotes of a JSON string.
func inJSON(v string, escapeHTML bool) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(escapeHTML)
	if enc.Encode(v) != nil {
		return v
	}
	return strings.TrimSuffix(strings.TrimPrefix(b.String(), `"`), "\"\n")
}

// ascii is JSON text with every character outside ASCII escaped.
func ascii(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r < utf8.RuneSelf:
			b.WriteRune(r)
		case r > 0xffff:
			hi, lo := utf16.EncodeRune(r)
			fmt.Fprintf(&b, `\u%04x\u%04x`, hi, lo)
		default:
			fmt.Fprintf(&b, `\u%04x`, r)
		}
	}
	return b.String()
}
