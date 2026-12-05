package toolsrv

import (
	"encoding/json"
	"testing"
)

// TestARaisedPageTellsClientsItsSize: past the default budget every tool
// carries the size a client should let one result reach, the page and room
// for its notices; within it no tool carries any, so a run's listing is as
// it was.
func TestARaisedPageTellsClientsItsSize(t *testing.T) {
	list := func(l Limits) []map[string]any {
		t.Helper()
		s := &server{serverState: &serverState{tools: map[string]toolDef{"fs_read": {name: "fs_read", readOnly: true}, "fs_write": {name: "fs_write"}}, spec: &Spec{Limits: l}}, callState: &callState{}}
		s.order = []string{"fs_read", "fs_write"}
		raw, err := json.Marshal(s.toolsListResult())
		if err != nil {
			t.Fatal(err)
		}
		var res struct {
			Tools []map[string]any `json:"tools"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			t.Fatal(err)
		}
		return res.Tools
	}
	for _, tool := range list(Limits{}) {
		if _, ok := tool["_meta"]; ok {
			t.Errorf("the default budget lists %v", tool)
		}
	}
	for _, tool := range list(Limits{MaxResultBytes: 800 << 10, MaxResultLines: 30000}) {
		meta, _ := tool["_meta"].(map[string]any)
		if got, _ := meta[ClaudeResultSizeMetaName].(float64); got != 800<<10+2<<10 {
			t.Errorf("%v: %s is %v, want %d", tool["name"], ClaudeResultSizeMetaName, meta[ClaudeResultSizeMetaName], 800<<10+2<<10)
		}
	}
}

// TestADefaultCapHoldsAWholePage: a default read, fetch or exec cap smaller
// than the page grows to it, and a cap the spec sets is kept.
func TestADefaultCapHoldsAWholePage(t *testing.T) {
	big := Limits{MaxResultBytes: 800 << 10, MaxResultLines: 30000}
	if big.readCap() != 800<<10 || big.fetchCap() != 800<<10 || big.execOutCap() != 800<<10 {
		t.Errorf("caps %d, %d, %d under an 800 KiB page", big.readCap(), big.fetchCap(), big.execOutCap())
	}
	if (Limits{}).readCap() != DefaultMaxReadBytes || (Limits{}).fetchCap() != DefaultMaxFetchBytes || (Limits{}).execOutCap() != DefaultMaxExecOutputBytes {
		t.Error("the default caps moved under the default budget")
	}
	set := Limits{MaxResultBytes: 800 << 10, MaxReadBytes: 10, MaxFetchBytes: 20, MaxExecOutputBytes: 30}
	if set.readCap() != 10 || set.fetchCap() != 20 || set.execOutCap() != 30 {
		t.Error("a cap the spec sets was not kept")
	}
}
