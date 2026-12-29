package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/blaktron/agentry-cli/pkg/runner/compile"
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

// A value the harness streams over several lines is in none of them, nor in
// the text they join into; the lines keep their number and their order.
func TestARunsEventsMaskAValueStreamedInPieces(t *testing.T) {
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
	const secret = "sekret-value-1234"
	s := &liveSession{events: make(chan session.Event, 16), done: make(chan struct{}), redact: newRedactor("", map[string]string{"K": secret}, nil), p: Params{Plan: &spec.Plan{}}}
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

// Chunks keep their order whoever lets them go: one that waited is sent by
// the next event's emit, which can be another goroutine's.
func TestChunksThatWaitKeepTheirOrder(t *testing.T) {
	s := &liveSession{events: make(chan session.Event), done: make(chan struct{}), redact: newRedactor("", map[string]string{"K": "sekret-value-1234"}, nil), p: Params{Plan: &spec.Plan{}}}
	const n = 500
	var emitters sync.WaitGroup
	emitters.Go(func() {
		for i := range n {
			s.emit(session.Event{Kind: session.KindAssistantText, Text: fmt.Sprintf("%d se", i)})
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
		close(s.events)
	}()
	next, notices := 0, 0
	for ev := range s.events {
		switch ev.Kind {
		case session.KindAssistantText:
			if want := fmt.Sprintf("%d se", next); ev.Text != want {
				t.Fatalf("chunk %q, want %q", ev.Text, want)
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
