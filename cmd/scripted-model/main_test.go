package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBadSettingsStopTheServiceBeforeItListens(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.yaml"), []byte("steps:\n  - text: hi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SCRIPTED_MODEL_TEST_EMPTY", "")
	t.Setenv("SCRIPTED_MODEL_TEST_KEY", "k")
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"-scripts", filepath.Join(dir, "missing")}, "scripts"},
		{[]string{"-scripts", dir, "-key-env", "SCRIPTED_MODEL_TEST_EMPTY"}, "is empty"},
		{[]string{"-scripts", dir, "-upstream", "http://127.0.0.1:1/v1"}, "needs -key-env"},
		{[]string{"-scripts", dir, "-key-env", "SCRIPTED_MODEL_TEST_KEY", "-upstream", "http://127.0.0.1:1/v1", "-upstream-apis", "chat-completions,fax"}, "not a wire API"},
		{[]string{"-scripts", dir, "-key-env", "SCRIPTED_MODEL_TEST_KEY", "-upstream", "http://127.0.0.1:1/v1", "-upstream-apis", "gemini"}, "not a wire API"},
		{[]string{"-scripts", dir, "-key-env", "SCRIPTED_MODEL_TEST_KEY", "-upstream", "http://127.0.0.1:1/v1", "-upstream-key-env", "SCRIPTED_MODEL_TEST_EMPTY"}, "is empty"},
	} {
		err := run(c.args)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("run(%v) = %v, want an error naming %q", c.args, err, c.want)
		}
	}
}
