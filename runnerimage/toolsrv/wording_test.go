package toolsrv

import (
	"context"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/runnerimage/webscan"
)

// A parameter renamed so every search tool names a count alike is still
// read by its first name, and the new name wins when a call sends both:
// a model that learned the old name keeps working.
func TestARenamedParameterKeepsItsOldName(t *testing.T) {
	t.Run("knowledge_search's limit, now maxResults", func(t *testing.T) {
		s := newTestServer(t, knowledgeSpec(t))
		search := func(args map[string]any) string {
			args["query"] = "bucket"
			text, isErr := s.callTool(s.tools[ToolKnowledgeSearch], rawArgs(t, args))
			if isErr {
				t.Fatalf("%v: %s", args, text)
			}
			return text
		}
		one, all := search(map[string]any{"maxResults": 1}), search(map[string]any{})
		if one == all {
			t.Fatalf("maxResults 1 answered as the default:\n%s", one)
		}
		if old := search(map[string]any{"limit": 1}); old != one {
			t.Errorf("limit 1 answered\n%s\nnot as maxResults 1\n%s", old, one)
		}
		if both := search(map[string]any{"maxResults": 1, "limit": 20}); both != one {
			t.Errorf("maxResults 1 beside limit 20 answered\n%s", both)
		}
	})
	t.Run("web_search's count, now maxResults", func(t *testing.T) {
		s, _ := webServer(t, &fakeScanner{verdict: passAll}, nil)
		s.spec.Web.Search = "fixed"
		asked := &countedSearch{}
		s.webState.searcher = asked
		for _, c := range []struct {
			args map[string]any
			want int
		}{
			{map[string]any{"maxResults": 4}, 4},
			{map[string]any{"count": 3}, 3},
			{map[string]any{"maxResults": 4, "count": 3}, 4},
		} {
			c.args["query"] = "how to"
			if text, isErr := s.toolWebSearch(rawArgs(t, c.args)); isErr {
				t.Fatalf("%v: %s", c.args, text)
			}
			if asked.n != c.want {
				t.Errorf("%v asked the search for %d results, want %d", c.args, asked.n, c.want)
			}
		}
	})
}

// countedSearch answers nothing and keeps how many results it was asked
// for.
type countedSearch struct{ n int }

func (*countedSearch) Name() string { return "fixed" }
func (c *countedSearch) Search(_ context.Context, _ string, n int) ([]webscan.Hit, error) {
	c.n = n
	return nil, nil
}

// A word search points to grep for a regular expression only where the run
// has grep.
func TestAWordSearchPointsToGrepOnlyWhereItIsGranted(t *testing.T) {
	for _, withGrep := range []bool{false, true} {
		spec := baseSpec(t)
		spec.ScratchDir, spec.InputsDir, spec.InputsTextDir = t.TempDir(), t.TempDir(), t.TempDir()
		spec.Search.Enabled = withGrep
		s := newTestServer(t, spec)
		if got := s.tools[ToolGrep].name != ""; got != withGrep {
			t.Fatalf("grep granted: %v, want %v", got, withGrep)
		}
		for _, name := range []string{ToolScratchSearch, ToolSearchInputs} {
			d, ok := s.tools[name]
			if !ok {
				t.Fatalf("%s not granted", name)
			}
			if got := strings.Contains(d.description, "use grep"); got != withGrep {
				t.Errorf("with grep %v, %s points to it: %v: %s", withGrep, name, got, d.description)
			}
		}
	}
}
