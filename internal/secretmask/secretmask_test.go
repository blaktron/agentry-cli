package secretmask

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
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

// stream is a Stream on a clock of its own, which stands still, with a func
// that sends it a line and the lines that have come out of it.
func stream(values ...string) (*Stream, func(string), *[]string) {
	spellings := Spellings(values...)
	at := time.Unix(0, 0)
	s := &Stream{Values: func() []string { return spellings }, Mask: "[redacted]", Limit: time.Second, now: func() time.Time { return at }}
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

func replyLine(text string) string {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "agent": "root", "id": "call_9f", "params": map[string]string{"text": text}})
	return string(b)
}

func replyText(lines []string) string {
	var b strings.Builder
	for _, l := range lines {
		var v struct{ Params struct{ Text string } }
		_ = json.Unmarshal([]byte(l), &v)
		b.WriteString(v.Params.Text)
	}
	return b.String()
}

// A value split across two pieces is masked in both, in every way JSON
// writes it and wherever the split falls.
func TestStreamMasksEverySpellingAtEverySplit(t *testing.T) {
	for _, v := range []string{`pa"ss\word&1<2`, "pässwörd-\U0001f511-1234", "line\nbreak\tvalue", "ghp_abcdefghijklmnop"} {
		for _, spelled := range Spellings(v) {
			for i := 1; i < len(spelled); i++ {
				if !utf8.ValidString(spelled[:i]) {
					continue // no harness sends half a character
				}
				_, add, out := stream(v, "0123456789abcdef")
				add(replyLine("it is " + spelled[:i]))
				add(replyLine(spelled[i:] + " indeed"))
				if got := replyText(*out); len(*out) != 2 || got != "it is [redacted] indeed" {
					t.Fatalf("%q split at %d: %d lines, %q", spelled, i, len(*out), got)
				}
			}
		}
	}
}

// An entry that ends in no start of a value passes at once, whatever else
// its line holds: for a value that starts with any character, each entry is
// out before the next one is in.
func TestStreamHoldsNothingWithoutAStartOfAValue(t *testing.T) {
	texts := []string{"Half an", " answer", " in 2.0", " and 9f", " of root", ", then", " more."}
	held := 0
	for _, first := range "0123456789abcdefghijklmnopqrstuvwxyz" {
		_, add, out := stream(string(first)+"~unlike-anything-else", "root~pa55word")
		for i, text := range texts {
			add(replyLine(text))
			ends := strings.HasSuffix(text, string(first)) || strings.HasSuffix(text, "root") || strings.HasSuffix(text, "r")
			switch {
			case len(*out) == i+1:
			case ends && len(*out) == i:
				held++
			default:
				t.Fatalf("a value that starts with %q: %d of %d entries out after %q", first, len(*out), i+1, text)
			}
		}
	}
	if held == 0 {
		t.Error("no entry was ever held: the test proves nothing")
	}
}

// An entry is held for the limit at most. Then a start long enough to be
// known goes masked and a shorter one as it is, and either way the rest of
// the value is masked when it comes after all.
func TestStreamHoldsAnEntryForTheLimitAtMost(t *testing.T) {
	const v = "ghp_abcdefghijklmnop"
	for start, want := range map[string]string{"g": "g[redacted]", "ghp": "ghp[redacted]", "ghp_": "[redacted]", "ghp_abcdefgh": "[redacted]"} {
		s, add, out := stream(v)
		at := time.Unix(0, 0)
		s.now = func() time.Time { return at }
		add(replyLine("key " + start))
		at = at.Add(s.Limit - 1)
		if s.LetGo(); len(*out) != 0 {
			t.Fatalf("%q: let go before the limit", start)
		}
		at = at.Add(1)
		if s.LetGo(); len(*out) != 1 {
			t.Fatalf("%q: still held at the limit", start)
		}
		rest := v[len(start):]
		add(replyLine(rest[:3]))
		if len(*out) != 1 {
			t.Fatalf("%q: the value went on and its next piece was not held", start)
		}
		at = at.Add(s.Limit)
		s.LetGo()
		if len(*out) != 2 {
			t.Fatalf("%q: its next piece was held past the limit", start)
		}
		add(replyLine(rest[3:] + " end"))
		if got := replyText(*out); len(*out) != 3 || got != "key "+want+" end" {
			t.Errorf("%q: %d lines, %q, want %q", start, len(*out), got, "key "+want+" end")
		}
	}
}

// Watch lets go what is held on the clock's own time, and nothing is held
// past the end of a message.
func TestStreamLetsGoByItself(t *testing.T) {
	var mu sync.Mutex
	out := make(chan string, 4)
	s := &Stream{Values: func() []string { return []string{"ghp_abcdefghijklmnop"} }, Mask: "[redacted]", Limit: 20 * time.Millisecond}
	var letGo func()
	letGo = func() {
		mu.Lock()
		defer mu.Unlock()
		s.LetGo()
		s.Watch(letGo)
	}
	send := func(text string) {
		mu.Lock()
		defer mu.Unlock()
		s.Add(&text, nil, func() { out <- text })
		s.Watch(letGo)
	}
	for range 3 {
		send("it is ghp_ab")
		select {
		case got := <-out:
			if got != "it is [redacted]" {
				t.Fatalf("let go as %q", got)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("held for good")
		}
		send(" no more")
		if got := <-out; got != " no more" {
			t.Fatalf("after it %q", got)
		}
	}
	send("g")
	mu.Lock()
	s.Flush()
	s.Watch(letGo)
	mu.Unlock()
	select {
	case got := <-out:
		if got != "g" {
			t.Fatalf("the message's end arrived as %q", got)
		}
	default:
		t.Fatal("the end of a message did not let its last entry go")
	}
}

// Without a limit an entry waits for what follows, however long that takes,
// and nothing of the value is ever out; the end of the message lets go what
// began no value.
func TestStreamWithoutALimitWaitsForWhatFollows(t *testing.T) {
	const v = "ghp_abcdefghijklmnop"
	for start := 1; start < len(v); start++ {
		s, add, out := stream(v)
		s.Limit = 0
		at := time.Unix(0, 0)
		s.now = func() time.Time { return at }
		s.Watch(func() { t.Error("there is no limit to watch") })
		add(replyLine("key " + v[:start]))
		s.Watch(func() { t.Error("there is no limit to watch") })
		at = at.Add(time.Hour)
		if len(*out) != 0 {
			t.Fatalf("%q: let go before the next entry", v[:start])
		}
		add(replyLine(v[start:] + ", not gh"))
		if got := replyText(*out); len(*out) != 1 || got != "key [redacted]" {
			t.Fatalf("%q: %d entries, %q", v[:start], len(*out), got)
		}
		s.Flush()
		if got := replyText(*out); len(*out) != 2 || got != "key [redacted], not gh" {
			t.Fatalf("%q: at the end %d entries, %q", v[:start], len(*out), got)
		}
	}
}

// An entry with no piece of a reply in it, or none at all, stands between two
// pieces of a value and keeps its place; the next piece of another reply
// ends the first one.
func TestStreamFollowsAValueAcrossWhatStandsBetween(t *testing.T) {
	const v = "ghp_abcdefghijklmnop"
	for name, between := range map[string]string{"a count": `{"type":"usage","id":"call_9g","total":12}`, "no JSON": "a warning"} {
		for _, release := range []bool{false, true} {
			s, add, out := stream(v)
			s.Limit = 0
			add(replyLine("key ghp"))
			if release {
				s.Release()
			}
			add(between)
			if want := map[bool]int{false: 0, true: 2}[release]; len(*out) != want {
				t.Fatalf("%s, released %v: %d entries out before the next piece, want %d", name, release, len(*out), want)
			}
			add(replyLine(v[3:] + "."))
			want := []string{replyLine("key [redacted]"), between, replyLine(".")}
			if release {
				want = []string{replyLine("key ghp"), between, replyLine("[redacted].")}
			}
			if !slices.Equal(*out, want) {
				t.Errorf("%s, released %v:\n%q\nwant\n%q", name, release, *out, want)
			}
		}
	}
	_, add, out := stream(v)
	add(replyLine("key ghp"))
	add(`{"type":"reasoning","delta":"so"}`)
	if want := []string{replyLine("key ghp"), `{"type":"reasoning","delta":"so"}`}; !slices.Equal(*out, want) {
		t.Errorf("another reply's piece left\n%q\nwant\n%q", *out, want)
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
