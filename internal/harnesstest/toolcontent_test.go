package harnesstest

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/internal/scriptedmodel"
	"github.com/blaktron/agentry-cli/runnerimage/harness"
)

// An image a tool returns reaches the model on each API in the form that
// API takes, and what the model cannot be sent is said in the result.
func TestAToolsImageReachesTheModelOnEachAPI(t *testing.T) {
	want := map[string][]string{
		"anthropic":        {`"type":"image"`, `"media_type":"image/png"`, `"data":"aGVsbG8="`},
		"chat completions": {`"type":"image_url"`, `"url":"data:image/png;base64,aGVsbG8="`},
		"responses":        {`"type":"input_image"`, `"image_url":"data:image/png;base64,aGVsbG8="`},
		"gemini":           {`"inlineData":{"mimeType":"image/png","data":"aGVsbG8="}`},
	}
	for _, api := range wireAPIs {
		model := scriptedmodel.New(t, asks("c1", "screenshot", `{}`), scriptedmodel.Text("I see it."))
		g := newGateway(t, "screenshot")
		g.call = func(context.Context, string, json.RawMessage) (string, string) {
			return `{"content":[
				{"type":"text","text":"the screen"},
				{"type":"image","data":"aGVsbG8=","mimeType":"image/png"},
				{"type":"audio","data":"UklGRg==","mimeType":"audio/wav"},
				{"type":"resource_link","uri":"file:///work/shot.png","name":"shot.png"}]}`, ""
		}
		code, _, stderr := run(t, model, g, runOpts{configEdit: api.on(model)})
		if code != harness.ExitAnswered {
			t.Errorf("%s: exit %d, stderr: %s", api.name, code, stderr)
			continue
		}
		body := string(model.Requests()[1].Body)
		for _, w := range want[api.name] {
			if !strings.Contains(body, w) {
				t.Errorf("%s: the request lacks %s", api.name, w)
			}
		}
		for _, w := range []string{"the screen", "The tool returned audio (audio/wav), which is not passed on.", "A linked resource: shot.png <file:///work/shot.png>"} {
			if !strings.Contains(body, w) {
				t.Errorf("%s: the result the model read lacks %q", api.name, w)
			}
		}
	}
}
