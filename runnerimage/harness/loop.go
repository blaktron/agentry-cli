package harness

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// loopWatch remembers the calls of a turn, to see the model making the same
// call, or the same short sequence of calls, over and over, and to see most
// of its newest calls repeat ones it made earlier, in whatever order.
//
// Two calls are the same when the tool, the arguments and the result are:
// a call made again for a result that has changed (a status asked for
// again, a file read after it was written) is no repeat.
type loopWatch struct {
	// calls are the newest calls, oldest first.
	calls []watched
	// seen holds, for each call made since the model last lost sight of
	// its results, the result it last gave.
	seen map[string][sha256.Size]byte
	// recent says, for each of the newest calls, whether it repeated one
	// in seen; stale is how many did.
	recent []bool
	stale  int
}

type watched struct{ name, sig string }

const (
	// watchKeep is how many calls loopWatch keeps at least.
	watchKeep = 256
	// seenKeep is the most calls loopWatch remembers the results of. Past
	// it the memory starts again, which only delays the next streak.
	seenKeep = 8192
)

// add notes one call and the result it gave.
func (w *loopWatch) add(cfg *proto.Loop, name, arguments, result string) {
	args := name + "\x00" + canonicalJSON(arguments)
	sum := sha256.Sum256([]byte(withoutNote(result)))
	w.calls = append(w.calls, watched{name: name, sig: args + "\x00" + string(sum[:])})
	// No check looks further back than the longest sequence at its
	// threshold; a generous bound keeps the memory small on a long turn.
	if len(w.calls) > 2*watchKeep {
		w.calls = append(w.calls[:0], w.calls[len(w.calls)-watchKeep:]...)
	}
	if cfg == nil || cfg.Window <= 0 {
		return
	}
	if w.seen == nil || len(w.seen) >= seenKeep {
		w.seen = map[string][sha256.Size]byte{}
	}
	before, made := w.seen[args]
	repeat := made && before == sum
	w.seen[args] = sum
	w.recent = append(w.recent, repeat)
	if repeat {
		w.stale++
	}
	if len(w.recent) > cfg.Window {
		if w.recent[0] {
			w.stale--
		}
		w.recent = w.recent[1:]
	}
}

// noteLead opens a note a tool appends to its result as a last paragraph.
const noteLead = "\n\nNote: "

// withoutNote is a result without a last paragraph that begins "Note: ".
// The run's tools end a repeated call's result with such a note, which
// counts the repeats and so differs every time it comes: compared with it,
// the very call a note points out would never be the same call twice.
func withoutNote(result string) string {
	at := strings.LastIndex(result, noteLead)
	if at < 0 || strings.Contains(result[at+len(noteLead):], "\n\n") {
		return result
	}
	return result[:at]
}

// reset forgets the newest calls, so the next streak is counted afresh. The
// results of the calls made so far are remembered: a model that goes on
// repeating them is seen again.
func (w *loopWatch) reset() {
	w.calls = w.calls[:0]
	w.recent, w.stale = w.recent[:0], 0
}

// forget is reset for a model that no longer has the results of its earlier
// calls before it, after a summary or a clearing of them: making one of
// those calls again is then how it reads the result, and no repeat.
func (w *loopWatch) forget() {
	w.reset()
	w.seen = nil
}

// streak is what the newest calls were found to be doing.
type streak struct {
	// round is the calls of one round, in order, when the same call or the
	// same sequence came times in a row.
	round []string
	// tools are the tools of the repeating calls, each once, when times of
	// the newest window calls repeated earlier ones.
	tools  []string
	times  int
	window int
	// quiet is how many calls in a row came with no word of reasoning or
	// text, when that is what was found. Nothing was repeated.
	quiet int
	// unreasoned is how many replies in a row made calls with no
	// reasoning, from a model that had reasoned, when that is what was
	// found. Nothing was repeated.
	unreasoned int
}

// found reports whether there is a streak.
func (s streak) found() bool { return s.times > 0 || s.quiet > 0 || s.unreasoned > 0 }

// kind names the streak as a loop compaction's warning does.
func (s streak) kind() string {
	switch {
	case s.unreasoned > 0:
		return proto.NudgeUnreasoned
	case s.quiet > 0:
		return proto.NudgeQuiet
	}
	return proto.StreakRepeats
}

// repeats reports whether the streak is of repeated calls.
func (s streak) repeats() bool { return s.times > 0 }

// names are the tools a streak is made of.
func (s streak) names() []string {
	if len(s.round) > 0 {
		return s.round
	}
	return s.tools
}

// repeating reports the streak the newest calls end, if they end one. A
// round is one call (the same call again and again) or, when cfg looks for
// sequences, two to cfg.MaxPeriod calls that are not all the same call.
// With none of those, it is cfg.Stale of the newest cfg.Window calls each
// repeating an earlier call of the turn.
func (w *loopWatch) repeating(cfg *proto.Loop) streak {
	if cfg == nil {
		return streak{}
	}
	for period := 1; period <= max(cfg.MaxPeriod, 1); period++ {
		need := cfg.Repeats
		if period > 1 {
			need = cfg.CycleRepeats
		}
		n := period * need
		if need < 2 || len(w.calls) < n {
			continue
		}
		tail := w.calls[len(w.calls)-n:]
		same := true
		for i := period; i < n && same; i++ {
			same = tail[i].sig == tail[i-period].sig
		}
		if !same {
			continue
		}
		if period > 1 {
			// A sequence of one call repeated is the first case, with its
			// own threshold.
			distinct := false
			for i := 1; i < period && !distinct; i++ {
				distinct = tail[i].sig != tail[0].sig
			}
			if !distinct {
				continue
			}
		}
		var round []string
		for _, c := range tail[:period] {
			round = append(round, c.name)
		}
		return streak{round: round, times: need}
	}
	if cfg.Window > 0 && w.stale >= cfg.Stale {
		// The tools of the calls that repeated, each once, in the order
		// they were first made in.
		var tools []string
		newest := w.calls[max(len(w.calls)-len(w.recent), 0):]
		for i, c := range newest {
			if w.recent[len(w.recent)-len(newest)+i] && !slices.Contains(tools, c.name) {
				tools = append(tools, c.name)
			}
		}
		return streak{tools: tools, times: w.stale, window: len(w.recent)}
	}
	return streak{}
}

// canonicalJSON is raw with its members in one order and no spacing, so the
// same arguments written two ways are the same; raw itself when it is not
// JSON.
func canonicalJSON(raw string) string {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return strings.TrimSpace(raw)
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if enc.Encode(v) != nil {
		return strings.TrimSpace(raw)
	}
	return strings.TrimSpace(out.String())
}

// runtimeNote opens every message the harness writes to the model in its own
// name, so the model does not take it for the person's.
const runtimeNote = "Note from the agent runtime, not the user: "

// nudgeText is the message the model gets after a streak. It names the tools
// and the count and never the arguments: they are the model's own words, and
// repeating them here would give them the weight of an instruction. earlier
// is how many such messages the conversation already holds, and last says
// the next streak ends the turn.
func nudgeText(s streak, earlier int, last bool) string {
	var b strings.Builder
	b.WriteString(runtimeNote)
	if s.unreasoned > 0 {
		fmt.Fprintf(&b, "your last %d replies made calls with no reasoning before them, though you reasoned earlier in this conversation. "+
			"Think before the next call: what have you established so far, what is still open, and which one step would settle it? "+
			"Bring your checklist or notes up to date with that. "+
			"If nothing is still open, or it cannot be found, stop looking and write what the task asks for with what you have, saying what could not be checked.", s.unreasoned)
		return b.String()
	}
	if !s.repeats() {
		fmt.Fprintf(&b, "you have made %d calls in a row without a word about what they showed or what you are looking for. "+
			"Stop and think before the next call: what have you established so far, what is still open, and which one step would settle it? "+
			"Bring your checklist or notes up to date with that. "+
			"If nothing is still open, or it cannot be found, stop looking and write what the task asks for with what you have, saying what could not be checked.", s.quiet)
		return b.String()
	}
	switch {
	case len(s.round) == 1:
		fmt.Fprintf(&b, "you have made the same call to %s, with the same arguments and the same result, %d times in a row. ", s.round[0], s.times)
	case len(s.round) > 1:
		fmt.Fprintf(&b, "you have made the same %d calls (%s), with the same arguments and the same results, %d times in a row. ", len(s.round), joinNames(s.round), s.times)
	default:
		fmt.Fprintf(&b, "%d of your last %d calls (%s) repeated calls you had already made in this conversation, with the same arguments, and returned the same results. ", s.times, s.window, joinNames(s.tools))
	}
	b.WriteString("Repeating a call will not get a different result: what it returned is already above. " +
		"Say in a sentence what you still need to find out, then reach it another way: use a different tool or different arguments, " +
		"or check your checklist or plan for what is left. " +
		"If nothing is left to find out, or it cannot be found, stop looking and write what the task asks for with what you have, saying what could not be checked; " +
		"or, if you have a tool for ending a run as blocked (such as end_blocked), call it.")
	switch {
	case earlier == 1:
		b.WriteString(" You were told this once before in this conversation.")
	case earlier > 1:
		fmt.Fprintf(&b, " You were told this %d times before in this conversation.", earlier)
	}
	if last {
		b.WriteString(" This is the last time you are told: if the repeating goes on, the turn is ended as it stands.")
	}
	return b.String()
}

// loopSummaryNote is the message the model reads after the summary that
// replaced a conversation it kept repeating calls in.
func loopSummaryNote(s streak) string {
	why := "you kept repeating calls (" + joinNames(s.names()) + ") that returned nothing new, after being told. Do not go back to them. "
	switch {
	case s.unreasoned > 0:
		why = "you went on making calls without reasoning about them, after being told. Think before each call from here on. "
	case !s.repeats():
		why = "you kept making call after call without taking stock of what they showed, after being told. "
	}
	return runtimeNote + "the conversation was replaced by the summary above because " + why +
		"Go on from the next step the summary and your checklist name. " +
		"If what is left cannot be found, write what the task asks for with what you have and say what could not be checked."
}

// joinNames lists names as prose: "a", "a and b", "a, b and c".
func joinNames(names []string) string {
	switch len(names) {
	case 0:
		return "a tool"
	case 1:
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}
