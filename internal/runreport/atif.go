package runreport

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/blaktron/agentry-cli/pkg/runner/session"
)

// ATIFVersion is the version of the Agent Trajectory Interchange Format an
// export is written in.
const ATIFVersion = "ATIF-v1.8"

// Trajectory is a finished run in the Agent Trajectory Interchange Format:
// the task, each model reply with its reasoning, its tool calls and their
// results, and what the runtime did between them, in order, with each
// request's tokens and cost and the run's totals. The fields are the
// format's own.
type Trajectory struct {
	SchemaVersion string         `json:"schema_version"`
	SessionID     string         `json:"session_id,omitempty"`
	Agent         Agent          `json:"agent"`
	Steps         []Step         `json:"steps"`
	Notes         string         `json:"notes,omitempty"`
	FinalMetrics  *FinalMetrics  `json:"final_metrics,omitempty"`
	Extra         map[string]any `json:"extra,omitempty"`
}

// Agent is the harness that made the run and the model it was given.
type Agent struct {
	Name      string         `json:"name"`
	Version   string         `json:"version"`
	ModelName string         `json:"model_name,omitempty"`
	Extra     map[string]any `json:"extra,omitempty"`
}

// The originators of a step.
const (
	SourceUser   = "user"
	SourceAgent  = "agent"
	SourceSystem = "system"
)

// Step is one thing that happened in the run: a message of the person's, a
// reply of the model's with the calls it made and their results, or an
// act of the runtime's.
type Step struct {
	StepID           int            `json:"step_id"`
	Timestamp        string         `json:"timestamp,omitempty"`
	Source           string         `json:"source"`
	ModelName        string         `json:"model_name,omitempty"`
	Message          string         `json:"message"`
	ReasoningContent string         `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall     `json:"tool_calls,omitempty"`
	Observation      *Observation   `json:"observation,omitempty"`
	Metrics          *Metrics       `json:"metrics,omitempty"`
	LLMCallCount     *int           `json:"llm_call_count,omitempty"`
	Extra            map[string]any `json:"extra,omitempty"`
}

// ToolCall is one call a reply made.
type ToolCall struct {
	ToolCallID   string          `json:"tool_call_id"`
	FunctionName string          `json:"function_name"`
	Arguments    json.RawMessage `json:"arguments"`
	Extra        map[string]any  `json:"extra,omitempty"`
}

// Observation is the results of a reply's calls.
type Observation struct {
	Results []ObservationResult `json:"results"`
}

// ObservationResult is one call's result. Content is nil when the run's
// record does not hold the result's text.
type ObservationResult struct {
	SourceCallID string         `json:"source_call_id,omitempty"`
	Content      *string        `json:"content,omitempty"`
	Extra        map[string]any `json:"extra,omitempty"`
}

// Metrics is one model request's tokens and cost. PromptTokens counts the
// whole input, the part read from the provider's cache included.
type Metrics struct {
	PromptTokens     *int64         `json:"prompt_tokens,omitempty"`
	CompletionTokens *int64         `json:"completion_tokens,omitempty"`
	CachedTokens     *int64         `json:"cached_tokens,omitempty"`
	CostUSD          *float64       `json:"cost_usd,omitempty"`
	Extra            map[string]any `json:"extra,omitempty"`
}

// FinalMetrics is the run's totals.
type FinalMetrics struct {
	TotalPromptTokens     *int64         `json:"total_prompt_tokens,omitempty"`
	TotalCompletionTokens *int64         `json:"total_completion_tokens,omitempty"`
	TotalCachedTokens     *int64         `json:"total_cached_tokens,omitempty"`
	TotalCostUSD          *float64       `json:"total_cost_usd,omitempty"`
	TotalSteps            int            `json:"total_steps"`
	Extra                 map[string]any `json:"extra,omitempty"`
}

// LoadTrajectory reads the run in folder dir as a trajectory, and says what
// the run's record did not hold for it.
func LoadTrajectory(dir string) (*Trajectory, []Unavailable, error) {
	r, err := load(dir, true)
	if err != nil {
		return nil, nil, err
	}
	return r.trajectory()
}

// trajectory is the report's run as a trajectory.
func (r *Report) trajectory() (*Trajectory, []Unavailable, error) {
	t := r.traj
	steps := t.steps
	if !t.inSession {
		task := Step{Source: SourceUser, Message: r.task, Timestamp: stampText(r.Run.Started)}
		if strings.TrimSpace(r.task) == "" {
			task.Message = "No task was given."
			if r.taskSent != "" {
				task.Message = "No task was given. Sent in its place: " + r.taskSent
			}
			task.Extra = map[string]any{"synthetic": true}
		}
		steps = append([]Step{task}, steps...)
	}
	for i := range steps {
		steps[i].StepID = i + 1
	}

	gaps := r.exportGaps()
	out := &Trajectory{
		SchemaVersion: ATIFVersion,
		SessionID:     r.Run.RunID,
		Agent: Agent{
			Name:      r.Run.Harness,
			Version:   cmpText(r.env.Harness.Image, "unknown"),
			ModelName: r.Run.Model,
		},
		Steps:        steps,
		FinalMetrics: r.finalMetrics(len(steps)),
	}
	if out.Agent.Name == "" {
		out.Agent.Name = "unknown"
	}
	run := map[string]any{"outcome": r.Run.Outcome()}
	if r.Run.Ref != "" {
		run["quickagent"] = r.Run.Ref
	}
	if r.Run.ExitClass != "" && r.Run.Status != "ok" {
		run["exit_class"] = r.Run.ExitClass
	}
	if r.Run.Mode != "" {
		run["mode"] = r.Run.Mode
	}
	if reason := cmpText(r.Ending.Session, r.Ending.Reason); reason != "" {
		run["ending"] = reason
	}
	if len(gaps) > 0 {
		missing := make([]map[string]string, 0, len(gaps))
		words := make([]string, 0, len(gaps))
		for _, g := range gaps {
			missing = append(missing, map[string]string{"what": g.What, "why": g.Why})
			words = append(words, g.What+" ("+g.Why+")")
		}
		run["not_in_record"] = missing
		out.Notes = "Not in the run's record, so not in this trajectory: " + strings.Join(words, "; ") + "."
	}
	out.Extra = map[string]any{"agentry_run": run}
	return out, gaps, nil
}

// finalMetrics is the run's totals from its requests: none of a kind no
// request counted.
func (r *Report) finalMetrics(steps int) *FinalMetrics {
	m := &FinalMetrics{TotalSteps: steps}
	var in, out, cached int64
	var cacheKnown bool
	for _, q := range r.Requests {
		in += q.InputTokens
		out += q.OutputTokens
		if q.CacheReported {
			cacheKnown = true
			cached += q.CachedInputTokens
		}
	}
	if len(r.Requests) > 0 {
		m.TotalPromptTokens, m.TotalCompletionTokens = &in, &out
		if cacheKnown {
			m.TotalCachedTokens = &cached
		}
	}
	if c := roundCost(r.traj.cost); c > 0 {
		m.TotalCostUSD = &c
	}
	return m
}

// exportGaps names what a trajectory of the run cannot hold because the
// run's record does not.
func (r *Report) exportGaps() []Unavailable {
	t := r.traj
	var gaps []Unavailable
	miss := func(what, why string) { gaps = append(gaps, Unavailable{What: what, Why: why}) }
	// What the record never holds, whichever harness made the run.
	miss("the tools' definitions", "a run's record names the tools a reply called, not how each was described to the model")
	if !r.full {
		why := "this run was made by the harness " + r.Run.Harness + ", and what agentry reads of its events holds no "
		if t.calls > 0 {
			miss("the calls' arguments", why+"arguments; each call's arguments are written as {}")
		}
		miss("the model's reasoning", why+"reasoning")
	}
	if r.blind && t.calls > 0 {
		miss("the calls' results", "a session of the harness "+r.Run.Harness+" keeps each call's name and not its result")
	}
	if t.unheld > 0 {
		miss("the text of some results", plural(t.unheld, "result was passed to the model as the tool sent it, and the run's events leave its text out", "results were passed to the model as the tool sent them, and the run's events leave their text out"))
	}
	if t.unpaired > 0 {
		miss("which call some results answer", plural(t.unpaired, "result names no call the events hold", "results name no call the events hold"))
	}
	if len(r.Requests) == 0 {
		miss("the model requests' tokens", "the run's events count no model request")
	} else if !t.timed {
		miss("when each request was sent", "the run's events give no time for a request")
	}
	for _, u := range r.Unavailable {
		switch u.What {
		case "the task", "some events", "the last event":
			gaps = append(gaps, u)
		}
	}
	return gaps
}

// trajectoryBuilder builds a run's steps as its events are read. A nil one
// builds nothing, so reading a run for its report holds no results' text.
type trajectoryBuilder struct {
	steps []Step
	// text and thought are the reply being read, not yet a step.
	text, thought strings.Builder
	// open is the index of the step the next call joins, -1 when none
	// does; answered says that step's request has been counted.
	open     int
	answered bool
	// waiting are the calls not yet answered, by the id the events gave
	// them, oldest first; used are the ids a call has had.
	waiting map[string][]callRef
	used    map[string]bool
	// calls counts the calls; unheld the results whose text the events
	// leave out, unpaired those that answer no call.
	calls, unheld, unpaired int
	// cost is the run's cost so far as the harness last said it.
	cost      float64
	timed     bool
	inSession bool
}

func newTrajectoryBuilder() *trajectoryBuilder {
	return &trajectoryBuilder{open: -1, waiting: map[string][]callRef{}, used: map[string]bool{}}
}

// reply adds a piece of the reply's text.
func (t *trajectoryBuilder) reply(text string) {
	if t == nil {
		return
	}
	t.text.WriteString(text)
}

// reasoning adds a piece of the reply's reasoning.
func (t *trajectoryBuilder) reasoning(text string) {
	if t == nil {
		return
	}
	t.thought.WriteString(text)
}

// drop forgets the reply being read: its request failed and is sent again.
func (t *trajectoryBuilder) drop() {
	if t == nil {
		return
	}
	t.text.Reset()
	t.thought.Reset()
}

// pending says a reply has been read that is no step yet.
func (t *trajectoryBuilder) pending() bool {
	return strings.TrimSpace(t.text.String()) != "" || strings.TrimSpace(t.thought.String()) != ""
}

// flush makes the reply being read a step of its own, which the calls that
// follow join.
func (t *trajectoryBuilder) flush() {
	if t == nil || !t.pending() {
		return
	}
	t.steps = append(t.steps, Step{Source: SourceAgent, Message: t.text.String(), ReasoningContent: t.thought.String()})
	t.text.Reset()
	t.thought.Reset()
	t.open, t.answered = len(t.steps)-1, false
}

// request counts a model request: it closes the reply being read, or a
// reply already a step that no request has counted yet, or stands as a
// step of its own. cost is the run's cost so far as the harness said it.
func (t *trajectoryBuilder) request(q Request, cost float64) {
	if t == nil {
		return
	}
	if t.pending() || t.open < 0 || t.answered {
		t.steps = append(t.steps, Step{Source: SourceAgent, Message: t.text.String(), ReasoningContent: t.thought.String()})
		t.text.Reset()
		t.thought.Reset()
		t.open = len(t.steps) - 1
	}
	t.answered = true
	s := &t.steps[t.open]
	one := 1
	s.LLMCallCount = &one
	s.ModelName = q.Model
	if q.Started != nil {
		t.timed = true
		s.Timestamp = stampText(*q.Started)
	}
	in, out := q.InputTokens, q.OutputTokens
	m := &Metrics{PromptTokens: &in, CompletionTokens: &out}
	if q.CacheReported {
		cached := q.CachedInputTokens
		m.CachedTokens = &cached
	}
	if cost > t.cost {
		spent := roundCost(cost - t.cost)
		m.CostUSD = &spent
		t.cost = cost
	}
	extra := map[string]any{}
	if q.CacheWriteInputTokens > 0 {
		extra["cache_write_tokens"] = q.CacheWriteInputTokens
	}
	if q.ContextTokens > 0 {
		extra["context_tokens"] = q.ContextTokens
	}
	if q.TookMS != nil {
		extra["took_ms"] = *q.TookMS
	}
	if q.WaitMS != nil {
		extra["first_byte_ms"] = *q.WaitMS
	}
	if len(extra) > 0 {
		m.Extra = extra
	}
	s.Metrics = m
	if q.Request != "" {
		s.Extra = map[string]any{"request": q.Request}
	}
}

// summaryRequest marks the step of a request first read as the
// conversation's own as the request for a summary it was.
func (t *trajectoryBuilder) summaryRequest() {
	if t == nil || t.open < 0 {
		return
	}
	t.steps[t.open].Extra = map[string]any{"request": "summary"}
}

// call adds a call to the reply that made it. arguments is nil when the
// events do not hold them.
func (t *trajectoryBuilder) call(id, tool string, arguments json.RawMessage) {
	if t == nil {
		return
	}
	t.flush()
	if t.open < 0 {
		// A call no reply is known for: a step of its own. A call after
		// the results of earlier calls joins their reply, since a harness
		// that runs a reply's calls one at a time reports each result
		// before the next call; a new reply starts with its text or its
		// request.
		t.steps = append(t.steps, Step{Source: SourceAgent})
		t.open, t.answered = len(t.steps)-1, false
	}
	t.calls++
	c := ToolCall{ToolCallID: id, FunctionName: tool, Arguments: objectArguments(arguments)}
	if id == "" || t.used[id] {
		// The format names each call once: a call the events give no id,
		// or an id an earlier call had, is given one of the export's.
		c.ToolCallID = fmt.Sprintf("call-%d", t.calls)
		c.Extra = map[string]any{"id_given_by_export": true}
	}
	if arguments == nil {
		c.Extra = withExtra(c.Extra, "arguments_recorded", false)
	} else if !isObject(arguments) {
		c.Extra = withExtra(c.Extra, "arguments_not_an_object", true)
	}
	s := &t.steps[t.open]
	s.ToolCalls = append(s.ToolCalls, c)
	if id != "" {
		t.used[id] = true
		t.waiting[id] = append(t.waiting[id], callRef{step: t.open, id: c.ToolCallID})
	}
}

// callRef is a call waiting for its result: its step and the id the
// export gave it.
type callRef struct {
	step int
	id   string
}

// result adds a call's result to the step that made the call: the first
// call of its id not yet answered, or, when the events give no id, the
// first call of its tool not yet answered. held says the events hold its
// text.
func (t *trajectoryBuilder) result(id, tool, text string, held, failed bool, tookMS *int64) {
	if t == nil {
		return
	}
	at, callID := -1, ""
	if w := t.waiting[id]; id != "" && len(w) > 0 {
		at, callID = w[0].step, w[0].id
		t.waiting[id] = w[1:]
	} else if id == "" {
		at, callID = t.unanswered(tool)
	}
	r := ObservationResult{SourceCallID: callID}
	if held {
		r.Content = &text
	} else {
		t.unheld++
		r.Extra = map[string]any{"content_recorded": false}
	}
	if failed {
		r.Extra = withExtra(r.Extra, "failed", true)
	}
	if tookMS != nil {
		r.Extra = withExtra(r.Extra, "duration_ms", *tookMS)
	}
	if at < 0 {
		t.unpaired++
		if t.open < 0 {
			t.steps = append(t.steps, Step{Source: SourceAgent})
			t.open, t.answered = len(t.steps)-1, false
		}
		at = t.open
		if tool != "" {
			r.Extra = withExtra(r.Extra, "tool", tool)
		}
	}
	s := &t.steps[at]
	if s.Observation == nil {
		s.Observation = &Observation{}
	}
	s.Observation.Results = append(s.Observation.Results, r)
}

// unanswered is the step and id of the first call of tool, from the latest
// reply back, that no result has answered yet.
func (t *trajectoryBuilder) unanswered(tool string) (int, string) {
	if tool == "" {
		return -1, ""
	}
	for i := len(t.steps) - 1; i >= 0; i-- {
		s := t.steps[i]
		if s.Source != SourceAgent {
			continue
		}
		answered := map[string]bool{}
		if s.Observation != nil {
			for _, r := range s.Observation.Results {
				answered[r.SourceCallID] = true
			}
		}
		for _, c := range s.ToolCalls {
			if c.FunctionName == tool && !answered[c.ToolCallID] {
				return i, c.ToolCallID
			}
		}
	}
	return -1, ""
}

// system adds an act of the runtime's.
func (t *trajectoryBuilder) system(message string, at time.Time, extra map[string]any) {
	if t == nil {
		return
	}
	t.flush()
	t.steps = append(t.steps, Step{Source: SourceSystem, Message: message, Timestamp: stampText(at), Extra: extra})
	// What comes after it is after it: a call that follows joins no reply
	// before it.
	t.open = -1
}

// user adds a message the harness was sent.
func (t *trajectoryBuilder) user(ev session.Event) {
	if t == nil {
		return
	}
	t.flush()
	s := Step{Source: SourceUser, Message: ev.Text, Timestamp: stampText(ev.Time)}
	if ev.Kind == session.KindSteer {
		s.Extra = withExtra(s.Extra, "during_turn", true)
	}
	if ev.Synthetic || ev.Upkeep || ev.Task != "" {
		s.Extra = withExtra(s.Extra, "from_runtime", true)
	}
	t.steps = append(t.steps, s)
	t.open = -1
}

// assistantTurn adds a reply a session kept whole.
func (t *trajectoryBuilder) assistantTurn(text string, at time.Time) {
	if t == nil {
		return
	}
	t.flush()
	t.steps = append(t.steps, Step{Source: SourceAgent, Message: text, Timestamp: stampText(at)})
	t.open, t.answered = len(t.steps)-1, false
}

// objectArguments is a call's arguments as the format wants them, an
// object: arguments the events do not hold are an empty one, and arguments
// that are not an object are held under "value".
func objectArguments(raw json.RawMessage) json.RawMessage {
	if raw == nil {
		return json.RawMessage(`{}`)
	}
	if isObject(raw) {
		var b bytes.Buffer
		if json.Compact(&b, raw) == nil {
			return b.Bytes()
		}
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		v = string(raw)
	}
	b, _ := json.Marshal(map[string]any{"value": v})
	return b
}

func isObject(raw json.RawMessage) bool {
	var v map[string]json.RawMessage
	return json.Unmarshal(raw, &v) == nil && v != nil
}

func withExtra(m map[string]any, key string, v any) map[string]any {
	if m == nil {
		m = map[string]any{}
	}
	m[key] = v
	return m
}

// roundCost is a cost in dollars to a millionth, which is finer than any
// provider bills and drops the noise of adding fractions.
func roundCost(usd float64) float64 { return math.Round(usd*1e6) / 1e6 }

// stampText is a time as the format writes it, ISO 8601 to the
// microsecond in UTC; nothing for a zero time.
func stampText(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02T15:04:05.000000Z")
}

func cmpText(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// runtimeWords is what a step says of an act of the runtime's a session
// recorded.
func runtimeWords(ev session.Event) string {
	switch ev.Kind {
	case session.KindPermissionGranted:
		return "Permission granted: " + ev.Text
	case session.KindPermissionDenied:
		return "Permission refused: " + ev.Text
	case session.KindInputAdded:
		return "File added to the inputs: " + cmpText(ev.Path, ev.Text)
	}
	return ev.Text
}

// compactionExtra is what a step of a summary that replaced the
// conversation says of it beside its text.
func compactionExtra(code, reason, streak, words string, summarized bool) map[string]any {
	m := map[string]any{"compaction": true}
	if code != "" {
		m["code"] = code
	}
	if reason != "" {
		m["reason"] = reason
	}
	if streak != "" {
		m["streak"] = streak
	}
	if summarized && words != "" {
		m["words"] = words
	}
	return m
}

// noticeExtra is what a step of a notice of the runtime's says of it beside
// its words.
func noticeExtra(n Notice) map[string]any {
	m := map[string]any{"notice": n.Code}
	if n.Reason != "" {
		m["reason"] = n.Reason
	}
	if n.Tool != "" {
		m["tool"] = n.Tool
	}
	if n.Count != 0 {
		m["count"] = n.Count
	}
	if n.Class != "" {
		m["class"] = n.Class
	}
	if n.Status != 0 {
		m["status"] = n.Status
	}
	if n.WaitMS != 0 {
		m["wait_ms"] = n.WaitMS
	}
	return m
}
