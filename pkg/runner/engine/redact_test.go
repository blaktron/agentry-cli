package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blaktron/agentry-cli/internal/secretmask"
	"github.com/blaktron/agentry-cli/pkg/runner/adapter"
	"github.com/blaktron/agentry-cli/pkg/runner/compile"
	"github.com/blaktron/agentry-cli/pkg/runner/dockerx"
	"github.com/blaktron/agentry-cli/pkg/runner/session"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
	"github.com/blaktron/agentry-cli/runnerimage/toolsrv"
)

// TestRedactorErrKeepsClassAndIdentity: an error that carries a value is
// re-issued masked under the same exit class; one that carries none is
// returned as is, so errors.Is still sees it.
func TestRedactorErrKeepsClassAndIdentity(t *testing.T) {
	// B is seven characters and stays (a switch, not a credential); C is
	// eight and is masked: the boundary of redactMinLen.
	r := newRedactor("tok-0123456789", map[string]string{"A": "sekret-value-1234", "B": "seven77", "C": "eight888"}, []string{"sk-host-key-9876"})
	base := errors.New("gateway said: token=tok-0123456789 A=sekret-value-1234 B=seven77 C=eight888 K=sk-host-key-9876")
	got := r.Err(Classify(ExitGateway, base))
	var ce *ClassifiedError
	if !errors.As(got, &ce) || ce.Code != ExitGateway {
		t.Fatalf("class lost: %v", got)
	}
	if want := "gateway said: token=[redacted] A=[redacted] B=seven77 C=[redacted] K=[redacted]"; got.Error() != want {
		t.Errorf("Err = %q, want %q", got.Error(), want)
	}
	clean := Classify(ExitHarness, errors.New("nothing here"))
	if r.Err(clean) != clean {
		t.Error("an error with nothing to mask must be returned as is")
	}
	if r.Err(nil) != nil || (*redactor)(nil).Err(clean) != clean {
		t.Error("nil redactor or nil error must pass through")
	}
}

// TestRedactorFile: a receipt file with a value is rewritten masked; one
// without is left byte-identical (its mtime included: no write).
func TestRedactorFile(t *testing.T) {
	r := newRedactor("tok-0123456789", map[string]string{"A": "sekret-value-1234"}, nil)
	dir := t.TempDir()
	leaky := filepath.Join(dir, "agent-stderr.log")
	if err := os.WriteFile(leaky, []byte("boot\nAuthorization: Bearer sekret-value-1234\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.File(leaky)
	if b, _ := os.ReadFile(leaky); string(b) != "boot\nAuthorization: Bearer [redacted]\n" {
		t.Errorf("leaky file = %q", b)
	}
	clean := filepath.Join(dir, "clean.log")
	if err := os.WriteFile(clean, []byte("boot\nall fine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(clean)
	r.File(clean)
	after, _ := os.Stat(clean)
	if b, _ := os.ReadFile(clean); string(b) != "boot\nall fine\n" || !after.ModTime().Equal(before.ModTime()) {
		t.Errorf("clean file was rewritten: %q", b)
	}
	r.File(filepath.Join(dir, "absent.log")) // no receipt, no panic
}

// TestShortSecretsAreDisclosedInTheReceipt: a declared secret too short for
// the redactor to mask is named in the receipt's enforced capabilities, so
// the receipt never implies a mask it did not apply.
func TestShortSecretsAreDisclosedInTheReceipt(t *testing.T) {
	p, f := fixture(t)
	happyFake(f)
	p.SecretOverrides = map[string]string{"ENGINE_TEST_TOKEN": "x9q"}
	env, err := Run(context.Background(), f, p)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := env.CapabilitiesEnforced["redaction"]
	if !strings.Contains(got, "ENGINE_TEST_TOKEN") || strings.Contains(got, "x9q") {
		t.Errorf("redaction = %q, want the secret's name and never its value", got)
	}

	p2, f2 := fixture(t)
	happyFake(f2)
	p2.SecretOverrides = map[string]string{"ENGINE_TEST_TOKEN": "long-enough-value"}
	env2, err := Run(context.Background(), f2, p2)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got, ok := env2.CapabilitiesEnforced["redaction"]; ok {
		t.Errorf("redaction = %q with every secret long enough, want no entry", got)
	}
}

// TestRedactionNoteReadsServerScopedSecrets: a declared server's short
// secret is named by its declared name; a name the agent and a server both
// declare appears once; a long value and an existing entry are left alone.
func TestRedactionNoteReadsServerScopedSecrets(t *testing.T) {
	var p Params
	p.Plan = &spec.Plan{
		Secrets:    []string{"SHARED", "LONG_ONE", "ZZ_LAST", "AA_FIRST", "SEVEN_CHARS", "EIGHT_CHARS", "NOT_GIVEN"},
		MCPServers: []spec.MCPServerSpec{{Name: "mcp-x", Secrets: []string{"SHARED", "SRV_PIN"}}},
	}
	secrets := map[string]string{
		compile.SecretKey("SHARED"):                 "abc",
		compile.SecretKey("LONG_ONE"):               "long-enough-value",
		compile.SecretKey("ZZ_LAST"):                "z",
		compile.SecretKey("AA_FIRST"):               "a1",
		compile.SecretKey("SEVEN_CHARS"):            "1234567",
		compile.SecretKey("EIGHT_CHARS"):            "12345678",
		compile.SecretKey("NOT_GIVEN"):              "", // an optional secret the run went without
		compile.ServerSecretKey("mcp-x", "SHARED"):  "abc",
		compile.ServerSecretKey("mcp-x", "SRV_PIN"): "1234",
	}
	in := map[string]string{"network": "internal"}
	out := withRedactionNote(in, p, secrets)
	want := "secret values shorter than 8 characters are not masked in receipts: AA_FIRST, SEVEN_CHARS, SHARED, SRV_PIN, ZZ_LAST"
	if out["redaction"] != want || out["network"] != "internal" {
		t.Errorf("note = %v, want redaction %q beside the existing entries", out, want)
	}
	if _, touched := in["redaction"]; touched {
		t.Error("the input map was changed")
	}
}

// TestRedactorMasksTheGatewaysPartialMask: a held value's first four
// characters followed by "****", the gateway's own listing of it, is masked
// whole; a short value is held in neither form, and a bare "****" or another
// value's prefix is left alone.
func TestRedactorMasksTheGatewaysPartialMask(t *testing.T) {
	r := newRedactor("tok-0123456789", map[string]string{"A": "sekret-value-1234", "B": "seven77"}, nil)
	in := "    - A: sekr****\n    - T: tok-****\n    - B: seve****\n    - C: ****\n    - D: xyzw****\nfull sekret-value-1234\n"
	want := "    - A: [redacted]\n    - T: [redacted]\n    - B: seve****\n    - C: ****\n    - D: xyzw****\nfull [redacted]\n"
	if got := r.String(in); got != want {
		t.Errorf("String = %q, want %q", got, want)
	}
	// A value that holds another is masked whole, not around the shorter one.
	nested := newRedactor("tok-0123456789", map[string]string{"SHORT": "abcd1234", "LONG": "abcd1234-extended-tail"}, nil)
	if got, want := nested.String("x abcd1234-extended-tail y abcd1234 z"), "x [redacted] y [redacted] z"; got != want {
		t.Errorf("nested values: String = %q, want %q", got, want)
	}
}

// TestGatewaySecretListingKeepsNoCharacterOfTheValue: the gateway
// (docker/mcp-gateway v0.44.3, verbose by default) lists each secret it
// injects at a server's start as " - NAME: " + the value's first four
// characters + "****" (pkg/gateway/clientpool.go maskSecret). That prefix is
// no whole value, so it must be masked as one: gateway.log keeps the line and
// the name, and no character of the value — for a declared server's secret
// and for the web tools' keys alike.
func TestGatewaySecretListingKeepsNoCharacterOfTheValue(t *testing.T) {
	const serverSecret = "server-sekret-5678"
	listing := func(pairs ...string) string {
		var b strings.Builder
		b.WriteString("- Starting the servers\n")
		for i := 0; i < len(pairs); i += 2 {
			b.WriteString("    - " + pairs[i] + ": " + pairs[i+1][:4] + "****\n")
		}
		return b.String()
	}
	masked := func(names ...string) string {
		var b strings.Builder
		b.WriteString("- Starting the servers\n")
		for _, n := range names {
			b.WriteString("    - " + n + ": [redacted]\n")
		}
		return b.String()
	}
	check := func(t *testing.T, dir, want string, values ...string) {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, "gateway.log"))
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != want {
			t.Errorf("gateway.log = %q, want %q", b, want)
		}
		for _, v := range values {
			if strings.Contains(string(b), v[:4]+"****") {
				t.Errorf("gateway.log keeps %q, the first characters of a secret", v[:4])
			}
		}
	}
	t.Run("declared secrets", func(t *testing.T) {
		p, f := serverFixture(t)
		happyFake(f)
		p.Plan.MCPServers[0].Secrets = []string{"SERVER_TEST_TOKEN"}
		t.Setenv("SERVER_TEST_TOKEN", serverSecret)
		f.LogsByName = map[string]string{"agentry-cafe0000-gateway": listing(
			"ENGINE_TEST_TOKEN", "sekret-value-1234", "SERVER_TEST_TOKEN", serverSecret)}
		env, err := Run(context.Background(), f, p)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		check(t, env.Receipts.Dir, masked("ENGINE_TEST_TOKEN", "SERVER_TEST_TOKEN"), "sekret-value-1234", serverSecret)
	})
	t.Run("the web tools' keys", func(t *testing.T) {
		p, f := webFixture(t)
		p.Web.JobToken = testJobToken
		happyFake(f)
		f.LogsByName = map[string]string{"agentry-d4af0000-gateway": listing(
			toolsrv.EnvWebJevKey, testJevKey, toolsrv.EnvWebJobToken, testJobToken, toolsrv.EnvWebSearchKey, testSearchKey)}
		env, err := Run(context.Background(), f, p)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		check(t, env.Receipts.Dir, masked(toolsrv.EnvWebJevKey, toolsrv.EnvWebJobToken, toolsrv.EnvWebSearchKey), testJevKey, testJobToken, testSearchKey)
	})
}

// A remote server's bearer is one of the values the run's redactor masks,
// though it is never in the gateway's secrets file.
func TestRedactorMasksARemoteServersBearer(t *testing.T) {
	p, _ := fixture(t)
	p, name := withRemoteServer(p)
	t.Setenv("REMOTE_TOKEN", remoteBearer)
	values, err := secretValues(p)
	if err != nil {
		t.Fatal(err)
	}
	if values[compile.ServerSecretKey(name, "REMOTE_TOKEN")] != remoteBearer {
		t.Fatal("the bearer is not among the run's resolved values")
	}
	r := newRedactor("tok-0123456789", values, nil)
	if got := r.String("Authorization: Bearer " + remoteBearer + " and " + gatewayMask(remoteBearer)); got != "Authorization: Bearer [redacted] and [redacted]" {
		t.Fatalf("String = %q", got)
	}
}

// A receipt line is JSON, so a value stands in it with JSON's escapes; it
// is masked there as it is in plain text, and the line stays JSON.
func TestRedactorMasksAValueInsideJSON(t *testing.T) {
	for _, v := range []string{"postgres://app:pa55word@db.example/x?sslmode=require&application_name=a", `pa"ss-word-123456`, `CORP\svc-Pa55word!!`, "abc<def>ghijklmno", "pässwörd-12345", "ghp_abcdefghijklmnop"} {
		r := newRedactor("tok-0123456789", nil, nil)
		r.add(v)
		config, _ := json.Marshal(map[string]string{"password": v})
		line, _ := json.Marshal(map[string]string{"text": "it is " + v + " in " + string(config)})
		var got struct{ Text string }
		if err := json.Unmarshal([]byte(r.String(string(line))), &got); err != nil {
			t.Fatalf("%s: %v", v, err)
		}
		if want := `it is [redacted] in {"password":"[redacted]"}`; got.Text != want {
			t.Errorf("%s: %q, want %q", v, got.Text, want)
		}
	}
}

// A value the harness streams over several lines is not in the text they
// join into; the lines keep their number and their order.
func TestARunsEventsMaskAValueStreamedInPieces(t *testing.T) {
	holdPieces(t, time.Minute)
	p, f, secret := toolRunFake(t)
	lines := []string{`{"type":"agent_choice","content":"the token "}`}
	for _, c := range strings.Split(secret, "") {
		lines = append(lines, `{"type":"agent_choice","content":"`+c+`"}`)
	}
	lines = append(lines, `{"type":"agent_choice","content":" is se"}`, `{"type":"stream_stopped","usage":{"input_tokens":100,"output_tokens":40,"cost":0.05}}`)
	f.Foreground["-agent"].Stdout = strings.Join(lines, "\n") + "\n"
	var tee bytes.Buffer
	p.Events = &tee
	env, err := Run(context.Background(), f, p)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	kept, err := os.ReadFile(filepath.Join(env.Receipts.Dir, "events.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	if tee.String() != string(kept) {
		t.Errorf("the tee has\n%s\nthe receipt\n%s", tee.String(), kept)
	}
	joined, n := "", 0
	for _, l := range strings.Split(strings.TrimSpace(string(kept)), "\n") {
		var ev struct{ Content string }
		if err := json.Unmarshal([]byte(l), &ev); err != nil {
			t.Fatal(err)
		}
		joined += ev.Content
		n++
	}
	if want := "the token [redacted] is se"; joined != want || n != len(lines) {
		t.Errorf("%d lines that join into %q, want %d and %q", n, joined, len(lines), want)
	}
}

// A session's chunks are masked across events, in their text and in the
// harness's line behind it; an event of another kind lets the chunks that
// wait go ahead of it, and is itself never held.
func TestASessionsChunksMaskAValueInPieces(t *testing.T) {
	holdPieces(t, time.Minute)
	const secret = "sekret-value-1234"
	s := bareSession("", secret)
	chunk := func(text string) {
		s.emit(session.Event{Kind: session.KindAssistantText, Text: text, Raw: json.RawMessage(`{"type":"text","text":"` + text + `"}`)})
	}
	chunk("it is sekret")
	if len(s.events) != 0 {
		t.Fatal("a chunk that could begin the value did not wait")
	}
	chunk("-value")
	chunk("-1234, yes")
	chunk(" and se")
	s.emit(session.Event{Kind: session.KindQuestion, Text: "go on, sekret?"})
	s.emit(session.Event{Kind: session.KindOverseer, Text: "Checked", Detail: "it said " + secret})
	chunk("last se")
	s.ended = true
	s.emit(session.Event{Kind: session.KindSessionEnd})
	close(s.events)
	var got []string
	for ev := range s.events {
		got = append(got, string(ev.Kind)+"|"+ev.Text+ev.Detail+"|"+string(ev.Raw))
	}
	want := []string{
		`assistant_text|it is [redacted]|{"type":"text","text":"it is [redacted]"}`,
		`assistant_text||{"type":"text","text":""}`,
		`assistant_text|, yes|{"type":"text","text":", yes"}`,
		`assistant_text| and se|{"type":"text","text":" and se"}`,
		`question|go on, sekret?|`,
		`overseer|Checkedit said [redacted]|`,
		`assistant_text|last se|{"type":"text","text":"last se"}`,
		`session_end||`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("events\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if len(s.log) != 1 || s.log[0].Kind != session.KindSessionEnd {
		t.Errorf("the log holds %+v, want the one event the transcript shows", s.log)
	}
}

// holdPieces sets how long an event can wait for the next one.
func holdPieces(t *testing.T, d time.Duration) {
	t.Helper()
	before := pieceHold
	pieceHold = d
	t.Cleanup(func() { pieceHold = before })
}

// bareSession is a session with nothing behind it but its masking.
func bareSession(token, secret string) *liveSession {
	return &liveSession{events: make(chan session.Event, 64), done: make(chan struct{}), redact: newRedactor(token, map[string]string{"K": secret}, nil), p: Params{Plan: &spec.Plan{}}}
}

// acpChunk is a chunk of a reply with the line docker-agent sends it in.
func acpChunk(text string) session.Event {
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": "s1",
		"update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": text}}}})
	return session.Event{Kind: session.KindAssistantText, Text: text, Raw: raw}
}

// Every chunk that does not itself end in the start of a value has left when
// its emit returns, whatever run token was drawn: what the harness's line
// holds beside the text never makes one wait.
func TestChunksLeaveAtOnceWhateverTheRunsToken(t *testing.T) {
	holdPieces(t, time.Minute)
	for _, first := range "0123456789abcdef" {
		s := bareSession(string(first)+strings.Repeat("~", 31), "sekret-value-1234")
		for i, text := range []string{"Half an answer", ", in two", " parts, by", " session/update.", " It is 2.0!"} {
			s.emit(acpChunk(text))
			if len(s.events) != i+1 {
				t.Fatalf("a token that starts with %q: %d of %d chunks had left after %q", first, len(s.events), i+1, text)
			}
		}
	}
}

// A value split across two chunks is in neither, in every way JSON writes
// it and wherever the split falls.
func TestASplitValueIsMaskedInEverySpelling(t *testing.T) {
	holdPieces(t, time.Minute)
	const secret = `pa"ss\word&1<2`
	for _, spelled := range secretmask.Spellings(secret) {
		for i := 1; i < len(spelled); i++ {
			s := bareSession("0123456789abcdef", secret)
			s.emit(acpChunk("it is " + spelled[:i]))
			s.emit(acpChunk(spelled[i:] + " indeed"))
			s.emit(session.Event{Kind: session.KindAssistantTurn, Text: "done"})
			if len(s.events) != 3 {
				t.Fatalf("%q split at %d: %d events arrived, want 3", spelled, i, len(s.events))
			}
			text, line := "", ""
			for range 2 {
				ev := <-s.events
				text += ev.Text
				var raw struct {
					Params struct {
						Update struct{ Content struct{ Text string } }
					}
				}
				if err := json.Unmarshal(ev.Raw, &raw); err != nil {
					t.Fatal(err)
				}
				line += raw.Params.Update.Content.Text
			}
			if want := "it is [redacted] indeed"; text != want || line != want {
				t.Fatalf("%q split at %d: %q, and %q in the lines, want %q", spelled, i, text, line, want)
			}
		}
	}
}

// A chunk that waits for an event that does not come leaves by itself, its
// start of a value masked, and the end of the turn lets one go at once.
func TestAChunkNeverWaitsForGood(t *testing.T) {
	holdPieces(t, 10*time.Millisecond)
	s := bareSession("", "sekret-value-1234")
	next := func() session.Event {
		t.Helper()
		select {
		case ev := <-s.events:
			return ev
		case <-time.After(30 * time.Second):
			t.Fatal("a chunk waited for good")
			return session.Event{}
		}
	}
	s.emit(acpChunk("the key is sekret"))
	if ev := next(); ev.Text != "the key is [redacted]" {
		t.Errorf("let go as %q", ev.Text)
	}
	s.emit(acpChunk("-value-1234, yes"))
	if ev := next(); ev.Text != ", yes" {
		t.Errorf("the rest arrived as %q", ev.Text)
	}
	holdPieces(t, time.Minute)
	s = bareSession("", "sekret-value-1234")
	s.emit(acpChunk("almost s"))
	s.emit(session.Event{Kind: session.KindAssistantTurn, Text: "almost s"})
	if len(s.events) != 2 || next().Text != "almost s" {
		t.Error("the end of the turn did not let its last chunk go")
	}
}

// A harness that pauses inside a value for longer than a person is kept
// waiting leaves no piece of it in any file of the run. What came before the
// piece is written during the pause, and so is a line that ends like the
// start of a value once its message is over.
func TestAPauseInsideAValueLeavesNoPieceInARunsFiles(t *testing.T) {
	holdPieces(t, time.Millisecond)
	p, f, _ := toolRunFake(t)
	live := filepath.Join(t.TempDir(), "live.ndjson")
	tee, err := os.Create(live)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tee.Close() }()
	p.Events = tee
	receipts := filepath.Join(p.OutDir, "receipts", "events.ndjson")
	paused := func(want string) {
		t.Helper()
		for _, file := range []string{receipts, live} {
			waitForFile(t, file, want)
		}
		// Long past the hold, nothing has joined it.
		time.Sleep(50 * pieceHold)
		for _, file := range []string{receipts, live} {
			if got := fileText(file); got != want {
				t.Errorf("during the pause %s holds\n%s\nwant\n%s", filepath.Base(file), got, want)
			}
		}
	}
	chunk := func(text string) string { return `{"type":"agent_choice","content":"` + text + `"}` + "\n" }
	const usage = `{"type":"token_usage","usage":{"input_tokens":10,"output_tokens":4}}` + "\n"
	f.Foreground["-agent"] = &dockerx.FakeForeground{Handler: func(_ context.Context, _ dockerx.RunSpec, _ io.Reader, stdout, _ io.Writer) (int, error) {
		say := func(line string) { _, _ = io.WriteString(stdout, line) }
		say(chunk("almost se") + usage)
		paused(chunk("almost se") + usage)
		say(chunk("The key is ") + chunk("sek"))
		paused(chunk("almost se") + usage + chunk("The key is "))
		say(`{"type":"note","name":"a line between"}` + "\n" + chunk("ret-value") + chunk("-1234."))
		return 0, nil
	}}
	env, err := Run(context.Background(), f, p)
	if err != nil {
		t.Fatal(err)
	}
	want := chunk("almost se") + usage + chunk("The key is ") + chunk("[redacted]") + `{"type":"note","name":"a line between"}` + "\n" + chunk("") + chunk(".")
	for _, file := range []string{receipts, live} {
		if got := fileText(file); got != want {
			t.Errorf("%s holds\n%s\nwant\n%s", filepath.Base(file), got, want)
		}
	}
	if string(env.Result) != `"The key is [redacted]."` {
		t.Errorf("result %s", env.Result)
	}
	noPieceIn(t, p.OutDir, "sek", "ret-value")
}

// The same pause in a session shows the person the reply so far, and leaves
// no piece in any of the session's files. An event that is no part of the
// reply reaches the person at once and does not make the value two.
func TestAPauseInsideAValueLeavesNoPieceInASessionsFiles(t *testing.T) {
	holdPieces(t, time.Millisecond)
	s, h, p, _ := startFixture(t)
	get, done := collect(s)
	receipts := filepath.Join(p.OutDir, "receipts", "events.ndjson")
	shown := func(want string) {
		t.Helper()
		var got strings.Builder
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			got.Reset()
			for _, ev := range get() {
				switch ev.Kind {
				case session.KindAssistantText:
					got.WriteString(ev.Text)
				case session.KindInputAdded:
					got.WriteString("<" + ev.Path + ">")
				}
			}
			if got.String() == want {
				return
			}
		}
		t.Errorf("the person was shown %q, want %q", got.String(), want)
	}
	input := filepath.Join(t.TempDir(), "notes.txt")
	if err := os.WriteFile(input, []byte("some notes"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.inPieces = func(send func(string)) {
		send("The key is ")
		send("sek")
		shown("The key is sek")
		waitForFile(t, receipts, `"text":"The key is "`)
		if err := s.AddInput(context.Background(), input); err != nil {
			t.Error(err)
		}
		shown("The key is sek</inputs/notes.txt>")
		send("ret-value")
		send("-1234.")
	}
	if err := s.Send(context.Background(), "what is the key?"); err != nil {
		t.Fatal(err)
	}
	env, err := s.End(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	<-done
	shown("The key is sek</inputs/notes.txt>[redacted].")
	var kept []string
	for _, l := range strings.Split(strings.TrimSpace(fileText(receipts)), "\n") {
		var ev session.Event
		if err := json.Unmarshal([]byte(l), &ev); err != nil {
			t.Fatal(err)
		}
		switch ev.Kind {
		case session.KindAssistantText, session.KindInputAdded, session.KindAssistantTurn:
			kept = append(kept, string(ev.Kind)+"|"+ev.Text+ev.Path)
		}
	}
	if want := []string{"assistant_text|The key is ", "assistant_text|[redacted]", "input_added|notes.txt/inputs/notes.txt", "assistant_text|", "assistant_text|.",
		"assistant_turn|The key is [redacted]."}; !slices.Equal(kept, want) {
		t.Errorf("the receipt holds\n%s\nwant\n%s", strings.Join(kept, "\n"), strings.Join(want, "\n"))
	}
	if env.Status != "ok" {
		t.Errorf("status %q", env.Status)
	}
	noPieceIn(t, p.OutDir, "sek", "ret-value")
}

// A tool's result is whole: one that ends like the start of a value waits
// for nothing, in the receipt or on its way to the person.
func TestAToolsResultNeverWaits(t *testing.T) {
	holdPieces(t, time.Minute)
	s := bareSession("", "sekret-value-1234")
	path := filepath.Join(t.TempDir(), "events.ndjson")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	s.eventsFile = file
	s.handle(adapter.Event{Kind: adapter.EventToolResult, Raw: json.RawMessage(`{"type":"tool_result","text":"a list of files"}`)})
	if len(s.events) != 1 || !strings.Contains(fileText(path), "a list of files") {
		t.Errorf("%d events shown, and the receipt holds %q", len(s.events), fileText(path))
	}
}

func fileText(path string) string {
	b, _ := os.ReadFile(path)
	return string(b)
}

// waitForFile waits until a file holds want.
func waitForFile(t *testing.T, path, want string) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if strings.Contains(fileText(path), want) {
			return
		}
	}
	t.Errorf("%s holds\n%s\nwhich lacks\n%s", filepath.Base(path), fileText(path), want)
}

// noPieceIn fails for each file under dir that holds one of pieces.
func noPieceIn(t *testing.T, dir string, pieces ...string) {
	t.Helper()
	files := 0
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		files++
		for _, piece := range pieces {
			if text := fileText(path); strings.Contains(text, piece) {
				t.Errorf("%s holds %q:\n%s", path, piece, text)
			}
		}
		return nil
	})
	if err != nil || files == 0 {
		t.Errorf("read %d files: %v", files, err)
	}
}

// Chunks keep their order whoever lets them go: one that waited is sent by
// the next event's emit, which can be another goroutine's, or by itself.
func TestChunksThatWaitKeepTheirOrder(t *testing.T) {
	for _, hold := range []time.Duration{time.Minute, 50 * time.Microsecond} {
		holdPieces(t, hold)
		s := bareSession("", "sekret-value-1234")
		s.events = make(chan session.Event)
		const n = 500
		var emitters sync.WaitGroup
		emitters.Go(func() {
			for i := range n {
				s.emit(session.Event{Kind: session.KindAssistantText, Text: fmt.Sprintf("%d sekret", i)})
			}
		})
		emitters.Go(func() {
			for range n {
				s.emit(session.Event{Kind: session.KindNotice, Text: "a notice"})
			}
		})
		go func() {
			emitters.Wait()
			s.emit(session.Event{Kind: session.KindSessionEnd})
			s.closeEvents()
		}()
		next, notices := 0, 0
		for ev := range s.events {
			switch ev.Kind {
			case session.KindAssistantText:
				// Let go by itself, a chunk's start of the value is masked.
				if at := fmt.Sprintf("%d ", next); ev.Text != at+"sekret" && ev.Text != at+"[redacted]" {
					t.Fatalf("chunk %q, want number %d", ev.Text, next)
				}
				next++
			case session.KindNotice:
				notices++
			}
		}
		if next != n || notices != n {
			t.Fatalf("%d chunks and %d notices arrived, want %d of each", next, notices, n)
		}
	}
}
