package runreport

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/blaktron/agentry-cli/pkg/runner/session"
	"github.com/blaktron/agentry-cli/pkg/termtext"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// maxSummaryShown is the most of a summary's text the text form prints.
const maxSummaryShown = 400

// Transcript is the run's conversation for reading, in the form a session's
// transcript has.
func (r *Report) Transcript() string { return session.Transcript(&r.env, r.log) }

// HasOwnTranscript says the run is a session, which writes its transcript
// itself as it ends.
func (r *Report) HasOwnTranscript() bool {
	return r.Run.Mode != session.ModeAutonomous
}

// Text writes the report for reading at a terminal. Everything it prints
// that was read from the run folder is made safe for a terminal first.
func (r *Report) Text(w io.Writer) error {
	p := &printer{w: w}
	r.head(p)
	r.requests(p)
	r.tools(p)
	r.repeats(p)
	r.reasoning(p)
	r.conversation(p)
	r.summaries(p)
	r.notices(p)
	r.ending(p)
	r.unavailable(p)
	return p.err
}

type printer struct {
	w   io.Writer
	err error
}

func (p *printer) f(format string, args ...any) {
	if p.err == nil {
		_, p.err = fmt.Fprintf(p.w, format, args...)
	}
}

// table writes rows as aligned columns, indented.
func (p *printer) table(rows [][]string) {
	if p.err != nil {
		return
	}
	p.columns(rows)
}

// headed is table for rows under a row of headings: a column in which no
// row has a value is left out.
func (p *printer) headed(rows [][]string) {
	if p.err != nil || len(rows) == 0 {
		return
	}
	var keep []int
	for col := range rows[0] {
		for _, row := range rows[1:] {
			if row[col] != "-" && row[col] != "" {
				keep = append(keep, col)
				break
			}
		}
	}
	out := make([][]string, len(rows))
	for i, row := range rows {
		for _, col := range keep {
			out[i] = append(out[i], row[col])
		}
	}
	p.columns(out)
}

func (p *printer) columns(rows [][]string) {
	tw := tabwriter.NewWriter(p.w, 0, 4, 2, ' ', 0)
	for _, row := range rows {
		_, _ = fmt.Fprintln(tw, "  "+strings.Join(row, "\t"))
	}
	p.err = tw.Flush()
}

// safe is a value read from the run folder as one line a terminal can show.
func safe(s string) string {
	return strings.Join(strings.Fields(termtext.Safe(s)), " ")
}

func (r *Report) head(p *printer) {
	p.f("Run %s  %s\n", safe(r.Run.RunID), safe(r.Run.Ref))
	outcome := r.Run.Outcome()
	if r.Run.Status != "ok" {
		outcome += " (" + r.Run.ExitClassMeaning + ")"
	}
	rows := [][]string{{"outcome", safe(outcome)}}
	if r.Run.Error != "" {
		rows = append(rows, []string{"error", safe(r.Run.Error)})
	}
	harness := r.Run.Harness
	if r.Run.Model != "" {
		harness += ", model " + r.Run.Model
	}
	if r.Run.Mode != "" {
		harness += ", " + r.Run.Mode
	}
	rows = append(rows, []string{"harness", safe(harness)})
	if !r.Run.Started.IsZero() {
		when := r.Run.Started.UTC().Format("2006-01-02 15:04:05") + " UTC"
		if took := r.took(); took > 0 {
			when += ", took " + span(took)
		}
		rows = append(rows, []string{"started", when})
	}
	rows = append(rows, []string{"folder", safe(r.Run.Dir)})
	p.table(rows)
}

func (r *Report) took() time.Duration {
	if r.Run.WallMS > 0 {
		return time.Duration(r.Run.WallMS) * time.Millisecond
	}
	return r.Run.Ended.Sub(r.Run.Started)
}

func (r *Report) requests(p *printer) {
	summaries := 0
	for _, q := range r.Requests {
		if q.Request != "" {
			summaries++
		}
	}
	p.f("\nModel requests: %d", len(r.Requests))
	if summaries > 0 {
		p.f(" (%d for a summary)", summaries)
	}
	p.f("\n")
	if len(r.Requests) == 0 {
		return
	}
	var first *time.Time
	for _, q := range r.Requests {
		if q.Started != nil {
			first = q.Started
			break
		}
	}
	rows := [][]string{{"#", "at", "waited", "took", "input", "cached", "written", "output", "context", "notes"}}
	for _, q := range r.Requests {
		at := "-"
		if q.Started != nil && first != nil {
			at = span(q.Started.Sub(*first))
		}
		cached, written := "-", "-"
		if q.CacheReported {
			cached, written = num(q.CachedInputTokens), num(q.CacheWriteInputTokens)
		}
		context := "-"
		if q.ContextTokens > 0 {
			context = num(q.ContextTokens)
		}
		rows = append(rows, []string{
			strconv.Itoa(q.N), at, ms(q.WaitMS), ms(q.TookMS), num(q.InputTokens), cached, written, num(q.OutputTokens), context, safe(notes(q)),
		})
	}
	p.headed(rows)
	if first != nil {
		p.f("  at is the time since the first request was sent; waited is the time to the first byte of the reply.\n")
	}
}

// notes says what a request's reply held.
func notes(q Request) string {
	var parts []string
	if q.Request != "" {
		parts = append(parts, q.Request)
	}
	if q.Reasoning != nil && *q.Reasoning {
		parts = append(parts, "reasoning")
	}
	if q.TextBytes != nil && *q.TextBytes > 0 {
		parts = append(parts, "text")
	}
	if n := len(q.Calls); n > 0 {
		parts = append(parts, plural(n, "call", "calls")+" ("+strings.Join(uniq(q.Calls), ", ")+")")
	}
	if q.Cut != "" {
		parts = append(parts, "cut at the output limit ("+q.Cut+")")
	}
	return strings.Join(parts, ", ")
}

func uniq(names []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, n := range names {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

func (r *Report) tools(p *printer) {
	calls, failed := 0, 0
	for _, t := range r.Tools {
		calls += t.Calls
		failed += t.Failed
	}
	if r.blind {
		p.f("\nTools: %s\n", plural(calls, "call", "calls"))
	} else {
		p.f("\nTools: %s, %d failed\n", plural(calls, "call", "calls"), failed)
	}
	if len(r.Tools) == 0 {
		return
	}
	rows := [][]string{{"tool", "calls", "failed", "total", "longest", "result bytes"}}
	for _, t := range r.Tools {
		failed, total, longest, size := strconv.Itoa(t.Failed), "-", "-", num(t.ResultBytes)
		if t.Timed > 0 {
			total, longest = span(time.Duration(t.TotalMS)*time.Millisecond), span(time.Duration(t.LongestMS)*time.Millisecond)
		}
		if r.blind {
			failed, size = "-", "-"
		}
		rows = append(rows, []string{safe(t.Name), strconv.Itoa(t.Calls), failed, total, longest, size})
	}
	p.headed(rows)
}

func (r *Report) repeats(p *printer) {
	if r.Repeats == nil {
		return
	}
	p.f("\nCalls made again with the same arguments: %d\n", len(r.Repeats))
	for _, x := range r.Repeats {
		p.f("  %d calls  %s %s\n", x.Calls, safe(x.Tool), safe(x.Arguments))
		p.f("           in requests %s; %s\n", list(x.AfterRequests), sameness(x))
	}
}

// sameness says whether a repeated call's results differed.
func sameness(x Repeat) string {
	switch {
	case x.ResultsRead == 0:
		return "its results are not in the events"
	case x.ResultsRead < x.Calls && x.Results == 1:
		return fmt.Sprintf("the same result in the %d of them the events hold", x.ResultsRead)
	case x.Results == 1:
		return "the same result each time"
	default:
		return fmt.Sprintf("%d different results", x.Results)
	}
}

func (r *Report) reasoning(p *printer) {
	re := r.Reasoning
	if re == nil {
		return
	}
	p.f("\nReasoning\n")
	switch {
	case re.Replies == 0:
		p.f("  The run has no reply of the conversation.\n")
	case re.With == 0:
		p.f("  None of the %s carried reasoning: the model sent none in this run.\n", plural(re.Replies, "reply", "replies"))
	case len(re.Without) == 0:
		p.f("  Every one of the %s carried reasoning.\n", plural(re.Replies, "reply", "replies"))
	default:
		p.f("  %d of %s carried reasoning. None in the %s to %s %s.\n", re.With, plural(re.Replies, "reply", "replies"),
			word(len(re.Without), "reply", "replies"), word(len(re.Without), "request", "requests"), list(re.Without))
	}
}

func (r *Report) conversation(p *printer) {
	c := r.Conversation
	if c == nil {
		return
	}
	p.f("\nConversation\n")
	peak := num(c.PeakTokens) + " tokens at its largest"
	if c.WindowTokens > 0 {
		peak += fmt.Sprintf(" (%s of the model's %s)", share(float64(c.PeakTokens)/float64(c.WindowTokens)), num(c.WindowTokens))
	}
	p.f("  %s tokens at the first request, %s, %s at the last.\n", num(c.FirstTokens), peak, num(c.LastTokens))
	if c.CachedShare != nil {
		over := ""
		if c.reported < c.InputTokens {
			over = ", over the requests whose server said"
		}
		p.f("  Read from the provider's cache: %s of the input tokens (%s of %s%s).\n", share(*c.CachedShare), num(*c.CachedInputTokens), num(c.reported), over)
	} else if r.full {
		p.f("  The provider did not say how much of the input it read from its cache.\n")
	}
	if len(c.Added) == 0 {
		return
	}
	p.f("  Added to it over the run, by size:\n")
	var rows [][]string
	for _, a := range c.Added {
		what := a.What
		if a.Tool != "" {
			what += ": " + a.Tool
		}
		rows = append(rows, []string{"  " + safe(what), num(a.Bytes) + " bytes", share(a.Share)})
	}
	p.table(rows)
}

func (r *Report) summaries(p *printer) {
	if len(r.Summaries) == 0 {
		p.f("\nSummaries: none\n")
		return
	}
	p.f("\nSummaries: %d\n", len(r.Summaries))
	for i, s := range r.Summaries {
		what := "replaced the conversation"
		if s.Failed {
			what = "could not be made"
		}
		p.f("  %d. after request %d, %s", i+1, s.AfterRequest, what)
		if s.Reason != "" {
			p.f("; set off by: %s", safe(reason(s.Reason, s.Streak)))
		}
		p.f("\n")
		if len(s.Requests) > 0 {
			p.f("     asked for in %s %s\n", word(len(s.Requests), "request", "requests"), list(s.Requests))
		}
		if s.Words != "" {
			p.f("     %s\n", safe(s.Words))
		}
		if s.Text != "" {
			shown := safe(s.Text)
			if len(shown) > maxSummaryShown {
				shown = clip(shown, maxSummaryShown) + fmt.Sprintf(" (%s characters in all; --json has every one)", num(int64(len([]rune(shown)))))
			}
			p.f("     summary: %s\n", shown)
		}
	}
}

// reason words what set a summary off, where the harness's word is known,
// with the kind of streak a loop summary answered.
func reason(code, streak string) string {
	switch code {
	case proto.CompactionThreshold:
		return "the conversation neared the model's window (threshold)"
	case proto.CompactionOverflow:
		return "the server refused the conversation as too long (overflow)"
	case proto.CompactionRequest:
		return "the runner asked for it (request)"
	case proto.CompactionLoop:
		switch streak {
		case proto.NudgeQuiet:
			return "the model kept calling without a word about what the calls showed (loop: quiet)"
		case proto.NudgeUnreasoned:
			return "the model's replies stopped carrying reasoning (loop: unreasoned)"
		}
		return "the model kept repeating calls (loop)"
	}
	return code
}

func (r *Report) notices(p *printer) {
	if len(r.Notices) == 0 {
		p.f("\nNotices from the runtime: none\n")
		return
	}
	p.f("\nNotices from the runtime: %d\n", len(r.Notices))
	var rows [][]string
	for _, n := range r.Notices {
		rows = append(rows, []string{"after request " + strconv.Itoa(n.AfterRequest), safe(n.Code), safe(n.Words)})
	}
	p.table(rows)
}

func (r *Report) ending(p *printer) {
	p.f("\nEnding\n")
	e := r.Ending
	if e.Reason != "" {
		p.f("  %s (%s).\n", ended(e.Reason), safe(e.Reason))
	} else if r.full {
		p.f("  The events do not say why the last turn ended.\n")
	}
	for _, f := range e.Errors {
		what := "error"
		if f.Class != "" {
			what += " (" + f.Class + ")"
		}
		p.f("  %s: %s\n", safe(what), safe(f.Words))
	}
	if e.Session != "" {
		p.f("  The session ended: %s.\n", safe(e.Session))
	}
	if r.Run.Status == "ok" {
		p.f("  The run's outcome is ok.\n")
	} else {
		p.f("  The run's outcome is %s: %s.\n", safe(r.Run.ExitClass), safe(r.Run.ExitClassMeaning))
	}
}

// ended words why a turn ended, where the harness's word is known.
func ended(code string) string {
	switch code {
	case proto.EndAnswered:
		return "The model answered with no call left to run"
	case proto.EndAnswerCut:
		return "The model's answer stopped at the output limit"
	case proto.EndError:
		return "A failure ended the turn"
	case proto.EndMaxSteps:
		return "The step limit was reached"
	case proto.EndLoop:
		return "The model kept repeating calls after it was told and after a summary"
	case proto.EndInterrupted:
		return "The runner stopped the turn"
	case proto.EndRefused:
		return "The model's provider refused the reply"
	case proto.EndEmpty:
		return "The model's reply held nothing, and held nothing again when it was asked again"
	case proto.EndStopReason:
		return "The model's server ended the reply for a reason the harness does not know"
	}
	return "The last turn ended"
}

func (r *Report) unavailable(p *printer) {
	if len(r.Unavailable) == 0 {
		return
	}
	p.f("\nNot available\n")
	for _, u := range r.Unavailable {
		p.f("  - %s: %s.\n", safe(u.What), safe(u.Why))
	}
}

// num is n with its thousands apart.
func num(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

func ms(n *int64) string {
	if n == nil {
		return "-"
	}
	return span(time.Duration(*n) * time.Millisecond)
}

// span is a duration at the precision it is read at.
func span(d time.Duration) string {
	switch {
	case d < 0:
		return "-"
	case d < time.Second:
		return strconv.FormatInt(d.Milliseconds(), 10) + "ms"
	case d < time.Minute:
		return strconv.FormatFloat(d.Seconds(), 'f', 1, 64) + "s"
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
}

func share(x float64) string {
	return strconv.FormatFloat(x*100, 'f', 0, 64) + "%"
}

func list(ns []int) string {
	parts := make([]string, len(ns))
	for i, n := range ns {
		parts[i] = strconv.Itoa(n)
	}
	switch len(parts) {
	case 0:
		return ""
	case 1:
		return parts[0]
	}
	return strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
}

func word(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func plural(n int, one, many string) string {
	return strconv.Itoa(n) + " " + word(n, one, many)
}
