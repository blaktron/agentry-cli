package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/pkg/runner/receipt"
)

// An input whose place is taken is refused and what is there stays: by a
// name spelled the same anywhere, and by one that differs in case where the
// file system takes the two for one.
func TestAnInputsPlaceIsNeverTakenTwice(t *testing.T) {
	write := func(dir, name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	refused := func(err error) bool {
		r := receipt.ReasonOf(err)
		return err != nil && strings.Contains(err.Error(), "two inputs share the basename") && r != nil && r.Code == receipt.ReasonInputRefused
	}

	dest := t.TempDir()
	err := stageInputs([]string{write(t.TempDir(), "report.csv", "one"), write(t.TempDir(), "report.csv", "two")}, dest)
	if !refused(err) {
		t.Errorf("one name twice: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(dest, "report.csv")); string(got) != "one" {
		t.Errorf("the first input reads %q", got)
	}

	// A folder is held to the same, in either order.
	dest = t.TempDir()
	folder := filepath.Join(t.TempDir(), "report.csv")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := stageInputs([]string{write(t.TempDir(), "report.csv", "one"), folder}, dest); !refused(err) {
		t.Errorf("a file, then a folder of its name: %v", err)
	}

	dest = t.TempDir()
	err = stageInputs([]string{write(t.TempDir(), "Report.csv", "one"), write(t.TempDir(), "report.csv", "two")}, dest)
	_, probe := os.Lstat(filepath.Join(dest, "REPORT.CSV"))
	if oneName := probe == nil; oneName != refused(err) || (!oneName && err != nil) {
		t.Errorf("names that differ in case, one file here: %v; staged with %v", oneName, err)
	}
	if got, _ := os.ReadFile(filepath.Join(dest, "Report.csv")); string(got) != "one" {
		t.Errorf("the first input reads %q", got)
	}
}
