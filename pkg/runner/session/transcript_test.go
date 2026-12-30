package session

import (
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/pkg/runner/receipt"
)

func TestATranscriptReadsTheSameForARunAndASessionButForItsLastLine(t *testing.T) {
	log := []Event{
		{Kind: KindUserTurn, Text: "Read the notes.\n"},
		{Kind: KindToolCall, Text: "fs_read"},
		{Kind: KindAssistantTurn, Text: "They say hello."},
		{Kind: KindError, Text: "the harness said no"},
		{Kind: KindSessionEnd, Reason: "answered"},
	}
	env := &receipt.Envelope{RunID: "3f9a1c2e", Ref: "acme/weekly@1.0.0", Harness: receipt.Harness{Model: "anthropic/claude-test"}}
	const body = "## User\n\nRead the notes.\n\n- tool call: fs_read\n## Assistant\n\nThey say hello.\n\n- error: the harness said no\n"

	// An envelope that names no mode is a session's.
	if got, want := Transcript(env, log), "# Transcript: acme/weekly@1.0.0\n\nrun 3f9a1c2e · interactive · anthropic/claude-test\n\n"+body+"\n_Session ended: answered._\n"; got != want {
		t.Errorf("a session's transcript:\n%s\nwant:\n%s", got, want)
	}
	env.Harness.Mode = ModeAutonomous
	got := Transcript(env, log)
	if !strings.HasPrefix(got, "# Transcript: acme/weekly@1.0.0\n\nrun 3f9a1c2e · autonomous · anthropic/claude-test\n\n"+body) || !strings.HasSuffix(got, "\n_Run ended: answered._\n") {
		t.Errorf("a run's transcript:\n%s", got)
	}
}

// InTranscript names the kinds Transcript shows, so what a session keeps in
// memory for it leaves none of them out.
func TestInTranscriptIsWhatTheTranscriptShows(t *testing.T) {
	env := &receipt.Envelope{}
	none := Transcript(env, nil)
	for _, k := range []Kind{KindUserTurn, KindAssistantText, KindAssistantTextWithdrawn, KindAssistantTurn, KindToolCall, KindUsage,
		KindPermissionGranted, KindPermissionDenied, KindInputAdded, KindIntake, KindSteer, KindSteered, KindSessionEnd, KindError,
		KindOther, KindOverseer, KindNotice, KindQuestion, KindTell} {
		shown := Transcript(env, []Event{{Kind: k, Text: "words", Detail: "words", Path: "/inputs/x", Reason: EndQuit}}) != none
		if shown != InTranscript(k) {
			t.Errorf("%s: shown %v, InTranscript %v", k, shown, InTranscript(k))
		}
	}
}
