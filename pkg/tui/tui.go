// Package tui is the terminal chat for an interactive run: one full-screen
// conversation over a session.Session — transcript pane, input line, status
// line, and the slash commands /add, /yes, /no, /finish, /quit, /caps. It is a view:
// every message goes through Session.Send, every file through
// Session.AddInput, and the engine's budgets end the session whatever the
// terminal does.
package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/blaktron/agentry-cli/pkg/runner/session"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
)

// Options describe the run to the status line and /caps.
type Options struct {
	// Ref is namespace/name@version.
	Ref string
	// Model is the provider/model string.
	Model string
	// Caps are the enforced capability lines shown by /caps.
	Caps []string
	// Budgets are the session caps; MaxTurns and MaxCostUSD the run's.
	Budgets    spec.SessionBudgets
	MaxTurns   int
	MaxCostUSD float64
	// PlanRun says the run is paid by the person's own plan (a model
	// sign-in): the status line shows no dollars.
	PlanRun bool
	// Opening is the manifest's opening line, shown when the session
	// starts without a task.
	Opening string
	// HasTask says a task text was given (it arrives as the first user turn).
	HasTask bool
}

// Outcome is how the user left the chat.
type Outcome struct {
	// Finish asks the agent for its final result before teardown.
	Finish bool
	// Reason is set when the engine ended the session, not the user.
	Reason session.EndReason
}

// Run shows the chat until the user ends it or the session ends, then
// returns how. It never calls End: the caller does, so the envelope and
// receipts are written after the screen is restored.
func Run(ctx context.Context, s session.Session, opts Options, in io.Reader, out io.Writer) (Outcome, error) {
	m := newModel(s, opts, newStyles(true))
	p := tea.NewProgram(m, tea.WithContext(ctx), tea.WithInput(in), tea.WithOutput(out))
	final, err := p.Run()
	if err != nil && ctx.Err() == nil {
		return Outcome{}, err
	}
	fm, _ := final.(model)
	return fm.outcome, nil
}

// Messages.
type (
	sessionEventMsg session.Event
	eventsClosedMsg struct{}
	turnDoneMsg     struct{ err error }
	inputDoneMsg    struct {
		path string
		err  error
	}
	tickMsg time.Time
)

type model struct {
	s    session.Session
	opts Options

	vp    viewport.Model
	input textinput.Model
	ready bool
	width int

	lines     []string
	streaming strings.Builder // assistant text of the turn in progress
	// question is the id of the question the runner asked last for the
	// agent, which /yes and /no answer; empty once answered.
	question string
	busy     bool
	// own is set while a turn the runner sent runs (a task's or an
	// upkeep's), upkeep while that turn is an upkeep's: the turn's tool
	// lines and answer are drawn faint, and an upkeep's answer is not
	// streamed and is cut to its first line.
	own, upkeep bool
	outcome     Outcome
	ended       bool
	quitting    bool

	userTurns int
	toolCalls int
	costUSD   float64
	lastTurn  time.Time
	notice    string

	styles styles
}

type styles struct {
	user, assistant, runner, tool, dim, status, warn lipgloss.Style
}

// newStyles are the chat's styles for a dark or a light terminal.
func newStyles(dark bool) styles {
	pick := lipgloss.LightDark(dark)
	blue := pick(lipgloss.Color("#1d4ed8"), lipgloss.Color("#93c5fd"))
	grey := pick(lipgloss.Color("#6b7280"), lipgloss.Color("#9ca3af"))
	amber := pick(lipgloss.Color("#b45309"), lipgloss.Color("#fbbf24"))
	return styles{
		user:      lipgloss.NewStyle().Bold(true).Foreground(blue),
		assistant: lipgloss.NewStyle(),
		runner:    lipgloss.NewStyle().Italic(true).Foreground(grey),
		tool:      lipgloss.NewStyle().Foreground(grey),
		dim:       lipgloss.NewStyle().Faint(true),
		status:    lipgloss.NewStyle().Reverse(true),
		warn:      lipgloss.NewStyle().Bold(true).Foreground(amber),
	}
}

func newModel(s session.Session, opts Options, st styles) model {
	ti := textinput.New()
	ti.Prompt = "> "
	ti.Placeholder = "message the agent, or /help"
	ti.CharLimit = 8000
	ti.Focus()
	m := model{s: s, opts: opts, input: ti, styles: st, lastTurn: time.Now()}
	if !opts.HasTask && strings.TrimSpace(opts.Opening) != "" {
		m.lines = append(m.lines, m.styles.assistant.Render("Agent: "+opts.Opening))
	}
	m.lines = append(m.lines, m.styles.dim.Render("Commands: /add <path>  /finish  /quit  /caps  /help"))
	return m
}

func (m model) Init() tea.Cmd {
	return tea.Batch(textinput.Blink, tea.RequestBackgroundColor, waitEvent(m.s), tick())
}

func waitEvent(s session.Session) tea.Cmd {
	return func() tea.Msg {
		ev, ok := <-s.Events()
		if !ok {
			return eventsClosedMsg{}
		}
		return sessionEventMsg(ev)
	}
}

func tick() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg { return tickMsg(t) })
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		h := msg.Height - 3 // input + status + spacer
		if h < 3 {
			h = 3
		}
		if !m.ready {
			m.vp = viewport.New(viewport.WithWidth(msg.Width), viewport.WithHeight(h))
			m.ready = true
		} else {
			m.vp.SetWidth(msg.Width)
			m.vp.SetHeight(h)
		}
		m.input.SetWidth(msg.Width - 4)
		m.refresh()
		return m, nil

	case tea.BackgroundColorMsg:
		// The terminal's answer to Init's question. One that does not
		// answer keeps the dark terminal's colours.
		m.styles = newStyles(msg.IsDark())
		return m, nil

	case tea.KeyPressMsg:
		switch msg.String() {
		case "ctrl+c", "esc":
			m.quitting = true
			return m, tea.Quit
		case "enter":
			text := strings.TrimSpace(m.input.Value())
			if text == "" {
				return m, nil
			}
			m.input.SetValue("")
			return m.submit(text)
		case "pgup", "pgdown", "up", "down":
			var cmd tea.Cmd
			m.vp, cmd = m.vp.Update(msg)
			return m, cmd
		}
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		return m, cmd

	case sessionEventMsg:
		m.apply(session.Event(msg))
		if m.ended {
			return m, tea.Quit
		}
		return m, waitEvent(m.s)

	case eventsClosedMsg:
		m.ended = true
		return m, tea.Quit

	case turnDoneMsg:
		m.busy = false
		if msg.err != nil && msg.err != session.ErrEnded {
			m.appendLine(m.styles.warn.Render("error: " + msg.err.Error()))
		}
		return m, nil

	case steerDoneMsg:
		return m.steered(msg)

	case inputDoneMsg:
		if msg.err != nil {
			m.appendLine(m.styles.warn.Render("could not add " + msg.path + ": " + msg.err.Error()))
		}
		return m, nil

	case answerDoneMsg:
		if msg.err != nil {
			m.appendLine(m.styles.warn.Render("the answer was not taken: " + msg.err.Error()))
		}
		return m, nil

	case tickMsg:
		return m, tick()
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return m, cmd
}

// answerDoneMsg is a question's answer sent, or why it was not taken.
type answerDoneMsg struct{ err error }

// submit handles one line from the input: a slash command or a turn.
func (m model) submit(text string) (tea.Model, tea.Cmd) {
	if strings.HasPrefix(text, "/") {
		cmdName, arg, _ := strings.Cut(text, " ")
		arg = strings.TrimSpace(arg)
		switch cmdName {
		case "/finish":
			m.outcome.Finish = true
			m.quitting = true
			return m, tea.Quit
		case "/quit", "/exit":
			m.quitting = true
			return m, tea.Quit
		case "/caps":
			m.appendLine(m.styles.dim.Render("Enforced capabilities:"))
			for _, c := range m.opts.Caps {
				m.appendLine(m.styles.dim.Render("  " + c))
			}
			return m, nil
		case "/help":
			m.appendLine(m.styles.dim.Render("/add <path> — give the agent a file (read-only under /inputs); /yes, /no — answer what Agentry asks you for the agent; /finish — ask for the final result and end; /quit — end without a result; /caps — the enforced contract"))
			m.appendLine(m.styles.dim.Render("A message you send while the agent is answering reaches it during that turn, where its harness takes one; otherwise it stays in the input line for you to send when the turn ends."))
			return m, nil
		case "/yes", "/no":
			a, ok := m.s.(session.Answerer)
			if !ok || m.question == "" {
				m.appendLine(m.styles.warn.Render("no question is waiting for your answer"))
				return m, nil
			}
			id, yes := m.question, cmdName == "/yes"
			m.question = ""
			return m, func() tea.Msg { return answerDoneMsg{err: a.Answer(context.Background(), id, yes)} }
		case "/add":
			if arg == "" {
				m.appendLine(m.styles.warn.Render("usage: /add <path>"))
				return m, nil
			}
			s := m.s
			return m, func() tea.Msg {
				return inputDoneMsg{path: arg, err: s.AddInput(context.Background(), arg)}
			}
		default:
			m.appendLine(m.styles.warn.Render("unknown command " + cmdName + " (try /help)"))
			return m, nil
		}
	}
	if m.busy {
		// A harness that takes a message during a turn is given it now;
		// the session says so with an event, or says why not.
		st, ok := m.s.(session.Steerer)
		if !ok {
			return m.steered(steerDoneMsg{text: text, err: session.ErrCannotSteer})
		}
		return m, func() tea.Msg { return steerDoneMsg{text: text, err: st.Steer(context.Background(), text)} }
	}
	return m.send(text)
}

// stillAnswering is the status line's word for a message the turn in flight
// cannot take.
const stillAnswering = "the agent is still answering — wait for its turn to end"

// send opens a turn with text.
func (m model) send(text string) (tea.Model, tea.Cmd) {
	m.busy = true
	m.notice = ""
	s := m.s
	return m, func() tea.Msg { return turnDoneMsg{err: s.Send(context.Background(), text)} }
}

// steerDoneMsg is a message sent during a turn handed over, or why it was
// not taken.
type steerDoneMsg struct {
	text string
	err  error
}

// steered settles a message sent during a turn. One the harness cannot take
// goes back into the input line for the person to send when the turn ends;
// one that found the turn already over is sent as a turn of its own.
func (m model) steered(msg steerDoneMsg) (tea.Model, tea.Cmd) {
	switch {
	case msg.err == nil, errors.Is(msg.err, session.ErrEnded):
		return m, nil
	case errors.Is(msg.err, session.ErrNoTurn):
		if m.busy {
			// Another turn has opened since: the person sends it again.
			break
		}
		return m.send(msg.text)
	case errors.Is(msg.err, session.ErrCannotSteer):
		m.notice = stillAnswering
	default:
		m.appendLine(m.styles.warn.Render("the message was not taken: " + msg.err.Error()))
	}
	if strings.TrimSpace(m.input.Value()) == "" {
		m.input.SetValue(msg.text)
		m.input.CursorEnd()
	}
	return m, nil
}

// TaskLine is the one line a chat shows for a turn a persistent agent's
// heartbeat sent: the task's name, from the turn's "Task: <name>" line,
// and that it ran on its own.
func TaskLine(text string) string {
	for _, l := range strings.Split(text, "\n") {
		if name, ok := strings.CutPrefix(l, "Task: "); ok && strings.TrimSpace(name) != "" {
			return "Task " + strconv.Quote(strings.TrimSpace(name)) + " ran on its own"
		}
	}
	return "A task ran on its own"
}

// UpkeepLine is the one line a chat shows for a persistent agent's upkeep
// turn, told apart by the message it was sent with: a compaction that saves
// the conversation to the agent's memory, one that only writes a handoff,
// the save to memory that follows a compaction in place, or the memory's
// own tidy.
func UpkeepLine(text string) string {
	switch {
	case strings.Contains(text, "(memory-consolidate)"):
		return "Tidying its memory"
	case strings.Contains(text, "save the compacted conversation"):
		return "Saving the compacted conversation to memory"
	case strings.Contains(text, "(memory-compact)"):
		return "Compacting: saving this conversation to memory first"
	default:
		return "Compacting: writing a handoff"
	}
}

// apply renders one session event into the transcript.
func (m *model) apply(ev session.Event) {
	switch ev.Kind {
	case session.KindUserTurn:
		m.flushStreaming()
		m.own, m.upkeep = !ev.Synthetic && (ev.Task != "" || ev.Upkeep), !ev.Synthetic && ev.Upkeep
		switch {
		case ev.Synthetic:
			m.appendLine(m.styles.runner.Render("Runner: " + ev.Text))
		case ev.Upkeep:
			// The runner's upkeep: one line saying what it does, never its
			// instruction as the person's words.
			m.appendLine(m.styles.runner.Render(UpkeepLine(ev.Text)))
		case ev.Task != "":
			// A persistent agent's own task: one line naming it, never the
			// person's words.
			m.appendLine(m.styles.runner.Render(TaskLine(ev.Text)))
		default:
			m.userTurns++
			m.appendLine(m.styles.user.Render("You: ") + ev.Text)
		}
		m.lastTurn = time.Now()
	case session.KindSteer:
		// What was sent into the turn in flight, between whatever the
		// agent had said by then and what it says next.
		m.flushStreaming()
		if ev.Synthetic {
			m.appendLine(m.styles.runner.Render("Runner, during the turn: " + ev.Text))
		} else {
			m.userTurns++
			m.appendLine(m.styles.user.Render("You, during the turn: ") + ev.Text)
		}
		m.lastTurn = time.Now()
	case session.KindAssistantText:
		if m.upkeep {
			return
		}
		m.streaming.WriteString(ev.Text)
		m.refresh()
	case session.KindAssistantTextWithdrawn:
		// The reply those chunks began is being asked for again.
		if kept, ok := strings.CutSuffix(m.streaming.String(), ev.Text); ok {
			m.streaming.Reset()
			m.streaming.WriteString(kept)
			m.refresh()
		}
	case session.KindAssistantTurn:
		m.streaming.Reset()
		text := strings.TrimSpace(ev.Text)
		if first, rest, ok := strings.Cut(text, "\n"); m.upkeep && ok && strings.TrimSpace(rest) != "" {
			text = strings.TrimSpace(first) + " …"
		}
		m.appendLine(m.agentLine(text))
	case session.KindToolCall:
		m.toolCalls++
		m.appendLine(m.toolStyle().Render("  · tool: " + ev.Text))
	case session.KindPermissionGranted:
		m.appendLine(m.toolStyle().Render("  · permission granted: " + ev.Text))
	case session.KindPermissionDenied:
		m.appendLine(m.toolStyle().Render("  · permission request denied: " + ev.Text))
	case session.KindInputAdded:
		m.appendLine(m.styles.tool.Render("  · input added: " + ev.Path))
	case session.KindUsage:
		if ev.CostUSD > m.costUSD {
			m.costUSD = ev.CostUSD
		}
	case session.KindTell:
		// The agent's message to the person from a turn of its own: drawn
		// as a message to them, never faint like the turn's work.
		m.appendLine(m.styles.assistant.Render("Agent: ") + strings.TrimSpace(ev.Text))
	case session.KindOverseer:
		// One quiet line, as a tool call is: the overseer's words are
		// neither the agent's nor the person's.
		m.appendLine(m.toolStyle().Render("  · " + ev.Text))
	case session.KindNotice:
		m.appendLine(m.styles.runner.Render("Runner: " + ev.Text))
	case session.KindQuestion:
		m.question = ev.Question
		m.appendLine(m.styles.runner.Render("Agentry asks you: " + ev.Text))
		m.appendLine(m.styles.runner.Render("Answer with /yes or /no."))
	case session.KindError:
		m.appendLine(m.styles.warn.Render("harness error: " + ev.Text))
	case session.KindSessionEnd:
		m.flushStreaming()
		m.ended = true
		m.outcome.Reason = ev.Reason
		m.appendLine(m.styles.warn.Render("Session ended: " + string(ev.Reason)))
	}
}

func (m *model) flushStreaming() {
	if m.streaming.Len() > 0 {
		m.appendLine(m.agentLine(strings.TrimSpace(m.streaming.String())))
		m.streaming.Reset()
	}
}

// agentLine is a line of the agent's answer: faint in a turn the runner
// sent.
func (m *model) agentLine(text string) string {
	if m.own {
		return m.styles.dim.Render("Agent: " + text)
	}
	return m.styles.assistant.Render("Agent: ") + text
}

// toolStyle draws a tool line: faint in a turn the runner sent.
func (m *model) toolStyle() lipgloss.Style {
	if m.own {
		return m.styles.dim
	}
	return m.styles.tool
}

func (m *model) appendLine(s string) {
	m.lines = append(m.lines, s)
	m.refresh()
}

func (m *model) refresh() {
	if !m.ready {
		return
	}
	body := strings.Join(m.lines, "\n")
	if m.streaming.Len() > 0 {
		body += "\n" + m.agentLine(m.streaming.String())
	}
	m.vp.SetContent(wrap(body, m.vp.Width()))
	m.vp.GotoBottom()
}

func wrap(s string, width int) string {
	if width <= 0 {
		return s
	}
	return lipgloss.NewStyle().Width(width).Render(s)
}

func (m model) statusLine() string {
	turns := fmt.Sprintf("turns %d", m.userTurns)
	if m.opts.Budgets.MaxUserTurns > 0 {
		turns += fmt.Sprintf("/%d", m.opts.Budgets.MaxUserTurns)
	}
	tools := fmt.Sprintf("tools %d", m.toolCalls)
	if m.opts.MaxTurns > 0 {
		tools += fmt.Sprintf("/%d", m.opts.MaxTurns)
	}
	cost := fmt.Sprintf("$%.2f", m.costUSD)
	if m.opts.MaxCostUSD > 0 {
		cost += fmt.Sprintf("/$%.2f", m.opts.MaxCostUSD)
	}
	if m.opts.PlanRun {
		cost = "paid by your plan"
	}
	idle := ""
	if m.opts.Budgets.IdleTimeoutSeconds > 0 {
		left := time.Duration(m.opts.Budgets.IdleTimeoutSeconds)*time.Second - time.Since(m.lastTurn)
		if left < 0 {
			left = 0
		}
		idle = fmt.Sprintf(" · idle ends in %s", left.Round(time.Second))
	}
	state := ""
	if m.busy {
		state = " · thinking…"
	}
	if m.notice != "" {
		state += " · " + m.notice
	}
	return fmt.Sprintf(" %s · interactive · %s · %s · %s%s%s ", m.opts.Ref, turns, tools, cost, idle, state)
}

// View draws the chat on the terminal's alternate screen, so leaving it
// restores what was there.
func (m model) View() tea.View {
	v := tea.NewView(m.screen())
	v.AltScreen = true
	return v
}

// screen is the chat's text: empty once it is left.
func (m model) screen() string {
	if !m.ready {
		return "starting…"
	}
	if m.quitting || m.ended {
		return ""
	}
	return m.vp.View() + "\n" + m.input.View() + "\n" + m.styles.status.Width(m.width).Render(m.statusLine())
}
