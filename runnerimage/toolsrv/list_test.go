package toolsrv

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// TestAReadToolTakesAListOfPaths: each of the read tools answers a list of
// one or several paths with each file under its own heading, as the single
// path would be read.
func TestAReadToolTakesAListOfPaths(t *testing.T) {
	spec := scratchSpec(t)
	spec.InputsDir = t.TempDir()
	spec.FSRead = Access{Enabled: true}
	for _, dir := range []string{spec.WorkspaceDir, spec.ScratchDir, spec.InputsDir} {
		mustWrite(t, filepath.Join(dir, "a.txt"), []byte("alpha"))
		mustWrite(t, filepath.Join(dir, "notes", "b.txt"), []byte("beta"))
	}
	s := newTestServer(t, spec)
	for _, tool := range []string{ToolFSRead, ToolScratchRead, ToolReadInput} {
		d := s.tools[tool]
		got, isErr := s.callTool(d, rawArgs(t, map[string]any{"paths": []string{"a.txt"}}))
		if want := "## path \"a.txt\"\nalpha"; isErr || got != want {
			t.Errorf("%s, a list of one: (%q, %v), want %q", tool, got, isErr, want)
		}
		got, isErr = s.callTool(d, rawArgs(t, map[string]any{"paths": []string{"notes/b.txt", "a.txt"}, "fresh": true}))
		if want := "## path \"notes/b.txt\"\nbeta\n\n## path \"a.txt\"\nalpha"; isErr || got != want {
			t.Errorf("%s, a list of two: (%q, %v), want %q", tool, got, isErr, want)
		}
		// The single path still works, and its answer has no heading.
		if got, isErr := s.callTool(d, rawArgs(t, map[string]any{"path": "a.txt", "fresh": true})); isErr || got != "alpha" {
			t.Errorf("%s, the single path: (%q, %v)", tool, got, isErr)
		}
	}
}

// TestAnItemThatFailsIsThatPartsError: a missing file among good ones is
// answered in its own part, with the help a single call gets, and the call
// as a whole fails only when every item does. An item outside what the run
// may read is refused on its own.
func TestAnItemThatFailsIsThatPartsError(t *testing.T) {
	spec := inputsSpec(t)
	mustWrite(t, filepath.Join(spec.InputsDir, "a.txt"), []byte("alpha"))
	mustWrite(t, filepath.Join(spec.InputsDir, "docs", "readme.md"), []byte("hello"))
	s := newTestServer(t, spec)
	d := s.tools[ToolReadInput]

	got, isErr := s.callTool(d, rawArgs(t, map[string]any{"paths": []string{"a.txt", "readme.md", "../outside.txt"}}))
	parts := strings.Split(got, "\n\n## ")
	if isErr || len(parts) != 3 || parts[0] != "## path \"a.txt\"\nalpha" {
		t.Fatalf("(%q, %v)", got, isErr)
	}
	near, _ := s.callTool(d, rawArgs(t, map[string]any{"path": "readme.md"}))
	if !strings.HasPrefix(parts[1], "path \"readme.md\" (failed)\n") || !strings.HasSuffix(parts[1], "\n"+near) || !strings.Contains(near, "docs/readme.md") {
		t.Errorf("the missing file's part %q, alone %q", parts[1], near)
	}
	outside, _ := s.callTool(d, rawArgs(t, map[string]any{"path": "../outside.txt"}))
	if !strings.HasPrefix(parts[2], "path \"../outside.txt\" (failed)\n") || !strings.HasSuffix(parts[2], "\n"+outside) {
		t.Errorf("the item outside the inputs %q, alone %q", parts[2], outside)
	}

	if got, isErr := s.callTool(d, rawArgs(t, map[string]any{"paths": []string{"nope.txt", "../x"}})); !isErr || strings.Count(got, "(failed)") != 2 {
		t.Errorf("every item failing: (%q, %v)", got, isErr)
	}
}

// TestAListIsAskedForOnce: a list and its single argument together, an
// empty list, a list too long or not of text, are refused with what to do.
func TestAListIsAskedForOnce(t *testing.T) {
	spec := baseSpec(t)
	spec.FSRead = Access{Enabled: true}
	mustWrite(t, filepath.Join(spec.WorkspaceDir, "a.txt"), []byte("alpha"))
	s := newTestServer(t, spec)
	d := s.tools[ToolFSRead]
	eleven := make([]string, listMost+1)
	for i := range eleven {
		eleven[i] = "a.txt"
	}
	for _, tc := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"path": "a.txt", "paths": []string{"a.txt"}}, "fs_read: give path or paths, not both: path for one, paths for several"},
		{map[string]any{"paths": []string{}}, "fs_read: paths is empty: give at least one, or path for one"},
		{map[string]any{"paths": eleven}, "fs_read: paths holds 11 items, and a call takes at most 10: ask for the rest in another call"},
		{map[string]any{"paths": "a.txt"}, "fs_read: paths must be a list of strings"},
		{map[string]any{"paths": map[string]any{"a.txt": 1}}, "fs_read: paths must be a list of strings"},
		{map[string]any{"Paths": []string{"a.txt"}, "PATHS": []string{"a.txt"}}, "fs_read: give paths once"},
		{map[string]any{"Path": "a.txt", "paths": []string{"a.txt"}}, "fs_read: give path or paths, not both: path for one, paths for several"},
	} {
		if got, isErr := s.callTool(d, rawArgs(t, tc.args)); !isErr || got != tc.want {
			t.Errorf("%v: (%q, %v), want %q", tc.args, got, isErr, tc.want)
		}
	}
	// A list given as null is no list: the single argument answers.
	if got, isErr := s.callTool(d, json.RawMessage(`{"path":"a.txt","paths":null}`)); isErr || got != "alpha" {
		t.Errorf("a null list: (%q, %v)", got, isErr)
	}
}

// TestAListPastTheResultsSizeSaysWhatItLeftOut: each item read gets its
// share of the result, as a page that says where to go on, and the items
// with no room are named, with how to ask for them.
func TestAListPastTheResultsSizeSaysWhatItLeftOut(t *testing.T) {
	spec := baseSpec(t)
	spec.FSRead = Access{Enabled: true}
	spec.Limits.MaxResultBytes = 12 << 10
	var paths []string
	for i := range 5 {
		p := fmt.Sprintf("f%d.txt", i)
		mustWrite(t, filepath.Join(spec.WorkspaceDir, p), []byte(strings.Repeat("x", 8<<10)))
		paths = append(paths, p)
	}
	s := newTestServer(t, spec)
	got, isErr := s.callTool(s.tools[ToolFSRead], rawArgs(t, map[string]any{"paths": paths}))
	if isErr || int64(len(got)) > spec.Limits.MaxResultBytes {
		t.Fatalf("(%d bytes, %v)", len(got), isErr)
	}
	if n := strings.Count(got, "## path "); n != 2 || strings.Count(got, "continue with offset") != 2 {
		t.Errorf("%d items read, want 2 each as a page:\n%s", n, got)
	}
	if !strings.HasSuffix(got, "\n\n[Not read to keep the result within its size: \"f2.txt\", \"f3.txt\", \"f4.txt\". Ask for them in another call.]") {
		t.Errorf("the answer ends: %q", got[max(0, len(got)-200):])
	}

	// Long names take their headings' room from the items' shares, so the
	// answer still ends with what it left out.
	paths = nil
	for i := range 5 {
		p := fmt.Sprintf("%d%s.txt", i, strings.Repeat("n", 195))
		mustWrite(t, filepath.Join(spec.WorkspaceDir, p), []byte(strings.Repeat("x", 8<<10)))
		paths = append(paths, p)
	}
	got, _ = s.callTool(s.tools[ToolFSRead], rawArgs(t, map[string]any{"paths": paths}))
	if int64(len(got)) > spec.Limits.MaxResultBytes || !strings.HasSuffix(got, ". Ask for them in another call.]") || strings.Count(got, "## path ") != 1 {
		t.Errorf("with long names, %d bytes ending %q", len(got), got[max(0, len(got)-120):])
	}
}

// TestEachItemIsCountedAsACallOfItsOwn: the repeat notice and the re-read
// stub answer each item as they would the same call made alone.
func TestEachItemIsCountedAsACallOfItsOwn(t *testing.T) {
	spec := baseSpec(t)
	spec.FSRead = Access{Enabled: true}
	mustWrite(t, filepath.Join(spec.WorkspaceDir, "a.txt"), []byte("alpha"))
	mustWrite(t, filepath.Join(spec.WorkspaceDir, "b.txt"), []byte("beta"))
	s := newTestServer(t, spec)
	d := s.tools[ToolFSRead]

	// a.txt is read alone first: in the list it is unchanged, b.txt is new.
	if got, _ := s.callTool(d, rawArgs(t, map[string]any{"path": "a.txt"})); got != "alpha" {
		t.Fatalf("the first read: %q", got)
	}
	got, _ := s.callTool(d, rawArgs(t, map[string]any{"paths": []string{"a.txt", "b.txt"}}))
	if want := "## path \"a.txt\"\n" + RereadStub + "\n\n## path \"b.txt\"\nbeta"; got != want {
		t.Errorf("the list after a single read:\n got %q\nwant %q", got, want)
	}
	// The third read of a.txt is pointed out, in its own part.
	got, _ = s.callTool(d, rawArgs(t, map[string]any{"paths": []string{"b.txt", "a.txt"}}))
	parts := strings.Split(got, "\n\n## ")
	if len(parts) != 2 || strings.Contains(parts[0], "Note: this is call") || !strings.Contains(parts[1], RereadStub+"\n\nNote: this is call 3 with these arguments") {
		t.Errorf("the third read:\n%s", got)
	}
}

// TestAFetchedListPassesTheNetworkRulesItemByItem: each URL is fetched as
// url would be, a host the run may not reach is refused on its own, and
// saveTo, which saves one response, takes url alone.
func TestAFetchedListPassesTheNetworkRulesItemByItem(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("page " + r.URL.Path))
	}))
	t.Cleanup(srv.Close)
	spec := fetchSpecFor(t, srv)
	spec.ScratchDir = t.TempDir()
	s := newTestServer(t, spec)
	d := s.tools[ToolFetch]

	got, isErr := s.callTool(d, rawArgs(t, map[string]any{"urls": []string{srv.URL + "/one", "https://elsewhere.example/two"}}))
	parts := strings.Split(got, "\n\n## ")
	if isErr || len(parts) != 2 || !strings.HasPrefix(parts[0], fmt.Sprintf("## url %q\nHTTP 200 OK", srv.URL+"/one")) || !strings.HasSuffix(parts[0], "page /one") {
		t.Fatalf("(%q, %v)", got, isErr)
	}
	single, _ := s.callTool(d, rawArgs(t, map[string]any{"url": "https://elsewhere.example/two"}))
	if !strings.HasPrefix(parts[1], "url \"https://elsewhere.example/two\" (failed)\n") || !strings.HasSuffix(parts[1], "\n"+single) {
		t.Errorf("the host the run may not reach: %q, alone %q", parts[1], single)
	}
	for _, args := range []map[string]any{
		{"urls": []string{srv.URL + "/one"}, "saveTo": "one.txt"},
		{"urls": []string{srv.URL + "/one"}, "SaveTo": "one.txt"},
	} {
		if got, isErr := s.callTool(d, rawArgs(t, args)); !isErr || got != "fetch: saveTo saves one response: give url with it, not urls" {
			t.Errorf("%v: (%q, %v)", args, got, isErr)
		}
	}
	// A list is for reading: a write is made to one address at a time.
	for _, method := range []string{"POST", "delete"} {
		if got, isErr := s.callTool(d, rawArgs(t, map[string]any{"urls": []string{srv.URL + "/one"}, "Method": method})); !isErr || got != "fetch: urls are fetched with GET or HEAD only: give url for another method" {
			t.Errorf("%s: (%q, %v)", method, got, isErr)
		}
	}
	for _, method := range []string{"head", ""} {
		if got, isErr := s.callTool(d, rawArgs(t, map[string]any{"urls": []string{srv.URL + "/two"}, "method": method})); isErr || !strings.HasPrefix(got, "## url ") {
			t.Errorf("method %q: (%q, %v)", method, got, isErr)
		}
	}
	// Arguments sent as one JSON string are read as the tool reads them.
	wrapped, _ := json.Marshal(`{"urls":["` + srv.URL + `/three"]}`)
	if got, isErr := s.callTool(d, wrapped); isErr || !strings.HasSuffix(got, "page /three") {
		t.Errorf("arguments as a string: (%q, %v)", got, isErr)
	}
}

// TestGrepTakesAListOfPatterns: each pattern is searched for as pattern
// would be, under its own heading.
func TestGrepTakesAListOfPatterns(t *testing.T) {
	s := searchServer(t, scratchSpec(t), realRipgrep(t))
	d := s.spec.ScratchDir
	mustWrite(t, filepath.Join(d, "a.md"), []byte("Invoice 7\nreceipt 9\n"))
	mustWrite(t, filepath.Join(d, "b.md"), []byte("nothing here\n"))
	got, isErr := s.callTool(s.tools[ToolGrep], rawArgs(t, map[string]any{"patterns": []string{"Invoice", "receipt"}, "path": d, "output": "content"}))
	want := fmt.Sprintf("## pattern \"Invoice\"\n%[1]s/a.md:1: Invoice 7\n\n## pattern \"receipt\"\n%[1]s/a.md:2: receipt 9", d)
	if isErr || got != want {
		t.Errorf("(%q, %v)\nwant %q", got, isErr, want)
	}
}

// TestTheListsCostTheToolDefinitionsLittle: each list adds at most
// listSchemaMost bytes to its tool's definition, and is the only change.
func TestTheListsCostTheToolDefinitionsLittle(t *testing.T) {
	const listSchemaMost = 170
	spec := scratchSpec(t)
	spec.InputsDir = t.TempDir()
	spec.FSRead = Access{Enabled: true}
	spec.Search.Enabled = true
	spec.Fetch = Fetch{Enabled: true, Hosts: []string{"example.com"}}
	s := newTestServer(t, spec)
	for name, l := range listTools {
		d, ok := s.tools[name]
		if !ok {
			t.Fatalf("%s is not granted", name)
		}
		with, err := json.Marshal(d.schema)
		if err != nil {
			t.Fatal(err)
		}
		var without map[string]any
		if err := json.Unmarshal(with, &without); err != nil {
			t.Fatal(err)
		}
		props := without["properties"].(map[string]any)
		if _, ok := props[l.list]; !ok {
			t.Errorf("%s has no %s", name, l.list)
		}
		delete(props, l.list)
		req, _ := without["required"].([]any)
		without["required"] = append(req, l.single)
		base, err := json.Marshal(without)
		if err != nil {
			t.Fatal(err)
		}
		if grew := len(with) - len(base); grew > listSchemaMost {
			t.Errorf("%s's definition grew %d bytes, more than %d", name, grew, listSchemaMost)
		}
		if strings.Contains(d.description, l.list) {
			t.Errorf("%s's description names %s: the schema says it", name, l.list)
		}
	}
}

// TestAGrepListOverTheInputsIsThePersonsInput: each pattern searched in the
// inputs answers with the person's input, so the list's answer is too.
func TestAGrepListOverTheInputsIsThePersonsInput(t *testing.T) {
	spec := inputsSpec(t)
	mustWrite(t, filepath.Join(spec.InputsDir, "a.md"), []byte("Invoice 7\nreceipt 9\n"))
	s := searchServer(t, spec, realRipgrep(t))
	got, isErr := s.callTool(s.tools[ToolGrep], rawArgs(t, map[string]any{"patterns": []string{"Invoice", "receipt"}, "path": spec.InputsDir, "output": "content"}))
	if isErr || strings.Count(got, "## pattern ") != 2 || !s.callPersonsInput || s.callNotInput {
		t.Errorf("(%q, %v), the person's input %v, more than it %v", got, isErr, s.callPersonsInput, s.callNotInput)
	}
}
