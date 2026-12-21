package runreport

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/blaktron/agentry-cli/pkg/runner/adapter"
	"github.com/blaktron/agentry-cli/pkg/runner/session"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// builder turns a run's events, read in order, into its report.
type builder struct {
	r *Report

	// The reply being read: its answer text, and whether it has reasoning.
	// Both belong to the next request that is answered.
	text      strings.Builder
	reasoning bool
	// said is the answer text not yet written to the transcript.
	said strings.Builder

	// conv is the index in r.Requests of the conversation's last request,
	// -1 before the first; asked are the summary requests since the last
	// summary, and after the size the harness gave for the conversation a
	// summary left.
	conv  int
	asked []int
	after int64

	tools map[string]*Tool
	order []string
	// open is the calls not yet answered, by call id.
	open   map[string]*call
	groups map[string]*group
	gorder []string
	added  map[Added]int64
	// unheld counts the results the events name without their text.
	unheld int
	window int64

	// other is the adapter of the harness that made the run, nil for the
	// Agentry harness.
	other adapter.Adapter
	// inSession says the events are a session's: each is the session's
	// own, and holds the harness's event it was made from.
	inSession bool
	// answerBytes and reasoningBytes are the size of the reply being read:
	// added to the conversation once the reply is whole.
	answerBytes, reasoningBytes int
	// lastRaw is the harness event read out of the last session event.
	lastRaw []byte
	// full says the events say which reply each piece of text and
	// reasoning and each call belongs to, and hold the calls' arguments.
	full bool
	// blind says the events name the calls and not how each one went.
	blind bool
	// timed and durations say some request, some call, was timed.
	timed, durations bool
}

// call is a call waiting for its result.
type call struct {
	tool  string
	group *group
}

// group is the calls of one tool with the same arguments.
type group struct {
	tool, arguments string
	requests        []int
	results         map[[sha256.Size]byte]bool
	read            int
}

func newBuilder(r *Report) *builder {
	return &builder{
		r: r, conv: -1,
		tools: map[string]*Tool{}, open: map[string]*call{}, groups: map[string]*group{}, added: map[Added]int64{},
	}
}

// line reads one line of the run's events and says whether it was one.
func (b *builder) line(line []byte) bool {
	var is struct {
		Kind session.Kind `json:"kind"`
		Type string       `json:"type"`
	}
	if json.Unmarshal(line, &is) != nil {
		return false
	}
	switch {
	case is.Kind != "" && is.Type == "":
		return b.sessionLine(line)
	case b.other != nil:
		return b.otherLine(line)
	}
	return b.harnessLine(line)
}

// sessionLine reads one event of a session. The Agentry harness's own
// event is read out of it; of another harness the session's event is all
// there is to read.
func (b *builder) sessionLine(line []byte) bool {
	var ev session.Event
	if json.Unmarshal(line, &ev) != nil {
		return false
	}
	b.inSession = true
	if b.r.traj != nil {
		b.r.traj.inSession = true
	}
	switch ev.Kind {
	case session.KindUserTurn, session.KindSteer:
		b.flush()
		b.r.log = append(b.r.log, ev)
		b.r.traj.user(ev)
		return true
	case session.KindSessionEnd:
		b.r.Ending.Session = string(ev.Reason)
		return true
	case session.KindPermissionGranted, session.KindPermissionDenied, session.KindInputAdded:
		b.r.log = append(b.r.log, ev)
		b.r.traj.system(runtimeWords(ev), ev.Time, map[string]any{"event": string(ev.Kind)})
		return true
	}
	if b.other == nil {
		var own proto.Event
		if len(ev.Raw) == 0 || json.Unmarshal(ev.Raw, &own) != nil || own.Type == "" {
			return true
		}
		// One event of the harness can be told in two of the session's,
		// one after the other.
		if !bytes.Equal(ev.Raw, b.lastRaw) {
			b.lastRaw = append(b.lastRaw[:0], ev.Raw...)
			b.harnessLine(ev.Raw)
		}
		return true
	}
	b.blind = true
	switch ev.Kind {
	case session.KindAssistantTurn:
		b.r.log = append(b.r.log, ev)
		b.r.traj.assistantTurn(ev.Text, ev.Time)
	case session.KindToolCall:
		b.call("", ev.Text, nil)
	case session.KindError:
		b.failure(Failure{Words: ev.Text})
	case session.KindUsage:
		b.counted(Request{InputTokens: ev.InputTokens, OutputTokens: ev.OutputTokens, ContextTokens: ev.ContextTokens}, ev.ContextLimit, ev.CostUSD)
	}
	return true
}

// harnessLine reads one event of the Agentry harness.
func (b *builder) harnessLine(line []byte) bool {
	var ev proto.Event
	if json.Unmarshal(line, &ev) != nil || ev.Type == "" {
		return false
	}
	b.full = true
	switch ev.Type {
	case proto.TypeText:
		b.answer(ev.Text)
	case proto.TypeReasoning:
		b.reasoning = true
		b.reasoningBytes += len(ev.Text)
		b.r.traj.reasoning(ev.Text)
	case proto.TypeUsage:
		if ev.Usage == nil {
			return false
		}
		b.usage(ev.Usage)
	case proto.TypeToolCall:
		b.call(ev.CallID, ev.Tool, ev.Arguments)
	case proto.TypeToolResult:
		var took *int64
		if ev.DurationMS != nil && *ev.DurationMS >= 0 {
			took = ev.DurationMS
		}
		b.result(ev.CallID, ev.Tool, ev.Text, !ev.Unchanged, ev.Failed, took)
	case proto.TypeWarning:
		b.warning(ev)
	case proto.TypeError:
		b.failure(Failure{Class: ev.Class, Status: ev.Status, Words: ev.Text})
	case proto.TypeTurnEnd:
		b.r.Ending.Turns++
		b.r.Ending.Reason = ev.Reason
		if ev.Reason == proto.EndAnswerCut && b.conv >= 0 && b.r.Requests[b.conv].Cut == "" {
			b.r.Requests[b.conv].Cut = proto.CutAnswer
		}
	}
	return true
}

// usage reads the Agentry harness's count of one request, or the size it
// gives for a conversation a summary has just replaced.
func (b *builder) usage(u *proto.Usage) {
	if u.Role != "" {
		// Another model's request is no request of the conversation, and
		// its window is not the conversation's.
		return
	}
	if u.ContextLimit > 0 {
		b.window = u.ContextLimit
	}
	if u.Compacted {
		b.after = u.ContextTokens
		// The request right before this asked for the summary, whether or
		// not its count is marked as one.
		if n := len(b.r.Requests); n > 0 && len(b.asked) == 0 && b.conv == n-1 && len(b.r.Requests[n-1].Calls) == 0 {
			b.demote(n - 1)
		}
		return
	}
	req := Request{
		Request: u.Request, Model: u.Model,
		InputTokens: u.Input + u.CacheRead + u.CacheWrite, CachedInputTokens: u.CacheRead, CacheWriteInputTokens: u.CacheWrite,
		CacheReported: u.CacheReported, OutputTokens: u.Output, ContextTokens: u.ContextTokens,
	}
	req.Started, req.FirstByte, req.Ended = stamp(u.Started), stamp(u.FirstByte), stamp(u.Ended)
	b.request(req, u.CostUSD)
}

// demote makes request i, read as the conversation's own, the summary
// request it was.
func (b *builder) demote(i int) {
	b.r.Requests[i].Request = proto.RequestSummary
	b.r.traj.summaryRequest()
	b.r.Requests[i].Reasoning, b.r.Requests[i].TextBytes = nil, nil
	b.asked = append(b.asked, b.r.Requests[i].N)
	b.conv = -1
	for j := i - 1; j >= 0; j-- {
		if b.r.Requests[j].Request == "" {
			b.conv = j
			break
		}
	}
}

// request adds an answered request. One of the conversation's own takes the
// answer text and the reasoning read since the request before it. cost is
// the run's cost so far as the harness said it with the request.
func (b *builder) request(req Request, cost float64) {
	defer func() { b.r.traj.request(b.r.Requests[len(b.r.Requests)-1], cost) }()
	req.N = len(b.r.Requests) + 1
	if req.Started != nil && req.Ended != nil {
		b.timed = true
		took := req.Ended.Sub(*req.Started).Milliseconds()
		req.TookMS = &took
		if req.FirstByte != nil {
			wait := req.FirstByte.Sub(*req.Started).Milliseconds()
			req.WaitMS = &wait
		}
	}
	if req.Request != "" {
		b.asked = append(b.asked, req.N)
		b.r.Requests = append(b.r.Requests, req)
		return
	}
	if b.full {
		reasoned, text := b.reasoning, b.text.Len()
		req.Reasoning, req.TextBytes = &reasoned, &text
	}
	b.add(AddedAnswer, "", b.answerBytes)
	b.add(AddedReasoning, "", b.reasoningBytes)
	b.reasoning, b.answerBytes, b.reasoningBytes = false, 0, 0
	b.text.Reset()
	b.flush()
	b.r.Requests = append(b.r.Requests, req)
	b.conv = len(b.r.Requests) - 1
}

func stamp(s string) *time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return nil
	}
	return &t
}

func (b *builder) answer(text string) {
	b.r.traj.reply(text)
	b.text.WriteString(text)
	b.said.WriteString(text)
	b.answerBytes += len(text)
}

// counted adds a harness's count of one request, as its adapter or its
// session tells it, with the model's window where it gives one. A count
// with no input and no output is not a request's: it is a size after a
// summary, or a total with no split.
func (b *builder) counted(req Request, window int64, cost float64) {
	if window > 0 {
		b.window = window
	}
	if req.InputTokens > 0 || req.OutputTokens > 0 {
		b.request(req, cost)
	}
}

// drop forgets the reply being read: its request failed before the reply
// was whole, and nothing of it joined the conversation.
func (b *builder) drop() {
	b.r.traj.drop()
	b.text.Reset()
	b.said.Reset()
	b.reasoning, b.answerBytes, b.reasoningBytes = false, 0, 0
}

// flush writes the answer text read so far to the transcript as one turn.
func (b *builder) flush() {
	if strings.TrimSpace(b.said.String()) != "" {
		b.r.log = append(b.r.log, session.Event{Kind: session.KindAssistantTurn, Text: b.said.String()})
	}
	b.said.Reset()
}

func (b *builder) add(what, tool string, n int) {
	b.added[Added{What: what, Tool: tool}] += int64(n)
}

func (b *builder) tool(name string) *Tool {
	t := b.tools[name]
	if t == nil {
		t = &Tool{Name: name}
		b.tools[name] = t
		b.order = append(b.order, name)
	}
	return t
}

// call reads one call. arguments is nil when the events do not hold them.
func (b *builder) call(id, tool string, arguments json.RawMessage) {
	b.flush()
	b.r.traj.call(id, tool, arguments)
	b.r.log = append(b.r.log, session.Event{Kind: session.KindToolCall, Text: tool})
	b.tool(tool).Calls++
	n := 0
	if b.full && b.conv >= 0 {
		b.r.Requests[b.conv].Calls = append(b.r.Requests[b.conv].Calls, tool)
		n = b.r.Requests[b.conv].N
	}
	c := &call{tool: tool}
	if arguments != nil {
		b.add(AddedArguments, "", len(arguments))
		same := canonical(arguments)
		key := tool + "\x00" + same
		g := b.groups[key]
		if g == nil {
			g = &group{tool: tool, arguments: same, results: map[[sha256.Size]byte]bool{}}
			b.groups[key] = g
			b.gorder = append(b.gorder, key)
		}
		g.requests = append(g.requests, n)
		c.group = g
	}
	b.open[id] = c
}

// canonical is a call's arguments written one way, so that two calls with
// the same arguments compare equal however each was spaced or ordered.
func canonical(raw json.RawMessage) string {
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&v) != nil {
		return string(raw)
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if enc.Encode(v) != nil {
		return string(raw)
	}
	return strings.TrimSpace(out.String())
}

// result reads one call's result. held says the events hold its text.
func (b *builder) result(id, tool, text string, held, failed bool, tookMS *int64) {
	b.r.traj.result(id, tool, text, held, failed, tookMS)
	c := b.open[id]
	delete(b.open, id)
	if tool == "" && c != nil {
		tool = c.tool
	}
	if tool == "" {
		// A result that names no tool and answers no call the events hold.
		return
	}
	t := b.tool(tool)
	if failed {
		t.Failed++
	}
	if tookMS != nil {
		b.durations = true
		t.Timed++
		t.TotalMS += *tookMS
		t.LongestMS = max(t.LongestMS, *tookMS)
	}
	if !held {
		b.unheld++
		return
	}
	t.ResultBytes += int64(len(text))
	b.add(AddedResult, tool, len(text))
	if c != nil && c.group != nil {
		c.group.results[sha256.Sum256([]byte(text))] = true
		c.group.read++
	}
}

// warning reads one thing the Agentry harness says it did.
func (b *builder) warning(ev proto.Event) {
	last := 0
	if b.conv >= 0 {
		last = b.r.Requests[b.conv].N
	}
	switch ev.Code {
	case proto.WarnCompaction, proto.WarnCompactionFailed:
		s := Summary{
			AfterRequest: last, Reason: ev.Reason, Streak: ev.Streak, Failed: ev.Code == proto.WarnCompactionFailed,
			Requests: b.asked, Words: ev.Text, Text: ev.Summary,
		}
		if !s.Failed {
			s.TokensAfter = b.after
			b.add(AddedSummary, "", len(ev.Summary))
		}
		b.r.Summaries = append(b.r.Summaries, s)
		b.asked, b.after = nil, 0
		b.r.traj.system(cmpText(ev.Summary, ev.Text), time.Time{}, compactionExtra(ev.Code, ev.Reason, ev.Streak, ev.Text, ev.Summary != ""))
		return
	case proto.WarnLengthRecovery:
		if b.conv >= 0 {
			b.r.Requests[b.conv].Cut = ev.Reason
		}
	case proto.WarnRetry:
		b.drop()
	}
	n := Notice{
		AfterRequest: len(b.r.Requests), Code: ev.Code, Reason: ev.Reason, Tool: ev.Tool, Count: ev.Count,
		Class: ev.Class, Status: ev.Status, WaitMS: ev.WaitMs, Words: ev.Text,
	}
	b.r.Notices = append(b.r.Notices, n)
	b.r.traj.system(ev.Text, time.Time{}, noticeExtra(n))
}

func (b *builder) failure(f Failure) {
	b.flush()
	extra := map[string]any{"error": true}
	if f.Class != "" {
		extra["class"] = f.Class
	}
	if f.Status != 0 {
		extra["status"] = f.Status
	}
	b.r.traj.system(f.Words, time.Time{}, extra)
	b.r.Ending.Errors = append(b.r.Ending.Errors, f)
	b.r.log = append(b.r.log, session.Event{Kind: session.KindError, Text: f.Words})
}

// otherLine reads one line of another harness through its adapter, which
// names the kinds of event every harness has.
func (b *builder) otherLine(line []byte) bool {
	for _, ev := range b.other.Events(line) {
		switch ev.Kind {
		case adapter.EventAssistantText:
			if !ev.Delta && b.said.Len() > 0 {
				b.flush()
				b.r.traj.flush()
			}
			b.said.WriteString(ev.Text)
			b.r.traj.reply(ev.Text)
		case adapter.EventToolCall:
			b.call(ev.CallID, ev.Tool, nil)
		case adapter.EventToolResult:
			var took *int64
			if ev.Timed {
				ms := ev.Duration.Milliseconds()
				took = &ms
			}
			b.result(ev.CallID, ev.Tool, ev.Text, !ev.Redacted, ev.Failed, took)
		case adapter.EventUsage:
			req := Request{
				Model: ev.Model, InputTokens: ev.InputTokens, CachedInputTokens: ev.CachedInputTokens,
				CacheWriteInputTokens: ev.CacheWriteInputTokens, CacheReported: ev.CacheReported,
				OutputTokens: ev.OutputTokens, ContextTokens: ev.ContextTokens,
			}
			if !ev.Started.IsZero() && !ev.Ended.IsZero() {
				req.Started, req.Ended = &ev.Started, &ev.Ended
				if !ev.FirstByte.IsZero() {
					req.FirstByte = &ev.FirstByte
				}
			}
			b.counted(req, ev.ContextLimit, ev.CostUSD)
		case adapter.EventCompaction:
			b.r.Summaries = append(b.r.Summaries, Summary{AfterRequest: len(b.r.Requests), Reason: ev.Text})
			b.r.traj.system(ev.Text, time.Time{}, map[string]any{"compaction": true})
		case adapter.EventLoopNudge, adapter.EventLengthRecovery, adapter.EventAnswerCut, adapter.EventEmptyAnswer,
			adapter.EventResultsCleared, adapter.EventModelRetry:
			n := Notice{AfterRequest: len(b.r.Requests), Code: string(ev.Kind), Words: ev.Text}
			b.r.Notices = append(b.r.Notices, n)
			b.r.traj.system(ev.Text, time.Time{}, noticeExtra(n))
		case adapter.EventError, adapter.EventOutOfCredits, adapter.EventPlanLimit, adapter.EventOrgPolicy:
			b.failure(Failure{Class: string(ev.Kind), Words: ev.Text})
		}
	}
	return true
}

// finish closes the report once every event is read.
func (b *builder) finish() {
	r := b.r
	b.flush()
	r.traj.flush()
	r.blind, r.full = b.blind, b.full
	// The envelope names the mode of a session. A run that took one task
	// and ended is told by its events, which are the harness's own.
	if r.Run.Mode == "" && !b.inSession {
		r.Run.Mode = session.ModeAutonomous
	}
	r.env.Harness.Mode = r.Run.Mode

	for _, name := range b.order {
		r.Tools = append(r.Tools, *b.tools[name])
	}
	sort.SliceStable(r.Tools, func(i, j int) bool { return r.Tools[i].Calls > r.Tools[j].Calls })

	if b.full {
		for _, key := range b.gorder {
			g := b.groups[key]
			if len(g.requests) < 2 {
				continue
			}
			r.Repeats = append(r.Repeats, Repeat{
				Tool: g.tool, Arguments: clip(g.arguments, maxArguments), Calls: len(g.requests),
				AfterRequests: g.requests, Results: len(g.results), ResultsRead: g.read,
			})
		}
		sort.SliceStable(r.Repeats, func(i, j int) bool { return r.Repeats[i].Calls > r.Repeats[j].Calls })
		if r.Repeats == nil {
			r.Repeats = []Repeat{}
		}

		re := &Reasoning{Without: []int{}}
		for _, q := range r.Requests {
			switch {
			case q.Request != "":
			case q.Reasoning != nil && *q.Reasoning:
				re.Replies++
				re.With++
			default:
				re.Replies++
				re.Without = append(re.Without, q.N)
			}
		}
		r.Reasoning = re
	}

	b.add(AddedTask, "", len(r.task))
	r.Conversation = b.conversation()
	b.log()
	b.missing()
}

// conversation is the conversation's size over the run, nil when no request
// said how large it was.
func (b *builder) conversation() *Conversation {
	r := b.r
	c := &Conversation{WindowTokens: b.window}
	var reported, cached int64
	sized := false
	for _, q := range r.Requests {
		c.InputTokens += q.InputTokens
		if q.CacheReported {
			reported += q.InputTokens
			cached += q.CachedInputTokens
		}
		if q.ContextTokens <= 0 {
			continue
		}
		if !sized {
			c.FirstTokens = q.ContextTokens
			sized = true
		}
		c.PeakTokens = max(c.PeakTokens, q.ContextTokens)
		c.LastTokens = q.ContextTokens
	}
	if !sized {
		return nil
	}
	if reported > 0 {
		share := float64(cached) / float64(reported)
		c.CachedInputTokens, c.CachedShare, c.reported = &cached, &share, reported
	}
	if !b.full {
		return c
	}
	var total int64
	for _, n := range b.added {
		total += n
	}
	for what, n := range b.added {
		if n == 0 {
			continue
		}
		what.Bytes, what.Share = n, float64(n)/float64(total)
		c.Added = append(c.Added, what)
	}
	sort.Slice(c.Added, func(i, j int) bool {
		x, y := c.Added[i], c.Added[j]
		if x.Bytes != y.Bytes {
			return x.Bytes > y.Bytes
		}
		return x.What+"\x00"+x.Tool < y.What+"\x00"+y.Tool
	})
	return c
}

// log opens the transcript with the task and closes it with how the run
// ended.
func (b *builder) log() {
	r := b.r
	if b.inSession {
		// A session's events hold each turn of the person's.
		r.log = append(r.log, session.Event{Kind: session.KindSessionEnd, Reason: session.EndReason(cmp.Or(r.Ending.Session, r.Ending.Reason, r.Run.Outcome()))})
		return
	}
	first := session.Event{Kind: session.KindUserTurn, Text: r.task}
	if strings.TrimSpace(r.task) == "" {
		first.Synthetic = true
		first.Text = "No task was given."
		if r.taskSent != "" {
			first.Text = "No task was given. Sent in its place: " + r.taskSent
		}
	}
	ended := cmp.Or(r.Ending.Reason, r.Run.Outcome())
	r.log = append(append([]session.Event{first}, r.log...), session.Event{Kind: session.KindSessionEnd, Reason: session.EndReason(ended)})
}

// missing names what the report leaves out, and why.
func (b *builder) missing() {
	r := b.r
	if len(r.Requests) == 0 {
		r.miss("the model requests", b.why("no count of a model request"))
	}
	if !b.timed && len(r.Requests) > 0 {
		r.miss("when each request was sent and answered", b.why("no times for a request"))
	}
	if b.blind && len(r.Tools) > 0 {
		r.miss("how many calls failed", "a session of the harness "+r.Run.Harness+" keeps each call's name and not how it went")
	}
	if !b.durations && len(r.Tools) > 0 && !b.blind {
		r.miss("how long each tool took", b.why("no duration for a call"))
	}
	if b.unheld > 0 && b.full {
		r.miss("the size of some results", plural(b.unheld, "result was passed to the model as the tool sent it, and the events leave its text out", "results were passed to the model as the tool sent them, and the events leave their text out"))
	}
	if r.Conversation == nil && len(r.Requests) > 0 {
		r.miss("how the conversation grew", b.why("no size for the conversation"))
	}
	if b.full {
		return
	}
	if len(r.Requests) > 0 && (r.Conversation == nil || r.Conversation.CachedShare == nil) {
		r.miss("the share of the input read from the provider's cache", b.why("no count of the input read from a cache"))
	}
	if r.Ending.Reason == "" {
		r.miss("why the last turn ended", b.why("no reason for a turn's end"))
	}
	why := "only the events of the Agentry harness are read for it, and this run was made by the harness " + r.Run.Harness
	r.miss("the calls made again with the same arguments", why)
	r.miss("the replies that carried no reasoning", why)
	r.miss("what was added to the conversation", why)
	r.miss("each summary's text", why)
}

// why words a gap. For the Agentry harness it is the version that made the
// run that kept no such figure. For another harness it is what is read of
// its events, which may be less than they hold.
func (b *builder) why(gap string) string {
	if b.full {
		return "the version of agentry that made this run kept " + gap
	}
	return "this run was made by the harness " + b.r.Run.Harness + ", and what agentry reads of its events holds " + gap
}

// maxArguments is the most of a call's arguments a repeat shows.
const maxArguments = 200

// clip cuts s after at most n bytes, at a character's start, and marks the
// cut.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut] + "…"
}
