package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/blaktron/agentry-cli/pkg/runner/persistent"
)

// `agentry agent tasks` says the year of a next or last time outside the
// current one, and only then: at the end of a year the next time of a yearly
// task registered for today would read as today.
func TestAgentTasksSayTheYearOfATimeOutsideThisOne(t *testing.T) {
	zone := time.FixedZone("here", -5*3600)
	now := time.Date(2026, 12, 31, 21, 30, 0, 0, zone)
	tasks := []persistent.Task{
		// 1 January in UTC, still 31 December here: this year.
		{ID: "t1", Name: "Tonight", Cron: "0 23 * * *", Zone: "UTC", State: persistent.TaskOn, Instruction: "Close the year.",
			Next: time.Date(2027, 1, 1, 4, 0, 0, 0, time.UTC), LastFire: time.Date(2026, 12, 30, 23, 0, 0, 0, zone), LastResult: "closed"},
		{ID: "t2", Name: "Yearly", Cron: "25 21 31 12 *", Zone: "UTC", State: persistent.TaskOn, Instruction: "Count the shelves.",
			Next: time.Date(2027, 12, 31, 21, 25, 0, 0, zone), LastFire: time.Date(2025, 12, 31, 21, 25, 0, 0, zone), LastResult: "counted"},
	}
	var out bytes.Buffer
	printTasks(&out, persistent.Agent{Name: "assistant"}, tasks, true, now)
	got := out.String()
	for _, want := range []string{
		"  Thu 31 Dec 23:00\n",
		"  last fired Wed 30 Dec 23:00: closed\n",
		"  Fri 31 Dec 2027 21:25\n",
		"  last fired Wed 31 Dec 2025 21:25: counted\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the list lacks %q:\n%s", want, got)
		}
	}
}
