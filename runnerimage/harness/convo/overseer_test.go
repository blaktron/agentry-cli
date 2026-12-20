package convo

import (
	"reflect"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/runnerimage/harness/llm"
)

func overseerRecord() []Entry {
	return []Entry{
		{Kind: KindHeader, Version: Version, Conversation: "c"},
		{Kind: KindUser, Text: "Read a.txt."},
		{Kind: KindAssistant, Parts: []llm.Part{
			{Kind: llm.Reasoning, Text: "I think hard."},
			{Kind: llm.Text, Text: "Reading."},
			{Kind: llm.Call, CallID: "c1", Name: "fs_read", Arguments: `{"path":"a.txt"}`},
		}},
		{Kind: KindCall, CallID: "c1", Place: 1},
		{Kind: KindResult, CallID: "c1", Place: 1, Result: &llm.Part{Text: "contents", Images: []llm.Image{{MediaType: "image/png", Data: "x"}}}},
		{Kind: KindUsage, Usage: &llm.Usage{Input: 10}},
		{Kind: KindClear, Cleared: []Cleared{{CallID: "c1", Text: "[cleared]", Entry: 4}}},
		{Kind: KindCompaction, Text: "EXECUTOR SUMMARY", KeepFrom: 2},
		{Kind: KindOverseer, Text: "My note.", Reason: "summary"},
		{Kind: KindUser, Note: NoteNudge, Text: "Note from the agent runtime, not the user: stop repeating."},
		{Kind: KindUsage, Usage: &llm.Usage{Input: 5}, By: ByOverseer},
	}
}

func text(m []llm.Message) string {
	var b strings.Builder
	for _, p := range m[0].Parts {
		b.WriteString(strings.TrimRight(p.Text, "\n") + "\n---\n")
	}
	return b.String()
}

func TestTheOverseersViewIgnoresTheRunsModelsSummariesAndClears(t *testing.T) {
	got := ProjectOverseer(overseerRecord())
	if len(got) != 1 || got[0].Role != llm.User {
		t.Fatalf("view: %+v", got)
	}
	out := text(got)
	for _, want := range []string{
		"Person: Read a.txt.",
		"Agent:\nReading.\n[call fs_read {\"path\":\"a.txt\"}]",
		"Result of fs_read:\ncontents\n[1 image(s) not shown]",
		"You, earlier (summary): My note.",
		"Runtime: Note from the agent runtime, not the user: stop repeating.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the view lacks %q:\n%s", want, out)
		}
	}
	for _, not := range []string{"EXECUTOR SUMMARY", "[cleared]", "I think hard."} {
		if strings.Contains(out, not) {
			t.Errorf("the view holds %q:\n%s", not, out)
		}
	}
	for _, p := range got[0].Parts {
		if p.Kind != llm.Text {
			t.Errorf("a part of kind %q: the view is text alone", p.Kind)
		}
	}
}

func TestTheOverseersViewIsAPureFunctionThatOnlyGrowsAtItsEnd(t *testing.T) {
	rec := overseerRecord()
	a, b := ProjectOverseer(rec), ProjectOverseer(rec)
	if !reflect.DeepEqual(a, b) {
		t.Error("the same record gave two views")
	}
	more := append(append([]Entry(nil), rec...), Entry{Kind: KindAssistant, Parts: []llm.Part{{Kind: llm.Text, Text: "Done."}}})
	c := ProjectOverseer(more)
	if !reflect.DeepEqual(c[0].Parts[:len(a[0].Parts)], a[0].Parts) || len(c[0].Parts) != len(a[0].Parts)+1 {
		t.Error("an entry added to the record changed the view before its end")
	}
}

func TestTheOverseersOwnSummaryReplacesItsViewAndNoOtherSummaryDoes(t *testing.T) {
	rec := append(overseerRecord(), Entry{Kind: KindOverseerCompaction, Text: "OWN SUMMARY"}, Entry{Kind: KindUser, Text: "And b.txt?"})
	if got := OverseerLive(rec); got != len(rec)-1 {
		t.Errorf("live from %d, want %d", got, len(rec)-1)
	}
	out := text(ProjectOverseer(rec))
	if !strings.HasPrefix(out, "OWN SUMMARY\n---\nPerson: And b.txt?") || strings.Contains(out, "Read a.txt") {
		t.Errorf("view after its own summary:\n%s", out)
	}
	// The run's model's view is not touched by it, nor by the overseer's.
	if msgs := Project(rec); len(msgs) == 0 || strings.Contains(msgs[0].Parts[0].Text, "OWN SUMMARY") {
		t.Errorf("the run's model's view: %+v", msgs)
	}
	if got := Live(rec); got != 2 {
		t.Errorf("the run's view lives from %d, want 2", got)
	}
}

func TestAnEmptyRecordGivesNoView(t *testing.T) {
	if got := ProjectOverseer([]Entry{{Kind: KindHeader}}); got != nil {
		t.Errorf("view: %+v", got)
	}
}

func TestTheNewestLedgerBeforeASummaryFollowsIt(t *testing.T) {
	rec := []Entry{
		{Kind: KindHeader, Version: Version, Conversation: "c"},
		{Kind: KindUser, Text: "Read a.txt."},
		{Kind: KindAssistant, Parts: []llm.Part{{Kind: llm.Text, Text: "Reading."}}},
		{Kind: KindLedger, Text: "Goal: old", Stall: 1},
		{Kind: KindLedger, Text: "Goal: newest", Stall: 0},
		{Kind: KindCompaction, Text: "SUMMARY"},
		// A ledger written after the summary does not change what the
		// summary says: the run's requests keep their beginning.
		{Kind: KindLedger, Text: "Goal: later"},
		{Kind: KindUser, Text: "Go on."},
	}
	got := Project(rec)
	want := "SUMMARY\n\n" + LedgerHead + "Goal: newest"
	if len(got) != 1 || got[0].Parts[0].Text != want {
		t.Errorf("the summary's message: %+v", got)
	}
	if strings.Contains(got[0].Parts[0].Text, "later") || strings.Contains(got[0].Parts[0].Text, "old") {
		t.Errorf("the summary carries another ledger: %q", got[0].Parts[0].Text)
	}
	// With no ledger the summary stands as it was.
	rec = append(rec[:3], rec[5], rec[7])
	if got := Project(rec); got[0].Parts[0].Text != "SUMMARY" {
		t.Errorf("a summary with no ledger: %q", got[0].Parts[0].Text)
	}
	// The overseer's own view shows its ledgers where it wrote them, and
	// its guidance once, as its own reply.
	view := text(ProjectOverseer([]Entry{
		{Kind: KindUser, Text: "Task."},
		{Kind: KindLedger, Text: "Goal: g"},
		{Kind: KindOverseer, Text: "Try another way.", Reason: "guidance"},
		{Kind: KindUser, Note: NoteOverseer, Text: "Note from the agent runtime, not the user: Try another way."},
	}))
	if !strings.Contains(view, "You, earlier (ledger): Goal: g") || strings.Count(view, "Try another way.") != 1 {
		t.Errorf("the overseer's view:\n%s", view)
	}
}
