package toolsrv

// grep and glob. The grant,
// scope and argument-list tests hold the server's half anywhere. The ones
// that search run the real ripgrep from the pinned image when
// AGENTRY_RIPGREP_BIN names it, as the ripgrep-image CI job does;
// AGENTRY_RIPGREP_REQUIRED=1 makes its absence a failure there.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// realRipgrep is the pinned ripgrep, or the test is skipped.
func realRipgrep(t *testing.T) string {
	t.Helper()
	bin := os.Getenv("AGENTRY_RIPGREP_BIN")
	if bin == "" {
		if os.Getenv("AGENTRY_RIPGREP_REQUIRED") == "1" {
			t.Fatal("AGENTRY_RIPGREP_BIN is not set, and this job must search with the real ripgrep")
		}
		t.Skip("AGENTRY_RIPGREP_BIN is not set: the real ripgrep is the ripgrep-image CI job's")
	}
	return bin
}

// searchServer is a server for spec with grep and glob granted, running
// bin directly (the confine role is its own package's to test).
func searchServer(t *testing.T, spec *Spec, bin string) *server {
	t.Helper()
	spec.Search.Enabled = true
	s := newTestServer(t, spec)
	s.rgBin, s.search = bin, searchConfinement{}
	return s
}

func grepCall(t *testing.T, s *server, args map[string]any) (string, bool) {
	t.Helper()
	return s.toolGrep(rawArgs(t, args))
}

// TestSearchToolsFollowTheirGrant: grep and glob exist only with the grant
// and an area to search, after the scratch tools.
func TestSearchToolsFollowTheirGrant(t *testing.T) {
	has := func(spec *Spec) bool {
		got := spec.GrantedTools()
		return slices.Contains(got, ToolGrep) && slices.Contains(got, ToolGlob)
	}
	spec := scratchSpec(t)
	if has(spec) {
		t.Fatal("granted without Search")
	}
	spec.Search.Enabled = true
	if !has(spec) {
		t.Fatalf("not granted with Search and a scratch folder: %v", spec.GrantedTools())
	}
	got := spec.GrantedTools()
	if slices.Index(got, ToolGrep) != slices.Index(got, ToolScratchSearch)+1 {
		t.Errorf("grep does not follow the scratch tools: %v", got)
	}
	bare := baseSpec(t)
	bare.Search.Enabled = true
	if has(bare) {
		t.Errorf("granted with no area to search: %v", bare.GrantedTools())
	}
	review := inputsSpec(t)
	review.Search.Enabled, review.Review.Enabled = true, true
	if has(review) {
		t.Errorf("granted when the inputs are under the review grant and nothing else is searchable: %v", review.GrantedTools())
	}
	for name, shape := range map[string]func(*Spec){
		"inputs": func(s *Spec) { s.InputsDir = t.TempDir() },
		"knowledge": func(s *Spec) {
			s.KnowledgeDir, s.Knowledge = t.TempDir(), []KnowledgePack{{Name: "p", Digest: "sha256:aa"}}
		},
		"workspace": func(s *Spec) { s.FSRead = Access{Enabled: true} },
	} {
		s := baseSpec(t)
		s.Search.Enabled = true
		shape(s)
		if !has(s) {
			t.Errorf("%s alone: not granted: %v", name, s.GrantedTools())
		}
	}
}

// TestSearchScopeHoldsEachArea: a call names one area the run has; the
// workspace needs filesystem.read and keeps to its paths grant; view is
// the inputs' alone; nothing escapes an area by .. or a link.
func TestSearchScopeHoldsEachArea(t *testing.T) {
	spec := scratchSpec(t)
	spec.Search.Enabled = true
	s := newTestServer(t, spec)
	mustWrite(t, filepath.Join(spec.ScratchDir, "notes.md"), []byte("x\n"))
	outside := t.TempDir()
	mustWrite(t, filepath.Join(outside, "secret.txt"), []byte("secret\n"))
	if err := os.Symlink(outside, filepath.Join(spec.ScratchDir, "out")); err != nil {
		t.Fatal(err)
	}
	if sc, err := s.scope(ToolGrep, spec.ScratchDir, "", inputsFilter{}, time.Now().Add(time.Minute)); err != nil || sc.area != "scratch" || sc.dir != spec.ScratchDir || !slices.Equal(sc.paths, []string{"."}) || sc.read[0] != spec.ScratchDir {
		t.Fatalf("the scratch folder: %+v, %v", sc, err)
	}
	for _, p := range []string{
		spec.WorkspaceDir,                   // no filesystem.read
		spec.ScratchDir + "/../",            // .. out of the area
		spec.ScratchDir + "/out/secret.txt", // a link out of the area
		"/etc",                              // no area at all
		"",                                  // no path
		spec.ScratchDir + "/missing",        // nothing there
	} {
		if sc, err := s.scope(ToolGrep, p, "", inputsFilter{}, time.Now().Add(time.Minute)); err == nil {
			t.Errorf("scope(%q) = %+v, want a refusal", p, sc)
		}
	}
	if _, err := s.scope(ToolGrep, spec.ScratchDir, ViewText, inputsFilter{}, time.Now().Add(time.Minute)); err == nil || !strings.Contains(err.Error(), "view applies to") {
		t.Errorf("a view outside the inputs: %v", err)
	}

	ws := baseSpec(t)
	ws.FSRead = Access{Enabled: true, Paths: []string{"docs"}}
	ws.Search.Enabled = true
	mustWrite(t, filepath.Join(ws.WorkspaceDir, "docs", "a.md"), []byte("a\n"))
	mustWrite(t, filepath.Join(ws.WorkspaceDir, "private", "b.md"), []byte("b\n"))
	w := newTestServer(t, ws)
	if sc, err := w.scope(ToolGrep, ws.WorkspaceDir, "", inputsFilter{}, time.Now().Add(time.Minute)); err != nil || sc.dir != ws.WorkspaceDir || !slices.Equal(sc.paths, []string{"docs"}) {
		t.Errorf("the workspace root under a paths grant is the granted paths: %+v, %v", sc, err)
	}
	if _, err := w.scope(ToolGrep, ws.WorkspaceDir+"/private", "", inputsFilter{}, time.Now().Add(time.Minute)); err == nil {
		t.Error("a workspace path outside the paths grant was searched")
	}
}

// TestRipgrepsArgumentsAreFixed: whatever a call sends, ripgrep gets the
// fixed flags, the call's own options each in one argument, the pattern
// after -e and the paths after --, and never a flag that starts another
// program or follows a link.
func TestRipgrepsArgumentsAreFixed(t *testing.T) {
	dir := t.TempDir()
	argvFile := filepath.Join(dir, "argv")
	fake := filepath.Join(dir, "rg")
	mustWrite(t, fake, []byte("#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done > "+argvFile+"\nenv > "+argvFile+".env\nexit 1\n"))
	if err := os.Chmod(fake, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENTRY_SECRET_PROBE", "hunter2")
	s := searchServer(t, scratchSpec(t), fake)
	got, isErr := grepCall(t, s, map[string]any{
		"pattern": "--pre=sh", "path": s.spec.ScratchDir, "glob": "--search-zip", "type": "md",
		"ignoreCase": true, "output": "content", "context": 2,
	})
	if isErr {
		t.Fatalf("grep: %q", got)
	}
	raw, err := os.ReadFile(argvFile)
	if err != nil {
		t.Fatal(err)
	}
	argv := strings.Split(strings.TrimSpace(string(raw)), "\n")
	want := append(append([]string{}, rgFixedArgs...),
		"--glob=--search-zip", "--type=md", "--ignore-case", rgSkipGit, "--json", "--context=2", "-e", "--pre=sh", "--", ".")
	if !slices.Equal(argv, want) {
		t.Fatalf("ripgrep's arguments:\n got %q\nwant %q", argv, want)
	}
	for _, a := range argv[:len(argv)-4] {
		for _, banned := range []string{"--pre", "--search-zip", "-z", "-L", "--follow", "--pre-glob"} {
			if a == banned || strings.HasPrefix(a, banned+"=") {
				t.Errorf("ripgrep was given %q", a)
			}
		}
	}
	env, _ := os.ReadFile(argvFile + ".env")
	if strings.Contains(string(env), "hunter2") {
		t.Error("ripgrep was given the tools server's environment")
	}
	for _, args := range []map[string]any{
		{"pattern": "", "path": s.spec.ScratchDir},
		{"pattern": "a", "path": s.spec.ScratchDir, "type": "--pre"},
		{"pattern": "a", "path": s.spec.ScratchDir, "output": "lines"},
		{"pattern": "a", "path": s.spec.ScratchDir, "context": -1, "output": "content"},
		{"pattern": "a", "path": s.spec.ScratchDir, "context": 1, "output": "count"},
		{"pattern": "a", "path": s.spec.ScratchDir, "glob": "a\nb"},
		{"pattern": strings.Repeat("a", maxGrepPattern+1), "path": s.spec.ScratchDir},
	} {
		if got, isErr := grepCall(t, s, args); !isErr || !strings.HasPrefix(got, "grep: ") {
			t.Errorf("%v: (%q, %v), want a refusal", args, got, isErr)
		}
	}
}

// TestSearchConfinementIsChosenByTheMachine: as root with Landlock,
// ripgrep reads only its area, writes nothing and, at ABI 4, opens no TCP,
// as its own user; without Landlock it runs as that user under the limits
// alone; not as root and without Landlock, no search runs.
func TestSearchConfinementIsChosenByTheMachine(t *testing.T) {
	ll := chooseSearchConfinement("linux", 4, nil, 0, "/r")
	name, argv := ll.argv("/opt/agentry/ripgrep/rg", []string{"/scratch"}, []string{"-e", "x"})
	want := []string{ConfineRole, "--read", "/scratch", "--no-network", "--max-memory", "536870912", "--", "/opt/agentry/ripgrep/rg", "-e", "x"}
	if name != "/r" || !slices.Equal(argv, want) || !ll.asSearch {
		t.Errorf("Landlock as root: %s %q (asSearch %v), want /r %q", name, argv, ll.asSearch, want)
	}
	gv := chooseSearchConfinement("linux", 0, errors.New("ENOSYS"), 0, "/r")
	_, argv = gv.argv("/rg", []string{"/scratch"}, []string{"-e", "x"})
	if !gv.asSearch || !slices.Equal(argv, []string{ConfineRole, "--limits-only", "--max-memory", "536870912", "--", "/rg", "-e", "x"}) {
		t.Errorf("gVisor: %q (asSearch %v)", argv, gv.asSearch)
	}
	if c := chooseSearchConfinement("linux", 0, errors.New("ENOSYS"), 1000, "/r"); c.refused == "" {
		t.Error("not root and no Landlock: a search would run unheld")
	}
	if searchID == unprivilegedID || searchID == typstID || searchID == 0 {
		t.Errorf("searchID %d is shared with another holder", searchID)
	}
}

// TestGrepSearchesTheScratchFolder: the three outputs, context, hidden
// files and files an ignore file names searched, .git not, and paging.
func TestGrepSearchesTheScratchFolder(t *testing.T) {
	s := searchServer(t, scratchSpec(t), realRipgrep(t))
	d := s.spec.ScratchDir
	mustWrite(t, filepath.Join(d, "a.md"), []byte("one\nInvoice 7\nthree\nfour\ninvoice 9\n"))
	mustWrite(t, filepath.Join(d, "b.go"), []byte("func InvoiceTotal() {}\n"))
	mustWrite(t, filepath.Join(d, ".hidden", "c.txt"), []byte("invoice hidden\n"))
	mustWrite(t, filepath.Join(d, ".gitignore"), []byte("*.go\n"))
	mustWrite(t, filepath.Join(d, ".git", "HEAD"), []byte("invoice in git\n"))

	got, isErr := grepCall(t, s, map[string]any{"pattern": "invoice", "path": d, "ignoreCase": true})
	want := strings.Join([]string{d + "/.hidden/c.txt", d + "/a.md", d + "/b.go"}, "\n")
	if isErr || got != want {
		t.Fatalf("files:\n got %q\nwant %q", got, want)
	}
	if got, _ := grepCall(t, s, map[string]any{"pattern": "invoice", "path": d, "ignoreCase": true, "output": "count"}); !strings.Contains(got, d+"/a.md: 2") {
		t.Errorf("count: %q", got)
	}
	got, _ = grepCall(t, s, map[string]any{"pattern": `[Ii]nvoice \d`, "path": d + "/a.md", "output": "content", "context": 1})
	want = strings.Join([]string{
		d + "/a.md-1- one", d + "/a.md:2: Invoice 7", d + "/a.md-3- three",
		d + "/a.md-4- four", d + "/a.md:5: invoice 9",
	}, "\n")
	if got != want {
		t.Errorf("content with context:\n got %q\nwant %q", got, want)
	}
	got, _ = grepCall(t, s, map[string]any{"pattern": "invoice", "path": d, "ignoreCase": true, "maxResults": 1})
	if !strings.HasPrefix(got, d+"/.hidden/c.txt\n") || !strings.Contains(got, "continue with offset 1") {
		t.Errorf("first page: %q", got)
	}
	if got, _ := grepCall(t, s, map[string]any{"pattern": "invoice", "path": d, "ignoreCase": true, "maxResults": 1, "offset": 1}); !strings.HasPrefix(got, d+"/a.md\n") {
		t.Errorf("second page: %q", got)
	}
	if got, isErr := grepCall(t, s, map[string]any{"pattern": "zebra", "path": d}); isErr || got != "no file in scratch matches" {
		t.Errorf("no match: (%q, %v)", got, isErr)
	}
	if got, isErr := grepCall(t, s, map[string]any{"pattern": "a(", "path": d}); isErr || !strings.HasPrefix(got, "(the pattern is not a valid regular expression") || !strings.HasSuffix(got, "no file in scratch matches") {
		t.Errorf("a pattern that is not a regular expression: (%q, %v)", got, isErr)
	}
	if got, isErr := grepCall(t, s, map[string]any{"pattern": "invoice", "path": d, "type": "nosuchtype"}); !isErr || !strings.Contains(got, "ripgrep refused the search: unrecognized file type") {
		t.Errorf("an unknown file type: (%q, %v)", got, isErr)
	}
	if got, isErr := grepCall(t, s, map[string]any{"pattern": "a{1000}{1000}", "path": d}); !isErr || !strings.Contains(got, "size limit") {
		t.Errorf("a pattern past the size limit: (%q, %v)", got, isErr)
	}
}

// TestGrepSearchesAnInvalidPatternAsLiteralText: a pattern ripgrep's
// regular expressions refuse, such as JSON with a bare brace, is searched
// for as written, and the answer says so first; a call that asked for
// literal text, and a refusal of anything but the pattern, are answered
// as ripgrep answered them.
func TestGrepSearchesAnInvalidPatternAsLiteralText(t *testing.T) {
	s := searchServer(t, scratchSpec(t), realRipgrep(t))
	d := s.spec.ScratchDir
	mustWrite(t, filepath.Join(d, "osv.json"), []byte("{\"id\": \"GHSA-1\",\n \"severity\": {\"type\": \"CVSS_V3\"},\n \"call\": \"parse(x\"}\n"))
	mustWrite(t, filepath.Join(d, "other.json"), []byte("{}\n"))

	for _, tc := range []struct{ pattern, want, because string }{
		{`"severity": {`, d + "/osv.json:2:  \"severity\": {\"type\": \"CVSS_V3\"},", "repetition quantifier expects a valid decimal"},
		{`{"id"`, d + "/osv.json:1: {\"id\": \"GHSA-1\",", "repetition operator missing expression"},
		{`parse(x`, d + "/osv.json:3:  \"call\": \"parse(x\"}", "unclosed group"},
	} {
		got, isErr := grepCall(t, s, map[string]any{"pattern": tc.pattern, "path": d, "output": "content"})
		first, rest, _ := strings.Cut(got, "\n")
		if isErr || rest != tc.want {
			t.Errorf("%s: (%q, %v), want the line %q", tc.pattern, got, isErr, tc.want)
		}
		for _, say := range []string{"not a valid regular expression", tc.because, "literal text", "fixedStrings", `\{`} {
			if !strings.Contains(first, say) {
				t.Errorf("%s: the first line %q does not say %q", tc.pattern, first, say)
			}
		}
	}

	if got, isErr := grepCall(t, s, map[string]any{"pattern": `{"id"`, "path": d}); isErr || got != "(the pattern is not a valid regular expression (repetition operator missing expression), so it was searched for as literal text; pass fixedStrings: true to search for text as written, or escape { } ( ) [ ] . * + ? | ^ $ \\ with a backslash, as \\{, to match them in a regular expression)\n"+d+"/osv.json" {
		t.Errorf("files: (%q, %v)", got, isErr)
	}
	if got, isErr := grepCall(t, s, map[string]any{"pattern": `"severity": {`, "path": d, "fixedStrings": true}); isErr || got != d+"/osv.json" {
		t.Errorf("fixedStrings: (%q, %v)", got, isErr)
	}
	if got, isErr := grepCall(t, s, map[string]any{"pattern": `\{"id"`, "path": d}); isErr || got != d+"/osv.json" {
		t.Errorf("an escaped brace: (%q, %v)", got, isErr)
	}
	if got, isErr := grepCall(t, s, map[string]any{"pattern": `{"nowhere"`, "path": d}); isErr || !strings.HasSuffix(got, ")\nno file in scratch matches") {
		t.Errorf("no literal match: (%q, %v)", got, isErr)
	}
	if got, isErr := grepCall(t, s, map[string]any{"pattern": `{"id"`, "path": d, "type": "nosuchtype"}); !isErr || !strings.Contains(got, "unrecognized file type") {
		t.Errorf("an unknown file type with a bad pattern: (%q, %v)", got, isErr)
	}
}

// TestRgParseErrorReadsOnlyAPatternRefusal: the reason a refusal gives,
// for a pattern ripgrep could not parse, and nothing for any other.
func TestRgParseErrorReadsOnlyAPatternRefusal(t *testing.T) {
	refused := func(stderr string) rgResult { return rgResult{exit: 2, stderr: stderr} }
	for _, tc := range []struct {
		r    rgResult
		want string
	}{
		{refused("rg: regex parse error:\n    (?:a{)\n         ^\nerror: repetition quantifier expects a valid decimal\n"), "repetition quantifier expects a valid decimal"},
		{refused("rg: regex parse error:\n    (?:a)\n"), "ripgrep could not parse it"},
		{refused("rg: compiled regex exceeds size limit of 16777216\n"), ""},
		{refused("rg: unrecognized file type: nope\n"), ""},
		{rgResult{exit: 2, stdout: []byte("x"), stderr: "rg: regex parse error:\nerror: x\n"}, ""},
		{rgResult{exit: 2, timedOut: true, stderr: "rg: regex parse error:\nerror: x\n"}, ""},
		{rgResult{exit: 1}, ""},
	} {
		if got := rgParseError(tc.r); got != tc.want {
			t.Errorf("rgParseError(%+v) = %q, want %q", tc.r, got, tc.want)
		}
	}
}

// TestGrepNeverFollowsALinkOut: a link inside an area is not followed.
func TestGrepNeverFollowsALinkOut(t *testing.T) {
	s := searchServer(t, scratchSpec(t), realRipgrep(t))
	outside := t.TempDir()
	mustWrite(t, filepath.Join(outside, "secret.txt"), []byte("invoice outside\n"))
	if err := os.Symlink(outside, filepath.Join(s.spec.ScratchDir, "dir-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(s.spec.ScratchDir, "file-link")); err != nil {
		t.Fatal(err)
	}
	if got, isErr := grepCall(t, s, map[string]any{"pattern": "invoice", "path": s.spec.ScratchDir}); isErr || got != "no file in scratch matches" {
		t.Errorf("a link was followed: (%q, %v)", got, isErr)
	}
}

// TestGrepSearchesTheInputsAsSearchInputsDoes: each input in its view, by
// its own path, answered as the person's own input.
func TestGrepSearchesTheInputsAsSearchInputsDoes(t *testing.T) {
	spec := decodedSpec(t)
	s := searchServer(t, spec, realRipgrep(t))
	got, isErr := grepCall(t, s, map[string]any{"pattern": "quarterly review", "path": spec.InputsDir, "ignoreCase": true, "output": "content"})
	want := spec.InputsDir + "/notes.txt:1: Remember the Quarterly Review.\n" + spec.InputsDir + "/report.docx:3: The quarterly review is on Friday."
	if isErr || got != want {
		t.Fatalf("inputs:\n got %q\nwant %q", got, want)
	}
	if !s.callPersonsInput {
		t.Error("a search of the inputs is not answered as the person's own input")
	}
	if got, _ := grepCall(t, s, map[string]any{"pattern": "binary zip", "path": spec.InputsDir}); !strings.HasPrefix(got, "no file in inputs") {
		t.Errorf("a decoded document's binary original was searched: %q", got)
	}
	if got, _ := grepCall(t, s, map[string]any{"pattern": `\d{4}`, "path": spec.InputsDir + "/scans"}); got != spec.InputsDir+"/scans/page1.png" {
		t.Errorf("a folder of the inputs: %q", got)
	}
}

// TestGrepSearchesAKnowledgePack: a pack's wiki and sources, by the paths
// knowledge_read takes after the pack's folder.
func TestGrepSearchesAKnowledgePack(t *testing.T) {
	spec := knowledgeSpec(t)
	s := searchServer(t, spec, realRipgrep(t))
	pack := spec.KnowledgeDir + "/aws-docs"
	got, isErr := grepCall(t, s, map[string]any{"pattern": `\[src: doc:[^\]]+\]`, "path": pack, "output": "content"})
	if isErr || got != pack+"/wiki/topics/s3-buckets.md:9: Versioning keeps every object version [src: doc:s3-guide.txt]." {
		t.Fatalf("a citation: (%q, %v)", got, isErr)
	}
	if s.callPersonsInput {
		t.Error("a pack's search was answered as the person's input")
	}
	got, _ = s.toolGlob(rawArgs(t, map[string]any{"pattern": "wiki/topics/*.md", "path": pack}))
	if got != pack+"/wiki/topics/iam.md\n"+pack+"/wiki/topics/s3-buckets.md" {
		t.Errorf("glob: %q", got)
	}
}

// TestGlobMatcherIsRipgrepsGlob: the inputs' glob, which the server applies
// because ripgrep filters no file it is given by name.
func TestGlobMatcherIsRipgrepsGlob(t *testing.T) {
	for _, c := range []struct {
		glob, path string
		want       bool
	}{
		{"*.md", "a.md", true},
		{"*.md", "wiki/topics/a.md", true}, // no slash: the name, at any depth
		{"*.md", "a.mdx", false},
		{"wiki/*.md", "wiki/a.md", true},
		{"wiki/*.md", "wiki/topics/a.md", false},
		{"wiki/**/*.md", "wiki/topics/deep/a.md", true},
		{"**/billing*", "x/y/billing-2026.csv", true},
		{"*.{csv,tsv}", "data/a.tsv", true},
		{"[ab].txt", "b.txt", true},
		{"[!ab].txt", "b.txt", false},
		{"!*.md", "a.md", false},
		{"!*.md", "a.txt", true},
		{"a.b", "axb", false},
	} {
		m, err := globMatcher(c.glob)
		if err != nil {
			t.Fatalf("%q: %v", c.glob, err)
		}
		if got := m(c.path); got != c.want {
			t.Errorf("%q on %q = %v, want %v", c.glob, c.path, got, c.want)
		}
	}
	if _, err := globMatcher("[ab"); err == nil {
		t.Error("an unclosed class was accepted")
	}
}

// TestGrepFiltersTheInputsByGlob: ripgrep would search every input it is
// given by name, so the server keeps only the ones the glob matches, and
// the ones of a type by ripgrep's own list of what the type is.
func TestGrepFiltersTheInputsByGlob(t *testing.T) {
	spec := decodedSpec(t)
	s := searchServer(t, spec, realRipgrep(t))
	got, isErr := grepCall(t, s, map[string]any{"pattern": "review", "path": spec.InputsDir, "ignoreCase": true, "glob": "*.txt"})
	if isErr || got != spec.InputsDir+"/notes.txt" {
		t.Errorf("glob over the inputs: (%q, %v)", got, isErr)
	}
	if got, isErr := grepCall(t, s, map[string]any{"pattern": "review", "path": spec.InputsDir, "ignoreCase": true, "type": "txt"}); isErr || got != spec.InputsDir+"/notes.txt" {
		t.Errorf("type over the inputs: (%q, %v)", got, isErr)
	}
	if got, isErr := grepCall(t, s, map[string]any{"pattern": "review", "path": spec.InputsDir, "ignoreCase": true, "type": "txt", "glob": "*.md"}); isErr || !strings.HasPrefix(got, "no file in inputs") {
		t.Errorf("a type and a glob no input is both of: (%q, %v)", got, isErr)
	}
	if got, isErr := grepCall(t, s, map[string]any{"pattern": "review", "path": spec.InputsDir, "type": "nosuchtype"}); !isErr || !strings.Contains(got, "pass a glob") {
		t.Errorf("a type ripgrep does not know: (%q, %v)", got, isErr)
	}
}

// TestGrepTakesMoreContextThanItGivesAsTheMost: a context past the most is
// the most, said in the answer, and a context with no output named shows
// the content it is the context of.
func TestGrepTakesMoreContextThanItGivesAsTheMost(t *testing.T) {
	spec := scratchSpec(t)
	var text strings.Builder
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&text, "line %d\n", i)
	}
	mustWrite(t, filepath.Join(spec.ScratchDir, "log.txt"), []byte(text.String()))
	s := searchServer(t, spec, realRipgrep(t))
	got, isErr := grepCall(t, s, map[string]any{"pattern": "line 15", "path": spec.ScratchDir, "context": 15})
	if isErr {
		t.Fatalf("context 15: %s", got)
	}
	if !strings.HasPrefix(got, "(context is at most 5 lines") || !strings.Contains(got, "the 15 asked for") {
		t.Errorf("the answer does not say what it did with the context: %q", got)
	}
	for _, want := range []string{"line 10", "line 15", "line 20"} {
		if !strings.Contains(got, want) {
			t.Errorf("the answer leaves out %q: %q", want, got)
		}
	}
	for _, not := range []string{"line 9\n", "line 21"} {
		if strings.Contains(got, not) {
			t.Errorf("the answer shows %q, past five lines of context: %q", not, got)
		}
	}
	got, isErr = grepCall(t, s, map[string]any{"pattern": "line 15", "path": spec.ScratchDir, "context": 1})
	if isErr || !strings.Contains(got, "line 14") || !strings.Contains(got, "line 16") || strings.Contains(got, "context is at most") {
		t.Errorf("context alone: (%q, %v), want the content with its context", got, isErr)
	}
}

// TestGrepTakesAPathGivenFromInsideAnArea: a path without its area in
// front is searched where one area alone holds it, and refused, naming
// both, where two do.
func TestGrepTakesAPathGivenFromInsideAnArea(t *testing.T) {
	spec := inputsSpec(t)
	spec.ScratchDir = t.TempDir()
	mustWrite(t, filepath.Join(spec.ScratchDir, "osv", "ids.md"), []byte("GHSA-1234\n"))
	mustWrite(t, filepath.Join(spec.InputsDir, "repository", "app.py"), []byte("import os\n"))
	mustWrite(t, filepath.Join(spec.ScratchDir, "both.txt"), []byte("x\n"))
	mustWrite(t, filepath.Join(spec.InputsDir, "both.txt"), []byte("x\n"))
	s := searchServer(t, spec, realRipgrep(t))
	if got, isErr := grepCall(t, s, map[string]any{"pattern": "GHSA", "path": "osv/ids.md"}); isErr || got != spec.ScratchDir+"/osv/ids.md" {
		t.Errorf("a scratch path from inside it: (%q, %v)", got, isErr)
	}
	if got, isErr := grepCall(t, s, map[string]any{"pattern": "import", "path": "repository"}); isErr || got != spec.InputsDir+"/repository/app.py" {
		t.Errorf("an inputs path from inside them: (%q, %v)", got, isErr)
	}
	if got, isErr := grepCall(t, s, map[string]any{"pattern": "x", "path": "both.txt"}); !isErr || !strings.Contains(got, "more than one area") {
		t.Errorf("a path two areas hold: (%q, %v)", got, isErr)
	}
	if got, isErr := grepCall(t, s, map[string]any{"pattern": "x", "path": "nowhere/at/all"}); !isErr || !strings.Contains(got, "is not an area") {
		t.Errorf("a path no area holds: (%q, %v)", got, isErr)
	}
	if got, isErr := grepCall(t, s, map[string]any{"pattern": "x", "path": spec.ScratchDir + "/osv/id.md"}); !isErr || !strings.Contains(got, "ids.md") {
		t.Errorf("a scratch file that is not there: (%q, %v), want what the folder holds", got, isErr)
	}
	if got, isErr := grepCall(t, s, map[string]any{"pattern": "x", "path": spec.InputsDir + "/app.py"}); !isErr || !strings.Contains(got, "repository/app.py") {
		t.Errorf("an input that is not there: (%q, %v), want the nearest input", got, isErr)
	}
}

// TestAGlobIsRelativeToTheNamedFolder: ripgrep runs in the folder a call
// names, so a glob with a slash is relative to it.
func TestAGlobIsRelativeToTheNamedFolder(t *testing.T) {
	s := searchServer(t, scratchSpec(t), realRipgrep(t))
	d := s.spec.ScratchDir
	mustWrite(t, filepath.Join(d, "notes", "wiki", "a.md"), []byte("x\n"))
	mustWrite(t, filepath.Join(d, "notes", "b.md"), []byte("x\n"))
	got, _ := s.toolGlob(rawArgs(t, map[string]any{"pattern": "wiki/*.md", "path": d + "/notes"}))
	if got != d+"/notes/wiki/a.md" {
		t.Errorf("glob relative to the named folder: %q", got)
	}
	got, _ = grepCall(t, s, map[string]any{"pattern": "x", "path": d + "/notes/b.md"})
	if got != d+"/notes/b.md" {
		t.Errorf("a single file: %q", got)
	}
}

// TestAnInputsSearchReachesTheAgentUnchanged: on the wire, a grep of the
// inputs answers as read_input does, an embedded resource the gateway's
// secret block does not rewrite; the next call, of the scratch
// folder, is a text item again.
func TestAnInputsSearchReachesTheAgentUnchanged(t *testing.T) {
	spec := decodedSpec(t)
	spec.ScratchDir = t.TempDir()
	s := searchServer(t, spec, realRipgrep(t))
	mustWrite(t, filepath.Join(spec.ScratchDir, "n.md"), []byte("review\n"))
	var out bytes.Buffer
	s.out = &out
	call := func(id int, args map[string]any) map[string]any {
		t.Helper()
		out.Reset()
		params, _ := json.Marshal(map[string]any{"name": ToolGrep, "arguments": args})
		s.handleToolsCall(queuedCall{req: rpcRequest{JSONRPC: "2.0", ID: json.RawMessage(strconv.Itoa(id)), Method: "tools/call", Params: params}})
		var m map[string]any
		if err := json.Unmarshal(out.Bytes(), &m); err != nil {
			t.Fatalf("response %q: %v", out.String(), err)
		}
		return resultOf(t, m)["content"].([]any)[0].(map[string]any)
	}
	if c := call(1, map[string]any{"pattern": "review", "path": spec.InputsDir, "ignoreCase": true}); c["type"] != "resource" {
		t.Errorf("a grep of the inputs is %v, want an embedded resource", c["type"])
	}
	if c := call(2, map[string]any{"pattern": "review", "path": spec.ScratchDir}); c["type"] != "text" {
		t.Errorf("a grep of the scratch folder after it is %v, want a text item", c["type"])
	}
}

// TestACallsGlobNeverBringsGitBack: ripgrep lets the last matching glob
// decide, so .git stays out whatever glob a call passes.
func TestACallsGlobNeverBringsGitBack(t *testing.T) {
	s := searchServer(t, scratchSpec(t), realRipgrep(t))
	d := s.spec.ScratchDir
	mustWrite(t, filepath.Join(d, ".git", "config"), []byte("invoice\n"))
	mustWrite(t, filepath.Join(d, "a.txt"), []byte("invoice\n"))
	for _, g := range []string{"*", "**", "**/*", ".git/**"} {
		if got, _ := grepCall(t, s, map[string]any{"pattern": "invoice", "path": d, "glob": g}); strings.Contains(got, ".git") {
			t.Errorf("grep glob %q reached .git: %q", g, got)
		}
		if got, _ := s.toolGlob(rawArgs(t, map[string]any{"pattern": g, "path": d})); strings.Contains(got, ".git") {
			t.Errorf("glob %q listed .git: %q", g, got)
		}
	}
}

// TestGrepSearchesWhatACallNames: a search of a folder leaves out .git and a
// file over the size cap beneath it, and a call whose path is one of them,
// or is inside .git, searches it, as grep's description says.
func TestGrepSearchesWhatACallNames(t *testing.T) {
	s := searchServer(t, scratchSpec(t), realRipgrep(t))
	d := s.spec.ScratchDir
	mustWrite(t, filepath.Join(d, "a.txt"), []byte("invoice\n"))
	mustWrite(t, filepath.Join(d, "repo", ".git", "config"), []byte("invoice\n"))
	big := append([]byte("invoice\n"), bytes.Repeat([]byte("a line of a large file\n"), 9<<20/23)...)
	mustWrite(t, filepath.Join(d, "big.log"), big)
	if len(big) <= 8<<20 {
		t.Fatalf("the large file is %d bytes, within the cap", len(big))
	}
	for p, want := range map[string]string{
		d:                       d + "/a.txt",
		d + "/repo":             "no file in scratch matches",
		d + "/big.log":          d + "/big.log",
		d + "/repo/.git":        d + "/repo/.git/config",
		d + "/repo/.git/config": d + "/repo/.git/config",
	} {
		if got, isErr := grepCall(t, s, map[string]any{"pattern": "invoice", "path": p}); isErr || got != want {
			t.Errorf("path %s: (%q, %v), want %q", p, got, isErr, want)
		}
	}
	if desc := s.grepDescription(); !strings.Contains(desc, ".git, and files over 8 MiB outside your inputs, only when path names them.") {
		t.Errorf("the description does not say so: %s", desc)
	}
}

// TestAPacksManifestIsNotAnAnswer: the runner's record of a pack is not a
// page knowledge_read opens, so no search answers with it.
func TestAPacksManifestIsNotAnAnswer(t *testing.T) {
	spec := knowledgeSpec(t)
	s := searchServer(t, spec, realRipgrep(t))
	got, _ := s.toolGlob(rawArgs(t, map[string]any{"pattern": "*.json", "path": spec.KnowledgeDir}))
	if got != "no file in knowledge matches the pattern" {
		t.Errorf("glob listed the manifest: %q", got)
	}
	if got, _ := grepCall(t, s, map[string]any{"pattern": "knowledge/v1", "path": spec.KnowledgeDir + "/aws-docs", "output": "content"}); strings.Contains(got, "manifest.json") {
		t.Errorf("grep answered with the manifest: %q", got)
	}
}

// TestAnAnswerFitsTheResultBudget: when the budget is smaller than
// maxResults' worth of lines, the page stops at it and says where to go on.
func TestAnAnswerFitsTheResultBudget(t *testing.T) {
	spec := scratchSpec(t)
	spec.Limits.MaxResultBytes, spec.Limits.MaxResultLines = 1200, 40
	s := searchServer(t, spec, realRipgrep(t))
	for i := range 60 {
		mustWrite(t, filepath.Join(spec.ScratchDir, "f"+strconv.Itoa(100+i)+".txt"), []byte("invoice\n"))
	}
	got, isErr := grepCall(t, s, map[string]any{"pattern": "invoice", "path": spec.ScratchDir, "maxResults": 60})
	if isErr || !s.spec.Limits.budget().fits(got) || !strings.Contains(got, "continue with offset") {
		t.Fatalf("a page past the budget (%d bytes, %d lines): %q", len(got), lineCount(got), got)
	}
}

// TestTheReviewsFindingsStayFixed: a count of one file keeps its name; a
// pattern with a newline is refused; a dotted input's name is matched as
// it is; a ripgrep that fails with no refusal is a fault, not "no match".
func TestTheReviewsFindingsStayFixed(t *testing.T) {
	bin := realRipgrep(t)
	s := searchServer(t, scratchSpec(t), bin)
	mustWrite(t, filepath.Join(s.spec.ScratchDir, "one.md"), []byte("invoice\ninvoice\n"))
	if got, _ := grepCall(t, s, map[string]any{"pattern": "invoice", "path": s.spec.ScratchDir + "/one.md", "output": "count"}); got != s.spec.ScratchDir+"/one.md: 2" {
		t.Errorf("count of one file: %q", got)
	}
	if got, isErr := grepCall(t, s, map[string]any{"pattern": "a\nb", "path": s.spec.ScratchDir}); !isErr || !strings.Contains(got, "newline") {
		t.Errorf("a pattern with a newline: (%q, %v)", got, isErr)
	}

	in := inputsSpec(t)
	mustWrite(t, filepath.Join(in.InputsDir, ".env.example"), []byte("TOKEN=\n"))
	mustWrite(t, filepath.Join(in.InputsDir, "env.txt"), []byte("TOKEN=\n"))
	si := searchServer(t, in, bin)
	if got, _ := grepCall(t, si, map[string]any{"pattern": "TOKEN", "path": in.InputsDir, "glob": ".env*"}); got != in.InputsDir+"/.env.example" {
		t.Errorf("a dotted input by glob: %q", got)
	}
	if got, _ := grepCall(t, si, map[string]any{"pattern": "TOKEN", "path": in.InputsDir + "/env.txt", "glob": "*.txt"}); got != in.InputsDir+"/env.txt" {
		t.Errorf("one input by glob: %q", got)
	}

	dir := t.TempDir()
	fake := filepath.Join(dir, "rg")
	mustWrite(t, fake, []byte("#!/bin/sh\necho 'rg: something broke' >&2\nexit 2\n"))
	if err := os.Chmod(fake, 0o755); err != nil {
		t.Fatal(err)
	}
	sf := searchServer(t, scratchSpec(t), fake)
	sf.callFault = false
	if got, isErr := grepCall(t, sf, map[string]any{"pattern": "x", "path": sf.spec.ScratchDir}); !isErr || !strings.Contains(got, "the search failed: rg: something broke") || !sf.callFault {
		t.Errorf("a failed ripgrep: (%q, %v, fault %v)", got, isErr, sf.callFault)
	}
}

// TestTheInputsAreNotSearchedUnderReview: under the review grant every
// input reaches the model through AI Review, so grep never answers with
// one, even when it is granted for the scratch folder; and a later call's
// answer is a text item again.
func TestTheInputsAreNotSearchedUnderReview(t *testing.T) {
	spec := decodedSpec(t)
	spec.ScratchDir = t.TempDir()
	spec.Review = Review{Enabled: true, Ledger: filepath.Join(spec.OutDir, "receipts", "review.ndjson")}
	s := searchServer(t, spec, "/nonexistent/rg")
	if !slices.Contains(spec.GrantedTools(), ToolGrep) {
		t.Fatal("grep is not granted beside the scratch folder")
	}
	if got, isErr := grepCall(t, s, map[string]any{"pattern": "review", "path": spec.InputsDir}); !isErr || !strings.Contains(got, "not an area this run can search") {
		t.Errorf("a grep of the inputs under review: (%q, %v)", got, isErr)
	}
	for _, dir := range []string{spec.InputsDir, spec.InputsTextDir} {
		if got, isErr := s.toolGlob(rawArgs(t, map[string]any{"pattern": "**", "path": dir})); !isErr || !strings.Contains(got, "not an area this run can search") {
			t.Errorf("a glob of %s under review: (%q, %v)", dir, got, isErr)
		}
	}
	if s.callPersonsInput {
		t.Error("a refused search set the person's-input flag")
	}
}

// TestASearchWithNothingToReadBeneathNeverStarts: confine without --read
// restricts no read, so a Landlock-held search with no area is refused.
func TestASearchWithNothingToReadBeneathNeverStarts(t *testing.T) {
	s := searchServer(t, scratchSpec(t), "/bin/true")
	s.search = chooseSearchConfinement("linux", 4, nil, 0, "/r")
	if _, failed := s.runRipgrep("grep", []string{"-e", "x"}, searchScope{dir: "/", paths: []string{"."}}, time.Now().Add(time.Minute)); !strings.Contains(failed, "no area to hold its reads to") || !s.callFault {
		t.Errorf("a search with no read set: %q (fault %v)", failed, s.callFault)
	}
}

// manyInputsSpec is a run whose inputs are a repository of folders files
// in each of dirs folders, indexed as the decode step indexes text, with
// one go.mod at its top.
func manyInputsSpec(t *testing.T, dirs, files int) *Spec {
	t.Helper()
	spec := inputsSpec(t)
	spec.InputsTextDir = t.TempDir()
	entries := []InputEntry{{Path: "repo/go.mod", Type: "text", Bytes: 12, TextBytes: 12}}
	mustWrite(t, filepath.Join(spec.InputsDir, "repo", "go.mod"), []byte("module repo\n"))
	for d := range dirs {
		for f := range files {
			p := "repo/pkg" + strconv.Itoa(d) + "/file" + strconv.Itoa(f) + ".go"
			mustWrite(t, filepath.Join(spec.InputsDir, filepath.FromSlash(p)), []byte("package x // needle\n"))
			entries = append(entries, InputEntry{Path: p, Type: "text", Bytes: 20, TextBytes: 20})
		}
	}
	writeIndex(t, spec, entries)
	return spec
}

// TestASearchOfManyInputsChecksEachFileOnce: listing the inputs a search
// reads costs one Lstat a file and a folder, and grep's glob is applied
// before anything is checked, so a grep that names one file checks it
// alone.
func TestASearchOfManyInputsChecksEachFileOnce(t *testing.T) {
	spec := manyInputsSpec(t, 30, 10)
	s := searchServer(t, spec, "/bin/true")
	var lstats, evals *int
	s.fsCalls, lstats, evals = countingCalls()
	if got, isErr := s.toolSearchInputs(rawArgs(t, map[string]any{"query": "needle", "maxResults": 1})); isErr || !strings.Contains(got, "299 more matching lines") {
		t.Fatalf("search_inputs: (%q, %v)", got, isErr)
	}
	// 301 files, 30 folders and repo.
	if *lstats != 332 || *evals != 1 {
		t.Errorf("search_inputs: Lstat %d times and EvalSymlinks %d times, want 332 and 1", *lstats, *evals)
	}
	*lstats, *evals = 0, 0
	if _, isErr := grepCall(t, s, map[string]any{"pattern": "needle", "path": spec.InputsDir}); isErr {
		t.Fatal("grep failed")
	}
	if *lstats != 332 || *evals != 1 {
		t.Errorf("grep: Lstat %d times and EvalSymlinks %d times, want 332 and 1", *lstats, *evals)
	}
	*lstats, *evals = 0, 0
	if _, isErr := grepCall(t, s, map[string]any{"pattern": "module", "path": spec.InputsDir + "/repo", "glob": "go.mod"}); isErr {
		t.Fatal("grep failed")
	}
	// The file and its folder.
	if *lstats != 2 || *evals != 1 {
		t.Errorf("a grep of one file by glob: Lstat %d times and EvalSymlinks %d times, want 2 and 1", *lstats, *evals)
	}
}

// TestASlowSearchAnswersInPartBeforeItsLimit: where every metadata call
// is slow, grep and search_inputs stop listing at their limit and answer
// what they reached, saying so, rather than outlasting the harness.
func TestASlowSearchAnswersInPartBeforeItsLimit(t *testing.T) {
	spec := manyInputsSpec(t, 30, 10)
	s := searchServer(t, spec, realRipgrep(t))
	s.searchTimeout = 300 * time.Millisecond
	lstat := s.fsCalls.lstat
	s.fsCalls.lstat = func(p string) (os.FileInfo, error) { time.Sleep(5 * time.Millisecond); return lstat(p) }

	start := time.Now()
	got, isErr := s.toolSearchInputs(rawArgs(t, map[string]any{"query": "needle", "maxResults": 1}))
	if isErr || !strings.HasPrefix(got, "repo/pkg0/file0.go:1:") || !strings.Contains(got, "stopped at its 300ms limit") {
		t.Errorf("search_inputs: (%q, %v)", got, isErr)
	}
	got, isErr = grepCall(t, s, map[string]any{"pattern": "needle", "path": spec.InputsDir, "maxResults": 1})
	if isErr || !strings.HasPrefix(got, spec.InputsDir+"/repo/pkg0/file0.go\n") || !strings.Contains(got, "stopped listing files at its 300ms limit") {
		t.Errorf("grep: (%q, %v)", got, isErr)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("the two searches took %s", took)
	}
	s.searchTimeout = time.Nanosecond
	if got, isErr := grepCall(t, s, map[string]any{"pattern": "needle", "path": spec.InputsDir}); isErr || !strings.Contains(got, "stopped at its 1ns limit; narrow path or glob") {
		t.Errorf("a grep that listed nothing in time: (%q, %v)", got, isErr)
	}
}

// TestAnAnswerIsInPathOrderWhateverRipgrepsOrder: ripgrep searching on
// several threads writes files in any order; every answer comes back by
// path, element by element ("a/b" before "a.b"), each file's lines kept
// together and in their order.
func TestAnAnswerIsInPathOrderWhateverRipgrepsOrder(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "rg")
	ev := func(typ, p string, n int, text string) string {
		b, _ := json.Marshal(map[string]any{"type": typ, "data": map[string]any{
			"path": map[string]any{"text": p}, "lines": map[string]any{"text": text + "\n"}, "line_number": n,
			"submatches": []map[string]any{{"start": 0}},
		}})
		return string(b)
	}
	jsonOut := strings.Join([]string{
		ev("match", "./z.md", 1, "z one"),
		ev("match", "./a.b", 4, "dot"),
		ev("match", "./a/b", 2, "slash two"), ev("match", "./a/b", 9, "slash nine"),
		ev("match", "./m.md", 3, "m"),
	}, "\n") + "\n"
	mustWrite(t, filepath.Join(dir, "json"), []byte(jsonOut))
	script := "#!/bin/sh\nfor a in \"$@\"; do case $a in\n" +
		"--json) exec cat " + filepath.Join(dir, "json") + ";;\n" +
		"--count) printf './z.md\\0001\\n./a.b\\0001\\n./a/b\\0002\\n'; exit 0;;\n" +
		"--files-with-matches|--files) printf './z.md\\000./a.b\\000./a/b\\000./m.md\\000'; exit 0;;\n" +
		"esac; done\nexit 2\n"
	mustWrite(t, fake, []byte(script))
	if err := os.Chmod(fake, 0o755); err != nil {
		t.Fatal(err)
	}
	s := searchServer(t, scratchSpec(t), fake)
	d := s.spec.ScratchDir
	if got, _ := grepCall(t, s, map[string]any{"pattern": "x", "path": d}); got != strings.Join([]string{d + "/a/b", d + "/a.b", d + "/m.md", d + "/z.md"}, "\n") {
		t.Errorf("files: %q", got)
	}
	if got, _ := grepCall(t, s, map[string]any{"pattern": "x", "path": d, "output": "count"}); got != d+"/a/b: 2\n"+d+"/a.b: 1\n"+d+"/z.md: 1" {
		t.Errorf("count: %q", got)
	}
	want := strings.Join([]string{d + "/a/b:2: slash two", d + "/a/b:9: slash nine", d + "/a.b:4: dot", d + "/m.md:3: m", d + "/z.md:1: z one"}, "\n")
	if got, _ := grepCall(t, s, map[string]any{"pattern": "x", "path": d, "output": "content"}); got != want {
		t.Errorf("content:\n got %q\nwant %q", got, want)
	}
	if got, _ := s.toolGlob(rawArgs(t, map[string]any{"pattern": "*", "path": d})); got != strings.Join([]string{d + "/a/b", d + "/a.b", d + "/m.md", d + "/z.md"}, "\n") {
		t.Errorf("glob: %q", got)
	}
}

// TestPagesOfAThreadedSearchFitTogether: with ripgrep searching many
// files at once, the pages an offset reads are the one answer in path
// order, cut in turn.
func TestPagesOfAThreadedSearchFitTogether(t *testing.T) {
	s := searchServer(t, scratchSpec(t), realRipgrep(t))
	d := s.spec.ScratchDir
	var want []string
	for i := range 120 {
		name := filepath.Join(d, "dir"+strconv.Itoa(i%7), "f"+strconv.Itoa(i)+".txt")
		mustWrite(t, name, []byte("zero\nneedle "+strconv.Itoa(i)+"\n"))
		want = append(want, name+":2: needle "+strconv.Itoa(i))
	}
	slices.SortFunc(want, func(a, b string) int {
		pa, _, _ := strings.Cut(a, ":")
		pb, _, _ := strings.Cut(b, ":")
		return pathCompare(pa, pb)
	})
	var got []string
	for offset := 0; offset < len(want); offset += 50 {
		page, isErr := grepCall(t, s, map[string]any{"pattern": "needle", "path": d, "output": "content", "maxResults": 50, "offset": offset})
		if isErr {
			t.Fatalf("offset %d: %q", offset, page)
		}
		for _, line := range strings.Split(page, "\n") {
			if !strings.HasPrefix(line, "[results") {
				got = append(got, line)
			}
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("the pages:\n got %q\nwant %q", got, want)
	}
}
