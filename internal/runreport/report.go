// Package runreport reads what a finished run did from its output folder:
// the model requests in order, the tools called, the calls made again with
// the same arguments, the replies that carried no reasoning, how the
// conversation grew, each summary and each notice of the runtime, and how
// the run ended. It reads the run's envelope and the events its harness
// wrote, which the run kept already masked, and changes nothing unless it
// is asked for the transcript.
//
// The Agentry harness's events hold all of that. Another harness's events
// are read as far as they go, and the report names what they do not say.
package runreport

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/blaktron/agentry-cli/internal/pastruns"
	"github.com/blaktron/agentry-cli/pkg/runner/adapter"
	"github.com/blaktron/agentry-cli/pkg/runner/receipt"
	"github.com/blaktron/agentry-cli/pkg/runner/session"
)

// Version names the report's shape.
const Version = "run-report/v1"

// The files of a run folder the report reads.
const (
	resultFile = "result.json"
	eventsFile = "receipts/events.ndjson"
	taskFile   = "receipts/task.txt"
	metaFile   = "receipts/meta.json"
	// TranscriptFile is where a run's transcript is kept, in its folder.
	TranscriptFile = "receipts/transcript.md"
)

// Report is what one finished run did.
type Report struct {
	// Agentry is Version.
	Agentry string `json:"agentry"`
	Run     Run    `json:"run"`
	// Requests are the model requests in the order they were answered.
	Requests []Request `json:"requests"`
	// Tools are the tools called, most calls first.
	Tools []Tool `json:"tools"`
	// Repeats are the calls made more than once with the same arguments,
	// most calls first. Absent when the events do not hold the arguments.
	Repeats []Repeat `json:"repeats,omitempty"`
	// Reasoning counts the replies that carried reasoning. Absent when the
	// events do not say which reply a piece of reasoning belongs to.
	Reasoning *Reasoning `json:"reasoning,omitempty"`
	// Conversation is how large the conversation was and what was added to
	// it. Absent when no request reported its size.
	Conversation *Conversation `json:"conversation,omitempty"`
	// Summaries are the times the conversation was replaced by a summary of
	// it, and the times one was wanted and could not be made.
	Summaries []Summary `json:"summaries"`
	// Notices are what else the runtime did to keep the run going.
	Notices []Notice `json:"notices"`
	Ending  Ending   `json:"ending"`
	// Unavailable names each thing the report leaves out, and why.
	Unavailable []Unavailable `json:"unavailable"`

	env  receipt.Envelope
	task string
	// taskSent is what the run was sent when no task was given.
	taskSent string
	log      []session.Event
	// blind says the events do not say how each call went, and full that
	// they are the Agentry harness's.
	blind, full bool
	// traj builds the run's trajectory, when it is asked for.
	traj *trajectoryBuilder
}

// Run identifies the run.
type Run struct {
	pastruns.Run
	// Harness is the adapter that ran it and Model the model it was set up
	// with. Mode is a session's mode as its envelope names it, and
	// autonomous for a run that took one task and ended.
	Harness string `json:"harness"`
	Model   string `json:"model"`
	Mode    string `json:"mode,omitempty"`
}

// Request is one model request that was answered.
type Request struct {
	// N numbers the requests from 1.
	N int `json:"n"`
	// Request is "summary" for a request that asked for a summary of the
	// conversation, and empty for a request of the conversation itself.
	Request string `json:"request,omitempty"`
	// Model is the model that answered, as its server named it.
	Model string `json:"model,omitempty"`
	// Started, FirstByte and Ended are when the request was sent, when the
	// first byte of its reply was read and when the reply was whole.
	Started   *time.Time `json:"started,omitempty"`
	FirstByte *time.Time `json:"firstByte,omitempty"`
	Ended     *time.Time `json:"ended,omitempty"`
	// WaitMS is the time to the reply's first byte and TookMS to its end.
	WaitMS *int64 `json:"waitMs,omitempty"`
	TookMS *int64 `json:"tookMs,omitempty"`
	// InputTokens is the whole input; CachedInputTokens and
	// CacheWriteInputTokens are the parts of it the server read from its
	// cache and wrote to it, which are counts only with CacheReported.
	InputTokens           int64 `json:"inputTokens"`
	CachedInputTokens     int64 `json:"cachedInputTokens"`
	CacheWriteInputTokens int64 `json:"cacheWriteInputTokens"`
	CacheReported         bool  `json:"cacheReported"`
	OutputTokens          int64 `json:"outputTokens"`
	// ContextTokens is the size of the conversation as of this request,
	// zero when the harness did not say.
	ContextTokens int64 `json:"contextTokens"`
	// Reasoning says the reply carried reasoning, TextBytes how much answer
	// text it carried and Calls the tools it called, in order. They are
	// absent when the events do not say which reply each belongs to, and
	// from a request for a summary.
	Reasoning *bool    `json:"reasoning,omitempty"`
	TextBytes *int     `json:"textBytes,omitempty"`
	Calls     []string `json:"calls,omitempty"`
	// Cut says the reply stopped at the output limit, and in what: answer,
	// reasoning or tool call.
	Cut string `json:"cut,omitempty"`
}

// Tool is one tool's calls.
type Tool struct {
	Name   string `json:"name"`
	Calls  int    `json:"calls"`
	Failed int    `json:"failed"`
	// Timed is how many of the calls the harness timed; TotalMS and
	// LongestMS are over those.
	Timed     int   `json:"timed"`
	TotalMS   int64 `json:"totalMs"`
	LongestMS int64 `json:"longestMs"`
	// ResultBytes is the size of the results the events hold.
	ResultBytes int64 `json:"resultBytes"`
}

// Repeat is one call made more than once with the same arguments.
type Repeat struct {
	Tool string `json:"tool"`
	// Arguments are the call's arguments as the events hold them, cut to a
	// length that reads on one line.
	Arguments string `json:"arguments"`
	Calls     int    `json:"calls"`
	// AfterRequests is the request each of the calls was made in; zero is
	// a call the events hold before any request.
	AfterRequests []int `json:"afterRequests"`
	// Results is how many different results the calls had, among the
	// results the events hold; ResultsRead is how many they hold.
	Results     int `json:"results"`
	ResultsRead int `json:"resultsRead"`
}

// Reasoning counts the replies of the conversation by whether they carried
// reasoning. A request for a summary is not one of them.
type Reasoning struct {
	Replies int `json:"replies"`
	With    int `json:"with"`
	// Without is the request numbers of the replies that carried none.
	Without []int `json:"without"`
}

// Conversation is the conversation's size over the run.
type Conversation struct {
	// FirstTokens, PeakTokens and LastTokens are its size at the first
	// request, at its largest and at the last request.
	FirstTokens int64 `json:"firstTokens"`
	PeakTokens  int64 `json:"peakTokens"`
	LastTokens  int64 `json:"lastTokens"`
	// WindowTokens is the model's window as the harness knew it, zero when
	// it did not.
	WindowTokens int64 `json:"windowTokens,omitempty"`
	// InputTokens is the input of every request together. CachedInputTokens
	// is the part read from the provider's cache and CachedShare that part
	// as a share, over the requests whose server reported it; both are
	// absent when none did.
	InputTokens       int64    `json:"inputTokens"`
	CachedInputTokens *int64   `json:"cachedInputTokens,omitempty"`
	CachedShare       *float64 `json:"cachedShare,omitempty"`
	// Added is what the run added to the conversation by size, largest
	// first. Absent when the events do not hold it.
	Added []Added `json:"added,omitempty"`

	// reported is the input of the requests whose server reported its
	// cache.
	reported int64
}

// What a run adds to its conversation.
const (
	AddedTask      = "task"
	AddedResult    = "tool result"
	AddedAnswer    = "answer"
	AddedReasoning = "reasoning"
	AddedArguments = "call arguments"
	AddedSummary   = "summary"
)

// Added is one kind of thing added to the conversation.
type Added struct {
	// What is one of the Added constants; Tool names the tool of a result.
	What  string  `json:"what"`
	Tool  string  `json:"tool,omitempty"`
	Bytes int64   `json:"bytes"`
	Share float64 `json:"share"`
}

// Summary is one time the conversation was to be replaced by a summary.
type Summary struct {
	// AfterRequest is the last request of the conversation before it.
	AfterRequest int `json:"afterRequest"`
	// Reason is what set it off, in the harness's word, and Streak, for a
	// summary the loop ladder made, the kind of streak it answered.
	Reason string `json:"reason,omitempty"`
	Streak string `json:"streak,omitempty"`
	// Failed says no summary could be made and the conversation stayed.
	Failed bool `json:"failed"`
	// Requests are the requests that asked for the summary.
	Requests []int `json:"requests,omitempty"`
	// TokensAfter is the harness's estimate of the conversation after it.
	TokensAfter int64 `json:"tokensAfter,omitempty"`
	// Words is what the runtime said of it, and Text the summary itself.
	Words string `json:"words,omitempty"`
	Text  string `json:"text,omitempty"`
}

// Notice is one thing the runtime did to keep the run going.
type Notice struct {
	// AfterRequest is the last request answered before it; zero is before
	// the first.
	AfterRequest int `json:"afterRequest"`
	// Code names it in the harness's word, with Reason, Tool, Count, Class,
	// Status and WaitMS as the harness gave them.
	Code   string `json:"code"`
	Reason string `json:"reason,omitempty"`
	Tool   string `json:"tool,omitempty"`
	Count  int    `json:"count,omitempty"`
	Class  string `json:"class,omitempty"`
	Status int    `json:"status,omitempty"`
	WaitMS int    `json:"waitMs,omitempty"`
	Words  string `json:"words,omitempty"`
}

// Ending is how the run ended.
type Ending struct {
	// Reason is why the last turn ended, in the harness's word; empty when
	// the events do not say. Session is why a session ended.
	Reason  string `json:"reason,omitempty"`
	Session string `json:"session,omitempty"`
	// Turns is how many turns the events close.
	Turns int `json:"turns"`
	// Errors are the failures the harness reported.
	Errors []Failure `json:"errors,omitempty"`
}

// Failure is one failure the harness reported.
type Failure struct {
	Class  string `json:"class,omitempty"`
	Status int    `json:"status,omitempty"`
	Words  string `json:"words"`
}

// Unavailable is one thing the report leaves out.
type Unavailable struct {
	What string `json:"what"`
	Why  string `json:"why"`
}

// Find is the run folder a name means, like pastruns.Find, and says so when
// the folder is there and its run has not written its result.
func Find(dir, name string) (pastruns.Run, error) {
	r, err := pastruns.Find(dir, name)
	if err == nil {
		return r, nil
	}
	if name == "" {
		return pastruns.Run{}, err
	}
	folders := []string{name, filepath.Join(dir, name)}
	// A run folder's name ends in the start of its run's id.
	if entries, lerr := os.ReadDir(dir); lerr == nil && len(name) >= 4 {
		for _, e := range entries {
			if e.IsDir() && strings.HasSuffix(e.Name(), name) {
				folders = append(folders, filepath.Join(dir, e.Name()))
			}
		}
	}
	for _, folder := range folders {
		if unfinished(folder) {
			return pastruns.Run{}, fmt.Errorf("%s has no %s yet: its run is still working, or was stopped before it could write one, and only a finished run is shown", folder, resultFile)
		}
	}
	return pastruns.Run{}, err
}

// unfinished says folder is a run folder whose run has written no result:
// it has the receipts a run writes as it goes and no result file.
func unfinished(folder string) bool {
	if st, err := os.Stat(filepath.Join(folder, "receipts")); err != nil || !st.IsDir() {
		return false
	}
	_, err := os.Stat(filepath.Join(folder, resultFile))
	return errors.Is(err, os.ErrNotExist)
}

// Load reads the report of the run in folder dir.
func Load(dir string) (*Report, error) { return load(dir, false) }

// load reads the report of the run in folder dir, and its trajectory with
// it when trajectory is set.
func load(dir string, trajectory bool) (*Report, error) {
	run, err := pastruns.Read(dir)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(filepath.Join(dir, resultFile)) //nolint:gosec // the person's own run folder
	if err != nil {
		return nil, fmt.Errorf("read the run's result, %s: %w", filepath.Join(dir, resultFile), err)
	}
	r := &Report{Agentry: Version, Summaries: []Summary{}, Notices: []Notice{}, Requests: []Request{}, Tools: []Tool{}, Unavailable: []Unavailable{}}
	if err := json.Unmarshal(b, &r.env); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, resultFile), err)
	}
	r.Run = Run{Run: run, Harness: r.env.Harness.Adapter, Model: r.env.Harness.Model, Mode: r.env.Harness.Mode}
	if trajectory {
		r.traj = newTrajectoryBuilder()
	}

	var meta struct {
		Adapter string `json:"adapter"`
		Task    string `json:"task"`
	}
	if mb, merr := os.ReadFile(filepath.Join(dir, metaFile)); merr == nil { //nolint:gosec // the run's own receipts
		_ = json.Unmarshal(mb, &meta)
	}
	if r.Run.Harness == "" {
		r.Run.Harness = meta.Adapter
	}
	r.taskSent = meta.Task
	task, terr := os.ReadFile(filepath.Join(dir, taskFile)) //nolint:gosec // the run's own receipts
	r.task = string(task)

	f, err := os.Open(filepath.Join(dir, eventsFile)) //nolint:gosec // the run's own receipts
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%s has no %s, the record of what its run did, so there is nothing to show of it beyond what agentry runs lists", dir, eventsFile)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	build := newBuilder(r)
	if r.Run.Harness != adapter.AgentryHarnessAdapterName {
		if build.other, err = adapter.Get(r.Run.Harness); err != nil {
			return nil, fmt.Errorf("%s was run by the harness %q, which this version of agentry does not read", dir, r.Run.Harness)
		}
	}
	unread, cut, err := eachLine(f, build.line)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, eventsFile), err)
	}
	build.finish()
	if terr != nil && r.taskSent == "" && !build.inSession {
		r.miss("the task", "the run folder has no "+taskFile)
	}
	if unread > 0 {
		r.miss("some events", fmt.Sprintf("%d lines of %s are not events and were left out", unread, eventsFile))
	}
	if cut {
		r.miss("the last event", eventsFile+" ends in the middle of a line, so what the run did last is not in it")
	}
	return r, nil
}

func (r *Report) miss(what, why string) {
	r.Unavailable = append(r.Unavailable, Unavailable{What: what, Why: why})
}

// maxLine is the longest event read whole. A longer one is left out and
// counted, so a run with one huge line can still be shown.
const maxLine = 64 << 20

// eachLine hands every line of r to read, which says whether it was an
// event. It returns how many lines were not, and whether the last line has
// no line end and was not an event: a file its writer was stopped in.
func eachLine(r io.Reader, read func([]byte) bool) (unread int, cut bool, err error) {
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		line, tooLong, rerr := readLine(br)
		if rerr != nil && rerr != io.EOF {
			return unread, false, rerr
		}
		whole := rerr == nil
		if (len(bytes.TrimSpace(line)) > 0 || tooLong) && (tooLong || !read(line)) {
			if whole {
				unread++
			} else {
				cut = true
			}
		}
		if rerr == io.EOF {
			return unread, cut, nil
		}
	}
}

// readLine reads one line without its end. A line longer than maxLine is
// read past and reported as too long. io.EOF comes with the last line when
// the file does not end in a line end.
func readLine(br *bufio.Reader) (line []byte, tooLong bool, err error) {
	for {
		part, rerr := br.ReadSlice('\n')
		if !tooLong {
			line = append(line, part...)
			if len(line) > maxLine {
				line, tooLong = nil, true
			}
		}
		switch rerr {
		case bufio.ErrBufferFull:
			continue
		case nil:
			return trimEnd(line), tooLong, nil
		default:
			return line, tooLong, rerr
		}
	}
}

func trimEnd(line []byte) []byte {
	for len(line) > 0 && (line[len(line)-1] == '\n' || line[len(line)-1] == '\r') {
		line = line[:len(line)-1]
	}
	return line
}
