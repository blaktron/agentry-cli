package harness

import (
	"strings"
	"testing"
)

func TestAModelsNameIsWrittenDownOnlyWhenItIsOne(t *testing.T) {
	for _, name := range []string{
		"", "claude-sonnet-5-5-20260101", "gpt-5.2", "models/gemini-3-pro", "accounts/acme/models/qwen3.6:35b@main",
		strings.Repeat("m", maxModelName),
	} {
		if got := modelName(name); got != name {
			t.Errorf("the name %q is written as %q", name, got)
		}
	}
	for _, text := range []string{
		strings.Repeat("m", maxModelName+1), "a model", "model\nnext line", "model\x00", "mod\u00e8le", "model\x7f", " model",
	} {
		if got := modelName(text); got != "" {
			t.Errorf("%q is written down as a model's name: %q", text, got)
		}
	}
}
