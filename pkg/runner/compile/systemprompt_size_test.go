package compile

import (
	"strings"
	"testing"

	"github.com/blaktron/agentry/pkg/manifest"

	"github.com/blaktron/agentry-cli/pkg/runner/policy"
)

// systemPromptCeilings is the most bytes the System Prompt may take in each
// golden plan, the QuickAgent's own instruction not counted. The prompt is
// sent with every request of every run, so a passage added to it is paid for
// by tightening another: raise a ceiling only with that trade made in the
// same change.
var systemPromptCeilings = map[string]int{
	"puretext":             13768,
	"fullcaps":             14475,
	"fullcaps-interactive": 14475,
	"fullcaps-runsc":       14475,
}

func TestEachGoldenPlansSystemPromptStaysUnderItsCeiling(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		mode manifest.Mode
		pol  func(*policy.Policy)
	}{
		{"puretext", pureTextYAML, manifest.ModeAutonomous, nil},
		{"fullcaps", fullCapsYAML, manifest.ModeAutonomous, nil},
		{"fullcaps-interactive", fullCapsYAML, manifest.ModeInteractive, nil},
		{"fullcaps-runsc", fullCapsYAML, manifest.ModeAutonomous, func(p *policy.Policy) { p.Docker.Runtime = "runsc" }},
	}
	if len(cases) != len(systemPromptCeilings) {
		t.Fatalf("%d plans measured, %d ceilings", len(cases), len(systemPromptCeilings))
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ceiling, ok := systemPromptCeilings[tc.name]
			if !ok {
				t.Fatalf("no ceiling for %s", tc.name)
			}
			m := parseManifest(t, tc.yaml)
			_, planDir := compileFixtureModeWith(t, m, workspaceFor(t, m, nil), tc.mode, tc.pol)
			text := renderedInstruction(t, planDir, "")
			prompt, _, found := strings.Cut(text, instructionHeading)
			if !found {
				t.Fatal("the instruction's heading is missing")
			}
			if n := len(prompt); n > ceiling {
				t.Fatalf("the System Prompt is %d bytes, over its ceiling of %d by %d", n, ceiling, n-ceiling)
			}
			t.Logf("%d of %d bytes", len(prompt), ceiling)
		})
	}
}

// The knowledge section's steps follow its paragraph after one blank line,
// whether or not the run may search a pack with grep.
func TestTheKnowledgeStepsFollowOneBlankLine(t *testing.T) {
	for _, search := range []bool{false, true} {
		s := knowledgeSection(search)
		if !strings.Contains(s, "your instruction.\n\nHow to read a pack:") || strings.Contains(s, "\n\n\nHow to read a pack:") {
			t.Errorf("search %t: %q", search, s[:strings.Index(s, "How to read")+20])
		}
	}
}
