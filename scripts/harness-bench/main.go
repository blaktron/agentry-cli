// Command harness-bench measures the harnesses agentry runs a QuickAgent
// on. It replays failures a model server has caused, on a scripted model
// and with no network, and it gives live tasks to a model server and grades
// what each run left.
//
//	go run ./scripts/harness-bench replays
//	go run ./scripts/harness-bench run -tasks DIR -out DIR -work DIR [flags]
//	go run ./scripts/harness-bench report -out DIR [-rerun A,B] [-change A,B]
//	go run ./scripts/harness-bench grade TASK.json OUTPUT-FOLDER
//
// The model server's address and its key come from the environment and are
// in nothing the bench writes to its output folder.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	os.Exit(command(ctx, os.Args[1:], os.Stdout, os.Stderr, os.Environ()))
}

const usage = `usage:
  harness-bench replays                       play the replays on the scripted model
  harness-bench run -tasks DIR -out DIR -work DIR [-harness A,B] [-trials N] [-set NAME] [-ceiling-usd X] [-agentry BIN]
  harness-bench report -out DIR [-rerun A,B] [-change BEFORE,AFTER]
                                              the table of the runs made so far
  harness-bench grade TASK.json FOLDER        grade one run's output folder
`

// Exit codes: 0, 1 for a failure, 2 for a command that cannot be read, and
// 3 when the runs stopped at the ceiling.
func command(ctx context.Context, args []string, stdout, stderr io.Writer, environ []string) int {
	if len(args) == 0 {
		say(stderr, "%s", usage)
		return 2
	}
	fail := func(err error) int {
		say(stderr, "harness-bench: %v\n", err)
		return 1
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	switch args[0] {
	case "replays":
		dir := fs.String("C", ".", "the repository's root")
		if fs.Parse(args[1:]) != nil {
			return 2
		}
		ok, err := replays(ctx, stdout, *dir)
		if err != nil {
			return fail(err)
		}
		if !ok {
			return 1
		}
		return 0

	case "run":
		b := bench{environ: environ, log: stderr}
		tasks := fs.String("tasks", "", "task files and folders of them, separated by commas")
		harnesses := fs.String("harness", "agentry-harness,docker-agent", "the harnesses to run each task on, by adapter name")
		fs.StringVar(&b.out, "out", "", "the folder the results are kept in")
		fs.StringVar(&b.work, "work", "", "the folder the runs are made in: their policies, output folders and logs")
		fs.StringVar(&b.set, "set", "1", "the name of this set of runs; an unchanged second set gives the noise floor")
		fs.IntVar(&b.trials, "trials", 5, "how many times each task is run on each harness")
		ceiling := fs.String("ceiling-usd", "", "the most the runs kept in -out may cost in all; a hosted model is not run without it")
		fs.StringVar(&b.agentry, "agentry", "agentry", "the agentry to measure")
		if fs.Parse(args[1:]) != nil {
			return 2
		}
		if *tasks == "" || b.out == "" || b.work == "" || fs.NArg() > 0 {
			say(stderr, "%s", usage)
			return 2
		}
		if *ceiling != "" {
			v, err := strconv.ParseFloat(*ceiling, 64)
			if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
				say(stderr, "harness-bench: -ceiling-usd is an amount in US dollars, zero or more\n")
				return 2
			}
			b.ceiling, b.capped = v, true
		}
		if !plainName.MatchString(b.set) || b.trials < 1 {
			say(stderr, "harness-bench: -set is letters, digits, dots and dashes, and -trials at least 1\n")
			return 2
		}
		for _, h := range strings.Split(*harnesses, ",") {
			if h = strings.TrimSpace(h); !plainName.MatchString(h) {
				say(stderr, "harness-bench: %q is no adapter's name\n", h)
				return 2
			}
			b.harnesses = append(b.harnesses, h)
		}
		var err error
		for _, dir := range []*string{&b.out, &b.work} {
			if *dir, err = filepath.Abs(*dir); err != nil {
				return fail(err)
			}
		}
		if b.tasks, err = loadTasks(strings.Split(*tasks, ",")); err != nil {
			return fail(err)
		}
		getenv := func(key string) string {
			for i := len(environ) - 1; i >= 0; i-- {
				if v, ok := strings.CutPrefix(environ[i], key+"="); ok {
					return v
				}
			}
			return ""
		}
		if b.model, err = modelFromEnv(getenv); err != nil {
			return fail(err)
		}
		switch err := b.run(ctx); {
		case errors.Is(err, errCeiling):
			return 3
		case err != nil:
			return fail(err)
		}
		return 0

	case "report":
		out := fs.String("out", "", "the folder the results are kept in")
		rerun := fs.String("rerun", "", "two sets that are the same runs made twice, as A,B")
		change := fs.String("change", "", "two sets with a change to what was measured between them, as BEFORE,AFTER")
		if fs.Parse(args[1:]) != nil {
			return 2
		}
		if *out == "" || fs.NArg() > 0 {
			say(stderr, "%s", usage)
			return 2
		}
		var pairs [2][]string
		for i, v := range []string{*rerun, *change} {
			if v == "" {
				continue
			}
			if pairs[i] = strings.Split(v, ","); len(pairs[i]) != 2 || pairs[i][0] == pairs[i][1] {
				say(stderr, "harness-bench: -rerun and -change each name two different sets, as A,B\n")
				return 2
			}
		}
		rows, err := readRows(*out)
		if err != nil {
			return fail(err)
		}
		if err := report(stdout, rows, pairs[0], pairs[1]); err != nil {
			return fail(err)
		}
		return 0

	case "grade":
		if fs.Parse(args[1:]) != nil {
			return 2
		}
		if fs.NArg() != 2 {
			say(stderr, "%s", usage)
			return 2
		}
		task, err := loadTask(fs.Arg(0))
		if err != nil {
			return fail(err)
		}
		// A folder with no result is graded as a run that exited 0, on what
		// it holds.
		var env envelope
		if raw, err := os.ReadFile(filepath.Join(fs.Arg(1), "result.json")); err == nil {
			_ = json.Unmarshal(raw, &env)
		}
		finished, checks := task.Grade.grade(fs.Arg(1), env.ExitCode, env)
		for _, c := range checks {
			mark := "ok  "
			if !c.Pass {
				mark = "FAIL"
			}
			say(stdout, "%s %s  %s\n", mark, c.Name, c.Detail)
		}
		if !finished {
			say(stdout, "not finished\n")
			return 1
		}
		say(stdout, "finished\n")
		return 0
	}
	say(stderr, "%s", usage)
	return 2
}

// say writes a line for a person. A write that fails has nowhere to be
// reported.
func say(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}
