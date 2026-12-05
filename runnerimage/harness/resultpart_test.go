package harness

import (
	"encoding/json"
	"testing"

	"github.com/blaktron/agentry-cli/runnerimage/harness/mcp"
)

func toolResult(t *testing.T, raw string) *mcp.Result {
	t.Helper()
	var r mcp.Result
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		t.Fatal(err)
	}
	return &r
}

// What the model cannot be sent is said in the result, never dropped.
func TestEachFormOfAResultReachesTheModelOrIsSaid(t *testing.T) {
	for _, tc := range []struct {
		name, raw, text string
		images          int
		unchanged       bool
	}{
		{name: "text", raw: `{"content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}`, text: "a\nb"},
		{name: "an image", raw: `{"content":[{"type":"text","text":"the screen"},{"type":"image","data":"aGVsbG8=","mimeType":"image/png"}]}`, text: "the screen", images: 1},
		{name: "an image with no data", raw: `{"content":[{"type":"image","mimeType":"image/png"}]}`,
			text: "The tool returned an image (image/png), which is not passed on."},
		{name: "audio", raw: `{"content":[{"type":"audio","data":"UklGRg==","mimeType":"audio/wav"}]}`,
			text: "The tool returned audio (audio/wav), which is not passed on."},
		{name: "a resource link", raw: `{"content":[{"type":"resource_link","uri":"file:///work/b.txt","name":"b.txt","mimeType":"text/plain","description":"The second file."}]}`,
			text: "A linked resource: b.txt <file:///work/b.txt> (text/plain): The second file."},
		{name: "a bare resource link", raw: `{"content":[{"type":"resource_link","uri":"file:///work/b.txt"}]}`,
			text: "A linked resource: <file:///work/b.txt>"},
		{name: "an embedded resource's text", raw: `{"content":[{"type":"resource","resource":{"uri":"input://a.txt","text":"a's text"}}]}`,
			text: "a's text", unchanged: true},
		{name: "an embedded resource's bytes", raw: `{"content":[{"type":"resource","resource":{"uri":"file:///work/c.bin","mimeType":"application/octet-stream","blob":"AAEC"}}]}`,
			text: "The tool returned the bytes of file:///work/c.bin (application/octet-stream), which are not passed on."},
		{name: "an embedded resource with nothing in it", raw: `{"content":[{"type":"resource","resource":{"uri":"file:///work/d"}}]}`,
			text: "The tool returned a resource with nothing in it the harness reads."},
		{name: "an embedded resource with no body", raw: `{"content":[{"type":"resource"}]}`,
			text: "The tool returned a resource with nothing in it the harness reads."},
		{name: "structured content beside a resource's text", raw: `{"content":[{"type":"resource","resource":{"uri":"input://a.json","text":"{\"n\":1}"}}],"structuredContent":{"n":1}}`,
			text: `{"n":1}`, unchanged: true},
		{name: "a kind of a later revision", raw: `{"content":[{"type":"hologram"}]}`,
			text: `The tool returned content of a kind the harness does not read ("hologram").`},
		{name: "structured content alone", raw: `{"content":[],"structuredContent":{"files":["a.txt"]}}`, text: `{"files":["a.txt"]}`},
		{name: "structured content beside its text", raw: `{"content":[{"type":"text","text":"{\"files\":[\"a.txt\"]}"}],"structuredContent":{"files":["a.txt"]}}`, text: `{"files":["a.txt"]}`},
		{name: "structured content beside an image", raw: `{"content":[{"type":"image","data":"aGVsbG8=","mimeType":"image/png"}],"structuredContent":{"w":2}}`, text: `{"w":2}`, images: 1},
		{name: "nothing", raw: `{"content":[]}`, text: ""},
	} {
		part, unchanged := resultPart(toolResult(t, tc.raw))
		if part.Text != tc.text || len(part.Images) != tc.images || unchanged != tc.unchanged || part.Failed {
			t.Errorf("%s: the model is sent %q with %d images, unchanged %v", tc.name, part.Text, len(part.Images), unchanged)
		}
	}
	if part, _ := resultPart(toolResult(t, `{"content":[{"type":"text","text":"no such file"}],"isError":true}`)); !part.Failed {
		t.Error("a tool's error is not marked failed")
	}
}
