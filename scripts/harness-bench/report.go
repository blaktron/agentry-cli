package main

import (
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
)

// group is the trials of one task on one harness in one set.
type group struct {
	set, harness, task string
	rows               []Row
}

func (g group) finished() int {
	n := 0
	for _, r := range g.rows {
		if r.Finished {
			n++
		}
	}
	return n
}

// rate is the share of the trials that finished.
func (g group) rate() float64 {
	if len(g.rows) == 0 {
		return math.NaN()
	}
	return float64(g.finished()) / float64(len(g.rows))
}

// median of the trials' values of f, and NaN for none.
func (g group) median(f func(Row) (float64, bool)) float64 {
	var vs []float64
	for _, r := range g.rows {
		if v, ok := f(r); ok {
			vs = append(vs, v)
		}
	}
	if len(vs) == 0 {
		return math.NaN()
	}
	sort.Float64s(vs)
	if n := len(vs); n%2 == 0 {
		return (vs[n/2-1] + vs[n/2]) / 2
	}
	return vs[len(vs)/2]
}

func wall(r Row) (float64, bool)     { return float64(r.WallMS), r.WallMS > 0 }
func calls(r Row) (float64, bool)    { return float64(r.ToolCalls), true }
func tokens(r Row) (float64, bool)   { return float64(r.InputTokens + r.OutputTokens), true }
func requests(r Row) (float64, bool) { return float64(deref(r.Requests)), r.Requests != nil }

func deref(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// perFinished is what every trial of the group used, the unfinished ones
// too, over the trials that finished: what one finished task cost. ok is
// false when none finished.
func (g group) perFinished(f func(Row) float64) (float64, bool) {
	k := g.finished()
	if k == 0 {
		return 0, false
	}
	sum := 0.0
	for _, r := range g.rows {
		sum += f(r)
	}
	return sum / float64(k), true
}

// cacheStated says every trial's harness said what its server read from
// its cache.
func (g group) cacheStated() bool {
	for _, r := range g.rows {
		if r.CachedInputTokens == nil {
			return false
		}
	}
	return len(g.rows) > 0
}

func cached(r Row) float64 {
	if r.CachedInputTokens == nil {
		return 0
	}
	return float64(*r.CachedInputTokens)
}

// fresh is the input a server read neither from its cache nor into it.
func fresh(r Row) float64 {
	return float64(r.InputTokens) - cached(r) - float64(r.CacheWriteInputTokens)
}

// table is the rows by set, harness and task, each in the order it first
// appears.
type table struct {
	sets, harnesses, tasks []string
	groups                 map[[3]string]*group
}

func tabulate(rows []Row) table {
	t := table{groups: map[[3]string]*group{}}
	seen := map[string]bool{}
	note := func(kind, v string, list *[]string) {
		if !seen[kind+v] {
			seen[kind+v] = true
			*list = append(*list, v)
		}
	}
	for _, r := range rows {
		note("s", r.Set, &t.sets)
		note("h", r.Harness, &t.harnesses)
		note("t", r.Task, &t.tasks)
		k := [3]string{r.Set, r.Harness, r.Task}
		if t.groups[k] == nil {
			t.groups[k] = &group{set: r.Set, harness: r.Harness, task: r.Task}
		}
		t.groups[k].rows = append(t.groups[k].rows, r)
	}
	return t
}

// pooled is a task's trials on a harness over several sets.
func (t table) pooled(sets []string, harness, task string) group {
	g := group{set: strings.Join(sets, "+"), harness: harness, task: task}
	for _, s := range sets {
		if one := t.groups[[3]string{s, harness, task}]; one != nil {
			g.rows = append(g.rows, one.rows...)
		}
	}
	return g
}

// change is how far b is from a: the finished share in points of a hundred,
// and the median wall time and the median tokens of a trial in percent of
// a's. A figure that cannot be had is NaN.
type change struct{ points, wall, tokens float64 }

func between(a, b group) change {
	pct := func(f func(Row) (float64, bool)) float64 {
		x, y := a.median(f), b.median(f)
		if math.IsNaN(x) || math.IsNaN(y) || x == 0 {
			return math.NaN()
		}
		return (y - x) / x * 100
	}
	return change{points: (b.rate() - a.rate()) * 100, wall: pct(wall), tokens: pct(tokens)}
}

// widest keeps, figure by figure, the larger of two changes, whatever the
// direction.
func widest(a, b change) change {
	larger := func(x, y float64) float64 {
		switch {
		case math.IsNaN(y):
			return x
		case math.IsNaN(x):
			return math.Abs(y)
		}
		return math.Max(math.Abs(x), math.Abs(y))
	}
	return change{larger(a.points, b.points), larger(a.wall, b.wall), larger(a.tokens, b.tokens)}
}

var none = change{math.NaN(), math.NaN(), math.NaN()}

// report writes the table of rows. rerun names two sets that are the same
// runs made twice, whose differences are the noise floor, and changed two
// sets with a change to what was measured between them. Either is empty
// when there is no such pair.
func report(w io.Writer, rows []Row, rerun, changed []string) error {
	t := tabulate(rows)
	if len(rows) == 0 {
		return fmt.Errorf("the output folder holds no results")
	}
	for _, s := range append(append([]string{}, rerun...), changed...) {
		if !contains(t.sets, s) {
			return fmt.Errorf("no set is named %q: the sets are %s", s, strings.Join(t.sets, ", "))
		}
	}
	var failed error
	p := func(format string, args ...any) {
		if _, err := fmt.Fprintf(w, format, args...); err != nil && failed == nil {
			failed = err
		}
	}
	for _, set := range t.sets {
		p("## Set %s\n\n", set)
		p("Wall time, model requests and tool calls are a trial's median. Tokens and US$ are what all of a row's trials used,\n")
		p("the unfinished ones too, over the trials that finished: what one finished task cost.\n\n")
		p("| task | harness | finished | every time | wall time | model requests | tool calls | fresh input | cached input | cache writes | output | US$ |\n")
		p("|---|---|---|---|---|---|---|---|---|---|---|---|\n")
		for _, task := range t.tasks {
			for _, h := range t.harnesses {
				g := t.groups[[3]string{set, h, task}]
				if g == nil {
					continue
				}
				every := "no"
				if g.finished() == len(g.rows) {
					every = "yes"
				}
				per := func(f func(Row) float64) string {
					v, ok := g.perFinished(f)
					if !ok {
						return "none finished"
					}
					return count(v)
				}
				cachedCell := "not stated"
				if g.cacheStated() {
					cachedCell = per(cached)
				}
				cost := "none finished"
				if v, ok := g.perFinished(func(r Row) float64 { return r.CostUSD }); ok {
					cost = dollars(v)
				}
				p("| %s | %s | %d of %d | %s | %s | %s | %s | %s | %s | %s | %s | %s |\n", task, h, g.finished(), len(g.rows), every,
					seconds(int64(orZero(g.median(wall)))), number(g.median(requests)), number(g.median(calls)),
					per(fresh), cachedCell, per(func(r Row) float64 { return float64(r.CacheWriteInputTokens) }),
					per(func(r Row) float64 { return float64(r.OutputTokens) }), cost)
			}
		}
		p("\n")
		for _, h := range t.harnesses {
			tasks, once, always, trials, finished := 0, 0, 0, 0, 0
			for _, task := range t.tasks {
				g := t.groups[[3]string{set, h, task}]
				if g == nil {
					continue
				}
				tasks++
				trials += len(g.rows)
				finished += g.finished()
				if g.finished() > 0 {
					once++
				}
				if g.finished() == len(g.rows) {
					always++
				}
			}
			if tasks > 0 {
				p("- %s: %d of %d tasks finished at least once, %d of %d every time; %d of %d trials finished.\n", h, once, tasks, always, tasks, finished, trials)
			}
		}
		p("\n")
	}

	floors := map[string]change{}
	if len(rerun) == 2 {
		p("## The rerun: set %s against set %s\n\n", rerun[1], rerun[0])
		p("Nothing changed between these two sets, so what differs is noise.\n\n")
		p("| task | harness | finished | wall time | tokens a trial |\n|---|---|---|---|---|\n")
		for _, h := range t.harnesses {
			floors[h] = none
		}
		for _, task := range t.tasks {
			for _, h := range t.harnesses {
				a, b := t.groups[[3]string{rerun[0], h, task}], t.groups[[3]string{rerun[1], h, task}]
				if a == nil || b == nil {
					continue
				}
				c := between(*a, *b)
				floors[h] = widest(floors[h], c)
				p("| %s | %s | %s | %s | %s |\n", task, h, points(c.points), percent(c.wall), percent(c.tokens))
			}
		}
		p("\n")
		for _, h := range t.harnesses {
			f := floors[h]
			p("- %s, noise floor: %s finished, %s wall time, %s tokens a trial.\n", h, unsigned(f.points, " points"), unsigned(f.wall, "%"), unsigned(f.tokens, "%"))
		}
		p("\n")
	}

	if len(changed) == 2 {
		p("## The change: set %s against set %s\n\n", changed[1], changed[0])
		if len(rerun) == 2 {
			p("A difference no larger than the rerun's is marked as noise.\n\n")
		} else {
			p("No rerun was named, so nothing says how much of a difference is noise.\n\n")
		}
		p("| task | harness | finished | wall time | tokens a trial |\n|---|---|---|---|---|\n")
		for _, task := range t.tasks {
			for _, h := range t.harnesses {
				a, b := t.groups[[3]string{changed[0], h, task}], t.groups[[3]string{changed[1], h, task}]
				if a == nil || b == nil {
					continue
				}
				c := between(*a, *b)
				floor, judged := floors[h]
				p("| %s | %s | %s%s | %s%s | %s%s |\n", task, h, points(c.points), noise(c.points, floor.points, judged),
					percent(c.wall), noise(c.wall, floor.wall, judged), percent(c.tokens), noise(c.tokens, floor.tokens, judged))
			}
		}
		p("\n")
	}

	if len(t.harnesses) < 2 {
		return failed
	}
	sets := t.sets
	if len(rerun) == 2 {
		sets = rerun
	}
	for i, a := range t.harnesses {
		for _, b := range t.harnesses[i+1:] {
			over := "set " + sets[0]
			if len(sets) > 1 {
				over = "sets " + strings.Join(sets[:len(sets)-1], ", ") + " and " + sets[len(sets)-1]
			}
			p("## %s against %s, over %s\n\n", b, a, over)
			floor, judged := none, false
			if fa, ok := floors[a]; ok {
				floor, judged = widest(fa, floors[b]), true
			}
			if judged {
				p("A difference no larger than the rerun's is marked as noise.\n\n")
			} else {
				p("No rerun was named, so nothing says how much of a difference is noise.\n\n")
			}
			p("| task | finished | wall time | tokens a trial |\n|---|---|---|---|\n")
			for _, task := range t.tasks {
				ga, gb := t.pooled(sets, a, task), t.pooled(sets, b, task)
				if len(ga.rows) == 0 || len(gb.rows) == 0 {
					continue
				}
				c := between(ga, gb)
				p("| %s | %s%s | %s%s | %s%s |\n", task, points(c.points), noise(c.points, floor.points, judged),
					percent(c.wall), noise(c.wall, floor.wall, judged), percent(c.tokens), noise(c.tokens, floor.tokens, judged))
			}
			p("\n")
		}
	}
	return failed
}

// noise marks a difference the rerun's own difference covers.
func noise(v, floor float64, judged bool) string {
	if !judged || math.IsNaN(v) || math.IsNaN(floor) {
		return ""
	}
	if math.Abs(v) <= floor {
		return " (noise)"
	}
	return " (more than noise)"
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func orZero(v float64) float64 {
	if math.IsNaN(v) {
		return 0
	}
	return v
}

// seconds is a time in milliseconds as a person reads it.
func seconds(ms int64) string {
	switch s := float64(ms) / 1000; {
	case ms <= 0:
		return "not timed"
	case s < 100:
		return fmt.Sprintf("%.1f s", s)
	case s < 3600:
		return fmt.Sprintf("%d min %02d s", int(s)/60, int(s)%60)
	default:
		return fmt.Sprintf("%d h %02d min", int(s)/3600, int(s)%3600/60)
	}
}

func number(v float64) string {
	if math.IsNaN(v) {
		return "not counted"
	}
	if v == math.Trunc(v) {
		return fmt.Sprintf("%d", int64(v))
	}
	return fmt.Sprintf("%.1f", v)
}

// count is a number of tokens, in thousands once there are that many.
func count(v float64) string {
	switch {
	case v >= 1e6:
		return fmt.Sprintf("%.2fM", v/1e6)
	case v >= 1e4:
		return fmt.Sprintf("%.0fk", v/1e3)
	case v >= 1e3:
		return fmt.Sprintf("%.1fk", v/1e3)
	}
	return fmt.Sprintf("%.0f", v)
}

func points(v float64) string { return signed(v, " points") }

func percent(v float64) string { return signed(v, "%") }

// signed is a difference to the nearest whole, with its direction.
func signed(v float64, unit string) string {
	switch {
	case math.IsNaN(v):
		return "no figure"
	case math.Round(v) == 0:
		return "the same"
	}
	return fmt.Sprintf("%+.0f%s", v, unit)
}

func dollars(v float64) string {
	if v == 0 {
		return "0"
	}
	return fmt.Sprintf("%.4f", v)
}

func unsigned(v float64, unit string) string {
	if math.IsNaN(v) {
		return "no figure for"
	}
	return fmt.Sprintf("%.0f%s", v, unit)
}
