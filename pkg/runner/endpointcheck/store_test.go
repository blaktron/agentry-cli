package endpointcheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestKeptFindingsAreUsedAgainOnlyForTheSameServerModelAndBuild(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	s := Store{Path: filepath.Join(t.TempDir(), "home", StoreFile), Now: func() time.Time { return now }}
	f := Findings{Build: "0.13.1 (/version)", Checked: now, ToolCalls: CallsParsed, Replay: ReplayDropped}
	if err := s.Keep("http://user:pw@gpu.lan:8000/v1/?k=1", "qwen", f); err != nil {
		t.Fatal(err)
	}
	if got, ok := s.Lookup("http://gpu.lan:8000/v1", "qwen", "0.13.1 (/version)"); !ok || got != f {
		t.Errorf("the same server, model and build: %+v %v", got, ok)
	}
	for _, miss := range []struct{ base, model, build string }{
		{"http://gpu.lan:8001/v1", "qwen", "0.13.1 (/version)"},
		{"http://gpu.lan:8000/v1", "glm", "0.13.1 (/version)"},
		{"http://gpu.lan:8000/v1", "qwen", "0.13.2 (/version)"},
	} {
		if _, ok := s.Lookup(miss.base, miss.model, miss.build); ok {
			t.Errorf("used again for %+v", miss)
		}
	}
	b, err := os.ReadFile(s.Path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "pw@") || strings.Contains(string(b), "k=1") {
		t.Errorf("the file keeps what the address carried: %s", b)
	}
	if fi, err := os.Stat(s.Path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the file's mode: %v %v", fi.Mode(), err)
	}
}

func TestAServerWithNoBuildIsAskedAgainAfterAWeek(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	s := Store{Path: filepath.Join(t.TempDir(), StoreFile), Now: func() time.Time { return now }}
	if err := s.Keep("http://box:1234/v1", "m", Findings{Checked: now.Add(-6 * 24 * time.Hour), ToolCalls: CallsText}); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Lookup("http://box:1234/v1", "m", ""); !ok {
		t.Error("six days old is not used again")
	}
	now = now.Add(2 * 24 * time.Hour)
	if _, ok := s.Lookup("http://box:1234/v1", "m", ""); ok {
		t.Error("eight days old is used again")
	}
	if got, ok := s.Latest("http://box:1234/v1", "m"); !ok || got.ToolCalls != CallsText {
		t.Errorf("the latest kept: %+v %v", got, ok)
	}
}

func TestABuildNamedOnlyByAServerHeaderIsAskedAgainAfterAWeek(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	s := Store{Path: filepath.Join(t.TempDir(), StoreFile), Now: func() time.Time { return now }}
	build := "uvicorn (Server header)"
	if err := s.Keep("http://box:1234/v1", "m", Findings{Build: build, Checked: now.Add(-8 * 24 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Lookup("http://box:1234/v1", "m", build); ok {
		t.Error("a Server header's build eight days old is used again")
	}
}

func TestACheckThatCouldNotAskIsNotMadeAgainForAWhile(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	s := Store{Path: filepath.Join(t.TempDir(), StoreFile), Now: func() time.Time { return now }}
	if err := s.KeepFailure("http://box:1234/v1", "m", "b1", "the server answered 503"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Latest("http://box:1234/v1", "m"); ok {
		t.Error("a failure alone reads as findings")
	}
	if f, ok := s.RecentFailure("http://box:1234/v1", "m", "b1"); !ok || f.Reason != "the server answered 503" {
		t.Errorf("the failure: %+v %v", f, ok)
	}
	if _, ok := s.RecentFailure("http://box:1234/v1", "m", "b2"); ok {
		t.Error("a failure holds for another build")
	}
	good := Findings{Build: "b1", Checked: now.Add(-time.Hour), ToolCalls: CallsParsed}
	if err := s.Keep("http://box:1234/v1", "m", good); err != nil {
		t.Fatal(err)
	}
	if err := s.KeepFailure("http://box:1234/v1", "m", "b1", "timed out"); err != nil {
		t.Fatal(err)
	}
	if got, ok := s.Latest("http://box:1234/v1", "m"); !ok || got != good {
		t.Errorf("a failure lost the findings from before: %+v %v", got, ok)
	}
	now = now.Add(FailureAge + time.Second)
	if _, ok := s.RecentFailure("http://box:1234/v1", "m", "b1"); ok {
		t.Error("a failure holds past its time")
	}
}

func TestKeepingReplacesAndBoundsTheFile(t *testing.T) {
	start := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	s := Store{Path: filepath.Join(t.TempDir(), StoreFile)}
	for i := range storeMax + 5 {
		if err := s.Keep("http://box:1234/v1", "m"+strings.Repeat("x", i), Findings{Checked: start.Add(time.Duration(i) * time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Keep("http://box:1234/v1", "m"+strings.Repeat("x", storeMax+4), Findings{Checked: start.Add(time.Hour * 5), Build: "b2"}); err != nil {
		t.Fatal(err)
	}
	all := s.read()
	if len(all) != storeMax {
		t.Fatalf("%d kept, want %d", len(all), storeMax)
	}
	if _, ok := s.Latest("http://box:1234/v1", "m"); ok {
		t.Error("the oldest is still kept")
	}
	if got, _ := s.Latest("http://box:1234/v1", "m"+strings.Repeat("x", storeMax+4)); got.Build != "b2" {
		t.Errorf("keeping again did not replace: %+v", got)
	}
}

func TestWarningsNameTheSettingAndNeverRefuse(t *testing.T) {
	base := "http://box:1234/v1"
	if w := Warnings(Findings{ToolCalls: CallsParsed, Replay: ReplayTaken}, "m", base, true); len(w) != 0 {
		t.Errorf("a server that does it all: %q", w)
	}
	if w := Warnings(Findings{ToolCalls: CallsText}, "m", base, false); len(w) != 1 || !strings.Contains(w[0], "tool-call parsing") || !strings.Contains(w[0], "--jinja") {
		t.Errorf("calls as text: %q", w)
	}
	if w := Warnings(Findings{ToolCalls: CallsRefused}, "m", base, false); len(w) != 1 || !strings.Contains(w[0], "refuses a request that offers tools") {
		t.Errorf("tools refused: %q", w)
	}
	dropped := Findings{ToolCalls: CallsParsed, Replay: ReplayDropped}
	if w := Warnings(dropped, "m", base, false); len(w) != 0 {
		t.Errorf("dropped reasoning a model's family does not need: %q", w)
	}
	if w := Warnings(dropped, "m", base, true); len(w) != 1 || !strings.Contains(w[0], "drops the reasoning") || !strings.Contains(w[0], "chat template") {
		t.Errorf("dropped reasoning: %q", w)
	}
}
