package toolsrv

import (
	"encoding/json"
	"sort"
	"testing"

	"github.com/blaktron/agentry-cli/runnerimage/harness/llm"
)

// everyTool is the server's tools under specs that between them grant
// every one: AI Review takes the place of searching the inputs, so one spec
// has each.
func everyTool(t *testing.T) map[string]toolDef {
	t.Helper()
	full := func(review bool) *Spec {
		return &Spec{
			SpecVersion: SpecVersion, WorkspaceDir: "/workspace", OutDir: "/out",
			InputsDir: "/inputs", InputsTextDir: "/inputs-text", ScratchDir: "/scratch", Checklist: "/scratch/checklist.md",
			KnowledgeDir: "/knowledge", Knowledge: []KnowledgePack{{Name: "pack", Digest: "sha256:0"}},
			Voice:  &VoiceFile{File: "/voice/voice.md", Digest: "sha256:0"},
			Skills: &Skills{Dir: "/skills", Names: []string{"skill"}},
			FSRead: Access{Enabled: true}, FSWrite: Access{Enabled: true},
			Fetch:    Fetch{Enabled: true, Hosts: []string{"example.com"}},
			Exec:     Exec{Any: true, DependencyScan: &DependencyScan{DBDir: "/db"}},
			Web:      Web{Enabled: true, Search: "provider", RegistrySearch: true, Registry: "https://registry.example"},
			Review:   Review{Enabled: review},
			Calls:    Calls{Ledger: "/ledger"},
			PDF:      PDF{Enabled: true},
			Design:   Design{Enabled: true},
			Search:   Search{Enabled: true},
			Calendar: Calendar{Feeds: []CalendarFeed{{Name: "work", Host: "calendar.example", URLEnv: "CAL"}}},
		}
	}
	all := map[string]toolDef{}
	for _, review := range []bool{false, true} {
		s := &server{serverState: &serverState{spec: full(review), tools: map[string]toolDef{}}, callState: &callState{}}
		s.buildTools()
		for name, d := range s.tools {
			all[name] = d
		}
	}
	return all
}

// strictOn says, for every tool of the server, whether its schema is sent
// strict on the Messages API and on the Responses API. A strict schema
// keeps the model's arguments to it; one that names an optional property
// is not strict on the Responses API, which requires every property.
var strictOn = map[string]struct{ anthropic, openai bool }{
	"ai_review":          {anthropic: true, openai: false},
	"background_output":  {anthropic: true, openai: false},
	"calendar_events":    {anthropic: true, openai: false},
	"calendar_feeds":     {anthropic: true, openai: true},
	"calendar_free_time": {anthropic: true, openai: false},
	"check_design":       {anthropic: true, openai: false},
	"checklist":          {anthropic: true, openai: false},
	"crop_logo":          {anthropic: true, openai: false},
	"dependency_scan":    {anthropic: true, openai: true},
	"document_pages":     {anthropic: true, openai: false},
	"end_blocked":        {anthropic: true, openai: true},
	"export_pdf":         {anthropic: true, openai: false},
	"fetch":              {anthropic: false, openai: false},
	"fs_list":            {anthropic: true, openai: false},
	"fs_read":            {anthropic: true, openai: false},
	"fs_write":           {anthropic: true, openai: true},
	"glob":               {anthropic: true, openai: false},
	"grep":               {anthropic: true, openai: false},
	"knowledge_list":     {anthropic: true, openai: false},
	"knowledge_read":     {anthropic: true, openai: false},
	"knowledge_search":   {anthropic: true, openai: false},
	"list_inputs":        {anthropic: true, openai: false},
	"read_input":         {anthropic: true, openai: false},
	"registry_search":    {anthropic: true, openai: false},
	"render_preview":     {anthropic: true, openai: false},
	"run_command":        {anthropic: true, openai: false},
	"scratch_list":       {anthropic: true, openai: false},
	"scratch_read":       {anthropic: true, openai: false},
	"scratch_search":     {anthropic: true, openai: false},
	"scratch_write":      {anthropic: true, openai: false},
	"search_inputs":      {anthropic: true, openai: false},
	"skill_read":         {anthropic: true, openai: false},
	"stop_background":    {anthropic: true, openai: true},
	"take_picture":       {anthropic: true, openai: false},
	"view_reference":     {anthropic: true, openai: true},
	"voice_read":         {anthropic: true, openai: false},
	"web_read":           {anthropic: true, openai: false},
	"web_search":         {anthropic: true, openai: false},
	"write_report":       {anthropic: true, openai: false},
}

// Every tool is classed as sent strict or not on each API that has strict
// tools, and the class is what the harness's own test of the schema says,
// so a new tool, or a schema that changes, is classed where it is written.
func TestEveryToolIsClassedAsStrictOrNot(t *testing.T) {
	tools := everyTool(t)
	for _, name := range declaredTools(t) {
		if _, ok := tools[name]; !ok {
			t.Errorf("%s is not built by any of the test's specs: grant it in everyTool", name)
		}
	}
	names := make([]string, 0, len(tools))
	for name := range tools {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		schema, err := json.Marshal(tools[name].schema)
		if err != nil {
			t.Fatal(err)
		}
		anthropic, why := llm.StrictQualifies(llm.DialectAnthropic, schema)
		openai, whyNot := llm.StrictQualifies(llm.DialectOpenAI, schema)
		class, ok := strictOn[name]
		switch {
		case !ok:
			t.Errorf("%s is not classed: add {anthropic: %v, openai: %v} to strictOn (%s; %s)", name, anthropic, openai, why, whyNot)
		case class.anthropic != anthropic:
			t.Errorf("%s is classed strict %v on the Messages API, but its schema says %v: %s", name, class.anthropic, anthropic, why)
		case class.openai != openai:
			t.Errorf("%s is classed strict %v on the Responses API, but its schema says %v: %s", name, class.openai, openai, whyNot)
		}
	}
	for name := range strictOn {
		if _, ok := tools[name]; !ok {
			t.Errorf("strictOn classes %s, which the server does not have", name)
		}
	}
}
