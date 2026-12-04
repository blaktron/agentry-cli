package toolsrv

import (
	"encoding/json"
	"testing"
)

// A cancel notice names its call by the request's id, as a number or as a
// string holding the same integer; distinct ids keep distinct keys.
func TestACancelNoticeFindsItsCallByID(t *testing.T) {
	for _, tc := range []struct{ call, notice string }{
		{"7", "7"}, {"7", `"7"`}, {`"7"`, "7"}, {`"a-1"`, `"a-1"`}, {"7", " 7 "},
	} {
		if a, b := requestKey(json.RawMessage(tc.call)), requestKey(json.RawMessage(tc.notice)); a != b {
			t.Errorf("call %s and notice %s: keys %q and %q", tc.call, tc.notice, a, b)
		}
	}
	for _, pair := range [][2]string{{`"a-1"`, `"a-2"`}, {"7", "8"}, {`"7"`, `"07x"`}} {
		if requestKey(json.RawMessage(pair[0])) == requestKey(json.RawMessage(pair[1])) {
			t.Errorf("ids %s and %s share a key", pair[0], pair[1])
		}
	}
}
