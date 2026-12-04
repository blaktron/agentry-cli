package main

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Check is one thing a grade looked for.
type Check struct {
	Name   string `json:"name"`
	Pass   bool   `json:"pass"`
	Detail string `json:"detail,omitempty"`
}

// envelope is what a grade and a row read of a run's result.
type envelope struct {
	Agentry   string `json:"agentry"`
	ExitCode  int    `json:"exitCode"`
	ExitClass string `json:"exitClass"`
	Usage     struct {
		InputTokens           int64   `json:"inputTokens"`
		OutputTokens          int64   `json:"outputTokens"`
		CachedInputTokens     *int64  `json:"cachedInputTokens"`
		CacheWriteInputTokens int64   `json:"cacheWriteInputTokens"`
		CostUSD               float64 `json:"costUsd"`
		WallMS                int64   `json:"wallMs"`
		Turns                 int     `json:"turns"`
	} `json:"usage"`
	Checklist *struct {
		Ending string   `json:"ending"`
		Steps  int      `json:"steps"`
		Open   []string `json:"open"`
	} `json:"checklist"`
}

// allDone is how a result says every step of the run's checklist was done.
const allDone = "all steps done"

// maxReport is the most of one report a grade reads, and of them all
// together.
const maxReport = 16 << 20

// grade checks what a run left in its output folder against g. The run is
// finished when every check passes. exit is the run's exit code and env its
// result, which is empty when the run printed none.
func (g Grade) grade(out string, exit int, env envelope) (finished bool, checks []Check) {
	add := func(name string, pass bool, format string, args ...any) {
		checks = append(checks, Check{Name: name, Pass: pass, Detail: fmt.Sprintf(format, args...)})
	}
	add("exit", exit == 0, "exit %d", exit)

	var text strings.Builder
	files, bytes := 0, 0
	root, err := os.OpenRoot(out)
	if err == nil {
		defer func() { _ = root.Close() }()
		for _, file := range matches(root, g.Report) {
			raw := head(root, file, maxReport-text.Len())
			if len(raw) == 0 {
				continue
			}
			files++
			bytes += len(raw)
			text.Write(raw)
			text.WriteByte('\n')
		}
	}
	add("report", files > 0, "%d file(s) match %s, %d bytes", files, g.Report, bytes)
	for _, p := range g.Files {
		n := 0
		if root != nil {
			n = len(matches(root, p))
		}
		add("file "+p, n > 0, "%d file(s)", n)
	}
	report := text.String()
	for _, list := range g.Names {
		var missing []string
		for _, n := range list.Names {
			if !named(report, n) {
				missing = append(missing, n)
			}
		}
		found := len(list.Names) - len(missing)
		detail := fmt.Sprintf("%d of %d named, at least %d asked", found, len(list.Names), list.AtLeast)
		if n := len(missing); n > 0 && n <= 8 {
			detail += "; not named: " + strings.Join(missing, ", ")
		}
		add("names "+list.Label, found >= list.AtLeast, "%s", detail)
	}
	for i, re := range g.patterns {
		add("pattern "+g.Patterns[i], re.MatchString(report), "")
	}
	if g.ChecklistDone {
		if c := env.Checklist; c == nil {
			add("checklist", false, "the result holds no checklist")
		} else {
			add("checklist", c.Ending == allDone, "%d step(s), %d open", c.Steps, len(c.Open))
		}
	}
	finished = true
	for _, c := range checks {
		finished = finished && c.Pass
	}
	return finished, checks
}

// matches is the regular files under root that pattern matches, in name
// order. A pattern that leaves the folder matches nothing.
func matches(root *os.Root, pattern string) []string {
	found, err := fs.Glob(root.FS(), pattern)
	if err != nil {
		return nil
	}
	var out []string
	for _, file := range found {
		if info, err := root.Lstat(file); err == nil && info.Mode().IsRegular() {
			out = append(out, file)
		}
	}
	sort.Strings(out)
	return out
}

// head is the first most bytes of a file under root, and nothing of a file
// that cannot be read.
func head(root *os.Root, file string, most int) []byte {
	if most <= 0 {
		return nil
	}
	f, err := root.Open(file)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, int64(most)))
	if err != nil {
		return nil
	}
	return raw
}

// named reports whether text names name: the name stands in it with no
// letter, digit, underscore, dot, slash or dash before it and no letter,
// digit, underscore or dash after it. So "ms" is not named by "forms",
// "ms-utils" or "node_modules/ms", and is by "ms@2.0.0" and "`ms`".
func named(text, name string) bool {
	for from := 0; ; {
		i := strings.Index(text[from:], name)
		if i < 0 {
			return false
		}
		start := from + i
		end := start + len(name)
		before, _ := utf8.DecodeLastRuneInString(text[:start])
		after, _ := utf8.DecodeRuneInString(text[end:])
		if (start == 0 || !word(before) && !strings.ContainsRune("./-", before)) &&
			(end == len(text) || !word(after) && after != '-') {
			return true
		}
		from = start + 1
	}
}

func word(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}
