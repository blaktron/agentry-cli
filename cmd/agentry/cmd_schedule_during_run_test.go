package main

import (
	"bytes"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/blaktron/agentry-cli/pkg/schedule"
)

// scheduleCommand runs one of the schedule commands on id.
func scheduleCommand(t *testing.T, cmd *cobra.Command, args ...string) error {
	t.Helper()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	return cmd.Execute()
}

// What a person does to a schedule while its last run is going decides
// whether it ends with that run: a new repeat goes on, with its alarm and a
// count of its own; anything else leaves nothing to run, so it ends.
func TestARunEndsTheScheduleAsItIsWhenTheRunEnds(t *testing.T) {
	once := schedule.Recurrence{Kind: schedule.Once, Date: "2026-10-10", Time: "08:00", Zone: "UTC", Start: utc(8, 12)}
	for name, tc := range map[string]struct {
		during func(t *testing.T, h *scheduleHarness, id string)
		// ended and alarm are what is left after the run; gone, that the
		// schedule is.
		ended, alarm, gone bool
	}{
		"nothing": {func(*testing.T, *scheduleHarness, string) {}, true, false, false},
		"a new repeat": {func(t *testing.T, _ *scheduleHarness, id string) {
			must(t, scheduleCommand(t, newScheduleEditCmd(), id, "--daily", "08:00", "--zone", "UTC"))
		}, false, true, false},
		"a new name": {func(t *testing.T, _ *scheduleHarness, id string) {
			must(t, scheduleCommand(t, newScheduleEditCmd(), id, "--name", "weekly"))
		}, true, false, false},
		"a pause and a resume": {func(t *testing.T, _ *scheduleHarness, id string) {
			must(t, scheduleCommand(t, newSchedulePauseCmd(true), id))
			must(t, scheduleCommand(t, newSchedulePauseCmd(false), id))
		}, true, false, false},
		"its removal": {func(t *testing.T, _ *scheduleHarness, id string) {
			must(t, scheduleCommand(t, newScheduleRemoveCmd(), id))
		}, false, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newScheduleHarness(t)
			sc := h.add(t, once)
			h.now = utc(10, 8)
			inner := scheduleExecute
			scheduleExecute = func(c *cobra.Command, s schedule.Store, x schedule.Schedule, occ time.Time, manual bool) schedule.Fire {
				if len(h.runs) == 0 {
					h.now = utc(10, 9)
					tc.during(t, h, sc.ID)
				}
				return inner(c, s, x, occ, manual)
			}
			must(t, fire(t, sc.ID))
			st, err := h.store.State(sc.ID)
			must(t, err)
			_, alarm := h.alarm.installed[sc.ID]
			if st.Ended != tc.ended || alarm != tc.alarm {
				t.Errorf("after the run: ended %v, alarm %v; want %v, %v", st.Ended, alarm, tc.ended, tc.alarm)
			}
			kept, err := h.store.Get(sc.ID)
			if (err != nil) != tc.gone {
				t.Fatalf("after the run the schedule is %+v, %v", kept, err)
			}
			if !tc.alarm {
				return
			}
			// The new repeat runs at its next time.
			h.now = utc(11, 8)
			must(t, fire(t, sc.ID))
			if len(h.runs) != 2 || !h.runs[1].Equal(utc(11, 8)) {
				t.Errorf("runs %v, want the new repeat's first too", h.runs)
			}
			if st, _ := h.store.State(sc.ID); st.Runs != 1 || st.Ended {
				t.Errorf("state %+v, want one run of the new repeat", st)
			}
		})
	}
}

// An edit that is refused changes nothing, the count of runs and the end
// included.
func TestARefusedEditLeavesTheStateAsItWas(t *testing.T) {
	h := newScheduleHarness(t)
	sc := h.add(t, schedule.Recurrence{Kind: schedule.Once, Date: "2026-10-10", Time: "08:00", Zone: "UTC", Start: utc(8, 12)})
	h.now = utc(10, 8)
	must(t, fire(t, sc.ID))
	before, err := h.store.State(sc.ID)
	must(t, err)
	blocked := filepath.Join(h.store.Dir, sc.ID, "schedule.yaml", "out")
	if err := scheduleCommand(t, newScheduleEditCmd(), sc.ID, "--daily", "08:00", "--zone", "UTC", "--out", blocked); err == nil {
		t.Fatal("an output folder that cannot be made was taken")
	}
	if after, _ := h.store.State(sc.ID); !after.Ended || after != before {
		t.Errorf("the state is %+v, want %+v", after, before)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
