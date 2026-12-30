package session

import (
	"cmp"
	"fmt"
	"strings"

	"github.com/blaktron/agentry-cli/pkg/runner/receipt"
)

// ModeAutonomous is the envelope's mode of a run that takes one task and
// ends, as against a session a person talks to.
const ModeAutonomous = "autonomous"

// InTranscript says whether Transcript shows events of a kind: a session
// keeps no other in memory for it.
func InTranscript(k Kind) bool {
	switch k {
	case KindUserTurn, KindSteer, KindSteered, KindAssistantTurn, KindToolCall, KindPermissionGranted,
		KindPermissionDenied, KindInputAdded, KindError, KindSessionEnd:
		return true
	}
	return false
}

// Transcript renders a conversation for reading from its events, which are
// already redacted. An autonomous run and a session read the same way; only
// the closing line says which of the two ended.
func Transcript(env *receipt.Envelope, log []Event) string {
	var b strings.Builder
	mode := cmp.Or(env.Harness.Mode, "interactive")
	fmt.Fprintf(&b, "# Transcript: %s\n\nrun %s · %s · %s\n\n", env.Ref, env.RunID, mode, env.Harness.Model)
	for _, ev := range log {
		switch ev.Kind {
		case KindUserTurn:
			who := "User"
			if ev.Synthetic {
				who = "Runner"
			}
			fmt.Fprintf(&b, "## %s\n\n%s\n\n", who, strings.TrimSpace(ev.Text))
		case KindSteer:
			who := "User"
			if ev.Synthetic {
				who = "Runner"
			}
			fmt.Fprintf(&b, "## %s, during the turn\n\n%s\n\n", who, strings.TrimSpace(ev.Text))
		case KindSteered:
			b.WriteString("- what was sent during the turn joined the conversation here\n")
		case KindAssistantTurn:
			fmt.Fprintf(&b, "## Assistant\n\n%s\n\n", strings.TrimSpace(ev.Text))
		case KindToolCall:
			fmt.Fprintf(&b, "- tool call: %s\n", ev.Text)
		case KindPermissionGranted:
			fmt.Fprintf(&b, "- permission granted: %s\n", ev.Text)
		case KindPermissionDenied:
			fmt.Fprintf(&b, "- permission request denied: %s\n", ev.Text)
		case KindInputAdded:
			fmt.Fprintf(&b, "- input added: %s (%s)\n", ev.Path, ev.Digest)
		case KindError:
			fmt.Fprintf(&b, "- error: %s\n", ev.Text)
		case KindSessionEnd:
			what := "Session"
			if mode == ModeAutonomous {
				what = "Run"
			}
			fmt.Fprintf(&b, "\n_%s ended: %s._\n", what, ev.Reason)
		}
	}
	return b.String()
}
