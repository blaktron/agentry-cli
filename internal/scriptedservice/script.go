// Package scriptedservice is a model endpoint for live checks that must not
// depend on a real model. A request that names a script with a
// "scripted-model:<name>" marker is answered from that script, turn by turn,
// in the wire API it used. Every other request is passed through to a real
// model server, so the same endpoint serves checks that need a model's own
// choices.
package scriptedservice

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// nameRE is what a script's name may be: the marker carries it, and the file
// it is read from is <name>.yaml.
var nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Script is a fixed conversation: the answer to each turn of the model, in
// order.
type Script struct {
	Name  string
	Steps []StepSpec
	// Then is the text that answers every turn past the last step. It ends
	// the model's turn, so a run that asks again is told to finish.
	Then string
}

// StepSpec is one scripted answer as a script file writes it.
type StepSpec struct {
	// Text is the reply's text. With ToolCalls it comes before the calls.
	Text string `yaml:"text"`
	// ToolCalls are the calls the reply asks for.
	ToolCalls []CallSpec `yaml:"tool_calls"`
	// Hold is how long the reply is held before it is sent, written as a Go
	// duration ("90s", "6m").
	Hold string `yaml:"hold"`
	// Usage is the token count the reply reports.
	Usage *UsageSpec `yaml:"usage"`

	hold time.Duration
}

// CallSpec is one tool call. Name is matched against the end of the names the
// request offers, because a runner may prefix a tool's name with its server's.
type CallSpec struct {
	Name      string         `yaml:"name"`
	Arguments map[string]any `yaml:"arguments"`

	args string
}

// UsageSpec is a reply's reported token count.
type UsageSpec struct {
	Input  int `yaml:"input"`
	Output int `yaml:"output"`
}

type scriptFile struct {
	Steps []StepSpec `yaml:"steps"`
	Then  string     `yaml:"then"`
}

// defaultThen answers a turn past a script's last step.
const defaultThen = "The scripted conversation has no more steps. Finish now."

// LoadScripts reads every <name>.yaml in dir. A file that does not parse, or
// whose steps are not valid, fails the load, so a mistake shows when the
// service starts rather than in the middle of a check.
func LoadScripts(dir string) (map[string]*Script, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	scripts := map[string]*Script{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ".yaml")
		if !nameRE.MatchString(name) {
			return nil, fmt.Errorf("%s: a script's name is letters, digits, '.', '_' and '-', up to 64 characters", e.Name())
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		s, err := ParseScript(name, raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		scripts[name] = s
	}
	return scripts, nil
}

// ParseScript reads one script file's content.
func ParseScript(name string, raw []byte) (*Script, error) {
	var f scriptFile
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		return nil, err
	}
	if len(f.Steps) == 0 {
		return nil, fmt.Errorf("the script has no steps")
	}
	for i := range f.Steps {
		st := &f.Steps[i]
		if st.Text == "" && len(st.ToolCalls) == 0 {
			return nil, fmt.Errorf("step %d has neither text nor tool_calls", i+1)
		}
		if st.Hold != "" {
			d, err := time.ParseDuration(st.Hold)
			if err != nil || d < 0 {
				return nil, fmt.Errorf("step %d: hold %q is not a duration", i+1, st.Hold)
			}
			st.hold = d
		}
		for j := range st.ToolCalls {
			c := &st.ToolCalls[j]
			if c.Name == "" {
				return nil, fmt.Errorf("step %d, call %d has no name", i+1, j+1)
			}
			args := c.Arguments
			if args == nil {
				args = map[string]any{}
			}
			b, err := json.Marshal(args)
			if err != nil {
				return nil, fmt.Errorf("step %d, call %d: arguments: %w", i+1, j+1, err)
			}
			c.args = string(b)
		}
	}
	then := f.Then
	if then == "" {
		then = defaultThen
	}
	return &Script{Name: name, Steps: f.Steps, Then: then}, nil
}
