package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strings"
)

// replayTest is the test that plays every replay, and replayPackage the
// package it is in.
const (
	replayTest    = "TestReplays"
	replayPackage = "./internal/harnesstest"
)

// replayed is one replay's outcome.
type replayed struct {
	name    string
	outcome string // pass, skip or fail
	said    []string
}

// replays runs the replays with the Go toolchain, from the repository's
// root, and writes one line for each: it holds, it shows a defect that is
// known, or it fails. It reports whether none failed.
func replays(ctx context.Context, w io.Writer, dir string) (bool, error) {
	cmd := exec.CommandContext(ctx, "go", "test", replayPackage, "-run", "^"+replayTest+"$", "-count=1", "-json")
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if len(out) == 0 && err != nil {
		return false, fmt.Errorf("the replays could not be run: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	list := readReplays(bytes.NewReader(out))
	if len(list) == 0 {
		return false, fmt.Errorf("no replay was run in %s: %s", replayPackage, strings.TrimSpace(stderr.String()))
	}
	return writeReplays(w, list), nil
}

// readReplays reads go test's JSON events into the replays they tell of,
// in the order they ran.
func readReplays(r io.Reader) []replayed {
	var order []string
	byName := map[string]*replayed{}
	sc := lines(r)
	for sc.Scan() {
		var ev struct{ Action, Test, Output string }
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			continue
		}
		name, ok := strings.CutPrefix(ev.Test, replayTest+"/")
		if !ok {
			continue
		}
		one := byName[name]
		if one == nil {
			one = &replayed{name: strings.ReplaceAll(name, "_", " ")}
			byName[name] = one
			order = append(order, name)
		}
		switch ev.Action {
		case "pass", "skip", "fail":
			one.outcome = ev.Action
		case "output":
			line := strings.TrimSpace(ev.Output)
			if line == "" || strings.HasPrefix(line, "=== ") || strings.HasPrefix(line, "--- ") {
				continue
			}
			// A test's first line of output carries its file and line.
			if _, rest, cut := strings.Cut(line, "_test.go:"); cut {
				if _, said, cut := strings.Cut(rest, ": "); cut {
					line = said
				}
			}
			one.said = append(one.said, line)
		}
	}
	var out []replayed
	for _, name := range order {
		out = append(out, *byName[name])
	}
	return out
}

func writeReplays(w io.Writer, list []replayed) bool {
	holds, known, fails := 0, 0, 0
	for _, r := range list {
		switch r.outcome {
		case "pass":
			holds++
			say(w, "holds         %s\n", r.name)
		case "skip":
			known++
			say(w, "known defect  %s\n", r.name)
			for _, line := range r.said {
				say(w, "                %s\n", strings.TrimPrefix(line, "known defect: "))
			}
		default:
			fails++
			say(w, "FAILS         %s\n", r.name)
			for _, line := range r.said {
				say(w, "                %s\n", line)
			}
		}
	}
	say(w, "\n%d replays: %d hold, %d show a known defect, %d fail\n", len(list), holds, known, fails)
	return fails == 0
}
