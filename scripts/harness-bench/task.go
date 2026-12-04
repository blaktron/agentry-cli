package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// Task is one piece of work the bench gives a harness, and how what the run
// leaves is graded.
type Task struct {
	// Name is the task's name in the table: letters, digits, dots and
	// dashes.
	Name string `json:"name"`
	// Run is the arguments of agentry run that say what runs and what it is
	// given: the QuickAgent, its files, its intake answers. {dir} in an
	// argument is the folder the task file is in.
	Run []string `json:"run"`
	// Task is the task's text. Empty runs the QuickAgent's own instruction.
	Task string `json:"task,omitempty"`
	// TimeoutSeconds is the run's time limit. Zero leaves the policy's.
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
	// Grade says what a finished run leaves.
	Grade Grade `json:"grade"`
}

// Grade is what a run has to leave to count as finished. Every check reads
// the run's output folder or its result; none reads how the run got there.
type Grade struct {
	// Report is a pattern of the files the run was for, under its output
	// folder. At least one has to match and hold something. Empty is
	// reports/*.md.
	Report string `json:"report,omitempty"`
	// Files are patterns that each have to match a file, beside the report.
	Files []string `json:"files,omitempty"`
	// Names are lists of names the report has to name.
	Names []NameList `json:"names,omitempty"`
	// Patterns are regular expressions the report has to match.
	Patterns []string `json:"patterns,omitempty"`
	// ChecklistDone asks that the run kept a checklist and ended with none
	// of its steps open.
	ChecklistDone bool `json:"checklistDone,omitempty"`

	patterns []*regexp.Regexp
}

// NameList is a list of names of which the report has to name AtLeast.
type NameList struct {
	Label string `json:"label"`
	// Names are the names, or File a file of them beside the task file, one
	// a line.
	Names   []string `json:"names,omitempty"`
	File    string   `json:"file,omitempty"`
	AtLeast int      `json:"atLeast"`
}

// plainName is what a task, a set and an adapter may be called: a name that
// is safe as a folder's.
var plainName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,63}$`)

// benchFlags is the arguments of agentry run the bench gives itself. A task
// that named one would run somewhere other than where the bench reads, or
// without the bench's limits.
var benchFlags = []string{"--policy", "--adapter", "--out", "--output-format", "--json", "--input", "--max-cost", "--timeout", "--on", "--detach", "--model", "--events", "--dry-run", "--plan", "--prepare"}

// loadTasks reads the task files named, and every *.json file of a folder
// named, in name order.
func loadTasks(paths []string) ([]Task, error) {
	var files []string
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			files = append(files, p)
			continue
		}
		found, err := filepath.Glob(filepath.Join(p, "*.json"))
		if err != nil {
			return nil, err
		}
		sort.Strings(found)
		files = append(files, found...)
	}
	if len(files) == 0 {
		return nil, errors.New("no task file was named")
	}
	var tasks []Task
	seen := map[string]bool{}
	for _, f := range files {
		t, err := loadTask(f)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		if seen[t.Name] {
			return nil, fmt.Errorf("%s: a second task named %q", f, t.Name)
		}
		seen[t.Name] = true
		tasks = append(tasks, t)
	}
	return tasks, nil
}

func loadTask(path string) (Task, error) {
	var t Task
	raw, err := os.ReadFile(path)
	if err != nil {
		return t, err
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&t); err != nil {
		return t, err
	}
	dir, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return t, err
	}
	if !plainName.MatchString(t.Name) {
		return t, fmt.Errorf("the name %q is not letters, digits, dots and dashes", t.Name)
	}
	if len(t.Run) == 0 {
		return t, errors.New("run names nothing to run")
	}
	for i, a := range t.Run {
		// What follows a bare -- is no flag to agentry run, and the bench's
		// own flags follow the task's.
		if a == "--" {
			return t, errors.New("run holds --, after which the bench's own arguments would not be read")
		}
		flag, _, _ := strings.Cut(a, "=")
		if slices.Contains(benchFlags, flag) {
			return t, fmt.Errorf("run sets %s, which the bench sets itself", flag)
		}
		t.Run[i] = strings.ReplaceAll(a, "{dir}", dir)
	}
	if t.Grade.Report == "" {
		t.Grade.Report = "reports/*.md"
	}
	for i := range t.Grade.Names {
		n := &t.Grade.Names[i]
		if n.File != "" {
			raw, err := os.ReadFile(filepath.Join(dir, n.File))
			if err != nil {
				return t, err
			}
			for _, line := range strings.Split(string(raw), "\n") {
				if line = strings.TrimSpace(line); line != "" {
					n.Names = append(n.Names, line)
				}
			}
		}
		if n.Label == "" || len(n.Names) == 0 || n.AtLeast < 1 || n.AtLeast > len(n.Names) {
			return t, fmt.Errorf("the name list %q needs a label, names, and atLeast between 1 and their number", n.Label)
		}
	}
	for _, p := range t.Grade.Patterns {
		re, err := regexp.Compile(p)
		if err != nil {
			return t, err
		}
		t.Grade.patterns = append(t.Grade.patterns, re)
	}
	return t, nil
}
