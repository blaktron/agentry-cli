// The MCP wire loop: newline-delimited JSON-RPC 2.0 on
// stdio — one JSON object per line, no Content-Length framing — which is
// the framing the Docker MCP Gateway speaks to the servers it launches.
// Only the method subset a one-shot tool server needs is implemented:
// initialize, the initialized notification, ping, tools/list, tools/call.
//
// Every message but a tools/call is answered on the read goroutine. A
// tools/call is admitted in the order it arrived and answered on a
// goroutine of its own: calls of the tools that only read (overlap.go) run
// side by side, at most maxSharedCalls at once, and a call of any other
// tool runs alone, so no path is checked while a call that can change the
// tree runs. Responses take a mutex so two calls' lines never interleave.

package toolsrv

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/blaktron/agentry-cli/runnerimage/reportdesign"
)

const (
	// maxLineBytes bounds one JSON-RPC line. 4 MiB comfortably exceeds
	// the largest legitimate request (a capped fs_write payload plus
	// envelope) while refusing to buffer unbounded garbage.
	maxLineBytes = 4 << 20
	// defaultProtocolVersion is offered when the client names none. The
	// server otherwise echoes the client's requested version: the gateway
	// is the only client, and this surface has no version-specific
	// behavior worth failing a handshake over.
	defaultProtocolVersion = "2025-06-18"
	serverName             = "agentry-runner-tools"
	serverVersion          = "1"
)

// JSON-RPC 2.0 error codes (the spec's reserved range).
const (
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternal       = -32603
)

// rpcRequest is one incoming message. ID is kept raw so string, number,
// and null ids echo back byte-identically; a nil ID (absent member) marks
// a notification.
type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

// rpcResponse is one outgoing message; exactly one of Result/Error is set.
type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// server is one configured tool server as one call of a tool sees it: what
// the server keeps for the whole run, which every call shares, and what the
// call being answered sets for its own answer. Calls run side by side
// (calls.go), each with a callState of its own.
type server struct {
	*serverState
	*callState
}

// callState is what a tool sets, while it answers one call, for the
// server to shape that call's answer and its line in the calls ledger.
type callState struct {
	// callStubbed says the call was answered with its re-read stub.
	callStubbed bool
	// callRecorded says the call has its line in the calls ledger.
	callRecorded bool
	// callNote is a notice the tool asked to have appended to its answer
	// (repeat.go); a repeat's own notice comes before it.
	callNote string
	// callFault says the call failed on the run's own machinery (calls.go):
	// set by failed, read and cleared by recordCall.
	callFault bool
	// callPersonsInput says the call's answer is the person's own input,
	// served unchanged as a person's-input tool's is: set by grep for a
	// search of the inputs (search.go).
	callPersonsInput bool
	// callImage, when a tool sets it, is an image the call's answer carries
	// beside its text, of callImageType (image/png when empty).
	callImage     []byte
	callImageType string
	// callNotInput says the answer holds more than the person's input: a
	// list call with an item that failed (list.go).
	callNotInput bool
	// callRoom, when it is not zero, is the budget the call's answer must
	// fit in place of the run's: an item's share of a list call's (list.go).
	callRoom budget
	// ctx is the context the call runs under, which a cancel notice for it
	// ends (cancel.go); nil for a call answered outside the read loop.
	ctx context.Context
}

// serverState is the tool server's state for the run: the granted tool
// table plus the exec shim state, built once so tools/list and tools/call
// cannot drift from each other mid-run, and what the tools keep from one
// call to the next.
type serverState struct {
	spec *Spec
	// workOwner owns the workspace and HOME, and what the server writes
	// there, where file ownership holds a command's writes in Landlock's
	// place (confinement.ownsWorkspace); nil otherwise.
	workOwner *Owner
	out       io.Writer
	outMu     sync.Mutex
	logw      io.Writer
	tools     map[string]toolDef
	order     []string
	shimDir   string
	// shims maps a declared command to its shim symlink; a declared
	// command absent from the image is absent here (tools.go).
	shims map[string]string
	// calendars holds each calendar feed's last fetch (calendar.go).
	calendars calendarCache
	// confine is how a declared command is held to the places it may
	// write (confinement.go); set when exec is granted.
	confine confinement
	// webState is the web tools' per-run state, built on first use
	// (web.go); a test may set it first.
	webOnce  sync.Once
	webState *webState
	// reviewState is the review grant's per-run state, built on first use
	// (review.go); a test may set it first.
	reviewOnce  sync.Once
	reviewState *reviewState
	// reads is the current turn's re-read log (reread.go).
	reads rereadLog
	// repeats is the run's tally of repeated calls and failures
	// (repeat.go).
	repeats repeatLog
	// search and rgBin are grep and glob's ripgrep and how it is held
	// (search.go), set when they are granted, and by a test;
	// searchTimeout is how long one call of grep, glob or search_inputs
	// may take: SearchTimeout, which a test shortens.
	search searchConfinement
	rgBin  string
	// rgTypes is ripgrep's file types and the names each is, once asked,
	// under rgTypesMu.
	rgTypes       map[string][]string
	rgTypesMu     sync.Mutex
	searchTimeout time.Duration
	// fsCalls are the calls the search tools check their inputs with
	// (paths.go), osResolverCalls but in a test.
	fsCalls resolverCalls
	// share is what the server remembers of a checked share folder
	// (sharecheck.go).
	share shareState
	// typst, render and pdfTimeout are export_pdf's renderer, how it is
	// held, and how long a render may take (pdf.go); set when it is
	// granted, and by a test.
	typst      typstFiles
	render     renderConfinement
	pdfTimeout time.Duration
	// previews and referenceViews count the Report Designer's renders and
	// reference views (design.go).
	previews, referenceViews int
	// documentViews, logoCrops and pictureTakes count the document tools'
	// images, crops and pictures; docLogo is the last crop, drawn as the
	// design's logo, docCoverImage the last picture taken as its cover
	// image, and docCoverPictures the pictures taken for its custom cover,
	// by slot (document.go).
	documentViews, logoCrops, pictureTakes int
	docLogo                                reportdesign.Logo
	docCoverImage                          reportdesign.Image
	docCoverPictures                       []reportdesign.Image
	// fetchSeq numbers the bodies fetch saves in the scratch folder
	// unasked, and partSeq the files a saveTo is written to before it is
	// renamed into place.
	fetchSeq, partSeq int
	// renderRootMade, when a test sets it, is called with each render
	// root as soon as it exists: what a declared command racing an export
	// could do to it.
	renderRootMade func(dir string)
	// bg is the programs run_command started in the background
	// (background.go).
	bg background
	// gate is held shared by a call of a tool that only reads and alone by
	// any other call; shared bounds the calls holding it shared.
	gate   sync.RWMutex
	shared chan struct{}
	// queue takes each tools/call, in the order it arrived, to the
	// goroutine that admits it (Serve); nil when calls are answered on the
	// caller's goroutine.
	queue chan queuedCall
	// open is every call read and not yet answered, by request id, for the
	// cancel notices that name them (cancel.go).
	open openCalls
	// book guards what every call records: the re-read log, the repeat
	// tally and the calls ledger.
	book sync.Mutex
	// afterCheck, when a test sets it, is called with the name of a root
	// ("workspace", "scratch", "reports", "inputs" or "render") between
	// the check of a name and its use: what a declared command could do to
	// the folder in that gap.
	afterCheck func(root string)
}

// checked marks the gap between the check of a name beneath root and its
// use (see afterCheck).
func (s *server) checked(root string) {
	if s.afterCheck != nil {
		s.afterCheck(root)
	}
}

func newServer(spec *Spec, out, logw io.Writer) (*server, error) {
	if logw == nil {
		logw = io.Discard
	}
	s := &server{serverState: &serverState{
		spec:   spec,
		out:    out,
		logw:   logw,
		tools:  map[string]toolDef{},
		shims:  map[string]string{},
		shared: make(chan struct{}, maxSharedCalls),
	}, callState: &callState{}}
	if len(spec.Exec.Commands) > 0 || spec.Exec.Any {
		s.confine = newConfinement(spec)
		_, _ = fmt.Fprintln(logw, "agentry-runner tools: run_command: "+s.confine.describe())
	}
	if s.confine.ownsWorkspace {
		s.workOwner = &Owner{UID: unprivilegedID, GID: unprivilegedID}
	}
	if spec.Exec.Any {
		s.makeExecHome()
		s.writeGitIdentities()
	}
	if s.workOwner != nil {
		s.ownTree(spec.WorkspaceDir)
		s.ownTree(spec.Exec.Home)
	}
	if spec.PDF.Enabled || spec.Design.Enabled {
		s.typst, s.render, s.pdfTimeout = defaultTypst(), newRenderConfinement(), PDFRenderTimeout
		_, _ = fmt.Fprintln(logw, "agentry-runner tools: the renderer: "+s.render.describe())
	}
	s.searchTimeout, s.fsCalls = SearchTimeout, osResolverCalls()
	if spec.Search.Enabled {
		s.rgBin, s.search = ripgrepPath(), newSearchConfinement()
		_, _ = fmt.Fprintln(logw, "agentry-runner tools: grep and glob: "+s.search.describe())
	}
	s.buildTools()
	if err := s.buildShims(); err != nil {
		return nil, err
	}
	return s, nil
}

// Serve runs the MCP loop until in closes (the gateway closing stdin is
// the shutdown signal — no other lifecycle exists for a per-run server).
// Diagnostics go to logw (stderr in the container); out carries protocol
// lines only, because anything else on stdout corrupts the stream.
func Serve(in io.Reader, out io.Writer, logw io.Writer, spec *Spec) error {
	if err := validateSpec(spec); err != nil {
		return err
	}
	// Before any tool can run: a catalogued exec command must not be able
	// to read the granted secrets out of /proc/<this pid>/environ.
	// Fail closed when exec is granted: the
	// protection is what makes exec and secrets safe to grant together.
	if err := hideEnvironment(); err != nil {
		if len(spec.Exec.Commands) > 0 || spec.Exec.Any {
			return fmt.Errorf("hide the tools server's environment from exec children: %w", err)
		}
		_, _ = fmt.Fprintf(logw, "agentry-runner tools: could not mark the process non-dumpable: %v\n", err)
	}
	s, err := newServer(spec, out, logw)
	if err != nil {
		return err
	}
	s.startCalls()
	// A program left running in the background ends with the server.
	defer s.stopAllBackground()
	return s.serve(in)
}

// serve reads messages from in until it closes and answers them; every call
// admitted is answered before it returns.
func (s *server) serve(in io.Reader) error {
	defer s.admitCalls()()
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64*1024), maxLineBytes)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		s.handleLine(line)
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("read mcp stream: %w", err)
	}
	return nil
}

// maxSharedCalls is the most calls of tools that only read answered at
// once: a search may hold its whole memory limit.
const maxSharedCalls = 8

// maxQueuedCalls is the most calls read and not yet admitted; past it the
// read loop waits.
const maxQueuedCalls = 256

// admitCalls starts admitting the calls handleLine queues, in the order
// they arrived, each answered on a goroutine of its own once it holds the
// gate. The function it returns ends the queue and waits until every call
// admitted has been answered.
func (s *server) admitCalls() (drain func()) {
	queue := make(chan queuedCall, maxQueuedCalls)
	s.queue = queue
	var answering sync.WaitGroup
	admitted := make(chan struct{})
	go func() {
		defer close(admitted)
		for call := range queue {
			if answer := s.takeCall(call); answer != nil {
				answering.Go(answer)
			}
		}
	}()
	return func() {
		s.queue = nil
		close(queue)
		<-admitted
		answering.Wait()
	}
}

// hold waits until a call of tool may run and returns what lets the next
// call in. A tool that only reads holds the gate shared, beside other such
// calls but never beside a call of another tool, which holds it alone. The
// gate is taken in the order calls are admitted, and a call waiting to
// hold it alone keeps every later call waiting behind it.
func (s *server) hold(tool string) (release func()) {
	if !overlapping[tool] {
		s.gate.Lock()
		return s.gate.Unlock
	}
	s.shared <- struct{}{}
	s.gate.RLock()
	return func() {
		s.gate.RUnlock()
		<-s.shared
	}
}

// validatePorts refuses published ports but under Any, and ports that are
// not each a distinct name and a distinct number from 1024 to 65535.
func validatePorts(x Exec) error {
	if len(x.Ports) == 0 {
		return nil
	}
	if !x.Any {
		return errors.New("exec.ports are the Coding agent's, under exec.any alone")
	}
	names, numbers := map[string]bool{}, map[int]bool{}
	for _, p := range x.Ports {
		if p.Name == "" || p.Port < 1024 || p.Port > 65535 || names[p.Name] || numbers[p.Port] {
			return fmt.Errorf("exec.ports: %q on %d is not a distinct name on a distinct port from 1024 to 65535", p.Name, p.Port)
		}
		names[p.Name], numbers[p.Port] = true, true
	}
	return nil
}

// validateSpec refuses configurations the compiler should never have
// produced. Failing before the first request means a bad spec surfaces as
// a dead server the gateway health-check catches, not as tools that
// half-work against wrong roots.
func validateSpec(spec *Spec) error {
	if spec == nil {
		return errors.New("nil tool spec")
	}
	if spec.SpecVersion != SpecVersion {
		return fmt.Errorf("tool spec version %q not supported (this server implements %q — rebuild the runner image or recompile the plan)",
			spec.SpecVersion, SpecVersion)
	}
	if spec.WorkspaceDir == "" || !filepath.IsAbs(spec.WorkspaceDir) {
		return fmt.Errorf("workspaceDir %q must be a non-empty absolute container path", spec.WorkspaceDir)
	}
	if spec.OutDir == "" || !filepath.IsAbs(spec.OutDir) {
		return fmt.Errorf("outDir %q must be a non-empty absolute container path", spec.OutDir)
	}
	if spec.InputsDir != "" && !filepath.IsAbs(spec.InputsDir) {
		return fmt.Errorf("inputsDir %q must be an absolute container path when set", spec.InputsDir)
	}
	if spec.InputsTextDir != "" && (!filepath.IsAbs(spec.InputsTextDir) || spec.InputsDir == "") {
		return fmt.Errorf("inputsTextDir %q must be an absolute container path, and only beside the inputs channel", spec.InputsTextDir)
	}
	if sc := spec.ShareChecks; sc != nil {
		// The checked folder is one of the read grant's own folders, named
		// plainly, and its verdicts are a file by absolute path.
		if sc.Folder == "" || path.Clean(sc.Folder) != sc.Folder || strings.Contains(sc.Folder, "/") || sc.Folder == "." || sc.Folder == ".." ||
			!spec.FSRead.Enabled || !slices.Contains(spec.FSRead.Paths, sc.Folder) || !filepath.IsAbs(sc.File) {
			return fmt.Errorf("shareChecks %+v must name one of the read grant's folders and an absolute verdicts file", *sc)
		}
	}
	if x := spec.Exec; x.Any && (len(x.Commands) > 0 || !x.ImagePath || !filepath.IsAbs(spec.WorkspaceDir) ||
		(x.Home != "" && (!filepath.IsAbs(x.Home) || filepath.Clean(x.Home) != x.Home || !strings.HasPrefix(x.Home, spec.WorkspaceDir+"/")))) {
		// Any program runs with the image's PATH and no allowlist, so it
		// has no declared commands beside it, and its HOME is a folder
		// beneath the workspace the confinement lets it write.
		return errors.New("exec.any takes no declared commands, runs with the image's PATH and keeps HOME beneath the workspace")
	}
	if err := validatePorts(spec.Exec); err != nil {
		return err
	}
	if spec.Web.Enabled && (spec.Fetch.Enabled || len(spec.Exec.Commands) > 0 || spec.Exec.Any) {
		// The web tools' container has no network allowlist of its own
		// (web.go): a fetch grant or a declared command beside them would
		// reach whatever it liked, bounded by nothing of ours.
		return errors.New("the web tools are never granted beside fetch or exec")
	}
	if spec.Review.Enabled && (spec.Fetch.Enabled || len(spec.Exec.Commands) > 0 || spec.Exec.Any || spec.InputsDir == "") {
		// The review's client asks for TypeSafe alone (review.go), and holds
		// the person's key: a fetch grant or a program beside it could reach
		// that key, and without the inputs channel it has nothing to read.
		// The web tools' container, like the review's, runs no program.
		return errors.New("the review grant is never granted beside fetch or exec, nor without the inputs channel")
	}
	if err := validateKnowledge(spec); err != nil {
		return err
	}
	if err := validateSkills(spec.Skills); err != nil {
		return err
	}
	if err := validateDesign(spec); err != nil {
		return err
	}
	if err := validatePDF(spec); err != nil {
		return err
	}
	if err := validateDeliverables(spec); err != nil {
		return err
	}
	if err := validateCalls(spec); err != nil {
		return err
	}
	if err := validateChecklistCopy(spec); err != nil {
		return err
	}
	if err := validateFetchLedger(spec); err != nil {
		return err
	}
	if err := validateVoice(spec); err != nil {
		return err
	}
	return validateCalendar(spec)
}

// handleLine dispatches one message. Malformed traffic never kills the
// loop: a broken line with an id gets a JSON-RPC error, one without an id
// gets a log line — the run should die on the agent's terms, not because
// one message was garbage.
func (s *server) handleLine(line []byte) {
	var req rpcRequest
	if err := json.Unmarshal(line, &req); err != nil {
		// Unparseable JSON carries no extractable id to address an error
		// to, so log and keep serving.
		s.logf("dropping unparseable line: %v", err)
		return
	}
	if req.Method == "" {
		if len(req.ID) != 0 {
			s.writeError(req.ID, codeInvalidRequest, "invalid request: missing method")
		} else {
			s.logf("dropping message with neither method nor id")
		}
		return
	}
	if len(req.ID) == 0 {
		// A notification never gets a response (JSON-RPC 2.0). A cancel
		// notice ends the call it names; any other notification triggers
		// nothing here: the known one is a no-op and an unknown one is not
		// silently executed work.
		switch req.Method {
		case "notifications/initialized":
		case "notifications/cancelled":
			s.cancelCall(req.Params)
		default:
			s.logf("ignoring notification %q", req.Method)
		}
		return
	}
	switch req.Method {
	case "initialize":
		s.writeResult(req.ID, s.initializeResult(req.Params))
	case "ping":
		s.writeResult(req.ID, map[string]any{})
	case "tools/list":
		s.writeResult(req.ID, s.toolsListResult())
	case "tools/call":
		call := queuedCall{req: req, ctx: s.openCall(req.ID)}
		if s.queue != nil {
			s.queue <- call
			return
		}
		s.handleToolsCall(call)
	default:
		s.writeError(req.ID, codeMethodNotFound, "method not found: "+req.Method)
	}
}

func (s *server) initializeResult(params json.RawMessage) map[string]any {
	pv := defaultProtocolVersion
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if len(params) > 0 {
		if err := json.Unmarshal(params, &p); err == nil && p.ProtocolVersion != "" {
			pv = p.ProtocolVersion
		}
	}
	return map[string]any{
		"protocolVersion": pv,
		"capabilities":    map[string]any{"tools": map[string]any{}},
		"serverInfo":      map[string]any{"name": serverName, "version": serverVersion},
	}
}

// toolsListResult advertises exactly the granted tools in registration
// order, the whole tool surface: what is not here does not exist
// as far as the model can tell. Each carries the protocol's read-only
// mark, which a client reads and the model is not sent, and, where the
// run's result budget is past the default, the size a client should let one
// result reach (resultSizeMeta).
func (s *server) toolsListResult() map[string]any {
	var meta map[string]any
	if s.spec != nil {
		meta = resultSizeMeta(s.spec.Limits.budget())
	}
	tools := make([]map[string]any, 0, len(s.order))
	for _, name := range s.order {
		d := s.tools[name]
		t := map[string]any{
			"name":        d.name,
			"description": d.description,
			"inputSchema": d.schema,
			"annotations": map[string]any{"readOnlyHint": d.readOnly},
		}
		if meta != nil {
			t["_meta"] = meta
		}
		tools = append(tools, t)
	}
	return map[string]any{"tools": tools}
}

// ClaudeResultSizeMetaName is the key of a tool's _meta by which Claude Code
// lets one result of the tool reach that many characters before it saves
// the result to a file (50,000 unless set; it clamps the key at 500,000).
const ClaudeResultSizeMetaName = "anthropic/maxResultSizeChars"

// resultSizeMeta is a tool's _meta for a run whose result budget is past
// the default: the budget and room for the notices around a page, so a
// client that bounds a result by its tool's own key passes a whole page.
// Within the default budget, nil: every client passes such a page as it is.
func resultSizeMeta(b budget) map[string]any {
	if b.bytes <= DefaultMaxResultBytes {
		return nil
	}
	return map[string]any{ClaudeResultSizeMetaName: b.bytes + 2<<10}
}

// queuedCall is a tools/call read and not yet answered, with the context
// its cancel notice ends.
type queuedCall struct {
	req rpcRequest
	ctx context.Context
}

// handleToolsCall answers one tools/call on the caller's goroutine.
func (s *server) handleToolsCall(call queuedCall) {
	if answer := s.takeCall(call); answer != nil {
		answer()
	}
}

// takeCall reads a tools/call and waits until it may run (hold). It answers
// a call that names no tool of the server at once and returns nil;
// otherwise it returns what answers the call and lets the next one in.
func (s *server) takeCall(call queuedCall) (answer func()) {
	req := call.req
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil || p.Name == "" {
		s.writeError(req.ID, codeInvalidParams, "tools/call params must include a tool name")
		s.closeCall(req.ID)
		return nil
	}
	d, ok := s.tools[p.Name]
	if !ok {
		// An ungranted-but-known tool answers identically to a
		// nonexistent one, on purpose: refusal would confirm the tool
		// exists behind the grant.
		s.writeError(req.ID, codeInvalidParams, "unknown tool: "+p.Name)
		s.closeCall(req.ID)
		return nil
	}
	release := s.hold(d.name)
	return func() {
		defer release()
		defer s.closeCall(req.ID)
		c := &server{serverState: s.serverState, callState: &callState{ctx: call.ctx}}
		// A call cancelled while it waited for its turn is not run: the
		// turn that asked for it is over. It is answered once it has its
		// turn, which a stopped turn's running calls give up as they end.
		if why := c.stoppedReason(); why != "" {
			c.writeResult(req.ID, map[string]any{
				"content": []map[string]any{{"type": "text", "text": d.name + ": not run: it was cancelled before it started (" + why + ")"}},
				"isError": true,
			})
			return
		}
		c.answerCall(req.ID, d, p.Arguments)
	}
}

// answerCall runs one granted tool as the call c and writes its answer.
func (c *server) answerCall(id json.RawMessage, d toolDef, args json.RawMessage) {
	// A panicking tool must cost one errored call, not the server — the
	// gateway treats a dead server as a dead run (exit 13).
	defer func() {
		if r := recover(); r != nil {
			c.logf("tool %s panicked: %v", d.name, r)
			if !c.callRecorded {
				c.recordCall(d.name, false)
			}
			c.writeError(id, codeInternal, fmt.Sprintf("tool %s failed internally", d.name))
		}
	}()
	s := c
	text, isErr := s.callTool(d, args)
	content := map[string]any{"type": "text", "text": text}
	if (d.personsInput || s.callPersonsInput) && !isErr && !s.callStubbed && !s.callNotInput {
		content = inputResult(text)
	}
	items := []map[string]any{content}
	// An image travels as an image item beside the text, which the harness
	// hands the model as an image (docker-agent's processMCPContent).
	if s.callImage != nil && !isErr {
		items = append(items, imageResult(s.callImage, s.callImageType))
	}
	s.writeResult(id, map[string]any{
		"content": items,
		"isError": isErr,
	})
}

// callTool runs one granted tool and records the call. Every result fits
// the harness's limit (page.go): the tools that page already do, and this
// holds the rest, errors included. The person's stored secrets are masked
// in every result first, whichever tool read them back: a program can leave
// one in a file another tool reads.
func (s *server) callTool(d toolDef, args json.RawMessage) (string, bool) {
	if l, ok := listTools[d.name]; ok {
		if text, isErr, listed := s.callList(d, l, args); listed {
			return text, isErr
		}
	}
	return s.callOne(d, args, s.spec.Limits.budget())
}

// callOne runs one granted tool once, its answer held to b.
func (s *server) callOne(d toolDef, args json.RawMessage, b budget) (string, bool) {
	s.callFault, s.callStubbed, s.callNote, s.callNotInput, s.callRoom = false, false, "", false, b
	text, isErr := d.call(s, args)
	s.recordCall(d.name, !isErr)
	text = b.fitResult(d.name, s.scrubStoredSecrets(text))
	s.book.Lock()
	defer s.book.Unlock()
	// The tally reads the tool's own answer, before a stub replaces it; the
	// notice goes after whatever the call answers. Of two calls that read
	// the same page side by side, the one that gets here first is answered
	// with the page and the other with the stub.
	notice := s.noteRepeat(d.name, args, text, isErr)
	if notice == "" && !isErr {
		notice = s.callNote
	}
	if !isErr {
		text, s.callStubbed = s.reread(d.name, args, text)
	}
	return text + notice, isErr
}

// InputResourceURI names the embedded resource an input tool's answer
// travels in. The answer itself says which file and page it is.
const InputResourceURI = "agentry://inputs"

// inputResult carries a successful answer of an input tool (read_input,
// search_inputs) as an embedded text resource instead of a text item.
//
// The person's inputs reach the agent unchanged, credentials included:
// a review of a Dockerfile must be able to read
// the key it is looking for. The gateway's --block-secrets (pinned on)
// refuses any tool result whose text items look like a
// secret, with no exemption by server or tool, and it reads only the text
// items of a result (pkg/interceptors/block_secrets.go in the pinned
// v0.44.3). An embedded resource is past it, and the harness hands its
// text to the model as a text item's (docker-agent's processMCPContent).
// Every other tool's result, an input tool's error, and the arguments of
// every call (a report quoting a found key included) stay scanned.
func inputResult(text string) map[string]any {
	return map[string]any{
		"type": "resource",
		"resource": map[string]any{
			"uri":      InputResourceURI,
			"mimeType": "text/plain",
			"text":     text,
		},
	}
}

// imageResult is an image item of a tool's result: the bytes in base64,
// with their media type.
func imageResult(b []byte, mediaType string) map[string]any {
	if mediaType == "" {
		mediaType = "image/png"
	}
	return map[string]any{"type": "image", "data": base64.StdEncoding.EncodeToString(b), "mimeType": mediaType}
}

func (s *server) writeResult(id json.RawMessage, result any) {
	s.writeMsg(rpcResponse{JSONRPC: "2.0", ID: id, Result: result})
}

func (s *server) writeError(id json.RawMessage, code int, msg string) {
	s.writeMsg(rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: msg}})
}

// writeMsg emits one response as one line. Calls are answered side by
// side, and two interleaved half-lines would corrupt the whole stream, so
// the mutex is taken where the bytes leave.
func (s *server) writeMsg(resp rpcResponse) {
	b, err := json.Marshal(resp)
	if err != nil {
		s.logf("marshal response: %v", err)
		return
	}
	s.outMu.Lock()
	defer s.outMu.Unlock()
	if _, err := s.out.Write(append(b, '\n')); err != nil {
		s.logf("write response: %v", err)
	}
}

func (s *server) logf(format string, args ...any) {
	_, _ = fmt.Fprintf(s.logw, "toolsrv: "+format+"\n", args...)
}
