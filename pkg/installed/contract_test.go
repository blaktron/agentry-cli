package installed

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/blaktron/agentry/pkg/manifest"
)

// everyDeclaration is a contract with every field of manifest.Capabilities
// set, and every field of the types it is made of set in at least one place:
// a package server, one that signs in and a remote one declare different
// fields, and so do an application and one the person chooses. No single
// agent.yaml declares all of it; the diff compares field by field.
func everyDeclaration() manifest.Capabilities {
	return manifest.Capabilities{
		Network: manifest.Network{Egress: manifest.Egress{None: true, Hosts: []string{"api.example.com", "docs.example.com"}}},
		Filesystem: manifest.Filesystem{
			Read:  manifest.FSAccess{Mode: manifest.FSModePaths, Paths: []string{"docs", "src"}},
			Write: manifest.FSAccess{Mode: manifest.FSModePaths, Paths: []string{"out"}},
		},
		Exec:            manifest.ExecCapability{None: true, Commands: []string{"git", "jq"}},
		Secrets:         []string{"TOKEN", "OTHER_TOKEN"},
		OptionalSecrets: []string{"OTHER_TOKEN"},
		TargetHosts:     []string{"server"},
		Browser: &manifest.Browser{
			Sites: []string{"site"}, Hosts: []string{"cdn.example.com"}, Scope: manifest.BrowserScopePublic, Secrets: []string{"TOKEN"},
		},
		Desktop: &manifest.Desktop{
			Servers: []manifest.DesktopServer{
				{ID: "blender", Use: manifest.DesktopUseBoth, Tools: []string{"get_scene_info"}},
				{ID: "notes", Use: manifest.DesktopUseComputer},
				{Choose: true, Use: manifest.DesktopUseMCP},
			},
			ComputerUse: manifest.ComputerUseApp,
		},
		Skills: true,
		Persistent: &manifest.Persistent{
			Clock: true, Memory: true, Skills: true, Secrets: []string{"STORED"}, SelfConfigure: true, Calendars: true,
			Meetings: true, Desktop: true, Mail: []string{"gmail"}, ImageServers: []string{"draw"}, Coder: true, Web: true,
			Browser: true, Fetch: true, Helper: true, Review: true,
		},
		DataAccess: []manifest.DataAccess{"code", "tickets"},
		MCPServers: []manifest.MCPServer{
			{
				NPM: "@scope/server", Version: "1.2.3", Tools: []string{"query"}, Secrets: []string{"SCOPE_TOKEN"},
				Egress: []string{"api.scope.example"}, Env: map[string]string{"MODE": "ro"}, Args: []string{"mcp"},
			},
			{
				PyPI: "mcp-thing", Version: "0.4.0",
				OAuth: &manifest.MCPOAuth{
					Issuer: "https://id.example.com", Scopes: []string{"read"},
					Files: []manifest.MCPOAuthFile{{Path: "token.json", Template: "{}"}}, Env: map[string]string{"TOKEN_FILE": "x"},
				},
			},
			{URL: "https://mcp.example.com/v1", Auth: manifest.AuthOAuth, Scopes: []string{"read"}, Tools: []string{"search"}, Secrets: []string{"BEARER"}},
		},
		Knowledge: []string{"aws-docs"},
		Subagents: []manifest.AgentDependency{{Ref: "acme/helper", Version: "^1.2", Why: "Writes the summary"}},
	}
}

// eachField calls visit for every field of v and of what v is made of, with
// the field's place ("MCPServers[1].OAuth.Issuer"), its name on its own type
// ("MCPOAuth.Issuer") and its value.
func eachField(v reflect.Value, place string, visit func(place, field string, v reflect.Value)) {
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			eachField(v.Elem(), place, visit)
		}
	case reflect.Slice:
		for i := range v.Len() {
			eachField(v.Index(i), place+"["+string(rune('0'+i))+"]", visit)
		}
	case reflect.Struct:
		for i := range v.NumField() {
			f := v.Type().Field(i)
			if !f.IsExported() {
				continue
			}
			at := strings.TrimPrefix(place+"."+f.Name, ".")
			// The value's own fields first: visit may clear this one.
			eachField(v.Field(i), at, visit)
			visit(at, v.Type().Name()+"."+f.Name, v.Field(i))
		}
	}
}

// recorded is what a contract reads back as once an install has recorded it.
func recorded(t *testing.T, c manifest.Capabilities) CapSnapshot {
	t.Helper()
	b, err := yaml.Marshal(State{Records: []Record{{Name: "a", Capabilities: Snapshot(c)}}})
	if err != nil {
		t.Fatal(err)
	}
	var st State
	if err := yaml.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	return st.Records[0].Capabilities
}

// TestTheRecordKeepsEveryFieldTheDiffCompares: comparing two recorded
// contracts reports what comparing the contracts themselves reports, for a
// change to any one field in either direction. A field added to
// manifest.Capabilities, or to a type it is made of, fails the first part
// until everyDeclaration sets it, and then the second until Snapshot keeps
// it, where the diff reads it.
func TestTheRecordKeepsEveryFieldTheDiffCompares(t *testing.T) {
	set := map[string]bool{}
	var places []string
	full := everyDeclaration()
	eachField(reflect.ValueOf(&full), "", func(place, field string, v reflect.Value) {
		places = append(places, place)
		set[field] = set[field] || !v.IsZero()
	})
	for field, ok := range set {
		if !ok {
			t.Errorf("everyDeclaration sets no manifest.%s: set it, so the record is held to it", field)
		}
	}

	same := func(t *testing.T, was, is manifest.Capabilities) {
		t.Helper()
		want := manifest.DiffCapabilities(was, is)
		got := DiffCapabilities(recorded(t, was), recorded(t, is))
		if !slices.Equal(got.Widened, want.Widened) || !slices.Equal(got.Narrowed, want.Narrowed) {
			t.Errorf("the recorded contracts differ by\n  %+v\nthe contracts by\n  %+v", got, want)
		}
	}
	t.Run("everything", func(t *testing.T) {
		same(t, manifest.Capabilities{}, full)
		same(t, full, manifest.Capabilities{})
		same(t, full, full)
	})
	for i, place := range places {
		change := func(how func(field string, v reflect.Value)) manifest.Capabilities {
			c, n := everyDeclaration(), 0
			eachField(reflect.ValueOf(&c), "", func(_, field string, v reflect.Value) {
				if n == i {
					how(field, v)
				}
				n++
			})
			return c
		}
		t.Run(place, func(t *testing.T) {
			without := change(func(field string, v reflect.Value) {
				// A server always has a name, and an application an id or a
				// choice: a name is changed below instead.
				if !slices.Contains([]string{"MCPServer.NPM", "MCPServer.PyPI", "MCPServer.URL", "DesktopServer.ID", "DesktopServer.Choose"}, field) {
					v.SetZero()
				}
			})
			same(t, without, full)
			same(t, full, without)
			other := change(func(_ string, v reflect.Value) {
				if v.Kind() == reflect.String && v.String() != "" {
					v.SetString(v.String() + "x")
				}
			})
			same(t, other, full)
			same(t, full, other)
		})
	}
}
