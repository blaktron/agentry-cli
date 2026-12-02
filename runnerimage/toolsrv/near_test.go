package toolsrv

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// nearSpec is a run with inputs under a first folder, a scratch folder and
// a workspace it may read, each with a file.
func nearSpec(t *testing.T) *Spec {
	t.Helper()
	spec := inputsSpec(t)
	spec.ScratchDir = t.TempDir()
	spec.InputsTextDir = t.TempDir() // no index in it: each input is its own text
	spec.FSRead = Access{Enabled: true}
	mustWrite(t, filepath.Join(spec.InputsDir, "intake.json"), []byte(`{"mode":"package"}`))
	mustWrite(t, filepath.Join(spec.InputsDir, "repository", "src", "app.py"), []byte("import os\nprint(os.name)\n"))
	mustWrite(t, filepath.Join(spec.InputsDir, "repository", "src", "util", "paths.py"), []byte("ROOT = '/'\n"))
	mustWrite(t, filepath.Join(spec.InputsDir, "repository", "tests", "app.py"), []byte("import app\n"))
	mustWrite(t, filepath.Join(spec.ScratchDir, "checklist.md"), []byte("- one\n"))
	mustWrite(t, filepath.Join(spec.ScratchDir, "osv", "vulns", "GHSA-aaaa.json"), []byte("{}"))
	mustWrite(t, filepath.Join(spec.ScratchDir, "osv", "vulns", "GHSA-bbbb.json"), []byte("{}"))
	mustWrite(t, filepath.Join(spec.ScratchDir, "osv", "ids.md"), []byte("GHSA-aaaa\n"))
	mustWrite(t, filepath.Join(spec.WorkspaceDir, "notes.txt"), []byte("notes\n"))
	return spec
}

// TestNearPathsRanksTheLongestSharedEndingFirst: a path without its first
// folders, one whose first folder has another name, and a bare file name
// each find the paths that end as they do.
func TestNearPathsRanksTheLongestSharedEndingFirst(t *testing.T) {
	all := []string{
		"intake.json",
		"repository/src/app.py",
		"repository/src/util/paths.py",
		"repository/tests/app.py",
		"repository/tests/deep/down/app.py",
	}
	for _, c := range []struct {
		want string
		near []string
	}{
		{"src/app.py", []string{"repository/src/app.py", "repository/tests/app.py", "repository/tests/deep/down/app.py"}},
		{"repository_url/src/app.py", []string{"repository/src/app.py", "repository/tests/app.py", "repository/tests/deep/down/app.py"}},
		{"paths.py", []string{"repository/src/util/paths.py"}},
		{"src", []string{"repository/src/"}},
		{"elsewhere/util", []string{"repository/src/util/"}},
		{"repository/src/app.py", []string{"repository/tests/app.py", "repository/tests/deep/down/app.py"}},
		{"nothing/like/it.txt", nil},
		{".", nil},
	} {
		if got := nearPaths(all, c.want, nearPathCount); !slices.Equal(got, c.near) {
			t.Errorf("nearPaths(%q) = %q, want %q", c.want, got, c.near)
		}
	}
}

// TestAPathGivenWithItsFolderInFrontIsThePathBeneathIt: the search tools
// and the System Prompt show each folder by its full path, and a tool of
// the folder takes a path written that way.
func TestAPathGivenWithItsFolderInFrontIsThePathBeneathIt(t *testing.T) {
	spec := nearSpec(t)
	s := newTestServer(t, spec)
	for _, c := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{ToolScratchRead, map[string]any{"path": spec.ScratchDir + "/checklist.md"}, "- one"},
		{ToolScratchList, map[string]any{"path": spec.ScratchDir + "/osv"}, "ids.md"},
		{ToolScratchList, map[string]any{"path": spec.ScratchDir}, "checklist.md"},
		{ToolScratchSearch, map[string]any{"query": "ghsa", "path": spec.ScratchDir + "/osv/ids.md"}, "osv/ids.md:1"},
		{ToolScratchWrite, map[string]any{"path": spec.ScratchDir + "/new.md", "content": "x"}, "wrote 1 bytes to scratch new.md"},
		{ToolReadInput, map[string]any{"path": spec.InputsDir + "/repository/src/app.py"}, "import os"},
		{ToolListInputs, map[string]any{"path": spec.InputsDir + "/repository/src"}, "app.py"},
		{ToolSearchInputs, map[string]any{"query": "import", "path": spec.InputsDir + "/repository/src"}, "repository/src/app.py:1"},
	} {
		got, isErr := s.callTool(s.tools[c.tool], rawArgs(t, c.args))
		if isErr || !strings.Contains(got, c.want) {
			t.Errorf("%s %v = (%q, %v), want %q", c.tool, c.args, got, isErr, c.want)
		}
	}
	// Any other absolute path is refused as before, and so is a climb out
	// of the folder written after its name.
	for _, p := range []string{"/etc/passwd", spec.ScratchDir + "/../outside.txt", spec.ScratchDir + "x/checklist.md"} {
		if got, isErr := s.callTool(s.tools[ToolScratchRead], rawArgs(t, map[string]any{"path": p})); !isErr {
			t.Errorf("scratch_read %q = %q, want a refusal", p, got)
		}
	}
}

// TestAPathInAnotherFolderNamesTheToolThatReadsIt: a scratch path given to
// an input tool, or the other way about, is answered with the call that
// reads it.
func TestAPathInAnotherFolderNamesTheToolThatReadsIt(t *testing.T) {
	spec := nearSpec(t)
	s := newTestServer(t, spec)
	got, isErr := s.callTool(s.tools[ToolReadInput], rawArgs(t, map[string]any{"path": spec.ScratchDir + "/checklist.md"}))
	if !isErr || !strings.Contains(got, "the scratch folder") || !strings.Contains(got, ToolScratchRead) || !strings.Contains(got, `"checklist.md"`) {
		t.Errorf("read_input of a scratch path = (%q, %v)", got, isErr)
	}
	got, isErr = s.callTool(s.tools[ToolScratchRead], rawArgs(t, map[string]any{"path": spec.InputsDir + "/intake.json"}))
	if !isErr || !strings.Contains(got, "the inputs") || !strings.Contains(got, ToolReadInput) || !strings.Contains(got, `"intake.json"`) {
		t.Errorf("scratch_read of an input's path = (%q, %v)", got, isErr)
	}
	got, isErr = s.callTool(s.tools[ToolScratchRead], rawArgs(t, map[string]any{"path": spec.WorkspaceDir + "/notes.txt"}))
	if !isErr || !strings.Contains(got, "the workspace") || !strings.Contains(got, ToolFSRead) {
		t.Errorf("scratch_read of a workspace path = (%q, %v)", got, isErr)
	}
}

// TestAnInputThatIsNotThereIsAnsweredWithTheNearest: with an index of the
// inputs and without one, each input tool names the inputs a path that
// names none may have meant.
func TestAnInputThatIsNotThereIsAnsweredWithTheNearest(t *testing.T) {
	for _, indexed := range []bool{false, true} {
		t.Run(fmt.Sprintf("indexed=%v", indexed), func(t *testing.T) {
			spec := nearSpec(t)
			if indexed {
				writeIndex(t, spec, []InputEntry{
					{Path: "intake.json", Type: "text", Bytes: 18, TextBytes: 18},
					{Path: "repository/src/app.py", Type: "text", Bytes: 25, TextBytes: 25},
					{Path: "repository/src/util/paths.py", Type: "text", Bytes: 11, TextBytes: 11},
					{Path: "repository/tests/app.py", Type: "text", Bytes: 11, TextBytes: 11},
				})
			}
			s := newTestServer(t, spec)
			for _, c := range []struct {
				tool string
				args map[string]any
				want string
			}{
				{ToolReadInput, map[string]any{"path": "src/app.py"}, "repository/src/app.py, repository/tests/app.py"},
				{ToolReadInput, map[string]any{"path": "repository_url/src/util/paths.py"}, "repository/src/util/paths.py"},
				{ToolListInputs, map[string]any{"path": "src"}, "repository/src/"},
				{ToolSearchInputs, map[string]any{"query": "import", "path": "tests/app.py"}, "repository/tests/app.py"},
				{ToolReadInput, map[string]any{"path": "nothing/like/it.txt"}, ToolListInputs + " lists the inputs"},
			} {
				got, isErr := s.callTool(s.tools[c.tool], rawArgs(t, c.args))
				if !isErr || !strings.Contains(got, "no input at") || !strings.Contains(got, c.want) {
					t.Errorf("%s %v = (%q, %v), want %q", c.tool, c.args, got, isErr, c.want)
				}
			}
		})
	}
}

// TestAReportIsNotAnInput: a path under reports/ that names a report the
// run wrote says the input tools do not read it.
func TestAReportIsNotAnInput(t *testing.T) {
	spec := nearSpec(t)
	s := newTestServer(t, spec)
	if got, isErr := s.toolWriteReport(rawArgs(t, map[string]any{"path": "findings.json", "content": "{}"})); isErr {
		t.Fatal(got)
	}
	got, isErr := s.callTool(s.tools[ToolReadInput], rawArgs(t, map[string]any{"path": "reports/findings.json"}))
	if !isErr || !strings.Contains(got, "a report this run wrote") {
		t.Errorf("read_input of a report = (%q, %v)", got, isErr)
	}
	got, isErr = s.callTool(s.tools[ToolReadInput], rawArgs(t, map[string]any{"path": "reports/never-written.json"}))
	if !isErr || strings.Contains(got, "a report this run wrote") {
		t.Errorf("read_input of a report that was never written = (%q, %v)", got, isErr)
	}
}

// TestAScratchPathThatIsNotThereSaysWhatIs: the answer names the deepest
// folder of the path that exists and what it holds, nearest names first.
func TestAScratchPathThatIsNotThereSaysWhatIs(t *testing.T) {
	spec := nearSpec(t)
	for i := 0; i < 8; i++ {
		mustWrite(t, filepath.Join(spec.ScratchDir, "osv", "vulns", fmt.Sprintf("PYSEC-%d.json", i)), []byte("{}"))
	}
	s := newTestServer(t, spec)
	for _, c := range []struct {
		tool string
		args map[string]any
		want []string
	}{
		{ToolScratchRead, map[string]any{"path": "osv/vulns/GHSA-cccc.json"}, []string{`"osv/vulns" holds 10 entries`, "the nearest in name: GHSA-aaaa.json, GHSA-bbbb.json"}},
		{ToolScratchRead, map[string]any{"path": "osv/batches/1.json"}, []string{`"osv" holds ids.md, vulns/`}},
		{ToolScratchRead, map[string]any{"path": "checklist.txt"}, []string{"the scratch folder holds checklist.md, osv/"}},
		{ToolScratchList, map[string]any{"path": "osv/vuln"}, []string{`"osv" holds vulns/, ids.md`}},
		{ToolScratchSearch, map[string]any{"query": "x", "path": "osv/id.md"}, []string{`"osv" holds ids.md, vulns/`}},
	} {
		got, isErr := s.callTool(s.tools[c.tool], rawArgs(t, c.args))
		if !isErr {
			t.Errorf("%s %v = %q, want an error", c.tool, c.args, got)
		}
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s %v = %q, want %q", c.tool, c.args, got, w)
			}
		}
	}
	empty := scratchSpec(t)
	got, isErr := newTestServer(t, empty).toolScratchRead(rawArgs(t, map[string]any{"path": "notes.md"}))
	if !isErr || !strings.Contains(got, "the scratch folder is empty") {
		t.Errorf("scratch_read in an empty folder = (%q, %v)", got, isErr)
	}
}

// TestAFileSearchedPieceByPieceIsPointedOut: every fifth search of one
// file with no read of it between says how large the file is and which
// call reads it; a read starts the count again; a search of a folder, or
// of a file too large to read in a few calls, is never counted.
func TestAFileSearchedPieceByPieceIsPointedOut(t *testing.T) {
	spec := nearSpec(t)
	spec.Limits.MaxReadBytes = 1 << 10
	mustWrite(t, filepath.Join(spec.InputsDir, "repository", "medium.txt"), []byte(strings.Repeat("needle line\n", 200)))
	mustWrite(t, filepath.Join(spec.InputsDir, "repository", "large.txt"), []byte(strings.Repeat("needle line\n", 2000)))
	s := newTestServer(t, spec)
	search := func(tool, path string, i int) string {
		t.Helper()
		got, isErr := s.callTool(s.tools[tool], rawArgs(t, map[string]any{"query": fmt.Sprintf("query %d", i), "path": path}))
		if isErr {
			t.Fatalf("%s %s: %s", tool, path, got)
		}
		return got
	}
	app := "repository/src/app.py"
	for i := 1; i <= 11; i++ {
		got := search(ToolSearchInputs, app, i)
		if want := i == 5 || i == 10; hasNotice(got) != want {
			t.Fatalf("search %d of one input: notice = %v, want %v (%q)", i, hasNotice(got), want, got)
		}
		if i == 5 {
			for _, w := range []string{"search 5 of " + spec.InputsDir + "/" + app, "It is 25 bytes", `read_input with path "repository/src/app.py" returns all of it in one call`} {
				if !strings.Contains(got, w) {
					t.Errorf("the notice leaves out %q: %q", w, got)
				}
			}
		}
	}
	// A read of the file starts its count again.
	if got, isErr := s.callTool(s.tools[ToolReadInput], rawArgs(t, map[string]any{"path": app})); isErr {
		t.Fatal(got)
	}
	for i := 12; i <= 15; i++ {
		if got := search(ToolSearchInputs, app, i); hasNotice(got) {
			t.Fatalf("search %d, the fourth since the file was read, carries a notice: %q", i, got)
		}
	}
	// A file of a few reads says how many; a larger one is searched for
	// good reason, and a folder is no one file.
	for i := 1; i <= 5; i++ {
		got := search(ToolSearchInputs, "repository/medium.txt", i)
		if i == 5 && !strings.Contains(got, "reads it in 3 calls") {
			t.Errorf("the fifth search of a file of three reads: %q", got)
		}
		if got := search(ToolSearchInputs, "repository/large.txt", i); hasNotice(got) {
			t.Fatalf("search %d of a large file carries a notice: %q", i, got)
		}
		if got := search(ToolSearchInputs, "repository/src", i); hasNotice(got) {
			t.Fatalf("search %d of a folder carries a notice: %q", i, got)
		}
	}
	// The scratch folder's files are counted the same way.
	for i := 1; i <= 5; i++ {
		got := search(ToolScratchSearch, "osv/ids.md", i)
		if want := i == 5; hasNotice(got) != want {
			t.Fatalf("scratch search %d: notice = %v, want %v (%q)", i, hasNotice(got), want, got)
		}
		if i == 5 && !strings.Contains(got, `scratch_read with path "osv/ids.md"`) {
			t.Errorf("the scratch notice: %q", got)
		}
	}
}

// TestGrepOfOneFileIsCountedWithItsOtherSearches: grep and search_inputs
// of the same input are one count.
func TestGrepOfOneFileIsCountedWithItsOtherSearches(t *testing.T) {
	spec := nearSpec(t)
	s := searchServer(t, spec, realRipgrep(t))
	app := "repository/src/app.py"
	var last string
	for i := 1; i <= 5; i++ {
		args := map[string]any{"query": fmt.Sprintf("q%d", i), "path": app}
		tool := ToolSearchInputs
		if i%2 == 1 {
			tool, args = ToolGrep, map[string]any{"pattern": fmt.Sprintf("p%d", i), "path": spec.InputsDir + "/" + app}
		}
		var isErr bool
		if last, isErr = s.callTool(s.tools[tool], rawArgs(t, args)); isErr {
			t.Fatalf("%s: %s", tool, last)
		}
		if i < 5 && hasNotice(last) {
			t.Fatalf("search %d carries a notice: %q", i, last)
		}
	}
	if !strings.Contains(last, "search 5 of "+spec.InputsDir+"/"+app) {
		t.Errorf("the fifth search, by grep: %q", last)
	}
	for i := 1; i <= 5; i++ {
		last, _ = s.callTool(s.tools[ToolGrep], rawArgs(t, map[string]any{"pattern": fmt.Sprintf("p%d", i), "path": spec.ScratchDir + "/osv/ids.md"}))
	}
	if !strings.Contains(last, `scratch_read with path "osv/ids.md"`) {
		t.Errorf("the fifth grep of a scratch file: %q", last)
	}
}
