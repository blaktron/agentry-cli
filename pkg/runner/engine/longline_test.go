package engine

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blaktron/agentry-cli/pkg/runner/adapter"
	"github.com/blaktron/agentry-cli/pkg/runner/dockerx"
)

// A line past the limit ends the run at once, as the harness's failure: the
// harness is not left writing to a pipe nobody reads until the run's time
// is up. A line under it, larger than any one read, is kept whole.
func TestAHarnessLineTooLongEndsTheRun(t *testing.T) {
	p, f := fixture(t)
	p.Budgets.TimeoutSeconds = 120
	long := `{"type":"tool_call_response","tool_call_id":"call_1","response":"` + strings.Repeat("a", 9<<20) + `"}`
	wrote := make(chan error, 1)
	f.Foreground = map[string]*dockerx.FakeForeground{
		"-probe": {ExitCode: 0},
		"-agent": {Handler: func(ctx context.Context, _ dockerx.RunSpec, _ io.Reader, stdout, _ io.Writer) (int, error) {
			_, _ = io.WriteString(stdout, long+"\n")
			piece := bytes.Repeat([]byte("a"), 1<<20)
			for range adapter.MaxLine>>20 + 1 {
				if _, err := stdout.Write(piece); err != nil {
					wrote <- err
					return 1, nil
				}
			}
			_, err := io.WriteString(stdout, "\n{}\n")
			wrote <- err
			<-ctx.Done()
			return 137, nil
		}},
	}
	start := time.Now()
	_, err := Run(context.Background(), f, p)
	var ce *ClassifiedError
	if !errors.As(err, &ce) || ce.Code != ExitHarness || !errors.Is(ce.Err, adapter.ErrLineTooLong) {
		t.Fatalf("err = %v, want exit %d for the line's length", err, ExitHarness)
	}
	if took := time.Since(start); took > time.Minute {
		t.Errorf("the run ended after %s", took)
	}
	if werr := <-wrote; !errors.Is(werr, adapter.ErrLineTooLong) {
		t.Errorf("the harness's write ended with %v, want the reader's error", werr)
	}
	kept, rerr := os.ReadFile(filepath.Join(p.OutDir, "receipts", "events.ndjson"))
	if rerr != nil || string(kept) != long+"\n" {
		t.Errorf("events.ndjson holds %d bytes (%v), want the %d of the line under the limit", len(kept), rerr, len(long)+1)
	}
}
